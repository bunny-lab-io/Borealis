#!/usr/bin/env python3
"""Build immutable production OCI images from an isolated exact-tag checkout."""

from __future__ import annotations

import argparse
import hashlib
import io
import json
import os
from pathlib import Path
import shutil
import stat
import subprocess
import sys
import tarfile
import tempfile
import uuid

import build_node_bootstrap_assets as bootstrap

INVENTORY = "borealis-node-images-linux-amd64.json"
ROLES = ("api-backend", "borealis-operator", "job-scheduler", "postgres-db",
         "remote-desktop-guacd", "site-worker", "traefik-edge", "webui-frontend",
         "wireguard-tunnel")
MAX_ARCHIVE = (2 << 30) - 1
INITIAL_DB = "borealis-initial-db"
INITIAL_DB_SOURCE = "Data/Engine/Containers/api-backend/dist/" + INITIAL_DB
INITIAL_DB_TARGET = "usr/local/bin/" + INITIAL_DB


def unique_object(pairs):
    result, seen = {}, set()
    for key, value in pairs:
        if key.lower() in seen:
            raise ValueError("ambiguous image JSON")
        seen.add(key.lower())
        result[key] = value
    return result


def source_path(snapshot: Path, value: str, *, directory=False) -> Path:
    if not isinstance(value, str) or not value or Path(value).is_absolute():
        raise ValueError("invalid image build input")
    resolved = (snapshot / value).resolve(strict=True)
    if not resolved.is_relative_to(snapshot) or (not resolved.is_dir() if directory else not resolved.is_file()):
        raise ValueError("image build input escapes isolated source")
    return resolved


def run(args: list[str], *, env=None, timeout=1800, capture=False):
    result = subprocess.run(args, env=env, timeout=timeout, check=True,
                            stdout=subprocess.PIPE if capture else None)
    return result.stdout if capture else None


def normalize_index(source: Path, destination: Path, reference: str) -> None:
    """Fix the import reference, preserving every hashed image/layer byte.

    No layer is extracted. The shared Go verifier checks the complete output
    before an asset can be retained or its inventory written.
    """
    if source.stat().st_size > MAX_ARCHIVE:
        raise ValueError("image archive exceeds release asset bound")
    seen = set()
    with tarfile.open(source, "r:") as src, destination.open("xb") as output:
        with tarfile.open(fileobj=output, mode="w", format=tarfile.USTAR_FORMAT) as dst:
            for entry in src:
                name = entry.name.rstrip("/")
                if name in seen or len(seen) >= 260 or entry.size < 0 or entry.size > MAX_ARCHIVE:
                    raise ValueError("ambiguous OCI export")
                seen.add(name)
                if entry.isdir():
                    if name not in ("blobs", "blobs/sha256"):
                        raise ValueError("foreign OCI export directory")
                    continue
                if not entry.isfile() or not (name in ("index.json", "oci-layout") or
                        name.startswith("blobs/sha256/") and bootstrap.re.fullmatch(
                            r"blobs/sha256/[0-9a-f]{64}", name)):
                    raise ValueError("foreign OCI export member")
                reader = src.extractfile(entry)
                if name == "index.json":
                    if entry.size > 1024 * 1024:
                        raise ValueError("oversized OCI index")
                    index = json.loads(reader.read().decode("utf-8"), object_pairs_hook=unique_object)
                    if index.get("schemaVersion") != 2 or len(index.get("manifests", [])) != 1:
                        raise ValueError("release image must contain one platform without attestations")
                    descriptor = index["manifests"][0]
                    descriptor["annotations"] = {"org.opencontainers.image.ref.name": reference,
                                                 "io.containerd.image.name": reference}
                    data = json.dumps(index, sort_keys=True, separators=(",", ":")).encode()
                    reader = io.BytesIO(data)
                    entry.size = len(data)
                header = tarfile.TarInfo(name)
                header.size, header.mode = entry.size, 0o644
                dst.addfile(header, reader)
    if destination.stat().st_size > MAX_ARCHIVE:
        raise ValueError("normalized OCI image exceeds release asset bound")


