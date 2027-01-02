#!/usr/bin/env python3
"""Create or update Borealis application Deployments pinned to one Engine node."""

from __future__ import annotations

import argparse
import base64
import copy
import hashlib
import importlib.util
import ipaddress
import json
import os
import pathlib
import re
import runpy
import stat
import subprocess
import sys
import time
from typing import Any


# Engine.sh also loads this file with runpy, without the script directory on sys.path.
_WRITER_SPEC = importlib.util.spec_from_file_location(
    "conversion_writers", pathlib.Path(__file__).with_name("conversion_writers.py")
)
guard = importlib.util.module_from_spec(_WRITER_SPEC)
_WRITER_SPEC.loader.exec_module(guard)

NAMESPACE = "borealis"
DEPLOYMENT_SERVICES = {
    "api-backend": "api-backend",
    "borealis-operator": "borealis-operator",
    "borealis-cluster-controller": "api-backend",
    "job-scheduler": "job-scheduler",
    "remote-desktop-guacd": "remote-desktop-guacd",
    "traefik-edge": "traefik-edge",
    "webui-frontend": "webui-frontend",
    "wireguard-tunnel": "wireguard-tunnel",
}
SITE_WORKER_IMAGE_ENV = {
    "job-scheduler": "BOREALIS_SITE_WORKER_IMAGE",
    "borealis-operator": "BOREALIS_OPERATOR_SITE_WORKER_IMAGE_ALLOWLIST",
}
HOST_PORT_DEPLOYMENTS = {"traefik-edge", "wireguard-tunnel"}
NODE_RE = re.compile(r"^[a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?$")
SHA_RE = re.compile(r"^[0-9a-f]{40}$")
CANDIDATE_LABEL = "borealis.io/update-candidate"
TRAFFIC_LABEL = "borealis.io/traffic-state"
WIREGUARD_KEYS_SECRET = "borealis-wireguard-server-keys"
AEGIS_TRUST_CONFIGMAP = "borealis-aegis-trust"
WEBUI_DEVELOPMENT_VOLUME_NAMES = frozenset(
    {
        "webui-index",
        "webui-package",
        "webui-public",
        "webui-src",
        "webui-tsconfig",
        "webui-unit-tests",
        "webui-vite-cache",
        "webui-vite-config",
        "webui-vite-temp",
    }
)
PROBE_GUARD_DELAYS = {
    "api-backend": 130,
    "borealis-cluster-controller": 70,
    "borealis-operator": 130,
    "job-scheduler": 190,
    "remote-desktop-guacd": 130,
    "traefik-edge": 130,
    "webui-frontend": 190,
    "wireguard-tunnel": 190,
}


def kubectl(*args: str, stdin: str | None = None) -> str:
    command = ["k3s", "kubectl", *args]
    result = subprocess.run(command, input=stdin, text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, check=False)
    if result.returncode:
        raise RuntimeError(f"kubectl {' '.join(args)} failed: {result.stderr.strip()[:2048]}")
    return result.stdout


def deployment_name(base: str, node: str) -> str:
    candidate = f"{base}-{node}"
    if len(candidate) <= 63:
        return candidate
    digest = hashlib.sha256(node.encode("utf-8")).hexdigest()[:8]
    return f"{base}-{node[: max(1, 63 - len(base) - len(digest) - 2)]}-{digest}"


AGENT_PUBLISHER = "borealis-agent-publisher"
AGENT_PUBLISHER_DIR = "/run/borealis-agent-publisher"


def ensure_aegis_trust_bundle() -> None:
    """Bootstrap independent public trust once; never overwrite rotation policy."""
    resource = f"configmap/{AEGIS_TRUST_CONFIGMAP}"
    if kubectl("-n", NAMESPACE, "get", resource, "--ignore-not-found", "-o", "json").strip():
        return
    deployments = json.loads(kubectl("-n", NAMESPACE, "get", "deployments", "-l", "borealis.io/aegis-peer=true", "-o", "json"))
    for deployment in deployments.get("items", []):
        volumes = deployment.get("spec", {}).get("template", {}).get("spec", {}).get("volumes", [])
        for volume in volumes:
            for source in volume.get("projected", {}).get("sources", []):
                if source.get("configMap", {}).get("name") == AEGIS_TRUST_CONFIGMAP:
                    raise RuntimeError("Aegis trust bundle missing after adoption; restore operator-approved CA bundle before redeploy")
    # Read only the public certificate field, never the Secret's private key.
    encoded = kubectl("-n", NAMESPACE, "get", "secret/borealis-api-aegis-mtls", "-o", "jsonpath={.data.ca\\.crt}").strip()
    ca = base64.b64decode(encoded, validate=True).decode("ascii")
    if not ca.startswith("-----BEGIN CERTIFICATE-----") or len(ca) > 65536:
        raise RuntimeError("Initial Aegis CA certificate is unavailable or oversized")
    manifest = {
        "apiVersion": "v1", "kind": "ConfigMap",
        "metadata": {"name": AEGIS_TRUST_CONFIGMAP, "namespace": NAMESPACE},
        "data": {"ca-bundle.crt": ca},
    }
    try:
        kubectl("create", "-f", "-", stdin=json.dumps(manifest))
    except RuntimeError:
        # Concurrent first-node reconciliation may create the same bundle.
        # Preserve the winner; authorization/network failures still fail closed.
        if not kubectl("-n", NAMESPACE, "get", resource, "--ignore-not-found", "-o", "json").strip():
            raise


def candidate_deployment_name(base: str, node: str) -> str:
    active = deployment_name(base, node)
    candidate = f"{active}-candidate"
    if len(candidate) <= 63:
        return candidate
    digest = hashlib.sha256(f"{base}:{node}:candidate".encode("utf-8")).hexdigest()[:8]
    return f"{base[: max(1, 63 - len(digest) - 11)]}-candidate-{digest}"


def load_json(resource: str) -> dict[str, Any] | None:
    result = subprocess.run(
        ["k3s", "kubectl", "-n", NAMESPACE, "get", resource, "-o", "json"],
        text=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        check=False,
    )
    if result.returncode:
        return None
    return json.loads(result.stdout)


def cluster_virtual_ip() -> str:
    payload = load_json("borealiscluster.engine.borealis.io/borealis") or {}
    value = str(((payload.get("spec") or {}).get("clusterVIP") or "")).strip()
    try:
        address = ipaddress.ip_address(value)
    except ValueError as exc:
        raise RuntimeError("Borealis Cluster Virtual IP is unavailable") from exc
    if address.version != 4 or not address.is_private:
        raise RuntimeError("Borealis Cluster Virtual IP must be private IPv4")
    return value


def set_container_environment(container: dict[str, Any], name: str, value: str) -> None:
    environment = container.setdefault("env", [])
    environment[:] = [item for item in environment if item.get("name") != name]
    environment.append({"name": name, "value": value})


def edge_network_mode() -> bytes:
    encoded = kubectl("-n", NAMESPACE, "get", "secret/borealis-traefik-edge-runtime-env",
                      "-o", "jsonpath={.data.BOREALIS_ENGINE_NETWORK_MODE}").strip()
    mode = base64.b64decode(encoded, validate=True)
    if mode not in (b"public", b"local"):
        raise RuntimeError("cannot determine edge network mode")
    return mode


def mount_local_tls(pod: dict[str, Any], service: str) -> None:
    container = pod["containers"][0]
    if service == "api-backend":
        name = "local-edge-public"
        path = "/run/borealis-local-public"
        keys = ("ca.crt", "tls.crt")
        environment = {"BOREALIS_CLUSTER_LOCAL_TRUST_DIR": path}
    elif service == "traefik-edge":
        name = "local-edge-serving"
        path = "/run/borealis-local-serving"
        keys = ("tls.crt", "tls.key")
        environment = {"BOREALIS_LOCAL_TLS_CERT_PATH": path + "/tls.crt",
                       "BOREALIS_LOCAL_TLS_KEY_PATH": path + "/tls.key", "BOREALIS_CLUSTER_LOCAL_TLS": "1"}
    else:
        raise ValueError("unexpected Local TLS consumer")
    context = pod.setdefault("securityContext", {})
    context.setdefault("fsGroup", context.get("runAsGroup", 64646))
    volume = {"name": name, "secret": {"secretName": "borealis-local-edge-serving", "defaultMode": 0o440,
              "items": [{"key": key, "path": key} for key in keys]}}
    mount = {"name": name, "mountPath": path, "readOnly": True}
    for rows, item in [(pod.setdefault("volumes", []), volume),
                       (container.setdefault("volumeMounts", []), mount)]:
        if item not in rows:
            rows[:] = [row for row in rows if row["name"] != name and row.get("mountPath") != path]
            rows.append(item)
    for key, value in environment.items():
        if {"name": key, "value": value} not in container.setdefault("env", []):
            set_container_environment(container, key, value)


def enforce_webui_production_candidate(pod_spec: dict[str, Any], container: dict[str, Any]) -> None:
    """Prevent release candidates from inheriting mutable HMR runtime state."""
    set_container_environment(container, "BOREALIS_WEBUI_MODE", "prod")
    mounts = container.setdefault("volumeMounts", [])
    mounts[:] = [mount for mount in mounts if mount.get("name") not in WEBUI_DEVELOPMENT_VOLUME_NAMES]
    volumes = pod_spec.setdefault("volumes", [])
    volumes[:] = [volume for volume in volumes if volume.get("name") not in WEBUI_DEVELOPMENT_VOLUME_NAMES]


def enforce_startup_liveness_guard(
    base: str, template_annotations: dict[str, str], containers: list[dict[str, Any]]
) -> None:
    delay = PROBE_GUARD_DELAYS.get(base)
    if delay is None:
        raise RuntimeError(f"probe guard delay missing for {base}")
    for container in containers:
        startup = container.get("startupProbe") or {}
        liveness = container.get("livenessProbe") or {}
        if not startup or not liveness:
            raise RuntimeError(f"deployment {base} requires separate startup and liveness probes")
        startup_budget = (
            int(startup.get("initialDelaySeconds") or 0)
            + int(startup.get("periodSeconds") or 10) * int(startup.get("failureThreshold") or 3)
            + int(startup.get("timeoutSeconds") or 1)
        )
        if delay <= startup_budget:
            raise RuntimeError(
                f"deployment {base} liveness delay {delay}s does not exceed startup budget {startup_budget}s"
            )
        liveness["initialDelaySeconds"] = delay
        container["livenessProbe"] = liveness
    template_annotations["borealis.io/liveness-startup-guard"] = str(delay)


def mount_cluster_scratch(pod_spec: dict[str, Any], container: dict[str, Any]) -> None:
    # Upgrades can clone a generic template created by an earlier release.
    name = "cluster-scratch"
    path = "/var/tmp/borealis-cluster"
    volumes = pod_spec.setdefault("volumes", [])
    mounts = container.setdefault("volumeMounts", [])
    volume = {"name": name, "emptyDir": {}}
    mount = {"name": name, "mountPath": path}
    existing_volumes = [item for item in volumes if item.get("name") == name]
    existing_mounts = [item for item in mounts if item.get("name") == name or item.get("mountPath") == path]
    if (existing_volumes and existing_volumes != [volume]) or (existing_mounts and existing_mounts != [mount]):
        raise RuntimeError("cluster scratch conflicts with an existing volume or mount")
    if not existing_volumes:
        volumes.append(volume)
    if not existing_mounts:
        mounts.append(mount)
    set_container_environment(container, "BOREALIS_CLUSTER_SCRATCH_DIR", path)


DEVELOPMENT_CATALOG = "/var/lib/borealis-artifacts/candidates"
CATALOG_VARIABLE = "BOREALIS_ENGINE_DEVELOPMENT_CANDIDATES"
CATALOG_VOLUME = {"name": "engine-development-catalog", "hostPath": {"path": DEVELOPMENT_CATALOG, "type": "Directory"}}
CATALOG_MOUNT = {"name": "engine-development-catalog", "mountPath": DEVELOPMENT_CATALOG, "readOnly": True}


def development_catalog_enabled() -> bool:
    marker = pathlib.Path("/etc/borealis/development-catalog.env")
    try:
        config = marker.lstat()
    except FileNotFoundError:
        return False
    if (not stat.S_ISREG(config.st_mode) or config.st_uid != 0 or config.st_mode & 0o022
            or config.st_size > 128 or marker.read_bytes() != f"{CATALOG_VARIABLE}={DEVELOPMENT_CATALOG}\n".encode()):
        raise RuntimeError("invalid local development catalog opt-in")
    root = pathlib.Path(DEVELOPMENT_CATALOG)
    info = root.lstat()
    if (root.resolve() != root or not stat.S_ISDIR(info.st_mode) or info.st_uid != 0
            or info.st_gid != 64646 or stat.S_IMODE(info.st_mode) != 0o750):
        raise RuntimeError("development catalog must be a root-owned, read-only Engine group directory")
    return True


