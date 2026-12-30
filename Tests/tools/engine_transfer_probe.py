"""Offline D1 transfer on private scratch streams and isolated local peers.

No credentials, transport negotiation, public distribution or installation.
A full digest alone permits verified whole-object reuse only. Part digests
must come from the trusted plan, never from a partial file or a response.
"""
from dataclasses import asdict, dataclass, replace
import fcntl
import hashlib
import json
import os
import select
import socket
import stat
import struct
import time

from engine_boot_inputs import OPERAND_ARCHIVE, QUORUM_OVERLAY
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


def _part_map(scope, source):
    parts = bind_parts(scope.whole, source).parts
    data = scope.encode(parts)
    if len(data) > 64 << 10:
        raise ValueError("unbounded part map")
    return data, parts


def delivery_descriptor(repo, release, scope, source, current, *, clock=time.time):
    """First Engine. Only the small commitment goes over the trusted session."""
    scope.validate(repo, release)
    scope.check(current, clock)
    data, _ = _part_map(scope, source)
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
    return _receive(scope, descriptor, authenticated, folder, read_range, capacity, retries, clock)


def _receive(scope, descriptor, authenticated, folder, read_range, capacity, retries, clock):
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


# Private isolated peers only. The real operation owner supplies scope and the
# expected child PID out of band. A listening socket, descriptor or receiver
# file never defines a generation, recipient, approval or input digest.
def boot_scope(verified, target, fingerprint, operation, generation, attempt, valid_from, expires):
    """Bind the complete protected_destination plan, including both extra objects."""
    names = dict(verified.objects)
    if (verified.root.channel != "development"
            or not {OPERAND_ARCHIVE, QUORUM_OVERLAY}.issubset(names)
            or not 2 < len(names) == len(verified.objects) <= 128
            or any(not isinstance(name, str) or not 0 < len(name) <= 256
                   or not isinstance(obj, Content) for name, obj in verified.objects)):
        raise ValueError("incomplete private boot plan")
    inputs = asdict(verified)
    del inputs["outstanding"]  # Diagnostic notes do not define any input.
    raw = json.dumps(inputs, sort_keys=True, separators=(",", ":")).encode()
    return Delivery("first-boot", Transfer(verified.root, target, fingerprint, operation,
                                           generation, attempt, digest(raw)), valid_from, expires)


def _packet(sock, count):
    data = bytearray(count)
    remaining = memoryview(data)
    deadline = time.monotonic() + 90
    while remaining:
        n = sock.recv_into(remaining)
        if not n or time.monotonic() >= deadline:
            raise ConnectionError("incomplete delivery")
        remaining = remaining[n:]
    return bytes(data)


