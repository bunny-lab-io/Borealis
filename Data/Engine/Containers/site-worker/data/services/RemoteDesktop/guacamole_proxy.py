# ======================================================
# Data\Engine\services\RemoteDesktop\guacamole_proxy.py
# Description: Apache Guacamole tunnel support for Borealis remote desktop sessions.
#
# API Endpoints (if applicable): None
# ======================================================

"""Server-side Guacamole tunnel bridge for VNC and RDP over Borealis WireGuard."""
from __future__ import annotations

import asyncio
import codecs
import logging
import socket
import threading
import time
import uuid
from contextlib import nullcontext
from dataclasses import dataclass, field
from typing import Any, Callable, Dict, List, Optional, Tuple

from websockets.exceptions import ConnectionClosed


GUACAMOLE_WS_PATH = "/remote-desktop/vnc/guacamole"
GUACAMOLE_PROTOCOL_VERSION = "VERSION_1_5_0"
DEFAULT_GUACD_HOST = "127.0.0.1"
DEFAULT_GUACD_PORT = 4822
_GUACD_CONNECT_TIMEOUT_SECONDS = 3.0
_GUACD_HANDSHAKE_TIMEOUT_SECONDS = 5.0
_GUACD_READY_ATTEMPTS = 5
_GUACD_READY_RETRY_DELAY_SECONDS = 1.25
_GUACD_READY_DEADLINE_SECONDS = 20.0
_GUACD_BACKEND_VERIFY_SECONDS = 4.0
_RETRYABLE_GUACD_BACKEND_STATUSES = {"519"}
_GUACAMOLE_VNC_AUTORETRY = "3"
_GUACAMOLE_FIRST_FRAME_OPCODES = {
    "arc",
    "blob",
    "cfill",
    "copy",
    "cstroke",
    "cursor",
    "dispose",
    "distort",
    "end",
    "img",
    "jpeg",
    "png",
    "rect",
    "set",
    "size",
    "sync",
    "transfer",
    "webp",
}
_GUACAMOLE_VNC_PERFORMANCE_ARGUMENTS: Dict[int, Dict[str, str]] = {
    -2: {"compress-level": "1", "quality-level": "3", "force-lossless": ""},
    -1: {"compress-level": "3", "quality-level": "5", "force-lossless": ""},
    0: {"compress-level": "", "quality-level": "", "force-lossless": ""},
    1: {"compress-level": "7", "quality-level": "8", "force-lossless": ""},
    2: {"compress-level": "9", "quality-level": "9", "force-lossless": "true"},
}
_GUACAMOLE_VNC_IMAGE_MIMETYPES: Dict[int, Tuple[str, str, str]] = {
    -2: ("image/jpeg", "image/webp", "image/png"),
    -1: ("image/jpeg", "image/webp", "image/png"),
    0: ("image/png", "image/jpeg", "image/webp"),
    1: ("image/webp", "image/png", "image/jpeg"),
    2: ("image/png", "image/webp", "image/jpeg"),
}
_GUACAMOLE_VNC_CODEC_MIMETYPES: Dict[str, Tuple[str, ...]] = {
    "jpeg": ("image/jpeg",),
    "png": ("image/png",),
}
_GUACAMOLE_RDP_SPEED_ARGUMENTS: Dict[str, str] = {
    "color-depth": "16",
    "force-lossless": "false",
    "enable-wallpaper": "false",
    "enable-theming": "false",
    "enable-font-smoothing": "false",
    "enable-full-window-drag": "false",
    "enable-desktop-composition": "false",
    "enable-menu-animations": "false",
    "disable-bitmap-caching": "false",
    "disable-offscreen-caching": "false",
    "disable-glyph-caching": "false",
    "disable-gfx": "false",
}
_GUACAMOLE_RDP_QUALITY_ARGUMENTS: Dict[str, str] = {
    "color-depth": "24",
    "force-lossless": "true",
    "enable-wallpaper": "true",
    "enable-theming": "true",
    "enable-font-smoothing": "true",
    "enable-full-window-drag": "true",
    "enable-desktop-composition": "true",
    "enable-menu-animations": "true",
    "disable-bitmap-caching": "false",
    "disable-offscreen-caching": "false",
    "disable-glyph-caching": "false",
    "disable-gfx": "false",
}


