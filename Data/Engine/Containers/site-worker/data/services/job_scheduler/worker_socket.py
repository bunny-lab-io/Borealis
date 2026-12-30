"""Site-worker Socket.IO runtime for Agent remote-operation channels."""

from __future__ import annotations

import importlib
import importlib.util
import ipaddress
import copy
import base64
import json
import logging
import os
import re
import socket
import tempfile
import threading
import time
from contextlib import closing, contextmanager
from pathlib import Path
from typing import Any, Callable, Dict, Mapping, NamedTuple, Optional

import jwt
import psycopg
import requests
from flask import Flask, after_this_request, jsonify, request, send_file
from flask_socketio import SocketIO
from sqlalchemy.exc import OperationalError as PoolOperationalError
from werkzeug.wsgi import ClosingIterator

from Data.Engine.auth import device_purge_state, jwt_service as jwt_service_module
from Data.Engine.auth.guid_utils import normalize_guid
from Data.Engine.config import WIREGUARD_ENGINE_VIRTUAL_IP, WIREGUARD_PEER_NETWORK
from Data.Engine.db import dbapi as sqlite3
from .worker_result import connect_approved_shell, report_agent_result
from .worker_admission import AdmissionError, AdmissionTicket, WorkerAdmission, WorkerExpansionGuard, wire_operation, _object
from Data.Engine.services.remote_files.transfers import (
    FILE_TRANSFER_SESSION_TTL_SECONDS,
    FileTransferStore,
    _manifest_has_only_empty_files,
    _normalize_text as _normalize_file_text,
    _normalize_transfer_entries,
    _sanitize_upload_name,
    _transfer_status_snapshot,
    _upload_manifest_from_form,
)
from Data.Engine.services.WebSocket.vpn_shell import (
    _CONNECT_TIMEOUT_SECONDS,
    _CONNECT_WAIT_WINDOW_SECONDS,
    _RETRY_DELAY_SECONDS,
    ShellSession,
    _configure_tcp_socket,
    _cooperative_sleep,
)
from Data.Engine.services.activity_history import (
    normalize_activity_status,
    status_is_terminal,
    update_activity_history_row,
)
from Data.Engine.services.remote_ops.agent_socket_registry import (
    AgentSocketRegistry,
    infer_guid_from_agent_id,
    infer_hostname_from_agent_id,
    normalize_helper_contexts,
    normalize_host_key,
    normalize_service_mode,
)
from Data.Engine.services.remote_ops.sessions import RemoteOpSessionError, verify_remote_op_session
from Data.Engine.services.RemoteDesktop.guacamole_proxy import (
    DEFAULT_GUACD_HOST,
    DEFAULT_GUACD_PORT,
    GUACAMOLE_WS_PATH,
    GuacamoleSessionRegistry,
    normalize_guacamole_image_codec,
    normalize_guacamole_performance_preference,
)
from Data.Engine.services.RemoteDesktop.rfb_probe import (
    VncAuthProbeResult,
    probe_vnc_security,
    vnc_auth_probe_payload,
    wait_for_vnc_auth_ready,
)
from Data.Engine.services.RemoteDesktop.vnc_proxy import VncProxyServer
from Data.Engine.services.job_scheduler.security import INTERNAL_TOKEN_HEADER, matches_internal_token

_EVENTLET_PREPATCH_ENV = "BOREALIS_SITE_WORKER_EVENTLET_PREPATCHED"


def _worker_error_code(error: Exception) -> str:
    # Return our literal, never exception text, args, or chained diagnostics.
    # Unknown failures retain the same response shape without exposing internals.
    for code in (
        "upload_files_required",
        "upload_manifest_mismatch",
        "worker_activity_missing",
        "worker_admission_invalid",
        "worker_authority_unavailable",
        "worker_admission_storage_bound",
        "worker_admission_unaccounted",
        "worker_capacity_exhausted",
        "worker_currentuser_terminal_unavailable",
        "worker_desktop_terminal_unavailable",
        "worker_dispatch_uncertain",
        "worker_file_content_active",
        "worker_file_transfer_capability_required",
        "worker_file_transfer_custody_missing",
        "worker_file_transfer_identity_mismatch",
        "worker_file_transfer_managed_request_required",
        "worker_file_transfer_sealed",
        "worker_file_transfer_streams_active",
        "worker_file_transfer_terminal_pending",
        "worker_file_upload_identity_invalid",
        "worker_file_upload_identity_required",
        "worker_identity_missing",
        "worker_operation_already_admitted",
        "worker_operation_capability_required",
        "worker_operation_invalid",
        "worker_operation_terminal_unavailable",
        "worker_operation_unsupported",
        "worker_placement_changed",
        "worker_placement_unavailable",
        "worker_preflight_invalid",
        "worker_profile_unavailable",
        "worker_receipt_agent_unregistered",
        "worker_receipt_changed",
        "worker_receipt_conflict",
        "worker_receipt_invalid",
        "worker_receipt_required",
        "worker_receipt_unbound",
        "worker_receipt_ungranted",
        "worker_shell_operation_unbound",
    ):
        if len(error.args) == 1 and type(error.args[0]) is str and error.args[0] == code:
            return code
    return "worker_operation_unavailable"


def _now_ts() -> int:
    return int(time.time())


def _resolve_socketio_async_mode() -> str:
    requested = str(os.environ.get("BOREALIS_SITE_WORKER_SOCKETIO_ASYNC_MODE") or "eventlet").strip().lower() or "eventlet"
    if requested != "eventlet":
        return requested
    if str(os.environ.get(_EVENTLET_PREPATCH_ENV) or "").strip() == "1":
        return "eventlet"
    try:
        if importlib.util.find_spec("engineio.async_drivers.eventlet") is None:
            return "threading"
        importlib.import_module("engineio.async_drivers.eventlet")
        import eventlet  # type: ignore

        eventlet.monkey_patch(thread=False)
        os.environ[_EVENTLET_PREPATCH_ENV] = "1"
        return "eventlet"
    except Exception:
        return "threading"


def _remote_addr() -> str:
    forwarded = (request.headers.get("X-Forwarded-For") or "").strip()
    if forwarded:
        return forwarded.split(",")[0].strip()
    return (request.remote_addr or "").strip()


def _env_float(name: str, fallback: float, minimum: float = 0.0) -> float:
    try:
        value = float(str(os.environ.get(name) or "").strip())
    except Exception:
        value = fallback
    if value < minimum:
        return fallback
    return value


def _normalize_bool(value: Any, default: bool = False) -> bool:
    if isinstance(value, bool):
        return value
    if isinstance(value, (int, float)):
        return bool(value)
    if isinstance(value, str):
        cleaned = value.strip().lower()
        if cleaned in {"1", "true", "yes", "y", "on"}:
            return True
        if cleaned in {"0", "false", "no", "n", "off"}:
            return False
    return default


def _vnc_auth_probe_error(reason: str) -> str:
    normalized = str(reason or "").strip().lower()
    password_missing_markers = (
        "valid password",
        "password enabled",
        "password is set",
    )
    if any(marker in normalized for marker in password_missing_markers):
        return "vnc_password_not_enabled"
    auth_lockout_markers = (
        "too_many_auth_failures",
        "too many",
        "to many",
    )
    if any(marker in normalized for marker in auth_lockout_markers):
        return "vnc_auth_lockout"
    auth_markers = (
        "auth_failed",
        "auth_rejected",
        "rejected",
        "security_type",
        "unsupported_security",
        "vnc_auth_unavailable",
    )
    if any(marker in normalized for marker in auth_markers):
        return "vnc_auth_failed"
    return "vnc_backend_unreachable"


def _vnc_auth_probe_status(error_code: str) -> int:
    if error_code == "vnc_password_not_enabled":
        return 409
    if error_code == "vnc_auth_lockout":
        return 423
    return 503


def _assert_port_available(host: str, port: int) -> None:
    with closing(socket.socket(socket.AF_INET, socket.SOCK_STREAM)) as sock:
        sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        sock.bind((host, int(port)))


class SocketAgentAuthError(Exception):
    def __init__(self, code: str, *, status_code: int = 401) -> None:
        super().__init__(code)
        self.code = code
        self.status_code = status_code


def _normalize_device_security_status(status: Any) -> str:
    return str(status or "active").strip().lower() or "active"


def _assert_device_worker_allowed(status: Any) -> None:
    status_norm = _normalize_device_security_status(status)
    if status_norm in {"revoked", "decommissioned"}:
        raise SocketAgentAuthError("device_revoked", status_code=403)
    if status_norm not in {"active", "online"}:
        raise SocketAgentAuthError("device_quarantined", status_code=403)


def _bearer_token() -> str:
    auth_header = request.headers.get("Authorization", "")
    if not auth_header.startswith("Bearer "):
        return ""
    return auth_header[len("Bearer ") :].strip()


def _authenticate_socket_agent(
    *,
    db_conn_factory: Callable[[], sqlite3.Connection],
    jwt_service: Any,
    worker_site_id: int,
    agent_id: str,
) -> Dict[str, Any]:
    token = _bearer_token()
    if not token:
        raise SocketAgentAuthError("missing_authorization")
    try:
        claims = jwt_service.decode(token)
    except jwt.ExpiredSignatureError:
        raise SocketAgentAuthError("token_expired")
    except Exception:
        raise SocketAgentAuthError("invalid_token")

    guid = normalize_guid(str(claims.get("guid") or "").strip())
    fingerprint = str(claims.get("ssl_key_fingerprint") or "").lower().strip()
    try:
        token_version = int(claims.get("token_version") or 0)
    except Exception:
        token_version = 0
    if not guid or not fingerprint or token_version <= 0:
        raise SocketAgentAuthError("invalid_claims")

    agent_guid = normalize_guid(infer_guid_from_agent_id(agent_id))
    if agent_guid and agent_guid != guid:
        raise SocketAgentAuthError("agent_id_guid_mismatch", status_code=403)

    with closing(db_conn_factory()) as conn:
        cur = conn.cursor()
        required_token_version = device_purge_state.get_required_token_version(cur, guid)
        if required_token_version is not None and token_version < required_token_version:
            raise SocketAgentAuthError("device_purged")
        cur.execute(
            """
            SELECT d.guid, d.ssl_key_fingerprint, d.token_version, d.status, d.hostname, ds.site_id
              FROM devices AS d
         LEFT JOIN device_sites AS ds ON ds.device_hostname = d.hostname
             WHERE UPPER(d.guid) = ?
            """,
            (guid,),
        )
        rows = cur.fetchall()
    row = None
    for candidate in rows or []:
        if normalize_guid(candidate[0]) == guid:
            row = candidate
            break
    if row is None and rows:
        row = rows[0]
    if row is None:
        raise SocketAgentAuthError("device_not_found", status_code=404)
    stored_guid, stored_fingerprint, stored_version, status, hostname, site_id = row
    if normalize_guid(stored_guid) != guid:
        raise SocketAgentAuthError("device_mismatch")
    if str(stored_fingerprint or "").lower().strip() != fingerprint:
        raise SocketAgentAuthError("fingerprint_mismatch", status_code=403)
    if int(stored_version or 0) != token_version:
        raise SocketAgentAuthError("token_version_mismatch", status_code=403)
    _assert_device_worker_allowed(status)
    try:
        device_site_id = int(site_id) if site_id is not None else 0
    except Exception:
        device_site_id = 0
    if device_site_id <= 0:
        raise SocketAgentAuthError("device_site_unassigned", status_code=403)
    if int(worker_site_id or 0) != device_site_id:
        raise SocketAgentAuthError("device_site_mismatch", status_code=403)
    return {
        "guid": guid,
        "hostname": str(hostname or ""),
        "site_id": device_site_id,
        "claims": claims,
    }


_VNC_EVENTS = {"vnc_start", "vnc_stop", "vnc_refresh", "vnc_credential_request"}
_MAINTENANCE_EVENTS = {"patch_install_request", "agent_maintenance_request"}
_TRACKED_HOST_EVENTS = _VNC_EVENTS | _MAINTENANCE_EVENTS | {
    "quick_job_run", "service_control_action", "software_inventory_refresh_request",
    "patch_inventory_refresh_request", "process_management_request", "registry_management_request",
    "file_management_request", "remote_shell_restart",
    "patch_policy_enforcement_request",
    "rdp_start",
}
_PASSIVE_HOST_EVENTS = {
    "vpn_tunnel_start", "vpn_tunnel_stop", "vpn_tunnel_activity",
}


class ShellPeer(NamedTuple):
    address: str
    tunnel_id: str
    public_key: str


