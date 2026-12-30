"""Report Agent results and open approved shells through the verified cluster VIP."""

from __future__ import annotations

import hashlib
import http.client
import ipaddress
import json
import os
import secrets
import socket
import ssl
import time
from pathlib import Path

from urllib3 import HTTPSConnectionPool

from .worker_admission import AdmissionError, wire_operation, _integer, _json, _object


_CA_FILE = "/var/run/borealis/worker-edge-ca/ca.crt"
_TOKEN_FILE = Path("/var/run/borealis/worker-vip-identity/token")


def report_agent_result(receipt, site, pod, generation, agent_guid, protected=False):
    """Only an authenticated, operation-specific reply permits legacy handling."""
    operation = wire_operation(receipt["context"]["worker_operation"])
    job = receipt.get("job_id")
    if type(generation) is not int or generation < 1 or type(job) is not int or job < 1:
        raise AdmissionError("worker_result_registration_missing")
    if receipt.get("status") not in ("Completed", "Failed", "Skipped") or not all(
        isinstance(receipt.get(key), str) and len(receipt[key].encode("utf-8")) <= 256 * 1024
        for key in ("stdout", "stderr")
    ):
        raise AdmissionError("worker_receipt_invalid")
    body = json.dumps({
        "site_id": site, "pod_uid": pod, "generation": generation, "agent_guid": agent_guid,
        "job_id": job, "token": operation["token"], "status": receipt["status"],
        "stdout": receipt["stdout"], "stderr": receipt["stderr"],
    }, ensure_ascii=False).encode("utf-8")
    vip, hostname, trust, token = _edge_identity(protected)
    with HTTPSConnectionPool(vip, 443, ssl_context=trust, assert_hostname=hostname, server_hostname=hostname) as pool:
        response = pool.request(
            "POST", "/api/internal/job-scheduler/agent-result", body=body, timeout=12,
            headers={"Host": hostname, "Content-Type": "application/json", "Authorization": "Bearer " + token},
            redirect=False, retries=False, preload_content=False,
        )
        try:
            raw = response.read(1025)
            if len(raw) > 1024:
                raise AdmissionError("worker_result_reply_invalid")
            reply = json.loads(raw)
        finally:
            response.close()
    if response.status == 409 and reply == {"error": "operation_specific_receipt"}:
        return None
    ack = {"status": "committed", "worker_operation": operation, "job_id": job}
    if response.status == 200 and isinstance(reply, dict) and type(reply.get("job_id")) is int:
        if wire_operation(reply.get("worker_operation")) == operation and reply == ack:
            return ack
    if response.status == 202 and reply == {"status": "pending"}:
        return {"status": "pending"}
    raise AdmissionError("worker_result_uncommitted")


def _edge_identity(protected=False):
    address = os.environ.get("BOREALIS_CLUSTER_EDGE_VIP", "")
    if protected:
        direct = os.environ.get("BOREALIS_ENGINE_DIRECT_EDGE_IP", "")
        if bool(address) == bool(direct):
            raise AdmissionError("worker_result_tls_unavailable")
        address = address or direct
    ip = ipaddress.IPv4Address(address)
    if protected and (ip.is_loopback or ip.is_multicast or ip.is_unspecified or ip.is_reserved or ip.is_link_local):
        raise AdmissionError("worker_result_tls_unavailable")
    vip = str(ip)
    hostname = os.environ["BOREALIS_PUBLIC_HOSTNAME"]
    mode = os.environ["BOREALIS_ENGINE_NETWORK_MODE"].lower()
    if mode not in {"local", "public"} or not hostname:
        raise AdmissionError("worker_result_tls_unavailable")
    ca = _CA_FILE if mode == "local" else None
    trust = ssl.create_default_context(cafile=ca)
    trust.minimum_version = ssl.TLSVersion.TLSv1_2
    token = _TOKEN_FILE.read_text("ascii").strip()
    if not token or not token.isascii() or any(c.isspace() for c in token + hostname):
        raise AdmissionError("worker_identity_unavailable")
    return vip, hostname, trust, token


