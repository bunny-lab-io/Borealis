"""Offline comparison of already authenticated Engine media. No activation or network.

The caller supplies the expected identity and (public only) authenticated
attachment bindings. A content check can reject a release, never approve it.
Run against a trusted local Git repository with the producer checkout available.
"""
from dataclasses import dataclass
import hashlib
import json
from pathlib import Path
import re
import subprocess

import build_engine_development as dev
from build_engine_development import bootstrap, external, images, k3s, packages
from node_artifact_cache import DIGEST, regular_reader

INITIAL_IMAGES = "Data/Engine/K3s/cluster/initial-images.json"
INSTALL = "borealis-engine-install-manifest.json"
SCRIPTS = {"bootstrap": "Install-Engine.sh", "engine": "Engine.sh"}
SUITES = (("noble", packages.LOCK, packages.INVENTORY, packages.ARCHIVE),
          ("resolute", packages.RESOLUTE_LOCK, packages.RESOLUTE_INVENTORY, packages.RESOLUTE_ARCHIVE))


@dataclass(frozen=True)
class Content:
    sha256: str
    size: int

    def __post_init__(self):
        if not DIGEST.fullmatch(self.sha256) or type(self.size) is not int or self.size <= 0:
            raise ValueError("invalid object binding")


@dataclass(frozen=True)
class Root:
    repository: str
    channel: str
    release: str
    revision: str
    tree: str

    def check(self, repo):
        if not bootstrap.REPOSITORY.fullmatch(self.repository) or not bootstrap.SHA.fullmatch(self.revision):
            raise ValueError("invalid source")
        if self.channel == "development":
            if not re.fullmatch("dev-[0-9a-f]{64}", self.release):
                raise ValueError("invalid private root")
        elif (not bootstrap.RELEASE.fullmatch(self.release)
              or self.channel != ("qualification" if "-rc." in self.release else "stable")):
            raise ValueError("release channel mismatch")
        if not bootstrap.SHA.fullmatch(self.tree) or bootstrap.git(repo, "rev-parse", self.revision + "^{tree}") != self.tree:
            raise ValueError("source tree mismatch")

    def check_inventory(self, inv):
        tag = "dev-src-" + self.revision if self.channel == "development" else self.release
        if (inv["repository"], inv["source_sha"], inv["release"], inv["platform"]) != (
                self.repository, self.revision, tag, bootstrap.PLATFORM):
            raise ValueError("foreign inventory")


def source_bytes(repo, root, path):
    # Exact bytes matter for lock files. Do not use the ambient checkout.
    return subprocess.run(["git", "-C", str(repo), "show", f"{root.revision}:{path}"],
                          env=bootstrap.git_environment(), check=True, capture_output=True, timeout=30).stdout


def decode(raw):
    return json.loads(raw, object_pairs_hook=images.unique_object)


def require(label, observed, expected):
    if observed != expected:
        raise ValueError(f"{label} mismatch")


def digest(data):
    return Content(hashlib.sha256(data).hexdigest(), len(data))


def read_object(path, expected, *, inventory=False):
    if inventory and expected.size > 2 << 20:
        raise ValueError("oversize inventory")
    with regular_reader(path, expected.size) as stream:
        if inventory:
            raw = stream.read()
            require(path.name, digest(raw), expected)
            return decode(raw)
        require(path.name, hashlib.file_digest(stream, "sha256").hexdigest(), expected.sha256)


def expected_files(pins):
    names = {}
    for family in ("bootstrap", "image", "k3s"):
        names.update(dict.fromkeys(dev.artifact_names(family, None), family))
    for _, _, inventory, archive in SUITES:
        names.update(dict.fromkeys((inventory, archive), "host_package"))
    names[external.INVENTORY] = "external"
    for pin in pins:
        name = external.asset_name(pin)
        if name in names:
            raise ValueError("ambiguous external image name")
        names[name] = "external"
    return names


