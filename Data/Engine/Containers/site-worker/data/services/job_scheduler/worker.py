"""Ephemeral site worker process."""

from __future__ import annotations

import importlib
import importlib.util
import os


_EVENTLET_PREPATCH_ENV = "BOREALIS_SITE_WORKER_EVENTLET_PREPATCHED"


def _prepatch_eventlet_if_requested() -> None:
    if not str(os.environ.get("BOREALIS_SITE_WORKER_GUID") or "").strip():
        return
    requested = str(os.environ.get("BOREALIS_SITE_WORKER_SOCKETIO_ASYNC_MODE") or "eventlet").strip().lower() or "eventlet"
    if requested != "eventlet":
        return
    try:
        if importlib.util.find_spec("engineio.async_drivers.eventlet") is None:
            os.environ["BOREALIS_SITE_WORKER_SOCKETIO_ASYNC_MODE"] = "threading"
            return
        importlib.import_module("engineio.async_drivers.eventlet")
        import eventlet  # type: ignore

        eventlet.monkey_patch(thread=False)
        os.environ[_EVENTLET_PREPATCH_ENV] = "1"
    except Exception:
        os.environ["BOREALIS_SITE_WORKER_SOCKETIO_ASYNC_MODE"] = "threading"
        os.environ.pop(_EVENTLET_PREPATCH_ENV, None)
        return

    if os.environ.get("BOREALIS_CLUSTER_SITE_WORKER_ROUTES") == "1":
        # Psycopg detects gevent automatically, but its binary poll blocks
        # Eventlet's socket loop while an established query waits for a writer.
        from psycopg import waiting

        waiting.wait = waiting.wait_select


_prepatch_eventlet_if_requested()

import threading
import time
from typing import Any, Dict, Mapping, Optional

import psycopg
import requests
from sqlalchemy.engine import make_url
from sqlalchemy.exc import ArgumentError, OperationalError as PoolOperationalError

from Data.Engine.config import ENGINE_SECRET_PATH, initialise_engine_logger, load_runtime_config
from Data.Engine.identity_consumer import acquire_identity_consumer, require_worker_signing_masks
from Data.Engine.db import dbapi as sqlite3
from Data.Engine.services.ansible import EngineAnsibleRunner

from .queue import (
    WORKER_STATUS_IDLE,
    WORKER_STATUS_RUNNING,
    heartbeat_worker,
    register_worker,
    site_worker_remote_desktop_port,
    site_worker_remote_ops_port,
    stop_worker,
)
from .security import INTERNAL_TOKEN_HEADER, read_worker_internal_token
from .worker_admission import AdmissionError, WorkerAdmission, WorkerExpansionGuard
from .worker_socket import SiteWorkerSocketRuntime

LANE_AGENT_SOCKETS = "agent_sockets"

# No close at main() return: background key users may still be alive. Kernel
# process teardown releases the shared directory lock, including on SIGKILL.
_identity_consumer_fd: Optional[int] = None

_TRANSIENT_HEARTBEAT_DB_ERRORS = (
    "deadlock detected",
    "could not serialize access",
    "serialization failure",
    "lock timeout",
)

_TRANSIENT_WORKER_DB_ERRORS = _TRANSIENT_HEARTBEAT_DB_ERRORS + (
    "connection refused",
    "connection failed",
    "database system is starting up",
    "server closed the connection unexpectedly",
    "connection reset by peer",
    "connection timed out",
    "timeout expired",
    "the connection is closed",
)


class _NoopSocketIO:
    def start_background_task(self, target, *args, **kwargs):
        thread = threading.Thread(target=target, args=args, kwargs=kwargs, daemon=True)
        thread.start()
        return thread

    def emit(self, *_args, **_kwargs) -> None:
        return None


def _now_ts() -> int:
    return int(time.time())