def verify_worker_effect(_conn, installation, effect, proof):
    """Private Worker transport. The existing SQL owner is the only issuer.
    No row lookup or registration lock is acquired by this call. Never send
    ticket or grant material, job data or arbitrary caller-supplied fields.
    """
    scope = {name: proof[name] for name in ("worker_guid", "site_id", "pod_uid", "node_name", "route_generation")}
    scope.update(installation=installation, effect=effect, challenge=proof.get("challenge") or secrets.token_hex(16),
                 kind=proof["kind"] or "", agent_guid=proof["agent_guid"] or "", job_id=proof["job_id"] or 0)
    for name in ("token", "grant_nonce"):
        value = proof[name]
        scope[name + "_sha256"] = hashlib.sha256(value.encode("ascii")).hexdigest() if value else ""
    body = _json(scope).encode("ascii")
    address, hostname, trust, token = _edge_identity(True)
    start = time.monotonic()
    with HTTPSConnectionPool(address, 443, ssl_context=trust, assert_hostname=hostname, server_hostname=hostname) as pool:
        response = pool.request(
            "POST", "/api/internal/job-scheduler/worker-authority", body=body, timeout=2,
            headers={"Host": hostname, "Content-Type": "application/json", "Authorization": "Bearer " + token},
            redirect=False, retries=False, preload_content=False,
        )
        try:
            raw = response.read(1025)
            if response.status != 200 or len(raw) > 1024:
                raise AdmissionError("worker_authority_unavailable")
            permit = _object(raw.decode("utf-8"))
        finally:
            response.close()
    if (time.monotonic() - start >= 2 or set(permit) != {
            "binding", "challenge", "owner", "generation", "epoch", "issued_at_ms", "expires_at_ms"}
            or permit["challenge"] != scope["challenge"] or permit["binding"] != hashlib.sha256(body).hexdigest()
            or not isinstance(permit["owner"], str) or not 0 < len(permit["owner"]) <= 253
            or not all(_integer(permit[k]) for k in ("generation", "epoch", "issued_at_ms", "expires_at_ms"))
            or permit["expires_at_ms"] <= time.time_ns() // 1_000_000
            or permit["expires_at_ms"] - permit["issued_at_ms"] <= (time.monotonic() - start) * 1000):
        raise AdmissionError("worker_authority_unavailable")
    return {"scope": scope, "permit": permit}


def connect_approved_shell(ticket, pod_uid, approval, timeout, protected=False):
    """Upgrade only the admitted shell. Leave Agent frames on the TLS socket."""
    vip, hostname, trust, token = _edge_identity(protected)
    body = json.dumps({"pod_uid": pod_uid, "job_id": ticket.job_id,
                       "token": ticket.token, "approval": approval}).encode("ascii")
    raw = socket.create_connection((vip, 443), timeout=timeout)
    try:
        tls = trust.wrap_socket(raw, server_hostname=hostname)
    except BaseException:
        raw.close()
        raise
    try:
        tls.sendall((
            "POST /api/internal/job-scheduler/worker-shell HTTP/1.1\r\n"
            f"Host: {hostname}\r\nAuthorization: Bearer {token}\r\n"
            "Connection: Upgrade\r\nUpgrade: borealis-shell-v1\r\n"
            "Content-Type: application/json\r\n"
            f"Content-Length: {len(body)}\r\n\r\n"
        ).encode("ascii") + body)
        # Avoid buffering the first Agent message alongside the upgrade headers.
        class HeadersOnly:
            def makefile(self, mode):
                return tls.makefile(mode, buffering=0)

        with http.client.HTTPResponse(HeadersOnly()) as response:
            response.begin()
            if (response.status != 101 or response.getheader("Upgrade", "").lower() != "borealis-shell-v1"
                    or response.getheader("Connection", "").lower() != "upgrade"):
                raise AdmissionError("worker_shell_upgrade_rejected")
        return tls
    except BaseException:
        tls.close()
        raise
