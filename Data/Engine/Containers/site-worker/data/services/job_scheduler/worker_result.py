"""Report Agent results and open approved shells through the verified cluster VIP."""

from __future__ import annotations

import http.client
import ipaddress
import json
import os
import socket
import ssl
from pathlib import Path

from urllib3 import HTTPSConnectionPool

from .worker_admission import AdmissionError, wire_operation


_CA_FILE = "/var/run/borealis/worker-edge-ca/ca.crt"
_TOKEN_FILE = Path("/var/run/borealis/worker-vip-identity/token")


def report_agent_result(receipt, site, pod, generation, agent_guid):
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
    vip, hostname, trust, token = _edge_identity()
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


def _edge_identity():
    vip = str(ipaddress.IPv4Address(os.environ["BOREALIS_CLUSTER_EDGE_VIP"]))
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


def connect_approved_shell(ticket, pod_uid, approval, timeout):
    """Upgrade only the admitted shell. Leave Agent frames on the TLS socket."""
    vip, hostname, trust, token = _edge_identity()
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
