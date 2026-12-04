#!/usr/bin/env python3
"""Validate, adopt and publish the clustered public serving certificate for Traefik."""

import base64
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
ACME = pathlib.Path("/opt/Borealis/Engine/Services/traefik-edge/state/acme.json")


def openssl(args, data, *, pass_fds=()):
    result = subprocess.run(
        ["openssl", *args], input=data, stdout=subprocess.PIPE,
        stderr=subprocess.DEVNULL, pass_fds=pass_fds, timeout=15, check=False,
    )
    if result.returncode:
        raise ValueError("public certificate, hostname, trust chain or leaf key validation failed")
    return result.stdout


def validate(chain, key, hostname):
    if len(chain) > 65536 or len(key) > 16384 or not chain or not key:
        raise ValueError("unexpected public TLS material size")
    certs = re.findall(rb"-----BEGIN CERTIFICATE-----[^-]+-----END CERTIFICATE-----", chain)
    if not certs or re.sub(rb"\s", b"", chain) != re.sub(rb"\s", b"", b"".join(certs)):
        raise ValueError("invalid public PEM certificate chain")
    if not re.fullmatch(rb"\s*-----BEGIN ((?:EC |RSA )?PRIVATE KEY)-----\s+[a-zA-Z0-9+/=\s]+-----END \1-----\s*", key):
        raise ValueError("expected exactly one leaf private key")
    if openssl(["x509", "-pubkey", "-noout"], certs[0]) != openssl(["pkey", "-pubout", "-passin", "pass:"], key):
        raise ValueError("public leaf and private key do not match")
    # OpenSSL requires a separate input for intermediates. Only public certificates enter this fd.
    with os.fdopen(os.memfd_create("borealis-public-intermediates"), "w+b") as bundle:
        bundle.write(b"\n".join(certs[1:]))
        bundle.seek(0)
        args = ["verify", "-purpose", "sslserver", "-verify_hostname", hostname]
        if len(certs) > 1:
            args += ["-untrusted", f"/proc/self/fd/{bundle.fileno()}"]
        openssl(args, certs[0], pass_fds=(bundle.fileno(),))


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


def configure(runtime, action):
    fields = {}
    for line in runtime.read_text().splitlines():
        name, _, value = line.partition("=")
        if name in {"BOREALIS_ENGINE_NETWORK_MODE", "BOREALIS_PUBLIC_HOSTNAME", "BOREALIS_PUBLIC_HOSTNAME_ALIASES", "BOREALIS_ACME_EMAIL"}:
            fields[name] = value
    if fields["BOREALIS_ENGINE_NETWORK_MODE"] == "local":
        return
    if fields["BOREALIS_ENGINE_NETWORK_MODE"] != "public":
        raise ValueError("unknown network mode")
    hostname = fields["BOREALIS_PUBLIC_HOSTNAME"]
    hosts = list(dict.fromkeys([hostname, *(x.strip() for x in fields.get("BOREALIS_PUBLIC_HOSTNAME_ALIASES", "").split(",") if x.strip())]))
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
        if len(sys.argv) != 3 or sys.argv[1] not in ("prepare", "configure", "staging", "verify"):
            raise ValueError("expected configure or staging and the Engine runtime environment path")
        configure(pathlib.Path(sys.argv[2]), sys.argv[1])
    except (KeyError, TypeError, ValueError, OSError, RuntimeError, subprocess.SubprocessError):
        sys.exit("Could not establish clustered public edge certificate configuration. Existing serving material was preserved.")
