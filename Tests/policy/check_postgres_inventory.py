#!/usr/bin/env python3
"""Validate required PostgreSQL Go tests and audit actual go test -json results."""

from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import re
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[2]
MANIFEST = ROOT / "Tests/manifests/postgres-tests.json"
SOURCE = ROOT / "Data/Engine/Containers/api-backend/cmd/api-backend"
PACKAGE = "borealis/api-backend/cmd/api-backend"
SHARD_COUNT = 8


def required_shards(path: Path = MANIFEST) -> list[list[str]]:
    data = json.loads(path.read_text(encoding="utf-8"))
    shards = data.get("shards") if isinstance(data, dict) else None
    if not isinstance(shards, list) or len(shards) != SHARD_COUNT:
        raise ValueError(f"expected {SHARD_COUNT} PostgreSQL shards")
    seen = set()
    for shard in shards:
        if not isinstance(shard, list) or not shard:
            raise ValueError("empty or invalid PostgreSQL shard")
        for test in shard:
            if not isinstance(test, str) or not re.fullmatch(r"Test[A-Z0-9_]\w*", test):
                raise ValueError(f"invalid test name: {test!r}")
            if test in seen:
                raise ValueError(f"duplicate required test: {test}")
            seen.add(test)
    return shards


def required_tests(path: Path = MANIFEST) -> list[str]:
    return sorted(test for shard in required_shards(path) for test in shard)


def protected_processes() -> list[str]:
    names = json.loads(MANIFEST.read_bytes())["protected_processes"]
    if not names or any(not re.fullmatch(r"Test[A-Z0-9_]\w*", name) for name in names):
        raise ValueError("invalid protected PostgreSQL process list")
    return ["borealis_c2/" + name for name in names]


def source_tests(source: Path = SOURCE) -> list[str]:
    candidate = ROOT / "Dependencies/Go/go1.25.12/bin/go"
    go = os.environ.get("BOREALIS_GO_BIN") or (str(candidate) if candidate.is_file() else "go")
    result = subprocess.run(
        [go, "run", str(ROOT / "Tests/tools/postgresinventory/main.go"), "--root", str(source)],
        cwd=ROOT, env={**os.environ, "GOWORK": "off"}, check=True, text=True, capture_output=True,
    )
    return json.loads(result.stdout)


def validate_inventory(required: list[str], discovered: list[str]) -> None:
    missing = sorted(set(discovered) - set(required))
    stale = sorted(set(required) - set(discovered))
    if len(set(required)) != len(required) or len(set(discovered)) != len(discovered):
        raise ValueError("duplicate PostgreSQL test in inventory or discovery")
    if missing or stale or not discovered:
        raise ValueError(f"source/inventory drift: unregistered={missing}, missing={stale}")


def audit_results(required: list[str], path: Path) -> None:
    started: set[str] = set()
    passed: set[str] = set()
    expected = set(required)
    package_started = package_passed = False
    with path.open(encoding="utf-8") as stream:
        for line in stream:
            event = json.loads(line)
            if event.get("Package") != PACKAGE:
                raise ValueError(f"unexpected result package: {event.get('Package')!r}")
            action, test = event.get("Action"), event.get("Test", "")
            if action in {"skip", "fail", "build-fail"}:
                raise ValueError(f"required PostgreSQL result {action}: {test or PACKAGE}")
            if test and test.partition("/")[0] not in expected:
                raise ValueError(f"unexpected test result: {test}")
            if not package_started:
                if test or action != "start":
                    raise ValueError("missing package start")
                package_started = True
                continue
            if action == "start" or package_passed:
                raise ValueError("duplicate package or result after completion")
            if not test:
                package_passed = action == "pass"
            elif action == "run":
                if test in started:
                    raise ValueError(f"duplicate test run: {test}")
                started.add(test)
            elif action == "pass":
                if test not in started or test in passed:
                    raise ValueError(f"unexpected test pass: {test}")
                passed.add(test)
    if expected - passed or started != passed or not package_passed:
        raise ValueError(
            f"incomplete PostgreSQL run: missing={sorted(expected - passed)}, "
            f"unfinished={sorted(started - passed)}, package_passed={package_passed}"
        )


