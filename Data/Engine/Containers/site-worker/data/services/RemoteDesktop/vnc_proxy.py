# ======================================================
# Data\Engine\services\RemoteDesktop\vnc_proxy.py
# Description: Guacamole tunnel proxy for Borealis VNC sessions.
#
# API Endpoints (if applicable): None
# ======================================================

"""Guacamole WebSocket proxy that bridges browser sessions to local guacd."""
from __future__ import annotations

import asyncio
import logging
import threading
import uuid
from dataclasses import dataclass
from typing import Any, Callable, Dict, Optional, Tuple
from urllib.parse import parse_qs, urlsplit

import websockets

from .guacamole_proxy import (
    DEFAULT_GUACD_HOST,
    DEFAULT_GUACD_PORT,
    GUACAMOLE_WS_PATH,
    GuacdCleanupError,
    GuacamoleSessionRegistry,
    proxy_guacamole_vnc_session,
)

GUACAMOLE_WEBSOCKET_SUBPROTOCOL = "guacamole"
_MAX_MESSAGE_SIZE = 100_000_000


@dataclass
class ActiveVncConnection:
    connection_id: str
    websocket: Any
    session_id: str
    participant_id: str
    agent_id: str
    operator_id: str
    role: str
    protocol: str
    revoked: threading.Event
    operator_disconnected: threading.Event
    input_guard: Callable


