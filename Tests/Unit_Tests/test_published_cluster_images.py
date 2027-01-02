import hashlib
import importlib.util
import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

cluster = Path(__file__).resolve().parents[2] / "Data/Engine/K3s/cluster"
sys.path.insert(0, str(cluster))
spec = importlib.util.spec_from_file_location("stage_release_images", cluster / "stage-release-images.py")
staging = importlib.util.module_from_spec(spec)
spec.loader.exec_module(staging)
sys.path.pop(0)


class PublishedClusterImages(unittest.TestCase):
    def test_source_and_targets_use_published_digests_and_reject_changed_bytes(self):
        sha, tag = "a" * 40, "2026.12.1-rc.3"
        rows, files = [], {}
        for role in staging.ROLES:
            name = f"borealis-node-image-{role}-linux-amd64.oci.tar"
            files[name] = role.encode()
            digest = hashlib.sha256(files[name]).hexdigest()
            rows.append(dict(role=role, image=f"docker.io/borealis-engine/{role}:release-{sha}",
                             manifest_digest="sha256:" + digest, config_digest="sha256:" + digest,
                             archive_sha256=digest, archive_bytes=len(files[name])))
        inventory = dict(version=1, platform="linux-amd64", repository=staging.REPOSITORY, release=tag,
                         source_sha=sha, images=rows)
        files[staging.INVENTORY] = json.dumps(inventory).encode()
        assets = {name: dict(name=name, size=len(data), digest="sha256:" + hashlib.sha256(data).hexdigest())
                  for name, data in files.items()}

        def download(asset, destination, token, *, public_asset):
            self.assertTrue(public_asset)
            self.assertEqual(token, "")
            destination.write_bytes(files[asset["name"]])

        def proof(args):
            role = args[args.index("--role") + 1]
            path = args[args.index("--archive") + 1]
            row = dict(rows[staging.ROLES.index(role)])
            row["archive_sha256"] = hashlib.sha256(path.read_bytes()).hexdigest()
            return json.dumps(row).encode()

        with tempfile.TemporaryDirectory() as directory, patch.object(staging, "release_assets", return_value=assets), \
                patch.object(staging, "download", side_effect=download) as fetch, \
                patch.object(staging.subprocess, "check_output", side_effect=proof):
            root = Path(directory)
            images = root / "images"
            images.mkdir()
            manifest = root / "manifest"
            args = (tag, sha, images, "manager", manifest)
            staging.stage(*args)
            original = manifest.read_bytes()
            for row in rows:
                role = row["role"]
                self.assertEqual(json.loads(original)["services"][role]["image"],
                                 f'docker.io/borealis-engine/{role}@{row["manifest_digest"]}')
            fetch.reset_mock()
            staging.stage(*args)
            self.assertEqual(fetch.call_count, 1)
            next(images.glob("borealis-api-backend-*.tar")).write_bytes(b"changed")
            with self.assertRaisesRegex(ValueError, "OCI content"):
                staging.stage(*args)
            self.assertEqual(manifest.read_bytes(), original)
            files[staging.INVENTORY] += b" "
            with self.assertRaisesRegex(ValueError, "inventory digest"):
                staging.stage(*args)
