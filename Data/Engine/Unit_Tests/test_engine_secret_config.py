# ======================================================
# Data\Engine\Unit_Tests\test_engine_secret_config.py
# Description: Validates Engine secret key generation and persistence behavior in runtime configuration.
#
# API Endpoints (if applicable): None
# ======================================================

from __future__ import annotations

import json
from pathlib import Path

from Data.Engine.config import load_runtime_config


def _base_config(tmp_path: Path) -> dict:
    tls_dir = tmp_path / "tls"
    tls_dir.mkdir(parents=True, exist_ok=True)
    cert_path = tls_dir / "server-cert.pem"
    key_path = tls_dir / "server-key.pem"
    bundle_path = tls_dir / "server-bundle.pem"
    cert_path.write_text("cert", encoding="utf-8")
    key_path.write_text("key", encoding="utf-8")
    bundle_path.write_text("bundle", encoding="utf-8")

    return {
        "DATABASE_URL": f"sqlite:///{(tmp_path / 'engine.sqlite3').as_posix()}",
        "TLS_CERT_PATH": str(cert_path),
        "TLS_KEY_PATH": str(key_path),
        "TLS_BUNDLE_PATH": str(bundle_path),
    }


def test_runtime_config_generates_and_reuses_engine_secret(tmp_path: Path) -> None:
    config = _base_config(tmp_path)
    secret_path = tmp_path / "engine" / "engine_secret.txt"
    config["ENGINE_SECRET_PATH"] = str(secret_path)

    first = load_runtime_config(config).secret_key
    second = load_runtime_config(config).secret_key

    assert secret_path.is_file()
    assert len(first) >= 32
    assert second == first


def test_runtime_config_prefers_explicit_secret_without_file_creation(tmp_path: Path) -> None:
    config = _base_config(tmp_path)
    secret_path = tmp_path / "engine" / "engine_secret.txt"
    config["ENGINE_SECRET_PATH"] = str(secret_path)
    config["SECRET_KEY"] = "explicit-engine-secret-override-value"

    settings = load_runtime_config(config)

    assert settings.secret_key == "explicit-engine-secret-override-value"
    assert not secret_path.exists()


def test_runtime_config_ignores_env_secret_and_uses_file(tmp_path: Path, monkeypatch) -> None:
    monkeypatch.setenv("BOREALIS_SECRET", "legacy-shared-secret")

    config = _base_config(tmp_path)
    secret_path = tmp_path / "engine" / "engine_secret.txt"
    config["ENGINE_SECRET_PATH"] = str(secret_path)

    settings = load_runtime_config(config)

    assert settings.secret_key != "legacy-shared-secret"
    assert secret_path.exists()


def test_default_api_groups_include_workflow_routes(tmp_path: Path, monkeypatch) -> None:
    monkeypatch.delenv("BOREALIS_API_GROUPS", raising=False)

    settings = load_runtime_config(_base_config(tmp_path))

    assert "workflows" in settings.api_groups


def test_runtime_config_loads_public_edge_settings(tmp_path: Path, monkeypatch) -> None:
    settings_path = tmp_path / "Engine" / "LetsEncrypt" / "Settings.json"
    settings_path.parent.mkdir(parents=True, exist_ok=True)
    settings_path.write_text(
        json.dumps(
            {
                "enabled": True,
                "fqdn": "borealis.example.com",
                "acme_email": "ops@example.com",
                "public_base_url": "https://borealis.example.com",
                "public_vnc_path": "/remote-desktop/vnc",
                "public_wireguard_host": "borealis.example.com",
                "public_wireguard_port": 30000,
                "http_port": 80,
                "https_port": 443,
                "engine_upstream_host": "127.0.0.1",
                "engine_upstream_port": 5000,
                "vnc_upstream_host": "127.0.0.1",
                "vnc_upstream_port": 4823,
            }
        ),
        encoding="utf-8",
    )
    monkeypatch.setenv("BOREALIS_LETSENCRYPT_SETTINGS_PATH", str(settings_path))

    settings = load_runtime_config(
        {
            "DATABASE_URL": f"sqlite:///{(tmp_path / 'engine.sqlite3').as_posix()}",
            "SECRET_KEY": "public-edge-test-secret",
        }
    )

    assert settings.public_edge_enabled is True
    assert settings.disable_engine_tls is True
    assert settings.public_base_url == "https://borealis.example.com"
    assert settings.public_hostname == "borealis.example.com"
    assert settings.public_vnc_path == "/remote-desktop/vnc"
    assert settings.public_wireguard_host == "borealis.example.com"
    assert settings.public_wireguard_port == 30000
    assert settings.tls_cert_path is None
    assert settings.tls_key_path is None
    assert settings.tls_bundle_path is None
    assert settings.vnc_ws_host == "127.0.0.1"
    assert settings.guacamole_enabled is True
    assert settings.guacd_host == "127.0.0.1"
    assert settings.guacd_port == 4822
    assert settings.guacamole_vnc_ws_path == "/remote-desktop/vnc/guacamole"


def test_worker_configuration_never_loads_or_creates_login_key(tmp_path, monkeypatch):
    from Data.Engine.security import session_secret
    from Data.Engine.services.job_scheduler.security import internal_token, matches_internal_token, read_worker_internal_token
    import pytest

    config = _base_config(tmp_path)
    def unexpected_login_read(*args):
        pytest.fail("Site Worker attempted to load the Engine login key")
    monkeypatch.setattr(session_secret, "load_or_create_engine_secret", unexpected_login_read)
    assert load_runtime_config(config, load_session_key=False).secret_key == ""

    credential = tmp_path / "worker-internal.token"
    with pytest.raises(FileNotFoundError):
        read_worker_internal_token(str(tmp_path))
    expected = internal_token("original fixture Engine secret")
    credential.write_text(expected)
    credential.chmod(0o600)
    assert matches_internal_token(read_worker_internal_token(str(tmp_path)), expected)
    assert not matches_internal_token(expected, "wrong")
    assert not matches_internal_token(expected, "é")
    credential.write_text(expected + "0")
    with pytest.raises(RuntimeError):
        read_worker_internal_token(str(tmp_path))
    credential.write_text(expected)
    credential.chmod(0o644)
    with pytest.raises(RuntimeError):
        read_worker_internal_token(str(tmp_path))
