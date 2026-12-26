"""Internal job-scheduler authentication helpers."""

from __future__ import annotations

import hmac
import os
import re
import stat
from hashlib import sha256
from typing import Any

INTERNAL_TOKEN_HEADER = "X-Borealis-Internal-Token"
_TOKEN_CONTEXT = b"borealis-job-scheduler-internal-v1"


def internal_token(secret: Any) -> str:
    value = str(secret or "").strip().encode("utf-8")
    if not value:
        return ""
    return hmac.new(value, _TOKEN_CONTEXT, sha256).hexdigest()


def read_worker_internal_token(identity_root: str) -> str:
    path = os.path.join(identity_root, "worker-internal.token")
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK | os.O_CLOEXEC)
    with os.fdopen(fd, "rb") as token_file:
        info = os.fstat(fd)
        if not stat.S_ISREG(info.st_mode) or stat.S_IMODE(info.st_mode) != 0o600 or info.st_nlink != 1:
            raise RuntimeError("invalid Site Worker credential file")
        token = token_file.read(65)
    if not re.fullmatch(rb"[a-f0-9]{64}", token):
        raise RuntimeError("invalid Site Worker credential")
    return token.decode("ascii")


def matches_internal_token(expected: str, presented: Any) -> bool:
    candidate = str(presented or "").strip()
    return bool(expected and candidate.isascii() and hmac.compare_digest(expected, candidate))


def validate_internal_token(secret: Any, presented: Any) -> bool:
    return matches_internal_token(internal_token(secret), presented)