class VncProxyServer:
    def __init__(
        self,
        *,
        host: str,
        port: int,
        guacamole_registry: GuacamoleSessionRegistry,
        logger: logging.Logger,
        emit_agent_event: Optional[Callable[[str, str, Any], bool]] = None,
        resolver: Optional[Callable[[str], Optional[Tuple[str, int]]]] = None,
        guacamole_path: str = GUACAMOLE_WS_PATH,
        guacd_host: str = DEFAULT_GUACD_HOST,
        guacd_port: int = DEFAULT_GUACD_PORT,
        ssl_context: Optional[Any] = None,
    ) -> None:
        self.host = host
        self.port = port
        self.guacamole_registry = guacamole_registry
        self.logger = logger
        self._emit_agent_event = emit_agent_event
        self._resolver = resolver
        self.guacamole_path = str(guacamole_path or GUACAMOLE_WS_PATH)
        self.guacd_host = str(guacd_host or DEFAULT_GUACD_HOST)
        self.guacd_port = int(guacd_port or DEFAULT_GUACD_PORT)
        self.ssl_context = ssl_context
        self._thread: Optional[threading.Thread] = None
        self._loop: Optional[asyncio.AbstractEventLoop] = None
        self._ready = threading.Event()
        self._failed = threading.Event()
        self._active_connections_lock = threading.RLock()
        self._active_connections: Dict[str, ActiveVncConnection] = {}

    def ensure_started(self, timeout: float = 3.0) -> bool:
        if self._thread and self._thread.is_alive():
            return not self._failed.is_set()
        self._failed.clear()
        self._ready.clear()
        self._thread = threading.Thread(target=self._run, daemon=True)
        self._thread.start()
        self._ready.wait(timeout)
        return not self._failed.is_set()

    def _run(self) -> None:
        try:
            asyncio.run(self._serve())
        except Exception as exc:
            self._failed.set()
            self.logger.error("Guacamole VNC proxy server failed: %s", exc)
            self._ready.set()

    async def _serve(self) -> None:
        self.logger.info("Starting Guacamole VNC proxy on %s:%s", self.host, self.port)
        self._loop = asyncio.get_running_loop()
        try:
            server = await websockets.serve(
                self._handle_client,
                self.host,
                self.port,
                ssl=self.ssl_context,
                max_size=_MAX_MESSAGE_SIZE,
                ping_interval=20,
                ping_timeout=20,
                subprotocols=[GUACAMOLE_WEBSOCKET_SUBPROTOCOL],
            )
        except Exception:
            self._failed.set()
            self._ready.set()
            raise
        self._ready.set()
        await server.wait_closed()

    async def _handle_client(self, websocket, path: Optional[str] = None) -> None:
        raw_path = path or getattr(websocket, "path", "") or ""
        if not raw_path:
            request = getattr(websocket, "request", None)
            raw_path = getattr(request, "path", "") or raw_path
        parsed = urlsplit(raw_path)
        normalized_path = parsed.path or ""
        if normalized_path and not normalized_path.startswith("/"):
            normalized_path = f"/{normalized_path}"
        if normalized_path != self.guacamole_path:
            self.logger.warning("Guacamole proxy rejected invalid path")
            await websocket.close(code=1008, reason="guacamole_required")
            return
        await self._handle_guacamole_client(websocket, parsed, raw_path)

    async def _handle_guacamole_client(self, websocket: Any, parsed: Any, raw_path: str) -> None:
        query = parse_qs(parsed.query or "")
        token = (query.get("token") or [""])[0]
        # Reserve one opener atomically with disconnect. Only a completely
        # joined, pre-confirmation transport failure may return this ticket.
        with self._active_connections_lock:
            session = self.guacamole_registry.consume(token)
            if session:
                connection_id = self._register_active_connection(session, websocket)
        if not session:
            await websocket.close(code=1008, reason="invalid_session")
            return
        reason = "session_end"
        retry = False
        settled = "Failed"
        try:
            with session.input_guard():
                if session.revoked.is_set():
                    raise PermissionError("desktop_session_revoked")
            await proxy_guacamole_vnc_session(
                websocket=websocket, session=session, logger=self.logger.getChild("guacamole"),
                guacd_host=self.guacd_host, guacd_port=self.guacd_port,
            )
            settled = "Completed"
        except websockets.exceptions.ConnectionClosed:
            reason, settled = "client_closed", "Completed"
        except GuacdCleanupError:
            # A writer with unknown closure is not a terminal receipt.
            settled = None
            reason = "guacd_cleanup_failed"
            self.logger.error("Desktop writer closure uncertain, retaining admission")
            await websocket.close(code=1011, reason="guacamole_unavailable")
        except Exception as exc:
            reason = "guacamole_unavailable"
            retry = not isinstance(exc, PermissionError) and not session.confirmed
            self.logger.warning("Desktop bridge failed (%s)", type(exc).__name__)
            await websocket.close(code=1011, reason=reason)
        finally:
            with self._active_connections_lock:
                self._unregister_active_connection(connection_id)
                restored = retry and self.guacamole_registry.restore_unconfirmed(session)
            if not restored:
                session.password = ""
                if settled:
                    session.dispose(settled)
            if callable(session.on_close):
                try:
                    session.on_close(reason)
                except Exception:
                    self.logger.warning("Desktop close notification failed")

    def _register_active_connection(self, session: Any, websocket: Any) -> str:
        connection_id = uuid.uuid4().hex
        record = ActiveVncConnection(
            connection_id=connection_id,
            websocket=websocket,
            session_id=session.session_id or "",
            participant_id=session.participant_id or "",
            agent_id=session.agent_id or "",
            operator_id=session.operator_id or "",
            role=session.role or "",
            protocol=session.protocol, revoked=session.revoked, input_guard=session.input_guard,
            operator_disconnected=session.operator_disconnected,
        )
        with self._active_connections_lock:
            self._active_connections[connection_id] = record
        return connection_id

    def _unregister_active_connection(self, connection_id: str) -> None:
        with self._active_connections_lock:
            self._active_connections.pop(connection_id, None)

    async def _close_websocket(self, websocket: Any, *, reason: str) -> None:
        try:
            await websocket.close(code=4000, reason=(reason or "vnc_session_closed")[:120])
        except Exception:
            pass

    def _close_matching_connections(self, predicate: Callable[[ActiveVncConnection], bool], *, reason: str) -> int:
        loop = self._loop
        with self._active_connections_lock:
            revoked = self.guacamole_registry.revoke_matching(predicate)
            targets = []
            for record in self._active_connections.values():
                if predicate(record):
                    # A later operator close cannot reclassify an Agent loss.
                    if reason == "operator_disconnect" and not record.revoked.is_set():
                        record.operator_disconnected.set()
                    record.revoked.set()
                    targets.append(record.websocket)
        if loop is None or loop.is_closed():
            return revoked
        for websocket in targets:
            try:
                asyncio.run_coroutine_threadsafe(
                    self._close_websocket(websocket, reason=reason),
                    loop,
                )
            except Exception:
                self.logger.debug("Failed to schedule Guacamole VNC websocket close.", exc_info=True)
        return revoked + len(targets)

    def participant_id(self, agent_id: str, session_id: str, operator_id: str,
                       generation: int, device_guid: str) -> str:
        def matches(viewer):
            return (viewer.protocol == "vnc" and viewer.agent_id == agent_id
                    and viewer.session_id == session_id and viewer.operator_id == operator_id
                    and not viewer.revoked.is_set())

        # Reserve/restore use the same lock. Never hold it across a database read.
        with self._active_connections_lock:
            viewer = next((v for v in self._active_connections.values() if matches(v)), None)
            if viewer is None:
                viewer = self.guacamole_registry.pending_viewer(matches)
        if viewer is None:
            return ""
        with viewer.input_guard(generation, device_guid):
            return viewer.participant_id if not viewer.revoked.is_set() else ""

    def disconnect_agent(self, agent_id: str) -> int:
        return self._close_matching_connections(
            lambda record: record.agent_id == agent_id, reason="agent_disconnected",
        )

    def disconnect(self, *, agent_id: str, protocol: str, session_id: str,
                   participant_id: str, operator_id: str, close_session: bool) -> int:
        def matches(record):
            if (record.agent_id, record.protocol, record.session_id) != (agent_id, protocol, session_id):
                return False
            if protocol == "rdp":
                return bool(operator_id and record.operator_id == operator_id)
            # The API broker authorizes collaborative close. A participant
            # leaving alone must never disconnect another operator.
            return close_session or (record.operator_id == operator_id and
                                      (not participant_id or record.participant_id == participant_id))
        return self._close_matching_connections(matches, reason="operator_disconnect")


