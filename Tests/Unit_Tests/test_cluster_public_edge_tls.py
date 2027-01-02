import base64
import importlib.util
import json
import os
import signal
import time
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

    def local_fixture(self):
        runtime = self.root / "Engine/Deploy/runtime.env"
        runtime.parent.mkdir(parents=True)
        runtime.write_text(f"BOREALIS_ENGINE_NETWORK_MODE=local\nBOREALIS_PUBLIC_HOSTNAME={HOST}\n")
        state = self.root / "Engine/Services/traefik-edge/state"
        ca_path = state / "local-ca/borealis-local-ca.pem"
        ca_path.parent.mkdir(parents=True)
        ca_path.write_bytes((self.root / "ca.pem").read_bytes())
        leaf = state / "local-certs/traefik-local-leaf.pem"
        leaf.parent.mkdir()
        leaf.write_bytes((self.root / "leaf.pem").read_bytes())
        leaf.with_suffix(".key").write_bytes(self.key)
        return runtime, ca_path, leaf

    def test_prepared_peer_cannot_repair_local_identity(self):
        runtime, ca, leaf = self.local_fixture()
        anchor = base64.b64encode(ca.read_bytes()).decode()
        runtime.write_text(runtime.read_text() + f"BOREALIS_AGENT_ENGINE_CA_PEM_B64={anchor}\n")
        env = json.dumps({"data": {"BOREALIS_PUBLIC_HOSTNAME": base64.b64encode(HOST.encode()).decode()}})
        data = {"tls.crt": base64.b64encode(leaf.read_bytes()).decode(), "tls.key": base64.b64encode(self.key).decode()}
        for root in (None, "YmFk", anchor):
            secret = {"type": "kubernetes.io/tls", "data": {**data, **({"ca.crt": root} if root else {})}}
            with patch.object(edge, "kubectl", side_effect=[env, json.dumps(secret)]) as kube, patch.object(edge, "apply") as apply:
                if root == anchor:
                    edge.configure(runtime, "verify-local-peer", "joined")
                else:
                    with self.assertRaises(edge.LocalTLSError):
                        edge.configure(runtime, "verify-local-peer", "joined")
                apply.assert_not_called()
                self.assertEqual([call.args[0] for call in kube.call_args_list], ["get", "get"])

    def test_local_conversion_legacy_adoption_and_issuer_renewal(self):
        runtime, ca, leaf = self.local_fixture()
        founder = self.root / "30-borealis-cluster.yaml"
        founder.write_text("cluster-init: true\ntls-san:\n  - 192.0.2.2\n")
        config = patch.object(edge, "CONVERSION_CONFIG", founder)
        config.start()
        self.addCleanup(config.stop)
        anchor = base64.b64encode(base64.b64encode(ca.read_bytes()))
        with patch.object(edge, "kubectl", side_effect=[b"", anchor, b""]) as kube:
            edge.configure(runtime, "seed-local")
            created = json.loads(kube.call_args.kwargs["data"])
            self.assertEqual(kube.call_args.args, ("create", "-f", "-"))
            self.assertEqual(set(created["data"]), {"tls.crt", "tls.key", "ca.crt"})
            self.assertEqual(base64.b64decode(created["data"]["tls.key"]), self.key)
        # Upgrading the original member also seeds an older, uninstrumented cluster.
        with patch.object(edge, "kubectl", side_effect=[b"", anchor, b""]) as kube:
            edge.sync_local(runtime, [HOST], conversion=False)
            self.assertEqual(json.loads(kube.call_args.kwargs["data"]), created)
        created["metadata"]["resourceVersion"] = "21"
        legacy = json.loads(json.dumps(created))
        del legacy["data"]["ca.crt"]
        with patch.object(edge, "kubectl", side_effect=[json.dumps(legacy), anchor, b""]) as kube:
            edge.sync_local(runtime, [HOST], conversion=False)
            self.assertEqual(json.loads(kube.call_args.kwargs["data"]), created)
        subprocess.run(["openssl", "x509", "-req", "-in", "req", "-CA", "ca.pem", "-CAkey", "ca.key",
                        "-set_serial", "43", "-days", "3", "-extfile", "ext", "-out", str(leaf)],
                       cwd=self.root, capture_output=True, check=True)
        with patch.object(edge, "kubectl", side_effect=[json.dumps(created), b""]) as kube:
            edge.sync_local(runtime, [HOST], conversion=False)
            updated = json.loads(kube.call_args.kwargs["data"])
            self.assertEqual(kube.call_args.args, ("replace", "-f", "-"))
            self.assertEqual(updated["metadata"]["resourceVersion"], "21")
            self.assertEqual(base64.b64decode(updated["data"]["tls.crt"]), leaf.read_bytes())
        leaf.write_bytes((self.root / "leaf.pem").read_bytes())
        with patch.object(edge, "kubectl", return_value=json.dumps(updated)) as kube:
            edge.sync_local(runtime, [HOST], conversion=False)
            self.assertEqual(kube.call_count, 1)
        env = json.dumps({"data": {"BOREALIS_PUBLIC_HOSTNAME": base64.b64encode(HOST.encode()).decode()}})
        with patch.object(edge, "kubectl", side_effect=[env, json.dumps(updated)]), patch.object(edge, "apply") as apply:
            edge.configure(runtime, "check-local", "first")
            service = apply.call_args.args[0]
            self.assertEqual(service["metadata"], {"namespace": "borealis", "name": "local-backup"})
            self.assertEqual(service["spec"]["selector"], {"borealis.io/engine-node": "first",
                "app.kubernetes.io/name": "api-backend", "borealis.io/traffic-state": "active",
                "borealis.io/node-workload": "true", "borealis.io/update-candidate": "false"})
        # A peer can use the original identity even with no local key.
        founder.unlink()
        with patch.object(edge, "kubectl", side_effect=[env, json.dumps(updated)]), patch.object(edge, "apply") as apply:
            edge.configure(runtime, "check-local", "joined")
            apply.assert_not_called()
        leaf.with_suffix(".key").unlink()
        with patch.object(edge, "kubectl", return_value=json.dumps(created)) as kube:
            edge.sync_local(runtime, [HOST], conversion=False)
            self.assertEqual(kube.call_count, 1)
            with self.assertRaises(ValueError):
                edge.sync_local(runtime, [HOST, "wrong.example.test"], conversion=False)
            self.assertEqual(kube.call_count, 2)

    def test_local_rejects_untrusted_bootstrap_and_signing_material(self):
        runtime, ca, leaf = self.local_fixture()
        anchor = base64.b64encode(base64.b64encode(ca.read_bytes()))
        with patch.object(edge, "kubectl", return_value=b"") as kube, self.assertRaisesRegex(ValueError, "missing"):
            edge.sync_local(runtime, [HOST], conversion=False)
        self.assertEqual(kube.call_count, 1)
        leaf.write_bytes(ca.read_bytes())
        leaf.with_suffix(".key").write_bytes((self.root / "ca.key").read_bytes())
        with patch.object(edge, "kubectl", side_effect=[b"", anchor]) as kube, self.assertRaises(ValueError):
            edge.configure(runtime, "seed-local")
        self.assertEqual(kube.call_count, 2)
        ca.write_bytes(b"another Engine CA")
        with patch.object(edge, "kubectl", side_effect=[b"", anchor]) as kube, self.assertRaisesRegex(ValueError, "original Local CA"):
            edge.configure(runtime, "seed-local")
        self.assertEqual(kube.call_count, 2)

    def test_projected_rotation_updates_watched_config(self):
        import yaml
        mount = self.root / "serving"
        mount.mkdir()
        for version in ("..first", "..second"):
            gen = mount / version
            gen.mkdir()
            (gen / "tls.crt").write_bytes(self.chain)
            (gen / "tls.key").write_bytes(self.key)
        (mount / "..data").symlink_to("..first")
        for name in ("tls.crt", "tls.key"):
            (mount / name).symlink_to("..data/" + name)
        fake = self.root / "traefik"
        fake.write_text("#!/bin/sh\nexec /bin/sleep 30\n")
        fake.chmod(0o700)
        sleep = self.root / "sleep"
        sleep.write_text("#!/bin/sh\nexec /bin/sleep 0.05\n")
        sleep.chmod(0o700)
        env = dict(os.environ, PATH=str(self.root) + ":" + os.environ["PATH"],
                   BOREALIS_PROJECT_ROOT=str(self.root), BOREALIS_CLUSTER_LOCAL_TLS="1",
                   BOREALIS_LOCAL_TLS_CERT_PATH=str(mount / "tls.crt"),
                   BOREALIS_LOCAL_TLS_KEY_PATH=str(mount / "tls.key"))
        entrypoint = PATH.parents[2] / "Containers/traefik-edge/entrypoint.sh"
        child = subprocess.Popen(["sh", str(entrypoint)], env=env, start_new_session=True)
        config = self.root / "Engine/Services/traefik-edge/config/dynamic/cluster-local-tls.yml"
        try:
            for generation in ("..first", "..second"):
                if generation == "..second":
                    (mount / "..next").symlink_to(generation)
                    os.replace(mount / "..next", mount / "..data")
                deadline = time.monotonic() + 5
                while not config.exists() or generation not in config.read_text():
                    if child.poll() is not None or time.monotonic() > deadline:
                        self.fail("Traefik configuration did not switch to the projected generation")
                    time.sleep(0.02)
                pair = yaml.safe_load(config.read_text())["tls"]["stores"]["default"]["defaultCertificate"]
                self.assertEqual(pair, {"certFile": str(mount / generation / "tls.crt"),
                                        "keyFile": str(mount / generation / "tls.key")})
            backup = yaml.safe_load((config.parent / "local-backup.yml").read_bytes())["http"]
            route = backup["routers"]["borealis-local-backup"]
            self.assertIn("Path(`/api/server/backup/export`)", route["rule"])
            self.assertGreater(route["priority"], 100)
            self.assertEqual(backup["services"][route["service"]]["loadBalancer"]["servers"],
                             [{"url": "http://local-backup.borealis.svc.cluster.local:5001"}])
        finally:
            os.killpg(child.pid, signal.SIGTERM)
            child.wait(timeout=5)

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
            self.assertEqual(core["http"]["routers"]["borealis-webui"]["rule"],
                             f"Host(`{HOST}`) && !(Path(`/_borealis/site-workers`) || PathPrefix(`/_borealis/site-workers/`))")
            shell = config / "dynamic/worker-shell.yml"
            self.assertFalse((config / "dynamic/local-backup.yml").exists())
            self.assertEqual(shell.exists(), clustered == "1")
            if clustered == "1":
                http = yaml.safe_load(shell.read_bytes())["http"]
                route = http["routers"]["borealis-worker-shell"]
                self.assertEqual(route["entryPoints"], ["websecure"])
                self.assertIn("Path(`/api/internal/job-scheduler/worker-shell`)", route["rule"])
                self.assertIn(HOST, route["rule"])
                self.assertGreater(route["priority"], core["http"]["routers"]["borealis-api"]["priority"])
                self.assertEqual(http["services"][route["service"]]["loadBalancer"]["servers"],
                                 [{"url": "http://worker-shell.borealis.svc.cluster.local:5001"}])
                spec = yaml.safe_load(PATH.with_name("worker-shell.yaml").read_bytes())["spec"]
                self.assertEqual(spec["internalTrafficPolicy"], "Local")
                self.assertEqual(spec["selector"]["app.kubernetes.io/name"], "api-backend")
                self.assertEqual(spec["selector"]["borealis.io/traffic-state"], "active")
                self.assertEqual(spec["selector"]["borealis.io/update-candidate"], "false")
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
