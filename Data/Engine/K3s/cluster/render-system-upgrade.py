#!/usr/bin/env python3
"""Validate source-owned controller bounds and render the pinned manifest offline."""

import json
import os
import pathlib
import re
import sys
import tempfile


CAPACITY_LIMIT = 2**53 - 1


def cpu_milli(value):
    match = re.fullmatch(r"(0|[1-9][0-9]{0,8})(?:\.([0-9]{1,3}))?(m)?", value) if isinstance(value, str) else None
    if not match or (match[2] and match[3]):
        raise ValueError("unsupported CPU quantity")
    result = int(match[1]) if match[3] else int(match[1]) * 1000 + int((match[2] or "").ljust(3, "0"))
    if not 0 < result <= CAPACITY_LIMIT:
        raise ValueError("CPU quantity out of range")
    return result


def memory_bytes(value):
    match = re.fullmatch(r"([1-9][0-9]{0,15})(Ki|Mi|Gi|Ti|k|M|G|T)?", value) if isinstance(value, str) else None
    if not match:
        raise ValueError("unsupported memory quantity")
    factors = {None: 1, "Ki": 2**10, "Mi": 2**20, "Gi": 2**30, "Ti": 2**40, "k": 1000, "M": 10**6, "G": 10**9, "T": 10**12}
    result = int(match[1]) * factors[match[2]]
    if not 0 < result <= CAPACITY_LIMIT:
        raise ValueError("memory quantity out of range")
    return result



