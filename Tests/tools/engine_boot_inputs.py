"""Offline D1 consumers. Nothing here downloads, publishes, installs or grants trust."""
from dataclasses import dataclass, replace
import base64
import gzip
import hashlib
import re
import tarfile
from pathlib import Path

import resolve_node_external_images as oci
from engine_input_plan import (Content, INITIAL_IMAGES, Root, SUITES, bootstrap, decode, digest, images, k3s, packages,
                               regular_reader, require, source_bytes)


def resolve_operand(reference, actual, platform, config, read):
    """Reuse the production pin resolver with independently retained OCI documents."""
    if not re.fullmatch(r"ghcr\.io/cloudnative-pg/postgresql:[1-9][0-9]*\.[0-9]+-system-[a-z]+", reference):
        raise ValueError("unexpected PostgreSQL repository")
    if actual.split("@")[0] != reference.split(":")[0]:
        raise ValueError("foreign operand")
    return _verify_image(reference, actual, platform, config, read)


def _verify_image(tag, actual, platform, config, read):
    # Read only by digest. Even the index must never be looked up by tag.
    if "@" not in actual or not oci.DIGEST.fullmatch(actual.split("@", 1)[1]):
        raise ValueError("missing immutable index")
    documents = {}

    def capture(ref):
        documents[ref] = read(ref)
        return documents[ref]

    pin = oci.inspect_documents(actual, capture)
    repo = actual.split("@")[0]
    require("operand platform", pin["manifest_digest"], platform)
    require("operand config", pin["config_digest"], config)
    raw = read(repo + "@" + config)
    require("operand config content", digest(raw), Content(config[7:], pin["config_bytes"]))
    model = decode(raw)
    require("operand architecture", (model["os"], model["architecture"]), ("linux", "amd64"))
    # CNPG selects upgrade behavior from the tag. Check the authenticated
    # version label too, before allowing a tag and digest to travel together.
    if repo == "ghcr.io/cloudnative-pg/postgresql":
        require("operand version", model["config"]["Labels"]["org.opencontainers.image.version"],
                tag.split(":")[1].split("-")[0])
    elif [v for v in model["config"]["Env"] if v.startswith("NODE_VERSION=")] != ["NODE_VERSION=22.24.0"]:
        raise ValueError("WebUI runtime revision differs from reviewed input")
    layers = decode(documents[repo + "@" + platform])["layers"]
    require("rootfs coverage", len(model["rootfs"]["diff_ids"]), len(layers))
    if any(not isinstance(i, str) or not oci.DIGEST.fullmatch(i) for i in model["rootfs"]["diff_ids"]):
        raise ValueError("invalid rootfs binding")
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
    expanded = 0
    for index, item in enumerate((config, *layers)):
        with regular_reader(blobs / item["digest"][7:], item["size"]) as stream:
            require("base blob", "sha256:" + hashlib.file_digest(stream, "sha256").hexdigest(), item["digest"])
            if item is config:
                stream.seek(0)
                model = decode(stream.read(item["size"]))
                require("WebUI platform", (model["os"], model["architecture"]), ("linux", "amd64"))
                require("base layer count", len(model["rootfs"]["diff_ids"]), len(layers))
            else:
                stream.seek(0)
                data = stream if item["mediaType"].endswith(".tar") else gzip.GzipFile(fileobj=stream)
                with data:
                    sha = hashlib.sha256()
                    while chunk := data.read(1 << 20):
                        expanded += len(chunk)
                        if expanded > 32 << 30:
                            raise ValueError("WebUI base exceeds expansion budget")
                        sha.update(chunk)
                require("WebUI layer DiffID", "sha256:" + sha.hexdigest(), model["rootfs"]["diff_ids"][index-1])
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


# Isolated common producer. No published or development workflow selects it.
WEB = "Data/Engine/Containers/webui-frontend"


@dataclass(frozen=True)
class ProducerInputs:
    root: Root
    image_lock: Content
    operand: str  # CNPG requires tag+index
    acquisition: str  # native digest-only transport
    operand_manifest: str
    operand_config: str
    operand_layers: tuple[Content, ...]
    web_manifest: str
    dockerfile: bytes
    npm_lock: Content
    context_tree: str


OPERAND_ARCHIVE = "borealis-node-postgresql-linux-amd64.oci.tar"