def _db_factory(database_url: str, *, protected: bool = False, sslmode: str = "prefer"):
    if protected:
        # The CNPG uri has no SSL query argument. Carry the explicit mode
        # through the compatibility adapter to the actual driver.
        try:
            url = make_url(database_url)
        except (ArgumentError, ValueError):
            raise AdmissionError("worker_database_projection_invalid") from None
        if (sslmode not in {"require", "verify-ca", "verify-full"} or url.drivername != "postgresql"
                or url.host != "borealis-postgres-rw.borealis" or url.port != 5432 or url.query
                or url.database != "borealis" or url.username != "borealis" or not url.password):
            raise AdmissionError("worker_database_projection_invalid")

    def _factory():
        try:
            return sqlite3.connect(database_url, timeout=30, sslmode=sslmode)
        except (psycopg.OperationalError, PoolOperationalError) as exc:
            # Checkout precedes the DB adapter's query error mapping. Preserve
            # the cause for heartbeat classification and never retry work here.
            raise sqlite3.OperationalError("worker database checkout unavailable") from exc

    return _factory


def _db_exception_text(exc: BaseException) -> str:
    parts = [f"{type(exc).__name__}: {exc}"]
    for attr in ("__cause__", "__context__"):
        nested = getattr(exc, attr, None)
        if nested is not None and nested is not exc:
            parts.append(f"{type(nested).__name__}: {nested}")
    return " ".join(parts).lower()


def _is_transient_heartbeat_db_error(exc: BaseException) -> bool:
    text = _db_exception_text(exc)
    return any(marker in text for marker in _TRANSIENT_WORKER_DB_ERRORS)


def _rollback_quietly(conn: sqlite3.Connection) -> None:
    try:
        conn.rollback()
    except Exception:
        pass


def _connect_worker_db_with_retry(
    logger,
    db_factory,
    *,
    worker_guid: str,
    purpose: str,
    max_attempts: int = 30,
    sleep_fn=time.sleep,
):
    attempt = 1
    while True:
        try:
            return db_factory()
        except Exception as exc:
            if not _is_transient_heartbeat_db_error(exc) or attempt >= max_attempts:
                raise
            logger.warning(
                "site worker db unavailable; retrying worker_guid=%s purpose=%s attempt=%s/%s err=%s",
                worker_guid,
                purpose,
                attempt,
                max_attempts,
                exc,
            )
            sleep_fn(min(5.0, 0.5 * attempt))
            attempt += 1


def _stop_worker_quietly(logger, db_factory, *, worker_guid: str, container_name: str = "") -> None:
    try:
        conn = db_factory()
    except Exception as exc:
        if _is_transient_heartbeat_db_error(exc):
            logger.warning(
                "site worker db unavailable during stop; skip stop marker worker_guid=%s err=%s",
                worker_guid,
                exc,
            )
            return
        raise
    try:
        stop_worker(conn, worker_guid=worker_guid, container_name=container_name)
        conn.commit()
    except Exception as exc:
        _rollback_quietly(conn)
        if _is_transient_heartbeat_db_error(exc):
            logger.warning(
                "site worker stop marker skipped after transient db error worker_guid=%s err=%s",
                worker_guid,
                exc,
            )
            return
        raise
    finally:
        conn.close()


def _commit_worker_heartbeat(
    logger,
    conn: sqlite3.Connection,
    *,
    worker_guid: str,
    status: str,
    lanes,
    task_links,
    idle_since: Optional[int],
    claimed_count: Optional[int],
    container_name: str = "",
    native_owner: Optional[WorkerAdmission] = None,
    max_attempts: int = 3,
    sleep_fn=time.sleep,
) -> bool:
    attempt = 1
    while True:
        committing = False
        try:
            accepted = heartbeat_worker(
                conn,
                worker_guid=worker_guid,
                status=status,
                lanes=lanes,
                task_links=task_links,
                idle_since=idle_since,
                claimed_count=claimed_count,
                container_name=container_name,
                native_owner=native_owner,
            )
            if accepted and native_owner is not None and native_owner.protected:
                native_owner.confirm_heartbeat(conn, container_name)
                committing = True
            conn.commit()
            return accepted
        except Exception as exc:
            _rollback_quietly(conn)
            if native_owner is not None and native_owner.protected and (committing or isinstance(exc, AdmissionError)):
                return False
            if not _is_transient_heartbeat_db_error(exc):
                raise
            if attempt >= max_attempts:
                logger.warning(
                    "site worker heartbeat transient db error; skipping heartbeat worker_guid=%s attempts=%s err=%s",
                    worker_guid,
                    max_attempts,
                    exc,
                )
                return False
            logger.warning(
                "site worker heartbeat transient db error; retrying worker_guid=%s attempt=%s/%s err=%s",
                worker_guid,
                attempt,
                max_attempts,
                exc,
            )
            sleep_fn(min(1.5, 0.25 * attempt))
            attempt += 1


