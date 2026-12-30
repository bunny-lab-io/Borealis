"""Inert, offline D1 transfer experiment on caller-owned scratch streams.

No credentials, paths, transport negotiation, publication or installation.
A full digest alone permits verified whole-object reuse only. Part digests
must come from the trusted plan, never from a partial file or a response.
"""
from dataclasses import dataclass
import hashlib

from engine_input_plan import Content, Root, digest

PART = 8 << 20


@dataclass(frozen=True)
class Transfer:
    root: Root
    target: str
    fingerprint: str
    operation: str
    generation: int
    attempt: int
    content: Content
    parts: tuple[Content, ...] = ()

    def __post_init__(self):
        if (not self.target or not self.fingerprint or not self.operation
                or self.generation < 1 or self.attempt < 1):
            raise ValueError("incomplete transfer scope")
        if self.parts and (sum(p.size for p in self.parts) != self.content.size
                           or any(p.size > PART for p in self.parts)):
            raise ValueError("invalid extent plan")


def missing_parts(plan, stream):
    """Reconcile the receiver after interruption, including after the last write."""
    stream.seek(0, 2)
    if stream.tell() > plan.content.size:
        raise ValueError("unexpected trailing bytes")
    if not plan.parts:
        return () if complete(plan, stream) else ((0, plan.content),)
    missing = []
    offset = 0
    for part in plan.parts:
        stream.seek(offset)
        data = stream.read(part.size)
        if len(data) != part.size or digest(data) != part:
            missing.append((offset, part))
        offset += part.size
    return tuple(missing)


def complete(plan, stream):
    stream.seek(0)
    sha = hashlib.sha256()
    n = 0
    while data := stream.read(PART):
        n += len(data)
        if n > plan.content.size:
            return False
        sha.update(data)
    return n == plan.content.size and sha.hexdigest() == plan.content.sha256


def resume(plan, stream, current, read_range, capacity):
    """Simulate bounded part delivery. No autonomous full retry or fallback.

    current() returns exactly the approved descriptor or None on expiry,
    revocation, HMR, absent provider, or unavailable ownership. The caller
    holds the receiver exclusively. Existing whole-object acquisition uses
    ArtifactCache separately.
    """
    def check():
        if current() != plan:
            raise PermissionError("transfer authority changed")

    check()
    missing = missing_parts(plan, stream)
    if missing and not plan.parts:
        raise ValueError("whole-object acquisition required")
    if capacity < sum(p.size for _, p in missing):
        raise ValueError("insufficient reserved capacity")
    sent = 0
    for offset, part in missing:
        check()
        end = offset + part.size - 1
        status, interval, data = read_range(offset, end)
        if status != 206 or interval != f"bytes {offset}-{end}/{plan.content.size}":
            raise ValueError("range not honored")
        if len(data) != part.size or digest(data) != part:
            raise ValueError("bad extent")
        check()
        stream.seek(offset)
        if stream.write(data) != part.size:
            raise OSError("short extent write")
        stream.flush()
        sent += part.size
    if not complete(plan, stream):
        raise ValueError("whole digest mismatch")
    check()
    return sent