class SiteWorkerSocketRuntime:
    def __init__(
        self,
        *,
        worker_guid: str,
        site_id: int,
        host: str,
        port: int,
        guacamole_host: str = "127.0.0.1",
        guacamole_port: int = 0,
        internal_bearer: str = "",
        internal_api_base_url: str = "",
        db_conn_factory: Callable[[], sqlite3.Connection],
        logger: logging.Logger,
        service_log: Callable[[str, str, Optional[str]], None],
        shell_port: int,
        pod_uid: Optional[str] = None,
        node_name: Optional[str] = None,
        expansion: WorkerExpansionGuard | None = None,
    ) -> None:
        self.worker_guid = str(worker_guid or "")
        self.site_id = int(site_id or 0)
        self.shell_port = shell_port
        self.host = str(host or "127.0.0.1")
        self.port = int(port or 0)
        self.guacamole_host = str(guacamole_host or self.host or "127.0.0.1")
        self.guacamole_port = int(guacamole_port or 0)
        self.internal_bearer = internal_bearer
        self.internal_api_base_url = str(
            internal_api_base_url or os.environ.get("BOREALIS_INTERNAL_API_BASE_URL") or "http://127.0.0.1:5000"
        ).rstrip("/")
        self.db_conn_factory = db_conn_factory
        self.admission = WorkerAdmission(
            db_conn_factory, worker_guid=self.worker_guid, site_id=self.site_id,
            pod_uid=pod_uid if pod_uid is not None else str(os.environ.get("BOREALIS_SITE_WORKER_POD_UID") or ""),
            node_name=node_name if node_name is not None else str(os.environ.get("BOREALIS_SITE_WORKER_NODE_NAME") or ""),
            expansion=expansion,
        )
        if expansion is not None and (not self.admission.pod_uid or not self.admission.node_name
                                      or os.environ.get("BOREALIS_CLUSTER_SITE_WORKER_ROUTES") != "1"):
            raise AdmissionError("worker_authority_unavailable")
        self.native_worker = pod_uid is not None or node_name is not None or any(key in os.environ for key in (
            "BOREALIS_SITE_WORKER_POD_UID", "BOREALIS_SITE_WORKER_NODE_NAME", "KUBERNETES_SERVICE_HOST",
        ))
        self._registration_lock = threading.RLock()
        self._registered_generations: Dict[str, int] = {}
        self._operation_versions: Dict[str, int] = {}
        self._file_operation_versions: Dict[str, int] = {}
        self._desktop_sids = set()
        self._maintenance_sids = set()
        self._desktop_receipts = {}
        self._desktop_lock = threading.Lock()
        self._file_custody: Dict[str, Dict[str, Any]] = {}
        self._file_custody_ids: Dict[str, str] = {}
        self._file_custody_lock = threading.RLock()
        self.logger = logger
        self.service_log = service_log
        self.app = Flask(f"borealis_site_worker_{self.worker_guid}")
        self.app.secret_key = os.urandom(32)
        self.socketio = SocketIO(
            self.app,
            cors_allowed_origins="*",
            async_mode=_resolve_socketio_async_mode(),
            max_http_buffer_size=100_000_000,
            ping_interval=20,
            ping_timeout=60,
        )
        self.registry = AgentSocketRegistry(self.socketio, logger.getChild("agent_registry"))
        self.jwt_service = jwt_service_module.load_verifier()
        try:
            guacamole_ttl_seconds = int(os.environ.get("BOREALIS_VNC_SESSION_TTL_SECONDS") or "120")
        except Exception:
            guacamole_ttl_seconds = 120
        self._guacamole_registry = GuacamoleSessionRegistry(
            ttl_seconds=guacamole_ttl_seconds,
            logger=logger.getChild("guacamole_registry"),
        )
        self._guacamole_proxy: Optional[VncProxyServer] = None
        self._guacamole_lock = threading.RLock()
        self._shell_sessions: Dict[str, ShellSession] = {}
        self._shell_sessions_by_agent: Dict[str, ShellSession] = {}
        self._shell_lock = threading.RLock()
        self._file_transfer_store = FileTransferStore(
            Path(tempfile.gettempdir()) / "Borealis" / "site_worker_file_management" / self.worker_guid,
            ttl_seconds=FILE_TRANSFER_SESSION_TTL_SECONDS,
            logger=logger.getChild("file_transfer_store"),
        )
        try:
            pending_event_ttl = int(os.environ.get("BOREALIS_SITE_WORKER_PENDING_EVENT_TTL_SECONDS") or "180")
        except Exception:
            pending_event_ttl = 180
        self._pending_host_event_ttl_seconds = max(30, min(900, pending_event_ttl))
        self._pending_host_event_lock = threading.RLock()
        self._pending_host_events: Dict[tuple[str, str], list[Dict[str, Any]]] = {}
        self._ansible_runner: Optional[Any] = None
        self._thread: Optional[threading.Thread] = None
        self._register_routes()
        self._register_file_management_routes()
        self._register_socket_handlers()
        self._register_shell_handlers()
        self._register_remote_desktop_routes()
        self._register_task_event_handlers()

    def _log(self, message: str, *, level: str = "INFO") -> None:
        try:
            self.service_log("site_worker_remote_ops", message, scope=self.worker_guid, level=level)
        except Exception:
            self.logger.debug("site-worker remote ops service log failed", exc_info=True)

    def set_ansible_runner(self, runner: Any) -> None:
        self._ansible_runner = runner

    def _register_routes(self) -> None:
        @self.app.route("/startup", methods=["GET"])
        def _startup():
            return jsonify({"status": "ok", "worker_guid": self.worker_guid, "site_id": self.site_id})

        @self.app.route("/live", methods=["GET"])
        def _live():
            return jsonify({"status": "ok", "worker_guid": self.worker_guid, "site_id": self.site_id})

        @self.app.route("/ready", methods=["GET"])
        def _ready():
            if os.path.exists("/tmp/borealis-draining"):
                return jsonify({"status": "draining", "worker_guid": self.worker_guid, "site_id": self.site_id}), 503
            return jsonify({"status": "ok", "worker_guid": self.worker_guid, "site_id": self.site_id})

        @self.app.route("/health", methods=["GET"])
        def _health():
            return _ready()

        @self.app.route("/agents", methods=["GET"])
        def _agents():
            try:
                claims = self.jwt_service.decode(_bearer_token(), audience="borealis-worker-inventory")
            except jwt.InvalidTokenError:
                return jsonify({"error": "unauthorized"}), 401
            if (claims.get("sub") != self.worker_guid or type(claims.get("site_id")) is not int
                    or claims["site_id"] != self.site_id or type(claims.get("pod_uid")) is not str
                    or type(claims.get("iat")) is not int or type(claims.get("exp")) is not int
                    or not 0 < claims["exp"] - claims["iat"] <= 10):
                return jsonify({"error": "worker_mismatch"}), 403
            if claims["pod_uid"] or os.path.isdir("/var/run/borealis/worker-vip-identity"):
                if not claims["pod_uid"] or claims["pod_uid"] != self.admission.pod_uid:
                    return jsonify({"error": "worker_mismatch"}), 403
            agents = {
                agent_id: {key: entry[key] for key in ("agent_id", "hostname", "guid", "service_mode")}
                for agent_id, entry in self.registry.snapshot().items()
            }
            return jsonify({"agents": agents, "worker_guid": self.worker_guid, "site_id": self.site_id})

        @self.app.post("/remote-ops/recovery/agent-reachability")
        def _recovery_agent_reachability():
            if not self.native_worker or not request.is_json or not 0 < (request.content_length or 0) <= 1024:
                return jsonify({"error": "invalid_probe"}), 400
            body = request.get_data()
            token = request.headers.get("X-Borealis-Recovery-Probe", "")
            if not self.jwt_service.verify_recovery_probe(body, token):
                return jsonify({"error": "invalid_probe"}), 403
            probe = request.get_json(silent=True)
            if not isinstance(probe, dict) or set(probe) != {"device_guid", "worker_guid", "site_id", "generation", "expires_at", "challenge"}:
                return jsonify({"error": "invalid_probe"}), 400
            guid, challenge = probe["device_guid"], probe["challenge"]
            if (not isinstance(guid, str) or not re.fullmatch(r"[0-9A-F]{8}(?:-[0-9A-F]{4}){3}-[0-9A-F]{12}", guid)
                    or not isinstance(challenge, str) or not re.fullmatch(r"[a-f0-9]{64}", challenge)
                    or type(probe["site_id"]) is not int or probe["site_id"] != self.site_id or probe["worker_guid"] != self.worker_guid
                    or type(probe["expires_at"]) is not int or not 0 < probe["expires_at"] - time.time() <= 30
                    or type(probe["generation"]) is not int or probe["generation"] < 1):
                return jsonify({"error": "invalid_probe"}), 400
            def registered_sid():
                if self.admission.current_generation() != probe["generation"]:
                    return None
                matches = [info["sid"] for info in self.registry.snapshot().values()
                           if info["guid"] == guid and info["service_mode"] == "system"]
                if len(matches) == 1:
                    with self._registration_lock:
                        if self._registered_generations.get(matches[0]) == probe["generation"]:
                            return matches[0]
                return None
            try:
                sid = registered_sid()
                if sid:
                    reply = self.socketio.call("recovery_reachability", {"device_guid": guid, "challenge": challenge},
                                               to=sid, timeout=min(3, max(0, probe["expires_at"] - time.time())))
                    if (registered_sid() == sid and time.time() < probe["expires_at"] and isinstance(reply, dict)
                            and set(reply) == {"signature", "public_key"} and all(isinstance(v, str) and 0 < len(v) <= 128 for v in reply.values())):
                        return jsonify(reply)
            except Exception:
                self.logger.debug("Recovery Agent check did not complete worker_guid=%s", self.worker_guid)
            return jsonify({"error": "agent_path_unconfirmed"}), 503

        @self.app.route("/remote-ops/host-service/status", methods=["POST"])
        def _host_service_status():
            requirement = self._require_internal_request()
            if requirement:
                payload, status = requirement
                return jsonify(payload), status
            data = request.get_json(silent=True) or {}
            if not isinstance(data, Mapping):
                data = {}
            hostname = str(data.get("hostname") or "").strip()
            service_mode = str(data.get("service_mode") or data.get("mode") or "system").strip() or "system"
            if not hostname:
                return jsonify({"error": "hostname_required"}), 400
            return jsonify({"registered": self.has_host_service_socket(hostname, service_mode)}), 200

        @self.app.route("/remote-ops/host-service/event", methods=["POST"])
        def _host_service_event():
            requirement = self._require_internal_request()
            if requirement:
                payload, status = requirement
                return jsonify(payload), status
            data = request.get_json(silent=True) or {}
            if not isinstance(data, Mapping):
                data = {}
            hostname = str(data.get("hostname") or "").strip()
            service_mode = str(data.get("service_mode") or data.get("mode") or "system").strip() or "system"
            event_name = str(data.get("event_name") or "").strip()
            payload = data.get("payload")
            allow_pending = bool(data.get("allow_pending"))
            if not hostname or not event_name:
                return jsonify({"error": "hostname_and_event_name_required"}), 400
            try:
                emitted = self.emit_host_service_event(hostname, service_mode, event_name, payload)
            except AdmissionError as exc:
                return jsonify({"error": _worker_error_code(exc)}), 503
            queued = False
            if not emitted and allow_pending:
                queued = self.queue_host_service_event(
                    hostname,
                    service_mode,
                    event_name,
                    payload,
                    ttl_seconds=data.get("pending_ttl_seconds"),
                )
            self._log(
                "host_service_event_request hostname={0} service_mode={1} event={2} emitted={3} queued={4}".format(
                    normalize_host_key(hostname) or hostname,
                    normalize_service_mode(service_mode),
                    event_name,
                    bool(emitted),
                    bool(queued),
                )
            )
            return jsonify({"emitted": bool(emitted), "queued": bool(queued)}), 200

        @self.app.route("/remote-ops/host-service/call", methods=["POST"])
        def _host_service_call():
            requirement = self._require_internal_request()
            if requirement:
                payload, status = requirement
                return jsonify(payload), status
            data = request.get_json(silent=True) or {}
            if not isinstance(data, Mapping):
                data = {}
            hostname = str(data.get("hostname") or "").strip()
            service_mode = str(data.get("service_mode") or data.get("mode") or "system").strip() or "system"
            event_name = str(data.get("event_name") or "").strip()
            payload = data.get("payload")
            try:
                timeout = float(data.get("timeout_seconds") or data.get("timeout") or 30.0)
            except Exception:
                timeout = 30.0
            if not hostname or not event_name:
                return jsonify({"error": "hostname_and_event_name_required"}), 400
            try:
                response = self.call_host_service_event(
                    hostname, service_mode, event_name, payload, timeout=max(0.5, timeout),
                )
            except AdmissionError as exc:
                return jsonify({"error": _worker_error_code(exc)}), 503
            self._log(
                "host_service_event_call hostname={0} service_mode={1} event={2} called={3} timeout={4:.1f}".format(
                    normalize_host_key(hostname) or hostname,
                    normalize_service_mode(service_mode),
                    event_name,
                    response is not None,
                    max(0.5, timeout),
                )
            )
            return jsonify({"called": response is not None, "response": response}), 200

        @self.app.route("/automation/ansible/run", methods=["POST"])
        def _ansible_run():
            requirement = self._require_internal_request()
            if requirement:
                payload, status = requirement
                return jsonify(payload), status
            if self._ansible_runner is None:
                return jsonify({"error": "ansible_runner_unavailable"}), 503
            data = request.get_json(silent=True) or {}
            if not isinstance(data, Mapping):
                data = {}
            payload = data.get("queue_run") if isinstance(data.get("queue_run"), Mapping) else data
            if not isinstance(payload, Mapping):
                return jsonify({"error": "queue_run_payload_required"}), 400
            allowed_keys = {
                "hostname",
                "playbook_rel_path",
                "playbook_name",
                "playbook_abs_path",
                "playbook_content",
                "credential_id",
                "variable_values",
                "payload_files",
                "target_specifications",
                "runtime_files",
                "source",
                "activity_id",
                "scheduled_job_id",
                "scheduled_run_id",
                "scheduled_job_run_row_id",
                "connection",
            }
            queue_payload = {key: payload.get(key) for key in allowed_keys if key in payload}
            try:
                ticket = self.admission.admit(kind="ansible", hostname=str(queue_payload.get("hostname") or ""), job_id=queue_payload.get("activity_id"))
                queue_payload["activity_id"] = ticket.job_id
                queue_payload["worker_admission"] = (self.admission, ticket)
                run_id = self._ansible_runner.queue_run(**queue_payload)
            except AdmissionError as exc:
                return jsonify({"error": _worker_error_code(exc)}), 503
            except Exception as exc:
                self._log(f"ansible queue failed err={exc}", level="ERROR")
                return jsonify({"error": "ansible_queue_failed", "message": "Unable to queue Ansible run."}), 500
            return jsonify({"queued": True, "run_id": run_id, "worker_guid": self.worker_guid}), 200

    def _require_internal_request(self) -> Optional[tuple[Dict[str, Any], int]]:
        if matches_internal_token(self.internal_bearer, request.headers.get(INTERNAL_TOKEN_HEADER)):
            return None
        self._log(
            "remote_desktop_internal_rejected remote={0}".format(_remote_addr() or "-"),
            level="WARNING",
        )
        return {"error": "unauthorized"}, 401

    def _authenticate_transfer_agent(self) -> Dict[str, Any]:
        token = _bearer_token()
        if not token:
            raise SocketAgentAuthError("missing_authorization")
        try:
            claims = self.jwt_service.decode(token)
        except jwt.ExpiredSignatureError:
            raise SocketAgentAuthError("token_expired")
        except Exception:
            raise SocketAgentAuthError("invalid_token")

        guid = normalize_guid(str(claims.get("guid") or "").strip())
        fingerprint = str(claims.get("ssl_key_fingerprint") or "").lower().strip()
        try:
            token_version = int(claims.get("token_version") or 0)
        except Exception:
            token_version = 0
        if not guid or not fingerprint or token_version <= 0:
            raise SocketAgentAuthError("invalid_claims")
        service_mode = str(request.headers.get("X-Borealis-Agent-Context") or "").strip().upper()
        if service_mode not in {"", "SYSTEM"}:
            raise SocketAgentAuthError("context_not_allowed", status_code=403)

        with closing(self.db_conn_factory()) as conn:
            cur = conn.cursor()
            required_token_version = device_purge_state.get_required_token_version(cur, guid)
            if required_token_version is not None and token_version < required_token_version:
                raise SocketAgentAuthError("device_purged")
            cur.execute(
                """
                SELECT d.guid, d.ssl_key_fingerprint, d.token_version, d.status, d.hostname, ds.site_id
                  FROM devices AS d
             LEFT JOIN device_sites AS ds ON ds.device_hostname = d.hostname
                 WHERE UPPER(d.guid) = ?
                """,
                (guid,),
            )
            rows = cur.fetchall()
        row = rows[0] if rows else None
        if row is None:
            raise SocketAgentAuthError("device_not_found", status_code=404)
        stored_guid, stored_fingerprint, stored_version, status, hostname, site_id = row
        if normalize_guid(stored_guid) != guid:
            raise SocketAgentAuthError("device_mismatch")
        if str(stored_fingerprint or "").lower().strip() != fingerprint:
            raise SocketAgentAuthError("fingerprint_mismatch", status_code=403)
        if int(stored_version or 0) != token_version:
            raise SocketAgentAuthError("token_version_mismatch", status_code=403)
        _assert_device_worker_allowed(status)
        try:
            device_site_id = int(site_id) if site_id is not None else 0
        except Exception:
            device_site_id = 0
        if device_site_id <= 0:
            raise SocketAgentAuthError("device_site_unassigned", status_code=403)
        if int(self.site_id or 0) != device_site_id:
            raise SocketAgentAuthError("device_site_mismatch", status_code=403)
        return {"guid": guid, "hostname": str(hostname or ""), "site_id": device_site_id}

    def _agent_transfer_session(self, transfer_id: str) -> tuple[Optional[Dict[str, Any]], Optional[tuple[Dict[str, Any], int]]]:
        try:
            auth = self._authenticate_transfer_agent()
        except SocketAgentAuthError as exc:
            return None, ({"error": exc.code}, exc.status_code)
        session = self._file_transfer_store.get_session(transfer_id)
        if session is None:
            return None, ({"error": "transfer_not_found"}, 404)
        if normalize_guid(auth.get("guid")) != normalize_guid(session.get("device_guid")):
            return None, ({"error": "transfer_not_found"}, 404)
        return session, None

    def _require_file_agent(self, hostname: str, device_guid: str, agent_id: str):
        registered_id = self.registry.get_agent_id_for_host_mode(hostname, "system")
        agent = self.registry.snapshot().get(registered_id)
        if not agent or self._file_operation_versions.get(str(agent.get("sid") or "")) != 1:
            raise AdmissionError("worker_file_transfer_capability_required")
        if (agent_id and agent_id != registered_id) or normalize_guid(device_guid) != normalize_guid(agent.get("guid")):
            raise AdmissionError("worker_file_transfer_identity_mismatch")
        return registered_id, agent

    def _begin_upload_stage(self):
        def decode(name: str, maximum: int) -> str:
            encoded = request.headers.get(name, "")
            if not encoded or len(encoded) > (maximum*8+5)//6 or re.fullmatch(r"[A-Za-z0-9_-]+",encoded) is None:
                raise AdmissionError("worker_file_upload_identity_required")
            try:
                raw = base64.b64decode(encoded+"="*((-len(encoded))%4),altchars=b"-_",validate=True)
                value = raw.decode("utf-8",errors="strict")
            except (ValueError,UnicodeError) as exc:
                raise AdmissionError("worker_file_upload_identity_invalid") from exc
            if not raw or len(raw)>maximum or base64.urlsafe_b64encode(raw).decode("ascii").rstrip("=")!=encoded or value.strip()!=value or any(ord(char)<32 or ord(char)==127 for char in value):
                raise AdmissionError("worker_file_upload_identity_invalid")
            return value
        hostname = decode("X-Borealis-Upload-Hostname-B64",255)
        agent_id = decode("X-Borealis-Upload-Agent-Id-B64",512)
        device_guid = request.headers.get("X-Borealis-Upload-Device-Guid", "")
        if re.fullmatch(r"[0-9A-F]{8}(?:-[0-9A-F]{4}){3}-[0-9A-F]{12}",device_guid) is None:
            raise AdmissionError("worker_file_upload_identity_invalid")
        self._require_file_agent(hostname,device_guid,agent_id)
        ticket = self.admission.admit(kind="file_stage",hostname=hostname)
        closed = False
        @after_this_request
        def retain_stage_until_response_close(response):
            status = "Failed" if response.status_code>=400 else "Completed"
            def finish():
                nonlocal closed
                with self._file_custody_lock:
                    if closed:
                        return
                    closed = True
                try:
                    self.admission.complete_local(ticket,status=status)
                except Exception:
                    self.logger.warning("upload staging ended; local terminal custody remains pending",exc_info=True)
            response.response = ClosingIterator(response.response,[finish])
            return response
        return hostname,device_guid,agent_id

    def _admit_file_transfer(self, hostname: str, device_guid: str, agent_id: str, direction: str):
        registered_id, agent = self._require_file_agent(hostname,device_guid,agent_id)
        ticket = self.admission.admit(kind="file_transfer_"+direction, hostname=hostname, agent_guid=normalize_guid(agent.get("guid")))
        state = {"ticket":ticket,"direction":direction,"agent_id":registered_id,"agent_guid":normalize_guid(agent.get("guid")),"sid":agent["sid"],"record":None,"transfer_id":None,"active":1,"sealed":False,"committed":False}
        with self._file_custody_lock:
            # Committed records can leave memory after existing store cleanup.
            # Expiry never discards unresolved SQL/local ownership.
            for token, previous in list(self._file_custody.items()):
                if previous["committed"] and not previous["active"] and not self._file_record_matches(previous):
                    self._file_custody.pop(token)
                    self._file_custody_ids.pop(previous["transfer_id"], None)
            self._file_custody[ticket.token] = state
        self._retain_file_response(state)
        return state

    def _file_record_matches(self, state: Mapping[str, Any]) -> bool:
        # Compare actual server-owned record identity, not caller fields or a
        # replacement dictionary with copied transfer metadata.
        with self._file_transfer_store._lock:
            return state["record"] is not None and self._file_transfer_store._sessions.get(state["transfer_id"]) is state["record"]

    def _bind_file_transfer(self, state: Dict[str, Any], transfer_id: str) -> None:
        with self._file_custody_lock, self._file_transfer_store._lock:
            record = self._file_transfer_store._sessions.get(transfer_id)
            if not record or record["direction"] != state["direction"] or normalize_guid(record["device_guid"]) != state["agent_guid"]:
                raise AdmissionError("worker_file_transfer_custody_missing")
            state["record"], state["transfer_id"] = record, transfer_id
            self._file_custody_ids[transfer_id] = state["ticket"].token

    def _emit_file_transfer(self, state: Dict[str, Any], payload: Mapping[str, Any]) -> None:
        agent = self.registry.snapshot().get(state["agent_id"])
        try:
            if not agent or agent.get("sid") != state["sid"] or self._file_operation_versions.get(state["sid"]) != 1:
                raise AdmissionError("worker_dispatch_uncertain")
            if self.admission.protected:
                self._check_agent_dispatch(agent, state["ticket"], "file_transfer_" + state["direction"])
        except AdmissionError:
            if self.admission.protected:
                # Mark only the pre-send failure. Keep custody through the
                # response close and never take this branch after emit.
                with self._file_custody_lock:
                    state["sealed"] = state["unsent"] = True
                raise AdmissionError("worker_authority_unavailable") from None
            raise
        packet = {**payload,"job_id":state["ticket"].job_id,"context":{"worker_operation":state["ticket"].wire()}}
        try:
            self.socketio.emit("file_management_request", packet, to=state["sid"])
        except Exception as exc:
            raise AdmissionError("worker_dispatch_uncertain") from exc

    def _file_transfer_terminal_guard(self, binding: Mapping[str, Any]) -> None:
        if binding["kind"] not in {"file_transfer_upload", "file_transfer_download"}:
            return
        with self._file_custody_lock:
            state = self._file_custody.get(binding["token"])
            if not state or state["ticket"].job_id != binding["job_id"] or state["agent_guid"] != binding["agent_guid"] or binding["kind"] != "file_transfer_"+state["direction"] or not self._file_record_matches(state):
                raise AdmissionError("worker_file_transfer_custody_missing")
            state["sealed"] = True
            if state["active"]:
                raise AdmissionError("worker_file_transfer_streams_active")

    def _mark_file_transfer_committed(self, receipt: Mapping[str, Any]) -> None:
        token = receipt["context"]["worker_operation"]["token"]
        with self._file_custody_lock:
            state = self._file_custody.get(token)
            if state and state["ticket"].job_id == receipt["job_id"]:
                state["committed"] = True

    def _public_file_transfer_snapshot(self, snapshot: Mapping[str, Any]) -> Dict[str, Any]:
        projected = dict(snapshot)
        transfer_id = projected.get("transfer_id")
        with self._file_custody_lock:
            token = self._file_custody_ids.get(transfer_id)
            state = self._file_custody.get(token)
            committed = (
                state is not None
                and state["ticket"].token == token
                and state["transfer_id"] == transfer_id
                and state["direction"] == projected.get("direction")
                and state["committed"] is True
                and self._file_record_matches(state)
            )
        if not committed:
            # Browser completion triggers a one-shot artifact GET/removal. Keep
            # polling until original terminal custody commits; progress alone
            # does not make content available or finish an upload.
            if projected.get("status") == "completed":
                projected["status"] = "running"
            projected["download_ready"] = False
        return projected

    def _begin_file_request(self, transfer_id: str) -> None:
        with self._file_custody_lock:
            state = self._file_custody.get(self._file_custody_ids.get(transfer_id, ""))
            if not state or not self._file_record_matches(state):
                raise AdmissionError("worker_file_transfer_custody_missing")
            if state["sealed"]:
                raise AdmissionError("worker_file_transfer_sealed")
            state["active"] += 1
        self._retain_file_response(state)

    def _retain_file_response(self, state: Dict[str, Any]) -> None:
        closed = False
        def finish():
            nonlocal closed
            with self._file_custody_lock:
                if closed:
                    return
                closed = True
                state["active"] -= 1
                release = not state["active"] and state.get("unsent")
            if release:
                self._release_unsent_transfer(state)
        @after_this_request
        def retain_until_response_close(response):
            # send_file uses direct_passthrough: wrap its actual iterable so
            # WSGI closure, including abort, releases request custody.
            response.response = ClosingIterator(response.response, [finish])
            return response

    def _release_unsent_transfer(self, state) -> None:
        # The last stream closed after sealing without emitting. Acquire SQL
        # before custody, as the terminal guard also runs under a route lock.
        ticket, key = state["ticket"], state["transfer_id"]
        try:
            if not self.admission.cancel_before_dispatch(ticket, "file_transfer_" + state["direction"]):
                return
            with self._file_custody_lock, self._file_transfer_store._lock:
                if (self._file_custody.get(ticket.token) is state and self._file_custody_ids.get(key) == ticket.token
                        and not state["active"] and self._file_record_matches(state)):
                    self._file_transfer_store.delete_session(key)
                    self._file_custody.pop(ticket.token)
                    self._file_custody_ids.pop(key)
        except Exception:
            self.logger.warning("unsent transfer release uncertain", exc_info=True)

    def _begin_file_content(self, transfer_id: str, hostname: str):
        with self._file_custody_lock:
            state = self._file_custody.get(self._file_custody_ids.get(transfer_id, ""))
            if not state or not self._file_record_matches(state):
                raise AdmissionError("worker_file_transfer_custody_missing")
            if not state["committed"]:
                raise AdmissionError("worker_file_transfer_terminal_pending")
            if state.get("content_active"):
                raise AdmissionError("worker_file_content_active")
            state["content_active"] = True
        try:
            ticket = self.admission.admit(kind="file_content", hostname=hostname)
        except Exception:
            with self._file_custody_lock:
                state["content_active"] = False
            raise
        with self._file_custody_lock:
            if self._file_custody.get(state["ticket"].token) is not state or not self._file_record_matches(state):
                raise AdmissionError("worker_file_transfer_custody_missing")
        closed = False
        def finish():
            nonlocal closed
            with self._file_custody_lock, self._file_transfer_store._lock:
                if closed:
                    return
                closed = True
                if not self._file_record_matches(state):
                    self.logger.warning("file content ended with missing original transfer custody")
                    return
                self._file_transfer_store.delete_session(transfer_id)
                state["content_active"] = False
            try:
                self.admission.complete_local(ticket)
            except Exception:
                self.logger.warning("file content ended; terminal custody remains pending", exc_info=True)
        return finish

    def _register_file_management_routes(self) -> None:
        @self.app.route("/remote-files/transfers/upload", methods=["POST"])
        def _remote_files_upload():
            requirement = self._require_internal_request()
            if requirement:
                payload, status = requirement
                return jsonify(payload), status
            try:
                header_identity = self._begin_upload_stage()
            except AdmissionError as exc:
                return jsonify({"error": _worker_error_code(exc)}), 503
            hostname = _normalize_file_text(request.form.get("hostname"))
            device_guid = _normalize_file_text(request.form.get("device_guid"))
            agent_id = _normalize_file_text(request.form.get("agent_id"))
            if not device_guid:
                device_guid = normalize_guid(infer_guid_from_agent_id(agent_id))
            if (request.form.get("hostname"),request.form.get("device_guid"),request.form.get("agent_id")) != header_identity:
                return jsonify({"error":"worker_file_upload_identity_mismatch"}), 400
            operator_id = _normalize_file_text(request.form.get("operator_id")) or "unknown"
            target_path = _normalize_file_text(request.form.get("target_path"))
            transfer_base_url = _normalize_file_text(request.form.get("transfer_base_url"))
            files = request.files.getlist("files")
            manifest_items = _upload_manifest_from_form(request.form.get("manifest"), files)
            try:
                overwrite_keys = json.loads(_normalize_file_text(request.form.get("overwrite_keys")) or "[]")
            except Exception:
                overwrite_keys = []
            manifest_only_empty_upload = _manifest_has_only_empty_files(manifest_items)
            missing_fields = []
            if not hostname:
                missing_fields.append("hostname")
            if not device_guid:
                missing_fields.append("device_guid")
            if not target_path:
                missing_fields.append("target_path")
            if not manifest_items:
                missing_fields.append("manifest")
            if not files and not manifest_only_empty_upload:
                missing_fields.append("files")
            if missing_fields:
                return jsonify({
                    "error": "invalid_request",
                    "message": "Upload transfer request is missing: {0}.".format(", ".join(missing_fields)),
                    "missing": missing_fields,
                }), 400
            if manifest_items and len(manifest_items) != len(files) and not manifest_only_empty_upload:
                return jsonify({"error": "upload_manifest_mismatch"}), 400
            try:
                state = self._admit_file_transfer(hostname, device_guid, agent_id, "upload")
            except AdmissionError as exc:
                return jsonify({"error": _worker_error_code(exc)}), 503
            try:
                snapshot = self._file_transfer_store.create_upload_session(
                    hostname=hostname,
                    device_guid=device_guid,
                    agent_id=agent_id,
                    operator_id=operator_id,
                    target_path=target_path,
                    files=files,
                    manifest_items=manifest_items,
                    overwrite_keys=overwrite_keys if isinstance(overwrite_keys, list) else [],
                )
            except ValueError as exc:
                return jsonify({"error": _worker_error_code(exc)}), 400
            self._bind_file_transfer(state, snapshot["transfer_id"])
            session = self._file_transfer_store.get_session(snapshot["transfer_id"]) or {}
            items = [
                {
                    "item_id": row.get("item_id"),
                    "client_key": row.get("client_key"),
                    "name": row.get("name"),
                    "relative_path": row.get("relative_path"),
                    "size_bytes": int(row.get("size_bytes") or 0),
                    "overwrite_existing": bool(row.get("overwrite_existing")),
                }
                for row in session.get("upload_items") or []
            ]
            try:
                self._emit_file_transfer(
                    state,
                    {
                        "action": "upload_start",
                        "hostname": hostname,
                        "agent_id": agent_id,
                        "requested_by": operator_id,
                        "transfer_id": snapshot["transfer_id"],
                        "target_path": target_path,
                        "transfer_base_url": transfer_base_url,
                        "items": items,
                    },
                )
            except AdmissionError as exc:
                return jsonify({"error": _worker_error_code(exc)}), 503
            return jsonify(snapshot), 202

        @self.app.route("/remote-files/transfers/download", methods=["POST"])
        def _remote_files_download():
            requirement = self._require_internal_request()
            if requirement:
                payload, status = requirement
                return jsonify(payload), status
            data = request.get_json(silent=True) or {}
            if not isinstance(data, Mapping):
                data = {}
            hostname = _normalize_file_text(data.get("hostname"))
            device_guid = _normalize_file_text(data.get("device_guid"))
            agent_id = _normalize_file_text(data.get("agent_id"))
            if not device_guid:
                device_guid = normalize_guid(infer_guid_from_agent_id(agent_id))
            operator_id = _normalize_file_text(data.get("operator_id")) or "unknown"
            transfer_base_url = _normalize_file_text(data.get("transfer_base_url"))
            selections = _normalize_transfer_entries(data.get("items") or data.get("paths") or data.get("path"))
            archive_name = _sanitize_upload_name(data.get("archive_name")) or "download.zip"
            archive_required = bool(data.get("archive_required"))
            if not hostname or not device_guid or not selections:
                return jsonify({"error": "invalid_request"}), 400
            try:
                state = self._admit_file_transfer(hostname, device_guid, agent_id, "download")
            except AdmissionError as exc:
                return jsonify({"error": _worker_error_code(exc)}), 503
            snapshot = self._file_transfer_store.create_download_session(
                hostname=hostname,
                device_guid=device_guid,
                agent_id=agent_id,
                operator_id=operator_id,
                selections=selections,
                archive_name=archive_name,
            )
            self._bind_file_transfer(state, snapshot["transfer_id"])
            try:
                self._emit_file_transfer(
                    state,
                    {
                        "action": "download_start",
                        "hostname": hostname,
                        "agent_id": agent_id,
                        "requested_by": operator_id,
                        "transfer_id": snapshot["transfer_id"],
                        "archive_name": archive_name,
                        "archive_required": archive_required,
                        "transfer_base_url": transfer_base_url,
                        "items": selections,
                    },
                )
            except AdmissionError as exc:
                return jsonify({"error": _worker_error_code(exc)}), 503
            return jsonify(snapshot), 202

        @self.app.route("/remote-files/transfers/<transfer_id>/status", methods=["GET"])
        def _remote_files_status(transfer_id: str):
            requirement = self._require_internal_request()
            if requirement:
                payload, status = requirement
                return jsonify(payload), status
            session = self._file_transfer_store.get_session(transfer_id)
            if session is None:
                return jsonify({"error": "transfer_not_found"}), 404
            return jsonify(self._public_file_transfer_snapshot(_transfer_status_snapshot(session))), 200

        @self.app.route("/remote-files/transfers/<transfer_id>/cancel", methods=["POST"])
        def _remote_files_cancel(transfer_id: str):
            requirement = self._require_internal_request()
            if requirement:
                payload, status = requirement
                return jsonify(payload), status
            snapshot = self._file_transfer_store.request_cancel(transfer_id)
            if snapshot is None:
                return jsonify({"error": "transfer_not_found"}), 404
            return jsonify(self._public_file_transfer_snapshot(snapshot)), 200

        @self.app.route("/remote-files/transfers/<transfer_id>/content", methods=["GET"])
        def _remote_files_content(transfer_id: str):
            requirement = self._require_internal_request()
            if requirement:
                payload, status = requirement
                return jsonify(payload), status
            session = self._file_transfer_store.get_session(transfer_id)
            if session is None:
                return jsonify({"error": "transfer_not_found"}), 404
            if _normalize_file_text(session.get("direction")) != "download":
                return jsonify({"error": "content_not_available"}), 404
            if _normalize_file_text(session.get("status")) != "completed":
                return jsonify({"error": "transfer_not_ready"}), 409
            result_path = _normalize_file_text(session.get("result_path"))
            if not result_path or not Path(result_path).is_file():
                return jsonify({"error": "content_not_available"}), 404
            try:
                finish = self._begin_file_content(transfer_id, str(session.get("hostname") or ""))
            except AdmissionError as exc:
                return jsonify({"error": _worker_error_code(exc)}), 503
            response = send_file(
                result_path,
                as_attachment=True,
                download_name=_normalize_file_text(session.get("result_name")) or Path(result_path).name,
                mimetype=_normalize_file_text(session.get("result_mime")) or "application/octet-stream",
                max_age=0,
            )
            response.response = ClosingIterator(response.response, [finish])
            return response

        @self.app.route("/api/agent/files/transfers/<transfer_id>/upload-item/<item_id>", methods=["GET"])
        def _agent_upload_item(transfer_id: str, item_id: str):
            session, error = self._agent_transfer_session(transfer_id)
            if error:
                payload, status = error
                return jsonify(payload), status
            assert session is not None
            try:
                self._begin_file_request(transfer_id)
            except AdmissionError as exc:
                return jsonify({"error": _worker_error_code(exc)}), 503
            if bool(session.get("cancel_requested")) or _normalize_file_text(session.get("status")).lower() in {"canceling", "canceled"}:
                return jsonify({"error": "transfer_canceled"}), 409
            item = self._file_transfer_store.get_upload_item(transfer_id, item_id)
            if item is None:
                return jsonify({"error": "upload_item_not_found"}), 404
            _session, upload_item = item
            stored_path = _normalize_file_text(upload_item.get("stored_path"))
            if not stored_path or not Path(stored_path).is_file():
                return jsonify({"error": "upload_item_not_found"}), 404
            return send_file(
                stored_path,
                as_attachment=True,
                download_name=_normalize_file_text(upload_item.get("name")) or Path(stored_path).name,
                mimetype="application/octet-stream",
                max_age=0,
            )

        @self.app.route("/api/agent/files/transfers/<transfer_id>/status", methods=["GET"])
        def _agent_transfer_status(transfer_id: str):
            session, error = self._agent_transfer_session(transfer_id)
            if error:
                payload, status = error
                return jsonify(payload), status
            assert session is not None
            return jsonify(_transfer_status_snapshot(session)), 200

        @self.app.route("/api/agent/files/transfers/<transfer_id>/progress", methods=["POST"])
        def _agent_transfer_progress(transfer_id: str):
            session, error = self._agent_transfer_session(transfer_id)
            if error:
                payload, status = error
                return jsonify(payload), status
            body = request.get_json(silent=True) or {}
            if not isinstance(body, Mapping):
                body = {}
            status_value = _normalize_file_text(body.get("status")).lower()
            error_text = _normalize_file_text(body.get("error"))
            if status_value == "failed":
                snapshot = self._file_transfer_store.mark_failed(transfer_id, error_text or "transfer_failed")
            elif status_value == "canceled":
                snapshot = self._file_transfer_store.mark_canceled(transfer_id, error_text or "Transfer canceled by operator.")
            else:
                snapshot = self._file_transfer_store.mark_progress(
                    transfer_id,
                    status=status_value,
                    bytes_complete=int(body.get("bytes_complete")) if body.get("bytes_complete") is not None else None,
                    bytes_total=int(body.get("bytes_total")) if body.get("bytes_total") is not None else None,
                    error=error_text,
                    archive_name=_normalize_file_text(body.get("archive_name")),
                )
            if snapshot is None:
                return jsonify({"error": "transfer_not_found"}), 404
            return jsonify(snapshot), 200

        @self.app.route("/api/agent/files/transfers/<transfer_id>/content", methods=["POST"])
        def _agent_transfer_content(transfer_id: str):
            session, error = self._agent_transfer_session(transfer_id)
            if error:
                payload, status = error
                return jsonify(payload), status
            assert session is not None
            try:
                self._begin_file_request(transfer_id)
            except AdmissionError as exc:
                return jsonify({"error": _worker_error_code(exc)}), 503
            if bool(session.get("cancel_requested")) or _normalize_file_text(session.get("status")).lower() in {"canceling", "canceled"}:
                self._file_transfer_store.mark_canceled(transfer_id, "Transfer canceled by operator.")
                return jsonify({"error": "transfer_canceled"}), 409
            file_storage = request.files.get("artifact")
            if file_storage is None:
                return jsonify({"error": "artifact_required"}), 400
            snapshot = self._file_transfer_store.store_download_artifact(
                transfer_id,
                file_storage=file_storage,
                archive_name=_normalize_file_text(request.form.get("archive_name")) or _normalize_file_text(request.form.get("filename")),
                mime_type=_normalize_file_text(request.form.get("mime_type")),
            )
            if snapshot is None:
                return jsonify({"error": "transfer_not_found"}), 404
            return jsonify(snapshot), 200

    def _ensure_guacamole_proxy(self) -> bool:
        if self.guacamole_port <= 0:
            return False
        with self._guacamole_lock:
            if self._guacamole_proxy is None:
                try:
                    guacd_port = int(os.environ.get("BOREALIS_GUACD_PORT") or DEFAULT_GUACD_PORT)
                except Exception:
                    guacd_port = DEFAULT_GUACD_PORT
                self._guacamole_proxy = VncProxyServer(
                    host=self.guacamole_host,
                    port=self.guacamole_port,
                    guacamole_registry=self._guacamole_registry,
                    logger=self.logger.getChild("guacamole_proxy"),
                    guacamole_path=GUACAMOLE_WS_PATH,
                    guacd_host=str(os.environ.get("BOREALIS_GUACD_HOST") or DEFAULT_GUACD_HOST),
                    guacd_port=guacd_port,
                    ssl_context=None,
                )
            return bool(self._guacamole_proxy.ensure_started())

    def _notify_vnc_session_event(
        self,
        *,
        event: str,
        agent_id: str,
        session_id: str,
        participant_id: str,
        reason: str = "",
    ) -> None:
        if not self.internal_bearer or not self.internal_api_base_url:
            return
        try:
            response = requests.post(
                f"{self.internal_api_base_url}/api/internal/vnc/session-event",
                headers={INTERNAL_TOKEN_HEADER: self.internal_bearer},
                json={
                    "event": str(event or "").strip(),
                    "agent_id": str(agent_id or "").strip(),
                    "session_id": str(session_id or "").strip(),
                    "participant_id": str(participant_id or "").strip(),
                    "reason": str(reason or "").strip(),
                    "worker_guid": self.worker_guid,
                    "site_id": self.site_id,
                },
                timeout=5.0,
                allow_redirects=False,
            )
            if not 200 <= response.status_code < 300:
                self._log(
                    "remote_desktop_session_event_failed event={0} session_id={1} status={2}".format(
                        event or "-",
                        session_id or "-",
                        response.status_code,
                    ),
                    level="WARNING",
                )
        except Exception as exc:
            self._log(
                "remote_desktop_session_event_failed event={0} session_id={1} error={2}".format(
                    event or "-",
                    session_id or "-",
                    str(exc)[:160],
                ),
                level="WARNING",
            )

    def _register_remote_desktop_routes(self) -> None:
        @self.app.route("/remote-desktop/vnc/session", methods=["POST"])
        def _remote_desktop_session():
            requirement = self._require_internal_request()
            if requirement:
                payload, status = requirement
                return jsonify(payload), status
            data = request.get_json(silent=True) or {}
            if not isinstance(data, Mapping):
                data = {}
            token = str(data.get("operation_token") or data.get("remote_op_token") or "").strip()
            try:
                claims = verify_remote_op_session(
                    self.jwt_service,
                    token,
                    required_capability="remote_desktop",
                    worker_guid=self.worker_guid,
                    site_id=self.site_id,
                )
            except RemoteOpSessionError as exc:
                self._log(
                    "remote_desktop_token_rejected reason={0} remote={1}".format(
                        exc.code,
                        _remote_addr() or "-",
                    ),
                    level="WARNING",
                )
                return jsonify({"error": exc.code}), 403

            agent_id = str(data.get("agent_id") or claims.get("agent_id") or "").strip()
            if not agent_id:
                return jsonify({"error": "agent_id_required"}), 400
            if agent_id != str(claims.get("agent_id") or "").strip():
                return jsonify({"error": "device_mismatch"}), 403

            protocol = str(data.get("protocol") or "vnc").strip().lower()
            if protocol not in {"vnc", "rdp"}:
                return jsonify({"error": "invalid_remote_desktop_protocol"}), 400
            host = str(data.get("host") or data.get("virtual_ip") or "").split("/")[0].strip()
            try:
                port = int(data.get("port") or (3389 if protocol == "rdp" else 5900))
            except Exception:
                port = 3389 if protocol == "rdp" else 5900
            password = str(data.get("password") or "")
            if protocol == "vnc":
                password = password.strip()[:8]
            username = str(data.get("username") or "").strip()
            domain = str(data.get("domain") or "").strip()
            security = str(data.get("security") or "nla").strip().lower()
            ignore_cert = _normalize_bool(data.get("ignore_cert"), False)
            session_id = str(data.get("session_id") or "").strip()
            participant_id = str(data.get("participant_id") or "").strip()
            operator_id = str(data.get("operator_id") or "").strip()
            role = str(data.get("role") or "").strip()
            if not host or port <= 0 or not password or not session_id or not participant_id:
                return jsonify({"error": "invalid_session_payload"}), 400
            if protocol == "rdp":
                if not username or len(username.encode("utf-8")) > 256:
                    return jsonify({"error": "invalid_rdp_username"}), 400
                if len(domain.encode("utf-8")) > 256:
                    return jsonify({"error": "invalid_rdp_domain"}), 400
                if len(password.encode("utf-8")) > 4096 or security != "nla":
                    return jsonify({"error": "invalid_rdp_authentication"}), 400
                if any(ord(char) < 32 or ord(char) == 127 for char in username + domain + password):
                    return jsonify({"error": "invalid_rdp_authentication"}), 400
            try:
                width = int(data.get("width") or 1024)
            except Exception:
                width = 1024
            try:
                height = int(data.get("height") or 768)
            except Exception:
                height = 768
            try:
                dpi = int(data.get("dpi") or 96)
            except Exception:
                dpi = 96
            performance_preference = normalize_guacamole_performance_preference(data.get("performance_preference"))
            image_codec = normalize_guacamole_image_codec(data.get("image_codec"))
            try:
                ticket, guard = self._admit_desktop(claims, agent_id, operator_id, host)
            except AdmissionError as exc:
                return jsonify({"error": _worker_error_code(exc)}), 503
            handed_off = False

            def register(**kwargs):
                nonlocal handed_off
                with guard():
                    session = self._guacamole_registry.create(
                        **kwargs, deadline=claims["exp"], input_guard=guard,
                        settled=lambda status: self._queue_desktop_receipt(ticket, status),
                    )
                    handed_off = True
                    return session

            try:
                if not self._ensure_guacamole_proxy():
                    return jsonify({"error": "guacamole_proxy_unavailable"}), 503
                if protocol == "rdp":
                    guacamole_session = register(
                        agent_id=agent_id,
                        host=host,
                        port=port,
                        password=password,
                        protocol="rdp",
                        username=username,
                        domain=domain,
                        security=security,
                        ignore_cert=ignore_cert,
                        operator_id=operator_id,
                        session_id=session_id,
                        participant_id=participant_id,
                        role=role,
                        width=width,
                        height=height,
                        dpi=dpi,
                        performance_preference=performance_preference,
                        image_codec=image_codec,
                    )
                    self._log("remote_desktop_rdp_session_registered port={0}".format(port))
                    return jsonify({"status": "ok", "token": guacamole_session.token}), 200
                auth_probe_enabled = _normalize_bool(
                    data.get("auth_probe"),
                    _normalize_bool(os.environ.get("BOREALIS_VNC_AUTH_PROBE"), False),
                )
                security_preflight_enabled = (
                    not auth_probe_enabled
                    and _normalize_bool(
                        data.get("security_preflight"),
                        _normalize_bool(os.environ.get("BOREALIS_VNC_SECURITY_PREFLIGHT"), True),
                    )
                )
                if security_preflight_enabled:
                    security_preflight = probe_vnc_security(
                        host,
                        port,
                        timeout_seconds=_env_float("BOREALIS_VNC_SECURITY_PREFLIGHT_TIMEOUT_SECONDS", 1.5, 0.25),
                    )
                else:
                    security_preflight = VncAuthProbeResult(False, True, "security_preflight_disabled")
                security_preflight_detail = vnc_auth_probe_payload(security_preflight)
                security_types = ".".join(str(item) for item in security_preflight_detail.get("offered_security_types") or [])
                self._log(
                    (
                        "remote_desktop_vnc_security_preflight_result port={0} "
                        "enabled={1} checked={2} ok={3} reason={4} stage={5} server_version={6} "
                        "offered_security_types={7} elapsed_ms={8} socket_error={9}"
                    ).format(
                        port,
                        bool(security_preflight_enabled),
                        security_preflight.checked,
                        security_preflight.ok,
                        security_preflight.reason,
                        security_preflight.stage,
                        security_preflight.server_version,
                        security_types or "-",
                        security_preflight.elapsed_ms,
                        security_preflight.socket_error,
                    ),
                    level="INFO" if security_preflight.ok else "WARNING",
                )
                if security_preflight.checked and not security_preflight.ok:
                    error_code = _vnc_auth_probe_error(security_preflight.reason)
                    status_code = _vnc_auth_probe_status(error_code)
                    self._log(
                        "remote_desktop_vnc_security_preflight_failed port={0} error={1} reason={2}".format(
                            port,
                            error_code,
                            security_preflight.reason,
                        ),
                        level="WARNING",
                    )
                    return (
                        jsonify(
                            {
                                "error": error_code,
                                "detail": security_preflight.reason,
                                "auth_probe": security_preflight_detail,
                            }
                        ),
                        status_code,
                    )
                self._log(
                    "remote_desktop_vnc_auth_probe_start port={0} enabled={1}".format(
                        port,
                        bool(auth_probe_enabled),
                    )
                )
                auth_probe = wait_for_vnc_auth_ready(
                    host,
                    port,
                    password,
                    timeout_seconds=_env_float("BOREALIS_VNC_AUTH_PROBE_WAIT_SECONDS", 5.0, 0.25),
                    poll_interval_seconds=_env_float("BOREALIS_VNC_AUTH_PROBE_POLL_INTERVAL_SECONDS", 0.5, 0.1),
                    enabled=auth_probe_enabled,
                )
                auth_probe_detail = vnc_auth_probe_payload(auth_probe)
                offered_security_types = ".".join(str(item) for item in auth_probe_detail.get("offered_security_types") or [])
                self._log(
                    (
                        "remote_desktop_vnc_auth_probe_result port={0} "
                        "enabled={1} checked={2} ok={3} reason={4} stage={5} server_version={6} "
                        "offered_security_types={7} selected_security_type={8} auth_result={9} "
                        "framebuffer_width={10} framebuffer_height={11} desktop_name_length={12} "
                        "elapsed_ms={13} socket_error={14}"
                    ).format(
                        port,
                        bool(auth_probe_enabled),
                        auth_probe.checked,
                        auth_probe.ok,
                        auth_probe.reason,
                        auth_probe.stage,
                        auth_probe.server_version,
                        offered_security_types or "-",
                        auth_probe.selected_security_type,
                        auth_probe.auth_result if auth_probe.auth_result is not None else "",
                        auth_probe.framebuffer_width,
                        auth_probe.framebuffer_height,
                        auth_probe.desktop_name_length,
                        auth_probe.elapsed_ms,
                        auth_probe.socket_error,
                    ),
                    level="INFO" if auth_probe.ok else "WARNING",
                )
                if auth_probe.checked and not auth_probe.ok:
                    error_code = _vnc_auth_probe_error(auth_probe.reason)
                    status_code = _vnc_auth_probe_status(error_code)
                    self._log(
                        "remote_desktop_vnc_auth_probe_failed port={0} error={1} reason={2}".format(
                            port,
                            error_code,
                            auth_probe.reason,
                        ),
                        level="WARNING",
                    )
                    return (
                        jsonify(
                            {
                                "error": error_code,
                                "detail": auth_probe.reason,
                                "auth_probe": auth_probe_detail,
                            }
                        ),
                        status_code,
                    )

                guacamole_session = register(
                    agent_id=agent_id,
                    host=host,
                    port=port,
                    password=password,
                    operator_id=operator_id,
                    session_id=session_id,
                    participant_id=participant_id,
                    role=role,
                    width=width,
                    height=height,
                    dpi=dpi,
                    performance_preference=performance_preference,
                    image_codec=image_codec,
                    confirm_transport=lambda reason: self._notify_vnc_session_event(
                        event="transport_confirm",
                        agent_id=agent_id,
                        session_id=session_id,
                        participant_id=participant_id,
                        reason=reason,
                    ),
                    on_open=lambda: self._notify_vnc_session_event(
                        event="open",
                        agent_id=agent_id,
                        session_id=session_id,
                        participant_id=participant_id,
                    ),
                    on_first_frame=lambda opcode: self._notify_vnc_session_event(
                        event="first_frame",
                        agent_id=agent_id,
                        session_id=session_id,
                        participant_id=participant_id,
                        reason=str(opcode or ""),
                    ),
                    on_close=lambda reason: self._notify_vnc_session_event(
                        event="close",
                        agent_id=agent_id,
                        session_id=session_id,
                        participant_id=participant_id,
                        reason=reason,
                    ),
                )
                self._log(
                    "remote_desktop_session_registered port={0}".format(port)
                )
                return (
                    jsonify(
                        {
                            "status": "ok",
                            "token": guacamole_session.token,
                            "auth_probe": auth_probe_detail,
                        }
                    ),
                    200,
                )
            except (AdmissionError, PermissionError, ValueError):
                return jsonify({"error": "worker_placement_changed"}), 409
            finally:
                if not handed_off:
                    self._queue_desktop_receipt(ticket, "Failed")

        @self.app.route("/remote-desktop/vnc/participant", methods=["POST"])
        def _remote_desktop_participant():
            requirement = self._require_internal_request()
            if requirement:
                payload, status = requirement
                return jsonify(payload), status
            data = request.get_json(silent=True)
            if (not isinstance(data, dict) or data.get("worker_guid") != self.worker_guid
                    or type(data.get("route_generation")) is not int or data["route_generation"] < 1
                    or not all(isinstance(data.get(k), str) and data[k] for k in (
                        "session_id", "agent_id", "operator_id", "device_guid"))):
                return jsonify({"error": "session_identity_required"}), 400
            proxy = self._guacamole_proxy
            try:
                participant = proxy.participant_id(
                    data["agent_id"], data["session_id"], data["operator_id"],
                    data["route_generation"], data["device_guid"].upper(),
                ) if proxy else ""
            except PermissionError:
                participant = ""
            return jsonify({"participant_id": participant}), 200

        @self.app.route("/remote-desktop/vnc/disconnect", methods=["POST"])
        def _remote_desktop_disconnect():
            requirement = self._require_internal_request()
            if requirement:
                payload, status = requirement
                return jsonify(payload), status
            data = request.get_json(silent=True) or {}
            if not isinstance(data, Mapping):
                data = {}
            session_id = str(data.get("session_id") or "").strip()
            participant_id = str(data.get("participant_id") or "").strip()
            agent_id = str(data.get("agent_id") or "").strip()
            operator = str(data.get("operator_id") or "").strip()
            protocol = str(data.get("protocol") or "").strip()
            if not session_id or not agent_id or not operator or protocol not in {"rdp", "vnc"}:
                return jsonify({"error": "session_identity_required"}), 400
            proxy = self._guacamole_proxy
            disconnected = 0
            if proxy is not None:
                disconnected = proxy.disconnect(
                    agent_id=agent_id, protocol=protocol, session_id=session_id, participant_id=participant_id,
                    operator_id=operator, close_session=data.get("close_session") is True,
                )
            return jsonify({"status": "ok", "disconnected": disconnected}), 200

    def _queue_desktop_receipt(self, ticket: AdmissionTicket, status: str) -> None:
        # Registry callbacks run under a lock or on the bridge event loop.
        # Persist only the original terminal status, never session material.
        with self._desktop_lock:
            self._desktop_receipts.setdefault(ticket, (status, 0, 0.0))

    def _flush_desktop_receipts(self) -> None:
        now = time.monotonic()
        with self._desktop_lock:
            pending = [(key, status, attempt) for key, (status, attempt, due) in
                       self._desktop_receipts.items() if now >= due][:32]
        for ticket, status, attempt in pending:
            try:
                self.admission.complete_local(ticket, status=status)
            except Exception:
                # Only retry the identical idempotent receipt after a lost ACK.
                with self._desktop_lock:
                    self._desktop_receipts[ticket] = (status, attempt + 1,
                        now + 2 ** attempt if attempt < 4 else float("inf"))
                self._log(f"desktop_receipt_unconfirmed job={ticket.job_id} attempt={attempt+1} retained=true", level="WARNING")
            else:
                with self._desktop_lock:
                    self._desktop_receipts.pop(ticket, None)

    def reconcile_agent_connections(self) -> None:
        self._guacamole_registry.expire()
        self._flush_desktop_receipts()
        with self._registration_lock:
            registered = dict(self._registered_generations)
        if not registered:
            return
        try:
            generation = self.admission.current_generation()
        except AdmissionError:
            generation = None
        except (sqlite3.Error, psycopg.OperationalError, PoolOperationalError):
            # Transaction exit can bypass the cursor's DB-API error translation.
            self._log("worker_route_check_unavailable disconnecting_registered_agents", level="WARNING")
            generation = None
        for sid, bound in registered.items():
            if generation != bound:
                self.socketio.server.disconnect(sid, namespace="/")

    def _register_socket_handlers(self) -> None:
        @self.socketio.on("connect_agent")
        def _connect_agent(data: Any) -> Dict[str, Any]:
            agent_id = ""
            service_mode = ""
            helper_contexts = ()
            if isinstance(data, dict):
                agent_id = str(data.get("agent_id") or "").strip()
                service_mode = str(data.get("service_mode") or "").strip().lower()
                capabilities = data.get("capabilities") if isinstance(data.get("capabilities"), Mapping) else {}
                helper_contexts = normalize_helper_contexts(data.get("helper_contexts") or capabilities.get("helper_contexts"))
            elif isinstance(data, str):
                agent_id = data.strip()
            if not agent_id:
                self._log(
                    "agent_socket_missing sid={0} remote={1}".format(request.sid, _remote_addr() or "-"),
                    level="WARNING",
                )
                return {"error": "agent_id_required"}
            try:
                auth_context = _authenticate_socket_agent(
                    db_conn_factory=self.db_conn_factory,
                    jwt_service=self.jwt_service,
                    worker_site_id=self.site_id,
                    agent_id=agent_id,
                )
            except SocketAgentAuthError as exc:
                self._log(
                    "agent_socket_rejected agent_id={0} sid={1} reason={2} remote={3}".format(
                        agent_id,
                        request.sid,
                        exc.code,
                        _remote_addr() or "-",
                    ),
                    level="WARNING",
                )
                return {"error": exc.code, "status_code": exc.status_code}

            ack = {"status": "ok", "worker_guid": self.worker_guid, "site_id": self.site_id}
            if self.native_worker:
                try:
                    generation = self.admission.current_generation()
                except (AdmissionError, sqlite3.Error) as exc:
                    return {"error": _worker_error_code(exc), "status_code": 503}
                if isinstance(data, dict) and "route_generation" in data and (
                        type(data["route_generation"]) is not int or data["route_generation"] != generation):
                    return {"error": "worker_placement_changed", "status_code": 409}
                ack["route_generation"] = generation
                if self.admission.authenticated:
                    if (not isinstance(data, dict) or type(data.get("worker_authority_version")) is not int
                            or data["worker_authority_version"] != 1 or "route_generation" not in data):
                        return {"error": "worker_authority_required", "status_code": 409}
                    ack["worker_identity"] = self.admission.registration_identity()
                # New Agents compare this reply with their authenticated Engine
                # assignment before becoming eligible for queued operations.
                if isinstance(data, dict) and "route_generation" in data and data.get("confirm_route") is not True:
                    return ack
                with self._registration_lock:
                    previous = self._registered_generations.setdefault(request.sid, generation)
                if previous != generation:
                    return {"error": "worker_placement_changed", "status_code": 409}
            inferred_hostname = str(auth_context.get("hostname") or "") or infer_hostname_from_agent_id(agent_id)
            self.registry.register(
                agent_id,
                request.sid,
                service_mode=service_mode,
                hostname=inferred_hostname,
                helper_contexts=helper_contexts,
                guid=str(auth_context.get("guid") or ""),
            )
            version = data.get("worker_operation_version") if isinstance(data, dict) else None
            self._operation_versions[request.sid] = 1 if type(version) is int and version == 1 else 0
            self._desktop_sids.discard(request.sid)
            self._maintenance_sids.discard(request.sid)
            desktop = data.get("worker_operation_desktop_version") if isinstance(data, dict) else None
            if type(desktop) is int and desktop == 1 and self._operation_versions[request.sid] == 1:
                self._desktop_sids.add(request.sid)
            maintenance = data.get("worker_operation_maintenance_version") if isinstance(data, dict) else None
            if type(maintenance) is int and maintenance == 1 and self._operation_versions[request.sid] == 1:
                self._maintenance_sids.add(request.sid)
            file_version = data.get("worker_operation_file_transfer_version") if isinstance(data, dict) else None
            self._file_operation_versions[request.sid] = 1 if type(file_version) is int and file_version == 1 and self._operation_versions[request.sid] == 1 else 0
            self.logger.info(
                "Site-worker Agent socket registered worker_guid=%s site_id=%s service_mode=%s helper_contexts=%s",
                self.worker_guid,
                self.site_id,
                service_mode,
                ",".join(helper_contexts) if helper_contexts else "-",
            )
            self._log(
                "agent_socket_register service_mode={0} helper_contexts={1} remote={2}".format(
                    service_mode or "-",
                    ",".join(helper_contexts) if helper_contexts else "-",
                    _remote_addr() or "-",
                )
            )
            self._drain_pending_host_service_events(inferred_hostname, service_mode, ack.get("route_generation"))
            return ack

        @self.socketio.on("disconnect")
        def _disconnect() -> None:
            with self._registration_lock:
                self._registered_generations.pop(request.sid, None)
            self._operation_versions.pop(request.sid, None)
            self._file_operation_versions.pop(request.sid, None)
            self._desktop_sids.discard(request.sid)
            self._maintenance_sids.discard(request.sid)
            agent_id = self.registry.unregister(request.sid)
            shell_closed = self._close_shell_session(request.sid, reason="operator_socket_disconnect")
            if agent_id:
                if self._guacamole_proxy is not None:
                    self._guacamole_proxy.disconnect_agent(agent_id)
                self._close_agent_shell_session(agent_id, reason="agent_socket_disconnected")
                self.logger.info(
                    "Site-worker Agent socket disconnected worker_guid=%s site_id=%s",
                    self.worker_guid,
                    self.site_id,
                )
                self._log("agent_socket_disconnect")
            elif shell_closed:
                self._log("vpn_shell_client_disconnect sid={0} remote={1}".format(request.sid, _remote_addr() or "-"))

    def _remote_op_token_from_payload(self, data: Any) -> str:
        if isinstance(data, Mapping):
            for key in ("operation_token", "remote_op_token", "token"):
                token = str(data.get(key) or "").strip()
                if token:
                    return token
        auth_header = request.headers.get("Authorization", "")
        if auth_header.startswith("Bearer "):
            return auth_header[len("Bearer ") :].strip()
        return ""

    def _verify_shell_operation(self, data: Any) -> Dict[str, Any]:
        token = self._remote_op_token_from_payload(data)
        try:
            return verify_remote_op_session(
                self.jwt_service,
                token,
                required_capability="remote_shell",
                worker_guid=self.worker_guid,
                site_id=self.site_id,
            )
        except RemoteOpSessionError as exc:
            self._log(
                "vpn_shell_token_rejected sid={0} reason={1} remote={2}".format(
                    request.sid,
                    exc.code,
                    _remote_addr() or "-",
                ),
                level="WARNING",
            )
            raise

    def _lookup_shell_peer(self, agent_id: str) -> Optional[ShellPeer]:
        try:
            with closing(self.db_conn_factory()) as conn:
                return self._peer_on_connection(conn, agent_id)
        except Exception:
            self.logger.debug("site-worker shell VPN peer connection failed", exc_info=True)
            return None

    def _peer_on_connection(self, conn, agent_id: str) -> Optional[ShellPeer]:
        try:
            row = conn.execute(
                """SELECT ip.virtual_ip, s.tunnel_id, k.client_public_key,
                          COALESCE((SELECT enabled FROM cluster_state WHERE id=1), 0)
                   FROM device_vpn_ip_leases ip
                   LEFT JOIN device_vpn_sessions s ON s.agent_id=ip.agent_id
                        AND s.virtual_ip=ip.virtual_ip AND s.state='active'
                   LEFT JOIN device_vpn_key_leases k ON k.agent_id=ip.agent_id
                   WHERE ip.agent_id=?""", (agent_id,),
            ).fetchone()
            if row is None:
                return None
            raw_ip, tunnel_id, public_key, clustered = row
            address = ipaddress.IPv4Interface(raw_ip)
            if not clustered:
                return ShellPeer(str(address.ip), "", "")
            network = ipaddress.IPv4Network(os.environ.get("BOREALIS_WIREGUARD_PEER_NETWORK") or WIREGUARD_PEER_NETWORK)
            engine = ipaddress.IPv4Interface(os.environ.get("BOREALIS_WIREGUARD_ENGINE_VIRTUAL_IP") or WIREGUARD_ENGINE_VIRTUAL_IP)
            if (not tunnel_id or not public_key or not raw_ip.endswith("/32") or address.ip not in network
                    or address.ip in (network.network_address, network.broadcast_address, engine.ip)):
                return None
            return ShellPeer(str(address.ip), tunnel_id, public_key)
        except Exception:
            self.logger.debug("site-worker shell VPN peer lookup failed", exc_info=True)
            return None

    def _remove_shell_session(self, sid: str, session: ShellSession) -> None:
        with self._shell_lock:
            if self._shell_sessions.get(sid) is session:
                self._shell_sessions.pop(sid, None)
            if self._shell_sessions_by_agent.get(session.agent_id) is session:
                self._shell_sessions_by_agent.pop(session.agent_id, None)

    def _close_shell_session(self, sid: str, *, reason: str = "close_request") -> bool:
        with self._shell_lock:
            session = self._shell_sessions.pop(str(sid or ""), None)
            if session is not None and self._shell_sessions_by_agent.get(session.agent_id) is session:
                self._shell_sessions_by_agent.pop(session.agent_id, None)
        if session is None:
            return False
        session.close_with_reason(reason)
        return True

    def _close_agent_shell_session(self, agent_id: str, *, reason: str = "superseded_agent_session") -> bool:
        with self._shell_lock:
            session = self._shell_sessions_by_agent.pop(str(agent_id or ""), None)
            if session is not None and self._shell_sessions.get(session.sid) is session:
                self._shell_sessions.pop(session.sid, None)
        if session is None:
            return False
        session.close_with_reason(reason)
        return True

    def _register_shell_handlers(self) -> None:
        @self.socketio.on("vpn_shell_open")
        def _vpn_shell_open(data: Any) -> Dict[str, Any]:
            if not isinstance(data, Mapping):
                data = {}
            try:
                claims = self._verify_shell_operation(data)
            except RemoteOpSessionError as exc:
                return {"error": exc.code}
            agent_id = str(data.get("agent_id") or claims.get("agent_id") or "").strip()
            if not agent_id:
                return {"error": "agent_id_required"}
            if agent_id != str(claims.get("agent_id") or "").strip():
                return {"error": "device_mismatch"}
            peer = self._lookup_shell_peer(agent_id)
            if peer is None:
                self._log(
                    "vpn_shell_open_failed agent_id={0} sid={1} reason=vpn_peer_unavailable".format(
                        agent_id,
                        request.sid,
                    ),
                    level="WARNING",
                )
                return {"error": "tunnel_down"}
            agent = self.registry.snapshot().get(agent_id)
            if not agent or self._operation_versions.get(str(agent.get("sid") or "")) != 1:
                return {"error":"worker_operation_capability_required"}
            try:
                guid = str(agent.get("guid") or "").upper()
                if not guid or guid != str(claims.get("device_guid") or "").upper():
                    return {"error": "device_mismatch"}
                ticket = self.admission.admit(kind="shell", hostname=agent["registered_hostname"],
                                              agent_guid=guid, route_generation=claims.get("route_generation"))
            except AdmissionError as exc:
                return {"error":_worker_error_code(exc)}
            self._close_shell_session(request.sid, reason="superseded_open")
            self._close_agent_shell_session(agent_id, reason="superseded_agent_session")
            session = None
            try:
                session = self._open_shell_session(
                    request.sid, agent_id, peer, self.shell_port, ticket=ticket,
                    approval=self._remote_op_token_from_payload(data),
                )
            finally:
                if session is None:
                    self.admission.cancel_ungranted_shell(ticket)
            if session is None:
                return {"error": "shell_connect_failed"}
            return {"status": "ok", "session_id": getattr(session, "session_id", "")}

        @self.socketio.on("vpn_shell_send")
        def _vpn_shell_send(data: Any) -> Dict[str, Any]:
            payload = data.get("data") if isinstance(data, Mapping) else data
            if payload is None:
                return {"error": "payload_required"}
            with self._shell_lock:
                session = self._shell_sessions.get(request.sid)
            if session is None or not session.is_active():
                self._close_shell_session(request.sid, reason="inactive_send")
                return {"error": "shell_session_missing"}
            try:
                with self.admission.shell_input(session.bound_ticket()):
                    result = session.send(str(payload))
                if result.get("send_failed"):
                    self._close_shell_session(request.sid, reason="shell_write_failed")
                    return {"error": "shell_write_failed"}
            except (AdmissionError, sqlite3.Error, RuntimeError) as exc:
                self._close_shell_session(request.sid, reason="shell_input_authority_lost")
                return {"error": _worker_error_code(exc)}
            return {"status": "ok"}

        @self.socketio.on("vpn_shell_close")
        def _vpn_shell_close(_data: Any = None) -> Dict[str, Any]:
            self._close_shell_session(request.sid, reason="close_request")
            return {"status": "ok"}

    def _admit_desktop(self, claims, agent_id, operator_id, host):
        agent = self.registry.snapshot().get(agent_id)
        if not agent or agent.get("sid") not in self._desktop_sids:
            raise AdmissionError("worker_desktop_terminal_unavailable")
        sid = agent["sid"]
        generation = claims.get("route_generation")
        guid = str(agent.get("guid") or "").upper()
        hostname = str(agent.get("hostname") or "")
        peer = self._lookup_shell_peer(agent_id)
        if (not operator_id or claims.get("user") != operator_id or not guid
                or guid != str(claims.get("device_guid") or "").upper()
                or hostname.casefold() != str(claims.get("hostname") or "").casefold()
                or not peer or peer.address != host or type(claims.get("exp")) is not int
                or self._registered_generations.get(sid) != generation):
            raise AdmissionError("worker_placement_changed")
        ticket = self.admission.admit(kind="desktop", hostname=agent["registered_hostname"], route_generation=generation)

        @contextmanager
        def guard(expected_generation=generation, expected_guid=guid):
            if expected_generation != generation or expected_guid != guid:
                raise PermissionError("desktop_identity_changed")
            # Agent, peer and placement are live authority, not a copy of the
            # complete environment. Credentials remain in the bridge only.
            try:
                with self.admission.desktop_input(ticket) as conn:
                    if (self._peer_on_connection(conn, agent_id) != peer
                            or sid not in self._desktop_sids
                            or self._registered_generations.get(sid) != generation
                            or not self.registry.owns_connection(agent_id, sid, guid, hostname)):
                        raise PermissionError("desktop_identity_changed")
                    yield
            except AdmissionError:
                raise PermissionError("desktop_placement_changed") from None
        return ticket, guard

    def _open_shell_session(
        self,
        sid: str,
        agent_id: str,
        peer: ShellPeer,
        port: int,
        *,
        ticket: Any = None,
        approval: str = "",
    ) -> Optional[ShellSession]:
        if ticket is None:
            raise AdmissionError("worker_shell_operation_unbound")
        deadline = time.monotonic() + _CONNECT_WAIT_WINDOW_SECONDS
        attempts = 0
        last_error: Optional[Exception] = None
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                break
            if attempts and self._lookup_shell_peer(agent_id) != peer:
                last_error = RuntimeError("shell_peer_changed")
                break
            attempts += 1
            try:
                if self.admission.protected or os.environ.get("BOREALIS_CLUSTER_SITE_WORKER_ROUTES") == "1":
                    tcp = connect_approved_shell(ticket, self.admission.pod_uid, approval, min(7.0, remaining), self.admission.authenticated)
                else:
                    tcp = socket.create_connection((peer.address, int(port)), timeout=min(_CONNECT_TIMEOUT_SECONDS, max(0.5, remaining)))
                _configure_tcp_socket(tcp)
            except Exception as exc:
                last_error = exc
                remaining = deadline - time.monotonic()
                if remaining > 0:
                    _cooperative_sleep(min(_RETRY_DELAY_SECONDS, remaining))
                continue
            session = ShellSession(
                sid=sid,
                agent_id=agent_id,
                socketio=self.socketio,
                tcp=tcp,
                service_log=self.service_log,
                require_bound_output=True,
                on_closed=lambda closed_sid, closed_session: self._remove_shell_session(closed_sid, closed_session),
            )
            try:
                session.tcp.settimeout(15)
            except Exception:
                pass
            with self._shell_lock:
                self._shell_sessions[sid] = session
                self._shell_sessions_by_agent[agent_id] = session
            self._log(
                "vpn_shell_open_success agent_id={0} sid={1} host={2} port={3} attempts={4}".format(
                    agent_id,
                    sid,
                    peer.address,
                    port,
                    attempts,
                )
            )
            session.start_reader()
            if session.wait_for_ready(timeout=min(2.0, max(0.5, deadline - time.monotonic()))):
                if self._lookup_shell_peer(agent_id) != peer:
                    session.close_with_reason("shell_peer_changed")
                    return None
                if self.admission.protected:
                    try:
                        agent = self.registry.snapshot().get(agent_id)
                        self._check_agent_dispatch(agent, ticket, "shell")
                    except Exception:
                        session.close_with_reason("worker_authority_unavailable")
                        raise AdmissionError("worker_authority_unavailable") from None
                if session.bind_operation(job_id=ticket.job_id, operation=ticket.wire(), timeout=min(2.0, max(0.5, deadline-time.monotonic()))):
                    return session
                # Bind may have reached Agent. Do not retry uncertain effects;
                # only its durable SocketIO terminal receipt releases charge.
                session.close_with_reason("worker_operation_bind_unconfirmed")
                return None
            self._remove_shell_session(sid, session)
            session.close_with_reason("ready_probe_failed")
            last_error = RuntimeError("shell_ready_probe_failed")
        self._log(
            "vpn_shell_open_failed agent_id={0} sid={1} host={2} port={3} attempts={4} error={5}".format(
                agent_id,
                sid,
                peer.address,
                port,
                attempts,
                str(last_error) if last_error else "-",
            ),
            level="WARNING",
        )
        return None

    def _register_task_event_handlers(self) -> None:
        @self.socketio.on("quick_job_progress")
        def _handle_quick_job_progress(data: Any) -> Any:
            if not isinstance(data, dict):
                return
            if "worker_operation_preflight" in data:
                try:
                    guid = self._receipt_agent_guid()
                    if not self.admission.protected:
                        return self.admission.preflight(data, agent_guid=guid)
                    with self._registration_lock:
                        generation = self._registered_generations.get(request.sid)
                    if generation is None:
                        raise AdmissionError("worker_placement_changed")
                    ack = self.admission.preflight(data, agent_guid=guid, generation=generation,
                                                   registration=self._locked_agent_activity)
                    if ack["status"] == "execute":
                        with self._registration_lock:
                            if self._registered_generations.get(request.sid) != generation or self._receipt_agent_guid() != guid:
                                raise AdmissionError("worker_placement_changed")
                    return ack
                except Exception:
                    return {"error": "worker_preflight_unavailable"}
            try:
                activity_id = int(data.get("job_id"))
            except (TypeError, ValueError):
                return
            normalized_status = normalize_activity_status(data.get("status"), default="Running")
            ctx_payload = data.get("context")
            context_info: Optional[Dict[str, Any]] = ctx_payload if isinstance(ctx_payload, dict) else None
            metadata = data.get("metadata") if isinstance(data.get("metadata"), dict) else None
            conn: Optional[sqlite3.Connection] = None
            try:
                conn = self.db_conn_factory()
                if self.admission.protected:
                    self.admission.begin_progress(conn)
                merged_metadata = self._locked_activity_metadata(conn, activity_id, context_info, progress=True)
                reserved = merged_metadata.get("worker_operation")
                if reserved is not None:
                    if "receipt_sha256" in reserved:
                        return {"status": "committed"}
                    if normalized_status not in {"Running", "Queued"}:
                        return {"error": "worker_receipt_required"}
                if self.admission.protected:
                    self.admission.require_progress(conn, activity_id, merged_metadata)
                if metadata:
                    merged_metadata.update({key: value for key, value in metadata.items()
                                            if not key.startswith(("scheduler_", "scheduled_")) and not (self.admission.protected and key == "worker_operation")})
                if isinstance(context_info, dict):
                    for key in ("assembly_source", "assembly_guid"):
                        if key in context_info and context_info.get(key) not in (None, ""):
                            merged_metadata.setdefault(key, context_info.get(key))
                ts_now = _now_ts()
                update_kwargs: Dict[str, Any] = {
                    "status": normalized_status,
                    "updated_at": ts_now,
                }
                if data.get("stdout") is not None:
                    update_kwargs["stdout"] = data.get("stdout")
                if data.get("stderr") is not None:
                    update_kwargs["stderr"] = data.get("stderr")
                if bool(data.get("append_output")):
                    update_kwargs["append_output"] = True
                queue_lane = str(data.get("queue_lane") or "")
                activity_kind = str(data.get("activity_kind") or "")
                if queue_lane:
                    update_kwargs["queue_lane"] = queue_lane
                if activity_kind:
                    update_kwargs["activity_kind"] = activity_kind
                if merged_metadata:
                    update_kwargs["metadata"] = merged_metadata
                if normalized_status.lower() == "running":
                    update_kwargs["started_at"] = ts_now
                if status_is_terminal(normalized_status):
                    update_kwargs["finished_at"] = ts_now
                update_activity_history_row(conn, activity_id, **update_kwargs)
                if self.admission.protected:
                    self.admission.require_progress(conn, activity_id, merged_metadata)
                conn.commit()
            except AdmissionError as exc:
                return {"error": _worker_error_code(exc)}
            except Exception:
                self.logger.warning("site-worker quick_job_progress handler failed activity_id=%s", activity_id, exc_info=True)
                return {"error": "worker_activity_unavailable"}
            finally:
                if conn is not None:
                    try:
                        conn.close()
                    except Exception:
                        pass

        @self.socketio.on("quick_job_result")
        def _handle_quick_job_result(data: Any) -> Any:
            if not isinstance(data, dict):
                return
            context = data.get("context")
            if isinstance(context, dict) and "worker_operation" in context:
                try:
                    agent_guid = self._receipt_agent_guid()
                    cluster_receipt = self.admission.protected or os.environ.get("BOREALIS_CLUSTER_SITE_WORKER_ROUTES") == "1" or os.path.isdir("/var/run/borealis/worker-vip-identity")
                    if cluster_receipt:
                        with self._registration_lock:
                            generation = self._registered_generations.get(request.sid)
                        ack = report_agent_result(data, self.site_id, self.admission.pod_uid, generation, agent_guid, self.admission.authenticated)
                        if ack is not None:
                            return ack
                    ack = self.admission.complete(
                        data, agent_guid=agent_guid, _terminal_guard=self._file_transfer_terminal_guard,
                        _report_guard=self._locked_operation_specific_result if cluster_receipt else None,
                    )
                    self._mark_file_transfer_committed(data)
                except Exception:
                    self.logger.warning("tracked worker receipt rejected", exc_info=True)
                    return {"error": "worker_receipt_uncommitted"}
                return ack
            if self.admission.protected:
                # Only exact terminal receipts may bypass an expansion veto.
                return {"error": "worker_receipt_required"}
            try:
                activity_id = int(data.get("job_id"))
            except (TypeError, ValueError):
                return
            status = str(data.get("status") or "").strip() or "Failed"
            stdout = str(data.get("stdout") or "")
            stderr = str(data.get("stderr") or "")
            ctx_payload = data.get("context")
            context_info: Optional[Dict[str, Any]] = ctx_payload if isinstance(ctx_payload, dict) else None
            conn: Optional[sqlite3.Connection] = None
            try:
                conn = self.db_conn_factory()
                merged_metadata = self._locked_activity_metadata(conn, activity_id, context_info, progress=False)
                if isinstance(context_info, dict):
                    for key in ("assembly_source", "assembly_guid"):
                        if key in context_info and context_info.get(key) not in (None, ""):
                            merged_metadata.setdefault(key, context_info.get(key))
                result_ts = _now_ts()
                update_kwargs: Dict[str, Any] = {
                    "status": status,
                    "stdout": stdout,
                    "stderr": stderr,
                    "updated_at": result_ts,
                    "finished_at": result_ts,
                }
                if merged_metadata:
                    update_kwargs["metadata"] = merged_metadata
                update_activity_history_row(conn, activity_id, **update_kwargs)
                conn.commit()
                self._log(f"quick_job_result_processed activity_id={activity_id} status={status}")
            except AdmissionError as exc:
                return {"error": _worker_error_code(exc)}
            except Exception:
                self.logger.warning("site-worker quick_job_result handler failed activity_id=%s", activity_id, exc_info=True)
                return {"error": "worker_activity_unavailable"}
            finally:
                if conn is not None:
                    try:
                        conn.close()
                    except Exception:
                        pass

    def start(self) -> None:
        if self._thread and self._thread.is_alive():
            return
        if self.port <= 0:
            raise RuntimeError("site-worker remote ops port is required")
        _assert_port_available(self.host, self.port)
        self._thread = threading.Thread(target=self._run, name=f"site-worker-socket-{self.worker_guid}", daemon=True)
        self._thread.start()
        self._log(
            "socket_runtime_start worker_guid={0} site_id={1} host={2} port={3} async_mode={4}".format(
                self.worker_guid,
                self.site_id,
                self.host,
                self.port,
                getattr(self.socketio, "async_mode", "-"),
            )
        )

    def _run(self) -> None:
        run_kwargs: Dict[str, Any] = {"host": self.host, "port": self.port}
        if getattr(self.socketio, "async_mode", "") == "threading":
            run_kwargs["allow_unsafe_werkzeug"] = True
        try:
            self.socketio.run(self.app, **run_kwargs)
        except BaseException:
            self.logger.exception("site-worker Socket.IO runtime crashed")
            raise

    def emit_host_service_event(self, hostname: str, service_mode: str, event_name: str, payload: Any) -> bool:
        with self._host_operation(hostname, service_mode, event_name, payload) as (prepared, target):
            if prepared is None:
                return False
            emitted = self.registry.emit_to_host(hostname, service_mode, event_name, prepared, **target)
        if not emitted and event_name not in _PASSIVE_HOST_EVENTS:
            raise AdmissionError("worker_dispatch_uncertain")
        return emitted

    def queue_host_service_event(
        self,
        hostname: str,
        service_mode: str,
        event_name: str,
        payload: Any,
        *,
        ttl_seconds: Any = None,
    ) -> bool:
        host_key = normalize_host_key(hostname)
        mode_key = normalize_service_mode(service_mode)
        normalized_event = str(event_name or "").strip()
        if not host_key or not mode_key or not normalized_event:
            return False
        if normalized_event not in _TRACKED_HOST_EVENTS | _PASSIVE_HOST_EVENTS:
            raise AdmissionError("worker_operation_unsupported")
        try:
            requested_ttl = int(ttl_seconds or self._pending_host_event_ttl_seconds)
        except Exception:
            requested_ttl = self._pending_host_event_ttl_seconds
        now = _now_ts()
        expires_at = now + max(1, min(900, requested_ttl))
        entry = {
            "event_name": normalized_event,
            "payload": payload,
            "queued_at": now,
            "expires_at": expires_at,
        }
        if self.admission.protected:
            entry["route_generation"] = self.admission.queue_generation(normalized_event)
        elif self.native_worker:
            entry["route_generation"] = self.admission.current_generation()
        key = (host_key, mode_key)
        with self._pending_host_event_lock:
            current = [
                row
                for row in self._pending_host_events.get(key, [])
                if int(row.get("expires_at") or 0) >= now
            ]
            current.append(entry)
            self._pending_host_events[key] = current[-20:]
        self._log(
            "host_service_event_queued hostname={0} service_mode={1} event={2} expires_at={3}".format(
                host_key,
                mode_key,
                normalized_event,
                expires_at,
            )
        )
        return True

    def _drain_pending_host_service_events(self, hostname: str, service_mode: str, generation: Optional[int]) -> None:
        host_key = normalize_host_key(hostname)
        mode_key = normalize_service_mode(service_mode)
        if not host_key or not mode_key:
            return
        key = (host_key, mode_key)
        with self._pending_host_event_lock:
            pending = list(self._pending_host_events.pop(key, []))
        if not pending:
            return
        now = _now_ts()
        remaining: list[Dict[str, Any]] = []
        delivered = 0
        expired = 0
        for entry in pending:
            if int(entry.get("expires_at") or 0) < now or entry.get("route_generation") != generation:
                expired += 1
                continue
            try:
                emitted = self.emit_host_service_event(host_key, mode_key, str(entry.get("event_name") or ""), entry.get("payload"))
            except AdmissionError as exc:
                # Never resend an uncertain dispatch. Capacity/capability
                # rejection happened before admission and can remain queued.
                if str(exc) in {"worker_capacity_exhausted", "worker_operation_capability_required", "worker_placement_unavailable", "worker_placement_changed"}:
                    remaining.append(entry)
                self._log("pending operation blocked reason=" + str(exc), level="WARNING")
                continue
            if emitted:
                delivered += 1
            else:
                remaining.append(entry)
        if remaining:
            with self._pending_host_event_lock:
                existing = self._pending_host_events.get(key, [])
                self._pending_host_events[key] = (remaining + existing)[-20:]
        if delivered or expired:
            self._log(
                "host_service_event_drain hostname={0} service_mode={1} delivered={2} expired={3} remaining={4}".format(
                    host_key,
                    mode_key,
                    delivered,
                    expired,
                    len(remaining),
                )
            )

    def call_host_service_event(
        self,
        hostname: str,
        service_mode: str,
        event_name: str,
        payload: Any,
        *,
        timeout: float = 30.0,
    ) -> Any:
        with self._host_operation(hostname, service_mode, event_name, payload) as (prepared, target):
            if prepared is None:
                return None
            response = self.registry.call_to_host(hostname, service_mode, event_name, prepared, timeout=timeout, **target)
            if response is None and event_name == "file_management_request":
                # A missing reply cannot establish non-execution. Only withdraw a
                # still-ungranted ticket. Granted work keeps its receipt obligation.
                ticket = AdmissionTicket(prepared["job_id"], prepared["context"]["worker_operation"]["token"])
                self.admission.cancel_ungranted_file_call(ticket)
            return response

    @staticmethod
    def _validate_host_operation(event: str, payload: Any) -> None:
        if event not in _TRACKED_HOST_EVENTS:
            raise AdmissionError("worker_operation_unsupported")
        if not isinstance(payload, Mapping):
            raise AdmissionError("worker_operation_invalid")
        if event == "file_management_request" and str(payload.get("action") or "").lower() in {"upload_start", "download_start"}:
            raise AdmissionError("worker_file_transfer_managed_request_required")
        if event == "quick_job_run" and str(payload.get("run_mode") or "system").lower() not in {"system", "currentuser"}:
            raise AdmissionError("worker_currentuser_terminal_unavailable")

    @contextmanager
    def _host_operation(self, hostname: str, service_mode: str, event: str, payload: Any):
        if event in _PASSIVE_HOST_EVENTS:
            if not self.native_worker:
                yield payload, {}
                return
            agent_id = self.registry.get_agent_id_for_host_mode(hostname, service_mode)
            agent = self.registry.snapshot().get(agent_id)
            if not agent:
                yield None, {}
                return
            with self._registration_lock:
                generation = self._registered_generations.get(agent["sid"])
            with self.admission.tunnel_control(generation):
                yield payload, {"expected_sid": agent["sid"]} if self.admission.protected else {}
            return
        yield self._prepare_host_operation(hostname, service_mode, event, payload)

    def _prepare_host_operation(self, hostname: str, service_mode: str, event: str, payload: Any) -> tuple[Optional[dict], dict]:
        self._validate_host_operation(event, payload)
        agent_id = self.registry.get_agent_id_for_host_mode(hostname, service_mode)
        agent = self.registry.snapshot().get(agent_id)
        if not agent:
            return None, {}
        if self._operation_versions.get(str(agent.get("sid") or "")) != 1:
            raise AdmissionError("worker_operation_capability_required")
        if event in _VNC_EVENTS and (agent["sid"] not in self._desktop_sids or payload.get("agent_id") != agent_id):
            raise AdmissionError("worker_desktop_terminal_unavailable")
        if event in _MAINTENANCE_EVENTS:
            if agent["sid"] not in self._maintenance_sids:
                raise AdmissionError("worker_operation_terminal_unavailable")
            if (service_mode.lower() != "system" or str(payload.get("hostname") or "").casefold() != hostname.casefold()
                    or (event == "patch_install_request" and payload.get("agent_id") != agent_id)
                    or (event == "agent_maintenance_request" and (
                        str(payload.get("guid") or "").upper() != agent["guid"] or payload.get("action") != "update_now"
                        or not isinstance(payload.get("operation_id"), str) or not payload["operation_id"].strip()))):
                raise AdmissionError("worker_operation_invalid")
        prepared = copy.deepcopy(dict(payload))
        context = prepared.get("context") or {}
        if not isinstance(context, dict) or "worker_operation" in context:
            raise AdmissionError("worker_operation_invalid")
        ticket = self.admission.admit(kind=event, hostname=hostname, agent_guid=str(agent.get("guid") or "").upper(), job_id=prepared.get("job_id"))
        prepared["job_id"] = ticket.job_id
        prepared["context"] = {**context, "worker_operation": ticket.wire()}
        if not self.admission.protected:
            return prepared, {}
        try:
            self._check_agent_dispatch(agent, ticket, event)
        except AdmissionError:
            # Nothing has reached the registry yet. Never use this path for
            # a lost response, or release an already granted operation.
            self.admission.cancel_before_dispatch(ticket, event)
            raise AdmissionError("worker_authority_unavailable") from None
        return prepared, {"expected_sid": agent["sid"]}

    def _check_agent_dispatch(self, agent, ticket: AdmissionTicket, event: str) -> None:
        sid = agent.get("sid") if agent else None
        with self._registration_lock:
            generation = self._registered_generations.get(sid)
        if not sid or generation is None or self._operation_versions.get(sid) != 1:
            raise AdmissionError("worker_placement_changed")
        self.admission.require_dispatch(ticket, event, str(agent.get("guid") or "").upper(), generation=generation)
        if not self.registry.owns_connection(agent["agent_id"], sid, agent["guid"], agent["hostname"]):
            raise AdmissionError("worker_placement_changed")

    def _receipt_agent_guid(self) -> str:
        for agent in self.registry.snapshot().values():
            if agent.get("sid") == request.sid and self._operation_versions.get(request.sid) == 1:
                return str(agent.get("guid") or "").upper()
        raise AdmissionError("worker_receipt_agent_unregistered")

    def _locked_agent_activity(self, conn, job_id: int):
        generation = None
        agent = next((entry for entry in self.registry.snapshot().values() if entry["sid"] == request.sid), None)
        if not agent:
            raise AdmissionError("worker_receipt_required")
        if self.native_worker:
            with self._registration_lock:
                generation = self._registered_generations.get(request.sid)
            if not self.admission.owns_registration(conn, generation):
                raise AdmissionError("worker_receipt_required")
        # The login GUID, current site assignment and activity target must agree.
        # Hold these rows through the write, including for pre-receipt Agents.
        lock = "" if getattr(conn, "_dialect", "") == "sqlite" else " FOR UPDATE OF h FOR SHARE OF d, ds"
        cursor = conn.execute("""
            SELECT h.metadata_json,d.status
            FROM activity_history h
            JOIN devices d ON LOWER(h.hostname)=LOWER(d.hostname)
            JOIN device_sites ds ON ds.device_hostname=d.hostname
            WHERE h.id=? AND UPPER(d.guid)=? AND ds.site_id=?
        """ + lock, (job_id, agent["guid"], self.site_id))
        try:
            row = cursor.fetchone()
        finally:
            cursor.close()
        if row is None or _normalize_device_security_status(row[1]) not in {"active", "online"}:
            raise AdmissionError("worker_receipt_required")
        metadata = _object(row[0] or "{}")
        return metadata, generation

    def _locked_operation_specific_result(self, conn, job_id):
        metadata, _ = self._locked_agent_activity(conn, job_id)
        operation = metadata.get("worker_operation")
        if not isinstance(operation, dict) or operation.get("site_id") != self.site_id or operation.get("kind") == "quick_job_run":
            raise AdmissionError("worker_receipt_unbound")
        return metadata

    def _locked_activity_metadata(self, conn, job_id: int, context: Optional[dict], *, progress: bool) -> dict:
        metadata, generation = self._locked_agent_activity(conn, job_id)
        reserved = metadata.get("worker_operation")
        if reserved is None:
            if (context and "worker_operation" in context) or "worker_operation" in metadata:
                raise AdmissionError("worker_receipt_required")
            return metadata
        if not progress or not isinstance(reserved, dict):
            raise AdmissionError("worker_receipt_required")
        if self.native_worker and (
            reserved.get("worker_guid") != self.worker_guid or reserved.get("site_id") != self.site_id
            or reserved.get("pod_uid") != self.admission.pod_uid or reserved.get("route_generation") != generation
        ):
            raise AdmissionError("worker_receipt_required")
        operation = wire_operation((context or {}).get("worker_operation"))
        if reserved.get("token") != operation["token"] or reserved.get("agent_guid") != self._receipt_agent_guid():
            raise AdmissionError("worker_receipt_unbound")
        return metadata

    def has_host_service_socket(self, hostname: str, service_mode: str) -> bool:
        return self.registry.is_host_mode_registered(hostname, service_mode)

    def has_registered_agents(self) -> bool:
        return bool(self.registry.snapshot())

    def registered_device_count(self) -> int:
        snapshot = self.registry.snapshot()
        devices: set[str] = set()
        for agent_id, meta in snapshot.items():
            guid = str((meta or {}).get("guid") or "").strip().upper()
            hostname = str((meta or {}).get("hostname") or "").strip().lower()
            if guid:
                devices.add(f"guid:{guid}")
            elif hostname:
                devices.add(f"host:{hostname}")
            elif agent_id:
                devices.add(f"agent:{agent_id}")
        return len(devices)


__all__ = ["SiteWorkerSocketRuntime", "SocketAgentAuthError"]
