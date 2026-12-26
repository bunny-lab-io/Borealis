"""Verify Engine-issued JWTs with the public key mounted in the Site Worker."""

import os
import re
from pathlib import Path
from typing import Any, Optional

import jwt
from cryptography.exceptions import InvalidSignature
from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PublicKey


class JWTVerifier:
    def __init__(self, public_key: Ed25519PublicKey):
        self._public_key = public_key

    def verify_recovery_probe(self, body: bytes, signature: str) -> bool:
        if not re.fullmatch(r"[a-f0-9]{128}", signature):
            return False
        try:
            self._public_key.verify(bytes.fromhex(signature), b"borealis/recovery/worker-reachability/v2\x00" + body)
            return True
        except InvalidSignature:
            return False

    def decode(self, token: str, *, audience: Optional[str] = None) -> dict[str, Any]:
        return jwt.decode(token, self._public_key, algorithms=["EdDSA"], audience=audience,
                          options={"require": ["exp", "iat", "sub"]})


def load_verifier() -> JWTVerifier:
    secret = Path(os.environ.get("BOREALIS_ENGINE_SECRET_PATH") or
                  "/opt/Borealis/Engine/Services/api-backend/secrets/engine_secret.txt")
    with (secret.parent / "worker-jwt.pub").open("rb") as key_file:
        raw = key_file.read(33)
    return JWTVerifier(Ed25519PublicKey.from_public_bytes(raw))