def _ensure_guacamole_registry(context: Any, logger: logging.Logger) -> GuacamoleSessionRegistry:
    registry = getattr(context, "guacamole_vnc_registry", None)
    if registry is None:
        ttl = int(getattr(context, "vnc_session_ttl_seconds", 120))
        registry = GuacamoleSessionRegistry(ttl_seconds=ttl, logger=logger)
        setattr(context, "guacamole_vnc_registry", registry)
    return registry


def ensure_guacamole_vnc_proxy(
    context: Any,
    *,
    logger: Optional[logging.Logger] = None,
    resolver: Optional[Callable[[str], Optional[Tuple[str, int]]]] = None,
) -> Optional[GuacamoleSessionRegistry]:
    if logger is None:
        logger = context.logger if hasattr(context, "logger") else logging.getLogger("borealis.engine.vnc")

    guacamole_registry = _ensure_guacamole_registry(context, logger)
    proxy = getattr(context, "vnc_proxy", None)
    if proxy is None:
        proxy = VncProxyServer(
            host=str(getattr(context, "vnc_ws_host", "0.0.0.0")),
            port=int(getattr(context, "vnc_ws_port", 4823)),
            logger=logger.getChild("vnc_proxy"),
            guacamole_registry=guacamole_registry,
            emit_agent_event=getattr(context, "emit_agent_event", None),
            resolver=resolver,
            guacamole_path=str(getattr(context, "guacamole_vnc_ws_path", GUACAMOLE_WS_PATH)),
            guacd_host=str(getattr(context, "guacd_host", DEFAULT_GUACD_HOST)),
            guacd_port=int(getattr(context, "guacd_port", DEFAULT_GUACD_PORT)),
            ssl_context=None,
        )
        setattr(context, "vnc_proxy", proxy)
    else:
        proxy.guacamole_registry = guacamole_registry
        proxy.guacamole_path = str(getattr(context, "guacamole_vnc_ws_path", GUACAMOLE_WS_PATH))
        proxy.guacd_host = str(getattr(context, "guacd_host", DEFAULT_GUACD_HOST))
        proxy.guacd_port = int(getattr(context, "guacd_port", DEFAULT_GUACD_PORT))
        if resolver is not None:
            try:
                proxy._resolver = resolver
            except Exception:
                pass

    if not proxy.ensure_started():
        logger.warning("Guacamole VNC proxy failed to start")
        return None
    return guacamole_registry


__all__ = [
    "GUACAMOLE_WEBSOCKET_SUBPROTOCOL",
    "VncProxyServer",
    "ensure_guacamole_vnc_proxy",
]