def with_operand(plan, inputs, proof):
    """Extend a private delivery plan using a trusted local native inspection.

    Never use a receipt from the sender or add this object to the published
    inventory. The receiver independently stages against the same pins.
    """
    require("operand source", plan.root, inputs.root)
    require("dynamic image slot", plan.dynamic_images, ("source-postgresql-runtime",))
    require("image lock", dict(plan.source_inputs).get(INITIAL_IMAGES), inputs.image_lock)
    if OPERAND_ARCHIVE in dict(plan.objects):
        raise ValueError("ambiguous or historical operand plan")
    require("transport", proof["reference"], inputs.acquisition)
    require("operand index", proof["index_digest"], inputs.operand.split("@")[1])
    require("operand platform", proof["manifest_digest"], inputs.operand_manifest)
    require("operand config", proof["config_digest"], inputs.operand_config)
    require("operand layers", [(layer["digest"], layer["blob_bytes"]) for layer in proof["layers"]],
            [("sha256:" + item.sha256, item.size) for item in inputs.operand_layers])
    whole = Content(proof["archive_sha256"], proof["archive_bytes"])
    if whole.size > images.MAX_ARCHIVE:
        raise ValueError("oversize operand archive")
    return replace(plan, objects=tuple(sorted((*plan.objects, (OPERAND_ARCHIVE, whole)))))


def verify_npm_seed(lock, npm):
    """Verify the content of the offline Linux/x64 cache once per unique lock entry."""
    document = decode(lock)
    require("npm lock format", document.get("lockfileVersion"), 3)
    packages = document["packages"]
    if not isinstance(packages, dict) or "" not in packages:
        raise ValueError("missing npm package table")
    verified = set()
    for name, item in packages.items():
        if name == "":
            continue
        matches = True
        for key, target in (("os", "linux"), ("cpu", "x64")):
            values = item.get(key, [target])
            if not isinstance(values, list) or not values or not all(
                    isinstance(v, str) and re.fullmatch("[a-z0-9_]+", v) for v in values):
                raise ValueError("unrecognized npm target constraint")
            matches &= target in values
        if not matches:
            if item.get("optional") is not True:
                raise ValueError("unsupported required npm dependency")
            continue
        integrity = item.get("integrity", "")
        if not isinstance(integrity, str) or not integrity.startswith("sha512-"):
            raise ValueError("expected a locked npm SHA-512 digest")
        key = base64.b64decode(integrity[7:], validate=True).hex()
        if len(key) != 128:
            raise ValueError("invalid npm archive digest")
        if key in verified:
            continue
        path = npm / "_cacache/content-v2/sha512" / key[:2] / key[2:4] / key[4:]
        if path.resolve() != path or not path.is_file():
            raise ValueError("missing or redirected npm archive")
        with regular_reader(path, path.lstat().st_size) as stream:
            require("npm archive", hashlib.file_digest(stream, "sha512").hexdigest(), key)
        verified.add(key)
    if not verified:
        raise ValueError("empty Linux/x64 npm dependency set")
    return len(verified)


def producer_inputs(source, root, read, *, npm=None):
    """Use immutable documents only. Caller supplies authenticated root and local OCI reader."""
    root.check(source)
    raw_pins = source_bytes(source, root, INITIAL_IMAGES)
    pins = decode(raw_pins)
    require("producer image set", set(pins), {"postgres", "webui"})
    verified = {}
    for role in ("postgres", "webui"):
        item = pins[role]
        require("producer pin fields", set(item), {"image", "amd64", "config"})
        tag, _, index = item["image"].partition("@")
        if ((role == "webui" and tag != "docker.io/library/node:22-alpine")
                or any(not oci.DIGEST.fullmatch(k) or k.endswith("0"*64)
                       for k in (index, item["amd64"], item["config"]))):
            raise ValueError("invalid producer pin")
        ref = tag.split(":")[0] + "@" + index
        verify = resolve_operand if role == "postgres" else _verify_image
        verified[role] = ref, verify(tag, ref, item["amd64"], item["config"], read)

    # Build both channels from one effective production recipe. A local named
    # context overrides the first stage. Even without the override it is pinned.
    web = pins["webui"]
    raw = source_bytes(source, root, WEB + "/Dockerfile")
    stages = [line.split() for line in raw.decode().splitlines() if re.match(r"(?i)^\s*FROM\s+", line)]
    expected = [("scratch", "borealis-npm-seed"), ("node:22-alpine", "deps"), ("deps", "source"),
                ("source", "dev"), ("node:22-alpine", "build"), ("node:22-alpine", "prod")]
    require("WebUI stage graph", stages, [["FROM", base, "AS", alias] for base, alias in expected])
    # Cross-stage copies and cache mounts can also pull undeclared images.
    references = re.findall(rb"(?i)(?:--|,)from=([^,\s]+)", raw)
    require("WebUI cross-stage inputs", references, [b"borealis-npm-seed", b"deps", b"build"])
    if raw.count(b"FROM node:22-alpine AS ") != 3:
        raise ValueError("WebUI stage drift")
    pinned = "docker.io/library/node:22-alpine@" + web["amd64"]
    recipe = (f"FROM {pinned} AS borealis-node-base\n".encode() +
              raw.replace(b"FROM node:22-alpine AS ", b"FROM borealis-node-base AS "))
    lock = source_bytes(source, root, WEB + "/data/web-interface/package-lock.json")
    lock_id = digest(lock)
    if npm is not None:
        if npm.resolve() != npm or npm.name != lock_id.sha256:
            raise ValueError("lock-specific npm cache required")
        verify_npm_seed(lock, npm)
    tree = bootstrap.git(source, "rev-parse", root.revision + ":" + WEB)
    acquisition, layers = verified["postgres"]
    return ProducerInputs(root, digest(raw_pins), pins["postgres"]["image"], acquisition,
                          pins["postgres"]["amd64"], pins["postgres"]["config"], layers,
                          web["amd64"], recipe, lock_id, tree)


