#!/usr/bin/env python3
"""Generate reviewed route contract and API documentation table from Go AST."""

from __future__ import annotations

import json
from pathlib import Path
import subprocess


ROOT = Path(__file__).resolve().parents[2]
GO = ROOT / "Dependencies/Go/go1.25.12/bin/go"
SOURCE_ROOT = "Data/Engine/Containers/api-backend/cmd/api-backend"
MANIFEST = ROOT / "Tests/manifests/api-routes.json"
DOC = ROOT / "Docs/Reference/Data and Schema/api-route-inventory.md"
PROBE_TEST = "Data/Engine/Containers/api-backend/cmd/api-backend/probe_contracts_test.go"
CONTROLLER_TEST = "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_controller_test.go"
CLUSTER_TEST = "Data/Engine/Containers/api-backend/cmd/api-backend/server_cluster_test.go"
AEGIS_CLUSTER_TEST = "Data/Engine/Containers/api-backend/cmd/api-backend/aegis_cluster_fanout_test.go"

REVIEWED_ROUTE_TESTS = {
    (pattern, "Data/Engine/Containers/api-backend/cmd/api-backend/server_cluster.go"): CLUSTER_TEST
    for pattern in (
        "GET /api/bootstrap/cluster/join/{id}/events",
        "GET /api/server/cluster",
        "GET /api/server/cluster/banner",
        "GET /api/server/cluster/events",
        "GET /api/server/cluster/releases",
        "POST /api/bootstrap/cluster/join",
        "POST /api/server/cluster/admissions/{id}/approve",
        "POST /api/server/cluster/enable",
        "POST /api/server/cluster/hmr/exit",
        "POST /api/server/cluster/hmr/start",
        "POST /api/server/cluster/invitations",
        "POST /api/server/cluster/membership/scale",
        "POST /api/server/cluster/nodes/{id}/maintenance",
        "POST /api/server/cluster/nodes/{id}/remove",
        "POST /api/server/cluster/operations/{id}/cancel",
        "POST /api/server/cluster/operations/{id}/retry",
        "POST /api/server/cluster/postgres/emergency-failover",
        "POST /api/server/cluster/postgres/switchover",
        "POST /api/server/cluster/updates",
    )
}
REVIEWED_ROUTE_TESTS[(
    "POST /api/server/cluster/admissions/{id}/cancel",
    "Data/Engine/Containers/api-backend/cmd/api-backend/server_cluster.go",
)] = "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_admission_test.go"
REVIEWED_ROUTE_TESTS.update({
    (pattern, "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_ssh_preflight.go"):
        "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_ssh_preflight_test.go"
    for pattern in (
        "POST /api/server/cluster/onboarding/host-key",
        "POST /api/server/cluster/onboarding/inspect",
    )
})
REVIEWED_ROUTE_TESTS.update({
    (pattern, "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_existing_identity_api.go"):
        "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_existing_identity_api_test.go"
    for pattern in (
        "POST /api/server/cluster/nodes/{id}/identity-recovery/plan",
        "GET /api/server/cluster/nodes/{id}/identity-recovery/operations/{operation}",
    )
})
REVIEWED_ROUTE_TESTS[(
    "POST /api/server/cluster/nodes/{id}/identity-recovery/operations/{operation}/confirm",
    "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_existing_identity_api.go",
)] = "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_existing_identity_confirmation_api_test.go"
REVIEWED_ROUTE_TESTS[(
    "POST /internal/cluster/existing-identity-plan",
    "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_controller.go",
)] = "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_existing_identity_broker_test.go"
REVIEWED_ROUTE_TESTS[(
    "POST /internal/cluster/existing-identity-custody",
    "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_controller.go",
)] = "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_existing_identity_custody_broker_test.go"
REVIEWED_ROUTE_TESTS[(
    "POST /internal/cluster/ssh-prejoin-custody",
    "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_controller.go",
)] = "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_ssh_prejoin_custody_broker_test.go"
REVIEWED_ROUTE_TESTS[(
    "POST /internal/cluster/ssh-k3s-join",
    "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_controller.go",
)] = "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_ssh_join_broker_test.go"
REVIEWED_ROUTE_TESTS[(
    "POST /internal/cluster/k3s-join-result",
    "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_controller.go",
)] = "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_ssh_join_source_test.go"
REVIEWED_ROUTE_TESTS.update({
    (pattern, "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_ssh_preparation_api.go"):
        "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_ssh_preparation_api_test.go"
    for pattern in (
        "GET /api/server/cluster/onboarding/operations/{id}/preparation-plan",
        "POST /api/server/cluster/onboarding/operations/{id}/prepare",
    )
})
REVIEWED_ROUTE_TESTS.update(
    {
        (pattern, "Data/Engine/Containers/api-backend/cmd/api-backend/main.go"): PROBE_TEST
        for pattern in ("/startup", "/ready", "/live")
    }
)
REVIEWED_ROUTE_TESTS[(
    "POST /internal/cluster/aegis-key",
    "Data/Engine/Containers/api-backend/cmd/api-backend/aegis_cluster_fanout.go",
)] = AEGIS_CLUSTER_TEST
REVIEWED_ROUTE_TESTS[(
    "POST /internal/cluster/ssh-preparation-source",
    "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_controller.go",
)] = "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_ssh_source_broker_test.go"
REVIEWED_ROUTE_TESTS[(
    "POST /internal/cluster/preparation-release",
    "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_preparation_release.go",
)] = "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_preparation_release_test.go"
REVIEWED_ROUTE_TESTS[(
    "POST /internal/cluster/ssh-preparation-clean-targets",
    "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_ssh_preparation_clean_broker.go",
)] = "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_ssh_preparation_clean_broker_test.go"
REVIEWED_ROUTE_TESTS.update({
    (pattern, "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_controller.go"):
        "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_ssh_vip_broker_test.go"
    for pattern in ("POST /internal/cluster/ssh-vip-scope", "POST /internal/cluster/ssh-vip-check")
})
REVIEWED_ROUTE_TESTS.update(
    {
        (pattern, "Data/Engine/Containers/api-backend/cmd/api-backend/borealis_operator.go"): (
            "Data/Engine/Containers/api-backend/cmd/api-backend/borealis_operator_test.go"
        )
        for pattern in ("/startup", "/ready", "/live")
    }
)
REVIEWED_ROUTE_TESTS.update(
    {
        (pattern, "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_controller.go"): CONTROLLER_TEST
        for pattern in ("GET /startup", "GET /ready", "GET /live")
    }
)