def _api_base_url() -> str:
    return str(os.environ.get("BOREALIS_INTERNAL_API_BASE_URL") or "http://127.0.0.1:5000").rstrip("/")


def _get_internal(token: str, path: str, *, timeout: float = 15.0) -> Dict[str, Any]:
    with requests.get(f"{_api_base_url()}{path}", headers={INTERNAL_TOKEN_HEADER: token}, timeout=timeout, allow_redirects=False) as response:
        if response.status_code != 200:
            raise requests.HTTPError(f"Scheduler lookup returned HTTP {response.status_code}")
        payload = response.json()
    return dict(payload) if isinstance(payload, Mapping) else {}


def _service_log(logger):
    def _log(service: str, message: str, scope=None, level: str = "INFO") -> None:
        numeric = getattr(__import__("logging"), str(level or "INFO").upper(), None)
        try:
            logger.log(numeric or 20, "[service:%s]%s %s", service, f"[{scope}]" if scope else "", message)
        except Exception:
            pass

    return _log


def _remote_ops_route_metadata(*, worker_guid: str, host: str, port: int, remote_desktop_port: int = 0) -> Dict[str, Any]:
    return {
        "remote_ops_socket": {
            "host": str(host or "127.0.0.1"),
            "path": "/socket.io/",
            "port": int(port or 0),
            "worker_guid": str(worker_guid or ""),
        },
        "remote_desktop_guacamole": {
            "host": str(host or "127.0.0.1"),
            "scheme": "http",
            "path": "/remote-desktop/vnc/guacamole",
            "path_prefix": "/remote-desktop/vnc",
            "port": int(remote_desktop_port or 0),
            "worker_guid": str(worker_guid or ""),
        },
    }


def _attach_ansible_runner(socket_runtime: SiteWorkerSocketRuntime, logger, db_factory) -> None:
    ansible_runner = EngineAnsibleRunner(
        socketio=_NoopSocketIO(),
        db_conn_factory=db_factory,
        service_log=_service_log(logger),
        logger=logger.getChild("ansible.runner"),
    )
    if hasattr(socket_runtime, "set_ansible_runner"):
        socket_runtime.set_ansible_runner(ansible_runner)


def _agent_online_window_seconds() -> int:
    try:
        return max(60, int(str(os.environ.get("BOREALIS_AGENT_ONLINE_WINDOW_SECONDS") or "300").strip() or "300"))
    except Exception:
        return 300


def _online_site_device_count(token: str, *, site_id: int, window_seconds: Optional[int] = None) -> Optional[int]:
    if site_id <= 0:
        return None
    window = int(window_seconds or _agent_online_window_seconds())
    try:
        payload = _get_internal(
            token,
            f"/api/internal/job-scheduler/online-sites?site_id={site_id}&window_seconds={window}",
            timeout=10.0,
        )
    except (requests.RequestException, ValueError):
        return None
    counts = payload.get("site_online_device_counts")
    if not isinstance(counts, Mapping) or any(key != str(site_id) for key in counts):
        return None
    # The scheduler omits sites with zero online devices from a successful response.
    count = counts.get(str(site_id), 0)
    return count if type(count) is int and count >= 0 else None


def _agent_socket_task_links(connected_device_count: int) -> list[Dict[str, Any]]:
    count = max(0, int(connected_device_count or 0))
    if count <= 0:
        return []
    noun = "Device" if count == 1 else "Devices"
    return [
        {
            "kind": LANE_AGENT_SOCKETS,
            "label": f"{count} {noun} Connected",
            "count": count,
        }
    ]


