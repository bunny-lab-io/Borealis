"""Render actual Engine templates in library mode without Kubernetes or host discovery."""
import base64
import copy
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import tempfile
import runpy
import unittest
from unittest.mock import patch

import yaml

ROOT = Path(__file__).resolve().parents[2]
CLUSTER = ROOT / "Data/Engine/K3s/cluster"
SPEC = importlib.util.spec_from_file_location("node_layout", CLUSTER / "reconcile-node-workloads.py")
layout = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(layout)
CONTROLLER = "borealis-cluster-controller"
REV = "b" * 40
HOST = {"installation": "00000001-0000-4000-8000-000000000000", "direct_ip": "192.168.10.5"}


def sources():
    script = r"""
set -eu
source ./Engine.sh
k3s_timezone_env_entries() { :; }
k3s_timezone_volume_mount_entries() { :; }
k3s_timezone_volume_entries() { :; }
k3s_timezone_volumes() { :; }
generic_k3s_workload_replicas() { echo 0; }
read_env_value() { echo fixture; }
resolve_runtime_owner_uid() { echo 64646; }
resolve_runtime_owner_gid() { echo 64646; }
borealis_site_worker_resource_limit() { echo 100; }
borealis_site_worker_runtime_secret_data() { echo '  runtime.env: Zml4dHVyZQ=='; }
borealis_runtime_env_secret_data() { echo '  runtime.env: Zml4dHVyZQ=='; }
borealis_traefik_runtime_secret_data() { echo '  runtime.env: Zml4dHVyZQ=='; }
service_image_tag_or_previous() { echo fixture; }
kubectl() { exit 9; }
k3s() { exit 9; }
render_borealis_operator_manifest op fixture rev api worker rev
echo ---
render_k3s_api_backend_bridge_manifest api rev 64646 64646 5000 1Gi 1 k3s fixture "$TEST_SOURCE" true fixture
echo ---
render_k3s_job_scheduler_manifest job worker rev 64646 64646 1Gi 1 http://api-backend
echo ---
render_k3s_webui_frontend_bridge_manifest web prod rev 64646 64646 8080 1Gi 1 k3s
echo ---
render_k3s_remote_desktop_guacd_bridge_manifest guacd rev 64646 64646 4822 1Gi 1
echo ---
render_k3s_wireguard_tunnel_manifest wg rev 64646 51820 1Gi 1
echo ---
render_k3s_traefik_edge_manifest edge rev 64646 8090 1Gi 1
"""
    result = subprocess.run(["bash", "-c", script], cwd=ROOT, capture_output=True, text=True,
                            env={"PATH": os.environ["PATH"], "BOREALIS_ENGINE_LIBRARY_MODE": "1", "TEST_SOURCE": REV})
    if result.returncode:
        raise RuntimeError(result.stderr)
    inputs = [result.stdout] + [(CLUSTER / name).read_text() for name in
                                ("controller.yaml", "aegis-mtls.yaml", "application-availability.yaml")]
    return {(d["kind"], d["metadata"]["name"]): d for d in yaml.safe_load_all("\n---\n".join(inputs)) if d}


class InitialLayoutTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.resources = sources()
        cls.templates = {name: obj for (kind, name), obj in cls.resources.items() if kind == "Deployment"}
        cls.images = {s: "borealis-engine/" + s + "@sha256:" + "e" * 64
                      for s in {*layout.DEPLOYMENT_SERVICES.values(), "site-worker"}}

    def test_joiner_consumes_actual_first_host_recipes(self):
        # Only the target filesystem and OS user are fixtures. Render all
        # roles using the real library functions and no cluster access.
        render = runpy.run_path(str(CLUSTER / "render-first-host.py"))
        release = "dev-" + "a" * 64
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "Engine.sh").write_bytes((ROOT / "Engine.sh").read_bytes())
            deploy = root / "Engine/Deploy"
            deploy.mkdir(parents=True)
            # Generate the actual first environment before Services exist.
            # An already-populated fixture hid the loopback and empty upstreams.
            sizing = root / CLUSTER.relative_to(ROOT) / "render-system-upgrade.py"
            sizing.parent.mkdir(parents=True)
            sizing.write_bytes((CLUSTER / sizing.name).read_bytes())
            subprocess.run(["bash", "-c", r"""
set -euo pipefail
source ./Engine.sh
detect_host_vcpu() { echo 16; }
detect_host_memory_mib() { echo 49152; }
resolve_host_timezone() { echo UTC; }
resolve_engine_ip_fallback() { echo 192.168.10.5; }
local_ca_cert_b64() { echo Zml4dHVyZQ==; }
generate_secret() { echo fixture; }
k3s_service_cluster_ip() { echo "$1" >>lookups; }
k3s_kubectl() { exit 99; }
write_compose_env prod borealis.c2.test "" "" internal-only borealis.c2.test first-host-projection
"""], cwd=root, check=True, env={"PATH": os.environ["PATH"], "BOREALIS_ENGINE_LIBRARY_MODE": "1",
                                "BOREALIS_ENGINE_RUNTIME_OWNER_UID": "64646", "BOREALIS_ENGINE_RUNTIME_OWNER_GID": "64646",
                                "BOREALIS_ENGINE_SOURCE_SHA": REV, "BOREALIS_SUPPRESS_DEPLOYMENT_PROFILE_LOG": "1"})
            fields = dict(line.split("=", 1) for line in (deploy / "compose.env").read_text().splitlines()
                          if line and not line.startswith("#"))
            self.assertEqual(fields["BOREALIS_DEPLOYMENT_PROFILE_RANK"], "2")
            run, load = subprocess.run, runpy.run_path
            secret_payloads = []

            def isolated(cmd, **kwargs):
                kwargs["env"].update(BOREALIS_ENGINE_RUNTIME_OWNER_UID="64646", BOREALIS_ENGINE_RUNTIME_OWNER_GID="64646")
                kwargs["cwd"] = root
                reply = run(cmd, **kwargs)
                # Check inside the shell boundary, before render() drops Secrets.
                secret_payloads.append(any(any((item.get("data") or {}).values())
                                           for item in yaml.safe_load_all(reply.stdout) if item["kind"] == "Secret"))
                return reply

            def local(path):
                return vars(layout) if Path(path) == CLUSTER / "reconcile-node-workloads.py" else load(path)

            query = dict(Images=self.images, Release=release, Revision=REV, K3s="v1.36.3+k3s1", Workloads=True,
                         Node="borealis-node-01", Installation=HOST["installation"], Address=HOST["direct_ip"])
            with (patch.object(subprocess, "run", side_effect=isolated),
                  patch.object(runpy, "run_path", side_effect=local),
                  patch.object(layout, "development_catalog_enabled", return_value=True)):
                templates, _ = render["workload_templates"](self.images, release, REV, query["K3s"])
                expected = render["render"](query)
                sealed = render["render"](dict(query, Sealed=True))
                (deploy / "compose.env").write_text("".join(f"{k}={v}\n" for k, v in fields.items()
                                                            if k != "BOREALIS_OPERATOR_SECRET"))
                with self.assertRaises(subprocess.CalledProcessError):
                    render["render"](dict(query, Sealed=True))
            self.assertEqual(secret_payloads, [True, True, False])
            objects = {(item["kind"], item["metadata"]["name"]): item for item in expected["Dependencies"]}
            edge = objects["Secret", "borealis-traefik-edge-runtime-env"]["data"]
            for key, name in (("WEBUI", "webui-frontend"), ("API_BACKEND", "api-backend")):
                service = objects["Service", name]
                host = f"{name}.{service['metadata']['namespace']}.svc.cluster.local"
                port = str(service["spec"]["ports"][0]["port"])
                self.assertEqual(base64.b64decode(edge[f"BOREALIS_{key}_UPSTREAM_HOST"]).decode(), host)
                self.assertEqual(base64.b64decode(edge[f"BOREALIS_{key}_UPSTREAM_PORT"]).decode(), port)
            self.assertFalse((root / "lookups").exists())
            expected["Dependencies"] = [item for item in expected["Dependencies"]
                                        if item["kind"] in ("StorageClass", "VolumeSnapshotClass", "ScheduledBackup", "Service")]
            self.assertTrue(json.dumps(expected, sort_keys=True) == json.dumps(sealed, sort_keys=True))
            self.assertEqual(set(templates), set(layout.DEPLOYMENT_SERVICES))
            api = templates["api-backend"]["spec"]["template"]["spec"]["containers"][0]
            self.assertEqual([e["value"] for e in api["env"] if e["name"] == "TZ"], [fields["TZ"]])

    def test_prepared_candidate_creation_under_open_pair_receipt(self):
        node = "engine-02"
        installation = HOST["installation"]
        operation, uid, projection = [installation.replace("1-", f"{i}-") for i in (2, 3, 4)]
        vip, release = "192.168.10.30", "dev-" + "e" * 64
        manifest = Path("/opt/Borealis/Engine/Deploy/image-manifest.json")
        raw = json.dumps({"source_sha": REV, "channel": "development",
                          "project": "borealis-engine", "mode": "prod", "release": release,
                          "services": {key: {"image": image, "manifest_digest": image.split("@")[1]}
                                       for key, image in self.images.items()}}).encode()
        selector = ",".join([installation, operation, "1", node, uid, vip, "v1.36.3+k3s1",
                             release, hashlib.sha256(raw).hexdigest(), "e"*64])
        origin = dict(Installation=installation, Projection=projection, System=123, Closed=False,
                      Database=installation.replace("1-", "5-"), Epoch=1, Operation=installation.replace("1-", "6-"))
        opened = dict(origin, Epoch=3, Operation=operation)
        effect = dict(Target=dict(Name="borealis", UID=projection, Revision="17"),
                      Owner=dict(ID=operation, Attempt=1, Generation=1, Holder="current-holder"),
                      Action="open quorum", From=origin, Before="sha256:"+"a"*64)
        ann = {"engine.borealis.io/initial-owner": "sha256:" + "a"*64,
               "borealis.io/initial-completion": "sha256:" + "e"*64,
               "engine.borealis.io/expansion-effect": json.dumps(effect),
               "engine.borealis.io/write-closure": json.dumps(opened)}
        spec = dict(accessMode="Direct", activeSize=1, desiredSize=1, baselineSHA=REV,
                    baselineRelease=release, releaseChannel="development")
        live = {"borealiscluster.engine.borealis.io/borealis": dict(
            apiVersion="engine.borealis.io/v1alpha1", kind="BorealisCluster", spec=spec,
            metadata=dict(name="borealis", namespace="borealis", uid=projection, resourceVersion="19",
                          annotations=ann)),
            "node/" + node: dict(metadata=dict(name=node, uid=uid, labels={"borealis.io/engine-node": "true"}),
                                  status=dict(conditions=[dict(type="Ready", status="True")]))}
        created = {}
        def kube(*args, stdin=None):
            if "get" in args:
                self.assertTrue(all("engine-02" in x for x in args if x.startswith("deployment/")))
            elif "create" in args:
                obj = json.loads(stdin)
                role = obj["metadata"]["annotations"]["borealis.io/cluster-template"]
                self.assertEqual(obj["metadata"]["name"], layout.candidate_deployment_name(role, node))
                self.assertNotIn(role, created)
                self.assertEqual(args[-2:], ("-o", "json"))
                obj["metadata"].update(uid=f"{len(created)+1:08x}-1234-4567-890a-123456789abc", generation=1)
                created[role] = obj
                live["deployment/" + obj["metadata"]["name"]] = obj
                return json.dumps(obj)
            else:
                self.assertIn("rollout", args)
            return ""

        with patch.object(Path, "read_bytes", return_value=raw), patch.object(Path, "is_symlink", return_value=False), \
                patch.object(layout, "load_json", side_effect=live.get), \
                patch.object(layout, "development_catalog_enabled", return_value=True), \
                patch.object(layout.runpy, "run_path", return_value={"workload_templates": lambda *a: (self.templates, [])}):
            for bad in (selector.replace(uid, installation), selector.replace("1.36", "X"),
                        selector.replace(operation, installation.replace("1-", "9-")),
                        selector.replace(",1,", ",2,"), selector.replace(installation, uid),
                        selector.replace(hashlib.sha256(raw).hexdigest(), "b"*64)):
                with self.assertRaises(RuntimeError):
                    layout.PreparedMember(bad, node, REV, manifest, self.images)
            peer = layout.PreparedMember(selector, node, REV, manifest, self.images)
            worker = self.images["site-worker"]
            with patch.object(layout, "kubectl", return_value="deployment/foreign") as collision:
                with self.assertRaisesRegex(RuntimeError, "already present"):
                    peer.stage(self.images, b"local", worker, "")
                self.assertEqual(collision.call_count, 1)
            with patch.object(layout, "kubectl", side_effect=kube):
                for disputed in (dict(Closed=True), dict(Projection=uid), dict(System=999)):
                    ann["engine.borealis.io/write-closure"] = json.dumps(dict(opened, **disputed))
                    with self.assertRaisesRegex(RuntimeError, "projection changed"):
                        peer.stage(self.images, b"local", worker, "")
                ann["engine.borealis.io/write-closure"] = json.dumps(opened)
                spec.pop("accessMode")
                spec["clusterVIP"] = "192.168.10.22"
                with self.assertRaisesRegex(RuntimeError, "projection changed"):
                    peer.stage(self.images, b"local", worker, "")
                self.assertFalse(created)
                spec["clusterVIP"] = vip
                live["configmap/" + layout.AEGIS_TRUST_CONFIGMAP] = {"metadata": {"name": layout.AEGIS_TRUST_CONFIGMAP}}
                argv = ["reconcile", "--node", node, "--revision", REV, "--image-manifest", str(manifest),
                        "--admission", "--candidate"]
                with patch.object(layout.sys, "argv", argv), patch.dict(os.environ, {"BOREALIS_C2_PREPARED_MEMBER": selector}), \
                        patch.object(layout, "load_images", return_value=self.images), \
                        patch.object(layout, "edge_network_mode", return_value=b"local"), \
                        patch.object(layout, "current_worker_images", return_value=(worker, worker)), \
                        patch.object(layout, "local_image_digest"), patch.object(layout, "legacy_worker_login_image", return_value=""), \
                        patch.object(layout.subprocess, "run"):
                    self.assertEqual(layout.main(), 0)
                    first = created[CONTROLLER]
                    def replace(resource):
                        if resource == "deployment/" + first["metadata"]["name"]:
                            changed = copy.deepcopy(live[resource])
                            changed["metadata"]["uid"] = uid
                            return changed
                        return live.get(resource)
                    created.clear()
                    with patch.object(layout, "load_json", side_effect=replace):
                        with self.assertRaisesRegex(RuntimeError, "changed during staging"):
                            layout.main()
                    argv[-1] = "--promote-candidate"
                    with self.assertRaisesRegex(RuntimeError, "invalid prepared peer mode"):
                        layout.main()
        self.assertEqual(set(created), set(layout.DEPLOYMENT_SERVICES))
        with patch.object(layout, "load_json", side_effect=[created[CONTROLLER], None]):
            with self.assertRaisesRegex(RuntimeError, "authenticated activation"):
                layout.promote_one(CONTROLLER, node, REV, self.images)
        for role, deployment in created.items():
            self.assertEqual(deployment["metadata"]["annotations"]["borealis.io/prepared-member"], "e"*64)
            self.assertEqual(deployment["spec"]["replicas"], 0)
            for unrelated in ({"nodeName": "other"}, {"serviceAccountName": "other"}):
                altered = copy.deepcopy(deployment)
                altered["spec"]["template"]["spec"].update(unrelated)
                with self.assertRaises(RuntimeError):
                    peer.identify(altered, role, deployment)
            altered = copy.deepcopy(deployment)
            altered["spec"]["template"]["spec"]["containers"][0].setdefault("env", []).append(
                {"name": "BOREALIS_API_BACKGROUND_LOOPS", "value": "1"})
            with self.assertRaises(RuntimeError):
                peer.identify(altered, role, deployment)
            pod = deployment["spec"]["template"]["spec"]
            container, = pod["containers"]
            layout.private_database_projection(pod, role, initialize=False)
            if role in {CONTROLLER, "api-backend", "job-scheduler", "borealis-operator"}:
                env = {v["name"]: v.get("value") for v in container["env"]}
                self.assertEqual(env["BOREALIS_INSTALLATION_ID"], installation)
                self.assertEqual(env["BOREALIS_PROCESS_ROLE"], role)
                self.assertNotIn("BOREALIS_ENGINE_DIRECT_EDGE_IP", env)
                if role in {"api-backend", "borealis-operator"}:
                    self.assertEqual(env["BOREALIS_CLUSTER_EDGE_VIP"], vip)
                if role in {CONTROLLER, "api-backend"}:
                    self.assertIn(layout.CATALOG_MOUNT, container["volumeMounts"])
                if role == CONTROLLER:
                    self.assertEqual(env["BOREALIS_CLUSTER_CONTROLLER_ELIGIBLE"], "false")
                    layout.voter_projection(pod, expected=False, enabled=False)

    def test_direct_update_preserves_placement_without_generic_templates(self):
        node, target = "first", "e" * 40
        ident = HOST["installation"]
        uid, projection = ident.replace("1-", "2-"), ident.replace("1-", "3-")
        release = "dev-" + "a" * 64
        path = Path("/etc/borealis/image-manifest-" + release + ".json")
        selector = ",".join([ident, projection, uid, HOST["direct_ip"]])
        raw = {"source_sha": target, "channel": "development", "project": "borealis-engine",
               "mode": "prod", "release": release, "services": {
                   key: {"image": val, "manifest_digest": val.split("@")[1]}
                   for key, val in self.images.items()}}
        fence = {"Projection": projection, "Installation": ident, "Closed": False, "Epoch": 1, "System": 123}
        cluster = {"kind": "BorealisCluster", "apiVersion": "engine.borealis.io/v1alpha1",
            "metadata": {"name": "borealis", "namespace": "borealis", "uid": projection, "annotations": {
            "engine.borealis.io/initial-owner": "sha256:" + "c" * 64,
            "engine.borealis.io/write-closure": json.dumps(fence),
            "borealis.io/initial-completion": "sha256:" + "e" * 64}},
            "spec": {"accessMode": "Direct", "activeSize": 1, "desiredSize": 1, "releaseChannel": "development"}}
        objects = {"node/" + node: {"metadata": {"uid": uid, "name": node, "labels": {"borealis.io/engine-node": "true"}},
                   "status": {"conditions": [{"type": "Ready", "status": "True"}], "addresses": [{"type": "InternalIP", "address": HOST["direct_ip"]}]}},
                   "borealiscluster.engine.borealis.io/borealis": cluster}
        installed = layout.initial_node_layout(self.templates, node, REV, self.images, b"local", **HOST)
        for role, dep in installed.items():
            dep["metadata"]["uid"] = "original-" + role
            objects["deployment/" + dep["metadata"]["name"]] = dep

        def kubectl(*args, stdin=None):
            if args[0] == "apply":
                obj = json.loads(stdin)
                key = "deployment/" + obj["metadata"]["name"]
                obj["metadata"]["uid"] = objects.get(key, {}).get("metadata", {}).get("uid", key)
                objects[key] = obj
            elif "get" in args and "--ignore-not-found" in args:
                self.assertIn("-candidate", args[3])
            elif "delete" in args:
                self.assertIn("-candidate", args[3])
                del objects[args[3]]
            elif "rollout" not in args and "scale" not in args:
                self.fail(args)
            return ""

        with patch.object(Path, "read_text", return_value=json.dumps(raw)), patch.object(Path, "is_symlink", return_value=False), \
                patch.object(layout, "load_json", side_effect=objects.get), patch.object(layout, "kubectl", side_effect=kubectl), \
                patch.object(layout, "development_catalog_enabled", return_value=False), \
                patch.object(layout, "cluster_virtual_ip", side_effect=AssertionError), \
                patch.object(layout, "refresh_generic_template_images", side_effect=AssertionError):
            direct = layout.DirectRollout(selector, node, target, path, self.images)
            for role, service in layout.DEPLOYMENT_SERVICES.items():
                args = dict(network=b"local", direct=direct)
                name = layout.reconcile_one(role, service, node, target, self.images, True, **args)
                candidate = objects["deployment/" + name]
                direct.verify(candidate, role, candidate=True)
                name = layout.promote_one(role, node, target, self.images, **args)
                replacement = objects["deployment/" + name]
                direct.verify(replacement, role)
                self.assertEqual(replacement["metadata"]["uid"], installed[role]["metadata"]["uid"])
            with self.assertRaises(RuntimeError):
                layout.DirectRollout(selector, node, REV, path, self.images)
            for key, bad in (("accessMode", ""), ("clusterVIP", "10.0.1.2"), ("desiredSize", 3)):
                with patch.dict(cluster["spec"], {key: bad}), self.assertRaises(RuntimeError):
                    direct.check()
            with patch.dict(objects, {"node/" + node: None}), self.assertRaises(RuntimeError):
                direct.check()
            fence["Closed"] = True
            cluster["metadata"]["annotations"]["engine.borealis.io/write-closure"] = json.dumps(fence)
            with self.assertRaises(RuntimeError):
                direct.check()

    def test_fresh_database_uri_audience(self):
        installed = layout.initial_node_layout(self.templates, "first", REV, self.images, b"local", **HOST)
        secret = "borealis-postgres-app"
        for role, doc in installed.items():
            pod = doc["spec"]["template"]["spec"]
            eligible = role in {"api-backend", CONTROLLER, "job-scheduler"}
            container, = pod["containers"]
            entries = [e for e in container.get("env", []) if e["name"] in {"BOREALIS_DATABASE_URL", "BOREALIS_DB_SSLMODE"}]
            self.assertEqual(entries, [
                {"name": "BOREALIS_DATABASE_URL", "valueFrom": {"secretKeyRef": {"name": secret, "key": "uri"}}},
                {"name": "BOREALIS_DB_SSLMODE", "value": "require"}] if eligible else [])
            self.assertEqual(json.dumps(pod).count(secret), int(eligible))
            self.assertNotIn(secret, json.dumps(self.templates[role]))
            layout.private_database_projection(pod, role, initialize=False)
            if eligible:
                with patch.dict(entries[0]["valueFrom"]["secretKeyRef"], {"key": "password"}), self.assertRaises(RuntimeError):
                    layout.private_database_projection(pod, role, initialize=False)
                with patch.dict(entries[1], {"value": "prefer"}), self.assertRaises(RuntimeError):
                    layout.private_database_projection(pod, role, initialize=False)
            for mutation in ({"envFrom": [{"secretRef": {"name": secret}}]},
                             {"env": [{"name": "BOREALIS_DATABASE_URL", "value": "old"}]},
                             {"env": [{"name": "foreign", "valueFrom": {"secretKeyRef": {"name": secret, "key": "uri"}}}]}):
                templates = copy.deepcopy(self.templates)
                templates[role]["spec"]["template"]["spec"]["containers"][0].update(mutation)
                with self.assertRaises((ValueError, RuntimeError)):
                    layout.initial_node_layout(templates, "first", REV, self.images, b"local", **HOST)

    def test_private_voter_isolation(self):
        result = layout.initial_node_layout(self.templates, "first", REV, self.images, b"local", **HOST)
        for role, manifest in result.items():
            pod = manifest["spec"]["template"]["spec"]
            volumes = [v for v in pod.get("volumes", []) if v.get("name") == "native-voter"]
            mounts = [v for v in pod["containers"][0].get("volumeMounts", []) if v.get("name") == "native-voter"]
            self.assertEqual(volumes, [layout.VOTER_VOLUME] if role == CONTROLLER else [])
            self.assertEqual(mounts, [layout.VOTER_MOUNT] if role == CONTROLLER else [])
        active = result[CONTROLLER]["spec"]["template"]["spec"]
        for change in (
                lambda p: p["volumes"][-1]["hostPath"].update(path="/etc/borealis"),
                lambda p: p["containers"][0]["volumeMounts"][-1].update(readOnly=False),
                lambda p: p["containers"][0]["volumeMounts"][-1].update(subPath="observe.sock"),
                lambda p: p.update(serviceAccountName="default"),
                lambda p: p.update(initContainers=[{}]),
                lambda p: p["volumes"].append({"name": "alias", "hostPath": {"path": "/etc/borealis/voter/"}})):
            pod = copy.deepcopy(active)
            change(pod)
            with self.assertRaises(RuntimeError):
                layout.voter_projection(pod, expected=True, enabled=True)
        for path in ("/etc/borealis/initial-bootstrap", "/run/borealis", "/etc/borealis", "/"):
            pod = copy.deepcopy(active)
            pod["volumes"].append({"name": "other", "hostPath": {"path": path, "type": "Directory"}})
            with self.assertRaises(RuntimeError):
                layout.voter_projection(pod, expected=True, enabled=True)
        # The existing opt-in can add this exact read-only mount while
        # staging the successor. A promoted controller still needs its voter.
        projected = copy.deepcopy(active)
        c = projected["containers"][0]
        layout.mount_development_catalog(projected, c, True)
        layout.voter_projection(projected, expected=True, enabled=False)
        layout.voter_projection(projected, expected=False, enabled=True)
        layout.voter_projection(projected, expected=True, enabled=True)
        catalog = next(m for m in c["volumeMounts"] if m["name"] == "engine-development-catalog")
        with patch.dict(catalog, {"readOnly": False}), self.assertRaises(RuntimeError):
            layout.voter_projection(projected, expected=True, enabled=True)
        layout.voter_projection(active, expected=True, enabled=False)
        self.assertNotIn(layout.VOTER_VOLUME, active["volumes"])
        self.assertNotIn(layout.VOTER_MOUNT, active["containers"][0]["volumeMounts"])

    def test_private_layout_checks_existing_opt_in_once(self):
        def render(enabled):
            return layout.initial_node_layout(self.templates, "first", REV, self.images, b"local",
                                              private_catalog=enabled, **HOST)

        with patch.object(layout, "development_catalog_enabled", return_value=False):
            for mode in (True, "true", 1, None):
                with self.assertRaises(ValueError):
                    render(mode)
        with patch.object(layout, "development_catalog_enabled", return_value=True) as verify:
            roles = render(True)
            verify.assert_called_once_with()
        for role, manifest in roles.items():
            pod = manifest["spec"]["template"]["spec"]
            container = pod["containers"][0]
            expected = int(role in ("api-backend", CONTROLLER))
            self.assertEqual(pod.get("volumes", []).count(layout.CATALOG_VOLUME), expected)
            self.assertEqual(container.get("volumeMounts", []).count(layout.CATALOG_MOUNT), expected)
            self.assertEqual(container.get("env", []).count(
                {"name": layout.CATALOG_VARIABLE, "value": layout.DEVELOPMENT_CATALOG}), expected)

    def test_direct_layout(self):
        inputs = copy.deepcopy(self.templates)
        with patch.object(layout, "kubectl", side_effect=AssertionError("unexpected cluster discovery")), \
                patch.object(layout, "development_catalog_enabled", side_effect=AssertionError):
            manifests = layout.initial_node_layout(inputs, "first", REV, self.images, b"local", **HOST)
        self.assertEqual(inputs, self.templates)
        self.assertEqual(len(manifests), 8)
        for base, m in manifests.items():
            self.assertEqual(m["metadata"]["name"], base + "-first")
            spec = m["spec"]
            self.assertEqual(spec["replicas"], 1)
            self.assertEqual(spec["strategy"]["type"], "Recreate" if base in layout.HOST_PORT_DEPLOYMENTS else "RollingUpdate")
            pod = spec["template"]["spec"]
            terms = pod["affinity"]["nodeAffinity"]["requiredDuringSchedulingIgnoredDuringExecution"]["nodeSelectorTerms"]
            self.assertEqual(terms[0]["matchExpressions"][0]["values"], ["first"])
            original = inputs[base]["spec"]["template"]["spec"].get("affinity", {}).get("nodeAffinity", {})
            if original:
                old = original["requiredDuringSchedulingIgnoredDuringExecution"]["nodeSelectorTerms"]
                self.assertEqual(terms[0]["matchExpressions"][1:], old[0]["matchExpressions"])
            container = pod["containers"][0]
            self.assertEqual(container["image"], self.images[layout.DEPLOYMENT_SERVICES[base]])
            env = {v["name"]: v.get("value") for v in container.get("env", [])}
            if base in ("api-backend", "wireguard-tunnel"):
                self.assertEqual(env["BOREALIS_CLUSTER_EDGE_VIP"], "")
                self.assertIn(layout.WIREGUARD_KEYS_SECRET, [v.get("secret", {}).get("secretName") for v in pod["volumes"]])
            if base == "api-backend":
                self.assertEqual(env["BOREALIS_API_BACKGROUND_LOOPS"], "0")
                self.assertEqual(container["readinessProbe"]["httpGet"]["path"], "/ready")
            if base == CONTROLLER:
                self.assertEqual(pod["serviceAccountName"], CONTROLLER)
                self.assertEqual(env["BOREALIS_CLUSTER_ACTION_IMAGE"], container["image"])
            if base == "job-scheduler":
                self.assertEqual(env["BOREALIS_SITE_WORKER_IMAGE"], self.images["site-worker"])

    def test_restricted_setup_on_pending_member(self):
        # Pending SQL membership is not application traffic eligibility. Only
        # the controller and restricted setup roles may run at this checkpoint.
        labels = {"kubernetes.io/hostname": "first", "borealis.io/engine-node": "true",
                  "borealis.io/application-state": "active", "borealis.io/edge-eligible": "true"}
        roles = layout.initial_node_layout(self.templates, "first", REV, self.images, b"local", **HOST)
        setup = (CONTROLLER, "api-backend", "webui-frontend", "traefik-edge")
        pods = {r: roles[r]["spec"]["template"] for r in setup}
        for role, template in pods.items():
            with self.subTest(role=role):
                meta, pod = template["metadata"], template["spec"]
                self.assertEqual(roles[role]["metadata"]["namespace"], "borealis")
                self.assertEqual(meta["annotations"]["borealis.io/revision"], REV)
                self.assertEqual(meta["labels"]["borealis.io/engine-node"], "first")
                self.assertEqual(meta["labels"]["borealis.io/update-candidate"], "false")
                self.assertLessEqual(roles[role]["spec"]["selector"]["matchLabels"].items(), meta["labels"].items())
                self.assertEqual(pod["automountServiceAccountToken"], role == CONTROLLER)
                self.assertLessEqual(pod.get("nodeSelector", {}).items(), labels.items())
                required = pod["affinity"]["nodeAffinity"]["requiredDuringSchedulingIgnoredDuringExecution"]
                term, = required["nodeSelectorTerms"]
                for expr in term["matchExpressions"]:
                    self.assertEqual(expr["operator"], "In")
                    self.assertIn(labels[expr["key"]], expr["values"])
                container = pod["containers"][0]
                self.assertEqual({v["name"] for v in pod["volumes"]}, {m["name"] for m in container["volumeMounts"]})
                for ref in container.get("envFrom", []):
                    secret = self.resources["Secret", ref["secretRef"]["name"]]
                    self.assertEqual(secret["metadata"]["namespace"], "borealis")
                    self.assertTrue(secret["data"])

        # Resolve selectors and named ports without an operator, scheduler,
        # Site Worker, VIP, Agent publisher ConfigMap or unlocked application.
        for name, role in (("api-backend", "api-backend"), ("api-backend-aegis", "api-backend"),
                           ("webui-frontend", "webui-frontend"), ("borealis-cluster-source", CONTROLLER)):
            svc = self.resources["Service", name]
            self.assertEqual(svc["metadata"]["namespace"], "borealis")
            selector = svc["spec"]["selector"].items()
            self.assertEqual([k for k, p in pods.items() if selector <= p["metadata"]["labels"].items()], [role])
            ports = pods[role]["spec"]["containers"][0]["ports"]
            self.assertIn(svc["spec"]["ports"][0]["targetPort"], {p["name"] for p in ports})
        edge = pods["traefik-edge"]["spec"]
        self.assertTrue(edge["hostNetwork"])
        self.assertIn(443, {p["containerPort"] for p in edge["containers"][0]["ports"]})

        api = pods["api-backend"]["spec"]
        container = api["containers"][0]
        fields = {v["name"]: v["valueFrom"]["fieldRef"]["fieldPath"] for v in container["env"]
                  if "valueFrom" in v and v["name"] != "BOREALIS_DATABASE_URL"}
        self.assertEqual(fields["BOREALIS_ENGINE_NODE_NAME"], "spec.nodeName")
        self.assertEqual(fields["BOREALIS_ENGINE_POD_UID"], "metadata.uid")
        volumes = {v["name"]: v for v in api["volumes"]}
        claim = volumes["agent-artifacts"]["persistentVolumeClaim"]["claimName"]
        self.assertEqual(self.resources["PersistentVolumeClaim", claim]["spec"]["accessModes"], ["ReadWriteMany"])
        self.assertTrue(volumes["agent-publisher"]["configMap"]["optional"])
        self.assertEqual(volumes["wireguard-secrets"]["secret"]["secretName"], layout.WIREGUARD_KEYS_SECRET)
        cert, trust = volumes["aegis-mtls"]["projected"]["sources"]
        tls = self.resources["Certificate", "borealis-api-aegis-mtls"]["spec"]
        self.assertEqual(cert["secret"]["name"], tls["secretName"])
        self.assertEqual(trust["configMap"]["name"], layout.AEGIS_TRUST_CONFIGMAP)
        for pod, volume, keys in ((api, "local-edge-public", {"ca.crt", "tls.crt"}),
                                  (edge, "local-edge-serving", {"tls.crt", "tls.key"})):
            secret = next(v["secret"] for v in pod["volumes"] if v["name"] == volume)
            self.assertEqual(secret["secretName"], "borealis-local-edge-serving")
            self.assertEqual({item["key"] for item in secret["items"]}, keys)
            for mount in pod["containers"][0]["volumeMounts"]:
                if mount["name"] in (volume, "wireguard-secrets", "aegis-mtls"):
                    self.assertTrue(mount["readOnly"])

    def test_private_process_bindings(self):
        roles = layout.initial_node_layout(self.templates, "first", REV, self.images, b"local", **HOST)
        for name in ("api-backend", CONTROLLER, "job-scheduler", "borealis-operator"):
            pod = roles[name]["spec"]["template"]["spec"]
            env = pod["containers"][0]["env"]
            fields = {"BOREALIS_ENGINE_NODE_NAME": "spec.nodeName", "BOREALIS_ENGINE_POD_NAME": "metadata.name",
                      "BOREALIS_ENGINE_POD_UID": "metadata.uid"}
            for key, path in fields.items():
                entry, = [e for e in env if e["name"] == key]
                self.assertEqual(entry["valueFrom"]["fieldRef"]["fieldPath"], path)
                self.assertNotIn("value", entry)
            values = {v["name"]: v.get("value") for v in env}
            self.assertEqual(values["BOREALIS_INSTALLATION_ID"], HOST["installation"])
            self.assertEqual(values["BOREALIS_PROCESS_ROLE"], name)
            self.assertEqual(values["BOREALIS_ENGINE_SOURCE_SHA"], REV)
            if name == "borealis-operator":
                self.assertEqual(values["BOREALIS_ENGINE_DIRECT_EDGE_IP"], HOST["direct_ip"])
                self.assertEqual(values["BOREALIS_SITE_WORKER_IMAGE"], self.images["site-worker"])
                self.assertEqual(values["BOREALIS_CLUSTER_EDGE_VIP"], "")
            self.assertFalse(any(v["name"] == "manager-token" for v in pod.get("volumes", [])))
        for bad in ({"installation": ""}, {"direct_ip": "127.0.0.1"}, {"direct_ip": "fe80::1"}, {"direct_ip": "8.8.8.8"}):
            with self.assertRaises(ValueError):
                layout.initial_node_layout(self.templates, "first", REV, self.images, b"local", **{**HOST, **bad})

    def test_reject_unschedulable_setup_or_stale_source(self):
        hard = {"requiredDuringSchedulingIgnoredDuringExecution": [{"topologyKey": "kubernetes.io/hostname"}]}
        for role, change in ((CONTROLLER, {"schedulerName": "other"}),
                             ("api-backend", {"schedulingGates": [{"name": "await-unlock"}]}),
                             ("webui-frontend", {"nodeSelector": {"borealis.io/engine-node": "false"}}),
                             ("traefik-edge", {"topologySpreadConstraints": [{"whenUnsatisfiable": "DoNotSchedule"}]}),
                             ("api-backend", {"affinity": {"podAffinity": hard}}),
                             ("api-backend", {"affinity": {"podAntiAffinity": hard}})):
            templates = copy.deepcopy(self.templates)
            pod = templates[role]["spec"]["template"]["spec"]
            for key, value in change.items():
                if key == "affinity":
                    pod[key].update(value)
                else:
                    pod[key] = value
            with self.assertRaisesRegex(ValueError, "placement"):
                layout.initial_node_layout(templates, "first", REV, self.images, b"local", **HOST)
        with self.assertRaisesRegex(ValueError, "API source"):
            layout.initial_node_layout(self.templates, "first", "c" * 40, self.images, b"local", **HOST)

    def test_no_fallback_or_live_adoption(self):
        for edit in (lambda t: t.pop(CONTROLLER), lambda t: t[CONTROLLER]["metadata"].update(uid="live"),
                     lambda t: t["api-backend"]["spec"]["template"]["spec"].update(nodeName="other")):
            copy_of = copy.deepcopy(self.templates)
            edit(copy_of)
            with self.assertRaises(ValueError):
                layout.initial_node_layout(copy_of, "first", REV, self.images, b"local", **HOST)
        with self.assertRaises(ValueError):
            layout.initial_node_layout(self.templates, "first", REV, {**self.images, "api-backend": "latest"}, b"local", **HOST)
