from __future__ import annotations

import base64
import copy
import importlib.util
import json
import hashlib
import subprocess
import tempfile
from pathlib import Path
import unittest
from unittest import mock


REPO_ROOT = Path(__file__).resolve().parents[2]
MODULE_PATH = REPO_ROOT / "Data/Engine/K3s/cluster/reconcile-node-workloads.py"
SPEC = importlib.util.spec_from_file_location("borealis_cluster_workloads", MODULE_PATH)
if SPEC is None or SPEC.loader is None:
    raise RuntimeError("cluster workload reconciler module unavailable")
MODULE = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(MODULE)


PUBLISHER_SPEC = importlib.util.spec_from_file_location("agent_publisher", MODULE_PATH.with_name("cluster_agent_publisher.py"))
PUBLISHER = importlib.util.module_from_spec(PUBLISHER_SPEC)
PUBLISHER_SPEC.loader.exec_module(PUBLISHER)


class ClusterReleaseSchemaTests(unittest.TestCase):
    def test_snapshot_digest_and_previous_release_limits_on_all_projections(self):
        import yaml

        documents = yaml.safe_load_all((MODULE_PATH.parent / "crds.yaml").read_text())
        fields = {"BorealisCluster": "baselineRelease", "BorealisNodeRuntime": "desiredRelease",
                  "BorealisClusterOperation": "targetRelease"}
        for crd in documents:
            kind = crd["spec"]["names"]["kind"]
            if kind not in fields:
                continue
            with self.subTest(kind=kind):
                schema = crd["spec"]["versions"][0]["schema"]["openAPIV3Schema"]
                field = schema["properties"]["spec"]["properties"][fields.pop(kind)]
                self.assertEqual((field["type"], field["maxLength"]), ("string", len("dev-" + "a" * 64)))
                legacy, snapshot = field["anyOf"]
                self.assertEqual(legacy["maxLength"], 32)
                if kind == "BorealisCluster":
                    self.assertRegex("2026.11.1-rc.30", legacy["pattern"])
                    self.assertRegex("dev-0123456789ab", legacy["pattern"])
                    self.assertNotRegex("arbitrary", legacy["pattern"])
                self.assertEqual(snapshot, {"pattern": "^dev-[0-9a-f]{64}$"})
        self.assertFalse(fields)


def patched_generic_deployment(container_name: str, image: str, revision: str) -> str:
    return json.dumps(
        {
            "metadata": {"annotations": {"borealis.io/revision": revision}},
            "spec": {
                "replicas": 0,
                "template": {
                    "metadata": {"annotations": {"borealis.io/revision": revision}},
                    "spec": {"containers": [{"name": container_name, "image": image}]},
                },
            },
        }
    )