def mount_development_catalog(pod: dict[str, Any], container: dict[str, Any], enabled: bool) -> None:
    name = CATALOG_VOLUME["name"]
    path = DEVELOPMENT_CATALOG
    volumes = pod.setdefault("volumes", [])
    mounts = container.setdefault("volumeMounts", [])
    volume, mount = copy.deepcopy(CATALOG_VOLUME), copy.deepcopy(CATALOG_MOUNT)
    for item in volumes:
        if (item.get("name") == name or (item.get("hostPath") or {}).get("path") == path) and item != volume:
            raise RuntimeError("conflicting development catalog volume")
    for item in mounts:
        if (item.get("name") == name or item.get("mountPath") == path) and item != mount:
            raise RuntimeError("conflicting development catalog mount")
    volumes[:] = [item for item in volumes if item != volume]
    mounts[:] = [item for item in mounts if item != mount]
    environment = container.setdefault("env", [])
    environment[:] = [item for item in environment if item.get("name") != CATALOG_VARIABLE]
    if enabled:
        volumes.append(volume)
        mounts.append(mount)
        set_container_environment(container, CATALOG_VARIABLE, path)


def mount_shared_wireguard_keys(base: str, pod_spec: dict[str, Any], container: dict[str, Any]) -> None:
    volumes = pod_spec.setdefault("volumes", [])
    mounts = container.setdefault("volumeMounts", [])
    if base == "api-backend":
        volume_name = "wireguard-secrets"
    elif base == "wireguard-tunnel":
        volume_name = "wireguard-server-keys"
    else:
        return
    volumes[:] = [volume for volume in volumes if volume.get("name") != volume_name]
    volumes.append({"name": volume_name, "secret": {"secretName": WIREGUARD_KEYS_SECRET, "defaultMode": 0o440}})
    mounts[:] = [mount for mount in mounts if mount.get("name") != volume_name]
    mounts.append(
        {
            "name": volume_name,
            "mountPath": "/opt/Borealis/Engine/Services/wireguard-tunnel/secrets",
            "readOnly": True,
        }
    )


def load_images(path: pathlib.Path) -> dict[str, str]:
    payload = json.loads(path.read_text(encoding="utf-8"))
    images: dict[str, str] = {}
    for service, record in (payload.get("services") or {}).items():
        image = str((record or {}).get("image") or "").strip()
        if image and ("@sha256:" in image or re.search(r":sha-[0-9a-f]{12,64}$", image)):
            images[str(service)] = image
    return images


def staged_site_worker_image(images: dict[str, str]) -> str:
    image = images.get("site-worker", "")
    if not re.fullmatch(r"(?:docker\.io/)?borealis-engine/site-worker(?:@sha256:[0-9a-f]{64}|:sha-[0-9a-f]{12,64})", image):
        raise RuntimeError("immutable site-worker image missing or invalid in staged manifest")
    return image


def local_image_digest(image: str) -> str:
    try:
        result = subprocess.run(["k3s", "ctr", "-n", "k8s.io", "images", "list"],
                                text=True, capture_output=True, timeout=30, check=True)
    except (OSError, subprocess.SubprocessError) as exc:
        raise RuntimeError(f"could not read local containerd inventory for {image}: {exc}") from exc
    ref = image.removeprefix("docker.io/")
    digests = set()
    for line in result.stdout.splitlines():
        fields = line.split()
        if len(fields) >= 3 and fields[0].removeprefix("docker.io/") == ref:
            digests.add(fields[2])
    if len(digests) == 1:
        digest = digests.pop()
        expected = image.partition("@")[2]
        if re.fullmatch(r"sha256:[a-f0-9]{64}", digest) and (not expected or digest == expected):
            return digest
    raise RuntimeError(f"local containerd does not have the verified image {image}")


def equivalent_worker_for_retirement(incumbent: str | None, target: str) -> str:
    """Limit cross-release retirement to a pinned worker with the same runnable OCI image."""
    pinned = r"(?:docker\.io/)?borealis-engine/site-worker@sha256:[0-9a-f]{64}"
    if not incumbent or incumbent == target or not all(re.fullmatch(pinned, ref) for ref in (incumbent, target)):
        return ""
    specs = []
    for ref in (incumbent, target):
        try:
            result = subprocess.run(["k3s", "crictl", "inspecti", "-o", "json", ref],
                                    text=True, capture_output=True, timeout=30, check=True)
            image = json.loads(result.stdout)
            if ref.removeprefix("docker.io/") not in {r.removeprefix("docker.io/") for r in image["status"]["repoDigests"]}:
                return ""
            spec = image["info"]["imageSpec"]
            layers = spec["rootfs"]["diff_ids"]
            labels = spec["config"]["Labels"]
            if (spec.get("os") != "linux" or spec.get("architecture") != "amd64" or
                    spec["rootfs"].get("type") != "layers" or not isinstance(layers, list) or not layers or
                    not all(re.fullmatch(r"sha256:[0-9a-f]{64}", layer) for layer in layers) or
                    labels.get("io.borealis.service") != "site-worker" or
                    not SHA_RE.fullmatch(labels.pop("org.opencontainers.image.revision", ""))):
                return ""
            # These build records do not affect the filesystem or process configuration.
            spec.pop("history", None)
            spec.pop("created", None)
            specs.append(spec)
        except (AttributeError, KeyError, TypeError, ValueError, OSError, subprocess.SubprocessError):
            return ""
    return incumbent if specs[0] == specs[1] else ""


def legacy_worker_login_image(image: str) -> str:
    """Only a verified, already selected legacy worker needs the previous mount layout."""
    staged_site_worker_image({"site-worker": image})
    try:
        result = subprocess.run(["k3s", "crictl", "inspecti", "-o", "json", image],
                                text=True, capture_output=True, timeout=30, check=True)
        observed = json.loads(result.stdout)
        status = observed["status"]
        references = (status.get("repoTags") or []) + (status.get("repoDigests") or [])
        labels = observed["info"]["imageSpec"]["config"]["Labels"]
        if (image.removeprefix("docker.io/") not in {ref.removeprefix("docker.io/") for ref in references}
                or labels["io.borealis.service"] != "site-worker"):
            raise ValueError("unexpected image identity")
        if "io.borealis.worker-auth" not in labels:
            return image
        protocol = labels["io.borealis.worker-auth"]
        if protocol == "derived-token-v1":
            return ""
        raise ValueError("unknown Site Worker credential format")
    except (KeyError, TypeError, ValueError, OSError, subprocess.SubprocessError) as exc:
        raise RuntimeError(f"cannot verify the incumbent Site Worker credential format for {image}") from exc


def worker_env(obj: dict, base: str, *, pod: bool = False) -> str:
    spec = obj["spec"] if pod else obj["spec"]["template"]["spec"]
    key = SITE_WORKER_IMAGE_ENV[base]
    values = [entry.get("value") for c in spec["containers"] if c["name"] == base
              for entry in c.get("env", []) if entry["name"] == key]
    if len(values) != 1 or not isinstance(values[0], str):
        raise RuntimeError(f"missing or ambiguous {key} on {obj['metadata']['name']}")
    return values[0]


def worker_roles(kind: str) -> list[dict]:
    selector = "app.kubernetes.io/name in (borealis-operator,job-scheduler)"
    roles = json.loads(kubectl("-n", NAMESPACE, "get", kind, "-l", selector, "-o", "json"))["items"]
    # Retained pre-restart executions cannot launch Workers or renew leases.
    # Keep terminating and uncertain predecessors in every handoff observation.
    if kind == "pods":
        return [pod for pod in roles if not guard.terminal(pod)]
    return roles


def worker_engine_nodes() -> list[dict]:
    return json.loads(kubectl("get", "nodes", "-l", "borealis.io/engine-node=true", "-o", "json"))["items"]


def inactive_worker_deployment(obj: dict) -> bool:
    # Shrink and compensated initialization retain node templates. Desired
    # zero alone is insufficient. Callers must still check actual Pods.
    meta, status = obj["metadata"], obj.get("status", {})
    labels = meta["labels"]
    node = labels.get("borealis.io/engine-node")
    generation = meta.get("generation")
    return bool(node and labels.get("borealis.io/node-workload") == "true"
                and labels.get("app.kubernetes.io/managed-by") == "Engine.sh"
                and labels.get(CANDIDATE_LABEL) == "false"
                and meta["name"] == deployment_name(labels["app.kubernetes.io/name"], node)
                and not meta.get("deletionTimestamp") and obj["spec"].get("replicas") == 0
                and generation and status.get("observedGeneration") == generation
                and all(status.get(field, 0) == 0 for field in
                        ("replicas", "readyReplicas", "availableReplicas", "updatedReplicas", "terminatingReplicas")))


def withdrawn_initial_template(obj: dict, base: str, node: str, revision: str) -> bool:
    meta = obj.get("metadata", {})
    labels = meta.get("labels", {})
    annotations = meta.get("annotations", {})
    return bool(meta.get("uid") and labels.get("borealis.io/engine-node") == node
                and labels.get("app.kubernetes.io/name") == base
                and labels.get(TRAFFIC_LABEL) == "active"
                and annotations.get("borealis.io/cluster-template") == base
                and annotations.get("borealis.io/revision") == revision
                and inactive_worker_deployment(obj))


def current_worker_images(revision: str, images: dict, initialize: bool) -> tuple[str, str]:
    target = staged_site_worker_image(images)
    policies = set()
    standalone = set()
    operators = []
    members = None
    for kind in ("deployments", "pods"):
        for role in worker_roles(kind):
            meta = role["metadata"]
            base = meta["labels"]["app.kubernetes.io/name"]
            if kind == "deployments" and inactive_worker_deployment(role):
                # Initialization verifies any retained node template against
                # the original revision and checks for remaining executions.
                if initialize:
                    continue
                # A drained member still owns its launch policy. Only shrink
                # leaves a withdrawn template outside the Engine cohort.
                if members is None:
                    members = {n["metadata"]["name"] for n in worker_engine_nodes()}
                if meta["labels"]["borealis.io/engine-node"] not in members:
                    continue
            per_node = meta["labels"].get("borealis.io/node-workload") == "true"
            if not per_node:
                if kind == "deployments" and role["spec"].get("replicas", 1) == 0:
                    continue
                if initialize:
                    # Conversion withdraws the standalone scheduler and operator
                    # before their replacements can start selecting workers.
                    if base == "job-scheduler":
                        standalone.add(worker_env(role, base, pod=kind == "pods"))
                    continue
            value = worker_env(role, base, pod=kind == "pods")
            if base == "job-scheduler":
                policies.add(staged_site_worker_image({"site-worker": value}))
            else:
                operators.append((value.split(","), meta.get("annotations", {}).get("borealis.io/revision")))
    if not policies and initialize:
        cluster = json.loads(kubectl("-n", NAMESPACE, "get", "borealiscluster/borealis", "-o", "json"))
        if cluster["spec"]["activeSize"] == 1 and len(standalone) <= 1:
            previous = next(iter(standalone), target)
            return target, staged_site_worker_image({"site-worker": previous})
    previous = policies - {target}
    if not policies:
        raise RuntimeError("no incumbent Site Worker policy found on a member scheduler")
    if len(previous) > 1:
        raise RuntimeError("serving scheduler images disagree on the incumbent Site Worker")
    # During a retry the new schedulers can already select the target, while the
    # operators deliberately retain permission to launch both release images.
    if not previous:
        previous = {ref for allowed, rev in operators if rev == revision and target in allowed
                    for ref in allowed if ref != target}
    if len(previous) > 1:
        raise RuntimeError("serving operators disagree on the previous Site Worker")
    incumbent = next(iter(previous), target)
    staged_site_worker_image({"site-worker": incumbent})
    if not operators or any(not policies.issubset(allowed) for allowed, _ in operators):
        raise RuntimeError("a serving operator cannot launch the current scheduler selection")
    return incumbent, incumbent


def worker_image_policy(base: str, images: dict[str, str], incumbent: str | None) -> str:
    target = staged_site_worker_image(images)
    if incumbent is None or incumbent == target:
        return target
    staged_site_worker_image({"site-worker": incumbent})
    return incumbent if base == "job-scheduler" else f"{incumbent},{target}"


class WorkerRolloutPending(RuntimeError):
    """A complete target cohort still has a transitional Kubernetes observation."""


def ready_worker_members(*, require_settled: bool = False) -> set[str]:
    cluster = json.loads(kubectl("-n", NAMESPACE, "get", "borealiscluster/borealis", "-o", "json"))["spec"]
    if require_settled and cluster.get("desiredSize") != cluster["activeSize"]:
        raise WorkerRolloutPending("Engine membership is changing")
    nodes = worker_engine_nodes()
    members = {n["metadata"]["name"] for n in nodes}
    if len(members) != cluster["activeSize"] or len(members) not in (1, 3):
        raise WorkerRolloutPending("expected Engine membership is incomplete")
    if any(n["metadata"].get("deletionTimestamp") or not any(c["type"] == "Ready" and c["status"] == "True"
           for c in n["status"].get("conditions", [])) for n in nodes):
        raise WorkerRolloutPending("an Engine is not Ready")

    return members


