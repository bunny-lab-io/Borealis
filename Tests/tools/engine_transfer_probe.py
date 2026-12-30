"""Inert, offline D1 transfer experiment on caller-owned scratch streams.

No credentials, transport negotiation, public distribution or installation.
A full digest alone permits verified whole-object reuse only. Part digests
must come from the trusted plan, never from a partial file or a response.
"""
from dataclasses import asdict, dataclass, replace
import fcntl
import hashlib
import json
import os
import stat
import time

from engine_input_plan import Content, Root, decode, digest, regular_reader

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
        if (any(not isinstance(s, str) or not s.strip() or len(s) > 256
                for s in (self.target, self.fingerprint, self.operation))
                or any(type(i) is not int or i < 1 for i in (self.generation, self.attempt))):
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


def bind_parts(whole, source):
    """First Engine only. Derive extents while verifying the approved object.

    The resulting extents alone confer no authority. Bind their commitment
    to the authenticated operation separately with delivery_descriptor.
    """
    if whole.parts or whole.content.size > 256 * PART:
        raise ValueError("expected bounded whole object only")
    sha = hashlib.sha256()
    parts = []
    with regular_reader(source, whole.content.size) as reader:
        remaining = whole.content.size
        while remaining:
            size = min(PART, remaining)
            chunk = reader.read(size)
            if len(chunk) != size:
                raise ValueError("source changed")
            sha.update(chunk)
            parts.append(digest(chunk))
            remaining -= size
        if reader.read(1) or sha.hexdigest() != whole.content.sha256:
            raise ValueError("untrusted source")
    return replace(whole, parts=tuple(parts))


@dataclass(frozen=True)
class Delivery:
    """Existing authenticated preparation scope. Staging only, never activation."""
    asset: str
    whole: Transfer
    valid_from: int
    expires: int

    def validate(self, repo, release):
        # release comes from inspect_inputs under caller-verified publication or
        # private authority. An extent descriptor cannot name its own source.
        release.root.check(repo)
        if (self.whole.parts or self.whole.root != release.root
                or not isinstance(self.asset, str) or not self.asset or len(self.asset) > 256
                or type(self.expires) is not int or type(self.valid_from) is not int
                or not 0 < self.valid_from < self.expires
                or [obj for name, obj in release.objects if name == self.asset] != [self.whole.content]):
            raise ValueError("unbound staging input")

    def check(self, current, clock):
        live = current()
        # Recheck *after* obtaining authority, including after an I/O stall.
        if live != self or not self.valid_from <= clock() < self.expires:
            raise PermissionError("inactive delivery scope")

    def encode(self, parts):
        # Fixed offsets and widths. Bind the complete scope to the map digest.
        doc = {"kind": "borealis-stage-parts-1", "scope": asdict(self),
               "width": PART, "hashes": [part.sha256 for part in parts]}
        return json.dumps(doc, sort_keys=True, separators=(",", ":")).encode()


def delivery_descriptor(repo, release, scope, source, current, *, clock=time.time):
    """First Engine. Only the small commitment goes over the trusted session."""
    scope.validate(repo, release)
    scope.check(current, clock)
    data = scope.encode(bind_parts(scope.whole, source).parts)
    if len(data) > 64 << 10:
        raise ValueError("unbounded part map")
    commitment = digest(data)
    scope.check(current, clock)
    return data, commitment


def receive_delivery(repo, release, scope, descriptor, authenticated, folder, read_range,
                     capacity, *, retries=0, clock=time.time):
    """Untrusted descriptor and ranges, independent trusted session reader.

    authenticated() returns (current Delivery, first Engine commitment) from
    the operation's protected control channel, or None on any authority gap.
    Neither value can be learned from a response, receiver cache or partial file.
    """
    scope.validate(repo, release)
    size = scope.whole.content.size
    count = (size + PART - 1) // PART
    if (not isinstance(descriptor, bytes) or not 0 < len(descriptor) <= 64 << 10
            or count > 256):
        raise ValueError("unbounded part map")
    commitment = digest(descriptor)

    def live():
        proof = authenticated()
        return proof[0] if isinstance(proof, tuple) and len(proof) == 2 and proof[1] == commitment else None

    scope.check(live, clock)
    hashes = decode(descriptor).get("hashes")
    if not isinstance(hashes, list) or len(hashes) != count or not all(isinstance(h, str) for h in hashes):
        raise ValueError("extent coverage")
    parts = tuple(Content(h, min(PART, size - i * PART)) for i, h in enumerate(hashes))
    if scope.encode(parts) != descriptor:
        raise ValueError("descriptor differs from approved delivery")
    plan = replace(scope.whole, parts=parts)

    def current():
        scope.check(live, clock)
        return plan

    return receive(plan, folder, current, read_range, capacity, retries=retries)