class ClusterWorkloadReconcilerTests(unittest.TestCase):
    def test_vip_lease_endpoint_migrates_legacy_manifest_once(self):
        container = {"name": "kube-vip", "env": [{"name": "vip_arp", "value": "true"}]}
        pod = {"containers": [container], "serviceAccountName": "kube-vip-borealis", "hostNetwork": True,
               "nodeSelector": {"borealis.io/control-plane-eligible": "true"}}
        daemonset = {"metadata": {"resourceVersion": "71"}, "spec": {"template": {"spec": pod}}}
        patch_count = 0

        def command(*args):
            nonlocal patch_count
            self.assertEqual(args[:2], ("-n", "kube-system"))
            self.assertIn("daemonset/kube-vip-borealis-cluster", args)
            if args[2] == "get":
                return json.dumps(daemonset)
            if args[2] == "patch":
                self.assertIn("--type=strategic", args)
                patch = json.loads(args[-1])
                self.assertEqual(patch["metadata"], {"resourceVersion": "71"})
                target, = patch["spec"]["template"]["spec"]["containers"]
                self.assertEqual(target["name"], "kube-vip")
                self.assertEqual(target["env"], [{"name": "KUBERNETES_SERVICE_HOST", "value": "127.0.0.1"},
                                                 {"name": "KUBERNETES_SERVICE_PORT", "value": "6443"}])
                container["env"].extend(target["env"])
                patch_count += 1
            else:
                self.assertEqual(args[2:4], ("rollout", "status"))
            return ""

        with mock.patch.object(MODULE, "kubectl", side_effect=command):
            MODULE.reconcile_local_vip_api()
            MODULE.reconcile_local_vip_api()
            container["env"][-1]["value"] = "443"
            with self.assertRaisesRegex(RuntimeError, "Unexpected Kubernetes API endpoint"):
                MODULE.reconcile_local_vip_api()
            pod["hostNetwork"] = False
            with self.assertRaisesRegex(RuntimeError, "host-networked"):
                MODULE.reconcile_local_vip_api()
        self.assertEqual(patch_count, 1)

    def test_cnpg_operator_node_loss_policy_is_idempotent_and_retains_other_tolerations(self):
        other = {"key": "dedicated", "operator": "Exists", "effect": "NoSchedule"}
        spec = {"tolerations": [other]}
        deployment = {"metadata": {"resourceVersion": "71"}, "spec": {"template": {"spec": spec}}}
        patches = []
        def command(*args):
            self.assertEqual(args[:2], ("-n", "cnpg-system"))
            self.assertIn("deployment/cnpg-controller-manager", args)
            if args[2] == "get":
                return json.dumps(deployment)
            if args[2] == "patch":
                patch = json.loads(args[-1])
                self.assertEqual(patch["metadata"], {"resourceVersion": "71"})
                spec.update(patch["spec"]["template"]["spec"])
                patches.append(patch)
            else:
                self.assertEqual(args[2:4], ("rollout", "status"))
            return ""

        with mock.patch.object(MODULE, "kubectl", side_effect=command):
            MODULE.reconcile_cnpg_operator_failover()
            MODULE.reconcile_cnpg_operator_failover()
        self.assertEqual(len(patches), 1)
        self.assertEqual(spec["tolerations"][0], other)
        self.assertEqual(spec["tolerations"][1:], [
            {"key": "node.kubernetes.io/" + key, "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": 30}
            for key in ("not-ready", "unreachable")])

    def test_only_founder_publishes_selected_agent_build(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            config = root / "config/agent_artifact.json"
            config.parent.mkdir()
            build = "a" * 64
            archive = b"compiled installer fixture"
            digest = hashlib.sha256(archive).hexdigest()
            selected = {"artifact_id": "engine-" + build[:20], "build_id": build, "compiled_at": 123,
                        "artifact_size": len(archive), "artifact_sha256": digest}
            config.write_text(json.dumps({"source": "engine", "artifact": {**selected, "unrelated": "private"}}))
            founding_config = root / "30-borealis-cluster.yaml"
            node = "borealis-node-01"
            pod = {"metadata": {"name": "api-pod"}, "spec": {"nodeName": node,
                   "containers": [{"name": "api-backend", "volumeMounts": [{"name": "agent-artifacts", "mountPath": PUBLISHER.CACHE_DIR}]}],
                   "volumes": [{"name": "agent-artifacts", "persistentVolumeClaim": {"claimName": "borealis-agent-artifacts"}}]},
                   "status": {"conditions": [{"type": "Ready", "status": "True"}]}}
            source = root / "cache/AgentUpdates" / (selected["artifact_id"] + ".zip")
            source.parent.mkdir(parents=True)
            source.write_bytes(archive)
            shared = root / "shared"
            shared.mkdir()
            published = []

            def kube(*args, stage, stream=None, data=None):
                if args[0] == "get":
                    return json.dumps({"items": [pod]}).encode()
                if args[0] == "apply":
                    published.append(json.loads(data))
                    return b""
                self.assertEqual(args[0], "exec")
                cmd = list(args[args.index("--") + 1:])
                cmd[cmd.index(PUBLISHER.CACHE_DIR)] = str(shared)
                return subprocess.run(cmd, stdin=stream, capture_output=True, check=True).stdout

            with mock.patch.object(PUBLISHER, "CONVERSION_CONFIG", founding_config), mock.patch.object(PUBLISHER, "kubectl", side_effect=kube) as calls:
                PUBLISHER.publish_agent_target(root, node)
                calls.assert_not_called()
                founding_config.write_text("cluster-init: true\n")
                PUBLISHER.publish_agent_target(root, node)
                self.assertEqual(json.loads(published[-1]["data"]["agent_artifact.json"])["artifact"], selected)
                self.assertEqual((shared / source.name).read_bytes(), archive)
                calls.reset_mock()
                PUBLISHER.publish_agent_target(root, node)
                self.assertFalse(any("-i" in call.args for call in calls.call_args_list))
                selected["artifact_sha256"] = "b" * 64
                config.write_text(json.dumps({"source": "engine", "artifact": selected}))
                with self.assertRaises(subprocess.CalledProcessError):
                    PUBLISHER.publish_agent_target(root, node)
                self.assertEqual(len(published), 2)
                self.assertEqual(list(shared.iterdir()), [shared / source.name])
                self.assertEqual((shared / source.name).read_bytes(), archive)
                selected["artifact_id"] = "different"
                config.write_text(json.dumps({"source": "engine", "artifact": selected}))
                with self.assertRaisesRegex(RuntimeError, "identity"):
                    PUBLISHER.publish_agent_target(root, node)

    def test_route_daemonset_follows_a_fully_promoted_digest(self):
        image = "docker.io/borealis-engine/wireguard-tunnel@sha256:" + "a" * 64
        for case in ("converged", "mixed", "unchanged", "single member"):
            with self.subTest(case=case):
                route = {"metadata": {"resourceVersion": "23"}, "spec": {"template": {"spec": {"containers": [
                    {"name": "route-reconciler", "image": image if case == "unchanged" else "previous"}]}}}}
                members = ("engine-01",) if case == "single member" else ("engine-01", "engine-02", "engine-03")
                calls = []
                def command(*args):
                    calls.append(args)
                    if "nodes" in args:
                        return json.dumps({"items": [{"metadata": {"name": n}} for n in members]})
                    if "pods" in args:
                        return json.dumps({"items": [
                            {"metadata": {}, "spec": {"nodeName": n}, "status": {"containerStatuses": [
                                {"name": "wireguard-tunnel", "ready": True,
                                 "imageID": "previous" if case == "mixed" and n == "engine-02" else image}]}}
                            for n in members]})
                    return ""
                with mock.patch.object(MODULE, "load_json", return_value=route), mock.patch.object(MODULE, "kubectl", side_effect=command):
                    MODULE.reconcile_route_image(image)
                patches = [args for args in calls if "patch" in args]
                self.assertEqual(len(patches), int(case in ("converged", "single member")))
                self.assertEqual(any("rollout" in args for args in calls), case != "mixed")
                if patches:
                    self.assertEqual(json.loads(patches[0][-1]), {
                        "metadata": {"resourceVersion": "23"}, "spec": {"template": {"spec": {
                            "containers": [{"name": "route-reconciler", "image": image}]}}}})

    def test_route_daemonset_preserves_tag_only_manifest(self):
        with mock.patch.object(MODULE, "kubectl") as command, mock.patch.object(MODULE, "load_json") as load:
            MODULE.reconcile_route_image("borealis-engine/wireguard-tunnel:sha-123456789abc")
            command.assert_not_called()
            load.assert_not_called()

    def test_running_image_verification_after_promotion(self):
        image = "docker.io/borealis-engine/api-backend@sha256:" + "a" * 64
        base = "borealis-cluster-controller"
        for case in ("ready", "old digest", "missing", "terminating", "wrong node", "unready", "wrong container", "waiting"):
            with self.subTest(case=case):
                container = {"name": "controller", "ready": True, "state": {"running": {}}, "imageID": image}
                pod = {"metadata": {"labels": {"app.kubernetes.io/name": base}},
                       "spec": {"nodeName": "engine-01"},
                       "status": {"phase": "Running", "conditions": [{"type": "Ready", "status": "True"}],
                                  "containerStatuses": [container]}}
                if case == "old digest":
                    container["imageID"] = image[:-1] + "b"
                elif case == "terminating":
                    pod["metadata"]["deletionTimestamp"] = "2026-01-01T00:00:00Z"
                elif case == "wrong node":
                    pod["spec"]["nodeName"] = "engine-02"
                elif case == "unready":
                    pod["status"]["conditions"][0]["status"] = "False"
                elif case == "wrong container":
                    container["name"] = "other"
                elif case == "waiting":
                    container["state"] = {"waiting": {}}
                response = json.dumps({"items": [] if case == "missing" else [pod]})
                with mock.patch.object(MODULE, "kubectl", return_value=response):
                    if case == "ready":
                        MODULE.verify_running_images("engine-01", [base], {"api-backend": image})
                    else:
                        with self.assertRaises(RuntimeError):
                            MODULE.verify_running_images("engine-01", [base], {"api-backend": image})

    def test_promoted_images_ignore_only_definitive_reboot_history(self):
        base = "api-backend"
        image = "repo/api@sha256:" + "b" * 64
        live = self.stopped_role(base, "Running")
        live["metadata"].update(name="current", uid="current")
        live["status"].update(conditions=[{"type": "Ready", "status": "True"}],
                              containerStatuses=[{"name": base, "ready": True,
                                                  "state": {"running": {}}, "imageID": image}])

        def verify(*pods):
            with mock.patch.object(MODULE, "kubectl", return_value=json.dumps({"items": pods})) as read:
                MODULE.verify_running_images("a", [base], {base: image})
                read.assert_called_once()

        for phase in ("Succeeded", "Failed"):
            old = self.stopped_role(base, phase)
            verify(old, live)
            verify(live, old)
            with self.assertRaisesRegex(RuntimeError, "Missing ready"):
                verify(old)
            for change in ("unknown", "no UID", "incomplete", "terminating", "wrong digest"):
                with self.subTest(phase=phase, change=change):
                    candidate = copy.deepcopy(old)
                    if change == "unknown":
                        candidate["status"]["phase"] = "Unknown"
                    elif change == "no UID":
                        candidate["metadata"].pop("uid")
                    elif change == "incomplete":
                        candidate["spec"]["initContainers"] = [{"name": "sidecar"}]
                    elif change == "terminating":
                        candidate["metadata"]["deletionTimestamp"] = "now"
                    else:
                        candidate = copy.deepcopy(live)
                        candidate["status"]["containerStatuses"][0]["imageID"] = image[:-1] + "c"
                    with self.assertRaises(RuntimeError):
                        verify(candidate, live)

    def test_development_mount_requires_local_opt_in(self):
        pod, container = {}, {}
        for enabled in (True, True, False, True):
            MODULE.mount_development_catalog(pod, container, enabled)
            self.assertEqual(len(pod["volumes"]), int(enabled))
            self.assertEqual(len(container["env"]), int(enabled))
            self.assertEqual(len(container["volumeMounts"]), int(enabled))
        self.assertTrue(container["volumeMounts"][0]["readOnly"])
        self.assertEqual(pod["volumes"][0]["hostPath"]["type"], "Directory")
        container["volumeMounts"][0]["readOnly"] = False
        with self.assertRaisesRegex(RuntimeError, "conflicting"):
            MODULE.mount_development_catalog(pod, container, True)

    def test_cluster_scratch_preserves_existing_mounts_and_rejects_conflicts(self) -> None:
        path = "/var/tmp/borealis-cluster"
        memory = {"name": "tmp", "emptyDir": {"medium": "Memory", "sizeLimit": "128Mi"}}
        mount = {"name": "tmp", "mountPath": "/tmp"}
        pod = {"volumes": [memory]}
        container = {"volumeMounts": [mount]}
        for _ in range(2):
            MODULE.mount_cluster_scratch(pod, container)
        self.assertEqual(pod["volumes"], [memory, {"name": "cluster-scratch", "emptyDir": {}}])
        self.assertEqual(container["volumeMounts"], [mount, {"name": "cluster-scratch", "mountPath": path}])
        self.assertEqual(container["env"], [{"name": "BOREALIS_CLUSTER_SCRATCH_DIR", "value": path}])
        for volume, extra_mount in [
            ({"name": "cluster-scratch", "emptyDir": {"medium": "Memory"}}, []),
            ({"name": "cluster-scratch", "hostPath": {"path": "/tmp"}}, []),
            (memory, [{"name": "tmp", "mountPath": path}]),
        ]:
            with self.subTest(volume=volume, mounts=extra_mount), self.assertRaises(RuntimeError):
                MODULE.mount_cluster_scratch({"volumes": [volume]}, {"volumeMounts": extra_mount})

    def test_api_identity_custody_uses_actual_pod_and_node(self) -> None:
        fields = {"BOREALIS_ENGINE_NODE_NAME": "spec.nodeName", "BOREALIS_ENGINE_POD_NAME": "metadata.name", "BOREALIS_ENGINE_POD_UID": "metadata.uid"}
        for candidate in (False, True):
            source = {"metadata": {}, "spec": {"template": {"metadata": {}, "spec": {"containers": [{"name": "api-backend", "startupProbe": {"periodSeconds": 2, "failureThreshold": 30}, "livenessProbe": {"initialDelaySeconds": 0}, "env": [{"name": name, "value": "copied-source"} for name in fields for _ in range(2)]}]}}}}
            with mock.patch.object(MODULE, "load_json", return_value=source), mock.patch.object(MODULE, "cluster_virtual_ip", return_value="192.168.3.248"), mock.patch.object(MODULE, "kubectl", return_value="") as kubectl:
                MODULE.reconcile_one("api-backend", "api-backend", "engine-2", "a" * 40, {"api-backend": "borealis/api-backend@sha256:" + "b" * 64}, candidate, network=b"local")
            manifest = json.loads(next(call.kwargs["stdin"] for call in kubectl.call_args_list if "apply" in call.args))
            env = manifest["spec"]["template"]["spec"]["containers"][0]["env"]
            self.assertIn({"name": "BOREALIS_CLUSTER_SCRATCH_DIR", "value": "/var/tmp/borealis-cluster"}, env)
            for name, field in fields.items():
                self.assertEqual([entry for entry in env if entry["name"] == name], [{"name": name, "valueFrom": {"fieldRef": {"apiVersion": "v1", "fieldPath": field}}}])
            self.assertEqual(next(entry["value"] for entry in env if entry["name"] == "BOREALIS_CLUSTER_SITE_WORKER_ROUTES"), "1")
            self.assertEqual(next(entry["value"] for entry in env if entry["name"] == "BOREALIS_API_BACKGROUND_LOOPS"), "0" if candidate else "1")

    def test_aegis_trust_bootstrap_preserves_existing_policy(self) -> None:
        with mock.patch.object(MODULE, "kubectl", return_value='{"data":{"ca-bundle.crt":"old+new"}}') as kubectl:
            MODULE.ensure_aegis_trust_bundle()
        self.assertEqual(kubectl.call_count, 1)
        self.assertIn("get", kubectl.call_args.args)

    def test_aegis_trust_bootstrap_creates_only_initial_public_bundle(self) -> None:
        ca = "-----BEGIN CERTIFICATE-----\ninitial-public-ca\n-----END CERTIFICATE-----\n"
        with mock.patch.object(MODULE, "kubectl", side_effect=["", '{"items":[]}', base64.b64encode(ca.encode()).decode(), ""]) as kubectl:
            MODULE.ensure_aegis_trust_bundle()
        calls = kubectl.call_args_list
        self.assertEqual(calls[2].args[-1], "jsonpath={.data.ca\\.crt}")
        self.assertEqual(calls[3].args, ("create", "-f", "-"))
        manifest = json.loads(calls[3].kwargs["stdin"])
        self.assertEqual(manifest["data"], {"ca-bundle.crt": ca})
        self.assertEqual(manifest["metadata"]["name"], "borealis-aegis-trust")

    def test_aegis_trust_bootstrap_refuses_missing_adopted_policy(self) -> None:
        deployment = {"spec": {"template": {"spec": {"volumes": [{
            "name": "aegis-mtls", "projected": {"sources": [{"configMap": {"name": "borealis-aegis-trust"}}]},
        }]}}}}
        with mock.patch.object(MODULE, "kubectl", side_effect=["", json.dumps({"items": [deployment]})]) as kubectl:
            with self.assertRaisesRegex(RuntimeError, "restore operator-approved CA bundle"):
                MODULE.ensure_aegis_trust_bundle()
        self.assertEqual(kubectl.call_count, 2)

    def test_aegis_trust_bootstrap_fails_on_read_errors_and_preserves_create_race(self) -> None:
        with mock.patch.object(MODULE, "kubectl", side_effect=RuntimeError("Forbidden")) as kubectl:
            with self.assertRaisesRegex(RuntimeError, "Forbidden"):
                MODULE.ensure_aegis_trust_bundle()
        self.assertEqual(kubectl.call_count, 1)
        ca = base64.b64encode(b"-----BEGIN CERTIFICATE-----\npublic-ca\n-----END CERTIFICATE-----").decode()
        for existing in ("", '{"data":{"ca-bundle.crt":"operator-policy"}}'):
            with mock.patch.object(MODULE, "kubectl", side_effect=["", '{"items":[]}', ca, RuntimeError("create conflict"), existing]) as kubectl:
                if existing:
                    MODULE.ensure_aegis_trust_bundle()
                else:
                    with self.assertRaisesRegex(RuntimeError, "create conflict"):
                        MODULE.ensure_aegis_trust_bundle()
            self.assertFalse(any("apply" in call.args for call in kubectl.call_args_list))

    def test_api_workloads_require_independent_projected_aegis_trust(self) -> None:
        for candidate in (False, True):
            source = {"metadata": {}, "spec": {"replicas": 1, "template": {"metadata": {}, "spec": {"containers": [{"name": "api", "startupProbe": {"periodSeconds": 2, "failureThreshold": 30}, "livenessProbe": {"initialDelaySeconds": 0}}]}}}}
            with mock.patch.object(MODULE, "load_json", return_value=source), mock.patch.object(MODULE, "cluster_virtual_ip", return_value="192.168.3.248"), mock.patch.object(MODULE, "kubectl", return_value="") as kubectl:
                MODULE.reconcile_one("api-backend", "api-backend", "engine-2", "a" * 40, {"api-backend": "borealis/api-backend@sha256:" + "b" * 64}, candidate, network=b"local")
            manifest = json.loads(next(call.kwargs["stdin"] for call in kubectl.call_args_list if "apply" in call.args))
            pod = manifest["spec"]["template"]["spec"]
            publisher = next(item["configMap"] for item in pod["volumes"] if item["name"] == "agent-publisher")
            self.assertEqual(publisher["name"], "borealis-agent-publisher")
            self.assertTrue(publisher["optional"])
            self.assertTrue(next(m["readOnly"] for m in pod["containers"][0]["volumeMounts"] if m["name"] == "agent-publisher"))
            public = next(item["secret"] for item in pod["volumes"] if item["name"] == "local-edge-public")
            self.assertEqual(public["secretName"], "borealis-local-edge-serving")
            self.assertEqual({row["key"] for row in public["items"]}, {"ca.crt", "tls.crt"})
            volume = next(item for item in pod["volumes"] if item["name"] == "aegis-mtls")
            self.assertEqual(volume["projected"]["defaultMode"], 0o440)
            sources = volume["projected"]["sources"]
            self.assertEqual(sources[0]["secret"]["items"], [{"key": "tls.crt", "path": "tls.crt"}, {"key": "tls.key", "path": "tls.key"}])
            self.assertEqual(sources[1], {"configMap": {"name": "borealis-aegis-trust", "items": [{"key": "ca-bundle.crt", "path": "trust-bundle.pem"}]}})
            container = pod["containers"][0]
            mount = next(item for item in container["volumeMounts"] if item["name"] == "aegis-mtls")
            self.assertTrue(mount["readOnly"])
            self.assertNotIn("subPath", mount)
            environment = {item["name"]: item.get("value") for item in container["env"]}
            self.assertEqual(environment["BOREALIS_AEGIS_CLUSTER_TLS_CA"], "/var/run/secrets/borealis-aegis-mtls/trust-bundle.pem")

    def test_scheduler_keeps_aegis_without_artifacts_only_after_promotion(self) -> None:
        images = {"job-scheduler": "borealis/job-scheduler@sha256:" + "b" * 64,
                  "site-worker": "borealis-engine/site-worker@sha256:" + "c" * 64}
        source = {"metadata": {}, "spec": {"template": {"spec": {"containers": [{"name": "job-scheduler", "startupProbe": {"periodSeconds": 2, "failureThreshold": 30}, "livenessProbe": {"initialDelaySeconds": 0}}]}}}}
        # Also render from a previously active clone to check stale projections.
        for candidate in (False, True, False):
            with mock.patch.object(MODULE, "load_json", return_value=source), mock.patch.object(MODULE, "kubectl", return_value="") as kubectl:
                MODULE.reconcile_one("job-scheduler", "job-scheduler", "engine-2", "a" * 40, images, candidate, network=b"local")
            source = json.loads(next(call.kwargs["stdin"] for call in kubectl.call_args_list if "apply" in call.args))
            template = source["spec"]["template"]
            for resource in (source, template):
                self.assertEqual(resource["metadata"]["labels"].get("borealis.io/aegis-peer"), None if candidate else "true")
            pod = template["spec"]
            self.assertFalse(any("persistentVolumeClaim" in v for v in pod["volumes"]))
            container = pod["containers"][0]
            self.assertEqual(sum(v["name"] == "aegis-mtls" for v in pod["volumes"]), int(not candidate))
            self.assertEqual([m["readOnly"] for m in container["volumeMounts"] if m["name"] == "aegis-mtls"], [] if candidate else [True])
            env = {entry["name"]: entry.get("value") for entry in container["env"]}
            self.assertEqual(env.get("BOREALIS_AEGIS_CLUSTER_FANOUT_ENABLED"), None if candidate else "1")
            self.assertEqual([p["containerPort"] for p in container["ports"] if p["name"] == "aegis-mtls"], [] if candidate else [9444])

    def test_cluster_workload_probe_guards_exceed_startup_budget(self) -> None:
        for base, delay in MODULE.PROBE_GUARD_DELAYS.items():
            annotations: dict[str, str] = {}
            containers = [
                {
                    "startupProbe": {"periodSeconds": 2, "failureThreshold": 30, "timeoutSeconds": 1},
                    "livenessProbe": {"initialDelaySeconds": 0},
                }
            ]
            MODULE.enforce_startup_liveness_guard(base, annotations, containers)
            self.assertEqual(containers[0]["livenessProbe"]["initialDelaySeconds"], delay)
            self.assertEqual(annotations["borealis.io/liveness-startup-guard"], str(delay))
            self.assertGreater(delay, 61)

    def test_cluster_workloads_mount_shared_wireguard_keys(self) -> None:
        for base in ("api-backend", "wireguard-tunnel"):
            pod_spec = {"volumes": [{"name": "wireguard-secrets", "hostPath": {"path": "/host"}}]}
            container = {"volumeMounts": [{"name": "wireguard-secrets", "mountPath": "/old"}]}
            MODULE.mount_shared_wireguard_keys(base, pod_spec, container)
            volume_name = "wireguard-secrets" if base == "api-backend" else "wireguard-server-keys"
            volume = next(item for item in pod_spec["volumes"] if item["name"] == volume_name)
            mount = next(item for item in container["volumeMounts"] if item["name"] == volume_name)
            self.assertEqual(volume["secret"]["secretName"], "borealis-wireguard-server-keys")
            self.assertEqual(mount["mountPath"], "/opt/Borealis/Engine/Services/wireguard-tunnel/secrets")
            self.assertTrue(mount["readOnly"])

    def test_cluster_virtual_ip_environment_replaces_stale_value(self) -> None:
        container = {"env": [{"name": "BOREALIS_CLUSTER_EDGE_VIP", "value": "192.0.2.2"}]}
        MODULE.set_container_environment(container, "BOREALIS_CLUSTER_EDGE_VIP", "192.168.3.248")
        self.assertEqual(container["env"], [{"name": "BOREALIS_CLUSTER_EDGE_VIP", "value": "192.168.3.248"}])

    def test_cluster_virtual_ip_reads_canonical_crd_field(self) -> None:
        with mock.patch.object(MODULE, "load_json", return_value={"spec": {"clusterVIP": "192.168.3.248"}}):
            self.assertEqual(MODULE.cluster_virtual_ip(), "192.168.3.248")
        for payload in ({"spec": {"clusterVIP": "8.8.8.8"}}, {"spec": {"clusterVIP": "2001:db8::1"}}, {}):
            with self.subTest(payload=payload), mock.patch.object(MODULE, "load_json", return_value=payload):
                with self.assertRaises(RuntimeError):
                    MODULE.cluster_virtual_ip()

    def test_api_candidate_joins_only_aegis_peer_routing(self) -> None:
        metadata = MODULE.clean_metadata({}, "api-backend-candidate-engine-2", "engine-2", "a" * 40, "api-backend", True)
        self.assertEqual(metadata["labels"]["borealis.io/aegis-peer"], "true")
        self.assertEqual(metadata["labels"]["borealis.io/traffic-state"], "candidate")
        self.assertEqual(metadata["labels"]["app.kubernetes.io/name"], "api-backend-candidate")

    def test_controller_candidate_pins_its_action_job_image(self) -> None:
        source = {
            "metadata": {"labels": {"app.kubernetes.io/name": "borealis-cluster-controller"}},
            "spec": {
                "replicas": 1,
                "selector": {"matchLabels": {"app.kubernetes.io/name": "borealis-cluster-controller"}},
                "template": {
                    "metadata": {"labels": {"app.kubernetes.io/name": "borealis-cluster-controller"}},
                    "spec": {
                        "containers": [
                            {
                                "name": "controller",
                                "startupProbe": {"periodSeconds": 2, "failureThreshold": 30},
                                "livenessProbe": {"initialDelaySeconds": 0},
                            }
                        ]
                    },
                },
            },
        }
        calls: list[tuple[tuple[str, ...], str | None]] = []

        def fake_kubectl(*args: str, stdin: str | None = None) -> str:
            calls.append((args, stdin))
            return ""

        image = "borealis-engine/api-backend:sha-" + "b" * 12
        for previous, expected in (("500m", "1500m"), ("2", "2")):
            with self.subTest(cpu=previous):
                calls.clear()
                source["spec"]["template"]["spec"]["containers"][0]["resources"] = {
                    "requests": {"cpu": "50m"}, "limits": {"cpu": previous, "memory": "256Mi"},
                }
                with mock.patch.object(MODULE, "load_json", return_value=source), mock.patch.object(
                    MODULE, "kubectl", side_effect=fake_kubectl
                ):
                    MODULE.reconcile_one(
                        "borealis-cluster-controller", "api-backend", "engine-02", "a" * 40, {"api-backend": image}, True
                    )
                manifest = json.loads(next(stdin for args, stdin in calls if args[:2] == ("apply", "--server-side")))
                controller = manifest["spec"]["template"]["spec"]["containers"][0]
                self.assertEqual(controller["resources"], {"requests": {"cpu": "50m"}, "limits": {"cpu": expected, "memory": "256Mi"}})
                environment = {item["name"]: item.get("value") for item in controller["env"]}
                self.assertEqual(environment["BOREALIS_CLUSTER_SCRATCH_DIR"], "/var/tmp/borealis-cluster")
                self.assertEqual(environment["BOREALIS_CLUSTER_ACTION_IMAGE"], image)
                self.assertEqual(environment["BOREALIS_CLUSTER_CONTROLLER_ELIGIBLE"], "false")

    def test_agent_redeploy_keeps_drained_members_and_skips_only_proven_retirements(self):
        def scheduler(node, replicas):
            labels = {"app.kubernetes.io/name": "job-scheduler", "app.kubernetes.io/managed-by": "Engine.sh",
                      "borealis.io/node-workload": "true", MODULE.CANDIDATE_LABEL: "false",
                      "borealis.io/engine-node": node}
            return {"metadata": {"name": MODULE.deployment_name("job-scheduler", node),
                                 "labels": labels, "generation": 3},
                    "status": {"observedGeneration": 3, "replicas": replicas}, "spec": {"replicas": replicas}}

        def member(node):
            return {"metadata": {"name": node}, "status": {"conditions": [{"type": "Ready", "status": "True"}]}}

        def discover(retired, pods=(), cohort=("one",), active=1):
            deployments = [scheduler(n, int(n == "one")) for n in cohort] + [retired]
            cluster = json.dumps({"spec": {"activeSize": active, "desiredSize": active}})
            with mock.patch.object(MODULE, "kubectl", return_value=cluster), \
                    mock.patch.object(MODULE, "worker_engine_nodes", return_value=list(map(member, cohort))), \
                    mock.patch.object(MODULE, "worker_roles", side_effect={"deployments": deployments, "pods": list(pods)}.__getitem__):
                return MODULE.agent_redeploy_schedulers()

        retired = scheduler("old", 0)
        self.assertEqual(discover(retired), ["job-scheduler-one"])
        self.assertEqual(discover(retired, cohort=("one", "two", "three"), active=3),
                         ["job-scheduler-one", "job-scheduler-three", "job-scheduler-two"])
        with self.assertRaises(MODULE.WorkerRolloutPending):
            discover(retired, active=3)
        for key, value in [("observedGeneration", 2), ("terminatingReplicas", 1), ("replicas", 1)]:
            with self.subTest(key=key), self.assertRaises(MODULE.WorkerRolloutPending):
                stale = copy.deepcopy(retired)
                stale["status"][key] = value
                discover(stale)
        foreign = copy.deepcopy(retired)
        foreign["metadata"]["labels"]["app.kubernetes.io/managed-by"] = "external"
        with self.assertRaises(MODULE.WorkerRolloutPending):
            discover(foreign)
        for node in ("old", "one"):
            with self.subTest(node=node), self.assertRaises(MODULE.WorkerRolloutPending):
                pod = scheduler("old", 1)
                pod["spec"]["nodeName"] = node
                pod["metadata"]["deletionTimestamp"] = "still terminating"
                discover(retired, pods=[pod])

    @staticmethod
    def stopped_role(base, phase="Succeeded"):
        return {
            "metadata": {"name": base + "-old", "uid": base + "-uid",
                         "labels": {"app.kubernetes.io/name": base}},
            "spec": {"nodeName": "a", "containers": [{"name": base}]},
            "status": {"phase": phase, "containerStatuses": [
                {"name": base, "ready": False, "state": {"terminated": {
                    "exitCode": 0 if phase == "Succeeded" else 1, "finishedAt": "2026-12-29T05:07:03Z"}}}]},
        }

    def test_role_inventory_keeps_uncertain_predecessors_and_never_counts_history_as_live(self):
        for base in MODULE.SITE_WORKER_IMAGE_ENV:
            with self.subTest(base=base):
                old = self.stopped_role(base)
                uncertain = [self.stopped_role(base, phase) for phase in ("Running", "Pending", "Unknown")]
                for field in ("terminating", "missing status", "waiting", "sidecar"):
                    pod = copy.deepcopy(old)
                    if field == "terminating":
                        pod["metadata"]["deletionTimestamp"] = "now"
                    elif field == "missing status":
                        pod["status"].pop("containerStatuses")
                    elif field == "waiting":
                        pod["status"]["containerStatuses"][0]["state"] = {"waiting": {}}
                    else:
                        pod["spec"]["initContainers"] = [{"name": "sidecar", "restartPolicy": "Always"}]
                    uncertain.append(pod)
                with mock.patch.object(MODULE, "kubectl", return_value=json.dumps({
                        "items": [old, *uncertain, self.stopped_role(base, "Failed")]})) as get:
                    self.assertEqual(MODULE.worker_roles("pods"), uncertain)
                    get.assert_called_once()
                with mock.patch.object(MODULE, "kubectl", return_value=json.dumps({"items": [old]})):
                    self.assertEqual(MODULE.worker_roles("pods"), [])

    def test_worker_image_handoff_waits_for_every_original_member(self):
        revision = "a" * 40
        legacy = "borealis-engine/site-worker:sha-" + "b" * 12
        target = "docker.io/borealis-engine/site-worker@sha256:" + "c" * 64
        images = {"site-worker": target, **{
            service: "borealis-engine/" + service + "@sha256:" + "a" * 64
            for service in ("job-scheduler", "borealis-operator")}}
        self.assertEqual(MODULE.worker_image_policy("job-scheduler", images, legacy), legacy)
        self.assertEqual(MODULE.worker_image_policy("borealis-operator", images, legacy), f"{legacy},{target}")
        for mode in ("ready", "restart history", "old member", "absent member", "old terminating pod", "missing image",
                     "unready operator", "interrupted handoff", "generic still eligible",
                     "removed", "removed and survivor drained", "removed stale", "removed active", "removed terminating", "removed pod", "removed foreign"):
            with self.subTest(mode=mode):
                resume = mode == "removed and survivor drained"
                old = "docker.io/borealis-engine/site-worker@sha256:" + "b" * 64 if resume else legacy
                deployments, pods, nodes, patched = [], [], [], []
                for base in MODULE.SITE_WORKER_IMAGE_ENV:
                    env = MODULE.SITE_WORKER_IMAGE_ENV[base]
                    for n in ("", "a", "b", "c"):
                        name = MODULE.deployment_name(base, n) if n else base
                        labels = {"app.kubernetes.io/name": base, "borealis.io/engine-node": n,
                                  MODULE.CANDIDATE_LABEL: "false"}
                        meta = {"name": name, "labels": labels, "resourceVersion": "42",
                                "annotations": {"borealis.io/revision": revision}}
                        desired = MODULE.worker_image_policy(base, images, old)
                        if mode == "interrupted handoff" and n == "a" and base == "job-scheduler":
                            desired = target
                        container = {"name": base, "image": images[base], "env": [{"name": env, "value": desired}]}
                        if base == "job-scheduler" and not (mode == "missing image" and n == "c"):
                            container["env"].append({"name": "BOREALIS_STAGED_SITE_WORKER_IMAGE", "value": target})
                        spec = {"containers": [container], "nodeName": n}
                        deployments.append({"metadata": meta, "spec": {
                            "replicas": int(bool(n) or mode == "generic still eligible"),
                            "template": {"spec": spec}}})
                        if not n:
                            continue
                        status = {"containerStatuses": [{"name": base, "imageID": images[base], "ready": True}]}
                        pods.append({"metadata": meta, "status": status, "spec": spec})
                        if n == "c" and base == "borealis-operator":
                            if mode == "unready operator":
                                status["containerStatuses"][0]["ready"] = False
                            if mode == "old member":
                                meta["annotations"]["borealis.io/revision"] = "d" * 40
                        if base == "job-scheduler":
                            nodes.append({"metadata": {"name": n}, "status": {
                                "conditions": [{"type": "Ready", "status": "True"}],
                                "images": [{"names": [target]}]}})
                if mode.startswith("removed"):
                    nodes = nodes[:1]
                    pods = [p for p in pods if p["spec"]["nodeName"] == "a"]
                    for obj in deployments:
                        meta = obj["metadata"]
                        if meta["labels"]["borealis.io/engine-node"] not in ("b", "c"):
                            continue
                        meta["labels"].update({"borealis.io/node-workload": "true", "app.kubernetes.io/managed-by": "Engine.sh"})
                        meta["generation"] = 3
                        meta["annotations"]["borealis.io/revision"] = "d" * 40
                        obj["spec"]["replicas"] = int(mode == "removed active")
                        obj["status"] = {"observedGeneration": 2 if mode == "removed stale" else 3,
                                         "terminatingReplicas": int(mode == "removed terminating")}
                        # A retired template may reference a release older than
                        # the incumbent. It cannot choose the next worker image.
                        obj["spec"]["template"]["spec"]["containers"][0]["env"][0]["value"] = (
                            "docker.io/borealis-engine/site-worker@sha256:" + "e" * 64)
                        if mode == "removed foreign":
                            meta["name"] += "-other"
                        if mode == "removed pod":
                            pods.append({"metadata": meta, "spec": obj["spec"]["template"]["spec"], "status": {}})
                if mode == "restart history":
                    # Retained standalone Pods must not choose the incumbent, block the
                    # member census or outlive the second, post-rollout scheduler read.
                    pods.insert(0, self.stopped_role("borealis-operator"))
                    pods.append(self.stopped_role("job-scheduler"))
                if mode == "absent member":
                    nodes.pop()
                if mode == "old terminating pod":
                    pods.append({**pods[0], "metadata": {**pods[0]["metadata"], "deletionTimestamp": "now"}})

                def kube(*args):
                    if "patch" in args:
                        self.assertEqual(json.loads(args[-1])["metadata"]["resourceVersion"], "42")
                        patched.append(args[3])
                        resource = args[3].removeprefix("deployment/")
                        changed = next(x for x in deployments if x["metadata"]["name"] == resource)
                        changed["spec"]["template"]["spec"]["containers"][0]["env"][0]["value"] = target
                        return ""
                    if "rollout" in args:
                        self.assertEqual(args[4], patched[-1])
                        return ""
                    if "borealiscluster/borealis" in args:
                        return json.dumps({"spec": {"activeSize": 1 if mode.startswith("removed") else 3}})
                    values = nodes if "nodes" in args else pods if "pods" in args else deployments
                    return json.dumps({"items": values})

                with mock.patch.object(MODULE, "kubectl", side_effect=kube) as calls:
                    if mode == "restart history":
                        self.assertEqual(MODULE.current_worker_images(revision, images, False), (old, old))
                    if mode in ("removed", "removed and survivor drained"):
                        if resume:
                            # A single-member update drains the surviving scheduler.
                            scheduler = next(d for d in deployments if d["metadata"]["name"] == "job-scheduler-a")
                            scheduler["metadata"]["labels"]["app.kubernetes.io/managed-by"] = "Engine.sh"
                            scheduler["metadata"]["generation"] = 8
                            scheduler["spec"]["replicas"] = 0
                            scheduler["status"] = {"observedGeneration": 8}
                            scheduler_pod = next(p for p in pods if p["metadata"]["labels"]["app.kubernetes.io/name"] == "job-scheduler")
                            pods.remove(scheduler_pod)
                        for obj in deployments + pods:
                            if obj["metadata"]["labels"].get("borealis.io/engine-node") == "a":
                                obj["metadata"]["labels"]["borealis.io/node-workload"] = "true"
                        self.assertEqual(MODULE.current_worker_images(revision, images, False), (old, old))
                        self.assertEqual(sum("nodes" in c.args for c in calls.call_args_list), 1)
                    if mode.startswith("removed ") or mode in ("absent member", "old terminating pod", "missing image", "unready operator", "generic still eligible"):
                        with self.assertRaises(MODULE.WorkerRolloutPending):
                            MODULE.advance_worker_image(revision, images, old)
                    else:
                        MODULE.advance_worker_image(revision, images, old)
                    if resume:
                        self.assertEqual(patched, [])
                        scheduler["spec"]["replicas"] = 1
                        scheduler["metadata"]["generation"] += 1
                        with self.assertRaisesRegex(MODULE.WorkerRolloutPending, "Pods are incomplete"):
                            MODULE.advance_worker_image(revision, images, old)
                        self.assertEqual(patched, [])

                        # Updating a Deployment cannot change the running Pod's
                        # policy. Keep both images authorized until it turns over.
                        incumbent_pod = copy.deepcopy(scheduler_pod)
                        pods.append(incumbent_pod)
                        with self.assertRaisesRegex(MODULE.WorkerRolloutPending, "incumbent schedulers"):
                            MODULE.advance_worker_image(revision, images, old)
                        self.assertEqual(patched, ["deployment/job-scheduler-a", "deployment/job-scheduler"])
                        self.assertEqual(MODULE.current_worker_images(revision, images, False), (old, old))
                        pods.remove(incumbent_pod)
                        replacement_pod = copy.deepcopy(incumbent_pod)
                        replacement_pod["spec"] = copy.deepcopy(scheduler["spec"]["template"]["spec"])
                        pods.append(replacement_pod)
                        MODULE.advance_worker_image(revision, images, old)
                expected = [f"deployment/{base}{suffix}" for base in ("job-scheduler", "borealis-operator")
                            for suffix in ("-a", "-b", "-c", "")]
                if mode == "removed" or resume:
                    expected = [x for x in expected if not x.endswith(("-b", "-c"))]
                self.assertEqual(patched, expected if mode in ("ready", "restart history", "removed") or resume else
                                 expected[1:] if mode == "interrupted handoff" else [])

    def test_only_recognized_legacy_image_gets_the_original_worker_mount(self):
        image = "borealis-engine/site-worker:sha-" + "a" * 12
        labels = {"io.borealis.service": "site-worker"}
        report = {"status": {"repoTags": ["docker.io/" + image]},
                  "info": {"imageSpec": {"config": {"Labels": labels}}}}
        with mock.patch.object(MODULE.subprocess, "run", side_effect=lambda *args, **kw: mock.Mock(stdout=json.dumps(report))):
            self.assertEqual(MODULE.legacy_worker_login_image(image), image)
            labels["io.borealis.worker-auth"] = "derived-token-v1"
            self.assertEqual(MODULE.legacy_worker_login_image(image), "")
            labels["io.borealis.worker-auth"] = "unknown"
            with self.assertRaises(RuntimeError):
                MODULE.legacy_worker_login_image(image)
            del labels["io.borealis.worker-auth"]
            labels["io.borealis.service"] = "api-backend"
            with self.assertRaises(RuntimeError):
                MODULE.legacy_worker_login_image(image)
            labels["io.borealis.service"] = "site-worker"
            report["status"]["repoTags"] = []
            with self.assertRaises(RuntimeError):
                MODULE.legacy_worker_login_image(image)

    def test_retirement_compares_pinned_filesystems_and_runtime_config(self):
        old, new = ["docker.io/borealis-engine/site-worker@sha256:" + ch * 64 for ch in "ab"]
        def inspect(ref, revision):
            return {"status": {"repoDigests": [ref]}, "info": {"imageSpec": {
                "os": "linux", "architecture": "amd64", "history": [{"created_by": revision}],
                "created": revision, "rootfs": {"type": "layers", "diff_ids": ["sha256:" + "c" * 64]},
                "config": {"Entrypoint": ["/worker"], "Labels": {"io.borealis.service": "site-worker",
                           "org.opencontainers.image.revision": revision}}
            }}}
        for change in ("none", "layer", "entrypoint", "auth", "digest", "absent"):
            with self.subTest(change=change):
                earlier, later = inspect(old, "1" * 40), inspect(new, "2" * 40)
                spec = earlier["info"]["imageSpec"]
                if change == "layer":
                    spec["rootfs"]["diff_ids"] = ["sha256:" + "d" * 64]
                elif change == "entrypoint":
                    spec["config"]["Entrypoint"] = ["/legacy"]
                elif change == "auth":
                    spec["config"]["Labels"]["io.borealis.worker-auth"] = "legacy"
                elif change == "digest":
                    earlier["status"]["repoDigests"] = [new]
                elif change == "absent":
                    del spec["rootfs"]
                responses = [subprocess.CompletedProcess([], 0, json.dumps(obj)) for obj in (earlier, later)]
                with mock.patch.object(MODULE.subprocess, "run", side_effect=responses):
                    self.assertEqual(MODULE.equivalent_worker_for_retirement(old, new), old if change == "none" else "")

    def test_worker_image_checks_containerd_even_when_kubelet_truncates_its_image_list(self):
        digest = "sha256:" + "a" * 64
        repo = "docker.io/borealis-engine/site-worker"
        ref = repo + "@" + digest
        for reported, ok in ((digest, True), ("sha256:" + "c" * 64, False), ("", False)):
            with mock.patch.object(MODULE.subprocess, "run", return_value=mock.Mock(stdout=f"{ref} manifest {reported}")):
                if ok:
                    MODULE.local_image_digest(ref)
                else:
                    with self.assertRaises(RuntimeError):
                        MODULE.local_image_digest(ref)

    def test_removed_replica_grants_precede_controller_upgrade_only(self):
        manifest = str(MODULE_PATH.with_name("removed-replica.yaml"))
        apply = mock.call("apply", "--server-side", "--field-manager=borealis-engine", "-f", manifest)
        argv = ["reconcile", "--node", "engine-01", "--revision", "a" * 40,
                "--image-manifest", "manifest", "--service", "api-backend"]
        for flags, required in [(["--promote-candidate"], True), (["--candidate"], False),
                                (["--promote-candidate", "--admission"], False)]:
            with self.subTest(flags=flags), mock.patch.object(MODULE.sys, "argv", argv + flags), \
                    mock.patch.object(MODULE, "load_images", return_value={}), \
                    mock.patch.object(MODULE, "ensure_aegis_trust_bundle"), \
                    mock.patch.object(MODULE, "kubectl") as kube, \
                    mock.patch.object(MODULE, "edge_network_mode", side_effect=RuntimeError("before workload changes")):
                with self.assertRaisesRegex(RuntimeError, "before workload changes"):
                    MODULE.main()
                self.assertEqual(kube.call_args_list.count(apply), int(required))
        self.assertIn('/removed-replica.yaml"', (REPO_ROOT / "Engine.sh").read_text())

    def test_worker_release_replays_the_normal_promotion_after_candidate_cleanup(self):
        revision = "a" * 40
        target = "docker.io/borealis-engine/site-worker@sha256:" + "e" * 64
        old = "borealis-engine/site-worker:sha-" + "a" * 12
        node = "engine-01"
        roles = list(MODULE.SITE_WORKER_IMAGE_ENV)
        images = {role: "docker.io/borealis-engine/" + role + "@sha256:" + "c" * 64 for role in roles}
        images["site-worker"] = target
        deployments, pods = {}, []
        for base in roles:
            labels = {"app.kubernetes.io/name": base, "borealis.io/engine-node": node,
                      "borealis.io/node-workload": "true", MODULE.CANDIDATE_LABEL: "false", MODULE.TRAFFIC_LABEL: "active"}
            name = MODULE.deployment_name(base, node)
            meta = {"name": name, "labels": labels, "annotations": {"borealis.io/revision": revision}}
            env = MODULE.SITE_WORKER_IMAGE_ENV[base]
            spec = {"nodeName": node, "containers": [{"name": base, "image": images[base],
                    "env": [{"name": env, "value": MODULE.worker_image_policy(base, images, old)}]}]}
            deployments["deployment/" + name] = {"metadata": meta, "spec": {
                "replicas": 1, "template": {"metadata": {"labels": labels, "annotations": dict(meta["annotations"])}, "spec": spec}}}
            meta["uid"] = "member-" + base
            meta["annotations"][MODULE.PROMOTED_TEMPLATE] = MODULE.promoted_template_hash(deployments["deployment/" + name], base)
            pods.append({"metadata": meta, "spec": spec, "status": {"phase": "Running",
                         "conditions": [{"type": "Ready", "status": "True"}], "containerStatuses": [
                             {"name": base, "imageID": images[base], "ready": True, "state": {"running": {}}}]}})
        calls = []
        def kubectl(*args):
            calls.append(args)
            if "pods" in args:
                return json.dumps({"items": pods})
            if "deployments" in args:
                return json.dumps({"items": list(deployments.values())})
            if "get" in args and args[3] in {"deployment/" + r for r in roles}:
                role = args[3].split("/")[1]
                return patched_generic_deployment(role, deployments["deployment/" + MODULE.deployment_name(role, node)]["spec"]["template"]["spec"]["containers"][0]["image"], revision)
            return ""
        argv = ["reconcile", "--node", node, "--revision", revision, "--promote-candidate",
                "--image-manifest", "manifest", "--service", roles[0], "--service", roles[1]]
        with mock.patch.object(MODULE, "legacy_worker_login_image", side_effect=lambda image: image), mock.patch.object(MODULE, "local_image_digest"), mock.patch.object(MODULE.sys, "argv", argv), mock.patch.object(MODULE, "load_images", return_value=images), \
                mock.patch.object(MODULE, "load_json", side_effect=deployments.get), \
                mock.patch.object(MODULE, "kubectl", side_effect=kubectl), \
                mock.patch.object(MODULE, "advance_worker_image", side_effect=[MODULE.WorkerRolloutPending("terminating"), None]) as advance, \
                mock.patch.object(MODULE.time, "sleep") as sleep:
            self.assertEqual(MODULE.main(), 0)
            self.assertEqual(advance.call_args_list, [mock.call(revision, images, old)] * 2)
            sleep.assert_called_once()
            binding = ("apply", "--server-side", "--field-manager=borealis-engine", "-f",
                       str(MODULE_PATH.with_name("worker-identity-review.yaml")))
            self.assertEqual(calls[0], binding)
            self.assertFalse(any("apply" in c or "scale" in c or "delete" in c for c in calls[1:]))
            # Replay may change only the worker image selection, never role eligibility.
            env = pods[0]["spec"]["containers"][0]["env"]
            env.append({"name": "BOREALIS_SCHEDULER_LEADERSHIP_ELIGIBLE", "value": "true"})
            with self.assertRaisesRegex(RuntimeError, "changed verified promotion"):
                MODULE.main()
            env.pop()
            role = roles[0]
            digest_ref = images[role]
            for repository in (f"borealis-engine/{role}", f"docker.io/borealis-engine/{role}"):
                images[role] = repository + ":sha-" + revision[:12]
                with mock.patch.object(MODULE, "local_image_digest", return_value=digest_ref.split("@")[1]):
                    self.assertEqual(MODULE.promote_one(role, node, revision, images, incumbent=old),
                                     MODULE.deployment_name(role, node))
            images[role] = digest_ref
            pods[0]["status"]["containerStatuses"][0]["imageID"] = images[roles[0]][:-1] + "b"
            with self.assertRaisesRegex(RuntimeError, "pinned image"):
                MODULE.main()

    def test_admission_preserves_verified_source_selection_on_joining_host(self):
        revision = "a" * 40
        old = "borealis-engine/site-worker:sha-" + "b" * 12
        target = "docker.io/borealis-engine/site-worker@sha256:" + "c" * 64
        roles = list(MODULE.SITE_WORKER_IMAGE_ENV)
        argv = ["reconcile", "--node", "engine-02", "--revision", revision, "--admission",
                "--candidate", "--image-manifest", "manifest", "--service", roles[0], "--service", roles[1]]
        for missing in (False, True):
            with self.subTest(missing=missing), mock.patch.object(MODULE, "legacy_worker_login_image", return_value=old), mock.patch.object(MODULE.sys, "argv", argv), \
                    mock.patch.object(MODULE, "load_images", return_value={"site-worker": target}), \
                    mock.patch.object(MODULE, "current_worker_images", return_value=(old, old)), \
                    mock.patch.object(MODULE, "local_image_digest", side_effect=[None, RuntimeError("missing")] if missing else [None, None]) as inspect, \
                    mock.patch.object(MODULE, "reconcile_one") as render, \
                    mock.patch.object(MODULE, "finish_worker_rollout") as finish:
                render.side_effect = lambda base, *args, **kwargs: base
                if missing:
                    with self.assertRaisesRegex(RuntimeError, "missing"):
                        MODULE.main()
                    render.assert_not_called()
                else:
                    self.assertEqual(MODULE.main(), 0)
                    self.assertEqual(render.call_count, len(roles))
                    for call in render.call_args_list:
                        self.assertEqual(call.args[4]["site-worker"], old)
                        self.assertEqual(call.kwargs["incumbent"], old)
                        self.assertEqual(call.kwargs["legacy_login_image"], old)
                self.assertEqual(inspect.call_args_list, [mock.call(target), mock.call(old)])
                finish.assert_not_called()

    def test_controller_node_reapply_does_not_copy_bootstrap_owner_or_count(self):
        import yaml

        base = "borealis-cluster-controller"
        node = "engine-01"
        generic = next(doc for doc in yaml.safe_load_all(
            MODULE_PATH.with_name("controller.yaml").read_text()) if doc["kind"] == "Deployment")
        generic["metadata"].update(uid="bootstrap", resourceVersion="17", generation=4,
                                   managedFields=[{"manager": "borealis-engine"}])
        name = MODULE.deployment_name(base, node)
        objects = {"deployment/" + base: generic}
        actions = []

        def kubectl(*args, stdin=None):
            if args[0] == "apply":
                self.assertIn("--field-manager=borealis-node-workloads", args)
                doc = json.loads(stdin)
                meta = doc["metadata"]
                self.assertEqual(meta["name"], name)
                self.assertFalse({"uid", "generation", "managedFields", "resourceVersion"} & meta.keys())
                self.assertEqual(meta["labels"]["borealis.io/engine-node"], node)
                self.assertEqual(doc["spec"]["replicas"], 1)
                actions.append(("apply", doc["spec"]))
                meta.update(uid="node-controller", resourceVersion="99", generation=1)
                objects["deployment/" + name] = doc
            else:
                self.assertIn("rollout", args)
                self.assertIn("deployment/" + name, args)
                actions.append(("ready", name))

        with mock.patch.object(MODULE, "load_json", side_effect=objects.get), mock.patch.object(
                MODULE, "kubectl", side_effect=kubectl), mock.patch.object(
                MODULE, "development_catalog_enabled", return_value=False):
            for replicas in (2, 0):
                generic["spec"]["replicas"] = replicas
                self.assertEqual(MODULE.reconcile_one(base, "api-backend", node, "a" * 40,
                    {"api-backend": "borealis/api-backend@sha256:" + "b" * 64}, False), name)
                self.assertEqual(generic["spec"]["replicas"], replicas)
        self.assertEqual([step for step, _ in actions], ["apply", "ready"] * 2)
        self.assertEqual(actions[0][1], actions[2][1])

    def test_conversion_uses_staged_worker_after_stopping_generic_roles(self):
        revision = "a" * 40
        images = {"site-worker": "borealis-engine/site-worker:sha-" + "b" * 12}
        old = "borealis-engine/site-worker:sha-" + "c" * 12
        roles = list(MODULE.SITE_WORKER_IMAGE_ENV)
        calls = []
        def kubectl(*args):
            calls.append(args)
            if "deployments" in args:
                return json.dumps({"items": [{"metadata": {"name": "job-scheduler", "labels": {
                    "app.kubernetes.io/name": "job-scheduler"}}, "spec": {"replicas": 1, "template": {"spec": {
                        "containers": [{"name": "job-scheduler", "env": [{"name": "BOREALIS_SITE_WORKER_IMAGE", "value": old}]}]}}}}]})
            if "pods" in args:
                return json.dumps({"items": []})
            if "borealiscluster/borealis" in args:
                return json.dumps({"spec": {"activeSize": 1}})
            return json.dumps({"spec": {"replicas": 1}})
        def reconcile(base, service, node, rev, selected, candidate, *, network, incumbent, previous, legacy_login_image, withdrawn_uid=None):
            self.assertEqual(legacy_login_image, "")
            self.assertEqual(previous, old)
            self.assertEqual(incumbent, images["site-worker"])
            self.assertEqual(guard.wait_stopped.call_count, 2)
            return base
        argv = ["reconcile", "--node", "engine-01", "--revision", revision, "--initialize",
                "--image-manifest", "manifest", "--service", roles[0], "--service", roles[1]]
        guard = mock.Mock()
        guard.items.return_value = [{"metadata": {"name": role}} for role in roles]
        guard.capture.return_value = {"replicas": 1}
        with mock.patch.object(MODULE, "guard", guard), mock.patch.object(MODULE, "legacy_worker_login_image", side_effect=lambda image: image), mock.patch.object(MODULE, "local_image_digest"), mock.patch.object(MODULE.sys, "argv", argv), mock.patch.object(MODULE, "load_images", return_value=images), \
                mock.patch.object(MODULE, "kubectl", side_effect=kubectl), \
                mock.patch.object(MODULE, "reconcile_one", side_effect=reconcile), \
                mock.patch.object(MODULE, "finish_worker_rollout") as finish:
            self.assertEqual(MODULE.main(), 0)
            finish.assert_called_once_with(revision, images, images["site-worker"])

    def test_initialization_recognizes_compensated_node_template_only(self):
        node = "engine-01"
        revision = "c" * 40
        roles = list(MODULE.SITE_WORKER_IMAGE_ENV)
        argv = ["reconcile", "--node", node, "--revision", revision, "--initialize",
                "--image-manifest", "manifest", "--service", roles[0], "--service", roles[1]]
        for role in roles:
            for case in ("withdrawn", "pending", "different revision", "different holder",
                         "stale generation", "active", "not observed", "terminating"):
                with self.subTest(role=role, case=case):
                    name = MODULE.deployment_name(role, node)
                    metadata = MODULE.clean_metadata({"labels": {"app.kubernetes.io/managed-by": "Engine.sh"}},
                                                     name, node, revision, role, False)
                    metadata.update(uid="original", generation=2, resourceVersion="33")
                    inactive = {"metadata": metadata, "spec": {"replicas": 0}, "status": {"observedGeneration": 2}}
                    if case == "different revision":
                        metadata["annotations"]["borealis.io/revision"] = "b" * 40
                    if case == "different holder":
                        metadata["labels"]["borealis.io/engine-node"] = "engine-02"
                    if case == "stale generation":
                        inactive["status"]["observedGeneration"] = 1
                    if case == "active":
                        inactive["spec"]["replicas"] = 1
                    if case == "not observed":
                        inactive["status"]["replicas"] = 1
                    if case == "terminating":
                        metadata["deletionTimestamp"] = "now"
                    inventory = [{"metadata": {"name": item}} for item in roles] + [inactive]
                    guard = mock.Mock()
                    guard.items.return_value = inventory
                    guard.capture.return_value = {"replicas": 1}
                    guard.executions.return_value = [self.stopped_role(role, "Pending")] if case == "pending" else []
                    with mock.patch.object(MODULE, "guard", guard), mock.patch.object(
                            MODULE.sys, "argv", argv), mock.patch.object(MODULE, "load_images", return_value={}), mock.patch.object(
                            MODULE, "local_image_digest"), mock.patch.object(MODULE, "staged_site_worker_image"), mock.patch.object(
                            MODULE, "current_worker_images", return_value=(None, None)), mock.patch.object(
                            MODULE, "reconcile_one", return_value=name) as create:
                        if case == "withdrawn":
                            self.assertEqual(MODULE.main(), 0)
                            self.assertEqual(create.call_count, 2)
                            self.assertEqual(guard.scale.call_count, 2)
                            guard.executions.assert_called_once()
                        else:
                            with self.assertRaisesRegex(RuntimeError, "ambiguous"):
                                MODULE.main()
                            guard.scale.assert_not_called()
                            create.assert_not_called()

    def test_initialization_compensates_even_first_uncertain_withdrawal(self):
        roles = list(MODULE.SITE_WORKER_IMAGE_ENV)
        argv = ["reconcile", "--node", "engine-01", "--revision", "a" * 40, "--initialize",
                "--image-manifest", "manifest", "--service", roles[0], "--service", roles[1]]
        for fail_at in ("first", "second", "restore", "conflicting-owner"):
            with self.subTest(fail_at=fail_at):
                guard = mock.Mock()
                guard.items.return_value = [{"metadata": {"name": role}} for role in roles]
                guard.capture.return_value = {"replicas": 1}
                if fail_at == "conflicting-owner":
                    guard.items.return_value.append({"metadata": {"name": MODULE.deployment_name(roles[0], "engine-01")}})
                guard.wait_stopped.side_effect = [RuntimeError("unknown"), None]
                if fail_at == "second":
                    guard.wait_stopped.side_effect = [None, RuntimeError("unknown"), None, None]
                if fail_at == "restore":
                    guard.verify_deployment.side_effect = RuntimeError("unavailable")
                expected = {"restore": "restoration incomplete", "conflicting-owner": "ambiguous"}.get(fail_at, "unknown")
                with mock.patch.object(MODULE, "guard", guard), mock.patch.object(
                        MODULE.sys, "argv", argv), mock.patch.object(MODULE, "load_images", return_value={}), mock.patch.object(
                        MODULE, "local_image_digest"), mock.patch.object(MODULE, "staged_site_worker_image"), mock.patch.object(
                        MODULE, "current_worker_images", return_value=(None, None)), mock.patch.object(
                        MODULE, "reconcile_one") as create, self.assertRaisesRegex(RuntimeError, expected):
                    MODULE.main()
                create.assert_not_called()
                count = {"second": 2, "conflicting-owner": 0}.get(fail_at, 1)
                self.assertEqual(guard.verify_deployment.call_count, count)
                self.assertEqual([c.args[2] for c in guard.scale.call_args_list], [0] * count + [1] * count)

    def test_site_worker_image_requires_the_immutable_worker_reference(self):
        for ref in ("", "borealis-engine/site-worker:latest", "docker.io/other/site-worker@sha256:" + "a" * 64,
                    "borealis-engine/api-backend:sha-" + "b" * 12, "borealis-engine/site-worker@sha256:bad"):
            with self.subTest(ref=ref), self.assertRaisesRegex(RuntimeError, "site-worker"):
                MODULE.staged_site_worker_image({"site-worker": ref})
        dev = "borealis-engine/site-worker:sha-" + "a" * 12
        self.assertEqual(MODULE.staged_site_worker_image({"site-worker": dev}), dev)

    def test_reconcile_refreshes_node_clone_from_generic_template(self) -> None:
        stale_image = "borealis-engine/site-worker:sha-" + "a" * 12
        template_image = "borealis-engine/site-worker:sha-" + "b" * 12
        current_image = "docker.io/borealis-engine/site-worker@sha256:" + "e" * 64

        def deployment(image: str) -> dict:
            return {
                "metadata": {"labels": {"app.kubernetes.io/name": "borealis-operator"}},
                "spec": {
                    "replicas": 1,
                    "selector": {"matchLabels": {"app.kubernetes.io/name": "borealis-operator"}},
                    "template": {
                        "metadata": {"labels": {"app.kubernetes.io/name": "borealis-operator"}},
                        "spec": {
                            "containers": [
                                {
                                    "name": "borealis-operator",
                                    "env": [
                                        {
                                            "name": "BOREALIS_OPERATOR_SITE_WORKER_IMAGE_ALLOWLIST",
                                            "value": image,
                                        }
                                    ],
                                    "startupProbe": {"periodSeconds": 2, "failureThreshold": 30},
                                    "livenessProbe": {"initialDelaySeconds": 0},
                                }
                            ]
                        },
                    },
                },
            }

        retained = None
        calls: list[tuple[tuple[str, ...], str | None]] = []

        def fake_load(resource: str) -> dict | None:
            if resource == "borealiscluster.engine.borealis.io/borealis":
                return {"spec": {"clusterVIP": "192.168.1.10"}}
            if resource == "deployment/borealis-operator-engine-01":
                active = deployment(stale_image)
                active["spec"]["selector"]["matchLabels"]["borealis.io/node-workload"] = "true"
                if retained is not None:
                    active["metadata"] = retained
                    active["spec"]["replicas"] = 0
                    active["status"] = {"observedGeneration": 2}
                return active
            if resource == "deployment/borealis-operator":
                return deployment(template_image)
            return None

        def fake_kubectl(*args: str, stdin: str | None = None) -> str:
            calls.append((args, stdin))
            return ""

        with mock.patch.object(MODULE, "load_json", side_effect=fake_load), mock.patch.object(
            MODULE, "kubectl", side_effect=fake_kubectl
        ):
            MODULE.reconcile_one(
                "borealis-operator",
                "borealis-operator",
                "engine-01",
                "c" * 40,
                {"borealis-operator": "borealis-engine/borealis-operator:sha-" + "d" * 12, "site-worker": current_image},
                False,
            )

            base, node, revision = "borealis-operator", "engine-01", "c" * 40
            retained = MODULE.clean_metadata({"labels": {"app.kubernetes.io/managed-by": "Engine.sh"}},
                                             MODULE.deployment_name(base, node), node, revision, base, False)
            retained.update(uid="owned", resourceVersion="314", generation=2)
            images = {base: "repo/engine:sha-" + "d" * 12, "site-worker": current_image}
            before = len(calls)
            with self.assertRaisesRegex(RuntimeError, "withdrawn deployment changed"):
                MODULE.reconcile_one(base, base, node, revision, images, False, withdrawn_uid="other")
            self.assertEqual(len(calls), before)
            MODULE.reconcile_one(base, base, node, revision, images, False, withdrawn_uid="owned")
            applied = next(stdin for args, stdin in calls[before:] if args[0] == "apply")
            self.assertEqual(json.loads(applied)["metadata"]["resourceVersion"], "314")

        manifest = json.loads(next(stdin for args, stdin in calls if args[:2] == ("apply", "--server-side")))
        apply_args = next(args for args, _stdin in calls if args[:2] == ("apply", "--server-side"))
        self.assertIn("--force-conflicts", apply_args)
        self.assertEqual(
            manifest["spec"]["selector"]["matchLabels"]["borealis.io/node-workload"],
            "true",
        )
        self.assertEqual(
            manifest["spec"]["template"]["metadata"]["labels"]["borealis.io/node-workload"],
            "true",
        )
        environment = {
            item["name"]: item.get("value")
            for item in manifest["spec"]["template"]["spec"]["containers"][0]["env"]
        }
        self.assertEqual(environment["BOREALIS_OPERATOR_SITE_WORKER_IMAGE_ALLOWLIST"], current_image)
        self.assertEqual(environment["BOREALIS_CLUSTER_EDGE_VIP"], "192.168.1.10")

    def test_webui_candidate_drops_hmr_development_runtime_state(self) -> None:
        development_volumes = [
            {"name": name, "hostPath": {"path": f"/runtime/{name}"}}
            for name in sorted(MODULE.WEBUI_DEVELOPMENT_VOLUME_NAMES)
        ]
        source = {
            "metadata": {"labels": {"app.kubernetes.io/name": "webui-frontend"}},
            "spec": {
                "replicas": 0,
                "selector": {"matchLabels": {"app.kubernetes.io/name": "webui-frontend"}},
                "template": {
                    "metadata": {"labels": {"app.kubernetes.io/name": "webui-frontend"}},
                    "spec": {
                        "containers": [
                            {
                                "name": "webui-frontend",
                                "env": [{"name": "BOREALIS_WEBUI_MODE", "value": "dev"}],
                                "volumeMounts": [
                                    {"name": "tmp", "mountPath": "/tmp"},
                                    *(
                                        {"name": name, "mountPath": f"/runtime/{name}"}
                                        for name in sorted(MODULE.WEBUI_DEVELOPMENT_VOLUME_NAMES)
                                    ),
                                ],
                                "startupProbe": {"periodSeconds": 2, "failureThreshold": 30},
                                "livenessProbe": {"initialDelaySeconds": 0},
                            }
                        ],
                        "volumes": [{"name": "tmp", "emptyDir": {}}, *development_volumes],
                    },
                },
            },
        }
        calls: list[tuple[tuple[str, ...], str | None]] = []

        def fake_kubectl(*args: str, stdin: str | None = None) -> str:
            calls.append((args, stdin))
            return ""

        target_image = "borealis-engine/webui-frontend:sha-" + "d" * 12
        with mock.patch.object(MODULE, "load_json", return_value=source), mock.patch.object(
            MODULE, "kubectl", side_effect=fake_kubectl
        ):
            MODULE.reconcile_one(
                "webui-frontend",
                "webui-frontend",
                "engine-01",
                "c" * 40,
                {"webui-frontend": target_image},
                True,
            )

        manifest = json.loads(next(stdin for args, stdin in calls if args[:2] == ("apply", "--server-side")))
        pod_spec = manifest["spec"]["template"]["spec"]
        container = pod_spec["containers"][0]
        environment = {item["name"]: item.get("value") for item in container["env"]}
        self.assertEqual(environment["BOREALIS_WEBUI_MODE"], "prod")
        self.assertEqual(container["image"], target_image)
        self.assertEqual([mount["name"] for mount in container["volumeMounts"]], ["tmp"])
        self.assertEqual([volume["name"] for volume in pod_spec["volumes"]], ["tmp"])

    def test_promotion_refreshes_zero_replica_generic_images_after_active_health(self) -> None:
        revision = "a" * 40
        target_image = "borealis-engine/borealis-operator:sha-" + "b" * 12
        selector = {
            "app.kubernetes.io/name": "borealis-operator-candidate",
            "borealis.io/engine-node": "engine-01",
            "borealis.io/node-workload": "true",
            "borealis.io/update-candidate": "true",
            "borealis.io/traffic-state": "candidate",
        }
        candidate = {
            "metadata": {"annotations": {"borealis.io/revision": revision}},
            "spec": {
                "selector": {"matchLabels": selector},
                "template": {
                    "metadata": {"labels": selector},
                    "spec": {"containers": [{"name": "borealis-operator", "image": target_image}]},
                },
            },
        }
        active = {
            "spec": {
                "selector": {
                    "matchLabels": {**selector, "app.kubernetes.io/name": "borealis-operator"}
                }
            }
        }
        generic = {
            "metadata": {"resourceVersion": "17"},
            "spec": {
                "replicas": 0,
                "template": {
                    "spec": {
                        "containers": [
                            {
                                "name": "borealis-operator",
                                "image": "borealis-engine/borealis-operator:sha-" + "c" * 12,
                            }
                        ]
                    }
                },
            }
        }
        calls: list[tuple[tuple[str, ...], str | None]] = []

        def fake_load(resource: str) -> dict | None:
            if resource == "borealiscluster.engine.borealis.io/borealis":
                return {"spec": {"clusterVIP": "192.168.1.10"}}
            if resource.endswith("-candidate"):
                return candidate
            if resource == "deployment/borealis-operator-engine-01":
                return active
            if resource == "deployment/borealis-operator":
                return generic
            return None

        def fake_kubectl(*args: str, stdin: str | None = None) -> str:
            calls.append((args, stdin))
            if args[:3] == ("-n", "borealis", "patch"):
                return patched_generic_deployment("borealis-operator", target_image, revision)
            return ""

        with mock.patch.object(MODULE, "load_json", side_effect=fake_load), mock.patch.object(
            MODULE, "kubectl", side_effect=fake_kubectl
        ):
            worker = "docker.io/borealis-engine/site-worker@sha256:" + "d" * 64
            images = {"site-worker": worker}
            with self.assertRaisesRegex(RuntimeError, "restage"):
                MODULE.promote_one("borealis-operator", "engine-01", revision, images)
            self.assertEqual(calls, [])
            candidate["spec"]["template"]["spec"]["containers"][0]["env"] = [
                {"name": "BOREALIS_OPERATOR_SITE_WORKER_IMAGE_ALLOWLIST", "value": worker}
            ]
            MODULE.promote_one("borealis-operator", "engine-01", revision, images)

        commands = [args for args, _stdin in calls]
        rollout = (
            "-n",
            "borealis",
            "rollout",
            "status",
            "deployment/borealis-operator-engine-01",
            "--timeout=10m",
        )
        patch_args = next(args for args in commands if args[:3] == ("-n", "borealis", "patch"))
        delete = (
            "-n",
            "borealis",
            "delete",
            "deployment/borealis-operator-engine-01-candidate",
            "--wait=true",
            "--timeout=5m",
        )
        self.assertLess(commands.index(rollout), commands.index(patch_args))
        self.assertLess(commands.index(patch_args), commands.index(delete))
        patch = json.loads(patch_args[patch_args.index("-p") + 1])
        self.assertEqual(patch["metadata"]["resourceVersion"], "17")
        self.assertEqual(patch["metadata"]["annotations"]["borealis.io/revision"], revision)
        self.assertEqual(
            patch["spec"]["template"]["metadata"]["annotations"]["borealis.io/revision"],
            revision,
        )
        self.assertEqual(
            patch["spec"]["template"]["spec"]["containers"],
            [{"name": "borealis-operator", "image": target_image}],
        )
        self.assertEqual(patch_args[-2:], ("-o", "json"))

    def test_generic_image_refresh_rejects_serving_template(self) -> None:
        promoted = {
            "spec": {
                "template": {
                    "spec": {
                        "containers": [
                            {
                                "name": "borealis-operator",
                                "image": "borealis-engine/borealis-operator:sha-" + "b" * 12,
                            }
                        ]
                    }
                }
            }
        }
        generic = {
            "spec": {
                "replicas": 1,
                "template": {"spec": {"containers": [{"name": "borealis-operator"}]}},
            }
        }
        with mock.patch.object(MODULE, "load_json", return_value=generic), mock.patch.object(
            MODULE, "kubectl"
        ) as kubectl:
            with self.assertRaisesRegex(RuntimeError, "must remain at zero replicas"):
                MODULE.refresh_generic_template_images("borealis-operator", promoted, "a" * 40)
        kubectl.assert_not_called()

    def test_generic_image_refresh_requires_resource_version(self) -> None:
        generic = {
            "spec": {
                "replicas": 0,
                "template": {"spec": {"containers": [{"name": "borealis-operator"}]}},
            }
        }
        with mock.patch.object(MODULE, "load_json", return_value=generic), mock.patch.object(
            MODULE, "kubectl"
        ) as kubectl:
            with self.assertRaisesRegex(RuntimeError, "lacks resource version"):
                MODULE.refresh_generic_template_images("borealis-operator", {}, "a" * 40)
        kubectl.assert_not_called()

    def test_generic_image_refresh_rejects_stale_patch_response(self) -> None:
        revision = "a" * 40
        target_image = "borealis-engine/borealis-operator:sha-" + "b" * 12
        promoted = {
            "spec": {
                "template": {
                    "spec": {
                        "containers": [{"name": "borealis-operator", "image": target_image}]
                    }
                }
            }
        }
        generic = {
            "metadata": {"resourceVersion": "18"},
            "spec": {
                "replicas": 0,
                "template": {"spec": {"containers": [{"name": "borealis-operator"}]}},
            },
        }
        stale = patched_generic_deployment(
            "borealis-operator",
            "borealis-engine/borealis-operator:sha-" + "c" * 12,
            revision,
        )
        with mock.patch.object(MODULE, "load_json", return_value=generic), mock.patch.object(
            MODULE, "kubectl", return_value=stale
        ):
            with self.assertRaisesRegex(RuntimeError, "patch did not converge"):
                MODULE.refresh_generic_template_images("borealis-operator", promoted, revision)

    def test_generic_image_refresh_rejects_unexpected_patch_container(self) -> None:
        revision = "a" * 40
        target_image = "borealis-engine/borealis-operator:sha-" + "b" * 12
        promoted = {
            "spec": {
                "template": {
                    "spec": {
                        "containers": [{"name": "borealis-operator", "image": target_image}]
                    }
                }
            }
        }
        generic = {
            "metadata": {"resourceVersion": "21"},
            "spec": {
                "replicas": 0,
                "template": {"spec": {"containers": [{"name": "borealis-operator"}]}},
            },
        }
        updated = json.loads(patched_generic_deployment("borealis-operator", target_image, revision))
        updated["spec"]["template"]["spec"]["containers"].append(
            {
                "name": "unexpected-sidecar",
                "image": "borealis-engine/unexpected:sha-" + "c" * 12,
            }
        )
        with mock.patch.object(MODULE, "load_json", return_value=generic), mock.patch.object(
            MODULE, "kubectl", return_value=json.dumps(updated)
        ):
            with self.assertRaisesRegex(RuntimeError, "patch did not converge"):
                MODULE.refresh_generic_template_images("borealis-operator", promoted, revision)

    def test_reconcile_drops_controller_owned_deployment_annotations(self) -> None:
        metadata = MODULE.clean_metadata(
            {
                "annotations": {
                    "deployment.kubernetes.io/revision": "7",
                    "kubectl.kubernetes.io/last-applied-configuration": "{}",
                    "borealis.io/retained": "true",
                }
            },
            "api-backend-candidate-engine-2",
            "engine-2",
            "a" * 40,
            "api-backend",
            True,
        )
        self.assertNotIn("deployment.kubernetes.io/revision", metadata["annotations"])
        self.assertNotIn("kubectl.kubernetes.io/last-applied-configuration", metadata["annotations"])
        self.assertEqual(metadata["annotations"]["borealis.io/retained"], "true")

    def test_first_candidate_promotion_derives_active_selector(self) -> None:
        candidate = {
            "spec": {
                "selector": {
                    "matchLabels": {
                        "app.kubernetes.io/name": "api-backend-candidate",
                        "borealis.io/engine-node": "engine-02",
                        "borealis.io/node-workload": "true",
                        "borealis.io/update-candidate": "true",
                        "borealis.io/traffic-state": "candidate",
                    }
                }
            }
        }
        selector = MODULE.promotion_selector("api-backend", "engine-02", candidate, None)
        self.assertEqual(selector["app.kubernetes.io/name"], "api-backend")
        self.assertEqual(selector["borealis.io/update-candidate"], "false")
        self.assertEqual(selector["borealis.io/traffic-state"], "active")
        self.assertEqual(selector["borealis.io/engine-node"], "engine-02")

    def test_existing_active_selector_remains_promotion_source(self) -> None:
        candidate = {"spec": {"selector": {"matchLabels": {"candidate-only": "true"}}}}
        active = {"spec": {"selector": {"matchLabels": {"stable-selector": "kept"}}}}
        selector = MODULE.promotion_selector("job-scheduler", "engine-03", candidate, active)
        self.assertEqual(selector, {"stable-selector": "kept"})

    def test_host_port_candidate_stages_at_zero_replicas(self) -> None:
        source = {
            "metadata": {"labels": {"app.kubernetes.io/name": "traefik-edge"}},
            "spec": {
                "replicas": 1,
                "selector": {"matchLabels": {"app.kubernetes.io/name": "traefik-edge"}},
                "template": {
                    "metadata": {"labels": {"app.kubernetes.io/name": "traefik-edge"}},
                    "spec": {
                        "containers": [
                            {
                                "name": "traefik-edge",
                                "startupProbe": {
                                    "periodSeconds": 2,
                                    "failureThreshold": 60,
                                    "timeoutSeconds": 5,
                                },
                                "livenessProbe": {"initialDelaySeconds": 0},
                            }
                        ]
                    },
                },
            },
        }
        calls: list[tuple[tuple[str, ...], str | None]] = []

        def fake_kubectl(*args: str, stdin: str | None = None) -> str:
            calls.append((args, stdin))
            return "cHVibGlj" if "secret/borealis-traefik-edge-runtime-env" in args else ""

        with mock.patch.object(
            MODULE,
            "load_json",
            side_effect=lambda resource: source if resource.endswith("traefik-edge") else None,
        ), mock.patch.object(MODULE, "kubectl", side_effect=fake_kubectl):
            MODULE.reconcile_one(
                "traefik-edge",
                "traefik-edge",
                "engine-01",
                "a" * 40,
                {"traefik-edge": "borealis-engine/traefik-edge:sha-" + "b" * 12},
                True,
            )

        manifest = json.loads(next(stdin for args, stdin in calls if args[:2] == ("apply", "--server-side")))
        pod_spec = manifest["spec"]["template"]["spec"]
        self.assertEqual(pod_spec["serviceAccountName"], "borealis-public-edge")
        self.assertTrue(pod_spec["automountServiceAccountToken"])
        self.assertEqual(manifest["spec"]["replicas"], 0)
        self.assertGreaterEqual(manifest["spec"]["minReadySeconds"], 15)
        self.assertEqual(
            manifest["spec"]["template"]["spec"]["containers"][0]["livenessProbe"]["initialDelaySeconds"],
            130,
        )
        self.assertFalse(any(args[:3] == ("-n", "borealis", "rollout") for args, _ in calls))

        for candidate in (True, False):
            calls.clear()
            with mock.patch.object(MODULE, "load_json", side_effect=lambda resource: source if resource.endswith("traefik-edge") else None), \
                    mock.patch.object(MODULE, "edge_network_mode", return_value=b"local"), \
                    mock.patch.object(MODULE, "kubectl", side_effect=fake_kubectl):
                MODULE.reconcile_one("traefik-edge", "traefik-edge", "engine-01", "a" * 40,
                                     {"traefik-edge": "borealis-engine/traefik-edge:sha-" + "b" * 12}, candidate)
            local = json.loads(next(stdin for args, stdin in calls if args[0] == "apply"))["spec"]["template"]["spec"]
            volume = next(item["secret"] for item in local["volumes"] if item["name"] == "local-edge-serving")
            self.assertEqual(volume["defaultMode"], 0o440)
            self.assertEqual(volume["secretName"], "borealis-local-edge-serving")
            self.assertEqual([row["key"] for row in volume["items"]], ["tls.crt", "tls.key"])
            self.assertTrue(local["containers"][0]["volumeMounts"][0]["readOnly"])
            env = {row["name"]: row.get("value") for row in local["containers"][0]["env"]}
            self.assertEqual(env["BOREALIS_LOCAL_TLS_KEY_PATH"], "/run/borealis-local-serving/tls.key")
            self.assertNotEqual(local.get("serviceAccountName"), "borealis-public-edge")
            original = json.dumps(local)
            MODULE.mount_local_tls(local, "traefik-edge")
            self.assertEqual(json.dumps(local), original)

    def test_traefik_promotion_uses_bounded_host_port_handoff(self) -> None:
        selector = {
            "app.kubernetes.io/name": "traefik-edge-candidate",
            "borealis.io/engine-node": "engine-01",
            "borealis.io/node-workload": "true",
            "borealis.io/update-candidate": "true",
            "borealis.io/traffic-state": "candidate",
        }
        candidate = {
            "metadata": {"annotations": {"borealis.io/revision": "a" * 40}},
            "spec": {
                "replicas": 0,
                "selector": {"matchLabels": selector},
                "template": {
                    "metadata": {"labels": selector},
                    "spec": {
                        "containers": [
                            {
                                "name": "traefik-edge",
                                "image": "borealis-engine/traefik-edge:sha-" + "b" * 12,
                            }
                        ]
                    },
                },
            },
        }
        active = {
            "metadata": {},
            "spec": {
                "replicas": 1,
                "selector": {"matchLabels": {**selector, "app.kubernetes.io/name": "traefik-edge"}},
            },
        }
        generic = {
            "metadata": {"resourceVersion": "19"},
            "spec": {
                "replicas": 0,
                "template": {"spec": {"containers": [{"name": "traefik-edge"}]}},
            }
        }
        commands: list[tuple[str, ...]] = []

        def fake_load(resource: str) -> dict | None:
            if resource.endswith("-candidate"):
                return candidate
            if resource == "deployment/traefik-edge":
                return generic
            return active

        def fake_kubectl(*args: str, stdin: str | None = None) -> str:
            commands.append(args)
            if "secret/borealis-traefik-edge-runtime-env" in args:
                return "cHVibGlj"
            if args[:3] == ("-n", "borealis", "patch"):
                return patched_generic_deployment(
                    "traefik-edge",
                    "borealis-engine/traefik-edge:sha-" + "b" * 12,
                    "a" * 40,
                )
            return ""

        with mock.patch.object(MODULE, "load_json", side_effect=fake_load), mock.patch.object(
            MODULE, "kubectl", side_effect=fake_kubectl
        ):
            with mock.patch.object(MODULE, "edge_network_mode", return_value=b"local"):
                with self.assertRaisesRegex(RuntimeError, "restage"):
                    MODULE.promote_one("traefik-edge", "engine-01", "a" * 40, {})
                self.assertFalse(any("scale" in command for command in commands))
            MODULE.promote_one("traefik-edge", "engine-01", "a" * 40, {})

        active_name = "deployment/traefik-edge-engine-01"
        candidate_name = "deployment/traefik-edge-engine-01-candidate"
        self.assertLess(
            commands.index(("-n", "borealis", "scale", active_name, "--replicas=0")),
            commands.index(("-n", "borealis", "scale", candidate_name, "--replicas=1")),
        )
        self.assertLess(
            commands.index(("-n", "borealis", "rollout", "status", candidate_name, "--timeout=10m")),
            commands.index(("-n", "borealis", "scale", candidate_name, "--replicas=0")),
        )

    def test_wireguard_promotion_adapts_pinned_standby_readiness(self) -> None:
        selector = {
            "app.kubernetes.io/name": "wireguard-tunnel-candidate",
            "borealis.io/engine-node": "engine-01",
            "borealis.io/node-workload": "true",
            "borealis.io/update-candidate": "true",
            "borealis.io/traffic-state": "candidate",
        }
        candidate = {
            "metadata": {"annotations": {"borealis.io/revision": "a" * 40}},
            "spec": {
                "replicas": 0,
                "selector": {"matchLabels": selector},
                "template": {
                    "metadata": {"labels": selector},
                    "spec": {
                        "containers": [
                            {
                                "name": "wireguard-tunnel",
                                "image": "borealis-engine/wireguard-tunnel:sha-" + "b" * 12,
                                "readinessProbe": {
                                    "exec": {"command": ["borealis-wireguard-healthcheck"]},
                                    "periodSeconds": 5,
                                },
                            }
                        ]
                    },
                },
            },
        }
        active = {
            "metadata": {},
            "spec": {
                "replicas": 1,
                "selector": {
                    "matchLabels": {**selector, "app.kubernetes.io/name": "wireguard-tunnel"}
                },
            },
        }
        generic = {
            "metadata": {"resourceVersion": "20"},
            "spec": {
                "replicas": 0,
                "template": {"spec": {"containers": [{"name": "wireguard-tunnel"}]}},
            }
        }
        calls: list[tuple[tuple[str, ...], str | None]] = []

        def fake_load(resource: str) -> dict | None:
            if resource.endswith("-candidate"):
                return candidate
            if resource == "deployment/wireguard-tunnel":
                return generic
            return active

        def fake_kubectl(*args: str, stdin: str | None = None) -> str:
            calls.append((args, stdin))
            if args[:3] == ("-n", "borealis", "patch"):
                return patched_generic_deployment(
                    "wireguard-tunnel",
                    "borealis-engine/wireguard-tunnel:sha-" + "b" * 12,
                    "a" * 40,
                )
            return ""

        with mock.patch.object(MODULE, "load_json", side_effect=fake_load), mock.patch.object(
            MODULE, "kubectl", side_effect=fake_kubectl
        ):
            MODULE.promote_one("wireguard-tunnel", "engine-01", "a" * 40, {})

        manifest = json.loads(next(stdin for args, stdin in calls if args[:2] == ("apply", "--server-side")))
        probe = manifest["spec"]["template"]["spec"]["containers"][0]["readinessProbe"]
        self.assertEqual(probe["periodSeconds"], 5)
        command = probe["exec"]["command"]
        self.assertEqual(command[:2], ["sh", "-ec"])
        self.assertIn('"stdout":"standby"', command[2])
        self.assertIn("ip link show", command[2])
        self.assertIn("exec borealis-wireguard-healthcheck", command[2])
        self.assertIn(
            ("-n", "borealis", "rollout", "status", "deployment/wireguard-tunnel-engine-01", "--timeout=10m"),
            [args for args, _ in calls],
        )

    def test_promotion_rejects_candidate_from_different_revision(self) -> None:
        candidate = {
            "metadata": {"annotations": {"borealis.io/revision": "a" * 40}},
            "spec": {"selector": {"matchLabels": {"candidate": "true"}}},
        }
        with mock.patch.object(MODULE, "load_json", side_effect=[candidate, None]):
            with self.assertRaisesRegex(RuntimeError, "does not match requested revision"):
                MODULE.promote_one("api-backend", "engine-01", "b" * 40, {})


if __name__ == "__main__":
    unittest.main()