def load_media(repo, root, folder, names, published):
    if folder.resolve() != folder.absolute():
        raise ValueError("media path contains a symlink")
    if root.channel == "development":
        if published is not None or folder.name != root.release:
            raise ValueError("private identity mismatch")
        record = dev.verify(folder)
        require("private candidate", (record["kind"], record["source_sha"], record["source_tree"], record["repository"]),
                ("candidate", root.revision, root.tree, root.repository))
        paths = {f"{family}/{name}" for name, family in names.items()}
        if "upgrade" in record:
            paths.add(f"{dev.upgrade.FAMILY}/{dev.upgrade.BUNDLE}")
        require("private inventory", set(record["artifacts"]), paths)
        objects = {Path(k).name: Content(v["sha256"], v["bytes"]) for k, v in record["artifacts"].items()}
        inventories = {n: read_object(folder / f / n, objects[n], inventory=True)
                       for n, f in names.items() if n.endswith(".json")}
        return objects, inventories

    expected = set(names) | set(SCRIPTS.values()) | {INSTALL, "SHA256SUMS"}
    require("published set", set(published or {}), expected)
    require("local set", {p.name for p in folder.iterdir()}, expected)
    inventories = {}
    for name in sorted(expected):
        value = read_object(folder / name, published[name], inventory=name.endswith(".json"))
        if name.endswith(".json"):
            inventories[name] = value
    install = inventories.pop(INSTALL)
    require("installer", (install["repository"], install["release"], install["source_sha"]),
            (root.repository, root.release, root.revision))
    if bootstrap.PLATFORM not in install["supported_platforms"]:
        raise ValueError("installer platform mismatch")
    for key, name in SCRIPTS.items():
        entry = install["assets"][key]
        require(name, entry["name"], name)
        require(name, Content(entry["sha256"], entry["size"]), published[name])
        require(name, digest(source_bytes(repo, root, name)), published[name])
    return dict(published), inventories


def check_images(items, objects, pins):
    index = {}
    for image in items:
        if pins is None:
            key = image["role"]
            if key not in images.ROLES:
                raise ValueError("unknown role")
            name = f"borealis-node-image-{key}-linux-amd64.oci.tar"
        else:
            key = image["reference"]
            name = external.asset_name(key)
            for field in ("index_digest", "manifest_digest", "config_digest"):
                require(field, image[field], pins[key][field])
        if key in index:
            raise ValueError("duplicate image")
        require(name, Content(image["archive_sha256"], image["archive_bytes"]), objects[name])
        manifests = (image["manifest_digest"], image["config_digest"], *(layer["digest"] for layer in image["layers"]))
        if len(manifests) < 3 or any(not re.fullmatch("sha256:[0-9a-f]{64}", d) for d in manifests):
            raise ValueError("invalid OCI identity")
        index[key] = manifests
    require("image coverage", set(index), set(images.ROLES if pins is None else pins))
    return index


@dataclass(frozen=True)
class InputPlan:
    root: Root
    objects: tuple
    images: tuple
    suites: tuple
    dependencies: tuple
    outstanding: tuple
    source_inputs: tuple
    web_bases: tuple
    dynamic_images: tuple

    def missing(self, verified):
        """Each receiver must supply its own revalidated bytes, never a prior manifest."""
        return frozenset(c for _, c in self.objects if c not in verified)