def _agent_online_task_links(online_device_count: int) -> list[Dict[str, Any]]:
    count = max(0, int(online_device_count or 0))
    if count <= 0:
        return []
    noun = "Device" if count == 1 else "Devices"
    return [
        {
            "kind": "agent_online",
            "label": f"{count} {noun} Online",
            "count": count,
        }
    ]


def _lanes_with_agent_sockets(lanes: list[str], connected_device_count: int, online_device_count: int = 0) -> list[str]:
    current = [str(lane) for lane in lanes or [] if str(lane or "").strip()]
    if (connected_device_count > 0 or online_device_count > 0) and LANE_AGENT_SOCKETS not in current:
        current.append(LANE_AGENT_SOCKETS)
    return current


def run_authenticated_worker() -> None:
    """Private C2 composition only. Never infer identity from an absent VIP."""
    from .worker_result import verify_worker_effect
    run_protected_worker(WorkerExpansionGuard(
        os.environ.get("BOREALIS_INSTALLATION_ID", ""), verify_worker_effect, authenticated=True))


def run_protected_worker(guard: WorkerExpansionGuard) -> None:
    """Private composition only. No CLI, environment switch or default verifier."""
    if guard is None:
        raise AdmissionError("worker_authority_unavailable")
    main(expansion=guard)