def resume(plan, stream, current, read_range, capacity, *, retries=0):
    """Simulate bounded part delivery. No autonomous full retry or fallback.

    current() returns exactly the approved descriptor or None on expiry,
    revocation, HMR, absent provider, or unavailable ownership. The caller
    holds the receiver exclusively. Existing whole-object acquisition uses
    ArtifactCache separately.
    """
    def check():
        if current() != plan:
            raise PermissionError("transfer authority changed")

    if type(retries) is not int or not 0 <= retries <= 2:
        raise ValueError("invalid transfer retry budget")
    check()
    missing = missing_parts(plan, stream)
    if missing and not plan.parts:
        raise ValueError("whole-object acquisition required")
    if type(capacity) is not int or capacity < sum(p.size for _, p in missing):
        raise ValueError("insufficient reserved capacity")
    sent = 0
    for offset, part in missing:
        end = offset + part.size - 1
        while True:
            check()
            try:
                status, interval, data = read_range(offset, end)
            except (ConnectionError, TimeoutError):
                if not retries:
                    raise
            else:
                if status != 206 or interval != f"bytes {offset}-{end}/{plan.content.size}":
                    raise ValueError("range not honored")
                if len(data) == part.size and digest(data) == part:
                    break
                if not retries:
                    raise ValueError("bad extent")
            retries -= 1  # one aggregate budget, never multiplied by the part count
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


def receive(plan, folder, current, read_range, capacity, *, retries=0):
    """Exercise restart on exclusive, private, already budgeted Linux scratch.

    The path is receiver-local. No grant or progress bit is reused from disk.
    A verified final object is never overwritten. This does not install it.
    """
    if not plan.parts or current() != plan:
        raise PermissionError("unapproved receiver")
    if folder.resolve() != folder.absolute():
        raise ValueError("redirected receiver")
    directory = os.open(folder, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        scope = os.fstat(directory)
        if scope.st_uid != os.geteuid() or scope.st_mode & 0o077:
            raise ValueError("private receiver required")
        fcntl.flock(directory, fcntl.LOCK_EX | fcntl.LOCK_NB)
        name = plan.content.sha256
        pending = "." + name + ".partial"
        try:
            fd = os.open(name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=directory)
        except FileNotFoundError:
            if current() != plan:
                raise PermissionError("transfer authority changed")
        else:
            with os.fdopen(fd, "rb") as stream:
                info = os.fstat(fd)
                if (not stat.S_ISREG(info.st_mode) or info.st_uid != os.geteuid()
                        or stat.S_IMODE(info.st_mode) not in (0o400, 0o600) or not complete(plan, stream)):
                    raise ValueError("conflicting destination")
                if current() != plan:
                    raise PermissionError("transfer authority changed")
                # A crash after link but before unlink leaves two references.
                try:
                    other = os.stat(pending, dir_fd=directory, follow_symlinks=False)
                except FileNotFoundError:
                    if info.st_nlink != 1 or stat.S_IMODE(info.st_mode) != 0o400:
                        raise ValueError("unexpected destination ownership")
                    return 0
                if info.st_nlink != 2 or not os.path.samestat(info, other):
                    raise ValueError("conflicting partial object")
                os.fchmod(fd, 0o400)
                os.fsync(fd)
                os.unlink(pending, dir_fd=directory)
                os.fsync(directory)
                return 0
        fd = os.open(pending, os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW | os.O_NONBLOCK, 0o600, dir_fd=directory)
        with os.fdopen(fd, "r+b") as stream:
            info = os.fstat(fd)
            if (not stat.S_ISREG(info.st_mode) or info.st_uid != os.geteuid()
                    or info.st_nlink != 1 or info.st_mode & 0o077):
                raise ValueError("unsafe partial object")
            os.fsync(directory)
            sent = resume(plan, stream, current, read_range, capacity, retries=retries)
            os.fsync(fd)
            if current() != plan or not os.path.samestat(info, os.stat(pending, dir_fd=directory, follow_symlinks=False)):
                raise PermissionError("receiver or authority changed")
            os.link(pending, name, src_dir_fd=directory, dst_dir_fd=directory, follow_symlinks=False)
            os.fchmod(fd, 0o400)
            os.fsync(fd)
            os.fsync(directory)
            os.unlink(pending, dir_fd=directory)
            os.fsync(directory)
            return sent
    finally:
        os.close(directory)
