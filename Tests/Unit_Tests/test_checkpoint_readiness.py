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
        pods = {"items": [], "metadata": {"resourceVersion": "1"}}
        with patch.object(r, "items", return_value={}), patch.object(r, "get", return_value=pods):
            r.stopped(self.saved, self.now, db, workloads, True)
            status["status"] = "Unknown"
            with self.assertRaises(r.Blocked):
                r.stopped(self.saved, self.now, db, workloads, True)
            status["status"] = "True"
            pods["items"].append({"metadata": {}})
            with self.assertRaises(r.Blocked):
                r.stopped(self.saved, self.now, db, workloads, True)