def agent_redeploy_schedulers() -> list[str]:
    """Keep drained member schedulers in the handoff, never target withdrawn templates."""
    members = ready_worker_members(require_settled=True)
    names = set()
    for obj in worker_roles("deployments"):
        meta = obj["metadata"]
        labels = meta["labels"]
        if labels["app.kubernetes.io/name"] != "job-scheduler":
            continue
        if meta["name"] == "job-scheduler" and obj["spec"].get("replicas") == 0:
            continue
        node = labels.get("borealis.io/engine-node")
        if node not in members and inactive_worker_deployment(obj):
            continue
        if (node not in members or meta["name"] != deployment_name("job-scheduler", node)
                or labels.get("borealis.io/node-workload") != "true"
                or labels.get("app.kubernetes.io/managed-by") != "Engine.sh"
                or labels.get(CANDIDATE_LABEL) != "false" or meta.get("deletionTimestamp")):
            raise WorkerRolloutPending("unexpected scheduler Deployment during Agent redeployment")
        names.add(meta["name"])
    if len(names) != len(members):
        raise WorkerRolloutPending("missing member scheduler during Agent redeployment")
    # A zero-replica template alone cannot establish that a predecessor stopped.
    for pod in worker_roles("pods"):
        labels = pod["metadata"]["labels"]
        if labels["app.kubernetes.io/name"] != "job-scheduler":
            continue
        node = labels.get("borealis.io/engine-node")
        if (node not in members or pod["spec"].get("nodeName") != node
                or labels.get(CANDIDATE_LABEL) != "false" or pod["metadata"].get("deletionTimestamp")):
            raise WorkerRolloutPending("unexpected or terminating scheduler Pod during Agent redeployment")
    return sorted(names)


def advance_worker_image(revision: str, images: dict[str, str], incumbent: str, *, direct=None) -> None:
    target = staged_site_worker_image(images)
    members = ready_worker_members()
    expected = {(base, node) for base in SITE_WORKER_IMAGE_ENV for node in members}
    deployments = {}
    generic = {}
    for obj in worker_roles("deployments"):
        meta = obj["metadata"]
        base = meta["labels"]["app.kubernetes.io/name"]
        if meta["name"] == base:
            if obj["spec"].get("replicas") != 0:
                raise WorkerRolloutPending(f"generic {base} is still serving")
            generic[base] = obj
            continue
        node = meta["labels"].get("borealis.io/engine-node", "")
        key = (base, node)
        if node not in members and inactive_worker_deployment(obj):
            continue
        if key not in expected or meta["name"] != deployment_name(base, node):
            raise WorkerRolloutPending("worker role is outside the admitted membership")
        if meta.get("annotations", {}).get("borealis.io/revision") != revision:
            if direct:
                raise WorkerRolloutPending("permanent worker roles still on the previous release")
            return  # The next member promotion will re-evaluate the entire cohort.
        if meta.get("deletionTimestamp") or obj["spec"].get("replicas") != 1:
            raise WorkerRolloutPending(f"{base} deployment on {node} is not serving")
        deployments[key] = obj
    if direct:
        direct.check()
        if generic or members != {direct.node}:
            raise WorkerRolloutPending("expected only the original direct member")
    if deployments.keys() != expected or (not direct and generic.keys() != SITE_WORKER_IMAGE_ENV.keys()):
        raise WorkerRolloutPending("missing Site Worker role Deployment")

    # Include terminating predecessors. An old process may still renew its lease.
    observed = set()
    for pod in worker_roles("pods"):
        meta, status = pod["metadata"], pod.get("status", {})
        base = meta["labels"]["app.kubernetes.io/name"]
        node = pod["spec"].get("nodeName")
        key = (base, node)
        if (key not in expected or key in observed or meta.get("deletionTimestamp")
                or meta["labels"].get("borealis.io/engine-node") != node
                or meta["labels"].get(CANDIDATE_LABEL) != "false"
                or meta.get("annotations", {}).get("borealis.io/revision") != revision):
            raise WorkerRolloutPending(f"waiting for the current {base} Pod on {node}")
        states = [c for c in status.get("containerStatuses", []) if c["name"] == base and c.get("ready")]
        configured = [c for c in pod["spec"]["containers"] if c["name"] == base]
        image = images[DEPLOYMENT_SERVICES[base]]
        if len(states) != 1 or len(configured) != 1 or configured[0]["image"] != image:
            raise WorkerRolloutPending(f"waiting for the current {base} Pod on {node}")
        if "@sha256:" in image and states[0].get("imageID") != image:
            raise WorkerRolloutPending(f"waiting for the current {base} Pod on {node}")
        if base == "job-scheduler" and not any(e.get("name") == "BOREALIS_STAGED_SITE_WORKER_IMAGE" and
                e.get("value") == target for e in configured[0].get("env", [])):
            raise WorkerRolloutPending(f"{node} has not confirmed the staged Site Worker image")
        deployed = worker_env(deployments[key], base)
        running = worker_env(pod, base, pod=True)
        if running != deployed or (base == "borealis-operator" and running not in (worker_image_policy(base, images, incumbent), target)):
            raise WorkerRolloutPending(f"waiting for the current {base} Pod on {node}")
        if base == "job-scheduler" and running not in (incumbent, target):
            raise WorkerRolloutPending(f"waiting for the current {base} Pod on {node}")
        observed.add(key)
    if observed != expected:
        raise WorkerRolloutPending("target Pods are incomplete")
    # All serving operators now accept either reference. Restart only schedulers
    # whose launch policy changed, and wait for each before updating another.
    for base in ("job-scheduler", "borealis-operator"):
        # Narrow the operators' old launch permission only after the last incumbent
        # scheduler has finished terminating. Deployment rollout status alone can
        # be green while its pre-rollout Pod is still shutting down.
        if base == "borealis-operator":
            schedulers = [p for p in worker_roles("pods")
                          if p["metadata"]["labels"]["app.kubernetes.io/name"] == "job-scheduler"]
            if (len(schedulers) != len(members)
                    or any(p["metadata"].get("deletionTimestamp") or worker_env(p, "job-scheduler", pod=True) != target
                           for p in schedulers)):
                raise WorkerRolloutPending("waiting for all incumbent schedulers to stop")
        for obj in [deployments[(base, n)] for n in sorted(members)] + ([] if direct else [generic[base]]):
            value = worker_env(obj, base)
            if value == target:
                continue
            desired_before = worker_image_policy(base, images, incumbent)
            if obj["spec"].get("replicas") and value != desired_before:
                raise RuntimeError(f"{base} worker policy changed during handoff")
            meta = obj["metadata"]
            env = [{"name": SITE_WORKER_IMAGE_ENV[base], "value": target}]
            patch = {"metadata": {"resourceVersion": meta["resourceVersion"]},
                     "spec": {"template": {"spec": {"containers": [{"name": base, "env": env}]}}}}
            resource = f"deployment/{meta['name']}"
            kubectl("-n", NAMESPACE, "patch", resource, "--type=strategic", "-p", json.dumps(patch))
            if obj["spec"].get("replicas"):
                kubectl("-n", NAMESPACE, "rollout", "status", resource, "--timeout=5m")


def finish_worker_rollout(revision: str, images: dict, incumbent: str, *, direct=None) -> None:
    deadline = time.monotonic() + 180
    while True:
        try:
            if direct:
                advance_worker_image(revision, images, incumbent, direct=direct)
            else:
                advance_worker_image(revision, images, incumbent)
            return
        except WorkerRolloutPending as exc:
            if time.monotonic() >= deadline:
                raise RuntimeError(f"Site Worker rollout still pending: {exc}") from exc
            time.sleep(3)


def required_node_affinity(node: str, existing: Any) -> dict[str, Any]:
    affinity = copy.deepcopy(existing) if isinstance(existing, dict) else {}
    node_affinity = affinity.setdefault("nodeAffinity", {})
    node_affinity["requiredDuringSchedulingIgnoredDuringExecution"] = {
        "nodeSelectorTerms": [
            {
                "matchExpressions": [
                    {"key": "kubernetes.io/hostname", "operator": "In", "values": [node]},
                ]
            }
        ]
    }
    return affinity


def configure_aegis_peer(pod_spec: dict[str, Any], *, enabled: bool = True) -> None:
    """Keep the scheduler peer independent of the API's shared artifact mount."""
    containers = pod_spec["containers"]
    volumes = pod_spec.setdefault("volumes", [])
    volumes[:] = [item for item in volumes if item.get("name") != "aegis-mtls"]
    mounts = containers[0].setdefault("volumeMounts", [])
    mounts[:] = [item for item in mounts if item.get("name") != "aegis-mtls"]
    environment = containers[0].setdefault("env", [])
    cluster_environment = {
        "BOREALIS_AEGIS_CLUSTER_FANOUT_ENABLED": "1",
        "BOREALIS_AEGIS_CLUSTER_LISTEN_HOST": "0.0.0.0",
        "BOREALIS_AEGIS_CLUSTER_PORT": "9444",
        "BOREALIS_AEGIS_CLUSTER_PEER_HOST": "api-backend-aegis.borealis.svc",
        "BOREALIS_AEGIS_CLUSTER_TLS_CERT": "/var/run/secrets/borealis-aegis-mtls/tls.crt",
        "BOREALIS_AEGIS_CLUSTER_TLS_KEY": "/var/run/secrets/borealis-aegis-mtls/tls.key",
        "BOREALIS_AEGIS_CLUSTER_TLS_CA": "/var/run/secrets/borealis-aegis-mtls/trust-bundle.pem",
    }
    environment[:] = [item for item in environment if item.get("name") not in cluster_environment]
    ports = containers[0].setdefault("ports", [])
    ports[:] = [port for port in ports if port.get("name") != "aegis-mtls"]
    if not enabled:
        return
    volumes.append({"name": "aegis-mtls", "projected": {
        "defaultMode": 0o440,
        "sources": [
            {"secret": {"name": "borealis-api-aegis-mtls", "items": [
                {"key": "tls.crt", "path": "tls.crt"}, {"key": "tls.key", "path": "tls.key"},
            ]}},
            {"configMap": {"name": AEGIS_TRUST_CONFIGMAP, "items": [
                {"key": "ca-bundle.crt", "path": "trust-bundle.pem"},
            ]}},
        ],
    }})
    mounts.append({"name": "aegis-mtls", "mountPath": "/var/run/secrets/borealis-aegis-mtls", "readOnly": True})
    environment.extend({"name": key, "value": value} for key, value in cluster_environment.items())
    ports.append({"name": "aegis-mtls", "containerPort": 9444, "protocol": "TCP"})


def clean_metadata(
    metadata: dict[str, Any], name: str, node: str, revision: str, base: str, candidate: bool
) -> dict[str, Any]:
    labels = copy.deepcopy(metadata.get("labels") or {})
    labels["borealis.io/engine-node"] = node
    labels["borealis.io/node-workload"] = "true"
    labels[CANDIDATE_LABEL] = "true" if candidate else "false"
    labels[TRAFFIC_LABEL] = "candidate" if candidate else "active"
    labels["app.kubernetes.io/name"] = f"{base}-candidate" if candidate else base
    if base == "api-backend" or (base == "job-scheduler" and not candidate):
        labels["borealis.io/aegis-peer"] = "true"
    else:
        labels.pop("borealis.io/aegis-peer", None)
    annotations = copy.deepcopy(metadata.get("annotations") or {})
    # Deployment controller owns rollout revision. Reapplying copied value
    # conflicts after first candidate has created ReplicaSet history.
    annotations.pop("deployment.kubernetes.io/revision", None)
    annotations.pop("kubectl.kubernetes.io/last-applied-configuration", None)
    annotations["borealis.io/cluster-template"] = base
    annotations["borealis.io/revision"] = revision
    return {"name": name, "namespace": NAMESPACE, "labels": labels, "annotations": annotations}


def private_database_projection(pod, role, *, initialize):
    """Bind only existing SQL consumers. The operator separately renders its Worker."""
    container, = pod["containers"]
    secret = "borealis-postgres-app"
    eligible = role in {"api-backend", "borealis-cluster-controller", "job-scheduler"}
    # Existing per-role runtime configuration remains available. The application
    # credential itself must never become a bulk Secret reference or a volume.
    if (pod.get("initContainers") or pod.get("ephemeralContainers")
            or any(ref.get("secretRef", {}).get("name") == secret for ref in container.get("envFrom", []))
            or any(v.get("secret", {}).get("secretName") == secret
                   or any(s.get("secret", {}).get("name") == secret for s in v.get("projected", {}).get("sources", []))
                   for v in pod.get("volumes", []))):
        raise RuntimeError("disputed database credential audience")
    bindings = {"BOREALIS_DATABASE_URL": {"valueFrom": {"secretKeyRef": {"name": secret, "key": "uri"}}},
                "BOREALIS_DB_SSLMODE": {"value": "require"}}
    found = [v for v in container.get("env", []) if v.get("name") in bindings
             or v.get("valueFrom", {}).get("secretKeyRef", {}).get("name") == secret]
    expected = [{"name": k, **v} for k, v in bindings.items()] if eligible else []
    if initialize:
        if found:
            raise RuntimeError("unexpected database credential source in release template")
        if expected:
            container.setdefault("env", []).extend(expected)
    elif len(found) != len(expected) or any(v not in found for v in expected):
        raise RuntimeError("disputed database credential projection")


VOTER_DIR = "/etc/borealis/voter"
VOTER_VOLUME = {"name": "native-voter", "hostPath": {"path": VOTER_DIR, "type": "Directory"}}
VOTER_MOUNT = {"name": "native-voter", "mountPath": VOTER_DIR, "readOnly": True}