def webui_command(source, root, read, node, npm, output, *, release_builder=None):
    """Prepare a recipe in isolated scratch. Do not invoke a builder or import an image."""
    if npm is None:
        raise ValueError("missing offline npm cache")
    inputs = producer_inputs(source, root, read, npm=npm)
    require("checked-out revision", bootstrap.git(source, "rev-parse", "HEAD"), root.revision)
    require("clean WebUI context", bootstrap.git(source, "status", "--porcelain", "--ignored",
                                                "--untracked-files=all", "--", WEB), "")
    item = decode(source_bytes(source, root, "Data/Engine/Containers/build-manifest.json"))["services"]["webui-frontend"]
    require("production WebUI", (item["dockerfile"], item["context"], item["targets"]["prod"]),
            (WEB + "/Dockerfile", WEB, "prod"))
    context = images.source_path(source, WEB, directory=True)
    if node.resolve() != node:
        raise ValueError("verified local layout required")
    for path in (node / "oci-layout", node / "index.json"):
        size = path.lstat().st_size
        if not 0 < size <= oci.MAX_DOCUMENT:
            raise ValueError("unbounded layout document")
        with regular_reader(path, size) as data:
            doc = decode(data.read(size))
        if path.name == "oci-layout":
            require("OCI layout", doc["imageLayoutVersion"], "1.0.0")
        else:
            entries = doc["manifests"]
            if (doc["schemaVersion"] != 2 or len(entries) != 1
                    or not oci.descriptor(entries[0], oci.MANIFEST_TYPES, oci.MAX_DOCUMENT)
                    or entries[0]["digest"] != inputs.web_manifest
                    or entries[0]["size"] != (node / "blobs/sha256" / inputs.web_manifest[7:]).lstat().st_size):
                raise ValueError("wrong local WebUI image")
    verified_node_base(node, inputs.web_manifest)
    if output.resolve() != output or output.is_relative_to(context):
        raise ValueError("isolated recipe scratch required")
    private = root.channel == "development"
    if private != (release_builder is None) or (not private and not release_builder):
        raise ValueError("producer channel mismatch")
    output.mkdir(mode=0o700, exist_ok=False)
    dockerfile = output / "Dockerfile"
    dockerfile.write_bytes(inputs.dockerfile)
    reference = "docker.io/borealis-engine/webui-frontend:release-" + root.revision
    labels = ["org.opencontainers.image.revision=" + root.revision,
              "org.opencontainers.image.source=https://github.com/" + root.repository,
              "io.borealis.service=webui-frontend"]
    args = context, dockerfile, item, reference, output / "webui-frontend.oci.tar", labels
    if private:
        cmd = images.buildkit_image_command(["buildctl", "--addr", "unix://" + str(images.DEV_BUILDKIT)], *args)
        cmd += ["--oci-layout", f"node={node}", "--opt",
                f"context:borealis-node-base=oci-layout://node@{inputs.web_manifest}",
                "--local", f"npm-seed={npm}", "--opt", "context:borealis-npm-seed=local:npm-seed",
                "--opt", "build-arg:NPM_CONFIG_OFFLINE=true"]
        return inputs, cmd
    cmd = images.release_image_command("docker", release_builder, *args)
    cmd[-1:-1] = ["--build-context", f"borealis-node-base=oci-layout://{node}@{inputs.web_manifest}",
                  "--build-context", f"borealis-npm-seed={npm}", "--build-arg", "NPM_CONFIG_OFFLINE=true"]
    return inputs, cmd


