"""Stage the source Engine's published application images for native K3s import."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import tempfile

from published_release_assets import download, release_assets

REPOSITORY = "bunny-lab-io/Borealis"
INVENTORY = "borealis-node-images-linux-amd64.json"
ROLES = ("api-backend", "borealis-operator", "job-scheduler", "postgres-db",
         "remote-desktop-guacd", "site-worker", "traefik-edge", "webui-frontend", "wireguard-tunnel")


def stage(tag, revision, images, manager, manifest):
    assets = release_assets(REPOSITORY, tag, revision, "")
    asset = assets[INVENTORY]
    if asset["size"] > 512 * 1024:
        raise ValueError("oversized application image inventory")
    services = {}
    # K3s watches regular archive files at the top level. Stage on the same
    # filesystem in a private subdirectory, then atomically publish each archive.
    with tempfile.TemporaryDirectory(dir=images, prefix=".borealis-release-") as temp:
        scratch = Path(temp)
        inventory = scratch / INVENTORY
        download(asset, inventory, "", public_asset=True)
        raw = inventory.read_bytes()
        inventory_digest = hashlib.sha256(raw).hexdigest()
        if asset["digest"] != "sha256:" + inventory_digest:
            raise ValueError("published application image inventory digest mismatch")
        doc = json.loads(raw)
        if (doc.get("version"), doc.get("platform"), doc.get("release"), doc.get("source_sha"),
                doc.get("repository")) != (1, "linux-amd64", tag, revision, REPOSITORY):
            raise ValueError("published application image identity mismatch")
        if [row["role"] for row in doc["images"]] != list(ROLES):
            raise ValueError("published application image roles missing or duplicated")
        for row in doc["images"]:
            role = row["role"]
            asset = assets[f"borealis-node-image-{role}-linux-amd64.oci.tar"]
            if (asset["size"] != row["archive_bytes"] or asset["digest"] != "sha256:" + row["archive_sha256"]
                    or re.fullmatch(r"sha256:[0-9a-f]{64}", row["manifest_digest"]) is None):
                raise ValueError(f"{role} archive differs from published release")
            image = f'docker.io/borealis-engine/{role}@{row["manifest_digest"]}'
            suffix = hashlib.sha256(image.encode()).hexdigest()[:16]
            dest = images / f"borealis-{role}-{suffix}.tar"
            archive = scratch / asset["name"]
            if dest.is_symlink():
                raise ValueError(f"unexpected {role} archive symlink")
            if dest.exists():
                if not stat.S_ISREG(dest.stat().st_mode):
                    raise ValueError(f"unexpected {role} archive type")
                archive = dest
            else:
                download(asset, archive, "", public_asset=True)
            measured = subprocess.check_output([manager, "image-archive-proof", "--archive", archive,
                                                "--role", role, "--source-sha", revision])
            if json.loads(measured) != row:
                raise ValueError(f"{role} OCI content differs from published inventory")
            if archive != dest:
                with archive.open("rb") as stream:
                    os.fsync(stream.fileno())
                os.replace(archive, dest)
            services[role] = {"image": image, "archive_reference": row["image"], "hash": row["manifest_digest"][7:],
                              "mode": "prod", "manifest_digest": row["manifest_digest"], "config_digest": row["config_digest"]}
        fd = os.open(images, os.O_DIRECTORY)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)
    manifest.write_text(json.dumps({"schema_version": 1, "project": "borealis-engine", "mode": "prod",
                                    "source_sha": revision, "release": tag, "image_inventory_sha256": inventory_digest,
                                    "services": services}, sort_keys=True), encoding="utf-8")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--release", required=True)
    parser.add_argument("--revision", required=True)
    parser.add_argument("--images", type=Path, required=True)
    parser.add_argument("--manager", type=Path, required=True)
    parser.add_argument("--manifest", type=Path, required=True)
    args = parser.parse_args()
    stage(args.release, args.revision, args.images, args.manager, args.manifest)
