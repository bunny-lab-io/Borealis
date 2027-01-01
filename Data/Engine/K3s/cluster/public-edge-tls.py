#!/usr/bin/env python3
"""Validate, adopt and publish the clustered serving certificates for Traefik."""

import base64
import datetime
import http.client
import ssl
import json
import os
import pathlib
import re
import stat
import subprocess
import sys
from urllib.parse import urlsplit

NAMESPACE = "borealis-public-edge"
SECRET = "borealis-public-edge-tls"
LOCAL_SECRET = "borealis-local-edge-serving"
CONVERSION_CONFIG = pathlib.Path("/etc/rancher/k3s/config.yaml.d/30-borealis-cluster.yaml")
ACME = pathlib.Path("/opt/Borealis/Engine/Services/traefik-edge/state/acme.json")


def openssl(args, data, *, pass_fds=()):
    result = subprocess.run(
        ["openssl", *args], input=data, stdout=subprocess.PIPE,
        stderr=subprocess.DEVNULL, pass_fds=pass_fds, timeout=15, check=False,
    )
    if result.returncode:
        raise ValueError("certificate, hostname, trust chain or leaf key validation failed")
    return result.stdout


def validate_pair(leaf, key):
    if len(key) > 16384 or not re.fullmatch(rb"\s*-----BEGIN ((?:EC |RSA )?PRIVATE KEY)-----\s+[a-zA-Z0-9+/=\s]+-----END \1-----\s*", key):
        raise ValueError("expected exactly one leaf private key")
    if openssl(["x509", "-pubkey", "-noout"], leaf) != openssl(["pkey", "-pubout", "-passin", "pass:"], key):
        raise ValueError("leaf and private key do not match")


def validate(chain, key, hostname):
    if len(chain) > 65536 or len(key) > 16384 or not chain or not key:
        raise ValueError("unexpected public TLS material size")
    certs = re.findall(rb"-----BEGIN CERTIFICATE-----[^-]+-----END CERTIFICATE-----", chain)
    if not certs or re.sub(rb"\s", b"", chain) != re.sub(rb"\s", b"", b"".join(certs)):
        raise ValueError("invalid public PEM certificate chain")
    validate_pair(certs[0], key)
    # OpenSSL requires a separate input for intermediates. Only public certificates enter this fd.
    with os.fdopen(os.memfd_create("borealis-public-intermediates"), "w+b") as bundle:
        bundle.write(b"\n".join(certs[1:]))
        bundle.seek(0)
        args = ["verify", "-purpose", "sslserver", "-verify_hostname", hostname]
        if len(certs) > 1:
            args += ["-untrusted", f"/proc/self/fd/{bundle.fileno()}"]
        openssl(args, certs[0], pass_fds=(bundle.fileno(),))


class LocalTLSError(ValueError):
    """Fixed, operator-safe Local trust diagnostic."""


def local_pem(pem):
    if len(pem) > 16384 or not re.fullmatch(
            rb"\s*-----BEGIN CERTIFICATE-----\s+[a-zA-Z0-9+/=\s]+-----END CERTIFICATE-----\s*", pem):
        raise LocalTLSError("expected one Local certificate")


