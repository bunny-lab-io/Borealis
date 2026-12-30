"""Durable active-worker ownership at the site-worker execution boundary."""

from __future__ import annotations

import hashlib
import json
import re
import time
import uuid
from contextlib import closing, contextmanager
from dataclasses import dataclass
from typing import Any, Callable, Mapping

from Data.Engine.services.activity_history import insert_activity_history_row, normalize_activity_status


_TOKEN = re.compile(r"[0-9a-f]{32}\Z")
_UUID = re.compile(r"[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\Z")
_AGENT_UUID = re.compile(r"[0-9A-F]{8}(?:-[0-9A-F]{4}){3}-[0-9A-F]{12}\Z")
_LABEL = re.compile(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\Z")
_KIND = re.compile(r"[a-z][a-z0-9_]{0,63}\Z")
_MAX_ID = (1 << 53) - 1
_CAPS = (4, 8, 12, 16)
_PLACEMENT_KEYS = {"version", "worker_guid", "site_id", "pod_uid", "pod_name", "node_name", "profile_rank", "route_generation"}
_REF_KEYS = {"job_id", "node_name", "pod_uid", "route_generation", "site_id", "kind", "agent_guid"}
_TERMINAL = {"Completed", "Failed", "Skipped"}
_RESERVED = {"worker_placement", "worker_admission", "fenced_worker_pod_uid", "worker_replacement_pending", "pressure_move"}
_MAX_METADATA_BYTES = 4 * 1024 * 1024


class AdmissionError(RuntimeError):
    """Missing capacity or ownership evidence; execution must not start."""


def _integer(value: Any) -> bool:
    return type(value) is int and 0 < value <= _MAX_ID


def _name(value: Any, *, node: bool = False) -> bool:
    return isinstance(value, str) and len(value) <= (253 if node else 63) and all(_LABEL.fullmatch(label) for label in (value.split(".") if node else [value]))


def _json(value: Any) -> str:
    return json.dumps(value, sort_keys=True, separators=(",", ":"), ensure_ascii=True, allow_nan=False)


def _object(raw: Any) -> dict:
    def strict_object(pairs):
        value = {}
        for key, item in pairs:
            if key in value:
                raise ValueError("duplicate JSON key")
            value[key] = item
        return value
    def invalid_constant(_value):
        raise ValueError("nonfinite JSON number")
    def bounded(value, depth=0):
        if depth > 32:
            raise ValueError("JSON nesting limit")
        if isinstance(value, dict):
            for item in value.values():
                bounded(item, depth + 1)
        elif isinstance(value, list):
            for item in value:
                bounded(item, depth + 1)
    try:
        if isinstance(raw, str) and len(raw.encode("utf-8")) > _MAX_METADATA_BYTES:
            raise ValueError("JSON size limit")
        value = json.loads(raw, object_pairs_hook=strict_object, parse_constant=invalid_constant) if isinstance(raw, str) else raw
        bounded(value)
    except (TypeError, ValueError, RecursionError, UnicodeError) as exc:
        raise AdmissionError("worker_admission_invalid") from exc
    if not isinstance(value, dict):
        raise AdmissionError("worker_admission_invalid")
    return value


def _binding(activity: dict) -> dict:
    value = activity.get("worker_operation")
    if not isinstance(value, dict) or set(value) - {"receipt_sha256", "grant_nonce"} != _REF_KEYS | {"version", "token", "worker_guid"} or not isinstance(value.get("worker_guid"), str) or not _UUID.fullmatch(value["worker_guid"]):
        raise AdmissionError("worker_receipt_unbound")
    wire_operation({key:value.get(key) for key in ("version", "token")})
    admission_ledger({"worker_admission":{"version":1,"operations":{value["token"]:{key:value[key] for key in _REF_KEYS}}}})
    if "receipt_sha256" in value and (not isinstance(value["receipt_sha256"], str) or re.fullmatch(r"[0-9a-f]{64}", value["receipt_sha256"]) is None):
        raise AdmissionError("worker_receipt_unbound")
    if "grant_nonce" in value and (not isinstance(value["grant_nonce"], str) or not _TOKEN.fullmatch(value["grant_nonce"])):
        raise AdmissionError("worker_receipt_unbound")
    return value


def wire_operation(value: Any) -> dict:
    if not isinstance(value, dict) or set(value) != {"version", "token"} or type(value["version"]) is not int or value["version"] != 1 or not isinstance(value["token"], str) or not _TOKEN.fullmatch(value["token"]):
        raise AdmissionError("worker_operation_invalid")
    return dict(value)


def admission_ledger(metadata: Mapping[str, Any]) -> dict:
    if "worker_admission" not in metadata:
        return {"version": 1, "operations": {}}
    ledger = metadata["worker_admission"]
    if not isinstance(ledger, dict) or set(ledger) != {"version", "operations"} or type(ledger["version"]) is not int or ledger["version"] != 1 or not isinstance(ledger["operations"], dict):
        raise AdmissionError("worker_admission_invalid")
    for token, ref in ledger["operations"].items():
        if not isinstance(token, str) or not _TOKEN.fullmatch(token) or not isinstance(ref, dict) or set(ref) != _REF_KEYS:
            raise AdmissionError("worker_admission_invalid")
        if not all(_integer(ref[key]) for key in ("job_id", "route_generation", "site_id")) or not _name(ref["node_name"], node=True) or not isinstance(ref["pod_uid"], str) or not _UUID.fullmatch(ref["pod_uid"]) or not isinstance(ref["kind"], str) or not _KIND.fullmatch(ref["kind"]) or not isinstance(ref["agent_guid"], str) or (ref["agent_guid"] and not _AGENT_UUID.fullmatch(ref["agent_guid"])):
            raise AdmissionError("worker_admission_invalid")
    return ledger


def preserve_admission_metadata(existing: Any, supplied: Mapping[str, Any]) -> dict:
    """Worker registration cannot publish operator placement or erase charges."""
    existing = _object(existing)
    result = {key: value for key, value in supplied.items() if key not in _RESERVED}
    result.update({key: existing[key] for key in _RESERVED if key in existing})
    return result


def admission_allows_prune(metadata: Any, claimed_count: Any) -> bool:
    if type(claimed_count) is not int or claimed_count != 0:
        return False
    try:
        return not admission_ledger(_object(metadata))["operations"]
    except AdmissionError:
        return False


@dataclass(frozen=True)
class AdmissionTicket:
    job_id: int
    token: str

    def wire(self) -> dict:
        return {"version": 1, "token": self.token}


@dataclass(frozen=True)
class WorkerExpansionGuard:
    """Isolated C2 boundary. The trusted verifier must observe the current
    veto, SQL execution owner, grant, effect and replication on every call.
    The shared lock only orders dispatch against an exclusive SQL drain.
    The private transport returns a bound reply. Bool callbacks are local
    model fixtures only. No default Worker constructs this guard.
    """
    installation: str
    verify: Callable[[Any, str, str, Mapping[str, Any]], bool | dict]
    authenticated: bool = False

    def __post_init__(self):
        if not isinstance(self.installation, str) or not _UUID.fullmatch(self.installation) or not callable(self.verify):
            raise AdmissionError("worker_authority_unavailable")

    def lock(self, conn) -> None:
        if (getattr(conn, "_dialect", "") != "postgresql" or
                getattr(getattr(conn, "_raw_connection", None), "autocommit", None) is not False):
            raise AdmissionError("worker_authority_unavailable")
        cur = conn.execute("""SELECT pg_try_advisory_xact_lock_shared(hashtextextended(?,0)),
            current_setting('transaction_isolation')='read committed'""", (self.installation,))
        try:
            row = cur.fetchone()
        finally:
            cur.close()
        if row is None or row[0] is not True or row[1] is not True:
            raise AdmissionError("worker_authority_unavailable")


class WorkerAdmission:
    def __init__(self, db_factory: Callable, *, worker_guid: str, site_id: int, pod_uid: str, node_name: str,
                 expansion: WorkerExpansionGuard | None = None) -> None:
        if expansion is not None and not isinstance(expansion, WorkerExpansionGuard):
            raise AdmissionError("worker_authority_unavailable")
        self._expansion = expansion
        self.db_factory = db_factory
        self.worker_guid = worker_guid
        self.site_id = site_id
        self.pod_uid = pod_uid
        self.node_name = node_name

    @property
    def protected(self) -> bool:
        return self._expansion is not None

    @property
    def authenticated(self) -> bool:
        return self.protected and self._expansion.authenticated

    def registration_identity(self):
        if not self.authenticated:
            raise AdmissionError("worker_authority_unavailable")
        return {"installation": self._expansion.installation, "pod_uid": self.pod_uid, "node_name": self.node_name}

    @staticmethod
    def _locking(conn) -> str:
        return "" if getattr(conn, "_dialect", "") == "sqlite" else " FOR UPDATE"

    @staticmethod
    def _begin(conn, node: str) -> None:
        if getattr(conn, "_dialect", "") == "sqlite":
            conn.execute("BEGIN IMMEDIATE").close()
        else:
            conn.execute("SELECT pg_advisory_xact_lock(hashtextextended(?,0))", ("borealis.worker-admission.v1/node/" + node,)).close()

    def _require_effect(self, conn, effect: str, binding: Mapping[str, Any], *, challenge=None) -> dict | None:
        guard = self._expansion
        if guard is None:
            return
        # Only primitive server-owned operation fields cross the callback.
        # Never give it a mutable ledger, credentials, input or job payload.
        proof = {key: binding.get(key) for key in ("route_generation", "kind", "agent_guid", "job_id", "token", "grant_nonce")}
        proof.update(worker_guid=self.worker_guid, site_id=self.site_id, pod_uid=self.pod_uid, node_name=self.node_name)
        if challenge is not None:
            proof["challenge"] = challenge
        try:
            permitted = guard.verify(conn, guard.installation, effect, proof)
        except Exception:
            raise AdmissionError("worker_authority_unavailable") from None
        if self.authenticated:
            if not isinstance(permitted, dict) or set(permitted) != {"scope", "permit"}:
                raise AdmissionError("worker_authority_unavailable")
            return permitted
        if permitted is not True:
            raise AdmissionError("worker_authority_unavailable")

    def _serving_member(self, conn, node: str) -> bool:
        # Share locks allow concurrent admissions. A drain that commits first
        # excludes this grant. A grant that commits first retains its ledger.
        lock = "" if getattr(conn, "_dialect", "") == "sqlite" else " FOR SHARE"
        columns = "enabled,cluster_id,hmr_state" if self._expansion is not None else "enabled"
        cur = conn.execute("SELECT " + columns + " FROM cluster_state WHERE id=1" + lock)
        try:
            cluster = cur.fetchone()
        finally:
            cur.close()
        if self._expansion is not None:
            if cluster is None or tuple(cluster) != (1, self._expansion.installation, "inactive"):
                raise AdmissionError("worker_engine_unavailable")
        elif cluster is None or cluster[0] == 0:
            return True
        cur = conn.execute("SELECT membership_state,application_state FROM cluster_nodes WHERE node_name=?" + lock, (node,))
        try:
            member = cur.fetchone()
        finally:
            cur.close()
        return cluster[0] == 1 and member is not None and tuple(member) == ("Active", "active")

    def _route(self, conn, worker: str, *, lock: bool = False):
        cur = conn.execute("SELECT site_id,generation,status,metadata_json FROM job_scheduler_worker_routes WHERE worker_guid=?" + (self._locking(conn) if lock else ""), (worker,))
        try:
            row = cur.fetchone()
        finally:
            cur.close()
        if row is None:
            raise AdmissionError("worker_placement_unavailable")
        return row[0], row[1], row[2], _object(row[3])

    def _placement(self, row) -> dict:
        site, generation, status, metadata = row
        placement = metadata.get("worker_placement")
        if metadata.get("fenced_worker_pod_uid") == self.pod_uid:
            raise AdmissionError("worker_placement_changed")
        if not isinstance(placement, dict) or set(placement) != _PLACEMENT_KEYS or type(placement["version"]) is not int or placement["version"] != 1:
            raise AdmissionError("worker_placement_unavailable")
        if status != "active" or not _integer(site) or site != self.site_id or not _integer(placement["site_id"]) or placement["site_id"] != site or not _integer(generation) or not _integer(placement["route_generation"]) or placement["route_generation"] != generation:
            raise AdmissionError("worker_placement_changed")
        if placement["worker_guid"] != self.worker_guid or not _UUID.fullmatch(self.worker_guid) or not _UUID.fullmatch(self.pod_uid) or not _name(self.node_name, node=True) or placement["pod_uid"] != self.pod_uid or placement["node_name"] != self.node_name or not _name(placement["pod_name"]):
            raise AdmissionError("worker_placement_changed")
        rank = placement["profile_rank"]
        if type(rank) is not int or not 0 <= rank < len(_CAPS):
            raise AdmissionError("worker_profile_unavailable")
        return placement

    def current_generation(self) -> int:
        with self.db_factory() as conn:
            if not self._serving_member(conn, self.node_name):
                raise AdmissionError("worker_engine_unavailable")
            return self._placement(self._route(conn, self.worker_guid))["route_generation"]

    def owns_registration(self, conn, generation: int | None) -> bool:
        """Keep this Pod's current placement locked until the activity write commits."""
        if generation is None or not self._serving_member(conn, self.node_name):
            return False
        try:
            return self._placement(self._route(conn, self.worker_guid, lock=True))["route_generation"] == generation
        except AdmissionError:
            return False

    def owns_heartbeat(self, conn, container_name: str) -> bool:
        """Hold current placement through the caller's telemetry update."""
        self._begin(conn, self.node_name)
        try:
            if self._expansion is not None:
                self._expansion.lock(conn)
                if not self._serving_member(conn, self.node_name):
                    return False
            placement = self._placement(self._route(conn, self.worker_guid, lock=True))
            if placement["pod_name"] != container_name:
                return False
            self._require_effect(conn, "heartbeat", placement)
        except AdmissionError:
            return False
        return True

    def _census_placement(self, worker: str, row) -> dict | None:
        site, generation, status, metadata = row
        if status != "active":
            return None
        placement = metadata.get("worker_placement")
        if not isinstance(placement, dict) or set(placement) != _PLACEMENT_KEYS:
            raise AdmissionError("worker_placement_unavailable")
        if not _integer(generation) or not _integer(placement["route_generation"]):
            raise AdmissionError("worker_placement_changed")
        # Retained placement from a prior route generation is historical. Its
        # operation references still count, but cannot supply current policy.
        if placement["route_generation"] < generation:
            return None
        if placement["route_generation"] > generation:
            raise AdmissionError("worker_placement_changed")
        if not isinstance(worker, str) or not _UUID.fullmatch(worker) or not isinstance(placement["pod_uid"], str) or not _UUID.fullmatch(placement["pod_uid"]) or not _name(placement["node_name"], node=True):
            raise AdmissionError("worker_placement_changed")
        owner = WorkerAdmission(self.db_factory, worker_guid=worker, site_id=site, pod_uid=placement["pod_uid"], node_name=placement["node_name"])
        return owner._placement(row)

    @staticmethod
    def _activity(conn, job_id: int, *, lock: bool = False):
        cur = conn.execute("SELECT hostname,metadata_json FROM activity_history WHERE id=?" + (WorkerAdmission._locking(conn) if lock else ""), (job_id,))
        try:
            row = cur.fetchone()
        finally:
            cur.close()
        if row is None:
            raise AdmissionError("worker_activity_missing")
        return str(row[0] or ""), _object(row[1] or "{}")

    def admit(self, *, kind: str, hostname: str, agent_guid: str = "", job_id: Any = None, route_generation: Any = None) -> AdmissionTicket:
        if not isinstance(kind, str) or not _KIND.fullmatch(kind) or not isinstance(hostname, str) or not hostname or len(hostname) > 255 or (agent_guid and not _AGENT_UUID.fullmatch(agent_guid)) or (job_id is not None and not _integer(job_id)):
            raise AdmissionError("worker_operation_invalid")
        conn = self.db_factory()
        try:
            before = self._placement(self._route(conn, self.worker_guid))
        finally:
            conn.close()
        token = uuid.uuid4().hex
        conn = self.db_factory()
        try:
            self._begin(conn, before["node_name"])
            if self._expansion is not None:
                self._expansion.lock(conn)
            if not self._serving_member(conn, before["node_name"]):
                raise AdmissionError("worker_engine_unavailable")
            row = self._route(conn, self.worker_guid, lock=True)
            placement = self._placement(row)
            if kind in {"shell", "desktop"} and (not _integer(route_generation) or route_generation != placement["route_generation"]):
                raise AdmissionError("worker_placement_changed")
            if placement != before:
                raise AdmissionError("worker_placement_changed")
            metadata = row[3]
            ledger = admission_ledger(metadata)
            cur = conn.execute("""SELECT r.worker_guid,w.claimed_count,r.metadata_json,r.site_id,r.generation,r.status FROM job_scheduler_worker_routes r
                LEFT JOIN job_scheduler_workers w ON w.worker_guid=r.worker_guid
                UNION ALL SELECT w.worker_guid,w.claimed_count,NULL,NULL,NULL,NULL FROM job_scheduler_workers w
                WHERE NOT EXISTS(SELECT 1 FROM job_scheduler_worker_routes r WHERE r.worker_guid=w.worker_guid)""")
            try:
                rows = cur.fetchall()
            finally:
                cur.close()
            active = set()
            for worker, count, raw, site, generation, status in rows:
                peer_metadata = _object(raw) if raw is not None else {}
                operations = admission_ledger(peer_metadata)["operations"]
                if (count is None and operations) or (count is not None and (type(count) is not int or count != len(operations))):
                    raise AdmissionError("worker_admission_unaccounted")
                peer = self._census_placement(worker, (site, generation, status, peer_metadata))
                if peer is not None and peer["node_name"] == before["node_name"] and peer["profile_rank"] != before["profile_rank"]:
                    raise AdmissionError("worker_profile_changed")
                for ref in operations.values():
                    if ref["node_name"] == before["node_name"]:
                        active.add((worker, ref["pod_uid"]))
            identity = (self.worker_guid, self.pod_uid)
            if identity not in active and len(active) >= _CAPS[before["profile_rank"]]:
                raise AdmissionError("worker_capacity_exhausted")
            now = int(time.time())
            if self._expansion is not None:
                self._require_effect(conn, "admit", {"token": token, "kind": kind, "job_id": job_id,
                    "agent_guid": agent_guid, "route_generation": before["route_generation"]})
            if job_id is None:
                job_id = insert_activity_history_row(conn, hostname=hostname, script_path="", script_name=kind, script_type="", ran_at=now, status="Running", activity_kind="worker_operation", metadata={})
            if not _integer(job_id):
                raise AdmissionError("worker_activity_missing")
            activity_host, activity = self._activity(conn, job_id, lock=True)
            if activity_host.casefold() != hostname.casefold() or "worker_operation" in activity:
                raise AdmissionError("worker_operation_already_admitted")
            ref = {"job_id": job_id, "node_name": self.node_name, "pod_uid": self.pod_uid, "route_generation": before["route_generation"], "site_id": self.site_id, "kind": kind, "agent_guid": agent_guid}
            ledger["operations"][token] = ref
            metadata["worker_admission"] = ledger
            activity["worker_operation"] = {"version": 1, "token": token, "worker_guid": self.worker_guid, **ref}
            if len(_json(metadata).encode("utf-8")) > _MAX_METADATA_BYTES or len(_json(activity).encode("utf-8")) > _MAX_METADATA_BYTES:
                raise AdmissionError("worker_admission_storage_bound")
            conn.execute("UPDATE job_scheduler_worker_routes SET metadata_json=? WHERE worker_guid=?", (_json(metadata), self.worker_guid)).close()
            cur = conn.execute("UPDATE job_scheduler_workers SET claimed_count=? WHERE worker_guid=? AND site_id=?", (len(ledger["operations"]), self.worker_guid, self.site_id))
            try:
                if cur.rowcount != 1:
                    raise AdmissionError("worker_identity_missing")
            finally:
                cur.close()
            conn.execute("UPDATE activity_history SET metadata_json=?,status='Running',started_at=COALESCE(started_at,?),updated_at=? WHERE id=?", (_json(activity), now, now, job_id)).close()
            self._require_effect(conn, "admit", activity["worker_operation"])
            conn.commit()
            return AdmissionTicket(job_id, token)
        finally:
            conn.close()

    @contextmanager
    def tunnel_control(self, generation: int):
        """Keep a tunnel control send ordered against the scheduler's withdrawal."""
        with closing(self.db_factory()) as conn:
            if getattr(conn, "_dialect", "") == "sqlite":
                conn.execute("BEGIN IMMEDIATE").close()
            if self._expansion is not None:
                self._expansion.lock(conn)
            if not self.owns_registration(conn, generation):
                raise AdmissionError("worker_placement_changed")
            self._require_effect(conn, "tunnel_control", {"route_generation": generation})
            yield

    def shell_input(self, ticket: AdmissionTicket):
        return self._interactive_input(ticket, "shell")

    def desktop_input(self, ticket: AdmissionTicket):
        return self._interactive_input(ticket, "desktop")

    @contextmanager
    def _interactive_input(self, ticket: AdmissionTicket, kind: str):
        """Order a bounded input write against route withdrawal and terminal settlement."""
        conn = self.db_factory()
        try:
            if getattr(conn, "_dialect", "") == "sqlite":
                conn.execute("BEGIN IMMEDIATE").close()
            if self._expansion is not None:
                self._expansion.lock(conn)
            if not self._serving_member(conn, self.node_name):
                raise AdmissionError("worker_engine_unavailable")
            current = self._locked_ticket(conn, ticket, kind)
            if kind == "shell" and not current.get("grant_nonce"):
                raise AdmissionError("worker_shell_operation_unbound")
            if kind == "desktop" and (current["agent_guid"] or "grant_nonce" in current):
                raise AdmissionError("worker_receipt_unbound")
            self._require_effect(conn, kind + "_input", current)
            yield conn
        finally:
            conn.close()

    def _locked_ticket(self, conn, ticket: AdmissionTicket, kind: str) -> dict:
        row = self._route(conn, self.worker_guid, lock=True)
        placement = self._placement(row)
        ref = admission_ledger(row[3])["operations"].get(ticket.token)
        if not ref or ref["job_id"] != ticket.job_id or ref["kind"] != kind or any(
            ref[key] != placement[key] for key in ("site_id", "node_name", "pod_uid", "route_generation")
        ):
            raise AdmissionError("worker_placement_changed")
        # Both grant and settlement lock this same route before the activity.
        _, activity = self._activity(conn, ticket.job_id)
        current = _binding(activity)
        if (current["token"] != ticket.token or current["worker_guid"] != self.worker_guid
                or "receipt_sha256" in current or any(current[key] != value for key, value in ref.items())):
            raise AdmissionError("worker_shell_operation_unbound" if kind == "shell" else "worker_receipt_unbound")
        return current

    def _lock_expansion(self, conn) -> None:
        if self._expansion is None:
            raise AdmissionError("worker_authority_unavailable")
        self._expansion.lock(conn)
        if not self._serving_member(conn, self.node_name):
            raise AdmissionError("worker_engine_unavailable")

    def require_dispatch(self, ticket: AdmissionTicket, kind: str, agent_guid: str, *,
                         generation: int | None = None, nonce: str | None = None, challenge=None) -> dict | None:
        """Check the committed ticket again before emission. Release SQL before
        waiting for a peer that needs this same route to preflight or settle.
        """
        with closing(self.db_factory()) as conn:
            if getattr(conn, "_dialect", "") == "sqlite":
                conn.execute("BEGIN IMMEDIATE").close()
            self._lock_expansion(conn)
            current = self._locked_ticket(conn, ticket, kind)
            if (current["agent_guid"] != agent_guid or current.get("grant_nonce") != nonce
                    or generation is not None and (not _integer(generation) or current["route_generation"] != generation)):
                raise AdmissionError("worker_receipt_unbound")
            return self._require_effect(conn, "grant_reply" if nonce else "dispatch", current, challenge=challenge)

    @contextmanager
    def ansible_authority(self, ticket: AdmissionTicket, *, recap=False):
        """Order the recap or actual local launch against SQL drainage.
        Release before the subprocess wait, keeping its reservation charged.
        """
        with closing(self.db_factory()) as conn:
            if getattr(conn, "_dialect", "") == "sqlite":
                conn.execute("BEGIN IMMEDIATE").close()
            self._lock_expansion(conn)
            current = self._locked_ticket(conn, ticket, "ansible")
            if current["agent_guid"] or "grant_nonce" in current:
                raise AdmissionError("worker_receipt_unbound")
            self._require_effect(conn, "progress" if recap else "dispatch", current)
            yield conn
            if recap:
                self._require_effect(conn, "progress", current)
                conn.commit()

    def queue_generation(self, kind: str) -> int:
        # An offline event creates no ticket. The eventual dispatch must
        # still obtain a fresh reservation on this exact generation.
        with closing(self.db_factory()) as conn:
            if getattr(conn, "_dialect", "") == "sqlite":
                conn.execute("BEGIN IMMEDIATE").close()
            self._lock_expansion(conn)
            placement = self._placement(self._route(conn, self.worker_guid, lock=True))
            self._require_effect(conn, "queue", {"kind": kind, "route_generation": placement["route_generation"]})
            return placement["route_generation"]

    def begin_progress(self, conn) -> None:
        # owns_registration performs the serving-member check in this transaction.
        if getattr(conn, "_dialect", "") == "sqlite":
            conn.execute("BEGIN IMMEDIATE").close()
        self._expansion.lock(conn)

    def require_progress(self, conn, job_id: int, metadata: Mapping[str, Any]) -> None:
        # Called under the existing registration and activity locks. A caller
        # supplied metadata object must never substitute for the server ledger.
        binding = _binding(metadata)
        if binding["job_id"] != job_id or binding["node_name"] != self.node_name or not binding.get("grant_nonce"):
            raise AdmissionError("worker_receipt_unbound")
        self._require_effect(conn, "progress", binding)

    def confirm_heartbeat(self, conn, container_name: str) -> None:
        # owns_heartbeat already locked this route in the same transaction.
        placement = self._placement(self._route(conn, self.worker_guid, lock=True))
        if placement["pod_name"] != container_name:
            raise AdmissionError("worker_placement_changed")
        self._require_effect(conn, "heartbeat", placement)

    def cancel_before_dispatch(self, ticket: AdmissionTicket, kind: str) -> bool:
        return self._cancel_ungranted(ticket, kind, "Execution authority unavailable before Worker dispatch.")

    def cancel_ungranted_shell(self, ticket: AdmissionTicket) -> None:
        """Cancel a failed connection only if the Agent has never received a grant."""
        self._cancel_ungranted(ticket, "shell", "Shell connection closed before execution was granted.")

    def cancel_ungranted_file_call(self, ticket: AdmissionTicket) -> None:
        """Fence a delayed Agent preflight if the synchronous file call lost its reply."""
        self._cancel_ungranted(ticket, "file_management_request",
                               "File request lost its response before execution was granted.")

    def _cancel_ungranted(self, ticket: AdmissionTicket, kind: str, reason: str) -> bool:
        # Preflight and settlement lock the same route and activity in this order.
        conn = self.db_factory()
        try:
            self._begin(conn, self.node_name)
            row = self._route(conn, self.worker_guid, lock=True)
            ledger = admission_ledger(row[3])
            ref = ledger["operations"].get(ticket.token)
            if ref is None:
                return False
            _, activity = self._activity(conn, ticket.job_id, lock=True)
            current = _binding(activity)
            if (current["job_id"] != ticket.job_id or current["kind"] != kind or current["token"] != ticket.token
                    or current["worker_guid"] != self.worker_guid or current["site_id"] != self.site_id
                    or current["pod_uid"] != self.pod_uid or current["node_name"] != self.node_name
                    or any(current[key] != value for key, value in ref.items())):
                raise AdmissionError("worker_receipt_unbound")
            if "grant_nonce" in current or "receipt_sha256" in current:
                return False
            now = int(time.time())
            conn.execute("UPDATE activity_history SET status=?,stderr=?,finished_at=?,updated_at=? WHERE id=?",
                         (normalize_activity_status("Failed"), reason,
                          now, now, ticket.job_id)).close()
            self._release_charge(conn, self.worker_guid, row[3], ledger, ticket.token)
            conn.commit()
            return True
        finally:
            conn.close()

    def _unstarted(self, ticket, agent_guid, generation, nonce, registration):
        """Reconcile a lost reply. Never create a grant or remove a granted
        charge. The Agent may acknowledge a grant only by a normal terminal.
        """
        with closing(self.db_factory()) as conn:
            self._begin(conn, self.node_name)
            # Same authenticated registration, device and activity locks as
            # ordinary operation-specific receipt processing.
            if registration is None:
                raise AdmissionError("worker_receipt_unbound")
            activity, actual = registration(conn, ticket.job_id)
            if actual != generation:
                raise AdmissionError("worker_placement_changed")
            row = self._route(conn, self.worker_guid)
            current = _binding(activity)
            if (current["token"] != ticket.token or current["agent_guid"] != agent_guid
                    or current["job_id"] != ticket.job_id or current["site_id"] != self.site_id
                    or current["worker_guid"] != self.worker_guid or "receipt_sha256" in current):
                raise AdmissionError("worker_receipt_unbound")
            ledger = admission_ledger(row[3])
            ref = ledger["operations"].get(ticket.token)
            issued = current.get("grant_nonce")
            if ref is None:
                cursor = conn.execute("SELECT status,finished_at FROM activity_history WHERE id=?", (ticket.job_id,))
                try:
                    terminal = cursor.fetchone()
                finally:
                    cursor.close()
                if (issued is not None or terminal is None or terminal[0] != normalize_activity_status("Failed")
                        or not _integer(terminal[1])):
                    raise AdmissionError("worker_receipt_unbound")
            else:
                if ref != {key:current[key] for key in _REF_KEYS}:
                    raise AdmissionError("worker_receipt_unbound")
                if issued is not None:
                    if issued != nonce:
                        raise AdmissionError("worker_receipt_unbound")
                    return "issued"
                now = int(time.time())
                conn.execute("UPDATE activity_history SET status=?,stderr=?,finished_at=?,updated_at=? WHERE id=?",
                             (normalize_activity_status("Failed"), "Agent did not receive execution authority.",
                              now, now, ticket.job_id)).close()
                self._release_charge(conn, self.worker_guid, row[3], ledger, ticket.token)
                conn.commit()
            return "ungranted"

    def preflight(self, request: Mapping[str, Any], *, agent_guid: str, generation: int | None = None,
                  registration: Callable | None = None) -> dict:
        if not isinstance(agent_guid, str) or not _AGENT_UUID.fullmatch(agent_guid):
            raise AdmissionError("worker_preflight_invalid")
        if not isinstance(request, dict) or set(request) != {"job_id", "status", "context", "worker_operation_preflight"} or not _integer(request.get("job_id")) or request.get("status") != "Running" or not isinstance(request.get("context"), dict) or set(request["context"]) != {"worker_operation"}:
            raise AdmissionError("worker_preflight_invalid")
        operation = wire_operation(request["context"]["worker_operation"])
        proof = request["worker_operation_preflight"]
        fields = {"version", "nonce"}
        if self.authenticated:
            fields.update(("challenge", "settlement"))
            if (not isinstance(proof, dict) or not isinstance(proof.get("challenge"), str)
                    or not _TOKEN.fullmatch(proof["challenge"]) or type(proof.get("settlement")) is not bool
                    or not _integer(generation)):
                raise AdmissionError("worker_preflight_invalid")
        if not isinstance(proof, dict) or set(proof) != fields or type(proof["version"]) is not int or proof["version"] != 1 or not isinstance(proof["nonce"], str) or not _TOKEN.fullmatch(proof["nonce"]):
            raise AdmissionError("worker_preflight_invalid")
        ack = {"job_id":request["job_id"], "worker_operation":operation, "worker_operation_preflight":dict(proof), "status":"deny"}
        if proof.get("settlement"):
            ack["status"] = self._unstarted(
                AdmissionTicket(request["job_id"], operation["token"]), agent_guid, generation, proof["nonce"], registration)
            return ack
        bound = None
        try:
            conn = self.db_factory()
            try:
                _, activity = self._activity(conn, request["job_id"])
                expected = _binding(activity)
            finally:
                conn.close()
            if expected["job_id"] != request["job_id"] or expected["token"] != operation["token"] or expected["agent_guid"] != agent_guid or "receipt_sha256" in expected:
                return ack
            bound = AdmissionTicket(request["job_id"], operation["token"])
            conn = self.db_factory()
            try:
                self._begin(conn, expected["node_name"])
                if self._expansion is not None:
                    self._expansion.lock(conn)
                serving = self._serving_member(conn, expected["node_name"])
                row = self._route(conn, expected["worker_guid"], lock=True)
                _, activity = self._activity(conn, request["job_id"], lock=True)
                current = _binding(activity)
                if {key:value for key,value in current.items() if key != "grant_nonce"} != {key:value for key,value in expected.items() if key != "grant_nonce"}:
                    return ack
                expected = current
                ledger = admission_ledger(row[3])
                ref = ledger["operations"].get(operation["token"])
                if ref != {key:expected[key] for key in _REF_KEYS}:
                    return ack
                issued = expected.get("grant_nonce")
                withdrawal = ""
                if not serving:
                    withdrawal = "Engine entered maintenance before execution was granted."
                elif row[2] in {"retired", "lost"}:
                    withdrawal = "Site Worker route was withdrawn before execution was granted."
                else:
                    placement = self._census_placement(expected["worker_guid"], row)
                    if placement is None:
                        return ack
                    if any(placement[key] != expected[key] for key in
                           ("worker_guid", "site_id", "node_name", "pod_uid", "route_generation")):
                        withdrawal = "Site Worker placement changed before execution was granted."
                    elif self.worker_guid != expected["worker_guid"] or self.site_id != expected["site_id"] or self.node_name != expected["node_name"] or self.pod_uid != expected["pod_uid"]:
                        return ack
                if withdrawal:
                    # The locked activity proves whether execution was ever granted.
                    # Previously granted work remains charged until its exact receipt.
                    if issued is None:
                        now = int(time.time())
                        conn.execute("UPDATE activity_history SET status=?,stderr=?,finished_at=?,updated_at=? WHERE id=?",
                                     (normalize_activity_status("Failed"), withdrawal, now, now, request["job_id"])).close()
                        self._release_charge(conn, expected["worker_guid"], row[3], ledger, operation["token"])
                        conn.commit()
                    elif self.protected and issued == proof["nonce"]:
                        raise AdmissionError("worker_placement_changed")
                    return ack
                if issued is not None and issued != proof["nonce"]:
                    return ack
                if self.protected and generation is not None and (not _integer(generation) or generation != expected["route_generation"]):
                    raise AdmissionError("worker_placement_changed")
                if issued is None:
                    expected["grant_nonce"] = proof["nonce"]
                    self._require_effect(conn, "grant", expected)
                    activity["worker_operation"] = expected
                    conn.execute("UPDATE activity_history SET metadata_json=? WHERE id=?", (_json(activity), request["job_id"])).close()
                # A repeated nonce acknowledges the same grant only under
                # current authority. Withdrawal and receipt paths never issue it.
                self._require_effect(conn, "grant", expected)
                conn.commit()
            finally:
                conn.close()
        except AdmissionError:
            # A transient veto can race a prior commit. The Agent discards
            # intent on "deny". Only a locked cancellation proves no grant.
            if self.protected and (bound is None or not self.cancel_before_dispatch(bound, expected["kind"])):
                raise AdmissionError("worker_authority_unavailable") from None
            return ack
        if self.protected:
            # A committed nonce is evidence of a possible grant. If the
            # installation closes before the reply, leave the Agent intent
            # and reservation unresolved. A definitive deny discards intent.
            permit = self.require_dispatch(bound, expected["kind"], agent_guid, generation=generation,
                                           nonce=proof["nonce"], challenge=proof.get("challenge"))
            if self.authenticated:
                ack["worker_authority"] = permit["permit"]
        ack["status"] = "execute"
        return ack

    @staticmethod
    def _release_charge(conn, worker, metadata, ledger, token):
        del ledger["operations"][token]
        metadata["worker_admission"] = ledger
        conn.execute("UPDATE job_scheduler_worker_routes SET metadata_json=? WHERE worker_guid=?", (_json(metadata), worker)).close()
        cur = conn.execute("UPDATE job_scheduler_workers SET claimed_count=? WHERE worker_guid=? AND claimed_count=?", (len(ledger["operations"]), worker, len(ledger["operations"])+1))
        try:
            if cur.rowcount != 1:
                raise AdmissionError("worker_admission_unaccounted")
        finally:
            cur.close()

    def complete(self, receipt: Mapping[str, Any], *, agent_guid: str, _local: bool = False, _terminal_guard: Callable | None = None, _report_guard: Callable | None = None) -> dict:
        if not isinstance(receipt, dict) or not _integer(receipt.get("job_id")) or receipt.get("status") not in _TERMINAL or not isinstance(receipt.get("context"), dict):
            raise AdmissionError("worker_receipt_invalid")
        operation = wire_operation(receipt["context"].get("worker_operation"))
        if not all(isinstance(receipt.get(key), str) and len(receipt[key].encode("utf-8")) <= 256 * 1024 for key in ("stdout", "stderr")):
            raise AdmissionError("worker_receipt_invalid")
        canonical = {key: receipt[key] for key in ("job_id", "status", "stdout", "stderr")}
        canonical["context"] = {"worker_operation": operation}
        # Agent bounds UTF-8 JSON. ASCII surrogate escaping would reject valid
        # bounded non-ASCII output and strand its durable terminal receipt.
        raw = json.dumps(canonical, sort_keys=True, separators=(",", ":"), ensure_ascii=False, allow_nan=False)
        if len(raw.encode("utf-8")) > 1024 * 1024:
            raise AdmissionError("worker_receipt_invalid")
        digest = hashlib.sha256(raw.encode("utf-8")).hexdigest()
        conn = self.db_factory()
        try:
            _, activity = self._activity(conn, receipt["job_id"])
        finally:
            conn.close()
        expected = _binding(activity)
        if expected["job_id"] != receipt["job_id"] or expected["token"] != operation["token"] or expected["agent_guid"] != agent_guid:
            raise AdmissionError("worker_receipt_unbound")
        if _local:
            if agent_guid or expected["kind"] not in {"ansible", "file_content", "file_stage", "desktop"} or "grant_nonce" in expected:
                raise AdmissionError("worker_receipt_unbound")
            if (self.protected or expected["kind"] == "desktop") and any(
                expected[key] != getattr(self, key) for key in ("worker_guid", "site_id", "node_name", "pod_uid")
            ):
                raise AdmissionError("worker_receipt_unbound")
        elif not agent_guid or "grant_nonce" not in expected:
            raise AdmissionError("worker_receipt_ungranted")
        worker = expected.get("worker_guid")
        if not isinstance(worker, str) or not _UUID.fullmatch(worker):
            raise AdmissionError("worker_receipt_unbound")
        ack = {"worker_operation": operation, "job_id": receipt["job_id"], "status": "committed"}
        # A committed activity tombstone remains proof after empty route
        # history is pruned. Reconnect must not depend on that old route.
        if "receipt_sha256" in expected:
            if expected["receipt_sha256"] != digest:
                raise AdmissionError("worker_receipt_conflict")
            if _report_guard is None:
                return ack
        elif _terminal_guard is not None:
            _terminal_guard(expected)
        elif expected["kind"] in {"file_transfer_upload", "file_transfer_download"}:
            raise AdmissionError("worker_file_transfer_custody_missing")
        conn = self.db_factory()
        try:
            self._begin(conn, expected["node_name"])
            if _report_guard is not None:
                activity = _report_guard(conn, receipt["job_id"])
                row = None
            else:
                row = self._route(conn, worker, lock=True)
                _, activity = self._activity(conn, receipt["job_id"], lock=True)
            current = _binding(activity)
            original = {key:value for key,value in expected.items() if key != "receipt_sha256"}
            if not isinstance(current, dict) or {key:value for key,value in current.items() if key != "receipt_sha256"} != original:
                raise AdmissionError("worker_receipt_changed")
            if "receipt_sha256" in current:
                if current["receipt_sha256"] != digest:
                    raise AdmissionError("worker_receipt_conflict")
                conn.commit()
                return ack
            if row is None:
                row = self._route(conn, worker, lock=True)
            metadata = row[3]
            ledger = admission_ledger(metadata)
            ref = ledger["operations"].get(operation["token"])
            if ref is None or any(current.get(key) != value for key, value in ref.items()):
                raise AdmissionError("worker_receipt_unbound")
            current["receipt_sha256"] = digest
            activity["worker_operation"] = current
            now = int(time.time())
            if _local:
                conn.execute("UPDATE activity_history SET metadata_json=?,status=?,finished_at=?,updated_at=? WHERE id=?", (_json(activity), normalize_activity_status(receipt["status"]), now, now, receipt["job_id"])).close()
            else:
                conn.execute("UPDATE activity_history SET metadata_json=?,status=?,stdout=?,stderr=?,finished_at=?,updated_at=? WHERE id=?", (_json(activity), normalize_activity_status(receipt["status"]), receipt["stdout"], receipt["stderr"], now, now, receipt["job_id"])).close()
            self._release_charge(conn, worker, metadata, ledger, operation["token"])
            conn.commit()
            return ack
        finally:
            conn.close()

    def complete_local(self, ticket: AdmissionTicket, *, status: str = "Completed") -> dict:
        return self.complete({"job_id": ticket.job_id, "status": status, "stdout": "", "stderr": "", "context": {"worker_operation": ticket.wire()}}, agent_guid="", _local=True)