def build_runtime(source: Path, go_bin: str, *, protected=False) -> Path:
    dist = source / "Data/Engine/Containers/api-backend/dist"
    dist.mkdir(parents=True, exist_ok=True)
    manager = dist / "borealis-node-manager"
    bootstrap.build_manager(source, manager, go_bin, protected=protected)
    env = os.environ.copy()
    env.update(GOWORK="off", GOTOOLCHAIN="local", GOOS="linux", GOARCH="amd64",
               CGO_ENABLED="0", GOFLAGS="-mod=readonly -tags=borealis_c2" if protected else "-mod=readonly")
    for name in ("api-backend", "wireguard-control", "wireguard-control-client", "wireguard-route-daemon"):
        run([go_bin, "-C", str(dist.parent), "build", "-trimpath", "-buildvcs=false",
             "-ldflags=-buildid=", "-o", str(dist / name), "./cmd/" + name], env=env, timeout=600)
        (dist / name).chmod(0o755)
    if protected:
        # A distinct entry point in the same package. Never add this tag to
        # the shared GOFLAGS used for the API or other runtime roles.
        # Go permits unknown tags on an older checkout. Require the
        # separate main source so that checkout cannot package an API here.
        source_path(source, "Data/Engine/Containers/api-backend/cmd/api-backend/initial_db_entry_linux.go")
        helper = dist / INITIAL_DB
        if helper.exists() or helper.is_symlink():
            raise ValueError("initial database helper output already exists")
        run([go_bin, "-C", str(dist.parent), "build", "-tags=borealis_c2,borealis_initial_db",
             "-trimpath", "-buildvcs=false", "-ldflags=-buildid=", "-o", str(helper),
             "./cmd/api-backend"], env=env, timeout=600)
        helper.chmod(0o755)
    shutil.copy(dist / "api-backend", dist / "borealis-cluster-controller")
    return manager


def private_worker_recipe(snapshot: Path, item: dict, directory: Path) -> Path:
    # Only this isolated recipe consumes the additional Go output. Retained
    # Worker images are ineligible here. BuildKit can reuse unchanged layers
    # and keys the final COPY on the exact output of the protected build.
    if item.get("context") != "." or item.get("dockerfile") != "Data/Engine/Containers/site-worker/Dockerfile":
        raise ValueError("unexpected private worker build inputs")
    source = source_path(snapshot, item["dockerfile"]).read_bytes()
    helper = source_path(snapshot, INITIAL_DB_SOURCE)
    if helper != snapshot / INITIAL_DB_SOURCE or helper.stat().st_size == 0:
        raise ValueError("invalid private database helper")
    directory.mkdir()
    recipe = directory / "Dockerfile"
    recipe.write_bytes(source + f"\nCOPY --chmod=0755 {INITIAL_DB_SOURCE} /{INITIAL_DB_TARGET}\n".encode())
    return recipe


def verify_private_worker(archive: Path, proof: dict, helper: Path) -> None:
    # The Go verifier has checked the OCI manifest and every compressed
    # layer. Require the final filesystem layer to contain our build output,
    # even if an old worker image was returned by the development builder.
    layer = proof["layers"][-1]["digest"].removeprefix("sha256:")
    with tarfile.open(archive, "r:") as image:
        blob = image.extractfile("blobs/sha256/" + layer)
        with tarfile.open(fileobj=blob, mode="r|gz") as files:
            found = False
            for member in files:
                if member.isdir():
                    continue
                if (found or not member.isfile() or member.name.removeprefix("./") != INITIAL_DB_TARGET
                        or member.mode != 0o755 or member.size != helper.stat().st_size
                        or hashlib.file_digest(files.extractfile(member), "sha256").hexdigest() != bootstrap.digest(helper)):
                    raise ValueError("private worker helper layer mismatch")
                found = True
            if not found:
                raise ValueError("missing private worker helper")


# Development workers receive only this private BuildKit socket. The release
# builder continues to use its ephemeral buildx instance in GitHub Actions.
DEV_BUILDKIT = Path("/run/borealis-buildkit/buildkitd.sock")
WEBUI_BUILD_INPUTS = Path("/build-inputs/webui")
# linux/amd64 manifest from the Node 22 Alpine index used by the Engine.
TRAEFIK_AMD64_SHA256 = "cb035e329ea90292290e0199a062aa9bbc78e427356a63a0f8d31e40b058b3bb"
WEBUI_NODE_SHA256 = "12f54cafa58d0e96554ae05871e29663ff7241836377dc9a7916449b8adb062c"


def development_builder():
    try:
        mode = DEV_BUILDKIT.lstat().st_mode
    except FileNotFoundError:
        mode = 0
    if not stat.S_ISSOCK(mode) or DEV_BUILDKIT.resolve() != DEV_BUILDKIT:
        raise ValueError("changed development images require the dedicated BuildKit worker socket")
    return ["buildctl", "--addr", "unix://" + str(DEV_BUILDKIT)]


def release_image_command(docker, builder, context, dockerfile, item, reference, exported, labels):
    args = [docker, "buildx", "build", "--builder", builder, "--platform", "linux/amd64",
            "--provenance=false", "--sbom=false", "--tag", reference,
            "--output", f"type=oci,oci-mediatypes=true,compression=gzip,dest={exported}",
            "--file", str(dockerfile)]
    for label in labels:
        args.extend(["--label", label])
    if "targets" in item:
        args += ["--target", item["targets"]["prod"]]
    args += [str(context)]
    return args