REVIEWED_ROUTE_TESTS[(
    "POST /internal/cluster/recovery/artifact-read",
    "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_automatic_recovery_artifact_rpc.go",
)] = "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_automatic_recovery_artifact_rpc_test.go"


REVIEWED_ROUTE_TESTS[(
    "/api/internal/job-scheduler/agent-result",
    "Data/Engine/Containers/api-backend/cmd/api-backend/internal_scheduler.go",
)] = "Data/Engine/Containers/api-backend/cmd/api-backend/scheduler_agent_result_test.go"


REVIEWED_ROUTE_TESTS[(
    "POST /api/internal/job-scheduler/worker-shell",
    "Data/Engine/Containers/api-backend/cmd/api-backend/remote_shell.go",
)] = "Data/Engine/Containers/api-backend/cmd/api-backend/remote_shell_edge_test.go"


REVIEWED_ROUTE_TESTS[(
    "/api/internal/job-scheduler/worker-authority",
    "Data/Engine/Containers/api-backend/cmd/api-backend/internal_scheduler.go",
)] = "Data/Engine/Containers/api-backend/cmd/api-backend/protected_worker_test.go"


REVIEWED_ROUTE_TESTS[(
    "POST /internal/cluster/protected-observation",
    "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_controller.go",
)] = "Data/Engine/Containers/api-backend/cmd/api-backend/protected_broker_test.go"


REVIEWED_ROUTE_TESTS.update({
    (pattern, f"{SOURCE_ROOT}/protected_resume.go"): f"{SOURCE_ROOT}/cluster_cold_observer_linux_test.go"
    for pattern in ("GET /api/bootstrap/state", "POST /api/bootstrap/aegis/unlock")
})