def unique_object(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError("duplicate resource field")
        result[key] = value
    return result


def resources(raw):
    value = json.loads(raw, object_pairs_hook=unique_object)
    if not isinstance(value, dict) or set(value) != {"requests", "limits"}:
        raise ValueError("explicit requests and limits required")
    if any(not isinstance(value[key], dict) or set(value[key]) != {"cpu", "memory"} for key in value):
        raise ValueError("explicit CPU and memory required")
    for field, parse in (("cpu", cpu_milli), ("memory", memory_bytes)):
        if parse(value["requests"][field]) > parse(value["limits"][field]):
            raise ValueError("request exceeds limit")
    return json.dumps(value, sort_keys=True, separators=(",", ":"))


def read_resources(path):
    with pathlib.Path(path).open("rb") as stream:
        raw = stream.read(4097)
    if len(raw) > 4096:
        raise ValueError("resource configuration exceeds bound")
    return resources(raw)


def render(manifest, bounds):
    # Caller verifies dependencies.lock checksum before this exact pinned edit.
    # Preserve all upstream objects, images, placement, strategy and permissions.
    marker = "        name: system-upgrade-controller\n"
    if manifest.count(marker) != 1 or "        resources:" in manifest:
        raise ValueError("unexpected pinned controller template")
    return manifest.replace(marker, marker + "        resources: " + resources(bounds) + "\n")


def render_cert_manager(manifest, bounds):
    return render_cert_manager_deployment(manifest, bounds, "cert-manager")


def render_cert_manager_webhook(manifest, bounds):
    return render_cert_manager_deployment(manifest, bounds, "cert-manager-webhook")


def render_cert_manager_cainjector(manifest, bounds):
    return render_cert_manager_deployment(manifest, bounds, "cert-manager-cainjector")


def render_cert_manager_deployment(manifest, bounds, name):
    # Fixed reviewed Deployments only; never rewrite unrelated CRD/resource keys.
    containers = {"cert-manager": "cert-manager-controller", "cert-manager-webhook": "cert-manager-webhook",
                  "cert-manager-cainjector": "cert-manager-cainjector"}
    if name not in containers:
        raise ValueError("unsupported cert-manager Deployment")
    identity = f"kind: Deployment\nmetadata:\n  name: {name}\n  namespace: cert-manager\n"
    documents = manifest.split("\n---\n")
    matches = [i for i, document in enumerate(documents) if identity in document]
    marker = f"        - name: {containers[name]}\n"
    if len(matches) != 1:
        raise ValueError("unexpected pinned cert-manager Deployment")
    index = matches[0]
    document = documents[index]
    if document.count(marker) != 1 or "          resources:" in document:
        raise ValueError("unexpected pinned cert-manager container")
    documents[index] = document.replace(marker, marker + "          resources: " + resources(bounds) + "\n")
    return "\n---\n".join(documents)


def render_longhorn_manager(manifest, manager_bounds, prepull_bounds):
    # Caller verifies the lock checksum. Edit only the two persistent containers
    # in the fixed DaemonSet; preserve all storage, privilege and rollout fields.
    documents = manifest.split("\n---\n")
    # The first-host admission gate selects the producer by this exact label.
    identity = "    app: longhorn-manager\n  name: longhorn-manager\n  namespace: longhorn-system\nspec:\n"
    matches = [i for i, document in enumerate(documents)
               if "kind: DaemonSet\nmetadata:\n" in document and identity in document]
    if len(matches) != 1:
        raise ValueError("unexpected pinned Longhorn manager DaemonSet")
    index = matches[0]
    document = documents[index]
    if "        resources:" in document:
        raise ValueError("unexpected bounded Longhorn manager template")
    for name, bounds in (("longhorn-manager", manager_bounds), ("pre-pull-share-manager-image", prepull_bounds)):
        marker = f"      - name: {name}\n"
        if document.count(marker) != 1:
            raise ValueError("unexpected pinned Longhorn manager container")
        document = document.replace(marker, marker + "        resources: " + resources(bounds) + "\n")
    documents[index] = document
    return "\n---\n".join(documents)


def render_longhorn_ui(manifest, bounds):
    # Fixed checksum-verified Deployment only. Preserve replicas, soft placement,
    # service account, nginx configuration, mounts and every other Longhorn object.
    documents = manifest.split("\n---\n")
    identity = "  name: longhorn-ui\n  namespace: longhorn-system\nspec:\n"
    matches = [i for i, document in enumerate(documents)
               if "kind: Deployment\nmetadata:\n" in document and identity in document]
    if len(matches) != 1:
        raise ValueError("unexpected pinned Longhorn UI Deployment")
    index = matches[0]
    document = documents[index]
    marker = "      - name: longhorn-ui\n"
    if document.count(marker) != 1 or "        resources:" in document:
        raise ValueError("unexpected pinned Longhorn UI container")
    documents[index] = document.replace(marker, marker + "        resources: " + resources(bounds) + "\n")
    return "\n---\n".join(documents)


def render_longhorn_driver(manifest, driver_bounds, wait_bounds):
    # Checksum-verified Deployment only; keep the sequential wait init, driver
    # command/image inputs, placement, service account and rollout unchanged.
    documents = manifest.split("\n---\n")
    identity = "kind: Deployment\nmetadata:\n  name: longhorn-driver-deployer\n  namespace: longhorn-system\n"
    matches = [i for i, document in enumerate(documents) if identity in document]
    if len(matches) != 1:
        raise ValueError("unexpected pinned Longhorn driver Deployment")
    index = matches[0]
    document = documents[index]
    if "          resources:" in document:
        raise ValueError("unexpected bounded Longhorn driver template")
    for name, bounds in (("longhorn-driver-deployer", driver_bounds), ("wait-longhorn-manager", wait_bounds)):
        marker = f"        - name: {name}\n"
        if document.count(marker) != 1:
            raise ValueError("unexpected pinned Longhorn driver container")
        document = document.replace(marker, marker + "          resources: " + resources(bounds) + "\n")
    documents[index] = document
    return "\n---\n".join(documents)


def seed_infrastructure(directory):
    """Publish complete defaults only for missing source-owned conversion inputs."""
    groups = (
        (("system-upgrade", "cert-manager-controller", "cert-manager-webhook", "cert-manager-cainjector"),
         "50m", "64Mi", "500m", "256Mi"),
        (("longhorn-manager",), "100m", "192Mi", "1", "512Mi"),
        (("longhorn-ui", "longhorn-pre-pull", "longhorn-driver-deployer", "longhorn-driver-wait"),
         "25m", "32Mi", "250m", "128Mi"),
        (("longhorn-instance-manager",), None, "256Mi", "4", "1Gi"),
    )
    for names, cpu, memory, cpu_limit, memory_limit in groups:
        requests = {"memory": memory}
        if cpu is not None:
            requests["cpu"] = cpu
        bounds = {"requests": requests, "limits": {"cpu": cpu_limit, "memory": memory_limit}}
        for name in names:
            target = directory / f"{name}-resources.json"
            if os.path.lexists(target):
                continue
            with tempfile.NamedTemporaryFile(mode="w", dir=directory, prefix=".resource-") as source:
                json.dump(bounds, source, indent=2)
                source.write("\n")
                source.flush()
                os.fchmod(source.fileno(), 0o644)
                try:
                    os.link(source.name, target)
                except FileExistsError:
                    # A concurrent deployment or operator supplied the file first.
                    pass


def infrastructure_csi_patch(setting):
    """Fill absent entries in the shared Longhorn Setting using optimistic concurrency."""
    current = setting["value"]
    entries = json.loads(current or "{}", object_pairs_hook=unique_object)
    if not isinstance(current, str) or not isinstance(entries, dict):
        raise ValueError("invalid CSI setting")
    groups = (
        (("csi-attacher", "csi-provisioner", "csi-resizer", "csi-snapshotter"), "25m", "64Mi", "250m", "128Mi"),
        (("longhorn-csi-plugin",), "50m", "64Mi", "500m", "256Mi"),
        (("node-driver-registrar", "longhorn-liveness-probe"), "10m", "32Mi", "100m", "64Mi"),
    )
    initial_count = len(entries)
    for names, cpu, memory, cpu_limit, memory_limit in groups:
        for name in names:
            entries.setdefault(name, {"requests": {"cpu": cpu, "memory": memory},
                                      "limits": {"cpu": cpu_limit, "memory": memory_limit}})
    if len(entries) == initial_count:
        return ""
    return json.dumps([
        {"op": "test", "path": "/metadata/resourceVersion", "value": setting["metadata"]["resourceVersion"]},
        {"op": "replace", "path": "/value", "value": json.dumps(entries, separators=(",", ":"))},
    ])


def initial_replica_timeout(setting):
    """Seed only a new, manager-owned V1 setting using the observed resource version."""
    meta = setting["metadata"]
    if meta["name"] != "engine-replica-timeout":
        raise ValueError("unexpected Longhorn setting")
    values = json.loads(setting["value"], object_pairs_hook=unique_object)
    if not isinstance(values, dict) or "v1" not in values:
        raise ValueError("invalid data-engine-specific timeout")
    owners = {entry["manager"] for entry in meta["managedFields"] if "f:value" in entry.get("fieldsV1", {})}
    if meta["generation"] != 1 or owners != {"longhorn-manager"} or values.get("v1") != "8":
        return ""
    values["v1"] = "30"
    return json.dumps([
        {"op": "test", "path": "/metadata/resourceVersion", "value": meta["resourceVersion"]},
        {"op": "replace", "path": "/value", "value": json.dumps(values, separators=(",", ":"))},
    ])


def main():
    try:
        if len(sys.argv) == 3 and sys.argv[1] in ("seed-infrastructure", "seed-small-business"):
            seed_infrastructure(pathlib.Path(sys.argv[2]))
            return 0
        if len(sys.argv) == 2 and sys.argv[1] in ("infrastructure-csi-patch", "small-business-csi-patch"):
            result = infrastructure_csi_patch(json.load(sys.stdin))
        elif len(sys.argv) == 2 and sys.argv[1] == "initial-replica-timeout":
            result = initial_replica_timeout(json.load(sys.stdin))
        elif len(sys.argv) == 3 and sys.argv[1] == "config":
            result = read_resources(sys.argv[2])
        elif len(sys.argv) == 4 and sys.argv[1] == "manifest":
            result = render(pathlib.Path(sys.argv[2]).read_text(encoding="utf-8"), sys.argv[3])
        elif len(sys.argv) == 6 and sys.argv[1] == "cert-manager-manifest":
            controller = render_cert_manager(pathlib.Path(sys.argv[2]).read_text(encoding="utf-8"), sys.argv[3])
            webhook = render_cert_manager_webhook(controller, sys.argv[4])
            result = render_cert_manager_cainjector(webhook, sys.argv[5])
        elif len(sys.argv) == 8 and sys.argv[1] == "longhorn-manifest":
            manager = render_longhorn_manager(pathlib.Path(sys.argv[2]).read_text(encoding="utf-8"), sys.argv[3], sys.argv[4])
            ui = render_longhorn_ui(manager, sys.argv[5])
            result = render_longhorn_driver(ui, sys.argv[6], sys.argv[7])
        else:
            raise ValueError("invalid renderer arguments")
    except (ValueError, KeyError, TypeError, OSError):
        print("Controller resource rendering failed: require valid source CPU/memory requests and limits and intact pinned template.", file=sys.stderr)
        return 1
    sys.stdout.write(result)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
