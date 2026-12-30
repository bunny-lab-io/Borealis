"""Render actual Engine templates in library mode without Kubernetes or host discovery."""
import copy
import importlib.util
import os
from pathlib import Path
import subprocess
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
render_k3s_api_backend_bridge_manifest api rev 64646 64646 5000 1Gi 1 k3s fixture sha true fixture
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
                            env={"PATH": os.environ["PATH"], "BOREALIS_ENGINE_LIBRARY_MODE": "1"})
    if result.returncode:
        raise RuntimeError(result.stderr)
    docs = yaml.safe_load_all(result.stdout + "\n---\n" + (CLUSTER / "controller.yaml").read_text())
    return {d["metadata"]["name"]: d for d in docs if d and d["kind"] == "Deployment"}


class InitialLayoutTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.templates = sources()
        cls.images = {s: "borealis-engine/" + s + "@sha256:" + "e" * 64
                      for s in {*layout.DEPLOYMENT_SERVICES.values(), "site-worker"}}

    def test_direct_layout(self):
        inputs = copy.deepcopy(self.templates)
        with patch.object(layout, "kubectl", side_effect=AssertionError("unexpected cluster discovery")), \
                patch.object(layout, "development_catalog_enabled", side_effect=AssertionError):
            manifests = layout.initial_node_layout(inputs, "first", REV, self.images, b"local")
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
            if base == CONTROLLER:
                self.assertEqual(pod["serviceAccountName"], CONTROLLER)
                self.assertEqual(env["BOREALIS_CLUSTER_ACTION_IMAGE"], container["image"])
            if base == "job-scheduler":
                self.assertEqual(env["BOREALIS_SITE_WORKER_IMAGE"], self.images["site-worker"])

    def test_no_fallback_or_live_adoption(self):
        for edit in (lambda t: t.pop(CONTROLLER), lambda t: t[CONTROLLER]["metadata"].update(uid="live"),
                     lambda t: t["api-backend"]["spec"]["template"]["spec"].update(nodeName="other")):
            copy_of = copy.deepcopy(self.templates)
            edit(copy_of)
            with self.assertRaises(ValueError):
                layout.initial_node_layout(copy_of, "first", REV, self.images, b"local")
        with self.assertRaises(ValueError):
            layout.initial_node_layout(self.templates, "first", REV, {**self.images, "api-backend": "latest"}, b"local")
