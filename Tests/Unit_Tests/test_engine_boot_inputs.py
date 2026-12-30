from dataclasses import replace
import hashlib
import io
import json
import os
from pathlib import Path
import sys
import tarfile
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "tools"))
import engine_boot_inputs as boot
from engine_input_plan import digest, InputPlan, Root
from engine_transfer_probe import bind_parts, receive, Transfer
sys.path.pop(0)

ROOT = Root("owner/project", "qualification", "2026.12.1-rc.1", "a" * 40, "b" * 40)


class BootInputs(unittest.TestCase):
    def test_oci_inputs(self):
        blobs = {}

        def store(kind, raw):
            data = json.dumps(raw).encode() if isinstance(raw, dict) else raw
            key = "sha256:" + hashlib.sha256(data).hexdigest()
            blobs[key] = data
            return dict(mediaType="application/vnd.oci.image." + kind, digest=key, size=len(data))

        layer = store("layer.v1.tar", b"layer")
        config = store("config.v1+json", dict(os="linux", architecture="amd64",
                                              rootfs={"diff_ids": [layer["digest"]]}))
        manifest = store("manifest.v1+json", dict(schemaVersion=2,
                         mediaType="application/vnd.oci.image.manifest.v1+json", config=config, layers=[layer]))
        index = store("index.v1+json", dict(schemaVersion=2, mediaType="application/vnd.oci.image.index.v1+json",
                      manifests=[dict(manifest, platform={"os": "linux", "architecture": "amd64"})]))
        name = "ghcr.io/cloudnative-pg/postgresql"
        ref = name + ":19.0-system-trixie"
        actual = name + "@" + index["digest"]

        def read(key):
            return blobs[index["digest"] if key == ref else key.split("@")[1]]

        args = [ref, actual, manifest["digest"], config["digest"]]
        self.assertEqual(boot.resolve_operand(*args, read), (digest(b"layer"),))
        for i in range(4):
            bad = args.copy()
            bad[i] = "foreign"
            with self.assertRaises(ValueError):
                boot.resolve_operand(*bad, read)
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            folder = root / "blobs/sha256"
            folder.mkdir(parents=True)
            for key, data in blobs.items():
                (folder / key[7:]).write_bytes(data)
            self.assertEqual(boot.verified_node_base(root, manifest["digest"]), (layer["digest"],))
            (folder / layer["digest"][7:]).write_bytes(b"wrong")
            with self.assertRaises(ValueError):
                boot.verified_node_base(root, manifest["digest"])

    def test_packages_and_planning(self):
        data = io.BytesIO()
        with tarfile.open(fileobj=data, mode="w") as archive:
            info = tarfile.TarInfo("fixture.deb")
            info.size = 3
            archive.addfile(info, io.BytesIO(b"one"))
        raw = data.getvalue()
        pin = dict(file=info.name, size=3, sha256=digest(b"one").sha256)
        boot.verify_packages(io.BytesIO(raw), [pin])
        for pins in ([], [dict(pin, file="other")], [dict(pin, sha256=digest(b"two").sha256)], [pin, pin]):
            with self.assertRaises(ValueError):
                boot.verify_packages(io.BytesIO(raw), pins)
        with self.assertRaises(ValueError):
            boot.boot_names("other")
        p = InputPlan(ROOT, (), (("job", "x"),), (), (), (), (), (), ())
        diff = boot.changed_families(p, replace(p, images=(("web", "x"),)))
        self.assertEqual(diff["images"], ("job", "web"))
        self.assertFalse(any(boot.changed_families(p, p).values()))

    def test_reproducible_web_inputs(self):
        stages = ("deps", "build", "prod")
        raw = "\n".join(f"FROM node:22-alpine AS {name}" for name in stages).encode()
        roots = dict.fromkeys(stages, "sha256:" + "a" * 64)
        old = boot.web_recipe(raw, roots, b"lock")
        self.assertNotEqual(old, boot.web_recipe(raw, roots, b"changed"))
        for changed in ({}, dict(roots, build="sha256:" + "b" * 64)):
            with self.assertRaises(ValueError):
                boot.web_recipe(raw, changed, b"lock")

    @patch("engine_transfer_probe.PART", 4)
    def test_receiver_restart(self):
        payload = b"AAAABBBBcc"
        with tempfile.TemporaryDirectory() as tmp:
            folder = Path(tmp)
            source = folder / "source"
            source.write_bytes(payload)
            whole = Transfer(ROOT, "first", "fp", "op", 2, 1, digest(payload))
            plan = bind_parts(whole, source)
            source.write_bytes(payload[::-1])
            with self.assertRaises(ValueError):
                bind_parts(whole, source)
            current = [plan]
            calls = []

            def read(a, b):
                calls.append(a)
                if len(calls) == 2:
                    raise TimeoutError
                data = payload[a:b+1] if len(calls) != 3 else b"bad!"
                return 206, f"bytes {a}-{b}/10", data

            def run(capacity, retries=0):
                return receive(plan, folder, lambda: current[0], read, capacity, retries=retries)

            with self.assertRaises(TimeoutError):
                run(10)
            self.assertEqual(run(6, 1), 6)
            self.assertEqual(calls, [0, 4, 4, 4, 8])
            target = folder / whole.content.sha256
            self.assertEqual(target.read_bytes(), payload)
            self.assertEqual(run(0), 0)
            part = folder / ("." + target.name + ".partial")
            os.link(target, part)
            target.chmod(0o600)  # interrupted after link and before publication sync
            self.assertEqual(run(0), 0)
            self.assertFalse(part.exists())
            self.assertEqual(target.stat().st_mode & 0o777, 0o400)
            self.assertEqual(len(calls), 5)
            current[0] = replace(plan, generation=3)
            with self.assertRaises(PermissionError):
                run(0)
            current[0] = plan
            target.unlink()
            part.symlink_to(source)
            with self.assertRaises(OSError):
                run(10)
            self.assertEqual(source.read_bytes(), payload[::-1])
