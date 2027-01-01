"""Actual first-host shell, issuer and validators. Only the K3s CLI is simulated."""

import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]
SCRIPT = r"""
set -euo pipefail
source ./Engine.sh
assets="$K3S_CLUSTER_ASSET_DIR"
source "$assets/protected/first-trust.sh"
RUNTIME_ROOT="$TMPDIR"
RUNTIME_ENV="$TMPDIR/Deploy/runtime.env"
journal="$TMPDIR"
log_status() { :; }
k3s_kubectl() { "$TMPDIR/k3s" kubectl "$@"; }
if [[ ! -f "$RUNTIME_ENV" ]]; then
  mkdir "$TMPDIR/Deploy"
  ensure_local_ca_material internal-only engine.example.test engine.example.test
  printf '%s\n' BOREALIS_ENGINE_NETWORK_MODE=local BOREALIS_PUBLIC_HOSTNAME=engine.example.test \
    "BOREALIS_AGENT_ENGINE_CA_PEM_B64=$(local_ca_cert_b64)" >"$RUNTIME_ENV"
fi
prepare_first_trust "$@"
"""
KUBE = r"""#!/usr/bin/env python3
import base64, json, os, pathlib, sys
root = pathlib.Path(os.environ["TMPDIR"])
cmd = sys.argv[1:]
assert cmd.pop(0) == "kubectl"
if cmd[0] == "--request-timeout=15s":
    cmd.pop(0)
if "-n" in cmd:
    idx = cmd.index("-n")
    assert cmd[idx+1] == "borealis"
    del cmd[idx:idx+2]
if cmd[0] == "wait":
    assert "--timeout=5m" in cmd
elif cmd == ["create", "-f", "-"]:
    obj = json.load(sys.stdin)
    m = obj["metadata"]
    target = root / m["name"]
    m.update(uid="fixture", resourceVersion="1")
    if obj["kind"] == "PersistentVolumeClaim":
        obj["spec"].update(volumeMode="Filesystem", volumeName="pvc-fixture")
    with target.open("x") as f:
        json.dump(obj,f)
    # Simulate a successful create followed by loss of its response.
    sys.exit(1)
elif cmd[0] == "get":
    if cmd[1] == "deployments":
        print('{"items":[]}')
    elif cmd[1] == "secret/borealis-api-aegis-mtls":
        assert cmd[-1] == r"jsonpath={.data.ca\.crt}"
        cert = root / "Services/traefik-edge/state/local-ca/borealis-local-ca.pem"
        sys.stdout.write(base64.b64encode(cert.read_bytes()).decode())
    elif cmd[1].lower() == "certificate/borealis-api-aegis-mtls":
        print(json.dumps({"apiVersion":"cert-manager.io/v1","kind":"Certificate","metadata":{"generation":1,"uid":"x","resourceVersion":"1","namespace":"borealis",
              "name":"borealis-api-aegis-mtls"},"status":{"conditions":[{"type":"Ready","status":"True","observedGeneration":1}]},"spec":{"issuerRef":{"name":"borealis-cluster-ca","kind":"Issuer"},
              "secretName":"borealis-api-aegis-mtls"}}))
    else:
        obj = root / cmd[1].split("/")[1]
        if obj.exists():
            print(obj.read_text())
        else:
            assert "--ignore-not-found" in cmd
else:
    (root / "unexpected").touch()
    sys.exit(1)
"""


class InitialTrustTest(unittest.TestCase):
    def test_interrupted_watch_only_retries_readback(self):
        script = r"""
set -euo pipefail
source Data/Engine/K3s/cluster/protected/first-trust.sh
sleep() { :; }
k3s_kubectl() {
  echo "$*" >>"$TMPDIR/calls"
  if [[ $CASE == recovered && -e "$TMPDIR/lost" ]]; then return 0; fi
  touch "$TMPDIR/lost"
  echo "PRIVATE KEY $CASE connection reset by peer" >&2
  return 1
}
first_host_wait 82 -n borealis wait --for=jsonpath='{.status.phase}'=Bound pvc/borealis-agent-artifacts
"""
        for case, code, count in (("recovered", 0, 2), ("lost", 82, 3), ("Forbidden", 1, 1),
                                  ("x509:", 1, 1), ("timed out waiting for the condition", 82, 1)):
            with self.subTest(case=case), tempfile.TemporaryDirectory() as temp:
                p = subprocess.run(["bash", "-c", script], cwd=ROOT, capture_output=True, timeout=10,
                                   env={"PATH": os.environ["PATH"], "CASE": case, "TMPDIR": temp})
                self.assertEqual(p.returncode, code)
                self.assertNotIn(b"PRIVATE KEY", p.stdout + p.stderr)
                calls = (Path(temp) / "calls").read_text().splitlines()
                self.assertEqual(len(calls), count)
                for i, call in enumerate(calls):
                    self.assertTrue(call.startswith("-n borealis wait "))
                    if i:
                        self.assertLess(int(call.split("--timeout=")[1][:-1]), 300)

    def test_initial_trust_and_readback(self):
        with tempfile.TemporaryDirectory() as base:
            root = Path(base)
            cli = root / "k3s"
            cli.write_text(KUBE)
            cli.chmod(0o700)
            (root / "initial-04.json").touch()

            def run(*args, ok=True, allocation="b"):
                p = subprocess.run(["bash", "-c", SCRIPT, "test", *args], cwd=ROOT, capture_output=True, timeout=40,
                                   env={"PATH": base + os.pathsep + os.environ["PATH"], "TMPDIR": base,
                                        "BOREALIS_ENGINE_LIBRARY_MODE": "1", "BOREALIS_FIRST_HOST_ALLOCATION": allocation*64})
                self.assertNotIn(b"PRIVATE KEY", p.stdout + p.stderr)
                self.assertEqual(ok, p.returncode == 0, p.stderr[:300])
                self.assertFalse((root / "unexpected").exists())

            run()
            edge = root / "borealis-local-edge-serving"
            self.assertEqual(set(json.loads(edge.read_text())["data"]), {"ca.crt", "tls.crt", "tls.key"})
            publisher = root / "borealis-agent-publisher"
            self.assertFalse(publisher.exists())
            claim = root / "borealis-agent-artifacts"
            claim.unlink()  # Prior interruption before submitting this create.
            run()
            run(allocation="c", ok=False)
            original = claim.read_bytes()
            foreign = json.loads(original)
            foreign["spec"]["dataSource"] = {"name": "unrelated"}
            claim.write_text(json.dumps(foreign))
            run(ok=False)
            self.assertEqual(json.loads(claim.read_text()), foreign)
            claim.write_bytes(original)
            publisher.write_text("{}")
            run(ok=False)
            publisher.unlink()
            (root / "initial-05.json").touch()
            run(ok=False)
            run("verify")
            trust = root / "borealis-aegis-trust"
            trust.write_text(trust.read_text().replace("BEGIN CERTIFICATE", "UNAUTHORIZED"))
            run("verify", ok=False)
            trust.unlink()
            run("verify", ok=False)
            self.assertFalse(trust.exists())