def voter_projection(pod, *, expected, enabled):
    """Only the active protected local controller may observe the native roster."""
    container, = pod["containers"]
    if (pod.get("initContainers") or pod.get("ephemeralContainers")
            or pod.get("serviceAccountName") != "borealis-cluster-controller"):
        raise RuntimeError("unexpected voter audience")
    # A private managed candidate may already consume the opted-in
    # read-only catalog. No other controller hostPath is legitimate.
    env = [e for e in container.get("env", []) if e["name"] == CATALOG_VARIABLE]
    if env and env != [{"name": CATALOG_VARIABLE, "value": DEVELOPMENT_CATALOG}]:
        raise RuntimeError("disputed controller catalog binding")
    custody = (pathlib.PurePosixPath(VOTER_DIR), pathlib.PurePosixPath(DEVELOPMENT_CATALOG))
    for items, exact, catalog in ((pod["volumes"], VOTER_VOLUME, CATALOG_VOLUME),
                                  (container["volumeMounts"], VOTER_MOUNT, CATALOG_MOUNT)):
        found = []
        for item in items:
            if item.get("name") in {exact["name"], catalog["name"]} or "hostPath" in item:
                found.append(item)
            elif "mountPath" in item:
                path = pathlib.PurePosixPath(item["mountPath"])
                if ".." in path.parts or any(path.is_relative_to(d) or d.is_relative_to(path) for d in custody):
                    raise RuntimeError("disputed native voter mount")
        required = ([exact] if expected else []) + ([catalog] if env else [])
        if len(found) != len(required) or any(item not in found for item in required):
            raise RuntimeError("disputed native voter projection")
        if enabled != expected:
            if enabled:
                items.append(copy.deepcopy(exact))
            else:
                items.remove(exact)


def verify_private_images(raw, revision, release, images):
    if (raw.get("source_sha") != revision or raw.get("channel") != "development"
            or raw.get("project") != "borealis-engine" or raw.get("mode") != "prod"
            or raw.get("release") != release
            or set(images) != raw["services"].keys()
            or not {*DEPLOYMENT_SERVICES.values(), "site-worker"}.issubset(images)):
        raise RuntimeError("private rollout binding changed")
    for role, image in images.items():
        item = raw["services"][role]
        if (image != item["image"] or not re.fullmatch(r"(?:docker\.io/)?borealis-engine/" +
                re.escape(role) + r"@sha256:[0-9a-f]{64}", image)
                or image.split("@")[1] != item["manifest_digest"]):
            raise RuntimeError("private rollout is not pinned to the selected images")


def verify_permanent_workload(obj, role, node, candidate):
    name = (candidate_deployment_name if candidate else deployment_name)(role, node)
    if not obj:
        raise RuntimeError(f"missing permanent workload {name}")
    meta = obj["metadata"]
    labels = meta["labels"]
    if (not meta.get("uid") or meta.get("deletionTimestamp") or meta["name"] != name
            or obj["kind"] != "Deployment" or obj["apiVersion"] != "apps/v1" or meta.get("ownerReferences")
            or meta["annotations"]["borealis.io/cluster-template"] != role
            or meta["namespace"] != NAMESPACE or labels["borealis.io/engine-node"] != node
            or labels["app.kubernetes.io/name"] != role + ("-candidate" if candidate else "")
            or labels[CANDIDATE_LABEL] != str(candidate).lower() or labels["borealis.io/node-workload"] != "true"):
        raise RuntimeError(f"disputed permanent workload {name}")
    private_database_projection(obj["spec"]["template"]["spec"], role, initialize=False)
    return name


class PreparedMember:
    """A prepared action can only create candidate objects from local release recipes.

    The original manager retains the host journal, machine, peer and execution
    checks. The projection is still 1/1 here. Never infer the approved VIP from
    a missing field, nor publish it by changing the projection.
    """
    def __init__(self, selector, node, revision, manifest, images):
        (self.installation, self.operation, attempt, self.node, self.uid, self.vip,
         self.k3s, self.release, digest, self.binding) = selector.split(",")
        self.revision = revision
        address = ipaddress.IPv4Address(self.vip)
        ids = (self.installation, self.operation, self.uid)
        if (self.node != node or not re.fullmatch(r"[1-9][0-9]{0,18}", attempt)
                or not all(re.fullmatch(r"[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}", v) for v in ids)
                or len(set(ids)) != 3 or not re.fullmatch(r"[a-f0-9]{64}", self.binding)
                or not re.fullmatch(r"v[0-9]+[.][0-9]+[.][0-9]+[+]k3s[1-9][0-9]*", self.k3s)
                or not re.fullmatch(r"dev-[a-f0-9]{64}", self.release)
                or not any(address in ipaddress.IPv4Network(net) for net in ("10.0.0.0/8","172.16.0.0/12","192.168.0.0/16"))
                or manifest != pathlib.Path("/opt/Borealis/Engine/Deploy/image-manifest.json") or manifest.is_symlink()
                or not development_catalog_enabled()):
            raise RuntimeError("invalid prepared peer identity")
        self.attempt = int(attempt)
        self.pin = None
        data = manifest.read_bytes()
        if hashlib.sha256(data).hexdigest() != digest:
            raise RuntimeError("prepared image manifest changed")
        verify_private_images(json.loads(data), revision, self.release, images)
        self.check()

    def check(self):
        obj = load_json("borealiscluster.engine.borealis.io/borealis")
        node = load_json("node/" + self.node)
        if not obj or not node:
            raise RuntimeError("prepared peer unavailable")
        meta, spec = obj["metadata"], obj["spec"]
        ann = meta["annotations"]
        bound = json.loads(ann["engine.borealis.io/write-closure"])
        stamp = json.loads(ann["engine.borealis.io/expansion-effect"])
        owner, target = stamp["Owner"], stamp["Target"]
        direct = spec.get("accessMode") == "Direct" and "clusterVIP" not in spec
        retained = "accessMode" not in spec and spec.get("clusterVIP") == self.vip
        pin = (meta["uid"], ann["engine.borealis.io/initial-owner"], ann["borealis.io/initial-completion"],
               ann["engine.borealis.io/write-closure"], ann["engine.borealis.io/expansion-effect"])
        if (self.pin is not None and self.pin != pin or not (direct or retained) or meta.get("deletionTimestamp")
                or obj["kind"] != "BorealisCluster" or obj["apiVersion"] != "engine.borealis.io/v1alpha1"
                or meta["name"] != "borealis" or meta["namespace"] != NAMESPACE
                or spec["activeSize"] != 1 or spec["desiredSize"] != 1 or spec.get("hmrNodeID")
                or spec["releaseChannel"] != "development" or spec["baselineRelease"] != self.release
                or spec["baselineSHA"] != self.revision
                or not all(re.fullmatch(r"sha256:[0-9a-f]{64}", ann[key])
                           for key in ("engine.borealis.io/initial-owner", "borealis.io/initial-completion"))
                or bound["Installation"] != self.installation or bound["Projection"] != meta["uid"]
                or bound["Operation"] != self.operation or bound["Closed"] is not False
                or stamp["From"]["Closed"] is not False or stamp["From"]["Epoch"] < 1 or bound["System"] < 1
                or not bound["Database"] or not stamp["Before"]
                or stamp["Action"] != "open quorum" or owner["ID"] != self.operation
                or owner["Attempt"] != self.attempt or owner["Generation"] < 1 or not owner["Holder"]
                or target["UID"] != meta["uid"] or target["Name"] != "borealis"
                or not target["Revision"] or target["Revision"] == meta["resourceVersion"]
                or bound != dict(stamp["From"], Operation=self.operation, Epoch=stamp["From"]["Epoch"]+2, Closed=False)
                or node["metadata"]["name"] != self.node or node["metadata"]["uid"] != self.uid
                or node["metadata"].get("deletionTimestamp")
                or node["metadata"]["labels"].get("borealis.io/engine-node") != "true"
                or [c["status"] for c in node["status"]["conditions"] if c["type"] == "Ready"] != ["True"]):
            raise RuntimeError("prepared peer projection changed")
        self.pin = pin

    def stage(self, images, network, incumbent, legacy):
        if network != b"local" or incumbent != staged_site_worker_image(images):
            raise RuntimeError("prepared peer requires the verified local worker policy")
        recipes = runpy.run_path(str(pathlib.Path(__file__).with_name("render-first-host.py")))
        templates, _ = recipes["workload_templates"](images, self.release, self.revision, self.k3s)
        layout = permanent_layout(templates, self.node, self.revision, images, network, self.installation,
                                  True, peer=self, incumbent=incumbent, legacy_login_image=legacy)
        # Observe every collision before the first submission. A concurrent
        # create then fails atomically. An uncertain attempt returns to native
        # settlement, never to a force-apply or adoption by matching name.
        names = ["deployment/" + name(role, self.node)
                 for role in layout for name in (deployment_name, candidate_deployment_name)]
        if kubectl("-n", NAMESPACE, "get", *names, "--ignore-not-found", "-o", "name").strip():
            raise RuntimeError("prepared workload already present, reconcile original action")
        # A joining host has no SQL membership yet. Stage the complete
        # layout without starting consumers. Candidate health is a separate
        # mandatory gate and cannot pass on dormant Deployments.
        created = {}
        for role, manifest in layout.items():
            manifest["spec"]["replicas"] = 0
            self.check()
            obj = json.loads(kubectl("create", "--field-manager=borealis-node-workloads", "-f", "-", "-o", "json",
                                    stdin=json.dumps(manifest)))
            created[role] = self.identify(obj, role, manifest)
        # Re-read each created UID. Do not adopt a replacement by name.
        for role, manifest in layout.items():
            obj = load_json("deployment/" + manifest["metadata"]["name"])
            if self.identify(obj, role, manifest) != created[role]:
                raise RuntimeError("prepared candidate changed during staging")
        self.check()

    def identify(self, obj, role, manifest):
        verify_permanent_workload(obj, role, self.node, True)
        meta, spec = obj["metadata"], obj["spec"]
        pod, expected = spec["template"]["spec"], manifest["spec"]["template"]["spec"]
        if role == "borealis-cluster-controller":
            voter_projection(pod, expected=False, enabled=False)
        def placement(p):
            return (p.get("serviceAccountName", "default"), p.get("nodeName"), p.get("nodeSelector", {}),
                    p.get("affinity", {}), p.get("hostNetwork", False), p.get("hostPID", False),
                    p.get("hostIPC", False), p.get("automountServiceAccountToken"), p.get("schedulingGates", []),
                    p.get("schedulerName", "default-scheduler"))

        def volumes(p):
            items = copy.deepcopy(p.get("volumes", []))
            for volume in items:
                for kind in ("projected", "secret", "configMap", "downwardAPI"):
                    if kind in volume:
                        volume[kind].setdefault("defaultMode", 0o644)
                if "hostPath" in volume:
                    volume["hostPath"].setdefault("type", "")
            return items

        def commands(p):
            def bindings(c):
                fields = copy.deepcopy(c.get("env", []))
                for field in fields:
                    if field.get("value") == "":
                        field.pop("value")
                    ref = field.get("valueFrom", {}).get("fieldRef")
                    if ref is not None:
                        ref.setdefault("apiVersion", "v1")
                return fields
            return [(c["name"], c["image"], c.get("command", []), c.get("args", []),
                     bindings(c), c.get("envFrom", []), c.get("volumeMounts", []),
                     c.get("securityContext", {}))
                    for c in [*p.get("initContainers", []), *p["containers"]]]

        if (meta["annotations"].get("borealis.io/prepared-member") != self.binding
                or meta["annotations"].get("borealis.io/revision") != self.revision
                or not re.fullmatch(r"[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}", meta["uid"])
                or meta["generation"] != 1 or spec["replicas"] != manifest["spec"]["replicas"]
                or spec["selector"] != manifest["spec"]["selector"]
                or placement(pod) != placement(expected) or commands(pod) != commands(expected)
                or volumes(pod) != volumes(expected) or pod.get("ephemeralContainers")):
            raise RuntimeError("prepared candidate binding changed")
        return meta["uid"]


