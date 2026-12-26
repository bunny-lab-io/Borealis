"""Record the publisher's original manifest for the normal cluster volume seed."""
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import sys
import tempfile
import time
import uuid


class SeedError(Exception):
    """A fixed diagnostic safe for the conversion log."""


def read_regular(path, limit):
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as source:
        info = os.fstat(fd)
        if not stat.S_ISREG(info.st_mode) or not 0 < info.st_size <= limit:
            raise SeedError("expected a bounded regular file")
        data = source.read(limit + 1)
        if len(data) != info.st_size:
            raise SeedError("file size changed during read")
        return data


def read_publisher_json(path, limit, stage):
    def unique(pairs):
        obj = dict(pairs)
        if len(obj) != len(pairs):
            raise ValueError()
        return obj
    try:
        obj = json.loads(read_regular(path, limit), object_pairs_hook=unique)
        if not isinstance(obj, dict):
            raise ValueError()
        return obj
    except (OSError, ValueError, SeedError):
        raise SeedError(stage) from None


def seed_marker(api_root):
    config = read_publisher_json(api_root / "config/agent_artifact.json", 16384, "publisher configuration unreadable")
    artifact = config.get("artifact")
    if not isinstance(artifact, dict) or config.get("source") != "engine":
        raise SeedError("publisher configuration has no Engine artifact")
    artifact_id, archive_sha = artifact.get("artifact_id"), artifact.get("artifact_sha256")
    if (not isinstance(artifact_id, str) or not re.fullmatch(r"engine-[0-9a-f]{20}", artifact_id)
            or not isinstance(archive_sha, str) or not re.fullmatch(r"[0-9a-f]{64}", archive_sha)
            or archive_sha == "0" * 64):
        raise SeedError("publisher artifact ID or archive digest invalid")
    cache = api_root / "cache/AgentUpdates"
    sibling = read_publisher_json(cache / (artifact_id + ".json"), 8192, "published cache manifest unreadable")
    if sibling.get("artifact_id") != artifact_id or sibling.get("artifact_sha256") != archive_sha:
        raise SeedError("publisher and cache manifest disagree")
    # Only public release identifiers enter the write-once marker. Any API UID
    # can read it, even when the RWX export maps root to an anonymous user.
    body = (json.dumps({"artifact_id": artifact_id, "artifact_sha256": archive_sha},
                       sort_keys=True, separators=(",", ":")) + "\n").encode()
    marker = cache / "recovery-artifact.json"
    try:
        with tempfile.NamedTemporaryFile(dir=cache) as staged:
            staged.write(body)
            staged.flush()
            os.fchmod(staged.fileno(), 0o444)
            os.fsync(staged.fileno())
            try:
                os.link(staged.name, marker)
            except FileExistsError:
                if read_regular(marker, 8192) != body:
                    raise SeedError("existing conversion marker differs from the publisher")
    except OSError:
        raise SeedError("could not retain the conversion marker") from None
    return {"artifact_id": artifact_id, "manifest_size": len(body),
            "manifest_sha256": hashlib.sha256(body).hexdigest()}


# Four delays cover a control-plane restart. Retry only the failed read,
# never the database import or marker publication.
READ_BACKOFF = (5, 15, 35, 65)


def metadata(namespace, resource, fields):
    kind = resource.split("/")[0]
    args = ["k3s", "kubectl", "--request-timeout=5s"]
    if namespace:
        args += ["-n", namespace]
    args += ["get", resource, "-o", "jsonpath=" + " ".join(fields)]
    start = time.monotonic()
    for attempt, delay in enumerate((*READ_BACKOFF, 0), 1):
        try:
            result = subprocess.run(args, check=True, capture_output=True, text=True, timeout=6)
            break
        except subprocess.TimeoutExpired:
            reason = "client timeout"
        except subprocess.CalledProcessError as exc:
            text = (exc.stderr or "").lower()
            if any(code in text for code in ("forbidden", "unauthorized", "notfound", "x509:")):
                raise SeedError(f"original {kind} identity rejected (kubectl exit {exc.returncode})") from None
            if not any(code in text for code in ("connection refused", "connection reset",
                       "context deadline exceeded", "i/o timeout", "tls handshake timeout",
                       "unexpected eof", "serviceunavailable", "server is currently unable to handle",
                       "too many requests", "timeout awaiting response headers")):
                raise SeedError(f"original {kind} identity unreadable (kubectl exit {exc.returncode})") from None
            reason = f"API unavailable, kubectl exit {exc.returncode}"
        except (OSError, subprocess.SubprocessError, UnicodeError):
            raise SeedError(f"original {kind} identity unreadable") from None
        detail = (f"original {kind} identity unreadable ({reason}, attempt {attempt} of "
                  f"{len(READ_BACKOFF) + 1}, elapsed {time.monotonic() - start:.1f}s)")
        if not delay:
            raise SeedError(detail)
        print(f"{detail}. Retrying this read in {delay}s.", file=sys.stderr, flush=True)
        time.sleep(delay)
    values = result.stdout.split()
    if len(values) != len(fields):
        raise SeedError(f"original {kind} identity incomplete")
    if attempt > 1:
        print(f"Original {kind} identity read restored on attempt {attempt} "
              f"after {time.monotonic() - start:.1f}s.", file=sys.stderr, flush=True)
    return values


def seed_reference(api_root):
    # Snapshot original identities before the source and PVC are mounted by
    # the existing copy-and-compare Pod. The controller checks them after it exits.
    pvc_uid, pv = metadata("borealis", "pvc/borealis-agent-artifacts", ["{.metadata.uid}", "{.spec.volumeName}"])
    if len(pv) > 253 or not all(re.fullmatch(r"[a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?", label)
                                for label in pv.split(".")):
        raise SeedError("invalid bound volume name")
    ns_uid, = metadata("", "namespace/borealis", ["{.metadata.uid}"])
    pv_uid, = metadata("", "pv/" + pv, ["{.metadata.uid}"])
    lh_uid, = metadata("longhorn-system", "volumes.longhorn.io/" + pv, ["{.metadata.uid}"])
    for uid in (ns_uid, pvc_uid, pv_uid, lh_uid):
        if not re.fullmatch(r"[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}", uid) or not uuid.UUID(uid).int:
            raise SeedError("invalid volume or namespace UID")
    return dict(seed_marker(api_root), namespace_uid=ns_uid, pvc_uid=pvc_uid, pv_name=pv, pv_uid=pv_uid,
                longhorn_name=pv, longhorn_uid=lh_uid)


if __name__ == "__main__":
    try:
        root = Path(sys.argv[2])
        if sys.argv[1] == "prepare":
            seed_marker(root)
        elif sys.argv[1] == "reference":
            print(json.dumps(seed_reference(root), separators=(",", ":"), sort_keys=True))
        else:
            raise SeedError("invalid conversion seed stage")
    except SeedError as exc:
        print(f"Recovery artifact identity unavailable during conversion: {exc}.", file=sys.stderr)
        sys.exit(1)