@dataclass
class GuacamoleVncSession:
    token: str = field(repr=False)
    agent_id: str
    host: str
    port: int
    password: str = field(repr=False)
    created_at: float
    expires_at: float
    protocol: str = "vnc"
    username: str = ""
    domain: str = ""
    security: str = ""
    ignore_cert: bool = False
    operator_id: Optional[str] = None
    session_id: str = ""
    participant_id: str = ""
    role: str = ""
    width: int = 1024
    height: int = 768
    dpi: int = 96
    performance_preference: int = 0
    image_codec: str = ""
    restart_tunnel: Optional[Callable[[str], None]] = None
    confirm_transport: Optional[Callable[[str], None]] = None
    on_open: Optional[Callable[[], None]] = None
    on_close: Optional[Callable[[str], None]] = None
    on_first_frame: Optional[Callable[[str], None]] = None
    input_guard: Callable = nullcontext
    settled: Optional[Callable[[str], None]] = None
    revoked: threading.Event = field(default_factory=threading.Event)
    confirmed: bool = False
    operator_disconnected: threading.Event = field(default_factory=threading.Event)

    def dispose(self, status: str) -> None:
        self.revoked.set()
        self.password = ""
        if self.settled:
            self.settled(status)


class GuacdCleanupError(RuntimeError):
    """The original writer did not prove closure. Retain its admission."""


class GuacdBackendRetryableError(RuntimeError):
    def __init__(self, status: str, message: str) -> None:
        super().__init__(f"guacd_backend_retryable status={status} message={message}")
        self.status = status
        self.message = message


class GuacamoleSessionRegistry:
    def __init__(self, ttl_seconds: int, logger: logging.Logger) -> None:
        self.ttl_seconds = max(30, int(ttl_seconds))
        self.logger = logger
        self._lock = threading.Lock()
        self._sessions: Dict[str, GuacamoleVncSession] = {}

    def _cleanup(self, now: Optional[float] = None) -> None:
        current = now if now is not None else time.time()
        expired = [token for token, session in self._sessions.items() if session.expires_at <= current]
        for token in expired:
            self._sessions.pop(token).dispose("Failed")

    def expire(self) -> None:
        with self._lock:
            self._cleanup()

    def create(
        self,
        *,
        agent_id: str,
        host: str,
        port: int,
        password: str,
        protocol: str = "vnc",
        username: str = "",
        domain: str = "",
        security: str = "",
        ignore_cert: bool = False,
        operator_id: Optional[str] = None,
        session_id: str = "",
        participant_id: str = "",
        role: str = "",
        width: int = 1024,
        height: int = 768,
        dpi: int = 96,
        performance_preference: int = 0,
        image_codec: str = "",
        restart_tunnel: Optional[Callable[[str], None]] = None,
        confirm_transport: Optional[Callable[[str], None]] = None,
        on_open: Optional[Callable[[], None]] = None,
        on_close: Optional[Callable[[str], None]] = None,
        on_first_frame: Optional[Callable[[str], None]] = None,
        input_guard: Callable = nullcontext,
        settled: Optional[Callable[[str], None]] = None,
        deadline: Optional[float] = None,
    ) -> GuacamoleVncSession:
        token = uuid.uuid4().hex
        now = time.time()
        session = GuacamoleVncSession(
            token=token,
            agent_id=agent_id,
            host=host,
            port=port,
            password=password,
            protocol="rdp" if str(protocol or "").strip().lower() == "rdp" else "vnc",
            username=str(username or ""),
            domain=str(domain or ""),
            security=str(security or "").strip().lower(),
            ignore_cert=bool(ignore_cert),
            created_at=now,
            expires_at=min(now + self.ttl_seconds, deadline) if deadline is not None else now + self.ttl_seconds,
            input_guard=input_guard,
            settled=settled,
            operator_id=operator_id,
            session_id=session_id,
            participant_id=participant_id,
            role=role,
            width=max(1, int(width or 1024)),
            height=max(1, int(height or 768)),
            dpi=max(1, int(dpi or 96)),
            performance_preference=normalize_guacamole_performance_preference(performance_preference),
            image_codec=normalize_guacamole_image_codec(image_codec),
            restart_tunnel=restart_tunnel,
            confirm_transport=confirm_transport,
            on_open=on_open,
            on_close=on_close,
            on_first_frame=on_first_frame,
        )
        with self._lock:
            self._cleanup(now)
            if session.expires_at <= now:
                raise ValueError("desktop_authorization_expired")
            self._sessions[token] = session
        return session

    def consume(self, token: str) -> Optional[GuacamoleVncSession]:
        if not token:
            return None
        with self._lock:
            self._cleanup()
            session = self._sessions.pop(token, None)
        return session

    def restore_unconfirmed(self, session: GuacamoleVncSession) -> bool:
        # Caller owns the only connection and has joined all of its work.
        # Never mint a fresh deadline or restore revoked/confirmed authority.
        with self._lock:
            if session.confirmed or session.revoked.is_set() or session.expires_at <= time.time() or session.token in self._sessions:
                return False
            self._sessions[session.token] = session
            return True

    def lookup(self, token: str) -> Optional[GuacamoleVncSession]:
        if not token:
            return None
        with self._lock:
            self._cleanup()
            return self._sessions.get(token)

    def pending_viewer(self, matches: Callable) -> Optional[GuacamoleVncSession]:
        with self._lock:
            self._cleanup()
            return next((viewer for viewer in self._sessions.values() if matches(viewer)), None)

    def revoke(self, token: str) -> bool:
        return bool(token and self.revoke_matching(lambda item: item.token == token))

    def revoke_agent(self, agent_id: str) -> int:
        return self.revoke_matching(lambda item: item.agent_id == agent_id) if agent_id else 0

    def revoke_matching(self, predicate: Callable) -> int:
        with self._lock:
            self._cleanup()
            tokens = [key for key, item in self._sessions.items() if predicate(item)]
            for key in tokens:
                self._sessions.pop(key).dispose("Skipped")
            return len(tokens)