def _session(sock, peer_pid, repo, verified, grant, current):
    # The initial native control path uses Linux SO_PEERCRED. Pin both sides
    # to the actual supervised peer, never to a PID supplied on the socket.
    if (sock.family != socket.AF_UNIX or sock.type != socket.SOCK_STREAM
            or type(peer_pid) is not int or peer_pid <= 0 or peer_pid == os.getpid() or
            struct.unpack("iII", sock.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
            != (peer_pid, os.geteuid(), os.getegid())):
        raise PermissionError("wrong preparation peer")
    monitor = select.poll()
    monitor.register(sock, select.POLLRDHUP | select.POLLHUP | select.POLLERR)
    sock.settimeout(90)
    verified.root.check(repo)
    w = grant.whole
    expected = boot_scope(verified, w.target, w.fingerprint, w.operation, w.generation, w.attempt,
                          grant.valid_from, grant.expires)
    if (grant != expected or type(grant.valid_from) is not int or type(grant.expires) is not int
            or not 0 < grant.valid_from < grant.expires):
        raise PermissionError("unbound boot plan")

    def check():
        grant.check(current, time.time)
        if monitor.poll(0):
            raise ConnectionError("delivery owner disconnected")

    check()
    binding = hashlib.sha256(json.dumps(asdict(grant), sort_keys=True).encode()).digest()
    scopes = tuple(replace(grant, asset=name, whole=replace(w, content=obj)) for name, obj in verified.objects)
    return binding, scopes, check


def offer_boot(sock, peer_pid, repo, verified, grant, current, sources):
    """First Engine fixture. Verify every approved source before serving any bytes."""
    binding, scopes, check = _session(sock, peer_pid, repo, verified, grant, current)
    if set(sources) != {s.asset for s in scopes} or _packet(sock, 32) != binding:
        raise PermissionError("different boot plan or recipient")
    maps, parts = [], []
    for scope in scopes:
        path = sources[scope.asset]
        if path.resolve() != path.absolute():
            raise ValueError("redirected source")
        check()
        data, bound = _part_map(scope, path)
        maps.append(data)
        parts.append(bound)
    # Commit all extent maps to this exact peer and operation in one response.
    check()
    sock.sendall(binding + b"".join(struct.pack("!I", len(m)) + hashlib.sha256(m).digest() for m in maps))
    for data in maps:
        sock.sendall(data)
    # The client may request only a canonical part of an approved input.
    last = (-1, -1)
    retries = 0
    for _ in range(1 + sum(len(p) + 2 for p in parts)):
        index, part = struct.unpack("!II", _packet(sock, 8))
        check()
        if index == len(scopes) and part == 0:
            sock.sendall(binding)
            return
        if index >= len(scopes) or part >= len(parts[index]) or (index, part) < last:
            raise ValueError("invalid part request")
        if index != last[0]:
            retries = 0
        if (index, part) == last:
            retries += 1
            if retries > 2:
                raise ValueError("excessive retransmission")
        last = index, part
        scope = scopes[index]
        size, offset = scope.whole.content.size, part * PART
        with regular_reader(sources[scope.asset], size) as reader:
            reader.seek(offset)
            expected = parts[index][part]
            data = reader.read(expected.size)
            if len(data) != expected.size or digest(data) != expected:
                raise ValueError("source changed")
        check()
        sock.sendall(struct.pack("!IIII", 206, offset, offset + len(data) - 1, size))
        sock.sendall(data)
    raise ValueError("excessive delivery requests")


def receive_boot(sock, peer_pid, repo, verified, grant, current, folder, budget, *, retries=0):
    """Stage a complete first-boot plan under independent, current destination authority.

    The supervisor supplies the trusted catalog, source pins and native operand
    inspection via protected_destination. Never construct verified from this
    socket. Range data and descriptors remain untrusted. No activation follows.
    """
    binding, scopes, check = _session(sock, peer_pid, repo, verified, grant, current)
    sock.sendall(binding)
    if _packet(sock, 32) != binding:
        raise PermissionError("unbound sender")
    proofs = []
    for _ in scopes:
        size, sha = struct.unpack("!I32s", _packet(sock, 36))
        if not 0 < size <= 64 << 10:
            raise ValueError("unbounded part map")
        proofs.append(Content(sha.hex(), size))
    maps = [_packet(sock, proof.size) for proof in proofs]
    if any(digest(data) != proof for data, proof in zip(maps, proofs)):
        raise PermissionError("unauthenticated boot map")
    sent = {}
    for i, (scope, proof, data) in enumerate(zip(scopes, proofs, maps)):
        def approved():
            check()
            return scope, proof

        def fetch(start, end):
            try:
                sock.sendall(struct.pack("!II", i, start // PART))
                status, first, last, size = struct.unpack("!IIII", _packet(sock, 16))
                return status, f"bytes {first}-{last}/{size}", _packet(sock, end - start + 1)
            except OSError as exc:
                # Never retry a partially consumed frame on the same stream.
                raise OSError("reconnect to resume interrupted delivery") from exc

        sent[scope.asset] = _receive(scope, data, approved, folder, fetch, budget(), retries, time.time)
    check()
    sock.sendall(struct.pack("!II", len(scopes), 0))
    if _packet(sock, 32) != binding:
        raise PermissionError("unconfirmed transfer")
    grant.check(current, time.time)
    return sent