def inspect_inputs(repo, root, directory, published=None):
    """Bind the five producer families. Never grant delivery or execution authority."""
    root.check(repo)

    def source(path):
        return source_bytes(repo, root, path)

    lock = decode(source(external.pins.LOCK))
    pins = [item for component in lock["components"] for item in component["images"]]
    refs = {pin["reference"]: pin for pin in pins}
    require("unique pins", len(refs), len(pins))
    objects, inv = load_media(repo, root, directory, expected_files(refs), published)
    for value in inv.values():
        root.check_inventory(value)
    boot = inv[bootstrap.MANIFEST_NAME]
    require("bootstrap tree", boot["source_tree"], root.tree)
    bundle = boot["asset"]
    require("bundle", (bundle["name"], Content(bundle["sha256"], bundle["size"])),
            (bootstrap.BUNDLE_NAME, objects[bootstrap.BUNDLE_NAME]))
    apps = check_images(inv[images.INVENTORY]["images"], objects, None)
    deps = check_images(inv[external.INVENTORY]["images"], objects, refs)

    suites = []
    for suite, path, name, archive in SUITES:
        plan, sha = packages.parse_plan(source(path))
        require(suite, (inv[name]["suite"], inv[name]["plan_sha256"]), (suite, sha))
        for key in plan:
            require(f"{suite}/{key}", inv[name][key], plan[key])
        item = inv[name]["archive"]
        require(archive, (item["name"], Content(item["sha256"], item["size"])), (archive, objects[archive]))
        suites.append((suite, sha, len(plan["packages"])))

    server = decode(source(k3s.LOCK))
    manifest_data = source("Data/Engine/release-manifest.json")
    manifest = decode(manifest_data)
    require("K3s baseline", manifest["required_k3s_baseline"], server["version"])
    if root.channel not in manifest["allowed_release_channels"]:
        raise ValueError("source disallows channel")
    observed = inv[k3s.INVENTORY]
    require("K3s release", observed["k3s_version"], server["version"])
    for field in ("binary", "installer", "payload"):
        require(field, observed[field], server[field])
    require("air gap", observed["archive"]["images"], server["images"])
    require("air gap digest", observed["archive"]["archive_sha256"], server["archive"]["sha256"])
    for key, name in (("binary", k3s.BINARY), ("installer", k3s.INSTALLER), ("archive", k3s.ARCHIVE)):
        item = server[key]
        require(name, Content(item["sha256"], item["size"]), objects[name])

    extra = []
    for line in source("Data/Engine/K3s/cluster/dependencies.lock").decode().splitlines():
        if line and not line.startswith("#"):
            name, version, _, sha = line.split("|")
            if not DIGEST.fullmatch(sha):
                raise ValueError("invalid dependency digest")
            extra.append((name, version, sha))
    # First-host code and the join helper are source-bound even when the
    # channel has no distributable standalone copy of Engine.sh. A recipe
    # hash does not certify the bytes downloaded or built by that recipe.
    webfile = "Data/Engine/Containers/webui-frontend/Dockerfile"
    web_raw = source(webfile)
    web = web_raw.decode()
    paths = ("Install-Engine.sh", "Engine.sh",
             "Data/Engine/K3s/cluster/apply-pinned-dependencies.sh", "Data/Engine/K3s/cluster/postgres.yaml",
             "Data/Engine/Containers/build-manifest.json", "Data/Engine/Containers/api-backend/go.mod",
             "Data/Engine/Containers/api-backend/go.sum",
             "Data/Engine/Containers/webui-frontend/data/web-interface/package-lock.json")
    recipes = [(webfile, digest(web_raw)), ("Data/Engine/release-manifest.json", digest(manifest_data))]
    # Preserve comparisons with immutable media produced before the common pins.
    if bootstrap.git(repo, "ls-tree", root.revision, "--", INITIAL_IMAGES):
        recipes.append((INITIAL_IMAGES, digest(source(INITIAL_IMAGES))))
    for path in paths:
        bound = objects[path] if path in SCRIPTS.values() and path in objects else digest(source(path))
        recipes.append((path, bound))
    dynamic = tuple(sorted(lock["dynamic_images"]))
    if dynamic != ("source-postgresql-runtime",):
        raise ValueError("review changed operand inventory")
    bases = sorted(set(re.findall(r"(?im)^FROM\s+(node:\S+)", web)))
    # These are explicit blockers for first-boot equivalence, not additional
    # assets supposed to be present in the current five-family archives.
    gaps = ["bind CNPG PostgreSQL operand and layers before first Pod",
            "prove local consumption of K3s triplet, host packages and pinned dependency manifests",
            "bind source, history, generated Agent executables and build tools",
            "prove both joining targets and automatic prerequisite delivery"]
    if not bases or any(not re.fullmatch(r"node:[^@]+@sha256:[0-9a-f]{64}", ref) for ref in bases):
        gaps.append("resolve WebUI build bases: " + ", ".join(bases or ["unknown"]))
    if root.channel == "development":
        gaps.append("private automatic prerequisite delivery is refused")
    return InputPlan(root, tuple(sorted(objects.items())), tuple(sorted({**apps, **deps}.items())),
                     tuple(suites), tuple(sorted(extra)), tuple(gaps), tuple(sorted(recipes)), tuple(bases), dynamic)