def _authorized_write(session: GuacamoleVncSession, writer: Any, data: bytes, *, displayed: bool = False) -> bool:
    # Order the actual buffer write with route withdrawal. Never hold a
    # database lock across network backpressure or a browser read.
    with session.input_guard():
        if session.revoked.is_set():
            # HTTP disconnect and the browser's last WebSocket message can
            # arrive out of order. Drop that input without failing a viewer
            # that reached a frame and was explicitly closed by its operator.
            if displayed and session.operator_disconnected.is_set():
                return False
            raise PermissionError("desktop_session_revoked")
        writer.write(data)
        return True


def encode_instruction(opcode: Any, *args: Any) -> str:
    parts = ["" if opcode is None else str(opcode)]
    parts.extend("" if arg is None else str(arg) for arg in args)
    encoded = [f"{len(part)}.{part}" for part in parts]
    return ",".join(encoded) + ";"


def normalize_guacamole_performance_preference(value: Any) -> int:
    try:
        if isinstance(value, bool):
            raise ValueError("bool_not_supported")
        normalized = int(value)
    except (TypeError, ValueError):
        normalized = 0
    return max(-2, min(2, normalized))


def normalize_guacamole_image_codec(value: Any) -> str:
    normalized = str(value or "").strip().lower()
    if normalized in {"jpg", "jpeg"}:
        return "jpeg"
    if normalized == "png":
        return "png"
    return ""


def guacamole_vnc_performance_arguments(preference: Any) -> Dict[str, str]:
    normalized = normalize_guacamole_performance_preference(preference)
    return dict(_GUACAMOLE_VNC_PERFORMANCE_ARGUMENTS.get(normalized) or _GUACAMOLE_VNC_PERFORMANCE_ARGUMENTS[0])


def guacamole_vnc_image_mimetypes(preference: Any, image_codec: Any = "") -> Tuple[str, ...]:
    codec = normalize_guacamole_image_codec(image_codec)
    if codec:
        return _GUACAMOLE_VNC_CODEC_MIMETYPES[codec]
    normalized = normalize_guacamole_performance_preference(preference)
    return _GUACAMOLE_VNC_IMAGE_MIMETYPES.get(normalized) or _GUACAMOLE_VNC_IMAGE_MIMETYPES[0]


def guacamole_rdp_performance_arguments(preference: Any) -> Dict[str, str]:
    normalized = normalize_guacamole_performance_preference(preference)
    selected = _GUACAMOLE_RDP_QUALITY_ARGUMENTS if normalized > 0 else _GUACAMOLE_RDP_SPEED_ARGUMENTS
    return dict(selected)


