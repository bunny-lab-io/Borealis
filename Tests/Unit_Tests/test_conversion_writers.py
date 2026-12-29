"""Replays of conversion after standalone restart. No Kubernetes or host writes."""
import importlib.util
import json
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch

CLUSTER = Path(__file__).resolve().parents[2] / "Data/Engine/K3s/cluster"
spec = importlib.util.spec_from_file_location("conversion_writers", CLUSTER / "conversion_writers.py")
writers = importlib.util.module_from_spec(spec)
spec.loader.exec_module(writers)


def pod(name, phase="Succeeded"):
    return {"metadata": {"uid": name, "name": name, "labels": {writers.NAME: name}},
            "spec": {"containers": [{"name": name}]},
            "status": {"phase": phase, "containerStatuses": [{"name": name, "ready": False, "state": {
                "terminated": {"reason": "Completed", "exitCode": 0, "finishedAt": "2026-12-29T02:20:23Z"}}}]}}


def deployment(name, count=1):
    return {"metadata": {"name": name, "uid": name, "generation": 1}, "spec": {"replicas": count},
            "status": {"readyReplicas": count}}


class ConversionTests(unittest.TestCase):
    def test_reboot_history_and_incomplete_execution(self):
        for name in (*writers.WRITERS, writers.WORKER):
            self.assertTrue(writers.terminal(pod(name)))
            self.assertTrue(writers.terminal(pod(name, "Failed")))
            for phase in ("Pending", "Running", "Unknown", ""):
                self.assertFalse(writers.terminal(pod(name, phase)))
            old = pod(name)
            old["metadata"]["deletionTimestamp"] = "now"
            self.assertFalse(writers.terminal(old))
            for key in ("initContainers", "ephemeralContainers"):
                old = pod(name)
                old["spec"][key] = [{"name": "extra"}]
                self.assertFalse(writers.terminal(old))
            for state in ({"running": {}}, {"waiting": {}}, {}, {"terminated": {}}):
                old = pod(name)
                old["status"]["containerStatuses"][0]["state"] = state
                self.assertFalse(writers.terminal(old))
        with patch.object(writers, "get", return_value={}):
            with self.assertRaises(RuntimeError):
                writers.wait_stopped("api", 0)

    def test_scale_exact_owner_and_lost_ack(self):
        api = deployment("api")
        original = writers.capture(api)

        def lost(*args):
            self.assertEqual(args[:3], ("patch", "deployment/api", "--type=json"))
            ops = json.loads(args[-1])
            self.assertEqual([op["value"] for op in ops[:-1]], ["api", 1, 1])
            api["spec"]["replicas"] = ops[-1]["value"]
            api["metadata"]["generation"] += 1
            raise RuntimeError("lost response")

        with patch.object(writers, "get", return_value=api), patch.object(writers, "run", side_effect=lost) as run:
            writers.scale("deployment/api", original, 0)
            self.assertEqual(api["spec"]["replicas"], 0)
            api["metadata"]["uid"] = "different"
            with self.assertRaises(RuntimeError):
                writers.scale("deployment/api", original, 1)
            run.assert_called_once()

    def test_api_only_recovery(self):
        api = deployment("api-backend", 0)
        bridge = "borealis.io/bridge-config-hash"
        template = {"metadata": {"annotations": {bridge: "hash"}}, "spec": {"containers": [{"image": "api"}]}}
        api["spec"]["template"] = template
        api["metadata"].update(generation=2, annotations={
            bridge: "hash", "kubectl.kubernetes.io/last-applied-configuration":
                json.dumps({"spec": {"template": template, "replicas": 1}})})
        node = {"metadata": {}, "status": {"conditions": [{"type": "Ready", "status": "True"}]}}
        job = {"metadata": {"labels": {"borealis.io/operation-id": "op"}},
               "status": {"conditions": [{"type": "Failed", "status": "True"}]}}
        with TemporaryDirectory() as directory, patch.object(writers, "items", side_effect=lambda k, *a:
                [node] if k == "nodes" else [job] if k == "jobs" else [pod("api")]), patch.object(
                writers, "get", side_effect=lambda k: api if k == "deployment/api-backend" else deployment(k)), patch.object(
                writers, "endpoint", return_value={"name": "shadow"}), patch.object(
                writers, "verify_route", return_value="source"), patch.object(writers, "sql") as sql, patch.object(
                writers, "scale") as scale:
            root = Path(directory)
            (root / "Engine/Backups/ClusterMigration").mkdir(parents=True)
            args = root, "op", "api-backend", "db"
            sql.side_effect = ["t", "op:db", "f", "t", "other:db"]
            writers.recover_api(*args)
            for _ in range(2):
                with self.assertRaises(RuntimeError):
                    writers.recover_api(*args, apply=True)
            job["status"]["active"] = 1
            with self.assertRaises(RuntimeError):
                writers.recover_api(*args, apply=True)
            scale.assert_not_called()

    def test_failure_at_each_drain_boundary_and_successful_continuation(self):
        from copy import deepcopy
        for boundary in (*writers.WRITERS, writers.WORKER, None):
            with self.subTest(boundary=boundary), TemporaryDirectory() as folder:
                root = Path(folder)
                journal = root / "Engine/Backups/ClusterMigration/writers.json"
                journal.parent.mkdir(parents=True)
                names = (*writers.WRITERS, "postgres-db")
                original = {n: deployment(n, 2 if n == writers.WRITERS[-1] else 1) for n in names}
                current = deepcopy(original)
                current["borealis-postgres"] = deployment("borealis-postgres")
                history = [pod(n) for n in writers.WRITERS]
                history.append(pod(writers.WRITERS[-1]))
                scaled = []
                target = "db"
                def read(resource, *args):
                    if resource == "deployments":
                        return list(current.values())
                    if resource == "pods":
                        self.assertTrue(all(writers.terminal(p) for p in history))
                        return history
                    raise AssertionError(resource)

                def change(resource, before, count):
                    name = resource.split("/")[1]
                    intent = json.loads(journal.read_text())
                    self.assertEqual(set(intent["deployments"]), set(writers.WRITERS))
                    self.assertEqual(intent["owner"], "operation:1")
                    if count == current[name]["spec"]["replicas"]:
                        return
                    current[name]["metadata"]["generation"] += 1
                    current[name]["spec"]["replicas"] = count
                    scaled.append(name)
                    if name == boundary and not count:
                        raise RuntimeError("uncertain shutdown")

                def worker_stop(_):
                    if boundary == writers.WORKER:
                        raise RuntimeError("uncertain shutdown")

                def verify(name, receipt):
                    self.assertEqual(current[name]["spec"]["replicas"], receipt["replicas"])

                with patch.object(writers, "active_owner", return_value="operation:1"), patch.object(
                        writers, "verify_route", side_effect=lambda root, service: target), patch.object(
                        writers, "items", side_effect=read), patch.object(
                        writers, "get", side_effect=lambda res: current[res.split("/")[1]]), patch.object(
                        writers, "scale", side_effect=change), patch.object(
                        writers, "stop_workers", side_effect=worker_stop), patch.object(
                        writers, "verify_deployment", side_effect=verify) as verified, patch.object(
                        writers, "verify_settings"), patch.object(
                        writers, "endpoint", return_value={"name": "new", "uid": "primary"}):
                    writers.handoff(root, "prepare")
                    if boundary:
                        with self.assertRaisesRegex(RuntimeError, "uncertain shutdown"):
                            writers.handoff(root, "drain")
                    else:
                        writers.handoff(root, "drain")
                        writers.handoff(root, "switch", "new")
                        target = "primary"
                        writers.handoff(root, "commit")
                    writers.handoff(root, "restore")
                    self.assertEqual(verified.call_count, len(writers.WRITERS))
                    for name in writers.WRITERS:
                        self.assertEqual(current[name]["spec"], original[name]["spec"])
                    self.assertEqual(current["postgres-db"]["spec"]["replicas"], int(bool(boundary)))
                    self.assertEqual(json.loads(journal.read_text())["phase"], "restored")

    def test_guard_trap_runs_on_first_shutdown_failure(self):
        import subprocess
        text = (CLUSTER / "cluster-node-workflow.sh").read_text()
        fragment = text[text.index('writer_mode="$(writer_guard prepare)"'):text.index('  k3s kubectl -n "${namespace}" exec postgres-db-0')]
        for fail in ("true", "false"):
            script = """set -euo pipefail
writer_guard() {
 case "$1" in
 prepare) echo standalone;;
 drain) return 19;;
 restore) echo recovery; """ + fail + """;;
 *) exit 89;;
 esac
}
""" + fragment + "exit 91\nfi\n"
            result = subprocess.run(["bash", "-c", script], capture_output=True, text=True)
            self.assertEqual(result.returncode, 19 if fail == "true" else 1)
            self.assertEqual(result.stdout.strip(), "recovery")
            self.assertEqual("recovery incomplete" in result.stderr, fail == "false")

    def test_no_compensation_across_uncertain_routes_and_report_restore_failure(self):
        state = dict(owner="a", source="db", phase="switching", deployments={n: {"replicas": 1} for n in writers.WRITERS}, workers={})
        with patch.object(writers, "get", return_value=deployment("db")), patch.object(
                writers, "verify_route", return_value="other"), patch.object(writers, "scale") as scale:
            with self.assertRaisesRegex(RuntimeError, "authority changed"):
                writers.restore(None, state)
            scale.assert_not_called()
        state["phase"] = "draining"
        with patch.object(writers, "ensure_source"), patch.object(
                writers, "scale", side_effect=[RuntimeError("denied"), None, None, None]) as scale, patch.object(
                writers, "verify_deployment", side_effect=[RuntimeError("not ready"), None, None, None]):
            with self.assertRaisesRegex(RuntimeError, "api-backend: denied.*api-backend: not ready"):
                writers.restore(None, state)
            self.assertEqual(scale.call_count, 4)

    def test_worker_scope_and_uncertain_deletion(self):
        worker = pod("worker", "Running")
        meta = worker["metadata"]
        meta["resourceVersion"] = "17"
        meta["labels"].update({writers.MANAGER: "borealis-operator", "borealis.io/site-id": "1",
                               "borealis.io/worker-guid": "guid"})
        original = {"worker": ["worker", *writers.worker_binding(worker)]}
        with patch.object(writers, "items", side_effect=[[worker, pod("old")], []]), patch.object(
                writers, "run", side_effect=RuntimeError("response lost")) as run:
            writers.stop_workers(original)
            run.assert_called_once()
            self.assertEqual(json.loads(run.call_args.kwargs["data"])["preconditions"], {"uid": "worker", "resourceVersion": "17"})
        with patch.object(writers, "items", return_value=[worker]), patch.object(writers, "run") as run:
            with self.assertRaisesRegex(RuntimeError, "changed"):
                writers.stop_workers({})
            run.assert_not_called()

    def test_interrupted_drain_restores_original_counts_before_new_capture(self):
        with TemporaryDirectory() as folder, patch.object(writers, "ensure_source"), patch.object(
                writers, "scale") as scale, patch.object(writers, "verify_deployment"), patch.object(
                writers, "verify_route", return_value="source"), patch.object(
                writers, "get", return_value=deployment("db")), patch.object(writers, "capture_writers") as capture:
            root = Path(folder)
            journal = root / "Engine/Backups/ClusterMigration/writers.json"
            journal.parent.mkdir(parents=True)
            original = {n: writers.capture(deployment(n, i)) for i, n in enumerate(writers.WRITERS, start=1)}
            state = dict(phase="draining", deployments=original, owner="operation:1", source="source", workers={})
            journal.write_text(json.dumps(state))

            def inventory(_):
                self.assertEqual([c.args[2] for c in scale.call_args_list], [1, 2, 3, 4])
                self.assertEqual(json.loads(journal.read_text())["phase"], "restored")
                return state

            capture.side_effect = inventory
            writers.handoff(root, "prepare")
            self.assertEqual(json.loads(journal.read_text())["phase"], "draining")

    def test_converted_retry_verifies_authority_without_reimport(self):
        from contextlib import redirect_stdout
        from io import StringIO
        with TemporaryDirectory() as folder:
            root = Path(folder)
            journal = root / "Engine/Backups/ClusterMigration/writers.json"
            journal.parent.mkdir(parents=True)
            state = dict(owner="op:1", phase="restored", target="pre-restart",
                         postgres={"uid": "postgres-db"}, cluster="original")
            cluster = {"metadata": {"name": "borealis-postgres", "uid": "original"},
                       "status": {"currentPrimary": "writer"}}
            live = pod("writer", "Running")
            live["metadata"]["ownerReferences"] = [{"uid": "original"}]
            live["status"]["conditions"] = [{"type": "Ready", "status": "True"}]
            for failure in ("", "changed database", "old writer active", "foreign operation",
                            "uncertain execution", "lost route", "missing receipt", "replaced source"):
                with self.subTest(failure=failure):
                    journal.write_text(json.dumps(state if failure != "missing receipt" else None))
                    old = deployment("postgres-db", int(failure == "old writer active"))
                    if failure == "replaced source":
                        old["metadata"]["uid"] = "foreign"
                    history = pod("postgres-db", "Pending" if failure == "uncertain execution" else "Succeeded")
                    resources = {"statefulset/postgres-db": old, "pod/writer": live,
                                 "clusters.postgresql.cnpg.io/borealis-postgres": cluster}
                    if failure == "changed database":
                        resources["clusters.postgresql.cnpg.io/borealis-postgres"] = {
                            **cluster, "metadata": {"uid": "replaced", "name": "borealis-postgres"}}
                    ref = {"name": "writer", "uid": "writer"}
                    owner = "other:2" if failure == "foreign operation" else "op:2"
                    with patch.object(writers, "get", side_effect=resources.__getitem__), patch.object(
                            writers, "items", return_value=[history]), patch.object(
                            writers, "verify_settings", side_effect=RuntimeError("route") if failure == "lost route" else None), patch.object(
                            writers, "endpoint", return_value=ref), patch.object(
                            writers, "active_owner", return_value=owner), patch.object(
                            writers, "capture_writers", side_effect=AssertionError("migration replay")), patch.object(
                            writers, "scale", side_effect=AssertionError("unexpected mutation")), redirect_stdout(StringIO()) as output:
                        if failure:
                            with self.assertRaises(RuntimeError):
                                writers.handoff(root, "verify")
                            with self.assertRaises(RuntimeError):
                                writers.handoff(root, "prepare")
                        else:
                            writers.handoff(root, "prepare")
                            writers.handoff(root, "verify")
                            self.assertEqual(output.getvalue(), "converted\n")
