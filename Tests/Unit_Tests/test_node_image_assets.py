import gzip
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import unittest
from unittest import mock

ROOT = Path(__file__).resolve().parents[2]
spec = importlib.util.spec_from_file_location("build_node_bootstrap_assets", ROOT / "Tests/tools/build_node_bootstrap_assets.py")
bootstrap = importlib.util.module_from_spec(spec)
spec.loader.exec_module(bootstrap)
spec = importlib.util.spec_from_file_location("node_images", ROOT / "Tests/tools/build_node_image_assets.py")
images = importlib.util.module_from_spec(spec)
with mock.patch.dict(sys.modules, {"build_node_bootstrap_assets": bootstrap}):
    spec.loader.exec_module(images)


def oci_fixture(destination, role, sha, corrupt=False, *, helper=False):
    layer = io.BytesIO()
    with tarfile.open(fileobj=layer, mode="w") as archive:
        header = tarfile.TarInfo(images.INITIAL_DB_TARGET if helper else "example")
        if helper:
            header.mode = 0o755
        header.size = 4
        archive.addfile(header, io.BytesIO(b"data"))
    digest = lambda raw: "sha256:" + hashlib.sha256(raw).hexdigest()
    blobs = {}
    def descriptor(raw, kind):
        key = digest(raw)
        blobs["blobs/sha256/" + key[7:]] = raw
        return dict(mediaType="application/vnd.oci.image." + kind, digest=key, size=len(raw))
    config = json.dumps(dict(architecture="amd64", os="linux", config={"Labels": {
        "org.opencontainers.image.revision": sha, "io.borealis.service": role}},
        rootfs=dict(type="layers", diff_ids=[digest(layer.getvalue())]))).encode()
    manifest = json.dumps(dict(schemaVersion=2, mediaType="application/vnd.oci.image.manifest.v1+json",
        config=descriptor(config, "config.v1+json"),
        layers=[descriptor(gzip.compress(layer.getvalue(), mtime=0), "layer.v1.tar+gzip")])).encode()
    blobs["index.json"] = json.dumps(dict(schemaVersion=2, manifests=[descriptor(manifest, "manifest.v1+json")])).encode()
    blobs["oci-layout"] = b'{"imageLayoutVersion":"1.0.0"}'
    if corrupt:
        blobs[next(name for name in blobs if name.startswith("blobs/"))] = b"changed"
    with tarfile.open(destination, "w") as archive:
        for name, raw in blobs.items():
            header = tarfile.TarInfo(name)
            header.size = len(raw)
            archive.addfile(header, io.BytesIO(raw))


class NodeImageAssetsTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.compiled = tempfile.TemporaryDirectory()
        cls.verifier = Path(cls.compiled.name) / "node-manager"
        env = dict(os.environ, GOWORK="off", GOTOOLCHAIN="local")
        subprocess.run([os.environ.get("BOREALIS_GO_BIN", "go"), "-C",
                        str(ROOT / "Data/Engine/Containers/api-backend"), "build",
                        "-o", str(cls.verifier), "./cmd/borealis-node-manager"],
                       env=env, check=True, timeout=120, capture_output=True)

    @classmethod
    def tearDownClass(cls):
        cls.compiled.cleanup()

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.source = self.root / "source"
        self.source.mkdir()
        bootstrap.git(self.source, "init", "--quiet", "--template=")
        bootstrap.git(self.source, "config", "user.name", "Image fixture")
        bootstrap.git(self.source, "config", "user.email", "fixture@example.invalid")
        manifest = self.source / "Data/Engine/Containers/build-manifest.json"
        manifest.parent.mkdir(parents=True)
        manifest.write_text(json.dumps({"services": {role: dict(dockerfile="Dockerfile", context=".") for role in images.ROLES}}))
        (self.source / "Dockerfile").write_text("FROM scratch\n")
        bootstrap.git(self.source, "add", ".")
        bootstrap.git(self.source, "commit", "--quiet", "-m", "fixture")
        self.sha = bootstrap.git(self.source, "rev-parse", "HEAD")
        self.release = "2026.09.999-rc.1"
        bootstrap.git(self.source, "tag", self.release)
        (self.source / "operator-private").write_text("untracked fixture")
        self.builds, self.removed = [], []
        self.real_run = images.run

    def build(self, corrupt=False, fail_role=None):
        def command(args, **kwargs):
            if args[0] != "fixture-docker":
                return self.real_run(args, **kwargs)
            if args[1:3] == ["buildx", "create"]:
                self.assertNotIn("--use", args)
            elif args[1:3] == ["buildx", "rm"]:
                self.removed.append(args[-1])
            else:
                self.assertEqual(args[1:3], ["buildx", "build"])
                self.assertIn("--provenance=false", args)
                self.assertEqual(args[args.index("--platform") + 1], "linux/amd64")
                context = Path(args[-1])
                self.assertNotEqual(context, self.source)
                self.assertFalse((context / "operator-private").exists())
                reference = args[args.index("--tag") + 1]
                role = reference.split("/")[-1].split(":")[0]
                self.builds.append(role)
                if role == fail_role:
                    raise RuntimeError("fixture build failure")
                target = Path(args[args.index("--output") + 1].split("dest=", 1)[1])
                oci_fixture(target, role, self.sha, corrupt)
        with mock.patch.object(images, "run", side_effect=command), mock.patch.object(images, "build_runtime", return_value=self.verifier):
            return images.build_assets(source=self.source, release=self.release, source_sha=self.sha,
                repository="bunny-lab-io/Borealis", output_dir=self.root / "assets",
                go_bin="unused-fixture", docker="fixture-docker")

    def test_all_roles_verified_by_real_go_consumer_from_exact_checkout(self):
        result = self.build()
        self.assertEqual(self.builds, list(images.ROLES))
        self.assertEqual(len(self.removed), 1)
        self.assertEqual([p["role"] for p in result["images"]], list(images.ROLES))
        for proof in result["images"]:
            archive = self.root / "assets" / f'borealis-node-image-{proof["role"]}-linux-amd64.oci.tar'
            self.assertEqual(hashlib.sha256(archive.read_bytes()).hexdigest(), proof["archive_sha256"])
            self.assertEqual(proof["layers"][0]["file_bytes"], 4)
        self.assertEqual(result, json.loads((self.root / "assets" / images.INVENTORY).read_text()))
        with self.assertRaises(FileExistsError):
            self.build()
        self.assertTrue((self.root / "assets" / images.INVENTORY).exists())

    def test_private_initializer_is_a_distinct_worker_only_output(self):
        def compile_role(args, *, env, timeout):
            output = Path(args[args.index("-o") + 1])
            self.assertEqual(env["CGO_ENABLED"], "0")
            self.assertNotIn("borealis_initial_db", env["GOFLAGS"])
            if output.name == images.INITIAL_DB:
                self.assertEqual(args[-1], "./cmd/api-backend")
                self.assertEqual(args[3:-3], ["build", "-tags=borealis_c2,borealis_initial_db",
                                "-trimpath", "-buildvcs=false", "-ldflags=-buildid="])
            else:
                self.assertFalse(any("borealis_initial_db" in arg for arg in args))
            output.write_bytes(b"data")

        helper = self.source / images.INITIAL_DB_SOURCE
        with mock.patch.object(bootstrap, "build_manager"), mock.patch.object(images, "run", side_effect=compile_role):
            images.build_runtime(self.source, "go")
            self.assertFalse(helper.exists())
            with self.assertRaises(FileNotFoundError):
                images.build_runtime(self.source, "go", protected=True)
            entry = Path("Data/Engine/Containers/api-backend/cmd/api-backend/initial_db_entry_linux.go")
            (self.source / entry).parent.mkdir(parents=True)
            (self.source / entry).write_bytes((ROOT / entry).read_bytes())
            images.build_runtime(self.source, "go", protected=True)
            self.assertTrue(os.access(helper, os.X_OK))
            with self.assertRaisesRegex(ValueError, "already exists"):
                images.build_runtime(self.source, "go", protected=True)

        services = json.loads((ROOT / "Data/Engine/Containers/build-manifest.json").read_bytes())["services"]
        item = services["site-worker"]
        dockerfile = self.source / item["dockerfile"]
        dockerfile.parent.mkdir()
        original = (ROOT / item["dockerfile"]).read_bytes()
        dockerfile.write_bytes(original)
        recipe = images.private_worker_recipe(self.source, item, self.root / "recipe")
        self.assertEqual(recipe.read_bytes(), original + (
            b"\nCOPY --chmod=0755 Data/Engine/Containers/api-backend/dist/borealis-initial-db "
            b"/usr/local/bin/borealis-initial-db\n"))
        self.assertEqual(dockerfile.read_bytes(), original)
        for role, other in services.items():
            self.assertNotIn(images.INITIAL_DB, (ROOT / other["dockerfile"]).read_text())
            if role != "site-worker":
                with self.assertRaisesRegex(ValueError, "unexpected private worker"):
                    images.private_worker_recipe(self.source, other, self.root / "other")

        export = self.root / "worker.oci.tar"
        for present in (False, True):
            oci_fixture(export, "site-worker", self.sha, helper=present)
            archive = self.root / f"worker-{present}.tar"
            images.normalize_index(export, archive, "docker.io/borealis-engine/site-worker:release-" + self.sha)
            proof = json.loads(images.run([str(self.verifier), "image-archive-proof", "--archive", str(archive),
                "--role", "site-worker", "--source-sha", self.sha], capture=True))
            if present:
                images.verify_private_worker(archive, proof, helper)
                helper.write_bytes(b"edit")
            with self.assertRaisesRegex(ValueError, "helper layer mismatch"):
                images.verify_private_worker(archive, proof, helper)

    def test_corrupt_export_cannot_publish_inventory(self):
        with self.assertRaises(subprocess.CalledProcessError):
            self.build(corrupt=True)
        self.assertFalse((self.root / "assets").exists())
        self.assertEqual(len(self.removed), 1)

    def test_partial_build_cleans_only_its_artifacts_and_builder(self):
        with self.assertRaises(RuntimeError):
            self.build(fail_role="job-scheduler")
        self.assertFalse((self.root / "assets").exists())
        self.assertTrue((self.source / "operator-private").exists())
        self.assertEqual(len(self.removed), 1)


if __name__ == "__main__":
    unittest.main()