class GuacamoleProtocolParser:
    def __init__(self) -> None:
        self._buffer = ""
        self._elements: List[str] = []

    def feed(self, data: Any) -> List[Tuple[str, List[str]]]:
        if isinstance(data, bytes):
            self._buffer += data.decode("utf-8", errors="replace")
        else:
            self._buffer += str(data or "")
        instructions: List[Tuple[str, List[str]]] = []
        while True:
            dot_index = self._buffer.find(".")
            if dot_index < 0:
                break
            length_text = self._buffer[:dot_index]
            if not length_text.isdigit():
                raise ValueError("invalid_guacamole_element_length")
            element_length = int(length_text)
            value_start = dot_index + 1
            value_end = value_start + element_length
            if len(self._buffer) <= value_end:
                break
            value = self._buffer[value_start:value_end]
            delimiter = self._buffer[value_end]
            if delimiter not in {",", ";"}:
                raise ValueError("invalid_guacamole_element_delimiter")
            self._buffer = self._buffer[value_end + 1:]
            self._elements.append(value)
            if delimiter == ";":
                elements = self._elements
                self._elements = []
                if elements:
                    instructions.append((elements[0], elements[1:]))
        return instructions


def guacamole_connect_arguments(session: GuacamoleVncSession, names: List[str]) -> List[str]:
    protocol = "rdp" if str(session.protocol or "").strip().lower() == "rdp" else "vnc"
    values: Dict[str, str] = {
        "hostname": session.host,
        "port": str(int(session.port)),
        "password": session.password,
        "username": "",
        "read-only": "true" if str(session.role or "").lower() == "view_only" else "",
        "disable-display-resize": "true",
        "color-depth": "24",
        "swap-red-blue": "",
        "cursor": "remote",
        "clipboard-encoding": "UTF-8",
        "autoretry": _GUACAMOLE_VNC_AUTORETRY,
    }
    if protocol == "rdp":
        values.update(
            {
                "username": session.username,
                "domain": session.domain,
                "security": session.security or "nla",
                "ignore-cert": "true" if session.ignore_cert else "",
                "disable-audio": "true",
                "enable-drive": "false",
                "enable-printing": "false",
                "resize-method": "display-update",
            }
        )
        values.update(guacamole_rdp_performance_arguments(session.performance_preference))
    else:
        values.update(guacamole_vnc_performance_arguments(session.performance_preference))
    resolved: List[str] = []
    for index, name in enumerate(names):
        normalized = str(name or "")
        if index == 0 and normalized.startswith("VERSION_"):
            resolved.append(GUACAMOLE_PROTOCOL_VERSION)
            continue
        resolved.append(values.get(normalized, ""))
    return resolved


def _extract_complete_guacamole_instruction_strings(
    raw_text: str,
) -> Tuple[List[Tuple[str, str, List[str]]], str]:
    position = 0
    instruction_start = 0
    elements: List[str] = []
    instructions: List[Tuple[str, str, List[str]]] = []
    while position < len(raw_text):
        dot_index = raw_text.find(".", position)
        if dot_index < 0:
            return instructions, raw_text[instruction_start:]
        length_text = raw_text[position:dot_index]
        if not length_text.isdigit():
            raise ValueError("invalid_guacamole_element_length")
        element_length = int(length_text)
        value_start = dot_index + 1
        value_end = value_start + element_length
        if len(raw_text) <= value_end:
            return instructions, raw_text[instruction_start:]
        value = raw_text[value_start:value_end]
        delimiter = raw_text[value_end]
        if delimiter not in {",", ";"}:
            raise ValueError("invalid_guacamole_element_delimiter")
        position = value_end + 1
        elements.append(value)
        if delimiter == ";":
            if elements:
                instructions.append((raw_text[instruction_start:position], elements[0], elements[1:]))
            elements = []
            instruction_start = position
    if elements:
        return instructions, raw_text[instruction_start:]
    return instructions, ""


def _split_guacamole_instruction_strings(raw_text: str) -> Optional[List[Tuple[str, str, List[str]]]]:
    instructions, remaining = _extract_complete_guacamole_instruction_strings(raw_text)
    if remaining:
        return None
    return instructions


def _filter_client_payload_for_guacd(raw_text: str) -> Tuple[str, List[List[str]], bool]:
    instructions = _split_guacamole_instruction_strings(raw_text)
    if instructions is None:
        return raw_text, [], False

    forwarded: List[str] = []
    ping_args: List[List[str]] = []
    disconnect = False
    for raw_instruction, opcode, args in instructions:
        if opcode == "" and args and args[0] == "ping":
            ping_args.append(args)
            continue
        if opcode == "disconnect":
            disconnect = True
        forwarded.append(raw_instruction)
    return "".join(forwarded), ping_args, disconnect