def main(*, expansion: WorkerExpansionGuard | None = None) -> None:
    global _identity_consumer_fd
    if expansion is not None and (
        not isinstance(expansion, WorkerExpansionGuard)
        or os.environ.get("BOREALIS_CLUSTER_SITE_WORKER_ROUTES") != "1"
    ):
        raise AdmissionError("worker_authority_unavailable")
    secret_path = os.path.expanduser(os.environ.get("BOREALIS_ENGINE_SECRET_PATH") or str(ENGINE_SECRET_PATH))
    identity_root = os.path.dirname(os.path.abspath(secret_path))
    _identity_consumer_fd = acquire_identity_consumer(identity_root)
    require_worker_signing_masks(identity_root)
    token = read_worker_internal_token(identity_root)
    settings = load_runtime_config(load_session_key=False)
    logger = initialise_engine_logger(settings, name="borealis.site_worker")
    if expansion is None:
        db_factory = _db_factory(settings.database_url)
    else:
        db_factory = _db_factory(settings.database_url, protected=True, sslmode=settings.db_sslmode)
    worker_guid = str(os.environ.get("BOREALIS_SITE_WORKER_GUID") or "").strip()
    site_id = int(str(os.environ.get("BOREALIS_SITE_WORKER_SITE_ID") or "0").strip() or "0")
    container_name = str(os.environ.get("BOREALIS_SITE_WORKER_CONTAINER_NAME") or f"site-worker-{worker_guid}").strip()
    remote_ops_host = str(os.environ.get("BOREALIS_SITE_WORKER_REMOTE_OPS_HOST") or "127.0.0.1").strip() or "127.0.0.1"
    remote_ops_bind_host = (
        str(os.environ.get("BOREALIS_SITE_WORKER_BIND_HOST") or remote_ops_host).strip()
        or remote_ops_host
    )
    try:
        remote_ops_port = int(str(os.environ.get("BOREALIS_SITE_WORKER_REMOTE_OPS_PORT") or "0").strip() or "0")
    except Exception:
        remote_ops_port = 0
    if remote_ops_port <= 0:
        remote_ops_port = site_worker_remote_ops_port(worker_guid, site_id)
    try:
        remote_desktop_port = int(str(os.environ.get("BOREALIS_SITE_WORKER_REMOTE_DESKTOP_PORT") or "0").strip() or "0")
    except Exception:
        remote_desktop_port = 0
    if remote_desktop_port <= 0:
        remote_desktop_port = site_worker_remote_desktop_port(worker_guid, site_id)
    idle_ttl = max(300, int(str(os.environ.get("BOREALIS_SITE_WORKER_IDLE_TTL_SECONDS") or "300").strip() or "300"))
    if not worker_guid or site_id <= 0:
        raise RuntimeError("site worker requires BOREALIS_SITE_WORKER_GUID and BOREALIS_SITE_WORKER_SITE_ID")
    socket_runtime = SiteWorkerSocketRuntime(
        worker_guid=worker_guid,
        site_id=site_id,
        host=remote_ops_bind_host,
        port=remote_ops_port,
        shell_port=settings.wireguard_shell_port,
        guacamole_host=remote_ops_bind_host,
        guacamole_port=remote_desktop_port,
        internal_bearer=token,
        internal_api_base_url=_api_base_url(),
        db_conn_factory=db_factory,
        logger=logger.getChild("remote_ops"),
        service_log=_service_log(logger),
        expansion=expansion,
    )
    _attach_ansible_runner(socket_runtime, logger, db_factory)
    socket_runtime.start()
    # K3s publishes placement from observed Pod identity, even on a single Engine.
    if not socket_runtime.native_worker:
        conn = _connect_worker_db_with_retry(
            logger,
            db_factory,
            worker_guid=worker_guid,
            purpose="register",
        )
        try:
            register_worker(
                conn,
                worker_guid=worker_guid,
                container_name=container_name,
                site_id=site_id,
                status=WORKER_STATUS_RUNNING,
                upstream_host=remote_ops_host,
                upstream_port=remote_ops_port,
                route_metadata=_remote_ops_route_metadata(
                    worker_guid=worker_guid,
                    host=remote_ops_host,
                    port=remote_ops_port,
                    remote_desktop_port=remote_desktop_port,
                ),
            )
            conn.commit()
        finally:
            conn.close()
    idle_since = None

    exit_reason = "shutdown"
    try:
        while True:
            socket_runtime.reconcile_agent_connections()
            try:
                agent_device_count = socket_runtime.registered_device_count()
            except Exception:
                agent_device_count = None
            online_device_total = 0 if agent_device_count else _online_site_device_count(token, site_id=site_id)
            confirmed_idle = agent_device_count == 0 and online_device_total == 0
            if not confirmed_idle:
                idle_since = None
            elif idle_since is None:
                idle_since = _now_ts()
            try:
                conn = db_factory()
            except Exception as exc:
                if _is_transient_heartbeat_db_error(exc):
                    logger.warning(
                        "site worker db unavailable; skipping heartbeat worker_guid=%s err=%s",
                        worker_guid,
                        exc,
                    )
                    time.sleep(3.0)
                    continue
                raise
            try:
                _commit_worker_heartbeat(
                    logger,
                    conn,
                    worker_guid=worker_guid,
                    status=WORKER_STATUS_IDLE if confirmed_idle else WORKER_STATUS_RUNNING,
                    lanes=_lanes_with_agent_sockets([], agent_device_count or 0, online_device_total or 0),
                    task_links=_agent_socket_task_links(agent_device_count or 0) + _agent_online_task_links(online_device_total or 0),
                    idle_since=idle_since,
                    # Active ownership belongs to durable admission, not
                    # connected-device heartbeat or idle status.
                    claimed_count=None,
                    native_owner=socket_runtime.admission if socket_runtime.native_worker else None,
                    container_name=container_name,
                )
            finally:
                conn.close()
            if not socket_runtime.native_worker and idle_since is not None and (_now_ts() - idle_since) >= idle_ttl:
                exit_reason = "idle_ttl"
                logger.info(
                    "site worker idle ttl reached; exiting worker_guid=%s site_id=%s idle_seconds=%s",
                    worker_guid,
                    site_id,
                    _now_ts() - idle_since,
                )
                return
            time.sleep(3.0)
    except BaseException as exc:
        exit_reason = f"exception:{type(exc).__name__}"
        logger.exception(
            "site worker main loop failed worker_guid=%s site_id=%s",
            worker_guid,
            site_id,
        )
        raise
    finally:
        logger.info(
            "site worker stopping worker_guid=%s site_id=%s reason=%s",
            worker_guid,
            site_id,
            exit_reason,
        )
        if not socket_runtime.native_worker:
            _stop_worker_quietly(
                logger,
                db_factory,
                worker_guid=worker_guid,
                container_name=container_name,
            )


if __name__ == "__main__":
    main()
