#!/usr/bin/env python3
"""Render the pinned private first-host recipe. Never run a deployment."""

import json
import os
from pathlib import Path
import runpy
import stat
import subprocess
import sys

import yaml


HERE = Path(__file__).resolve().parent
FIRST = "borealis-cluster-controller"
INTERNAL = ("BOREALIS_DATABASE_URL", "BOREALIS_POSTGRES_PASSWORD", "POSTGRES_PASSWORD",
            "PGPASSWORD", "PGSERVICE", "PGPASSFILE")


def workload_sources(images, release, revision, k3s, *, sealed=False):
    """Render inert templates only. No cluster lookup, generic replicas or SQL URL."""
    # Existing Engine.sh producers own their runtime Secret audiences. The
    # fresh projection supplies the database URI directly, never via envFrom.
    script = r"""
set -eu -o pipefail
source ./Engine.sh
generic_k3s_workload_replicas() { printf '0\n'; }
[[ "$(resolve_runtime_owner_uid)" == 64646 && "$(resolve_runtime_owner_gid)" == 64646 ]]
[[ -s "$COMPOSE_ENV" && -s "$RUNTIME_ENV" ]]
[[ "$(read_env_value BOREALIS_ENGINE_NETWORK_MODE)" == local ]]
[[ "$(read_env_value TZ)" =~ ^[[:alnum:]_+./-]+$ ]]
for var in BOREALIS_API_BACKEND BOREALIS_JOB_SCHEDULER BOREALIS_WEBUI_FRONTEND \
           BOREALIS_WIREGUARD_TUNNEL BOREALIS_TRAEFIK_EDGE BOREALIS_REMOTE_DESKTOP_GUACD; do
    [[ "$(read_env_value "${var}_PIDS_LIMIT")" =~ ^[1-9][0-9]*$ ]]
done
operator="$(read_env_value BOREALIS_OPERATOR_SECRET)"
[[ -n "$operator" ]]
rev="$1"; release="$2"; k3s="$3"; allow="$4"
# Sealed requests retain only Services and Deployments. Keep the same
# release producers, input checks and Site Worker configuration hash.
if [[ "$5" == sealed ]]; then
    operator=""
    borealis_site_worker_runtime_secret_data() { :; }
    borealis_runtime_env_secret_data() { :; }
    borealis_traefik_runtime_secret_data() { :; }
fi
shift 5
render_borealis_operator_manifest "$1" "$operator" "$rev" "$allow" "$2" "$(borealis_site_worker_runtime_secret_hash)"
echo ---
render_k3s_api_backend_bridge_manifest "$3" "$rev" 64646 64646 5001 2Gi 4 k3s "$release" "$rev" true "$k3s" true
echo ---
render_k3s_job_scheduler_manifest "$4" "$2" "$rev" 64646 64646 1Gi 2 http://api-backend.borealis.svc.cluster.local:5001
echo ---
render_k3s_webui_frontend_bridge_manifest "$5" prod "$rev" 64646 64646 8000 768Mi 1 k3s
echo ---
render_k3s_remote_desktop_guacd_bridge_manifest "$6" "$rev" 64646 64646 4822 1Gi 2
echo ---
render_k3s_wireguard_tunnel_manifest "$7" "$rev" 64646 30000 512Mi 2
echo ---
render_k3s_traefik_edge_manifest "$8" "$rev" 64646 8082 1Gi 2
"""
    names = ("borealis-operator", "site-worker", "api-backend", "job-scheduler",
             "webui-frontend", "remote-desktop-guacd", "wireguard-tunnel", "traefik-edge")
    allowed = ",".join(f"{key}={images[key]}" for key in names if key != "site-worker")
    cmd = ["/bin/bash", "-c", script, "render", revision, release, k3s, allowed,
           "sealed" if sealed else "full", *(images[n] for n in names)]
    result = subprocess.run(cmd, check=True, cwd=HERE.parents[3], timeout=20,
                            env={"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "BOREALIS_ENGINE_LIBRARY_MODE": "1"},
                            capture_output=True, stdin=subprocess.DEVNULL)
    return list(yaml.safe_load_all(result.stdout))


def workload_templates(images, release, revision, k3s, *, sealed=False):
    """Only release Deployment recipes are eligible on a joining node."""
    objects = workload_sources(images, release, revision, k3s, sealed=sealed)
    objects.extend(obj for obj in yaml.safe_load_all((HERE / "controller.yaml").read_bytes())
                   if obj and obj["kind"] in ("Deployment", "Service"))
    templates = {}
    dependencies = []
    for obj in objects:
        if obj["kind"] != "Deployment":
            dependencies.append(obj)
            continue
        name = obj["metadata"]["name"]
        if name in templates:
            raise ValueError("duplicate release deployment")
        templates[name] = obj
    return templates, dependencies


def render(q):
    postgres = runpy.run_path(str(HERE / "render-postgres.py"))
    pin = json.loads((HERE / "initial-images.json").read_bytes())["postgres"]
    # Bounded Enterprise Clustered profile, 8 GiB shared + 4 GiB additional.
    manifests = postgres["initial_cluster"]("4", "12Gi", pin["image"])
    postgres_objects = list(yaml.safe_load_all(manifests))
    if [obj["kind"] for obj in postgres_objects] != ["StorageClass", "VolumeSnapshotClass", "Cluster", "ScheduledBackup"]:
        raise ValueError("unexpected first database resources")
    output = {"Cluster": postgres_objects[2], "Operand": pin["image"],
              "Dependencies": postgres_objects[:2], "Deployments": {}}
    if q["Workloads"]:
        layout = runpy.run_path(str(HERE / "reconcile-node-workloads.py"))
        images = q["Images"]
        templates, objects = workload_templates(images, q["Release"], q["Revision"], q["K3s"],
                                                sealed=q.get("Sealed") is True)
        output["Dependencies"].append(postgres_objects[3])
        for obj in objects:
            name = obj["metadata"]["name"]
            if q.get("Sealed") and obj["kind"] != "Service":
                continue
            if obj["kind"] == "Secret":
                if name == "borealis-api-backend-runtime-env":
                    continue  # The original installer owns this source.
                data = obj["data"]
                if any(data.pop(key, "") for key in INTERNAL) or not data:
                    raise ValueError("unexpected database credential in first-host runtime")
            output["Dependencies"].append(obj)
        output["Deployments"] = layout["initial_node_layout"](
            templates, q["Node"], q["Revision"], images, b"local",
            installation=q["Installation"], direct_ip=q["Address"], private_catalog=True)
    return output


if __name__ == "__main__":
    # Output includes existing runtime Secret manifests. Only the fixed
    # private child consumes it by pipe. Never write a file or a diagnostic.
    if len(sys.argv) != 1 or os.geteuid() != 0 or not stat.S_ISFIFO(os.fstat(1).st_mode):
        raise SystemExit(1)
    try:
        json.dump(render(json.load(sys.stdin)), sys.stdout, separators=(",", ":"), sort_keys=True)
    except Exception:
        raise SystemExit(1) from None
