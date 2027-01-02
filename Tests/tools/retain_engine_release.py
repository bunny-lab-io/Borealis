#!/usr/bin/env python3
"""Acquire and retain immutable Engine release assets on one coordinating host."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import tempfile

import sys

from node_artifact_cache import configured_store, regular_reader

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "Data/Engine/K3s/cluster"))
from published_release_assets import download, release_assets
sys.path.pop(0)


def retain(repo, tag, sha, references, seed=None, token=""):
    assets = release_assets(repo, tag, sha, token)
    cache = configured_store()
    catalog = {"repository": repo, "release": tag, "source_sha": sha, "assets": {
        name: {"sha256": a["digest"][7:], "bytes": a["size"]} for name, a in assets.items()}}
    raw = (json.dumps(catalog, sort_keys=True, separators=(",", ":")) + "\n").encode()
    identity = "release-" + hashlib.sha256(raw).hexdigest()
    references = references.resolve(strict=True)
    destination = references / identity
    local = {}
    if seed:
        for path in seed.resolve(strict=True).rglob("borealis-node-*"):
            if path.name in assets:
                if path.is_symlink() or not path.is_file() or path.name in local:
                    raise ValueError("ambiguous local seed asset")
                local[path.name] = path
    with tempfile.TemporaryDirectory(dir=references, prefix=".acquire-") as tmp:
        stage = Path(tmp) / "release"
        stage.mkdir(mode=0o700)
        for name, asset in sorted(assets.items()):
            def acquire(output, name=name, asset=asset):
                if name in local:
                    with regular_reader(local[name], asset["size"]) as reader, output.open("xb") as writer:
                        shutil.copyfileobj(reader, writer)
                else:
                    download(asset, output, token)
            cache.materialize(asset["digest"][7:], asset["size"], stage / name, acquire, retain=True)
        with (stage / "release.json").open("xb") as index:
            index.write(raw)
            index.flush()
            os.fsync(index.fileno())
        try:
            stage.rename(destination)
        except OSError:
            if destination.is_symlink() or (destination / "release.json").is_symlink() or (destination / "release.json").read_bytes() != raw:
                raise
            if {p.name for p in destination.iterdir()} != set(assets) | {"release.json"}:
                raise ValueError("existing release is incomplete")
            for name in assets:
                if (destination / name).is_symlink() or not (destination / name).samefile(stage / name):
                    raise ValueError("retained release reference changed")
        fd = os.open(references, os.O_RDONLY | os.O_DIRECTORY)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)
    return destination


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repository", default="bunny-lab-io/Borealis")
    parser.add_argument("--release", required=True)
    parser.add_argument("--source-sha", required=True)
    parser.add_argument("--references", type=Path, required=True)
    parser.add_argument("--local-assets", type=Path)
    args = parser.parse_args()
    try:
        # This trusted acquisition process never executes code from the selected source.
        print(retain(args.repository, args.release, args.source_sha, args.references,
                     args.local_assets, os.environ.get("GITHUB_TOKEN", "")))
    except (OSError, ValueError, KeyError) as exc:
        # Network exceptions can contain signed redirect URLs.
        raise SystemExit("Release acquisition failed (" + type(exc).__name__ + ")") from None


if __name__ == "__main__":
    main()