class DirectRollout:
    """Corroborate the private manager's observation from named live objects.

    A selector can only restrict this operation. It cannot substitute for the
    pinned development manifest, original projection or current Node identity.
    """
    def __init__(self, selector, node, revision, manifest, images):
        installation, projection, uid, address = selector.split(",")
        identity = r"[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}"
        ip = ipaddress.IPv4Address(address)
        if (not all(re.fullmatch(identity, v) for v in (installation, projection, uid))
                or len({installation, projection, uid}) != 3 or not any(ip in ipaddress.IPv4Network(net)
                       for net in ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"))):
            raise RuntimeError("invalid direct member identity")
        if (manifest.parent != pathlib.Path("/etc/borealis") or not re.fullmatch(
                r"image-manifest-dev-[0-9a-f]{64}\.json", manifest.name) or manifest.is_symlink()):
            raise RuntimeError("private image inventory required")
        raw = json.loads(manifest.read_text(encoding="utf-8"))
        if manifest.name != f"image-manifest-{raw.get('release')}.json":
            raise RuntimeError("private rollout binding changed")
        verify_private_images(raw, revision, raw.get("release"), images)
        self.node, self.installation, self.address = node, installation, address
        self.projection, self.uid = projection, uid
        self.check()

    def check(self):
        cluster = load_json("borealiscluster.engine.borealis.io/borealis")
        node = load_json("node/" + self.node)
        if not cluster or not node:
            raise RuntimeError("missing direct placement evidence")
        meta, spec = cluster["metadata"], cluster["spec"]
        ann = meta["annotations"]
        bound = json.loads(ann["engine.borealis.io/write-closure"])
        if (meta.get("deletionTimestamp") or meta["uid"] != self.projection
                or cluster["kind"] != "BorealisCluster" or cluster["apiVersion"] != "engine.borealis.io/v1alpha1"
                or meta["name"] != "borealis" or meta["namespace"] != NAMESPACE
                or spec.get("accessMode") != "Direct" or "clusterVIP" in spec
                or spec["activeSize"] != 1 or spec["desiredSize"] != 1
                or spec["releaseChannel"] != "development"
                or not all(re.fullmatch(r"sha256:[0-9a-f]{64}", ann[key])
                           for key in ("engine.borealis.io/initial-owner", "borealis.io/initial-completion"))
                or bound["Projection"] != self.projection or bound["Installation"] != self.installation
                or bound["Epoch"] != 1 or bound["Closed"] is not False or not bound["System"]
                or node["metadata"]["name"] != self.node or node["metadata"]["uid"] != self.uid
                or node["metadata"].get("deletionTimestamp")
                or node["metadata"]["labels"].get("borealis.io/engine-node") != "true"
                or [c["status"] for c in node["status"]["conditions"] if c["type"] == "Ready"] != ["True"]
                or [item["address"] for item in node["status"]["addresses"]
                    if item["type"] == "InternalIP"] != [self.address]):
            raise RuntimeError("direct member changed or unavailable")

    def verify(self, obj, role, *, candidate=False):
        name = verify_permanent_workload(obj, role, self.node, candidate)
        meta = obj["metadata"]
        if role in {"api-backend", "borealis-cluster-controller", "job-scheduler", "borealis-operator"}:
            if role == "borealis-cluster-controller":
                voter_projection(obj["spec"]["template"]["spec"], expected=not candidate, enabled=not candidate)
            container, = obj["spec"]["template"]["spec"]["containers"]
            expected = {"BOREALIS_INSTALLATION_ID": self.installation, "BOREALIS_PROCESS_ROLE": role,
                        "BOREALIS_ENGINE_SOURCE_SHA": meta["annotations"]["borealis.io/revision"]}
            if role == "borealis-operator":
                expected["BOREALIS_ENGINE_DIRECT_EDGE_IP"] = self.address
            if role in {"api-backend", "borealis-operator"}:
                expected["BOREALIS_CLUSTER_EDGE_VIP"] = ""
            for key, required in expected.items():
                entries = [e for e in container["env"] if e.get("name") == key]
                if len(entries) != 1 or entries[0].get("value", "") != required or "valueFrom" in entries[0]:
                    raise RuntimeError(f"disputed direct binding for {name}")


def reconcile_one(
    base: str, service: str, node: str, revision: str, images: dict[str, str], candidate: bool,
    *, network: bytes | None = None, incumbent: str | None = None, previous: str | None = None, legacy_login_image: str = "",
    withdrawn_uid: str | None = None, direct: DirectRollout | None = None,
) -> str:
    active_name = deployment_name(base, node)
    name = candidate_deployment_name(base, node) if candidate else active_name
    active = load_json(f"deployment/{active_name}")
    if direct:
        if not candidate or direct.node != node:
            raise RuntimeError("only the bound candidate may be staged")
        current = kubectl("-n", NAMESPACE, "get", f"deployment/{name}", "--ignore-not-found", "-o", "json")
        existing = json.loads(current) if current.strip() else None
    else:
        existing = load_json(f"deployment/{name}") if candidate else active
    # Only the direct generation owns permanent templates from first boot.
    # Older deployments still require the generic template refreshed by Engine.sh.
    if direct:
        direct.check()
        direct.verify(active, base)
        if existing:
            direct.verify(existing, base, candidate=True)
        source = active
    else:
        source = load_json(f"deployment/{base}") or active
    if not source:
        raise RuntimeError(f"required deployment template {base} does not exist")
    manifest = render_node_manifest(base, service, node, revision, images, candidate, source, name,
                                    existing, active, network, incumbent, previous, legacy_login_image, withdrawn_uid,
                                    vip="" if direct else None)
    spec = manifest["spec"]
    if direct and base in {"api-backend", "job-scheduler", "borealis-operator", "borealis-cluster-controller"}:
        if base == "borealis-cluster-controller":
            voter_projection(spec["template"]["spec"], expected=True, enabled=False)
        container = spec["template"]["spec"]["containers"][0]
        set_container_environment(container, "BOREALIS_ENGINE_SOURCE_SHA", revision)
        if base == "borealis-operator":
            # The protected operator independently checks the scheduler's selected
            # image. The existing allowlist handoff remains in force.
            set_container_environment(container, "BOREALIS_SITE_WORKER_IMAGE", staged_site_worker_image(images))
    kubectl(
        "apply",
        "--server-side",
        "--force-conflicts",
        "--field-manager=borealis-node-workloads",
        "-f",
        "-",
        stdin=json.dumps(manifest),
    )
    if spec["replicas"] > 0:
        kubectl("-n", NAMESPACE, "rollout", "status", f"deployment/{name}", "--timeout=10m")
    return name


def render_node_manifest(base, service, node, revision, images, candidate, source, name,
                         existing, active, network, incumbent, previous, legacy_login_image, withdrawn_uid,
                         *, vip=None, catalog=None):
    manifest = {
        "apiVersion": "apps/v1",
        "kind": "Deployment",
        "metadata": clean_metadata(source.get("metadata") or {}, name, node, revision, base, candidate),
        "spec": copy.deepcopy(source.get("spec") or {}),
    }
    if withdrawn_uid:
        if (not active or not withdrawn_initial_template(active, base, node, revision)
                or active["metadata"]["uid"] != withdrawn_uid):
            raise RuntimeError(f"{name}: withdrawn deployment changed before initialization")
        # Use the fresh read, not the earlier inventory version, as the write precondition.
        manifest["metadata"]["resourceVersion"] = active["metadata"]["resourceVersion"]
    spec = manifest["spec"]
    # Host-port candidates cannot run beside active workload on same node.
    # Keep both stopped during normal candidate staging. Traefik receives bounded
    # stop/start health handoff during promotion; WireGuard remains stopped until
    # active owner-aware workload is replaced.
    spec["replicas"] = 0 if base in HOST_PORT_DEPLOYMENTS and candidate else 1
    spec["revisionHistoryLimit"] = 2
    existing_selector = copy.deepcopy(
        (((existing or {}).get("spec") or {}).get("selector") or {}).get("matchLabels") or {}
    )
    selector = existing_selector or copy.deepcopy((spec.get("selector") or {}).get("matchLabels") or {})
    if not existing_selector:
        selector["borealis.io/engine-node"] = node
        selector[CANDIDATE_LABEL] = "true" if candidate else "false"
        selector[TRAFFIC_LABEL] = "candidate" if candidate else "active"
        selector["app.kubernetes.io/name"] = f"{base}-candidate" if candidate else base
    spec["selector"] = {"matchLabels": selector}
    template = spec.setdefault("template", {})
    template_metadata = template.setdefault("metadata", {})
    template_labels = copy.deepcopy(template_metadata.get("labels") or {})
    template_labels["borealis.io/engine-node"] = node
    template_labels["borealis.io/node-workload"] = "true"
    template_labels[CANDIDATE_LABEL] = "true" if candidate else "false"
    template_labels[TRAFFIC_LABEL] = "candidate" if candidate else "active"
    template_labels["app.kubernetes.io/name"] = f"{base}-candidate" if candidate else base
    if base == "api-backend" or (base == "job-scheduler" and not candidate):
        template_labels["borealis.io/aegis-peer"] = "true"
    else:
        template_labels.pop("borealis.io/aegis-peer", None)
    template_labels.update(selector)
    template_metadata["labels"] = template_labels
    template_annotations = copy.deepcopy(template_metadata.get("annotations") or {})
    template_annotations["borealis.io/revision"] = revision
    template_metadata["annotations"] = template_annotations
    pod_spec = template.setdefault("spec", {})
    pod_spec.pop("nodeName", None)
    pod_spec["affinity"] = required_node_affinity(node, pod_spec.get("affinity"))
    image = images.get(service)
    if not image:
        raise RuntimeError(f"immutable image missing for {service}")
    containers = pod_spec.get("containers") or []
    if not containers:
        raise RuntimeError(f"deployment {base} has no containers")
    enforce_startup_liveness_guard(base, template_annotations, containers)
    for container in containers:
        container["image"] = image
        container["imagePullPolicy"] = "IfNotPresent"
    if base in {"api-backend", "borealis-cluster-controller"}:
        mount_cluster_scratch(pod_spec, containers[0])
        mount_development_catalog(pod_spec, containers[0], (development_catalog_enabled() if catalog is None else catalog))
    if base in ("api-backend", "traefik-edge"):
        if (network or edge_network_mode()) == b"local":
            mount_local_tls(pod_spec, base)
        elif base == "traefik-edge":
            pod_spec["serviceAccountName"] = "borealis-public-edge"
            pod_spec["automountServiceAccountToken"] = True
            set_container_environment(containers[0], "BOREALIS_CLUSTER_PUBLIC_TLS", "1")
            set_container_environment(containers[0], "BOREALIS_ACME_EMAIL", "")
    if base == "webui-frontend" and candidate:
        enforce_webui_production_candidate(pod_spec, containers[0])
    if base in SITE_WORKER_IMAGE_ENV:
        # The standalone template can name a host-local build unavailable on joined nodes.
        set_container_environment(containers[0], SITE_WORKER_IMAGE_ENV[base], worker_image_policy(base, images, incumbent))
    if base == "borealis-operator":
        set_container_environment(containers[0], "BOREALIS_LEGACY_WORKER_LOGIN_IMAGE", legacy_login_image)
        set_container_environment(containers[0], "BOREALIS_CLUSTER_EDGE_VIP", (cluster_virtual_ip() if vip is None else vip))
    if base in ("api-backend", "borealis-operator", "job-scheduler"):
        set_container_environment(containers[0], "BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "1")
    if base == "job-scheduler":
        set_container_environment(containers[0], "BOREALIS_STAGED_SITE_WORKER_IMAGE", staged_site_worker_image(images))
        set_container_environment(containers[0], "BOREALIS_PREVIOUS_SITE_WORKER_IMAGE", previous or incumbent or "")
        set_container_environment(containers[0], "BOREALIS_SCHEDULER_LEADERSHIP_ELIGIBLE", "false" if candidate else "true")
    if base == "borealis-cluster-controller":
        # Older generic templates retain the previous stock CPU ceiling.
        limits = (containers[0].get("resources") or {}).get("limits") or {}
        if limits.get("cpu") == "500m":
            limits["cpu"] = "1500m"
        set_container_environment(containers[0], "BOREALIS_CLUSTER_CONTROLLER_ELIGIBLE", "false" if candidate else "true")
        set_container_environment(containers[0], "BOREALIS_CLUSTER_ACTION_IMAGE", image)
    if base == "api-backend":
        set_container_environment(containers[0], "BOREALIS_API_BACKGROUND_LOOPS", "0" if candidate else "1")
    if base in ("api-backend", "borealis-cluster-controller"):
        # Identity custody binds this actual Pod/Node, never copied literal
        # values from another member's runtime template.
        identity_fields = {
            "BOREALIS_ENGINE_NODE_NAME": "spec.nodeName",
        }
        if base == "api-backend":
            identity_fields.update(BOREALIS_ENGINE_POD_NAME="metadata.name", BOREALIS_ENGINE_POD_UID="metadata.uid")
        environment = containers[0].setdefault("env", [])
        environment[:] = [entry for entry in environment if entry.get("name") not in identity_fields]
        environment.extend({"name": name, "valueFrom": {"fieldRef": {"apiVersion": "v1", "fieldPath": field}}}
                           for name, field in identity_fields.items())
    if base in {"api-backend", "wireguard-tunnel"}:
        cluster_vip = (cluster_virtual_ip() if vip is None else vip)
        set_container_environment(containers[0], "BOREALIS_CLUSTER_EDGE_VIP", cluster_vip)
        mount_shared_wireguard_keys(base, pod_spec, containers[0])
    if base == "api-backend":
        volumes = pod_spec.setdefault("volumes", [])
        volumes[:] = [volume for volume in volumes if volume.get("name") not in {"agent-artifacts", "agent-publisher"}]
        volumes.append({"name": "agent-artifacts", "persistentVolumeClaim": {"claimName": "borealis-agent-artifacts"}})
        volumes.append({"name": "agent-publisher", "configMap": {"name": AGENT_PUBLISHER, "optional": True,
                        "items": [{"key": "agent_artifact.json", "path": "agent_artifact.json"}]}})
        set_container_environment(containers[0], "BOREALIS_CLUSTER_AGENT_ARTIFACT_PATH",
                                  AGENT_PUBLISHER_DIR + "/agent_artifact.json")
        mounts = containers[0].setdefault("volumeMounts", [])
        mounts[:] = [mount for mount in mounts if mount.get("name") not in {"agent-artifacts", "agent-publisher"}]
        mounts.append({"name": "agent-publisher", "mountPath": AGENT_PUBLISHER_DIR, "readOnly": True})
        mounts.append({"name": "agent-artifacts", "mountPath": "/opt/Borealis/Engine/Services/api-backend/cache/AgentUpdates"})
    if base in ("api-backend", "job-scheduler"):
        configure_aegis_peer(pod_spec, enabled=base == "api-backend" or not candidate)
    if base in HOST_PORT_DEPLOYMENTS:
        spec["minReadySeconds"] = max(15, int(spec.get("minReadySeconds") or 0))
        spec["strategy"] = {"type": "Recreate"}
    else:
        spec["minReadySeconds"] = max(15, int(spec.get("minReadySeconds") or 0))
        spec["strategy"] = {"type": "RollingUpdate", "rollingUpdate": {"maxUnavailable": 0, "maxSurge": 1}}
    return manifest


def initial_node_layout(templates, node, revision, images, network, *, installation, direct_ip, private_catalog=False):
    """Render release templates without generic replica defaults or apply.

    The installer may create only the final controller. All remaining objects
    belong to the claimed controller, subject to the setup and unlock gates.
    Private releases require the existing local catalog opt-in. Check it once
    before rendering either consumer, never in the initializer.
    """
    if type(private_catalog) is not bool or (private_catalog and not development_catalog_enabled()):
        raise ValueError("private release requires a verified local catalog")
    if not re.fullmatch(r"[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}", installation):
        raise ValueError("invalid installation identity")
    address = ipaddress.IPv4Address(direct_ip)
    if (not isinstance(direct_ip, str) or str(address) != direct_ip or address.is_loopback
            or not any(address in ipaddress.IPv4Network(net) for net in ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"))):
        raise ValueError("invalid direct edge address")
    return permanent_layout(templates, node, revision, images, network, installation, private_catalog, direct_ip=direct_ip)


def permanent_layout(templates, node, revision, images, network, installation, private_catalog,
                     *, direct_ip=None, peer=None, incumbent=None, legacy_login_image=""):
    candidate = peer is not None
    if candidate == bool(direct_ip):
        raise ValueError("ambiguous permanent placement")
    if (not NODE_RE.fullmatch(node) or not SHA_RE.fullmatch(revision) or network not in (b"local", b"public")
            or set(templates) != set(DEPLOYMENT_SERVICES)):
        raise ValueError("incomplete first member inputs")
    if "@sha256:" not in staged_site_worker_image(images):
        raise ValueError("Site Worker digest required")
    layout = {}
    for base, service in DEPLOYMENT_SERVICES.items():
        source = templates[base]
        meta, spec = source["metadata"], source["spec"]
        pod = spec["template"]["spec"]
        if (source.get("kind") != "Deployment" or source.get("apiVersion") != "apps/v1"
                or meta.get("namespace") != NAMESPACE or meta.get("name") != base
                or set(meta) - {"name", "namespace", "labels", "annotations"}
                or "status" in source or spec["selector"].get("matchExpressions")
                or spec["selector"]["matchLabels"].get("app.kubernetes.io/name") != base
                or "nodeName" in pod
                or len(pod["containers"]) != 1 or not pod["containers"][0].get("readinessProbe")
                or pod.get("initContainers")):
            raise ValueError(f"{base}: expected unbound release template")
        if not re.fullmatch(r"(?:docker\.io/)?borealis-engine/" + re.escape(service)
                            + r"@sha256:[0-9a-f]{64}", images.get(service, "")):
            raise ValueError(f"{base}: missing verified image")
        # Never delegate a bootstrap role whose template also requires an
        # unavailable peer, custom scheduler, external gate or extra node label.
        affinity = pod.get("affinity", {})
        required = "requiredDuringSchedulingIgnoredDuringExecution"
        selector = {"borealis.io/engine-node": "true"} if base == "wireguard-tunnel" else {}
        if (pod.get("nodeSelector", {}) != selector or pod.get("schedulingGates")
                or pod.get("schedulerName", "default-scheduler") != "default-scheduler"
                or any(affinity.get(key, {}).get(required) for key in ("podAffinity", "podAntiAffinity"))
                or any(c.get("whenUnsatisfiable") != "ScheduleAnyway" for c in pod.get("topologySpreadConstraints", []))):
            raise ValueError(f"{base}: unexpected placement constraint")
        constraints = affinity.get("nodeAffinity", {}).get(required)
        expected = {}
        if base in {"api-backend", "job-scheduler", "remote-desktop-guacd", "webui-frontend", "traefik-edge"}:
            expected["borealis.io/application-state"] = "active"
        if base == "job-scheduler":
            expected["borealis.io/scheduler-eligible"] = "true"
        if base == "traefik-edge":
            expected["borealis.io/edge-eligible"] = "true"
        terms = (constraints or {}).get("nodeSelectorTerms", [])
        predicates = terms[0].get("matchExpressions", []) if terms else []
        if (len(terms) != int(bool(expected)) or len(predicates) != len(expected)
                or any(t.get("matchFields") for t in terms)
                or {p["key"]: p["values"] for p in predicates if p["operator"] == "In"}
                != {key: [value] for key, value in expected.items()}):
            raise ValueError(f"{base}: unexpected placement constraint")
        name = (candidate_deployment_name if candidate else deployment_name)(base, node)
        layout[base] = render_node_manifest(base, service, node, revision, images, candidate, source,
                                            name, None, None, network, incumbent, incumbent, legacy_login_image, None,
                                            vip=peer.vip if candidate else "", catalog=private_catalog)
        if candidate:
            layout[base]["metadata"]["annotations"]["borealis.io/prepared-member"] = peer.binding
        private_database_projection(layout[base]["spec"]["template"]["spec"], base, initialize=True)
        if base == "borealis-cluster-controller":
            voter_projection(layout[base]["spec"]["template"]["spec"], expected=False, enabled=not candidate)
        if base == "api-backend":
            api = layout[base]["spec"]["template"]["spec"]["containers"][0]
            sources = [v.get("value") for v in api.get("env", []) if v.get("name") == "BOREALIS_ENGINE_SOURCE_SHA"]
            if sources != [revision]:
                raise ValueError("API source revision mismatch")
            set_container_environment(api, "BOREALIS_API_BACKGROUND_LOOPS", "0")
        if base in {"api-backend", "job-scheduler", "borealis-operator", "borealis-cluster-controller"}:
            container = layout[base]["spec"]["template"]["spec"]["containers"][0]
            fields = {"BOREALIS_ENGINE_NODE_NAME": "spec.nodeName", "BOREALIS_ENGINE_POD_NAME": "metadata.name",
                      "BOREALIS_ENGINE_POD_UID": "metadata.uid"}
            env = container.setdefault("env", [])
            env[:] = [item for item in env if item.get("name") not in fields]
            env.extend({"name": key, "valueFrom": {"fieldRef": {"apiVersion": "v1", "fieldPath": value}}}
                       for key, value in fields.items())
            set_container_environment(container, "BOREALIS_PROCESS_ROLE", base)
            set_container_environment(container, "BOREALIS_INSTALLATION_ID", installation)
            set_container_environment(container, "BOREALIS_ENGINE_SOURCE_SHA", revision)
            if base == "borealis-operator":
                if not candidate:
                    set_container_environment(container, "BOREALIS_ENGINE_DIRECT_EDGE_IP", direct_ip)
                set_container_environment(container, "BOREALIS_SITE_WORKER_IMAGE", staged_site_worker_image(images))
        if predicates and not candidate:
            affinity = layout[base]["spec"]["template"]["spec"]["affinity"]["nodeAffinity"]
            term = affinity["requiredDuringSchedulingIgnoredDuringExecution"]["nodeSelectorTerms"][0]
            term["matchExpressions"].extend(copy.deepcopy(predicates))
    return layout


def promotion_selector(
    base: str, node: str, candidate: dict[str, Any], active: dict[str, Any] | None
) -> dict[str, str]:
    selector_source = active if active else candidate
    selector = copy.deepcopy(((selector_source.get("spec") or {}).get("selector") or {}).get("matchLabels") or {})
    if not selector:
        raise RuntimeError(f"promotion source for {deployment_name(base, node)} lacks immutable selector")
    if active:
        # Deployment selectors are immutable. Existing active workload keeps
        # exact selector; promoted pod labels are made to satisfy it below.
        return selector
    selector["app.kubernetes.io/name"] = base
    selector["borealis.io/engine-node"] = node
    selector["borealis.io/node-workload"] = "true"
    selector[CANDIDATE_LABEL] = "false"
    selector[TRAFFIC_LABEL] = "active"
    return selector


def enforce_wireguard_promotion_readiness(container: dict[str, Any]) -> None:
    """Keep pinned pre-standby-probe images ready while safely fenced."""
    probe = copy.deepcopy(container.get("readinessProbe") or {})
    probe["exec"] = {
        "command": [
            "sh",
            "-ec",
            """status="$(borealis-wireguard-control-client status)"
if printf '%s\\n' "${status}" | grep -Fq '"stdout":"standby"'; then
  if ip link show dev "${BOREALIS_WIREGUARD_INTERFACE:-borealis-wg}" >/dev/null 2>&1; then
    printf 'Standby WireGuard interface remains active.\\n' >&2
    exit 1
  fi
  exit 0
fi
exec borealis-wireguard-healthcheck""",
        ]
    }
    container["readinessProbe"] = probe


def refresh_generic_template_images(base: str, promoted_manifest: dict[str, Any], revision: str) -> None:
    generic = load_json(f"deployment/{base}")
    if not generic:
        raise RuntimeError(f"generic deployment {base} does not exist")
    generic_spec = generic.get("spec") or {}
    if generic_spec.get("replicas") != 0:
        raise RuntimeError(f"generic deployment {base} must remain at zero replicas")
    resource_version = str((generic.get("metadata") or {}).get("resourceVersion") or "")
    if not resource_version:
        raise RuntimeError(f"generic deployment {base} lacks resource version")
    generic_containers = (((generic_spec.get("template") or {}).get("spec") or {}).get("containers") or [])
    promoted_containers = (
        ((((promoted_manifest.get("spec") or {}).get("template") or {}).get("spec") or {}).get("containers") or [])
    )
    promoted_images = {
        str(container.get("name") or ""): str(container.get("image") or "")
        for container in promoted_containers
        if container.get("name")
    }
    image_patch = []
    for container in generic_containers:
        name = str(container.get("name") or "")
        image = promoted_images.get(name, "")
        if not name or not image or not ("@sha256:" in image or re.search(r":sha-[0-9a-f]{12,64}$", image)):
            raise RuntimeError(f"generic deployment {base} container images do not match promoted workload")
        image_patch.append({"name": name, "image": image})
    if not image_patch:
        raise RuntimeError(f"generic deployment {base} has no containers")
    patch = {
        "metadata": {
            "resourceVersion": resource_version,
            "annotations": {"borealis.io/revision": revision},
        },
        "spec": {
            "template": {
                "metadata": {"annotations": {"borealis.io/revision": revision}},
                "spec": {"containers": image_patch},
            }
        },
    }
    output = kubectl(
        "-n",
        NAMESPACE,
        "patch",
        f"deployment/{base}",
        "--type=strategic",
        "-p",
        json.dumps(patch, sort_keys=True),
        "-o",
        "json",
    )
    try:
        updated = json.loads(output)
    except json.JSONDecodeError as exc:
        raise RuntimeError(f"generic deployment {base} patch returned invalid state") from exc
    updated_spec = updated.get("spec") or {}
    updated_annotations = (updated.get("metadata") or {}).get("annotations") or {}
    updated_template = updated_spec.get("template") or {}
    updated_template_annotations = (updated_template.get("metadata") or {}).get("annotations") or {}
    updated_containers = ((updated_template.get("spec") or {}).get("containers") or [])
    updated_images = {
        str(container.get("name") or ""): str(container.get("image") or "")
        for container in updated_containers
        if container.get("name")
    }
    expected_images = {item["name"]: item["image"] for item in image_patch}
    if (
        updated_spec.get("replicas") != 0
        or updated_annotations.get("borealis.io/revision") != revision
        or updated_template_annotations.get("borealis.io/revision") != revision
        or updated_images != expected_images
    ):
        raise RuntimeError(f"generic deployment {base} patch did not converge")


PROMOTED_TEMPLATE = "borealis.io/promoted-template-sha256"


def promoted_template_hash(active: dict, base: str) -> str:
    template = copy.deepcopy(active["spec"]["template"])
    if base in SITE_WORKER_IMAGE_ENV:
        for c in template["spec"]["containers"]:
            if c["name"] == base:
                c["env"] = [e for e in c.get("env", []) if e["name"] != SITE_WORKER_IMAGE_ENV[base]]
    value = [active["metadata"]["uid"], active["metadata"]["annotations"]["borealis.io/revision"], template]
    return hashlib.sha256(json.dumps(value, sort_keys=True, separators=(",", ":")).encode()).hexdigest()


def promote_one(base: str, node: str, expected_revision: str, images: dict[str, str], *, network: bytes | None = None, incumbent: str | None = None, legacy_login_image: str = "", direct: DirectRollout | None = None) -> str:
    active_name = deployment_name(base, node)
    candidate_name = candidate_deployment_name(base, node)
    candidate = load_json(f"deployment/{candidate_name}")
    active = load_json(f"deployment/{active_name}")
    if candidate and "borealis.io/prepared-member" in candidate["metadata"].get("annotations", {}):
        raise RuntimeError("prepared peer requires authenticated activation")
    if direct:
        direct.check()
        direct.verify(active, base)
        if candidate:
            direct.verify(candidate, base, candidate=True)
            container, = candidate["spec"]["template"]["spec"]["containers"]
            if container["image"] != images[DEPLOYMENT_SERVICES[base]]:
                raise RuntimeError(f"candidate image changed for {base}")
    if not candidate:
        # Candidates are removed after the active rollout and generic-template
        # refresh. Replaying promotion must be able to finish a later cohort
        # handoff without repeating a successful host-port replacement.
        if (not active or kubectl("-n", NAMESPACE, "get", f"deployment/{candidate_name}", "--ignore-not-found",
                                  "-o", "name").strip()):
            raise RuntimeError(f"candidate deployment missing or unreadable for {base} on {node}")
        meta = active["metadata"]
        template = active["spec"]["template"]
        labels = template["metadata"].get("labels", {})
        if (meta.get("annotations", {}).get("borealis.io/revision") != expected_revision
                or template["metadata"].get("annotations", {}).get("borealis.io/revision") != expected_revision
                or labels.get("app.kubernetes.io/name") != base or labels.get("borealis.io/engine-node") != node
                or labels.get(CANDIDATE_LABEL) != "false" or labels.get(TRAFFIC_LABEL) != "active"
                or active["spec"].get("replicas") != 1 or meta.get("deletionTimestamp")):
            raise RuntimeError(f"missing candidate without a promoted {base} on {node}")
        if meta.get("annotations", {}).get(PROMOTED_TEMPLATE) != promoted_template_hash(active, base):
            raise RuntimeError(f"missing or changed verified promotion for {active_name}")
        kubectl("-n", NAMESPACE, "rollout", "status", f"deployment/{active_name}", "--timeout=5m")
        service = DEPLOYMENT_SERVICES[base]
        selected = images[service]
        if "@sha256:" not in selected:
            repository = selected.rsplit(":sha-", 1)[0]
            if repository == f"borealis-engine/{service}":
                repository = f"docker.io/borealis-engine/{service}"
            selected = repository + "@" + local_image_digest(selected)
        verify_running_images(node, [base], {service: selected})
        if direct:
            return active_name
        generic = json.loads(kubectl("-n", NAMESPACE, "get", f"deployment/{base}", "-o", "json"))
        def role_images(obj):
            return {c["name"]: c["image"] for c in obj["spec"]["template"]["spec"]["containers"]}

        if (generic["spec"].get("replicas") != 0
                or generic["metadata"].get("annotations", {}).get("borealis.io/revision") != expected_revision
                or generic["spec"]["template"]["metadata"].get("annotations", {}).get("borealis.io/revision") != expected_revision
                or role_images(generic) != role_images(active)):
            raise RuntimeError(f"generic {base} differs from its promoted template")
        return active_name
    revision = str(((candidate.get("metadata") or {}).get("annotations") or {}).get("borealis.io/revision") or "")
    if not SHA_RE.fullmatch(revision):
        raise RuntimeError(f"candidate deployment {candidate_name} lacks pinned revision")
    if revision != expected_revision:
        raise RuntimeError(f"candidate deployment {candidate_name} does not match requested revision")
    manifest = {
        "apiVersion": "apps/v1",
        "kind": "Deployment",
        "metadata": clean_metadata(candidate.get("metadata") or {}, active_name, node, revision, base, False),
        "spec": copy.deepcopy(candidate.get("spec") or {}),
    }
    spec = manifest["spec"]
    existing_selector = promotion_selector(base, node, candidate, active)
    spec["selector"] = {"matchLabels": existing_selector}
    replicas = 1
    spec["replicas"] = replicas
    template = spec.setdefault("template", {})
    template_labels = copy.deepcopy((template.setdefault("metadata", {})).get("labels") or {})
    template_labels.update(existing_selector)
    template_labels["app.kubernetes.io/name"] = base
    template_labels["borealis.io/engine-node"] = node
    template_labels["borealis.io/node-workload"] = "true"
    template_labels[CANDIDATE_LABEL] = "false"
    template_labels[TRAFFIC_LABEL] = "active"
    template["metadata"]["labels"] = template_labels
    if base in SITE_WORKER_IMAGE_ENV:
        containers = template["spec"].get("containers", [])
        expected = {"name": SITE_WORKER_IMAGE_ENV[base], "value": worker_image_policy(base, images, incumbent)}
        env = containers[0].get("env", []) if containers else []
        entries = [entry for entry in env if entry.get("name") == expected["name"]]
        if entries != [expected]:
            raise RuntimeError(f"restage {base} with the selected site-worker image before promotion")
        equivalent = equivalent_worker_for_retirement(incumbent, staged_site_worker_image(images))
        set_container_environment(containers[0], "BOREALIS_EQUIVALENT_SITE_WORKER_IMAGE", equivalent)
    if base in ("api-backend", "traefik-edge") and (network or edge_network_mode()) == b"local":
        # A candidate staged by an older renderer could serve or distribute
        # a host-local identity. Reject it before changing the active workload.
        desired = copy.deepcopy(template["spec"])
        mount_local_tls(desired, base)
        if desired != template["spec"]:
            raise RuntimeError(f"restage the Local HTTPS candidate for {base} before promotion")
    if base == "borealis-operator":
        set_container_environment(containers[0], "BOREALIS_LEGACY_WORKER_LOGIN_IMAGE", legacy_login_image)
        set_container_environment(containers[0], "BOREALIS_CLUSTER_EDGE_VIP", "" if direct else cluster_virtual_ip())
    if base in ("api-backend", "borealis-operator", "job-scheduler"):
        containers = ((template.get("spec") or {}).get("containers") or [])
        if not containers:
            raise RuntimeError(f"candidate deployment {candidate_name} has no {base} container")
        set_container_environment(containers[0], "BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "1")
    if base == "api-backend":
        template["metadata"]["labels"]["borealis.io/aegis-peer"] = "true"
        set_container_environment(containers[0], "BOREALIS_API_BACKGROUND_LOOPS", "1")
    if base == "job-scheduler":
        template["metadata"]["labels"]["borealis.io/aegis-peer"] = "true"
        configure_aegis_peer(template["spec"])
        set_container_environment(containers[0], "BOREALIS_STAGED_SITE_WORKER_IMAGE", staged_site_worker_image(images))
        set_container_environment(containers[0], "BOREALIS_PREVIOUS_SITE_WORKER_IMAGE", incumbent or "")
        set_container_environment(containers[0], "BOREALIS_SCHEDULER_LEADERSHIP_ELIGIBLE", "true")
    if base == "borealis-cluster-controller":
        containers = ((template.get("spec") or {}).get("containers") or [])
        if not containers:
            raise RuntimeError(f"candidate deployment {candidate_name} has no cluster controller container")
        if direct:
            voter_projection(template["spec"], expected=False, enabled=True)
        set_container_environment(containers[0], "BOREALIS_CLUSTER_CONTROLLER_ELIGIBLE", "true")
    if base == "traefik-edge":
        # Candidate and active Traefik cannot bind same host ports. Stop active,
        # run isolated candidate through readiness/min-ready soak, then stop it
        # before applying active target. Restore old active workload when
        # candidate fails before target manifest is committed.
        active_replicas = int(((active or {}).get("spec") or {}).get("replicas") or 0)
        if active_replicas > 0:
            kubectl("-n", NAMESPACE, "scale", f"deployment/{active_name}", "--replicas=0")
            kubectl("-n", NAMESPACE, "rollout", "status", f"deployment/{active_name}", "--timeout=5m")
        try:
            kubectl("-n", NAMESPACE, "scale", f"deployment/{candidate_name}", "--replicas=1")
            kubectl("-n", NAMESPACE, "rollout", "status", f"deployment/{candidate_name}", "--timeout=10m")
        except RuntimeError:
            try:
                kubectl("-n", NAMESPACE, "scale", f"deployment/{candidate_name}", "--replicas=0")
            except RuntimeError:
                pass
            if active_replicas > 0:
                kubectl("-n", NAMESPACE, "scale", f"deployment/{active_name}", f"--replicas={active_replicas}")
                kubectl("-n", NAMESPACE, "rollout", "status", f"deployment/{active_name}", "--timeout=5m")
            raise
        kubectl("-n", NAMESPACE, "scale", f"deployment/{candidate_name}", "--replicas=0")
        kubectl("-n", NAMESPACE, "rollout", "status", f"deployment/{candidate_name}", "--timeout=5m")
    elif base == "wireguard-tunnel":
        # WireGuard candidate stays stopped. Active controller validates edge
        # lease ownership and usable tunnel state after replacement. Promotion
        # supplies owner-aware readiness for pinned images predating standby
        # probe support; active owners still run the image's full healthcheck.
        kubectl("-n", NAMESPACE, "scale", f"deployment/{candidate_name}", "--replicas=0")
        kubectl("-n", NAMESPACE, "rollout", "status", f"deployment/{candidate_name}", "--timeout=5m")
        containers = ((template.get("spec") or {}).get("containers") or [])
        if not containers:
            raise RuntimeError(f"candidate deployment {candidate_name} has no WireGuard container")
        enforce_wireguard_promotion_readiness(containers[0])
    applied = kubectl("apply", "--server-side", "--force-conflicts", "--field-manager=borealis-node-workloads",
                      "-f", "-", "-o", "json", stdin=json.dumps(manifest))
    if replicas > 0:
        kubectl("-n", NAMESPACE, "rollout", "status", f"deployment/{active_name}", "--timeout=10m")
    if not direct:
        refresh_generic_template_images(base, manifest, revision)
    if incumbent is not None:
        active = json.loads(kubectl("-n", NAMESPACE, "get", f"deployment/{active_name}", "-o", "json"))
        approved = json.loads(applied)
        stamp = promoted_template_hash(approved, base)
        if active["spec"]["template"] != approved["spec"]["template"] or promoted_template_hash(active, base) != stamp:
            raise RuntimeError(f"{active_name} changed during promotion")
        kubectl("-n", NAMESPACE, "annotate", f"deployment/{active_name}", f"{PROMOTED_TEMPLATE}={stamp}",
                "--overwrite", "--resource-version=" + active["metadata"]["resourceVersion"])
    kubectl("-n", NAMESPACE, "delete", f"deployment/{candidate_name}", "--wait=true", "--timeout=5m")
    return active_name


def verify_running_images(node: str, bases: list[str], images: dict[str, str]) -> None:
    selector = f"borealis.io/engine-node={node},borealis.io/node-workload=true,borealis.io/update-candidate=false"
    pods = json.loads(kubectl("-n", NAMESPACE, "get", "pods", "-l", selector,
                              "--field-selector", f"spec.nodeName={node}", "-o", "json"))
    observed = set()
    for pod in pods["items"]:
        meta = pod["metadata"]
        base = meta.get("labels", {}).get("app.kubernetes.io/name")
        # The same selector can return both a pre-restart execution and
        # the live replacement, including on replay after candidate cleanup.
        if base not in bases or guard.terminal(pod):
            continue
        if meta.get("deletionTimestamp"):
            raise RuntimeError(f"{base} on {node} has a terminating predecessor")
        status = pod["status"]
        name = "controller" if base == "borealis-cluster-controller" else base
        expected = images.get(DEPLOYMENT_SERVICES[base], "")
        runtime = [c for c in status.get("containerStatuses", []) if c["name"] == name]
        if (not re.fullmatch(r".+@sha256:[0-9a-f]{64}", expected)
                or pod["spec"].get("nodeName") != node or status.get("phase") != "Running"
                or not any(c["type"] == "Ready" and c["status"] == "True" for c in status.get("conditions", []))
                or len(runtime) != 1 or not runtime[0].get("ready")
                or "running" not in runtime[0].get("state", {}) or runtime[0].get("imageID") != expected):
            raise RuntimeError(f"{base} on {node} lacks a ready container running the pinned image")
        observed.add(base)
    if observed != set(bases):
        raise RuntimeError(f"Missing ready workloads on {node}: {', '.join(sorted(set(bases) - observed))}")


def reconcile_cnpg_operator_failover() -> None:
    # Only the operator moves sooner. PostgreSQL retains its native election,
    # isolation checks, synchronous durability and storage attachment policy.
    target = ("-n", "cnpg-system")
    resource = "deployment/cnpg-controller-manager"
    deploy = json.loads(kubectl(*target, "get", resource, "-o", "json"))
    keys = ("node.kubernetes.io/not-ready", "node.kubernetes.io/unreachable")
    wanted = [{"key": key, "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": 30} for key in keys]
    current = deploy["spec"]["template"]["spec"].get("tolerations", [])
    managed = [entry for entry in current if entry.get("key") in keys and entry.get("effect") == "NoExecute"]
    if len(managed) != len(wanted) or not all(entry in managed for entry in wanted):
        # Preserve unrelated tolerations and reject a concurrent configuration edit.
        retain = [entry for entry in current if entry not in managed]
        patch = {"metadata": {"resourceVersion": deploy["metadata"]["resourceVersion"]},
                 "spec": {"template": {"spec": {"tolerations": retain + wanted}}}}
        kubectl(*target, "patch", resource, "--type=merge", "-p", json.dumps(patch))
    kubectl(*target, "rollout", "status", resource, "--timeout=5m")


def reconcile_local_vip_api() -> None:
    resource = "daemonset/kube-vip-borealis-cluster"
    namespace = ("-n", "kube-system")
    daemonset = json.loads(kubectl(*namespace, "get", resource, "-o", "json"))
    pod = daemonset["spec"]["template"]["spec"]
    containers = pod["containers"]
    if (pod.get("hostNetwork") is not True or pod.get("serviceAccountName") != "kube-vip-borealis"
            or pod.get("nodeSelector", {}).get("borealis.io/control-plane-eligible") != "true"
            or len(containers) != 1 or containers[0]["name"] != "kube-vip"):
        raise RuntimeError("Expected the host-networked Borealis control-plane kube-vip DaemonSet")
    endpoint = {"KUBERNETES_SERVICE_HOST": "127.0.0.1", "KUBERNETES_SERVICE_PORT": "6443"}
    desired = [{"name": key, "value": value} for key, value in endpoint.items()]
    existing = [entry for entry in containers[0].get("env", []) if entry.get("name") in endpoint]
    if existing:
        if len(existing) != len(desired) or not all(entry in existing for entry in desired):
            raise RuntimeError("Unexpected Kubernetes API endpoint in the kube-vip DaemonSet")
    else:
        patch = {"metadata": {"resourceVersion": daemonset["metadata"]["resourceVersion"]},
                 "spec": {"template": {"spec": {"containers": [{"name": "kube-vip", "env": desired}]}}}}
        kubectl(*namespace, "patch", resource, "--type=strategic", "-p", json.dumps(patch))
    kubectl(*namespace, "rollout", "status", resource, "--timeout=3m")


def reconcile_route_image(image: str) -> None:
    # This DaemonSet is shared across members. A rolling update can reach
    # this point while other nodes still depend on the previous image.
    # Legacy tag-only manifests cannot establish the running digest on each member.
    if not re.fullmatch(r".+@sha256:[0-9a-f]{64}", image):
        return
    resource = "daemonset/borealis-wireguard-routes"
    routes = load_json(resource)
    if not routes:
        raise RuntimeError("Cluster WireGuard route DaemonSet is missing")
    containers = routes["spec"]["template"]["spec"]["containers"]
    if len(containers) != 1 or containers[0]["name"] != "route-reconciler":
        raise RuntimeError("Unexpected cluster WireGuard route container")
    if containers[0]["image"] != image:
        nodes = json.loads(kubectl("get", "nodes", "-l", "borealis.io/engine-node=true", "-o", "json"))
        members = {n["metadata"]["name"] for n in nodes["items"]}
        selector = "app.kubernetes.io/name=wireguard-tunnel,borealis.io/node-workload=true,borealis.io/update-candidate=false"
        pods = json.loads(kubectl("-n", NAMESPACE, "get", "pods", "-l", selector, "-o", "json"))
        ready = set()
        for pod in pods["items"]:
            if pod["metadata"].get("deletionTimestamp"):
                continue
            for c in pod["status"].get("containerStatuses", []):
                if c["name"] == "wireguard-tunnel" and c.get("ready") and c.get("imageID") == image:
                    ready.add(pod["spec"]["nodeName"])
        if not members or members != ready:
            return
        patch = {"metadata": {"resourceVersion": routes["metadata"]["resourceVersion"]},
                 "spec": {"template": {"spec": {"containers": [{"name": "route-reconciler", "image": image}]}}}}
        kubectl("-n", NAMESPACE, "patch", resource, "--type=strategic", "-p", json.dumps(patch))
    kubectl("-n", NAMESPACE, "rollout", "status", resource, "--timeout=5m")


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--node", required=True)
    parser.add_argument("--revision", required=True)
    parser.add_argument("--image-manifest", required=True, type=pathlib.Path)
    parser.add_argument("--initialize", action="store_true")
    parser.add_argument("--candidate", action="store_true")
    parser.add_argument("--admission", action="store_true")
    parser.add_argument("--promote-candidate", action="store_true")
    parser.add_argument("--verify-running-images", action="store_true")
    parser.add_argument("--reconcile-route-image", action="store_true")
    parser.add_argument("--service", action="append", choices=sorted(set(DEPLOYMENT_SERVICES.values())))
    args = parser.parse_args()
    node = args.node.strip().lower()
    revision = args.revision.strip().lower()
    if not NODE_RE.fullmatch(node) or not SHA_RE.fullmatch(revision):
        raise SystemExit("valid node name and lowercase 40-character revision required")
    if args.candidate and args.promote_candidate:
        raise SystemExit("--candidate and --promote-candidate are mutually exclusive")
    images = load_images(args.image_manifest)
    direct = None
    if selector := os.environ.get("BOREALIS_C2_DIRECT_MEMBER"):
        if args.initialize or args.admission or args.service or not (args.candidate or args.promote_candidate):
            raise RuntimeError("invalid direct member update mode")
        direct = DirectRollout(selector, node, revision, args.image_manifest, images)
    peer = None
    if "BOREALIS_C2_PREPARED_MEMBER" in os.environ:
        if (direct or not args.admission or not args.candidate or args.initialize or args.service
                or args.reconcile_route_image or args.verify_running_images):
            raise RuntimeError("invalid prepared peer mode")
        peer = PreparedMember(os.environ["BOREALIS_C2_PREPARED_MEMBER"], node, revision, args.image_manifest, images)
    private = {"direct": direct} if direct else {}
    reconciled = []
    selected = {value for value in (args.service or DEPLOYMENT_SERVICES.values())}
    selected_bases = [base for base, service in DEPLOYMENT_SERVICES.items() if service in selected]
    if "borealis-operator" in selected_bases and args.promote_candidate and not args.admission and not direct:
        # Existing clusters can predate bound Site Worker identities. Install the
        # same narrow permission used at bootstrap before activating the new roles.
        binding = pathlib.Path(__file__).with_name("worker-identity-review.yaml")
        kubectl("apply", "--server-side", "--field-manager=borealis-engine", "-f", str(binding))
    if "api-backend" in selected_bases:
        if direct or peer:
            if not load_json("configmap/" + AEGIS_TRUST_CONFIGMAP):
                raise RuntimeError("existing Aegis trust bundle required")
        else:
            ensure_aegis_trust_bundle()
        if args.promote_candidate and not args.admission and not direct:
            # Upgrade only the named controller permissions, never the bootstrap Deployment.
            for manifest in ("worker-shell.yaml", "removed-replica.yaml"):
                path = pathlib.Path(__file__).with_name(manifest)
                kubectl("apply", "--server-side", "--field-manager=borealis-engine", "-f", str(path))
    initialize_edge = args.initialize and not args.candidate and not args.promote_candidate and "traefik-edge" in selected_bases
    tls_setup = [sys.executable, str(pathlib.Path(__file__).with_name("public-edge-tls.py"))]
    runtime = str(args.image_manifest.parent / "runtime.env")
    network = edge_network_mode() if {"api-backend", "traefik-edge"}.intersection(selected_bases) else None
    local_edge = network == b"local"
    if local_edge:
        installed_runtime = pathlib.Path(__file__).resolve().parents[4] / "Engine/Deploy/runtime.env"
        subprocess.run([*tls_setup, "verify-local-peer" if peer else "check-local", str(installed_runtime), node], check=True)
    elif initialize_edge:
        subprocess.run([*tls_setup, "prepare", runtime], check=True)
    incumbent = previous = None
    if set(selected_bases).intersection(SITE_WORKER_IMAGE_ENV):
        local_image_digest(staged_site_worker_image(images))
        incumbent, previous = current_worker_images(revision, images, args.initialize and set(SITE_WORKER_IMAGE_ENV).issubset(selected_bases))
    legacy_login_image = ""
    if "borealis-operator" in selected_bases and incumbent and (args.admission or incumbent != staged_site_worker_image(images)):
        legacy_login_image = legacy_worker_login_image(incumbent)
    if peer:
        peer.stage(images, network, incumbent, legacy_login_image)
        return 0
    if args.admission and incumbent:
        # Admission extends the current release. The original scheduler keeps
        # selecting its existing immutable image while the new voters join.
        local_image_digest(incumbent)
        images["site-worker"] = incumbent
    initializing = args.initialize and not args.candidate and not args.promote_candidate
    exclusive = HOST_PORT_DEPLOYMENTS.intersection(selected_bases)
    if set(SITE_WORKER_IMAGE_ENV).issubset(selected_bases):
        exclusive.update(SITE_WORKER_IMAGE_ENV)
    stopped = {}
    withdrawn = {}
    if initializing:
        inventory = {d["metadata"]["name"]: d for d in guard.items("deployments")}
        originals = {base: guard.capture(inventory[base]) for base in selected_bases}
        for base in exclusive:
            clone = inventory.get(deployment_name(base, node))
            if originals[base]["replicas"] and clone is not None:
                if (not withdrawn_initial_template(clone, base, node, revision)
                        or guard.executions(f"{guard.NAME}={base},borealis.io/node-workload=true")):
                    raise RuntimeError(f"{base}: ambiguous generic and node ownership")
                withdrawn[base] = clone["metadata"]["uid"]

        def withdraw(base):
            original = originals[base]
            if original["replicas"]:
                stopped[base] = original  # record before dispatch, including uncertain scale outcomes
                guard.scale("deployment/" + base, original, 0)
            guard.wait_stopped(f"{guard.NAME}={base},!borealis.io/node-workload",
                               300 if base in HOST_PORT_DEPLOYMENTS else 120)

    try:
        if initializing:
            for base in SITE_WORKER_IMAGE_ENV:
                if base in exclusive:
                    withdraw(base)
        for base in selected_bases:
            service = DEPLOYMENT_SERVICES[base]
            if initializing and base in HOST_PORT_DEPLOYMENTS:
                withdraw(base)
            if args.promote_candidate:
                reconciled.append(promote_one(base, node, revision, images, network=network, incumbent=incumbent, legacy_login_image=legacy_login_image, **private))
            else:
                reconciled.append(reconcile_one(
                    base, service, node, revision, images, args.candidate, network=network,
                    incumbent=incumbent, previous=previous, legacy_login_image=legacy_login_image,
                    withdrawn_uid=withdrawn.get(base), **private))
    except Exception as failure:
        if not stopped:
            raise
        # This is post-cutover. Never start generic writers until the same CNPG
        # route is established and the replacement execution has really stopped.
        guard.verify_route(args.image_manifest.resolve().parents[2], guard.TARGET)
        current = {d["metadata"]["name"]: d for d in guard.items("deployments")}
        errors = []
        for base, original in reversed(stopped.items()):
            try:
                active = deployment_name(base, node)
                if active in current:
                    obj = current[active]
                    meta = obj["metadata"]
                    labels = meta["labels"]
                    guard.require((base not in withdrawn or meta.get("uid") == withdrawn[base])
                                  and labels.get("borealis.io/engine-node") == node
                                  and labels.get("borealis.io/node-workload") == "true"
                                  and labels.get(guard.NAME) == base
                                  and meta["annotations"].get("borealis.io/revision") == revision,
                                  f"{active}: unverified replacement owner")
                    guard.scale("deployment/" + active, guard.capture(obj), 0)
                guard.wait_stopped(f"{guard.NAME}={base},borealis.io/node-workload=true", 120)
                guard.scale("deployment/" + base, original, original["replicas"])
                guard.verify_deployment(base, original)
            except (RuntimeError, KeyError, ValueError) as exc:
                errors.append(f"{base}: {exc}")
        if errors:
            raise RuntimeError(f"Node initialization failed ({failure}); restoration incomplete: " + "; ".join(errors)) from failure
        raise
    if initializing:
        for base in selected_bases:
            if base not in exclusive:
                guard.scale("deployment/" + base, originals[base], 0)
    if initialize_edge and not local_edge:
        subprocess.run([*tls_setup, "configure", runtime], check=True)
    if ("borealis-cluster-controller" in selected_bases and (args.initialize or args.promote_candidate)
            and not (args.candidate or args.admission or direct)):
        reconcile_cnpg_operator_failover()
        reconcile_local_vip_api()
    if args.verify_running_images:
        verify_running_images(node, selected_bases, images)
    if not args.candidate and not args.admission and incumbent and set(SITE_WORKER_IMAGE_ENV).issubset(selected_bases):
        finish_worker_rollout(revision, images, incumbent, **private)
    if args.reconcile_route_image and "wireguard-tunnel" in selected:
        reconcile_route_image(images["wireguard-tunnel"])
    if "api-backend" in selected_bases and not args.candidate:
        publisher = pathlib.Path(__file__).with_name("cluster_agent_publisher.py")
        subprocess.run([sys.executable, str(publisher), node], check=True)
    print(json.dumps({"node": node, "revision": revision, "deployments": reconciled}, sort_keys=True))
    return 0


if __name__ == "__main__":
    try:
        raise SystemExit(main())
    except (OSError, RuntimeError, ValueError, json.JSONDecodeError) as exc:
        print(str(exc), file=sys.stderr)
        raise SystemExit(1)