def _short_guacamole_arg(value: Any, limit: int = 120) -> str:
    text = str(value or "").replace("\r", "\\r").replace("\n", "\\n")
    if len(text) <= limit:
        return text
    return f"{text[: max(0, limit - 3)]}..."


def _guacd_error_detail(args: List[str]) -> Tuple[str, str]:
    if not args:
        return "guacd_error", "-"
    message = _short_guacamole_arg(args[0]) or "guacd_error"
    status = _short_guacamole_arg(args[1]) if len(args) > 1 else "-"
    return message, status or "-"


def _retryable_guacd_backend_error(
    instructions: List[Tuple[str, List[str]]],
) -> Optional[GuacdBackendRetryableError]:
    for opcode, args in instructions:
        if opcode != "error":
            continue
        message, status = _guacd_error_detail(args)
        if status in _RETRYABLE_GUACD_BACKEND_STATUSES:
            return GuacdBackendRetryableError(status, message)
    return None


def _has_first_frame_instruction(instructions: List[Tuple[str, List[str]]]) -> str:
    for opcode, _args in instructions:
        if opcode in _GUACAMOLE_FIRST_FRAME_OPCODES:
            return opcode
    return ""


def _guacd_instruction_summary(opcode: str, args: List[str]) -> str:
    safe_args = [_short_guacamole_arg(arg, limit=80) for arg in args[:4]]
    if len(args) > len(safe_args):
        safe_args.append(f"...(+{len(args) - len(safe_args)})")
    return f"opcode={opcode or '-'} args={safe_args}"


def guacd_health(context: Any, *, timeout_seconds: float = 0.35) -> Dict[str, Any]:
    enabled = bool(getattr(context, "guacamole_enabled", False))
    host = str(getattr(context, "guacd_host", DEFAULT_GUACD_HOST) or DEFAULT_GUACD_HOST).strip()
    try:
        port = int(getattr(context, "guacd_port", DEFAULT_GUACD_PORT) or DEFAULT_GUACD_PORT)
    except Exception:
        port = DEFAULT_GUACD_PORT
    payload = {
        "enabled": enabled,
        "available": False,
        "host": host,
        "port": port,
        "reason": "disabled" if not enabled else "unavailable",
    }
    if not enabled:
        return payload
    try:
        with socket.create_connection((host, port), timeout=max(0.1, timeout_seconds)):
            payload["available"] = True
            payload["reason"] = "ready"
    except Exception as exc:
        payload["reason"] = str(exc)[:160] or "unavailable"
    return payload


async def _read_instruction(
    reader: Any,
    parser: GuacamoleProtocolParser,
    *,
    timeout_seconds: float,
) -> Tuple[str, List[str], List[Tuple[str, List[str]]]]:
    while True:
        data = await asyncio.wait_for(reader.read(8192), timeout=timeout_seconds)
        if not data:
            raise RuntimeError("guacd_closed")
        instructions = parser.feed(data)
        if instructions:
            opcode, args = instructions[0]
            return opcode, args, instructions[1:]


async def _write_instruction(writer: Any, opcode: Any, *args: Any) -> None:
    writer.write(encode_instruction(opcode, *args).encode("utf-8"))
    await writer.drain()


async def _close_writer(writer: Any) -> None:
    if writer is None:
        return
    failed = False
    try:
        writer.close()
    except (Exception, asyncio.CancelledError):
        failed = True
    try:
        await writer.wait_closed()
    except (Exception, asyncio.CancelledError):
        failed = True
    if failed:
        raise GuacdCleanupError("guacd_cleanup_failed") from None


async def _finish_guacd_cleanup(writer: Any, tasks: List[asyncio.Task]) -> None:
    async def _cleanup() -> None:
        cancelled_tasks = set()
        for task in tasks:
            if not task.done() and not task.cancelling():
                task.cancel()
                cancelled_tasks.add(task)
        try:
            outcomes = await asyncio.gather(*tasks, return_exceptions=True)
        finally:
            await _close_writer(writer)
        if any(
            (isinstance(outcome, Exception) and not isinstance(outcome, ConnectionClosed))
            or (isinstance(outcome, asyncio.CancelledError) and task not in cancelled_tasks)
            for task, outcome in zip(tasks, outcomes)
        ):
            raise RuntimeError("guacd_forwarding_failed") from None
        for outcome in outcomes:
            if isinstance(outcome, ConnectionClosed):
                raise outcome

    # Cancellation must not detach cleanup or cancel it a second time while
    # forwarding tasks or the owned stream are still releasing resources.
    cleanup = asyncio.create_task(_cleanup(), name="guacd_cleanup")
    cancelled = False
    while not cleanup.done():
        try:
            await asyncio.shield(cleanup)
        except asyncio.CancelledError:
            cancelled = True
    cleanup.result()
    if cancelled:
        raise asyncio.CancelledError


