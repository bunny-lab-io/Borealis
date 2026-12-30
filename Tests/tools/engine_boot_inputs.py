"""Offline D1 consumers. Nothing here downloads, publishes, installs or grants trust."""
import hashlib
import re
import tarfile
from pathlib import Path

import resolve_node_external_images as oci
from engine_input_plan import (Content, SUITES, decode, digest, k3s, packages,
                               regular_reader, require, source_bytes)


def resolve_operand(reference, actual, platform, config, read):
    """Reuse the production pin resolver with independently retained OCI documents."""
    if not re.fullmatch(r"ghcr\.io/cloudnative-pg/postgresql:[\w.-]+", reference):
        raise ValueError("unexpected PostgreSQL repository")
    documents = {}

    def capture(ref):
        documents[ref] = read(ref)
        return documents[ref]

    pin = oci.resolve_reference(reference, capture)
    repo = reference.split(":")[0]
    require("operand index", repo + "@" + pin["index_digest"], actual)
    require("operand platform", pin["manifest_digest"], platform)
    require("operand config", pin["config_digest"], config)
    raw = read(repo + "@" + config)
    require("operand config content", digest(raw), Content(config[7:], pin["config_bytes"]))
    model = decode(raw)
    require("operand architecture", (model["os"], model["architecture"]), ("linux", "amd64"))
    layers = decode(documents[repo + "@" + platform])["layers"]
    require("rootfs coverage", len(model["rootfs"]["diff_ids"]), len(layers))
    # Descriptors alone cannot substitute for the consumer's archive proof.
    return tuple(Content(item["digest"][7:], item["size"]) for item in layers)


def verified_node_base(directory, expected):
    """Verify a Linux/amd64 manifest and all compressed bytes in the local OCI layout."""
    if not oci.DIGEST.fullmatch(expected) or directory.resolve() != directory.absolute():
        raise ValueError("expected immutable local OCI layout")
    blobs = directory / "blobs" / "sha256"
    if blobs.resolve() != blobs.absolute():
        raise ValueError("redirected blob directory")
    path = blobs / expected[7:]
    size = path.lstat().st_size
    if not 0 < size <= oci.MAX_DOCUMENT:
        raise ValueError("invalid manifest length")
    with regular_reader(path, size) as stream:
        raw = stream.read(size)
    require("base manifest", "sha256:" + digest(raw).sha256, expected)
    manifest = oci.document(raw, oci.MANIFEST_TYPES)
    config, layers = manifest["config"], manifest["layers"]
    if (not oci.descriptor(config, oci.CONFIG_TYPES, oci.MAX_DOCUMENT) or not 1 <= len(layers) <= 128
            or any(not oci.descriptor(item, oci.LAYER_TYPES, 2**31 - 1) for item in layers)):
        raise ValueError("invalid WebUI base descriptor")
    for item in (config, *layers):
        with regular_reader(blobs / item["digest"][7:], item["size"]) as stream:
            require("base blob", "sha256:" + hashlib.file_digest(stream, "sha256").hexdigest(), item["digest"])
            if item is config:
                stream.seek(0)
                model = decode(stream.read(item["size"]))
    require("WebUI platform", (model["os"], model["architecture"]), ("linux", "amd64"))
    require("base layer count", len(model["rootfs"]["diff_ids"]), len(layers))
    return tuple(model["rootfs"]["diff_ids"])


def boot_names(suite):
    archive = next((archive for name, _, _, archive in SUITES if name == suite), None)
    if not archive:
        raise ValueError("unsupported host suite")
    return k3s.INSTALLER, k3s.BINARY, k3s.ARCHIVE, archive


def verify_host_inputs(repo, plan, directory, suite):
    """Read the exact first-server inputs, without extracting or running them."""
    plan.root.check(repo)
    names = boot_names(suite)
    lock = next(path for name, path, _, _ in SUITES if name == suite)
    package_plan, sha = packages.parse_plan(source_bytes(repo, plan.root, lock))
    pins = package_plan["packages"]
    if (suite, sha, len(pins)) not in plan.suites:
        raise ValueError("host plan changed")
    objects = dict(plan.objects)
    server = decode(source_bytes(repo, plan.root, k3s.LOCK))
    for key, name in zip(("installer", "binary", "archive"), names[:3]):
        require(key, objects[name], Content(server[key]["sha256"], server[key]["size"]))
    for name in names:
        family = "k3s" if name != names[-1] else "host_package"
        path = (directory / family if plan.root.channel == "development" else directory) / name
        if path.resolve() != path.absolute():
            raise ValueError("redirected first-boot input")
        with regular_reader(path, objects[name].size) as stream:
            require(name, hashlib.file_digest(stream, "sha256").hexdigest(), objects[name].sha256)
            if family == "host_package":
                stream.seek(0)
                verify_packages(stream, pins)
    return tuple((name, objects[name]) for name in names)


def verify_packages(stream, pins):
    with tarfile.open(fileobj=stream, mode="r|") as archive:
        for pin in pins:
            member = archive.next()
            if (member is None or not member.isfile() or member.name != pin["file"]
                    or Path(member.name).name != member.name or member.size != pin["size"]):
                raise ValueError("package inventory mismatch")
            with archive.extractfile(member) as data:
                require("host package", hashlib.file_digest(data, "sha256").hexdigest(), pin["sha256"])
        if archive.next() is not None:
            raise ValueError("unexpected package")


def web_recipe(dockerfile, resolved, lock):
    """Return dependency keys only for three matching, independently pinned stages."""
    stages = re.findall(r"(?im)^FROM\s+(node:\S+)\s+AS\s+(\S+)\s*$", dockerfile.decode())
    if (stages != [("node:22-alpine", stage) for stage in ("deps", "build", "prod")]
            or set(resolved) != {"deps", "build", "prod"} or len(set(resolved.values())) != 1
            or not oci.DIGEST.fullmatch(resolved["prod"])):
        raise ValueError("WebUI base or stage drift")
    return digest(dockerfile), digest(lock), resolved["prod"]


def changed_families(previous, current):
    """Plan only. No change still requires byte verification on the target."""
    if previous.root.repository != current.root.repository:
        raise ValueError("repository mismatch")
    def changed(before, after):
        a = {name: values for name, *values in before}
        b = {name: values for name, *values in after}
        return tuple(sorted(k for k in a.keys() | b.keys() if a.get(k) != b.get(k)))

    names = set(boot_names("noble")[:3])
    return {
        "images": changed(previous.images, current.images),
        "host": changed(previous.suites, current.suites),
        "k3s": tuple(k for k in changed(previous.objects, current.objects) if k in names),
        "dependencies": changed(previous.dependencies, current.dependencies),
        "source": changed(previous.source_inputs, current.source_inputs),
    }
