#!/usr/bin/env bash
# Sourced by the authenticated first-host child. No standalone entry point.
# The installer may only create missing prerequisites during slot 4. After
# that, including restart, it may only corroborate the original allocation.
prepare_first_trust() {
  local mode=verify class
  [[ -f "$journal/initial-04.json" && ! -e "$journal/initial-15.json" &&
     "$BOREALIS_FIRST_HOST_ALLOCATION" =~ ^[0-9a-f]{64}$ ]] || return 1
  if [[ $# == 0 && ! -e "$journal/initial-05.json" ]]; then
    mode=create
  elif [[ $# != 1 || $1 != verify ]]; then
    return 1
  fi
  class="$(render_borealis_longhorn_storage_class_manifest borealis-longhorn 1)" || return 1
  k3s_kubectl -n borealis wait --for=condition=Ready certificate/borealis-cluster-ca certificate/borealis-api-aegis-mtls --timeout=5m || return 1
  python3 -IB - "$mode" "$assets" "$RUNTIME_ENV" "$class" "$BOREALIS_FIRST_HOST_ALLOCATION" <<'PY' || return 1
import base64
import json
from pathlib import Path
import runpy
import subprocess
import sys

import yaml

mode, assets, runtime, storage, allocation = sys.argv[1:]
assets, runtime = Path(assets), Path(runtime)
edge = runpy.run_path(str(assets / "public-edge-tls.py"))
layout = runpy.run_path(str(assets / "reconcile-node-workloads.py"))
kubectl = edge["kubectl"]
owner = "engine.borealis.io/initial-owner"


def require(condition):
    if not condition:
        raise ValueError("first-host prerequisite mismatch")


def read(kind, name, ns="borealis"):
    scope = ("-n", ns) if ns else ()
    raw = kubectl("get", *scope, kind.lower() + "/" + name, "--ignore-not-found", "-o", "json")
    if not raw.strip():
        return None
    obj = json.loads(raw)
    m = obj["metadata"]
    require(obj["kind"] == kind and m["name"] == name and m.get("namespace", "") == ns
            and m["uid"] and m["resourceVersion"] and not m.get("deletionTimestamp") and not m.get("ownerReferences"))
    return obj


def establish(obj):
    m = obj["metadata"]
    m.setdefault("annotations", {})[owner] = "sha256:" + allocation
    identity = obj["kind"], m["name"], m.get("namespace", "")
    actual = read(*identity)
    if actual is None and mode == "create":
        try:
            kubectl("create", "-f", "-", data=json.dumps(obj).encode())
        except (RuntimeError, subprocess.TimeoutExpired):
            pass  # Reconcile the exact create-only result before continuing.
        actual = read(*identity)
    require(actual is not None)
    for field in ("labels", "annotations"):
        expected = m.get(field, {})
        require(expected.items() <= actual["metadata"].get(field, {}).items())
    for field, value in obj.items():
        if field == "spec":  # CSI binds volumeName and defaults volumeMode.
            spec = actual["spec"]
            require(not any(spec.get(k) for k in ("dataSource", "dataSourceRef", "selector", "volumeAttributesClassName"))
                    and spec.get("volumeMode") == "Filesystem" and all(spec.get(k) == v for k, v in value.items()))
        elif field != "metadata":
            require(actual.get(field) == value)
    if obj["kind"] == "StorageClass":
        require(not actual.get("mountOptions") and not actual.get("allowedTopologies"))


try:
    # Publisher metadata is optional until a verified archive is published by
    # a serving API. Never synthesize a target or adopt a prior installation.
    require(read("ConfigMap", layout["AGENT_PUBLISHER"]) is None)
    # Reuse the existing local certificate producer and checks, but never
    # invoke sync_local's replace path or transfer the local CA signing key.
    fields = dict(line.split("=", 1) for line in runtime.read_text().splitlines() if "=" in line)
    require(fields["BOREALIS_ENGINE_NETWORK_MODE"] == "local")
    state = runtime.parent.parent / "Services/traefik-edge/state"
    material = {k: edge["read_local_file"](state / v) for k, v in (
        ("ca.crt", "local-ca/borealis-local-ca.pem"),
        ("tls.crt", "local-certs/traefik-local-leaf.pem"),
        ("tls.key", "local-certs/traefik-local-leaf.key"))}
    require(material["ca.crt"] == base64.b64decode(fields["BOREALIS_AGENT_ENGINE_CA_PEM_B64"], validate=True))
    edge["local_leaf"](material["tls.crt"], material["tls.key"], material["ca.crt"], edge["configured_hosts"](fields))
    establish({"apiVersion": "v1", "kind": "Secret", "type": "kubernetes.io/tls",
               "metadata": {"name": edge["LOCAL_SECRET"], "namespace": "borealis"},
               "data": {k: base64.b64encode(v).decode() for k, v in material.items()}})

    # cert-manager owns the Aegis identity. Only read the public CA field.
    certificate = read("Certificate", "borealis-api-aegis-mtls")
    spec = certificate["spec"]
    require(certificate["apiVersion"] == "cert-manager.io/v1"
            and any(c.get("type") == "Ready" and c.get("status") == "True"
                    and c["observedGeneration"] == certificate["metadata"]["generation"]
                    for c in certificate["status"]["conditions"])
            and spec["secretName"] == "borealis-api-aegis-mtls" and spec["issuerRef"]["kind"] == "Issuer"
            and spec["issuerRef"]["name"] == "borealis-cluster-ca")
    ca = base64.b64decode(kubectl("-n", "borealis", "get", "secret/borealis-api-aegis-mtls",
                                 "-o", r"jsonpath={.data.ca\.crt}"), validate=True)
    edge["local_pem"](ca)
    if mode == "create":
        layout["ensure_aegis_trust_bundle"]()
    trust = read("ConfigMap", layout["AEGIS_TRUST_CONFIGMAP"])
    require(trust["data"] == {"ca-bundle.crt": ca.decode("ascii")} and not trust.get("binaryData"))

    # Existing shared archive policy, without applying generic workloads.
    # The native pre-seal reader verifies the independent PV/CSI binding.
    establish(yaml.safe_load(storage))
    claim, = (o for o in yaml.safe_load_all((assets / "application-availability.yaml").read_bytes())
              if o["kind"] == "PersistentVolumeClaim")
    require(claim["metadata"]["name"] == "borealis-agent-artifacts" and claim["metadata"]["namespace"] == "borealis"
            and claim["spec"]["storageClassName"] == "borealis-longhorn")
    establish(claim)
except Exception:
    sys.exit("first-host trust or storage prerequisite unavailable or inconsistent")
PY
  k3s_kubectl -n borealis wait --for=jsonpath='{.status.phase}'=Bound pvc/borealis-agent-artifacts --timeout=5m
}
