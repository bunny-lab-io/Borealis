from dataclasses import replace
from io import BytesIO
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "tools"))
import engine_input_plan as inputs
from engine_transfer_probe import PART, Transfer, missing_parts, resume
sys.path.pop(0)

ROOT = inputs.Root("owner/project", "qualification", "2026.12.1-rc.1", "a" * 40, "b" * 40)


class PlanTests(unittest.TestCase):
    def test_channel_source_and_media_are_independent(self):
        with patch.object(inputs.bootstrap, "git", return_value=ROOT.tree):
            ROOT.check(None)
            for bad in (replace(ROOT, tree="d" * 40), replace(ROOT, channel="development"),
                        replace(ROOT, channel="stable"), replace(ROOT, channel="hmr")):
                with self.assertRaises(ValueError):
                    bad.check(None)
        inventory = dict(repository=ROOT.repository, release=ROOT.release,
                         source_sha=ROOT.revision, platform="linux-amd64")
        ROOT.check_inventory(inventory)
        for key in inventory:
            with self.assertRaises(ValueError):
                ROOT.check_inventory({**inventory, key: "foreign"})
        with tempfile.TemporaryDirectory() as temp:
            with self.assertRaisesRegex(ValueError, "published set"):
                inputs.load_media(None, ROOT, Path(temp).resolve(), {}, {})
            with self.assertRaisesRegex(ValueError, "private identity"):
                private = replace(ROOT, channel="development", release="dev-" + "1" * 64)
                inputs.load_media(None, private, Path(temp).resolve(), {}, {})

    def test_public_input_uses_independent_bytes_not_the_catalog_as_cache_proof(self):
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp) / "media"
            path.write_bytes(b"original")
            bound = inputs.digest(b"original")
            inputs.read_object(path, bound)
            path.write_bytes(b"switched")
            with self.assertRaises(ValueError):
                inputs.read_object(path, bound)
            link = path.with_name("link")
            link.symlink_to(path)
            with self.assertRaises((ValueError, OSError)):
                inputs.read_object(link, inputs.digest(b"switched"))
            with self.assertRaises(ValueError):
                inputs.decode(b'{"sha256":"a","sha256":"b"}')
            plan = inputs.InputPlan(ROOT, (("one", bound), ("two", bound)), (), (), (), (), (), (), ())
            self.assertEqual(plan.missing(set()), {bound})
            self.assertFalse(plan.missing({bound}))

    def test_external_image_and_archive_have_separate_bindings(self):
        ref = "registry.example/team/operator:v1"
        item = inputs.digest(b"tar")
        objects = {inputs.external.asset_name(ref): item}
        record = dict(reference=ref, config_digest="sha256:" + "1" * 64, manifest_digest="sha256:" + "2" * 64,
                      index_digest="sha256:" + "3" * 64, archive_bytes=item.size,
                      archive_sha256=item.sha256, layers=[{"digest": "sha256:" + "4" * 64}])
        pins = {ref: record}
        self.assertIn(ref, inputs.check_images([record], objects, pins))
        for bad in ([], [record, record], [dict(record, manifest_digest=record["index_digest"])],
                    [dict(record, archive_sha256="1" * 64)], [dict(record, layers=[])]):
            with self.assertRaises(ValueError):
                inputs.check_images(bad, objects, pins)
        with self.assertRaises(ValueError):
            inputs.expected_files([ref, "another.example/team/operator:v2"])


