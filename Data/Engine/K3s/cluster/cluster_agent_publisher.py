"""Publish the original Engine's selected Agent archive and public identity."""

import argparse
import fcntl
import json
import os
import pathlib
import re
import stat
import subprocess
import sys
import time

NAMESPACE = "borealis"
AGENT_PUBLISHER = "borealis-agent-publisher"
CONVERSION_CONFIG = pathlib.Path("/etc/rancher/k3s/config.yaml.d/30-borealis-cluster.yaml")
CACHE_DIR = "/opt/Borealis/Engine/Services/api-backend/cache/AgentUpdates"

CHECK_ARCHIVE = '''cd "$1"
if [ -f "$2" ] && [ ! -L "$2" ] && printf '%s  %s\\n' "$3" "$2" | sha256sum -c >/dev/null; then echo ready; fi'''

COPY_ARCHIVE = '''cd "$1"
umask 077
tmp=$(mktemp .agent-publish.XXXXXX)
trap 'rm -f "$tmp"' EXIT
cat > "$tmp"
printf '%s  %s\\n' "$3" "$tmp" | sha256sum -c >/dev/null
mv -f "$tmp" "$2"'''


def kubectl(*args, stage, data=None, stream=None):
    started = time.monotonic()
    result = subprocess.run(["k3s", "kubectl", "-n", NAMESPACE, *args], input=data, stdin=stream,
                            stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=120, check=False)
    if result.returncode:
        raise RuntimeError(f"{stage} failed after {time.monotonic()-started:.1f}s (kubectl exit {result.returncode})")
    return result.stdout


def publish_agent_target(api_root: pathlib.Path, node: str, *, required=False) -> None:
    # The conversion config is created only on the original Engine. A peer's
    # host-local cache never determines which installer the cluster advertises.
    if not re.fullmatch(r"[a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?", node):
        raise RuntimeError("invalid publisher node name")
    if not (CONVERSION_CONFIG.is_file() and stat.S_ISREG(CONVERSION_CONFIG.lstat().st_mode)
            and CONVERSION_CONFIG.stat().st_uid == os.geteuid()
            and b"cluster-init: true" in CONVERSION_CONFIG.read_bytes().splitlines()):
        if required:
            raise RuntimeError("run Agent publication on the original Engine")
        return
    path = api_root / "config/agent_artifact.json"
    if not path.exists():
        if required:
            raise RuntimeError("original Engine has no published Agent build")
        return  # No Agent build has been published by this installation.
    if not stat.S_ISREG(path.lstat().st_mode) or path.stat().st_size > 16384:
        raise RuntimeError("unexpected Agent publisher metadata file")
    settings = json.loads(path.read_bytes())
    target = settings.get("artifact") or {}
    artifact_id, digest = target.get("artifact_id"), target.get("artifact_sha256")
    build = target.get("build_id")
    if (settings.get("source") != "engine" or not isinstance(build, str)
            or not re.fullmatch(r"[0-9a-f]{64}", build) or artifact_id != "engine-" + build[:20]
            or not isinstance(digest, str) or not re.fullmatch(r"[0-9a-f]{64}", digest)
            or type(target.get("artifact_size")) is not int or target["artifact_size"] <= 0
            or type(target.get("compiled_at")) is not int or target["compiled_at"] <= 0):
        raise RuntimeError("original Engine has invalid Agent publisher identity")
    selector = "app.kubernetes.io/name=api-backend,borealis.io/traffic-state=active"
    pods = json.loads(kubectl("get", "pods", "-l", selector, "--field-selector", "spec.nodeName=" + node, "-o", "json", stage=f"find ready API on {node}"))
    ready = [p["metadata"]["name"] for p in pods["items"]
             if not p["metadata"].get("deletionTimestamp") and p["spec"].get("nodeName") == node
             and any(v.get("persistentVolumeClaim", {}).get("claimName") == "borealis-agent-artifacts"
                     and v["name"] == "agent-artifacts" for v in p["spec"].get("volumes", []))
             and any(c["name"] == "api-backend" and any(m["name"] == "agent-artifacts" and m["mountPath"] == CACHE_DIR
                     for m in c.get("volumeMounts", [])) for c in p["spec"].get("containers", []))
             and any(c.get("type") == "Ready" and c.get("status") == "True" for c in p["status"].get("conditions", []))]
    if len(ready) != 1:
        raise RuntimeError("expected one ready publisher API Pod with the shared Agent volume")
    command = ["exec", ready[0], "-c", "api-backend", "--", "sh", "-ec"]
    filename = artifact_id + ".zip"
    args = ["publisher", CACHE_DIR, filename, digest]
    if kubectl(*command, CHECK_ARCHIVE, *args, stage=f"verify shared {filename} on {node}").strip() != b"ready":
        archive = api_root / "cache/AgentUpdates" / filename
        if not stat.S_ISREG(archive.lstat().st_mode) or archive.stat().st_size != target["artifact_size"]:
            raise RuntimeError("original Agent archive is missing or has unexpected size")
        with archive.open("rb") as stream:
            kubectl(command[0], "-i", *command[1:], COPY_ARCHIVE, *args, stream=stream, stage=f"copy and verify {filename} on {node}")
    # Export only the public fields used by installer and update clients.
    public = {k: target[k] for k in ("artifact_id", "artifact_sha256", "artifact_size", "compiled_at", "build_id")}
    data = json.dumps({"version": 1, "source": "engine", "artifact": public}, sort_keys=True)
    obj = {"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": AGENT_PUBLISHER, "namespace": NAMESPACE},
           "data": {"agent_artifact.json": data}}
    kubectl("apply", "--server-side", "--field-manager=borealis-agent-publisher", "-f", "-", data=json.dumps(obj).encode(),
            stage=f"publish verified installer {artifact_id}")


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("node")
    parser.add_argument("--required", action="store_true")
    args = parser.parse_args()
    root = pathlib.Path(__file__).resolve().parents[4] / "Engine/Services/api-backend"
    try:
        # Serialize native publications on the original host, including an
        # Agent-only rebuild racing a clustered reconciliation.
        if root.is_dir():
            fd = os.open(root, os.O_RDONLY | os.O_DIRECTORY)
            try:
                fcntl.flock(fd, fcntl.LOCK_EX)
                publish_agent_target(root, args.node, required=args.required)
            finally:
                os.close(fd)
        elif args.required:
            raise RuntimeError("original Engine publisher directory unavailable")
    except (KeyError, TypeError, ValueError, RuntimeError, OSError, subprocess.SubprocessError) as error:
        sys.exit(f"Agent installer publication: {error}")