ADMISSION_CASES = frozenset({
    "bound_shell_input_orders_with_placement_withdrawal",
    "concurrent_distinct_worker_cap",
    "concurrent_single_grant_and_journal_loss_fence",
    "copied_activity_binding_cannot_grant_complete_or_ack",
    "deleted_terminal_history_never_grants_or_fabricates_ack",
    "duplicate_json_cannot_erase_census_charge",
    "durable Engine drain excludes admissions and preserves terminal settlement",
    "file_call_timeout_orders_with_agent_grant",
    "file_content_local_close_receipt_replay_preserves_count",
    "file_stage_upload_guarded_terminal_preserves_worker_cap",
    "missing_route_publication_admit_stop_has_no_lock_inversion",
    "mixed_current_rank_cannot_admit_fifth_worker",
    "mixed_current_rank_preserves_original_terminal_and_replay",
    "native_heartbeat_rejects_replaced_and_retired_placement",
    "native_route_publication_during_registration_preserves_ledger",
    "ordinary_activity_writer_preserves_fresh_custody",
    "orphan_positive_claim_blocks_admission",
    "peer_rank_commit_during_candidate_route_wait_rejects_atomically",
    "registration_heartbeat_terminal_lock_order_and_replay",
    "replacement_preserves_original_node_charge",
    "same_worker_partial_terminal_retains_slot",
    "uncertain_custody_survives_heartbeat_upsert_prune",
})


def audit_python_results(directory: Path, shard: int = 1) -> None:
    schema = (directory / "postgres-integration.log").read_text(encoding="utf-8").splitlines()
    if shard != 1:
        if not schema or schema[-1] != "POSTGRES FIXTURE READY: canonical schema verified":
            raise ValueError("isolated PostgreSQL schema initialization missing")
        if (directory / "worker-admission-postgres.log").exists():
            raise ValueError("unexpected duplicate admission results")
        return
    if not schema or not schema[-1].startswith("POSTGRES INTEGRATION PASS:"):
        raise ValueError("canonical PostgreSQL integration result missing")
    admission = (directory / "worker-admission-postgres.log").read_text(encoding="utf-8").splitlines()
    passed = [line.removeprefix("PASS PostgreSQL ") for line in admission if line.startswith("PASS PostgreSQL ")]
    if set(passed) != ADMISSION_CASES or len(passed) != len(ADMISSION_CASES) or json.loads(admission[-1]) != {
        "suite": "worker_admission_postgres", "passed": len(ADMISSION_CASES), "failed": 0, "skipped": 0, "cases": passed,
    }:
        raise ValueError("incomplete Python PostgreSQL admission evidence")


def ci_identity() -> list[str]:
    head = os.environ["BOREALIS_CI_HEAD"]
    checkout = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=ROOT, text=True).strip()
    if checkout != os.environ["GITHUB_SHA"] or not re.fullmatch(r"[0-9a-f]{40}", head):
        raise ValueError("unexpected CI checkout or head")
    return [os.environ["GITHUB_RUN_ID"], head, checkout]


def shard_receipt(identity: list[str], shard: int, tests: list[str]) -> str:
    return json.dumps([*identity, shard, sorted(tests)], separators=(",", ":"))


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--run-pattern", action="store_true")
    parser.add_argument("--results", type=Path)
    parser.add_argument("--shard", type=int, choices=range(1, SHARD_COUNT + 1))
    parser.add_argument("--ci-receipt", action="store_true")
    args = parser.parse_args()
    try:
        shards = required_shards()
        tests = sorted(test for shard in shards for test in shard)
        validate_inventory(tests + protected_processes(), source_tests())
        if args.shard:
            tests = shards[args.shard - 1]
        if args.results:
            audit_results(tests, args.results)
            audit_python_results(args.results.parent, args.shard or 1)
        if args.ci_receipt:
            if not args.shard or not args.results:
                raise ValueError("CI receipt requires audited shard results")
            receipt = shard_receipt(ci_identity(), args.shard, tests)
            with open(os.environ["GITHUB_OUTPUT"], "a", encoding="utf-8") as output:
                print(f"shard_{args.shard}={receipt}", file=output)
        if args.run_pattern:
            print("^(" + "|".join(tests) + ")$")
        else:
            print(f"POSTGRES INVENTORY PASS: {len(tests)} required tests" + (" executed without skips" if args.results else ""))
    except (KeyError, OSError, ValueError, subprocess.CalledProcessError) as exc:
        detail = exc.stderr if isinstance(exc, subprocess.CalledProcessError) else str(exc)
        print(f"POSTGRES INVENTORY FAIL: {detail}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