class ReceiverTests(unittest.TestCase):
    def setUp(self):
        self.data = b"AAAABBBBcc"
        self.plan = Transfer(ROOT, "node-2", "key-2", "op", 3, 1, inputs.digest(self.data),
                             tuple(inputs.digest(part) for part in (b"AAAA", b"BBBB", b"cc")))
        self.calls = []

    def read(self, start, end):
        self.calls.append((start, end))
        return 206, f"bytes {start}-{end}/10", self.data[start:end + 1]

    def test_resume_after_lost_ack_and_selective_repair(self):
        p = self.plan
        stream = BytesIO(b"AAAABB")
        def disconnect(start, end):
            if start == 8:
                raise ConnectionError("lost source")
            return self.read(start, end)
        with self.assertRaises(ConnectionError):
            resume(p, stream, lambda: p, disconnect, 6)
        self.assertEqual(stream.getvalue(), b"AAAABBBB")
        second = replace(p, target="node-3", fingerprint="key-3")
        self.assertEqual(resume(second, BytesIO(), lambda: second, self.read, 10), 10)
        self.assertEqual(resume(p, stream, lambda: p, self.read, 2), 2)
        self.assertEqual(self.calls[-1], (8, 9))
        self.assertEqual(resume(p, stream, lambda: p, None, 0), 0)
        corrupt = BytesIO(b"AAAAxxxxcc")
        self.assertEqual(resume(p, corrupt, lambda: p, self.read, 4), 4)
        self.assertEqual(corrupt.getvalue(), self.data)
        self.assertEqual(self.calls[-1], (4, 7))

    def test_wrong_range_wrong_total_full_response_and_invalid_bytes_never_append(self):
        p = self.plan
        for result in [(200, "", self.data), (416, "", b""), (206, "bytes 4-7/11", b"BBBB"),
                       (206, "bytes 0-3/10", b"BBBB"), (206, "bytes 4-7/10", b"xxxx"),
                       (206, "bytes 4-7/10", b"BB")]:
            stream = BytesIO(b"AAAA")
            with self.assertRaises(ValueError):
                resume(p, stream, lambda: p, lambda *_: result, 6)
            self.assertEqual(stream.getvalue(), b"AAAA")
        inconsistent = replace(p, content=inputs.digest(b"0123456789"))
        with self.assertRaisesRegex(ValueError, "whole digest"):
            resume(inconsistent, BytesIO(self.data), lambda: inconsistent, self.read, 0)
        with self.assertRaises(ValueError):
            missing_parts(p, BytesIO(self.data + b"extra"))

    def test_no_replay_on_changed_authority_or_budget(self):
        p = self.plan
        for other in [None, replace(p, operation="other"), replace(p, attempt=2), replace(p, generation=4),
                      replace(p, fingerprint="new"), replace(p, root=replace(ROOT, channel="stable"))]:
            stream = BytesIO()
            observations = iter([p, p, other])
            with self.assertRaises(PermissionError):
                resume(p, stream, lambda: next(observations), self.read, 10)
            self.assertFalse(stream.getvalue())
        with self.assertRaisesRegex(ValueError, "capacity"):
            resume(p, BytesIO(), lambda: p, None, 9)
        whole = replace(p, parts=())
        with self.assertRaisesRegex(ValueError, "whole-object"):
            resume(whole, BytesIO(b"AAAA"), lambda: whole, None, 10)
        self.assertEqual(resume(whole, BytesIO(self.data), lambda: whole, None, 0), 0)

    def test_two_gib_torn_stream_bounds(self):
        # Deterministic sparse source, fixed memory. Real bytes go through the
        # receiver above. Do not allocate a 2 GiB object on each CI run.
        block = b"x" * PART
        part = inputs.digest(block)
        size = 2 << 30
        whole = "db917018eb4d8b652cc87348ff83fff626315abd6b76ec2a16f6cb12ea2bd19d"
        plan = replace(self.plan, content=inputs.Content(whole, size), parts=(part,) * (size // PART))
        class Prefix:
            def seek(self, offset, whence=0):
                self.index = offset
            def tell(self):
                return 9 * size // 10
            def read(self, length):
                return block[:max(0, min(length, self.tell() - self.index))]
        todo = missing_parts(plan, Prefix())
        self.assertEqual(todo[0][0], 230 * PART)
        self.assertEqual(len(todo), 26)
        self.assertEqual(sum(c.size for _, c in todo), 208 << 20)