def buildkit_image_command(builder, context, dockerfile, item, reference, exported, labels):
    args = [*builder, "build", "--frontend", "dockerfile.v0",
            "--local", f"context={context}", "--local", f"dockerfile={dockerfile.parent}",
            "--opt", f"filename={dockerfile.name}", "--opt", "platform=linux/amd64",
            "--output", f"type=oci,name={reference},oci-mediatypes=true,compression=gzip,dest={exported}"]
    for label in labels:
        args.extend(["--opt", "label:" + label])
    if "targets" in item:
        args.extend(["--opt", "target=" + item["targets"]["prod"]])
    return args


def development_image_command(builder, context, dockerfile, item, reference, exported, labels):
    args = buildkit_image_command(builder, context, dockerfile, item, reference, exported, labels)
    if (item.get("dockerfile") == "Data/Engine/Containers/webui-frontend/Dockerfile"
            and os.environ.get("BOREALIS_BUILD_INPUTS_OFFLINE") == "1"):
        node = WEBUI_BUILD_INPUTS / WEBUI_NODE_SHA256
        lock = source_path(context, "data/web-interface/package-lock.json")
        npm = WEBUI_BUILD_INPUTS / bootstrap.digest(lock)
        if not (npm / "_cacache").is_dir() or not (node / "oci-layout").is_file():
            raise ValueError("offline WebUI build requires the pinned Node layout and a cache for this npm lockfile")
        args.extend(["--oci-layout", f"node={node}",
                     "--opt", f"context:node:22-alpine=oci-layout://node@sha256:{WEBUI_NODE_SHA256}",
                     "--local", f"npm-seed={npm}", "--opt", "context:borealis-npm-seed=local:npm-seed",
                     "--opt", "build-arg:NPM_CONFIG_OFFLINE=true"])
    if (item.get("dockerfile") == "Data/Engine/Containers/traefik-edge/Dockerfile"
            and os.environ.get("BOREALIS_BUILD_INPUTS_OFFLINE") == "1"):
        layout = WEBUI_BUILD_INPUTS / TRAEFIK_AMD64_SHA256
        if not (layout / "oci-layout").is_file():
            raise ValueError("offline edge build requires the pinned Traefik OCI layout")
        args.extend(["--oci-layout", f"traefik={layout}", "--opt",
                     f"context:traefik:v3.7=oci-layout://traefik@sha256:{TRAEFIK_AMD64_SHA256}"])
    return args