async def _handshake_guacd(
    *,
    reader: Any,
    writer: Any,
    session: GuacamoleVncSession,
) -> Tuple[str, List[Tuple[str, List[str]]], GuacamoleProtocolParser]:
    parser = GuacamoleProtocolParser()
    protocol = "rdp" if str(session.protocol or "").strip().lower() == "rdp" else "vnc"
    await _write_instruction(writer, "select", protocol)
    opcode, args, _extra = await _read_instruction(
        reader,
        parser,
        timeout_seconds=_GUACD_HANDSHAKE_TIMEOUT_SECONDS,
    )
    if opcode == "error":
        raise RuntimeError(args[0] if args else "guacd_error")
    if opcode != "args":
        raise RuntimeError(f"guacd_unexpected_{opcode or 'empty'}")

    await _write_instruction(writer, "size", session.width, session.height, session.dpi)
    await _write_instruction(writer, "image", *guacamole_vnc_image_mimetypes(session.performance_preference, session.image_codec))
    await _write_instruction(writer, "timezone", "UTC")
    await _write_instruction(writer, "name", f"Borealis {protocol.upper()} {session.agent_id}")
    _authorized_write(session, writer, encode_instruction("connect", *guacamole_connect_arguments(session, args)).encode("utf-8"))
    await writer.drain()

    opcode, ready_args, pending = await _read_instruction(
        reader,
        parser,
        timeout_seconds=_GUACD_HANDSHAKE_TIMEOUT_SECONDS,
    )
    if opcode == "error":
        raise RuntimeError(ready_args[0] if ready_args else "guacd_error")
    if opcode != "ready":
        raise RuntimeError(f"guacd_unexpected_{opcode or 'empty'}")
    return ready_args[0] if ready_args else uuid.uuid4().hex, pending, parser


async def _verify_post_ready_guacd(
    *,
    reader: Any,
    parser: GuacamoleProtocolParser,
    pending: List[Tuple[str, List[str]]],
    session: GuacamoleVncSession,
    logger: logging.Logger,
) -> List[Tuple[str, List[str]]]:
    collected = list(pending or [])
    retryable_error = _retryable_guacd_backend_error(collected)
    if retryable_error is not None:
        raise retryable_error
    if _has_first_frame_instruction(collected):
        return collected

    deadline = time.monotonic() + max(0.0, _GUACD_BACKEND_VERIFY_SECONDS)
    while time.monotonic() < deadline:
        remaining = max(0.05, deadline - time.monotonic())
        try:
            data = await asyncio.wait_for(reader.read(8192), timeout=min(0.5, remaining))
        except asyncio.TimeoutError:
            continue
        if not data:
            raise RuntimeError("guacd_closed")
        instructions = parser.feed(data)
        if not instructions:
            continue
        retryable_error = _retryable_guacd_backend_error(instructions)
        if retryable_error is not None:
            raise retryable_error
        collected.extend(instructions)
        first_frame_opcode = _has_first_frame_instruction(instructions)
        if first_frame_opcode:
            logger.info(
                "Guacamole VNC backend first frame during startup opcode=%s",
                first_frame_opcode,
            )
            return collected
    return collected


