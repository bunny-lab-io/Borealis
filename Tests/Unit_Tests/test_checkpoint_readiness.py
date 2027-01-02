import argparse
import json
import subprocess
from urllib.parse import parse_qs, urlsplit
import copy
import importlib.util
from pathlib import Path
import time
import unittest
from unittest.mock import patch

path = Path(__file__).resolve().parents[2] / "Data/Engine/K3s/cluster/checkpoint-readiness.py"
spec = importlib.util.spec_from_file_location("readiness", path)
r = importlib.util.module_from_spec(spec)
spec.loader.exec_module(r)


class Readiness(unittest.TestCase):
    def setUp(self):
        self.saved = dict(version=1, captured=int(time.time()), namespace="a", system="b", database="c",
                          topology="converted", members={"node": ["uid", False]},
                          volumes={"data": ["claim", "pv", "pvuid", "disk", "volume"]},
                          generations={"api": 10}, workloads={"api": ["app", 2]}, hibernation=None)
        self.now = copy.deepcopy(self.saved)
        self.now["members"]["node"][1] = True
        self.now["workloads"]["api"][1] = 0
        self.now["generations"]["api"] += 1
        self.now["hibernation"] = "on"

    def test_binding(self):
        r.compare(self.saved, self.now)
        with self.assertRaises(r.Blocked):
            r.compare(self.saved, {**self.now, "generations": {"api": 13}})
        for key in ("namespace", "system", "database", "volumes", "topology", "members", "workloads"):
            with self.subTest(key), self.assertRaises(r.Blocked):
                r.compare(self.saved, {**self.now, key: {}})
        with self.assertRaises(r.Blocked):
            r.compare({**self.saved, "captured": 0}, self.now)
        with self.assertRaises(r.Blocked):
            r.compare(self.saved, self.saved)

    def test_storage(self):
        volume = {"metadata": {"uid": "volume"}, "spec": {}, "status": {"state": "detached"}}
        r.detached(self.now, {"disk": volume}, {})
        with self.assertRaises(r.Blocked):
            r.detached(self.now, {"disk": volume}, {"a": {"spec": {"source": {"persistentVolumeName": "pv"}}}})
        volume["status"]["state"] = "detaching"
        with self.assertRaises(r.Blocked):
            r.detached(self.now, {"disk": volume}, {})

    def test_topology(self):
        with patch.object(r, "kube", return_value=""):
            self.assertIsNone(r.database(["one"], {r.DB: {}}))
            with self.assertRaises(r.Blocked):
                r.database(["one", "two", "three"], {r.DB: {}})
        with patch.object(r, "kube", return_value="otherclusters.postgresql.cnpg.io"):
            with self.assertRaises(r.Blocked):
                r.database(["one"], {r.DB: {}})
        with patch.object(r, "kube", return_value="clusters.postgresql.cnpg.io"):
            for count in (1, 3):
                db = {"spec": {"instances": count}}
                with patch.object(r, "items", return_value={r.CNPG: db}):
                    self.assertEqual(db, r.database(range(count), {}))

    def test_sql_only_accepts_affirmative_readback(self):
        db = {"status": {"currentPrimary": "pg"}}
        for topology, name in [(db, "pg"), (None, "postgres-db-0")]:
            with patch.object(r, "kube", return_value="t") as command:
                r.verify_database(topology, {name}, {"node": []})
                self.assertIn("BEGIN READ ONLY", command.call_args.kwargs["stdin"])
                self.assertIn("-i", command.call_args.args)
            for result in ("f", "", "t\\nf"):
                with patch.object(r, "kube", return_value=result), self.assertRaises(r.Blocked):
                    r.verify_database(topology, {name}, {"node": []})

    def test_final_checks(self):
        workloads = {"api": {"spec": {"replicas": 0}, "status": {}}}
        status = {"type": "cnpg.io/hibernation", "status": "True", "reason": "Hibernated"}
        db = {"status": {"conditions": [status]}}
        pods = []
        with patch.object(r, "items", return_value={}), patch.object(r, "pod_list", return_value=(pods, "1")):
            r.stopped(self.saved, self.now, db, workloads, True)
            status["status"] = "Unknown"
            with self.assertRaises(r.Blocked):
                r.stopped(self.saved, self.now, db, workloads, True)
            status["status"] = "True"
            pods.append({"metadata": {}})
            with self.assertRaises(r.Blocked):
                r.stopped(self.saved, self.now, db, workloads, True)

    def test_only_confirmed_pre_capture_application_history_survives_both_checks(self):
        def reference(kind, name, uid):
            return {"apiVersion": "apps/v1", "kind": kind, "name": name, "uid": uid, "controller": True}

        rs = {"metadata": {"uid": "set", "ownerReferences": [reference("Deployment", "api", "app")]}}
        pod = {"metadata": {"name": "old-api", "uid": "prior",
                            "ownerReferences": [reference("ReplicaSet", "api-rs", "set")]},
               "spec": {"containers": [{"name": "api"}]},
               "status": {"phase": "Succeeded", "containerStatuses": [{
                   "name": "api", "ready": False, "state": {"terminated": {
                       "finishedAt": "2026-12-29T05:07:03Z", "exitCode": 0}}}]}}
        with patch.object(r, "pod_list", return_value=([pod], "initial")), \
                patch.object(r, "items", return_value={"api-rs": rs}):
            self.saved["history"] = r.application_history(self.saved)
            self.assertIn("prior", self.saved["history"])
            with patch.dict(rs["metadata"], uid="replaced"):
                self.assertEqual(r.application_history(self.saved), {})
            with patch.dict(rs["metadata"]["ownerReferences"][0], uid="other"):
                self.assertEqual(r.application_history(self.saved), {})
            with patch.dict(pod["status"], phase="Running"):
                self.assertEqual(r.application_history(self.saved), {})

        db = {"status": {"conditions": [{"type": "cnpg.io/hibernation", "status": "True", "reason": "Hibernated"}]}}
        workloads = {"api": {"spec": {"replicas": 0}, "status": {}}}
        for final in (False, True):
            with self.subTest(final=final), patch.object(r, "items", return_value={}), \
                    patch.object(r, "pod_list", return_value=([pod], "end")):
                self.assertEqual(r.stopped(self.saved, self.now, db, workloads, final), (set(), "end"))
                for obj, changes in (
                    (self.saved, {"history": {}}),
                    (pod["metadata"], {"uid": "new"}),
                    (pod["metadata"]["ownerReferences"][0], {"uid": "other"}),
                    (pod["metadata"]["ownerReferences"][0], {"kind": "Job", "apiVersion": "batch/v1"}),
                    (pod["metadata"], {"deletionTimestamp": "now"}),
                    (pod["status"], {"phase": "Unknown"}),
                    (pod["status"], {"containerStatuses": []}),
                    (pod["spec"], {"ephemeralContainers": [{"name": "debug"}]}),
                ):
                    with patch.dict(obj, changes), self.assertRaisesRegex(r.Blocked, "Pod remains|identity or exit changed"):
                        r.stopped(self.saved, self.now, db, workloads, final)

    def test_native_collection(self):
        for count in (0, 1, 3):
            rows = [dict(metadata=dict(name=f"p{i}", uid=str(i), namespace="borealis")) for i in range(count)]
            result = dict(kind="PodList", apiVersion="v1", metadata={"resourceVersion": "a/+?&="}, items=rows)
            with patch.object(r, "kube", return_value=json.dumps(result)) as get:
                self.assertEqual((rows, "a/+?&="), r.pod_list())
                get.assert_called_once_with("get", "--raw", "/api/v1/namespaces/borealis/pods")

    def test_incomplete_lists(self):
        valid = dict(kind="PodList", apiVersion="v1", metadata={"resourceVersion": "v"}, items=[])
        generic = dict(kind="List", apiVersion="v1", metadata={"resourceVersion": ""}, items=[])
        cases = [generic, {}, dict(valid, metadata={}), dict(valid, items=None),
                 dict(valid, items=[{"metadata": {"namespace": "other"}}]),
                 dict(valid, metadata={"resourceVersion": "v", "continue": "next"})]
        cases.extend(dict(valid, metadata={"resourceVersion": v}) for v in ("", None, "0", 1, " ", "a\n"))
        for data in cases:
            with self.subTest(data=data), patch.object(r, "kube", return_value=json.dumps(data)):
                with self.assertRaises((KeyError, r.Blocked)):
                    r.pod_list()

    @staticmethod
    def event(kind):
        meta = {"resourceVersion": "opaque/+"}
        if kind != "BOOKMARK":
            meta.update(namespace="borealis", name="pg", uid="original", deletionTimestamp="now")
        return json.dumps(dict(type=kind, object=dict(kind="Pod", apiVersion="v1", metadata=meta))) + "\n"

    def test_watch(self):
        bookmark = self.event("BOOKMARK")
        for raw in [bookmark, self.event("MODIFIED") + self.event("DELETED") + bookmark]:
            with patch.object(r, "kube", return_value=raw) as watch, patch.object(
                    r.time, "monotonic", side_effect=[0, 8]):
                self.assertEqual(r.pod_history("v/+?&="), {"opaque/+"})
                query = parse_qs(urlsplit(watch.call_args.args[-1]).query)
                self.assertEqual(query["resourceVersion"], ["v/+?&="])
                self.assertEqual(query["allowWatchBookmarks"], ["true"])

    def test_short_empty_compacted_and_transient(self):
        bookmark = self.event("BOOKMARK")
        for raw in ("\n", "bad\n", bookmark.rstrip(), bookmark + "{",
                    '{"type":"ERROR","object":{"code":410}}\n', self.event("ADDED") + bookmark,
                    self.event("ADDED") + self.event("DELETED") + bookmark, bookmark + self.event("ADDED"),
                    '{"type":"BOOKMARK","object":{"kind":"Pod","apiVersion":"v1","metadata":{}}}\n'):
            with self.subTest(raw=raw), patch.object(r, "kube", return_value=raw), patch.object(
                    r.time, "monotonic", side_effect=[0, 8]), self.assertRaises((ValueError, KeyError, r.Blocked)):
                r.pod_history("start")
        with patch.object(r, "kube", return_value=bookmark), patch.object(
                r.time, "monotonic", side_effect=[0, 1]), self.assertRaises(r.Blocked):
            r.pod_history("start")

    def test_replay_must_reach_final_list(self):
        with patch.object(r, "pod_history", side_effect=lambda v: {v}), patch("builtins.print"), self.assertRaises(r.Blocked):
            r.verify_history("before", "after")
        with patch.object(r, "pod_history", side_effect=lambda v: {v, "common"}):
            r.verify_history("before", "after")

    def test_failed_preflight_never_requests_shutdown(self):
        for converted in (True, False):
            saved = copy.deepcopy(self.saved)
            db = {"status": {"currentPrimary": "pg"}} if converted else None
            if not converted:
                saved.update(topology="standalone")
                saved["workloads"][r.DB] = ["c", 1]
            workload = {r.DB: {"spec": {"replicas": 1}}}
            for fail in [subprocess.CalledProcessError(1, "kubectl"), subprocess.TimeoutExpired("kubectl", 12),
                         r.Blocked("short watch")]:
                with patch.object(r, "observe", return_value=(saved, db, workload, {})), \
                     patch.object(Path, "read_text", return_value=json.dumps(saved)), \
                     patch.object(r, "stopped", return_value=({"pg"}, "start")), \
                     patch.object(r, "pod_list", return_value=([], "end")), \
                     patch.object(r, "pod_history", side_effect=fail), patch("builtins.print") as output, \
                     self.assertRaises(type(fail)):
                    r.run(argparse.Namespace(action="watch", record="saved"))
                self.assertFalse(any("Stop PostgreSQL" in str(c) for c in output.call_args_list))

    def test_resume_requires_new_capture(self):
        restored = copy.deepcopy(self.saved)
        restored["generations"]["api"] += 2
        workload = {"api": {"spec": {"replicas": 2}, "status": {"readyReplicas": 2}}}
        db = {"status": {"conditions": [{"type": "Ready", "status": "True"}]}}
        with patch.object(r, "observe", return_value=(restored, db, workload, {})), \
             patch.object(r, "pod_list", return_value=([], "initial")), patch("builtins.print") as out:
            r.run(argparse.Namespace(action="capture", record=None))
            self.assertEqual(json.loads(out.call_args.args[0]), dict(restored, history={}))
        restored["members"]["node"][1] = True
        with self.assertRaises(r.Blocked):
            r.compare(self.saved, restored)

    def test_history_spans_both_shutdown_paths(self):
        for converted in (True, False):
            saved = copy.deepcopy(self.saved)
            db = {"status": {}} if converted else None
            if not converted:
                saved.update(topology="standalone")
                saved["workloads"][r.DB] = ["c", 1]
            workload = {r.DB: {"spec": {"replicas": 1}}}
            with patch.object(r, "observe", return_value=(saved, db, workload, {})), \
                 patch.object(Path, "read_text", return_value=json.dumps(saved)), \
                 patch.object(r, "stopped", side_effect=[({"pg"}, "start"), (set(), "stopped")]), \
                 patch.object(r, "pod_list", side_effect=[([], "pre"), ([], "final")]), \
                 patch.object(r, "verify_history") as verify, patch.object(r, "verify_database"), \
                 patch.object(r, "kube", return_value="database system is shut down"), \
                 patch.object(r, "condition", return_value=True), patch.object(r, "items", return_value=[]), \
                 patch.object(r, "detached"), patch.object(r, "get"), patch("builtins.print") as output:
                r.run(argparse.Namespace(action="watch", record="saved"))
                self.assertEqual([c.args for c in verify.call_args_list], [("start", "pre"), ("start", "final")])
                self.assertIn("Native shutdown checks passed", output.call_args.args[0])

    def test_quiet_response_is_never_proof(self):
        for raw in ("", self.event("DELETED")):
            with patch.object(r, "kube", return_value=raw), patch.object(
                    r.time, "monotonic", side_effect=[0, 8]):
                self.assertEqual(r.pod_history("anchor"), set())
        with patch.object(r, "pod_history", return_value=set()) as read, patch("builtins.print"):
            with self.assertRaisesRegex(r.Blocked, "no common"):
                r.verify_history("original", "final")
            self.assertEqual(len(read.call_args_list), 6)

    def test_retry_requires_one_complete_pair_from_original_versions(self):
        # First responses reproduce the converted Engine. A later progress marker
        # on the opposite stream cannot complete a previous attempt.
        responses = {"original": iter([{"a"}, set(), {"b"}]), "final": iter([set(), {"a"}, {"b"}])}
        with patch.object(r, "pod_history", side_effect=lambda v: next(responses[v])) as read, patch("builtins.print"):
            r.verify_history("original", "final")
            self.assertEqual(len(read.call_args_list), 6)

    def test_replay_does_not_retry_an_unsafe_or_incomplete_stream(self):
        for failure in (r.Blocked("new Pod"), subprocess.TimeoutExpired("watch", 12),
                        ValueError("bad JSON"), r.Blocked("compacted")):
            def history(version):
                if version == "final":
                    raise failure
                return set()
            with patch.object(r, "pod_history", side_effect=history) as read:
                with self.assertRaises(type(failure)):
                    r.verify_history("original", "final")
                self.assertEqual(len(read.call_args_list), 2)

    def test_progress_read_is_not_proof(self):
        with patch.object(r, "wait", return_value=(set(), set())), patch("builtins.print"), \
             patch.object(r, "pod_list", return_value=([], "later")) as listing, \
             patch.object(r, "pod_history", side_effect=lambda v: {"later"} if v == "old" else set()):
            with self.assertRaises(r.Blocked):
                r.verify_history("old", "new")
            self.assertEqual(listing.call_count, 3)
        with patch.object(r, "wait", return_value=(set(), set())), \
             patch.object(r, "pod_list", side_effect=r.Blocked("list failed")), \
             patch.object(r, "pod_history", return_value={"common"}):
            with self.assertRaisesRegex(r.Blocked, "list failed"):
                r.verify_history("old", "new")