def read_local_file(path):
    with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb") as stream:
        info = os.fstat(stream.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1:
            raise LocalTLSError("unexpected Local serving file type")
        value = stream.read(16385)
        if len(value) > 16384:
            raise LocalTLSError("Local serving file exceeds size limit")
        return value


def local_leaf(leaf, key, ca, hosts):
    local_pem(leaf)
    local_pem(ca)
    if b"CA:FALSE" not in openssl(["x509", "-noout", "-ext", "basicConstraints"], leaf):
        raise LocalTLSError("expected a Local end-entity certificate")
    with os.fdopen(os.memfd_create("borealis-local-trust"), "w+b") as trust:
        trust.write(ca)
        trust.seek(0)
        for host in hosts:
            if not host or len(host) > 253 or not all(re.fullmatch(
                    r"[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?", label) for label in host.split(".")):
                raise LocalTLSError("invalid Local certificate hostname")
            openssl(["verify", "-trusted", f"/proc/self/fd/{trust.fileno()}", "-purpose", "sslserver",
                     "-verify_hostname", host], leaf, pass_fds=(trust.fileno(),))
    if openssl(["x509", "-pubkey", "-noout"], ca) == openssl(["x509", "-pubkey", "-noout"], leaf):
        raise LocalTLSError("Local serving key must be distinct from CA signer")
    validate_pair(leaf, key)


def expiry(cert):
    line = openssl(["x509", "-noout", "-enddate", "-dateopt", "iso_8601"], cert).decode()
    return datetime.datetime.fromisoformat(line.strip().split("=", 1)[1].replace("Z", "+00:00"))


def sync_local(runtime, hosts, *, conversion, verify_only=False):
    raw = kubectl("get", "-n", "borealis", "secret/" + LOCAL_SECRET, "--ignore-not-found", "-o", "json")
    existing = json.loads(raw) if raw.strip() else None
    if verify_only:
        # A prepared target can corroborate the serving identity, never
        # repair it, export an issuer key or change backup routing.
        if not existing or existing.get("type") != "kubernetes.io/tls" or "ca.crt" not in existing.get("data", {}):
            raise LocalTLSError("complete shared Local serving identity required")
        anchors = [v.split(b"=", 1)[1] for v in runtime.read_bytes().splitlines()
                   if v.startswith(b"BOREALIS_AGENT_ENGINE_CA_PEM_B64=")]
        if len(anchors) != 1 or base64.b64decode(anchors[0], validate=True).strip() != base64.b64decode(
                existing["data"]["ca.crt"], validate=True).strip():
            raise LocalTLSError("shared Local serving identity has a different root")
    # Only the original conversion writes the root-owned cluster-init config.
    # Joined servers use their admission configuration instead.
    founder = not verify_only and (conversion or (CONVERSION_CONFIG.is_file()
                             and CONVERSION_CONFIG.stat().st_uid == os.geteuid()
                             and b"cluster-init: true" in read_local_file(CONVERSION_CONFIG).splitlines()))
    if not existing and not founder:
        raise LocalTLSError("shared Local certificate missing; seed it from the original Engine")
    if existing and existing.get("type") != "kubernetes.io/tls":
        raise LocalTLSError("unexpected Local serving Secret type")
    data = existing["data"] if existing else {}
    if "ca.crt" in data:
        ca = base64.b64decode(data["ca.crt"], validate=True)
    else:
        # The already-deployed API distributes this public root to installers.
        encoded = kubectl("get", "-n", "borealis", "secret/borealis-api-backend-runtime-env",
                          "-o", "jsonpath={.data.BOREALIS_AGENT_ENGINE_CA_PEM_B64}")
        ca = base64.b64decode(base64.b64decode(encoded, validate=True), validate=True)
    local_pem(ca)
    state = runtime.parent.parent / "Services/traefik-edge/state"
    ca_path = state / "local-ca/borealis-local-ca.pem"
    issuer = founder and ca_path.is_file() and read_local_file(ca_path).strip() == ca.strip()
    if not existing and not issuer:
        raise LocalTLSError("original Local CA required to seed serving certificate")
    current = base64.b64decode(data["tls.crt"], validate=True) if existing else None
    leaf = current
    if issuer:
        candidate = read_local_file(state / "local-certs/traefik-local-leaf.pem")
        if not existing or (candidate != current and expiry(candidate) >= expiry(current)):
            leaf = candidate
    if current is not None and leaf == current:
        key = base64.b64decode(data["tls.key"], validate=True)
    else:
        key = read_local_file(state / "local-certs/traefik-local-leaf.key")
    local_leaf(leaf, key, ca, hosts)
    if existing and leaf == current and "ca.crt" in data:
        return issuer
    if existing and leaf != current and "ca.crt" not in data:
        # A legacy repair has no separate CA field. Prove its previous
        # serving identity against the installed Agent root before adoption.
        with os.fdopen(os.memfd_create("borealis-local-legacy-root"), "w+b") as trust:
            trust.write(ca)
            trust.seek(0)
            openssl(["verify", "-trusted", f"/proc/self/fd/{trust.fileno()}", "-no_check_time",
                     "-purpose", "sslserver"], current, pass_fds=(trust.fileno(),))
    metadata = existing["metadata"].copy() if existing else {"name": LOCAL_SECRET, "namespace": "borealis"}
    if existing and not metadata.get("resourceVersion"):
        raise LocalTLSError("missing version on Local serving Secret")
    manifest = {"apiVersion": "v1", "kind": "Secret", "type": "kubernetes.io/tls", "metadata": metadata,
                "data": {k: base64.b64encode(v).decode() for k, v in (
                    ("ca.crt", ca), ("tls.crt", leaf), ("tls.key", key))}}
    kubectl("replace" if existing else "create", "-f", "-", data=json.dumps(manifest).encode())
    return issuer


def leaf_from_acme(path, hostname):
    with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb") as stream:
        props = os.fstat(stream.fileno())
        if (not stat.S_ISREG(props.st_mode) or stat.S_IMODE(props.st_mode) != 0o600
                or props.st_nlink != 1 or props.st_uid not in {0, int(os.environ.get("BOREALIS_ENGINE_RUNTIME_UID", "64646"))}):
            raise ValueError("unexpected ACME file custody")
        raw = stream.read(1024 * 1024 + 1)
        if len(raw) > 1024 * 1024:
            raise ValueError("oversized ACME state")
    entries = json.loads(raw)["letsencrypt"]["Certificates"]
    matches = [entry for entry in entries if entry["domain"]["main"] == hostname]
    if len(matches) != 1:
        raise ValueError("expected one existing public certificate for the FQDN")
    row = matches[0]
    validate(base64.b64decode(row["certificate"], validate=True), base64.b64decode(row["key"], validate=True), hostname)
    return {"tls.crt": row["certificate"], "tls.key": row["key"]}


def kubectl(*args, data=None):
    result = subprocess.run(
        ["k3s", "kubectl", "--request-timeout=15s", *args],
        input=data, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=25, check=False,
    )
    if result.returncode:
        raise RuntimeError(f"cluster public TLS Kubernetes {args[0]} failed (exit {result.returncode})")
    return result.stdout


def check_hostname(hostname):
    if not re.fullmatch(r"(?=.{1,253}$)(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?", hostname):
        raise ValueError("expected a canonical public FQDN")


def seed(hostname, aliases=()):
    check_hostname(hostname)
    existing = kubectl("get", "-n", NAMESPACE, "secret/" + SECRET, "--ignore-not-found", "-o", "json")
    if existing.strip():
        obj = json.loads(existing)
        if obj.get("type") != "kubernetes.io/tls":
            raise ValueError("existing public edge Secret has unexpected type")
        for host in (hostname, *aliases):
            validate(base64.b64decode(obj["data"]["tls.crt"], validate=True), base64.b64decode(obj["data"]["tls.key"], validate=True), host)
        return
    data = leaf_from_acme(ACME, hostname)
    for host in aliases:
        validate(base64.b64decode(data["tls.crt"]), base64.b64decode(data["tls.key"]), host)
    manifest = {"apiVersion": "v1", "kind": "Secret", "type": "kubernetes.io/tls",
                "metadata": {"name": SECRET, "namespace": NAMESPACE}, "data": data}
    kubectl("create", "-f", "-", data=json.dumps(manifest).encode())


def apply(obj):
    kubectl("apply", "--server-side", "--field-manager=borealis-public-edge", "-f", "-", data=json.dumps(obj).encode())


def check_http(host):
    connection = http.client.HTTPConnection(host, 80, timeout=10)
    try:
        connection.request("GET", "/api/auth/me")
        result = connection.getresponse()
        location = urlsplit(result.getheader("Location", ""))
        if result.status not in (301, 302, 307, 308) or location.scheme != "https" or location.hostname != host:
            raise ValueError("public HTTP must redirect ordinary requests to HTTPS on the Engine hostname")
    finally:
        connection.close()


def verify_ready(hosts):
    cert = json.loads(kubectl("get", "-n", NAMESPACE, "certificate/" + SECRET, "-o", "json"))
    if not any(c["type"] == "Ready" and c["status"] == "True"
               and c.get("observedGeneration") == cert["metadata"]["generation"]
               for c in cert.get("status", {}).get("conditions", [])):
        raise ValueError("cluster public Certificate has not completed issuance")
    if cert["spec"]["secretName"] != SECRET or cert["spec"]["dnsNames"] != hosts:
        raise ValueError("unexpected cluster public Certificate names")
    pem = base64.b64decode(kubectl("get", "-n", NAMESPACE, "secret/" + SECRET,
                                   "-o", "jsonpath={.data.tls\\.crt}"), validate=True)
    leaf = ssl.PEM_cert_to_DER_cert(pem.split(b"-----END CERTIFICATE-----", 1)[0].decode() + "-----END CERTIFICATE-----")
    for host in hosts:
        check_http(host)
        connection = http.client.HTTPSConnection(host, 443, timeout=10, context=ssl.create_default_context())
        try:
            connection.connect()
            if connection.sock.getpeercert(binary_form=True) != leaf:
                raise ValueError("public VIP is serving a different certificate")
        finally:
            connection.close()


def configured_hosts(fields):
    primary = fields["BOREALIS_PUBLIC_HOSTNAME"].strip()
    if not primary:
        raise ValueError("missing primary HTTPS hostname")
    aliases = fields.get("BOREALIS_PUBLIC_HOSTNAME_ALIASES", "").split(",")
    return list(dict.fromkeys([primary, *(alias.strip() for alias in aliases if alias.strip())]))


def configure(runtime, action, node=None):
    if action in ("check-local", "verify-local-peer"):
        # Immutable candidate manifests can live apart from Engine/Deploy.
        # Names must come from the same runtime Secret the edge Pod consumes.
        env = json.loads(kubectl("get", "-n", "borealis", "secret/borealis-traefik-edge-runtime-env", "-o", "json"))["data"]
        fields = {name: base64.b64decode(env.get(name, ""), validate=True).decode()
                  for name in ("BOREALIS_PUBLIC_HOSTNAME", "BOREALIS_PUBLIC_HOSTNAME_ALIASES")}
        if sync_local(runtime, configured_hosts(fields), conversion=False, verify_only=action == "verify-local-peer"):
            # Only the original issuer can export the paired signing key.
            if not node or not re.fullmatch(r"[a-z0-9][a-z0-9.-]{0,61}[a-z0-9]|[a-z0-9]", node):
                raise LocalTLSError("original Engine name required for backup routing")
            apply({"apiVersion": "v1", "kind": "Service",
                   "metadata": {"name": "local-backup", "namespace": "borealis"},
                   "spec": {"selector": {"app.kubernetes.io/name": "api-backend",
                                         "borealis.io/engine-node": node,
                                         "borealis.io/node-workload": "true",
                                         "borealis.io/traffic-state": "active",
                                         "borealis.io/update-candidate": "false"},
                            "ports": [{"name": "http", "port": 5001, "targetPort": "http"}]}})
        return
    fields = {}
    for line in runtime.read_text().splitlines():
        name, _, value = line.partition("=")
        if name in {"BOREALIS_ENGINE_NETWORK_MODE", "BOREALIS_PUBLIC_HOSTNAME", "BOREALIS_PUBLIC_HOSTNAME_ALIASES", "BOREALIS_ACME_EMAIL"}:
            fields[name] = value
    if fields["BOREALIS_ENGINE_NETWORK_MODE"] == "local":
        if action == "seed-local":
            sync_local(runtime, configured_hosts(fields), conversion=True)
        return
    if fields["BOREALIS_ENGINE_NETWORK_MODE"] != "public":
        raise ValueError("unknown network mode")
    if action == "seed-local":
        return
    hosts = configured_hosts(fields)
    hostname = hosts[0]
    for host in hosts:
        check_hostname(host)
    if action == "verify":
        verify_ready(hosts)
        return
    email = fields["BOREALIS_ACME_EMAIL"]
    if not email or "@" not in email:
        raise ValueError("missing approved ACME contact")
    apply({"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": NAMESPACE}})
    # The service account may only read the dedicated serving/solver namespace.
    # ClusterIssuer account Secrets are managed in cert-manager's own namespace.
    access = pathlib.Path(__file__).with_name("public-edge-reader.yaml")
    kubectl("apply", "--server-side", "--field-manager=borealis-public-edge", "-f", "-", data=access.read_bytes())
    seed(hostname, hosts[1:])
    annotation = {"kubernetes.io/ingress.class": "borealis-public-edge"}
    apply({"apiVersion": "networking.k8s.io/v1", "kind": "Ingress",
           "metadata": {"name": SECRET, "namespace": NAMESPACE, "annotations": annotation},
           "spec": {"tls": [{"hosts": hosts, "secretName": SECRET}], "rules": [{"host": host} for host in hosts]}})
    if action == "prepare":
        return
    staging = action == "staging"
    suffix = "-staging" if staging else ""
    issuer = "borealis-public-edge" + suffix
    directory = "https://acme-" + ("staging-" if staging else "") + "v02.api.letsencrypt.org/directory"
    solver = {"selector": {"dnsNames": hosts}, "http01": {"ingress": {
        "class": "borealis-public-edge", "serviceType": "ClusterIP",
        "ingressTemplate": {"metadata": {"annotations": {
            "traefik.ingress.kubernetes.io/router.entrypoints": "web,borealis-http01",
            "traefik.ingress.kubernetes.io/router.priority": "10000",
        }}},
    }}}
    apply({"apiVersion": "cert-manager.io/v1", "kind": "ClusterIssuer", "metadata": {"name": issuer},
           "spec": {"acme": {"email": email, "server": directory, "privateKeySecretRef": {"name": issuer + "-account"},
                             "solvers": [solver]}}})
    apply({"apiVersion": "cert-manager.io/v1", "kind": "Certificate", "metadata": {"name": SECRET + suffix, "namespace": NAMESPACE},
           "spec": {"dnsNames": hosts, "secretName": SECRET + suffix, "issuerRef": {"group": "cert-manager.io", "kind": "ClusterIssuer", "name": issuer},
                    "privateKey": {"algorithm": "ECDSA", "size": 256, "rotationPolicy": "Always"}}})


if __name__ == "__main__":
    try:
        if len(sys.argv) < 2 or len(sys.argv) != (4 if sys.argv[1] in ("check-local", "verify-local-peer") else 3) or sys.argv[1] not in ("seed-local", "check-local", "verify-local-peer", "prepare", "configure", "staging", "verify"):
            raise ValueError("expected configure or staging and the Engine runtime environment path")
        configure(pathlib.Path(sys.argv[2]), sys.argv[1], *sys.argv[3:])
    except LocalTLSError as exc:
        sys.exit(f"Cluster Local HTTPS: {exc}")
    except (KeyError, TypeError, ValueError, OSError, RuntimeError, subprocess.SubprocessError):
        sys.exit("Could not establish clustered edge certificate configuration. For Local mode, verify the original Engine CA, serving pair and configured names.")