async def _open_ready_guacd(
    *,
    session: GuacamoleVncSession,
    logger: logging.Logger,
    guacd_host: str,
    guacd_port: int,
) -> Tuple[Any, Any, str, List[Tuple[str, List[str]]]]:
    last_error: Optional[BaseException] = None
    deadline = time.monotonic() + max(1.0, _GUACD_READY_DEADLINE_SECONDS)
    for attempt in range(1, _GUACD_READY_ATTEMPTS + 1):
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            break
        reader: Any = None
        writer: Any = None
        try:
            reader, writer = await asyncio.wait_for(
                asyncio.open_connection(guacd_host, int(guacd_port)),
                timeout=max(0.1, min(_GUACD_CONNECT_TIMEOUT_SECONDS, remaining)),
            )
            uuid_value, pending, parser = await _handshake_guacd(reader=reader, writer=writer, session=session)
            pending = await _verify_post_ready_guacd(
                reader=reader,
                parser=parser,
                pending=pending,
                session=session,
                logger=logger,
            )
            if attempt > 1:
                logger.info(
                    "Guacamole VNC backend became ready after retry attempt=%s",
                    attempt,
                )
            return reader, writer, uuid_value, pending
        except GuacdBackendRetryableError as exc:
            last_error = exc
            await _finish_guacd_cleanup(writer, [])
            logger.warning(
                "Guacamole VNC target backend failed attempt=%s/%s status=%s message=%s",
                attempt,
                _GUACD_READY_ATTEMPTS,
                exc.status,
                "backend_rejected",
            )
            break
        except (asyncio.CancelledError, PermissionError):
            await _finish_guacd_cleanup(writer, [])
            raise
        except Exception as exc:
            last_error = exc
            await _finish_guacd_cleanup(writer, [])
            if attempt >= _GUACD_READY_ATTEMPTS:
                break
            logger.warning(
                "Guacamole VNC backend not ready attempt=%s/%s error=%s",
                attempt,
                _GUACD_READY_ATTEMPTS,
                type(exc).__name__,
            )
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                break
            await asyncio.sleep(min(_GUACD_READY_RETRY_DELAY_SECONDS, remaining))
    if last_error is not None:
        if isinstance(last_error, GuacdBackendRetryableError):
            raise last_error
        raise RuntimeError(str(last_error) or "guacd_unavailable") from last_error
    raise RuntimeError("guacd_unavailable")