# Only the protected private preparer consumes this overlay. In particular,
# controller.yaml and the published install manifest remain unchanged.
QUORUM_OVERLAY = "Data/Engine/K3s/cluster/protected/quorum.json"


def protected_controller(repo, root):
    if root.channel != "development":
        raise ValueError("private controller only")
    root.check(repo)
    raw = source_bytes(repo, root, QUORUM_OVERLAY)
    version = "rbac.authorization.k8s.io"
    common = {"apiVersion": version + "/v1",
              "metadata": {"namespace": "borealis", "name": "borealis-controller-quorum"}}
    rule = {"apiGroups": ["postgresql.cnpg.io"], "resources": ["failoverquorums"],
            "resourceNames": ["borealis-postgres"], "verbs": ["get"]}
    ref = {"apiGroup": version, "kind": "Role", "name": common["metadata"]["name"]}
    account = {"kind": "ServiceAccount", "name": "borealis-cluster-controller", "namespace": "borealis"}
    require("quorum overlay", decode(raw), {"apiVersion": "v1", "kind": "List", "items": [
        dict(common, kind="Role", rules=[rule]), dict(common, kind="RoleBinding", roleRef=ref, subjects=[account])]})
    return raw


def protected_destination(repo, plan, producer, proof):
    """Rebuild the destination plan from approved inputs, never from a transfer.

    The caller supplies the catalog from inspect_inputs and the existing trusted
    native inspection. Neither a sender credential nor a range map can replace
    the pinned index, platform, config, layers and source-controlled overlay.
    """
    extended = with_operand(plan, producer, proof)
    if len(dict(extended.objects)) != len(extended.objects):
        raise ValueError("ambiguous preparation assets")
    rbac = protected_controller(repo, extended.root)
    if QUORUM_OVERLAY in dict(extended.objects):
        raise ValueError("controller overlay already supplied")
    # Use the same object identity for transfer, whole-file reuse and staging.
    extended = replace(extended, objects=tuple(sorted((*extended.objects, (QUORUM_OVERLAY, digest(rbac))))))
    return extended, rbac


def protected_boot_plan(repo, plan, producer, proof, directory, suite, *, operand):
    """Bind the private first-server inputs to the same verified delivery plan.

    The input plan and native OCI inspector proof come from the trusted local
    preparation session. Consumers still recheck current authority and bytes.
    This does not enable private automatic joining or authorize installation.
    """
    extended, rbac = protected_destination(repo, plan, producer, proof)
    host = verify_host_inputs(repo, extended, directory, suite)
    # Development media have an exact authenticated inventory. The separately
    # inspected operand must not be inserted into that directory.
    if (operand.name != OPERAND_ARCHIVE or operand.resolve() != operand.absolute()
            or operand.is_relative_to(directory.resolve()) or not operand.is_absolute()):
        raise ValueError("redirected or embedded operand")
    with regular_reader(operand, proof["archive_bytes"]) as stream:
        require("local operand", hashlib.file_digest(stream, "sha256").hexdigest(), proof["archive_sha256"])
    return extended, host, rbac


@dataclass(frozen=True)
class PrivateBuildSource:
    """A frozen source before OCI creation. Never a completed delivery Root."""
    repository: str
    revision: str
    channel = "development"

    def check(self, repo):
        if not bootstrap.SHA.fullmatch(self.revision) or not bootstrap.REPOSITORY.fullmatch(self.repository):
            raise ValueError("invalid private build input")
        require("frozen source", bootstrap.git(repo, "rev-parse", "HEAD"), self.revision)
        require("source ref", bootstrap.git(repo, "rev-parse", "refs/tags/dev-src-" + self.revision + "^{commit}"),
                self.revision)


def private_webui_command(source, repository, revision, inputs, seeds, scratch):
    """Select the pinned production recipe before the dev identity can exist."""
    if inputs.resolve() != inputs or not inputs.is_dir():
        raise ValueError("protected build requires isolated local inputs")

    def read(ref):
        digest_id = ref.split("@sha256:")[1]
        if not re.fullmatch("[a-f0-9]{64}", digest_id):
            raise ValueError("invalid OCI document")
        path = inputs / "documents" / digest_id
        size = path.lstat().st_size
        if not 0 < size <= oci.MAX_DOCUMENT or path.resolve() != path:
            raise ValueError("invalid local OCI document")
        with regular_reader(path, size) as stream:
            return stream.read(size)

    root = PrivateBuildSource(repository, revision)
    lock = digest(source_bytes(source, root, WEB + "/data/web-interface/package-lock.json"))
    _, command = webui_command(source, root, read, inputs / "node", seeds / lock.sha256, scratch)
    return command
