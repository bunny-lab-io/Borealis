import base64
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch


PATH = Path(__file__).resolve().parents[2] / "Data/Engine/K3s/cluster/public-edge-tls.py"
spec = importlib.util.spec_from_file_location("edge_tls", PATH)
edge = importlib.util.module_from_spec(spec)
spec.loader.exec_module(edge)
HOST = "engine.example.test"


class ClusterPublicEdgeTLS(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        def openssl(*args):
            subprocess.run(["openssl", *args], cwd=self.root, check=True, capture_output=True, timeout=10)
        openssl("req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes",
                "-days", "1", "-subj", "/CN=test CA", "-keyout", "ca.key", "-out", "ca.pem")
        openssl("req", "-new", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes",
                "-subj", "/CN=" + HOST, "-keyout", "leaf.key", "-out", "req")
        (self.root / "ext").write_text("basicConstraints=CA:FALSE\nextendedKeyUsage=serverAuth\nsubjectAltName=DNS:" + HOST + "\n")
        openssl("x509", "-req", "-in", "req", "-CA", "ca.pem", "-CAkey", "ca.key", "-set_serial", "42",
                "-days", "1", "-extfile", "ext", "-out", "leaf.pem")
        self.key = (self.root / "leaf.key").read_bytes()
        self.chain = (self.root / "leaf.pem").read_bytes() + (self.root / "ca.pem").read_bytes()
        self.data = {name: base64.b64encode(value).decode() for name, value in (("tls.key", self.key), ("tls.crt", self.chain))}
        self.acme = self.root / "acme.json"
        self.acme.write_text(json.dumps({"letsencrypt": {"Account": {"PrivateKey": "never-publish-this"},
            "Certificates": [{"domain": {"main": HOST}, "certificate": self.data["tls.crt"], "key": self.data["tls.key"]}]}}))
        self.acme.chmod(0o600)
        env = patch.dict(os.environ, SSL_CERT_FILE=str(self.root / "ca.pem"), BOREALIS_ENGINE_RUNTIME_UID=str(os.getuid()))
        env.start()
        self.addCleanup(env.stop)

    def test_seed_publishes_only_verified_leaf_and_keeps_rotated_secret(self):
        with patch.object(edge, "ACME", self.acme), patch.object(edge, "kubectl", return_value=b"") as kubectl:
            edge.seed(HOST)
            obj = json.loads(kubectl.call_args.kwargs["data"])
            self.assertEqual(obj["data"], self.data)
            self.assertEqual(obj["type"], "kubernetes.io/tls")
            self.assertEqual(kubectl.call_args.args, ("create", "-f", "-"))
        self.acme.unlink()
        with patch.object(edge, "ACME", self.acme), patch.object(edge, "kubectl", return_value=json.dumps(obj).encode()) as kubectl:
            edge.seed(HOST)
            self.assertEqual(kubectl.call_count, 1)

    def test_rejects_bad_material_without_publication(self):
        with self.assertRaises(ValueError):
            edge.validate(self.chain, (self.root / "ca.key").read_bytes(), HOST)
        with self.assertRaises(ValueError):
            edge.validate(self.chain, self.key + (self.root / "ca.key").read_bytes(), HOST)
        with self.assertRaises(ValueError):
            edge.validate(self.chain, self.key, "wrong.example.test")
        with patch.dict(os.environ, SSL_CERT_FILE="/dev/null", SSL_CERT_DIR=str(self.root)):
            with self.assertRaises(ValueError):
                edge.validate(self.chain, self.key, HOST)
        self.acme.chmod(0o644)
        with patch.object(edge, "ACME", self.acme), patch.object(edge, "kubectl", return_value=b"") as kubectl:
            with self.assertRaises(ValueError):
                edge.seed(HOST)
            self.assertEqual(kubectl.call_count, 1)

    def test_cert_manager_rotation_and_staging_have_separate_custody(self):
        runtime = self.root / "runtime.env"
        runtime.write_text("BOREALIS_ENGINE_NETWORK_MODE=public\nBOREALIS_PUBLIC_HOSTNAME=" + HOST
                           + "\nBOREALIS_PUBLIC_HOSTNAME_ALIASES=alias.example.test\nBOREALIS_ACME_EMAIL=operator@example.test\n")
        with patch.object(edge, "apply") as apply, patch.object(edge, "kubectl"), patch.object(edge, "seed"):
            for action in ("configure", "staging"):
                apply.reset_mock()
                edge.configure(runtime, action)
                objects = {call.args[0]["kind"]: call.args[0] for call in apply.call_args_list}
                issued = objects["Certificate"]["spec"]
                serving = objects["Ingress"]["spec"]["tls"][0]
                self.assertEqual(serving["hosts"], [HOST, "alias.example.test"])
                self.assertEqual(issued["dnsNames"], serving["hosts"])
                self.assertEqual(issued["privateKey"]["rotationPolicy"], "Always")
                self.assertEqual(issued["secretName"] == serving["secretName"], action == "configure")
                acme = objects["ClusterIssuer"]["spec"]["acme"]
                self.assertEqual("staging" in acme["server"], action == "staging")
                self.assertNotEqual(acme["privateKeySecretRef"]["name"], issued["secretName"])
                ingress = acme["solvers"][0]["http01"]["ingress"]
                self.assertEqual(ingress["serviceType"], "ClusterIP")
                self.assertEqual(ingress["class"], "borealis-public-edge")
            runtime.write_text("BOREALIS_ENGINE_NETWORK_MODE=local\n")
            apply.reset_mock()
            edge.configure(runtime, "configure")
            apply.assert_not_called()

    def test_traefik_renders_public_cluster_and_standalone(self):
        import yaml
        entrypoint = PATH.parents[2] / "Containers/traefik-edge/entrypoint.sh"
        fake = self.root / "traefik"
        fake.write_text("#!/bin/sh\nexit 0\n")
        fake.chmod(0o700)
        env = dict(os.environ, BOREALIS_PROJECT_ROOT=str(self.root), BOREALIS_PUBLIC_HOSTNAME=HOST,
                   BOREALIS_ACME_EMAIL="operator@example.test", BOREALIS_TRAEFIK_TRUSTED_PROXY_IPS="192.0.2.5",
                   PATH=str(self.root) + ":" + os.environ["PATH"])
        config = self.root / "Engine/Services/traefik-edge/config"
        for clustered in ("1", "0"):
            subprocess.run(["sh", str(entrypoint)], env=dict(env, BOREALIS_CLUSTER_PUBLIC_TLS=clustered), check=True)
            static = yaml.safe_load((config / "traefik.yml").read_bytes())
            core = yaml.safe_load((config / "dynamic/core.yml").read_bytes())
            self.assertEqual(static["entryPoints"]["websecure"]["proxyProtocol"]["trustedIPs"], ["192.0.2.5"])
            self.assertEqual(core["http"]["routers"]["borealis-api"]["entryPoints"], ["websecure"])
            if clustered == "1":
                self.assertNotIn("certificatesResolvers", static)
                self.assertTrue(static["providers"]["kubernetesIngress"]["disableClusterScopeResources"])
                self.assertEqual(static["entryPoints"]["borealis-http01"]["address"], "127.0.0.1:18081")
                routes = yaml.safe_load((config / "dynamic/public-http01.yml").read_bytes())
                route = routes["http"]["routers"]["borealis-http01-redirected"]
                self.assertIn("PathRegexp", route["rule"])
                self.assertIn(HOST, route["rule"])
            else:
                self.assertEqual(static["certificatesResolvers"]["letsencrypt"]["acme"]["tlsChallenge"], {})
                self.assertNotIn("kubernetesIngress", static["providers"])
                self.assertFalse((config / "dynamic/public-http01.yml").exists())