async def proxy_guacamole_vnc_session(
    *,
    websocket: Any,
    session: GuacamoleVncSession,
    logger: logging.Logger,
    guacd_host: str,
    guacd_port: int,
) -> None:
    reader: Any = None
    writer: Any = None
    client_instruction_count = 0
    client_ping_count = 0
    client_message_count = 0
    server_instruction_count = 0
    server_message_count = 0
    server_byte_count = 0
    first_frame_reported = False
    tasks: List[asyncio.Task] = []

    def _notify_first_frame(opcode: str) -> None:
        nonlocal first_frame_reported
        if first_frame_reported or not opcode:
            return
        first_frame_reported = True
        logger.info(
            "Guacamole VNC first frame opcode=%s",
            opcode,
        )
        if callable(session.on_first_frame):
            try:
                session.on_first_frame(opcode)
            except Exception:
                logger.debug("Failed to notify Guacamole VNC first frame", exc_info=True)

    try:
        reader, writer, uuid_value, pending_instructions = await _open_ready_guacd(
            session=session,
            logger=logger,
            guacd_host=guacd_host,
            guacd_port=guacd_port,
        )
        # A disconnect can race the startup read. Never disclose a pending
        # frame or acknowledge the transport to a withdrawn participant.
        if session.revoked.is_set():
            raise PermissionError("desktop_session_revoked")
        session.confirmed = True
        if callable(session.confirm_transport):
            try:
                session.confirm_transport("vnc_backend_connect")
            except Exception:
                logger.debug("Failed to confirm Guacamole VNC transport", exc_info=True)
        await websocket.send(encode_instruction("", uuid_value))
        if pending_instructions:
            pending_payload = "".join(
                encode_instruction(opcode, *args) for opcode, args in pending_instructions
            )
            server_instruction_count += len(pending_instructions)
            server_message_count += 1
            server_byte_count += len(pending_payload.encode("utf-8"))
            pending_frame_opcode = _has_first_frame_instruction(pending_instructions)
            for opcode, args in pending_instructions[:3]:
                logger.info(
                    "Guacamole VNC backend initial instruction %s",
                    _guacd_instruction_summary(opcode, args),
                )
            await websocket.send(pending_payload)
            _notify_first_frame(pending_frame_opcode)
        if callable(session.on_open):
            try:
                session.on_open()
            except Exception:
                logger.debug("Failed to notify Guacamole VNC session open", exc_info=True)

        async def _ws_to_guacd() -> None:
            async for message in websocket:
                if isinstance(message, bytes):
                    raw_bytes = message
                    raw_text = message.decode("utf-8", errors="replace")
                else:
                    raw_text = str(message or "")
                    raw_bytes = raw_text.encode("utf-8")
                nonlocal client_instruction_count, client_message_count, client_ping_count
                client_message_count += 1

                forward_text = raw_text
                ping_args: List[List[str]] = []
                disconnect_requested = False
                try:
                    forward_text, ping_args, disconnect_requested = _filter_client_payload_for_guacd(raw_text)
                except ValueError:
                    logger.debug("Forwarding unparsable Guacamole client payload to guacd")
                if ping_args:
                    client_ping_count += len(ping_args)
                if forward_text:
                    try:
                        instructions = _split_guacamole_instruction_strings(forward_text) or []
                        client_instruction_count += len(instructions)
                    except ValueError:
                        pass

                for args in ping_args:
                    await websocket.send(encode_instruction("", *args))

                payload = forward_text.encode("utf-8") if forward_text or ping_args else raw_bytes
                if payload:
                    if not _authorized_write(session, writer, payload, displayed=first_frame_reported):
                        return
                    await writer.drain()

                if disconnect_requested:
                    return

        async def _guacd_to_ws() -> None:
            nonlocal server_byte_count, server_instruction_count, server_message_count
            decoder = codecs.getincrementaldecoder("utf-8")()
            instruction_buffer = ""
            while True:
                data = await reader.read(8192)
                if not data or session.revoked.is_set():
                    break
                server_byte_count += len(data)
                instruction_buffer += decoder.decode(data)
                instructions, instruction_buffer = _extract_complete_guacamole_instruction_strings(instruction_buffer)
                if not instructions:
                    continue
                server_instruction_count += len(instructions)
                server_message_count += 1
                backend_error: Optional[Tuple[str, str]] = None
                for _raw_instruction, opcode, args in instructions:
                    if opcode == "error":
                        message, status = _guacd_error_detail(args)
                        backend_error = (message, status)
                        logger.warning(
                            "Guacamole VNC backend error guacd_status=%s guacd_message=%s",
                            status,
                            message,
                        )
                    elif opcode == "status":
                        logger.warning(
                            "Guacamole VNC backend status %s",
                            _guacd_instruction_summary(opcode, args),
                        )
                    elif opcode == "disconnect":
                        logger.info("Guacamole VNC backend requested disconnect")
                    elif server_instruction_count <= 3:
                        logger.info(
                            "Guacamole VNC backend instruction %s",
                            _guacd_instruction_summary(opcode, args),
                        )
                await websocket.send("".join(raw_instruction for raw_instruction, _opcode, _args in instructions))
                _notify_first_frame(_has_first_frame_instruction([(opcode, args) for _raw_instruction, opcode, args in instructions]))
                if backend_error is not None:
                    message, status = backend_error
                    raise RuntimeError(f"guacd_backend_error status={status} message={message}")
            logger.info(
                "Guacamole VNC backend stream closed server_messages=%s server_instructions=%s server_bytes=%s",
                server_message_count,
                server_instruction_count,
                server_byte_count,
            )
            trailing = decoder.decode(b"", final=True)
            if trailing:
                instruction_buffer += trailing
            if instruction_buffer:
                logger.debug(
                    "Guacamole VNC bridge dropped incomplete guacd payload bytes=%s",
                    len(instruction_buffer),
                )

        tasks.append(asyncio.create_task(_ws_to_guacd(), name="browser_to_guacd"))
        tasks.append(asyncio.create_task(_guacd_to_ws(), name="guacd_to_browser"))
        done, _pending = await asyncio.wait(tasks, return_when=asyncio.FIRST_COMPLETED)
    finally:
        await _finish_guacd_cleanup(writer, tasks)
    logger.info(
        "Guacamole VNC bridge completed done=%s client_messages=%s client_instructions=%s client_pings=%s server_messages=%s server_instructions=%s server_bytes=%s",
        ",".join(task.get_name() for task in done),
        client_message_count,
        client_instruction_count,
        client_ping_count,
        server_message_count,
        server_instruction_count,
        server_byte_count,
    )


__all__ = [
    "DEFAULT_GUACD_HOST",
    "DEFAULT_GUACD_PORT",
    "GUACAMOLE_PROTOCOL_VERSION",
    "GUACAMOLE_WS_PATH",
    "GuacamoleProtocolParser",
    "GuacamoleSessionRegistry",
    "GuacamoleVncSession",
    "encode_instruction",
    "guacamole_connect_arguments",
    "guacamole_rdp_performance_arguments",
    "guacamole_vnc_image_mimetypes",
    "guacamole_vnc_performance_arguments",
    "guacd_health",
    "normalize_guacamole_image_codec",
    "normalize_guacamole_performance_preference",
    "proxy_guacamole_vnc_session",
]