def classify(pattern: str) -> tuple[str, str]:
    route_path = pattern.split(" ", 1)[-1]
    if route_path == "/api/internal/job-scheduler/worker-shell":
        return "internal-scheduler", "pod-bound-worker-token-signed-shell-and-scheduler-assignment"
    if route_path == "/internal/cluster/protected-observation":
        return "internal-cluster", "protected-build-operator-aead-challenge-pod-and-revision"
    if route_path == "/api/internal/job-scheduler/worker-authority":
        return "internal-scheduler", "protected-build-pod-bearer-live-route-and-execution-authority"
    if route_path == "/api/internal/job-scheduler/agent-result":
        return "internal-scheduler", "pod-bound-worker-token-and-scheduler-assignment"
    if route_path in {"/health", "/healthz", "/startup", "/ready", "/live"}:
        return "health", "none"
    if route_path.startswith("/v1/"):
        return "operator", "operator-hmac"
    if route_path in {
        "/api/internal/job-scheduler/work-items", "/api/internal/job-scheduler/workflow/start",
        "/api/internal/job-scheduler/host-service-event", "/api/internal/job-scheduler/vpn-prepare",
    }:
        return "internal-scheduler", "internal-hmac-and-body-bound-engine-command-proof"
    if route_path in {"/api/internal/job-scheduler/credential/", "/api/internal/job-scheduler/service-account/"}:
        return "internal-scheduler", "internal-hmac-and-expiring-engine-credential-proof"
    if route_path.startswith("/api/internal/"):
        return "internal-scheduler", "internal-hmac"
    if route_path == "/internal/cluster/recovery/artifact-read":
        return "internal-cluster", "operator-derived-aead-and-member-restore-lease"
    if route_path == "/internal/cluster/existing-identity-plan":
        return "internal-cluster", "operator-derived-aead-and-controller-reservation"
    if route_path == "/internal/cluster/existing-identity-custody":
        return "internal-cluster", "operator-derived-aead-and-existing-member-phase-lease"
    if route_path == "/internal/cluster/ssh-prejoin-custody":
        return "internal-cluster", "operator-derived-aead-and-preparation-phase-lease"
    if route_path == "/internal/cluster/ssh-k3s-join":
        return "internal-cluster", "operator-derived-aead-and-confirmed-source-preparation-lease"
    if route_path == "/internal/cluster/k3s-join-result":
        return "internal-cluster", "operator-derived-aead-and-pending-native-job-receipt"
    if route_path == "/internal/cluster/preparation-release":
        return "internal-cluster", "operator-derived-aead-and-inspection-or-confirmation-bound-release-read"
    if route_path == "/internal/cluster/ssh-preparation-clean-targets":
        return "internal-cluster", "operator-derived-aead-and-confirmed-waiting-proposal"
    if route_path in {"/internal/cluster/ssh-preparation-source", "/internal/cluster/ssh-vip-scope", "/internal/cluster/ssh-vip-check"}:
        return "internal-cluster", "operator-derived-aead-and-target-lease"
    if route_path.startswith("/internal/cluster/"):
        return "internal-cluster", "mutual-tls"
    if route_path.startswith("/api/agent/"):
        if route_path.startswith("/api/agent/enroll/"):
            return "agent-enrollment", "public-enrollment-contract"
        return "agent", "device-token-dpop"
    if route_path.startswith("/api/bootstrap/") or route_path in {
        "/api/auth/login",
        "/api/auth/passkeys/authenticate/options",
        "/api/auth/passkeys/authenticate/verify",
    }:
        return "public-bootstrap", "bootstrap-contract"
    if route_path == "/":
        return "fallback", "shared-public-gate"
    return "operator-api", "operator-session"


def reviewed_evidence() -> dict[tuple[str, str], tuple[str | None, str | None]]:
    """Load route-specific test choices already accepted into inventory.

    New routes intentionally receive no automatic companion-file assignment.
    Policy then fails until author records focused test or reviewed exemption.
    """

    try:
        inventory = json.loads(MANIFEST.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError):
        return {}
    if not isinstance(inventory, list):
        return {}
    evidence = {
        (entry["pattern"], entry["source"]): (entry.get("test"), entry.get("test_exemption"))
        for entry in inventory
        if isinstance(entry, dict) and isinstance(entry.get("pattern"), str) and isinstance(entry.get("source"), str)
    }
    for key, test_path in REVIEWED_ROUTE_TESTS.items():
        evidence[key] = (test_path, None)
    return evidence


def main() -> int:
    go_bin = GO if GO.is_file() else Path("go")
    proc = subprocess.run(
        [str(go_bin), "run", "Tests/tools/routeinventory/main.go", "--root", SOURCE_ROOT, "--repo", "."],
        cwd=ROOT,
        check=True,
        text=True,
        stdout=subprocess.PIPE,
    )
    routes = json.loads(proc.stdout)
    evidence = reviewed_evidence()
    inventory = []
    for route in routes:
        route_class, auth = classify(route["pattern"])
        test_path, exemption = evidence.get((route["pattern"], route["source"]), (None, None))
        inventory.append(
            {
                **route,
                "class": route_class,
                "authentication": auth,
                "test": test_path,
                "test_exemption": exemption,
            }
        )
    MANIFEST.write_text(json.dumps(inventory, indent=2) + "\n", encoding="utf-8")

    lines = [
        "# Engine API Route Inventory",
        "",
        "This generated review surface lists routes registered by production Go backend. Route classes separate public operator, device, bootstrap, internal scheduler, operator bridge, health, and fallback contracts.",
        "",
        "Regenerate with `python3 Tests/tools/generate_api_route_inventory.py`, then run `python3 Tests/policy/check_api_routes.py`.",
        "",
        "| Route pattern | Class | Authentication | Source |",
        "| --- | --- | --- | --- |",
    ]
    for route in inventory:
        lines.append(
            f"| `{route['pattern']}` | `{route['class']}` | `{route['authentication']}` | `{route['source']}:{route['line']}` |"
        )
    lines.extend(
        [
            "",
            '??? example "Detailed Codex Breakdown"',
            "",
            "    - Inventory source: `Tests/manifests/api-routes.json`.",
            "    - AST extractor: `Tests/tools/routeinventory/main.go`.",
            "    - Policy: `Tests/policy/check_api_routes.py`.",
            "    - Go route registration remains authoritative; this page must not be edited independently from generated inventory.",
            "",
        ]
    )
    DOC.write_text("\n".join(lines), encoding="utf-8")
    print(f"Generated {len(inventory)} route contracts")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