def build_assets(*, source: Path, release: str, source_sha: str, repository: str,
                 output_dir: Path, go_bin: str, docker: str = "docker", reuse=None,
                 protected_inputs=None) -> dict:
    if protected_inputs is not None and release != "dev-src-" + source_sha:
        raise ValueError("protected runtime requires exact private source")
    if not bootstrap.packaging_identity(release, source_sha) or not bootstrap.REPOSITORY.fullmatch(repository):
        raise ValueError("invalid immutable image release identity")
    if reuse is not None and not release.startswith("dev-src-"):
        raise ValueError("component reuse requires a development snapshot")
    output_dir = output_dir.resolve()
    # Dedicated output directory: an interrupted or previous packaging run is
    # never overwritten. Nothing is uploaded until the complete inventory exists.
    output_dir.mkdir(parents=True, exist_ok=False)
    try:
        with tempfile.TemporaryDirectory(prefix="borealis-release-images-") as temporary:
            root = Path(temporary)
            snapshot = root / "source"
            bootstrap.source_snapshot(source, snapshot, release, source_sha, repository)
            manifest = json.loads((snapshot / "Data/Engine/Containers/build-manifest.json").read_text(), object_pairs_hook=unique_object)
            if set(manifest["services"]) != set(ROLES):
                raise ValueError("release production role inventory changed")
            reused = {}
            input_digests = {}
            layers = {}
            if reuse:
                import development_image_update as update
                base_inventory = reuse.inventory(INVENTORY)
                if [i["role"] for i in base_inventory["images"]] != list(ROLES):
                    raise ValueError("retained role inventory mismatch")
                for i in base_inventory["images"]:
                    role = i["role"]
                    # A release may have identical source and different build
                    # selection. Never inherit the public executable/recipe.
                    if protected_inputs is not None and role in {
                            "site-worker", "webui-frontend", "wireguard-tunnel",
                            "api-backend", "job-scheduler", "borealis-operator"}:
                        continue
                    paths = reuse.role_inputs(snapshot, manifest["services"][role])
                    changed = reuse.changed_inputs(paths) if paths else None
                    if changed == []:
                        if i["image"] != f"docker.io/borealis-engine/{role}:release-{reuse.base}":
                            raise ValueError("retained image build source mismatch")
                        reused[role] = i
                        input_digests[role] = reuse.inputs(paths, reuse.current)
                    else:
                        copies = update.binary_layer(role, snapshot, manifest["services"][role], changed)
                        if copies:
                            layers[role] = (i, copies)
                    method = "retained" if role in reused else "binary layer" if role in layers else "full Dockerfile"
                    # JSON escaping preserves filenames without allowing terminal
                    # controls, arbitrary lines or unbounded log output.
                    summary = {"role": role, "build": method, "base_sha": reuse.base}
                    if changed is None:
                        summary["reason"] = "unresolved Dockerfile inputs"
                    elif changed:
                        summary["changed_input_count"] = len(changed)
                        summary["changed_input_sample"] = [name[:180] for name in changed[:4]]
                    print(json.dumps(summary, ensure_ascii=True, sort_keys=True), file=sys.stderr, flush=True)
            dev_builder = development_builder() if release.startswith("dev-src-") and len(reused) < len(ROLES) else None
            verifier = None
            if len(reused) != len(ROLES):
                verifier = (build_runtime(snapshot, go_bin, protected=True) if protected_inputs is not None
                            else build_runtime(snapshot, go_bin))
            builder = "borealis-release-" + uuid.uuid4().hex
            created = False
            images = []
            try:
                if verifier and not dev_builder:
                    run([docker, "buildx", "create", "--driver", "docker-container", "--name", builder], timeout=120)
                    created = True
                for role in ROLES:
                    if role in reused:
                        proof = reused[role]
                        reuse.copy(f"borealis-node-image-{role}-linux-amd64.oci.tar", output_dir,
                                   proof["archive_sha256"], proof["archive_bytes"])
                        images.append(proof)
                        continue
                    item = manifest["services"][role]
                    dockerfile = source_path(snapshot, item["dockerfile"])
                    context = source_path(snapshot, item["context"], directory=True)
                    reference = f"docker.io/borealis-engine/{role}:release-{source_sha}"
                    exported = root / f"{role}.oci.tar"
                    archive = output_dir / f"borealis-node-image-{role}-linux-amd64.oci.tar"
                    labels = [f"org.opencontainers.image.revision={source_sha}",
                              f"org.opencontainers.image.source=https://github.com/{repository}",
                              f"io.borealis.service={role}"]
                    protected_worker = protected_inputs is not None and role == "site-worker"
                    if protected_worker:
                        dockerfile = private_worker_recipe(snapshot, item, root / "private-worker")
                    if role in layers:
                        proof, copies = layers[role]
                        update.build_layer(run, dev_builder, reuse, role, proof, snapshot, copies,
                                           root, reference, exported, labels)
                    elif protected_inputs is not None and role == "webui-frontend":
                        from engine_boot_inputs import private_webui_command
                        args = private_webui_command(snapshot, repository, source_sha, protected_inputs,
                                                     WEBUI_BUILD_INPUTS, root / "verified-web")
                        exported = root / "verified-web" / "webui-frontend.oci.tar"
                    elif dev_builder:
                        args = development_image_command(dev_builder, context, dockerfile, item, reference, exported, labels)
                        if protected_worker:
                            args.extend(["--opt", "build-arg:BOREALIS_BUILD_VARIANT=borealis_c2"])
                    else:
                        args = release_image_command(docker, builder, context, dockerfile, item,
                                                     reference, exported, labels)
                    if role not in layers:
                        run(args)
                    normalize_index(exported, archive, reference)
                    measured = run([str(verifier), "image-archive-proof", "--archive", str(archive),
                                    "--role", role, "--source-sha", source_sha], timeout=600, capture=True)
                    proof = json.loads(measured)
                    if protected_worker:
                        verify_private_worker(archive, proof, snapshot / INITIAL_DB_SOURCE)
                    images.append(proof)
                    exported.unlink()
            finally:
                if created:
                    # Remove only this packager's private builder/cache. Never
                    # change the selected builder or prune operator Docker state.
                    run([docker, "buildx", "rm", builder], timeout=120)
            inventory = dict(version=1, repository=repository, release=release, source_sha=source_sha,
                             platform="linux-amd64", images=images)
            if reused:
                inventory.update(version=2, retained_release=reuse.directory.name, reused={
                    role: {"source_sha": reuse.base, "inputs_sha256": input_digests[role]} for role in reused})
            (output_dir / INVENTORY).write_text(json.dumps(inventory, sort_keys=True, separators=(",", ":")) + "\n")
            return inventory
    except BaseException:
        shutil.rmtree(output_dir)
        raise


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("release", "source-sha", "repository"):
        parser.add_argument("--" + name, required=True)
    parser.add_argument("--source", required=True, type=Path)
    parser.add_argument("--output-dir", required=True, type=Path)
    parser.add_argument("--go-bin", default="go")
    parser.add_argument("--docker", default="docker")
    build_assets(**vars(parser.parse_args()))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
