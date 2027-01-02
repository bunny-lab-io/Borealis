import os
import base64
import hashlib
import json
import pathlib
import pty
import runpy
import socket
import subprocess
import tempfile
import unittest
from unittest import mock


REPO_ROOT = pathlib.Path(__file__).resolve().parents[2]


class EngineClusterRecoveryTests(unittest.TestCase):
    def test_conversion_retries_only_unavailable_volume_read(self):
        seed = runpy.run_path(str(REPO_ROOT / "Data/Engine/K3s/cluster/seed-recovery-artifact.py"))
        reference = seed["seed_reference"]
        uid = "9438bf4d-970d-419b-9528-c4ba893cb900"
        pv = "pvc-" + uid
        ok = subprocess.CompletedProcess([], 0, stdout=uid)
        responses = [subprocess.CompletedProcess([], 0, stdout=f"{uid} {pv}"), ok,
                     subprocess.TimeoutExpired([], 6),
                     subprocess.CalledProcessError(1, [], stderr="connection refused PRIVATE"),
                     subprocess.CalledProcessError(1, [], stderr="ServiceUnavailable PRIVATE"),
                     subprocess.CalledProcessError(1, [], stderr="context deadline exceeded"),
                     ok, ok]
        with mock.patch("subprocess.run", side_effect=responses) as read, mock.patch("time.sleep") as wait, \
                mock.patch("sys.stderr") as log, mock.patch.dict(reference.__globals__, {"seed_marker": mock.Mock(return_value={})}):
            self.assertEqual(reference(None)["pv_uid"], uid)
            reference.__globals__["seed_marker"].assert_called_once()
        self.assertEqual([call.args[0][call.args[0].index("get") + 1] for call in read.call_args_list],
                         ["pvc/borealis-agent-artifacts", "namespace/borealis"] + ["pv/" + pv] * 5
                         + ["volumes.longhorn.io/" + pv])
        self.assertEqual(wait.call_args_list, [mock.call(d) for d in seed["READ_BACKOFF"]])
        self.assertNotIn("PRIVATE", str(log.mock_calls))

    def test_conversion_seed_read_stops_at_safety_boundaries(self):
        seed = runpy.run_path(str(REPO_ROOT / "Data/Engine/K3s/cluster/seed-recovery-artifact.py"))
        for message, attempts in (("i/o timeout", 5), ("Forbidden", 1), ("Unauthorized", 1),
                                  ("NotFound", 1), ("x509: connection refused", 1), ("unknown", 1), ("", 1)):
            with self.subTest(message=message), mock.patch("time.sleep") as wait, mock.patch("sys.stderr") as log, \
                    mock.patch("subprocess.run") as read:
                if message:
                    read.side_effect = subprocess.CalledProcessError(1, [], stderr=message + " PRIVATE")
                else:
                    read.return_value = subprocess.CompletedProcess([], 0, stdout="")
                with self.assertRaisesRegex(seed["SeedError"], "original pv identity") as err:
                    seed["metadata"]("", "pv/volume", ["{.metadata.uid}"])
                self.assertEqual(read.call_count, attempts)
                self.assertEqual(wait.call_count, attempts - 1)
                self.assertNotIn("PRIVATE", str(err.exception) + str(log.mock_calls))

    def test_conversion_seeds_original_publisher_manifest_once(self):
        cluster = REPO_ROOT / "Data/Engine/K3s/cluster"
        module = runpy.run_path(str(cluster / "seed-recovery-artifact.py"))
        seed = module["seed_marker"]
        with tempfile.TemporaryDirectory() as directory:
            root = pathlib.Path(directory)
            api = root / "Engine/Services/api-backend"
            cache = api / "cache/AgentUpdates"
            dist = root / "dist"
            for target in ("windows-amd64/Agent.exe", "linux-amd64/Agent"):
                path = dist / target
                path.parent.mkdir(parents=True)
                path.write_bytes(b"artifact fixture")
            result = self.run_engine_library(
                'RUNTIME_ROOT="$TEST_ROOT/Engine"\n'
                'AGENT_UPDATE_CACHE_ROOT="$RUNTIME_ROOT/Services/api-backend/cache/AgentUpdates"\n'
                'package_engine_agent_install_cache "$TEST_BUILD_ID" "$TEST_ROOT/dist"',
                extra_env={"TEST_ROOT": directory, "TEST_BUILD_ID": "a" * 64},
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            config = api / "config/agent_artifact.json"
            publisher = json.loads(config.read_text())
            artifact_id = publisher["artifact"]["artifact_id"]
            sibling = cache / (artifact_id + ".json")
            marker = {"artifact_id": artifact_id, "artifact_sha256": publisher["artifact"]["artifact_sha256"]}
            original = (json.dumps(marker, sort_keys=True, separators=(",", ":")) + "\n").encode()
            reference = seed(api)
            self.assertEqual(reference, {"artifact_id": artifact_id, "manifest_size": len(original),
                                         "manifest_sha256": hashlib.sha256(original).hexdigest()})
            self.assertEqual(seed(api), reference)

            # Run the seed Pod's real shell command against disposable directories.
            # Keep the export's default 077 umask to exercise a squashed writer.
            target = root / "volume"
            target.mkdir()
            workflow = (cluster / "cluster-node-workflow.sh").read_text()
            command = workflow[workflow.index("          find /source -type d"):].split("      resources:", 1)[0]
            command = command.replace(r"\$", "$").replace("/source", str(cache)).replace("/target", str(target))
            def copy_seed():
                return subprocess.run(["sh", "-eu", "-c", "umask 077\n" + command], capture_output=True, text=True)
            self.assertEqual(copy_seed().returncode, 0)
            fixed = target / "recovery-artifact.json"
            self.assertEqual(fixed.read_bytes(), original)
            self.assertEqual(fixed.stat().st_mode & 0o777, 0o444)
            self.assertEqual((target / sibling.name).stat().st_mode & 0o777, 0o600)
            self.assertEqual(copy_seed().returncode, 0)

            # Ordinary publication can rewrite an artifact with the same ID.
            publisher["artifact"]["artifact_sha256"] = "b" * 64
            config.write_text(json.dumps(publisher))
            with self.assertRaises(module["SeedError"]):
                seed(api)
            sibling.write_text(json.dumps(publisher["artifact"], indent=2, sort_keys=True) + "\n")
            with self.assertRaises(module["SeedError"]):
                seed(api)
            self.assertEqual((cache / "recovery-artifact.json").read_bytes(), original)
            self.assertEqual(fixed.read_bytes(), original)

    def run_engine_library(self, script: str, *, extra_env=None):
        env = os.environ.copy()
        env.update(
            {
                "BOREALIS_ENGINE_LIBRARY_MODE": "1",
                "BOREALIS_TEST_REPO_ROOT": str(REPO_ROOT),
            }
        )
        if extra_env:
            env.update(extra_env)
        return subprocess.run(
            ["bash", "-c", f'source "$BOREALIS_TEST_REPO_ROOT/Engine.sh"\n{script}'],
            cwd=REPO_ROOT,
            env=env,
            capture_output=True,
            text=True,
            check=False,
        )

    def test_incomplete_installation_is_not_fresh_even_when_cr_is_absent(self):
        # The database can record initialization before the CR exists. Only
        # affirmative absence can permit the fresh-install branch.
        script = r"""
K3S_KUBECONFIG="$FIXTURE/config"
echo fixture > "$K3S_KUBECONFIG"
k3s_cluster_installed() { return 0; }
k3s_kubectl() {
  case "$*" in
    *"get crd"*) echo "crd/borealisclusters.borealis.io" ;;
    *"get borealiscluster/"*)
      case "$MODE" in
        denied) echo Forbidden >&2; return 1 ;;
        absent|no_sql) [[ "$*" == *--ignore-not-found* ]] ;;
        two|one) case "$*" in
          *"activeSize"*) if [[ "$MODE" == one ]]; then echo 1; else echo 2; fi ;;
          *) echo borealiscluster/borealis ;;
        esac ;;
      esac ;;
    *"exec postgres-db-0"*) [[ "$MODE" != no_sql ]] || return 1; echo t ;;
    *) echo unexpected >> "$FIXTURE/writes"; return 1 ;;
  esac
}
rc=0
cluster_hmr_membership_status || rc=$?
echo "membership=$rc"
if count=$(generic_k3s_workload_replicas); then echo "generic=$count"; else echo "generic=held"; fi
"""
        for mode, expected in (("denied", 2), ("absent", 0), ("no_sql", 2), ("two", 0), ("one", 0)):
            with self.subTest(mode=mode), tempfile.TemporaryDirectory() as directory:
                result = self.run_engine_library(script, extra_env={"FIXTURE": directory, "MODE": mode})
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn(f"membership={expected}", result.stdout)
                # Report the legacy fallback without codifying it as safe.
                print(f"Replica observation {mode}: {result.stdout.strip().splitlines()}")
                if mode == "one":
                    self.assertIn("generic=0", result.stdout)
                self.assertFalse((pathlib.Path(directory) / "writes").exists())

    def test_controller_reapply_after_handoff_never_reasserts_bootstrap_replicas(self):
        # Model actual field writes including a lost acknowledgement. The
        # historical conflict is the negative control, not the expected result.
        script = r"""
DEPLOY_DIR="$FIXTURE"
BUILD_LOG="$FIXTURE/build.log"
service_image_tag_or_previous() { echo "borealis-engine/$1:sha-0123456789ab"; }
ensure_cluster_wireguard_routes() { echo route >> "$FIXTURE/effects"; }
k3s_kubectl() {
  case "$*" in
    *"get borealiscluster/borealis"*)
      case "$PHASE" in
        seed|missing) return 0 ;;
        denied) return 1 ;;
        *) echo "borealis:1:" ;;
      esac ;;
    *"get deployment "*) echo "controller-node-01 1" ;;
    *"cluster-controller."*".yaml")
      [[ "$*" == *"--field-manager=borealis-engine"* && "$*" != *"--force-conflicts"* ]] || return 1
      count=$(awk '/^  replicas:/ {print $2}' "${!#}")
      echo "$PHASE replicas=$count" >> "$FIXTURE/effects"
      if [[ "$PHASE" != seed && "$count" != 0 ]]; then
        echo "conflict with kubectl-patch on spec.replicas" >&2
        return 1
      fi
      [[ "$PHASE" != lost ]] ;;
    *"apply "*|*"rollout status "*) ;;
    *) return 1 ;;
  esac
}
if [[ "$PHASE" == seed ]]; then
  ensure_cluster_controller_baseline
else
  ensure_cluster_controller_baseline after-handoff
fi
"""
        with tempfile.TemporaryDirectory() as directory:
            for phase in ("seed", "lost", "denied", "missing", "retry", "repeat"):
                result = self.run_engine_library(script, extra_env={"FIXTURE": directory, "PHASE": phase})
                self.assertEqual(result.returncode == 0, phase in ("seed", "retry", "repeat"),
                                 (phase, result.stderr))
                if phase == "lost":
                    self.assertIn("Controller baseline apply failed", result.stderr)
            self.assertEqual((pathlib.Path(directory) / "effects").read_text().splitlines(),
                             ["seed replicas=2", "lost replicas=0", "retry replicas=0", "route",
                              "repeat replicas=0", "route"])

    def test_controller_baseline_respects_conversion_scale_ownership(self):
        # The initializer's guarded patch owns replicas=0. Applying the
        # standalone count fails before a later scale command can run.
        script = r"""
DEPLOY_DIR="$FIXTURE"
BUILD_LOG="$DEPLOY_DIR/build.log"
service_image_tag_or_previous() { echo "borealis-engine/$1:sha-0123456789ab"; }
cluster_mode_enabled() { echo redundant >>"$FIXTURE/calls"; return 1; }
k3s_kubectl() {
  echo "$*" >>"$FIXTURE/calls"
  case "$*" in
    *"get borealiscluster/borealis"*clusterVIP*)
      if [[ "$MODE" == lost_vip ]]; then return 1; fi
      echo "192.0.2.31" ;;
    *"wireguard-route-daemon."*".yaml") cp "${!#}" "$FIXTURE/route" ;;
    *"rollout status daemonset/borealis-wireguard-routes"*) [[ "$MODE" != rollout_failed ]] ;;
    *"get borealiscluster/borealis"*)
      case "$MODE" in
        unavailable) return 1 ;;
        absent|standalone) ;;
        invalid) echo "borealis:2:" ;;
        deleting) echo "borealis:1:pending" ;;
        three) echo "borealis:3:" ;;
        *) echo "borealis:1:" ;;
      esac ;;
    *"get deployment "*)
      case "$MODE" in
        unready) echo "node-01 0" ;;
        retiring) echo "node-01 1 pending" ;;
        missing) echo "node-01  2026-12-29T00:00:00Z" ;;
        unreadable) return 1 ;;
        *) echo "node-01 1" ;;
      esac ;;
    *"cluster-controller."*".yaml")
      cp "${!#}" "$FIXTURE/manifest"
      if [[ "$MODE" == conflict || "$MODE" != standalone && "$(grep '^  replicas:' "${!#}")" != '  replicas: 0' ]]; then
        echo 'conflict with "kubectl-patch" using apps/v1: .spec.replicas' >&2
        return 1
      fi ;;
    *" apply "*|apply*|*"rollout status "*) ;;
    *) return 3 ;;
  esac
}
ensure_cluster_controller_baseline "$ENTRY"
"""
        for mode in ("standalone", "converted", "three", "absent", "invalid",
                     "deleting", "unavailable", "unready", "retiring", "missing", "unreadable", "conflict",
                     "lost_vip", "rollout_failed"):
            with self.subTest(mode=mode), tempfile.TemporaryDirectory() as directory:
                root = pathlib.Path(directory)
                entry = "" if mode in ("standalone", "three") else "after-handoff"
                result = self.run_engine_library(script, extra_env={
                    "FIXTURE": directory, "MODE": mode, "ENTRY": entry,
                })
                calls = (root / "calls").read_text()
                self.assertNotIn("--force-conflicts", calls)
                self.assertNotIn("redundant", calls)
                if mode == "conflict":
                    self.assertIn("Controller baseline apply failed", result.stderr)
                route = root / "route"
                self.assertEqual(route.exists(), mode in ("converted", "three", "rollout_failed"))
                if route.exists():
                    self.assertIn("wireguard-tunnel:sha-0123456789ab", route.read_text())
                    self.assertIn('value: "192.0.2.31"', route.read_text())
                    self.assertIn("rollout status daemonset/borealis-wireguard-routes", calls)
                manifest = root / "manifest"
                if mode not in ("standalone", "converted", "three"):
                    self.assertNotEqual(result.returncode, 0)
                    self.assertEqual(manifest.exists(), mode in ("conflict", "lost_vip", "rollout_failed"))
                    continue
                self.assertEqual(result.returncode, 0, result.stderr + (root / "build.log").read_text())
                rendered = manifest.read_text()
                expected = (REPO_ROOT / "Data/Engine/K3s/cluster/controller.yaml").read_text()
                expected = expected.replace("api-backend:sha-000000000000", "api-backend:sha-0123456789ab")
                if mode != "standalone":
                    expected = expected.replace("  replicas: 2", "  replicas: 0")
                    self.assertIn("worker-shell.yaml", calls)
                self.assertEqual(rendered, expected)
                self.assertNotIn("scale deployment/", calls)
                self.assertEqual("rollout status deployment/borealis-cluster-controller" in calls, mode == "standalone")

    def test_conversion_selects_images_from_the_installed_channel(self):
        # Exercise the production selector without creating tags, pulling media
        # or relying on the release history of the test runner's checkout.
        script = r"""
git() {
    [[ "$*" == *" tag --points-at $REVISION" ]] || return 2
    printf '%s\n' "$FIXTURE_TAGS"
}
die() { printf '%s\n' "$*" >&2; exit 1; }
cluster_image_release "$REVISION" "$BASELINE"
"""
        rev = "a" * 40
        rc = "2026.01.1-rc.1"
        stable = "2026.01.1"
        for baseline, tags, expected in (
                ("dev-" + rev[:12], "", ""),
                ("dev-" + "b" * 64, rc, ""),
                ("", "unrelated", ""),
                ("", "unrelated\n" + rc, rc),
                (rc, stable, rc),
                (stable, "", stable),
                ("", rc + "\n" + stable, None)):
            with self.subTest(baseline=baseline, tags=tags):
                result = self.run_engine_library(script, extra_env={
                    "REVISION": rev, "BASELINE": baseline, "FIXTURE_TAGS": tags})
                if expected is None:
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("Multiple published release tags", result.stderr)
                else:
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(result.stdout.strip(), expected)

    def test_initial_cluster_peer_prompt(self):
        for answer, expected in (
            ("192.168.3.18,192.168.3.19,192.168.3.20", "192.168.3.18/32,192.168.3.19/32,192.168.3.20/32"),
            ("192.168.3.0/24", "192.168.3.0/24"),
            ("192.168.3.16/30, 192.168.3.20", "192.168.3.16/30,192.168.3.20/32"),
            ("", ""), ("192.168.3.18/24,192.168.3.19,192.168.3.20", None),
            ("192.168.3.18,192.168.3.18,192.168.3.20", None),
            ("192.168.3.18,192.168.3.19,8.8.8.8", None),
        ):
            with self.subTest(answer=answer), tempfile.TemporaryDirectory() as directory:
                master, slave = pty.openpty()
                try:
                    os.write(master, (answer + "\n").encode())
                    result = subprocess.run(
                        ["bash", "-c", '''source ./Engine.sh
unset BOREALIS_K3S_PEER_CIDRS
K3S_PEER_CIDRS=""
RUNTIME_ENV="$1/runtime.env"
load_profile_tuning() { PROFILE_RANK=2; }
prompt_initial_cluster_peers prod
printf 'peers=%s\n' "$K3S_PEER_CIDRS"''', "bash", directory],
                        env={**os.environ, "BOREALIS_ENGINE_LIBRARY_MODE": "1"}, cwd=REPO_ROOT,
                        stdin=slave, capture_output=True, text=True, timeout=10)
                finally:
                    os.close(master)
                    os.close(slave)
                if expected is None:
                    self.assertNotEqual(result.returncode, 0)
                else:
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertIn("peers=" + expected, result.stdout.splitlines())

    def test_standalone_deploy_probe_before_api_and_url(self):
        engine = (REPO_ROOT / "Engine.sh").read_text().split("deploy_engine() {", 1)[1].split("\n}", 1)[0]
        order = ["ensure_k3s_cluster_baseline", "ensure_standalone_probe_conformance",
                 'ensure_k3s_api_backend_bridge "${mode}"', "log_webui_url"]
        self.assertEqual(sorted(order, key=engine.index), order)
        with tempfile.TemporaryDirectory() as directory:
            setup = r'''
K3S_PROBE_CONFORMANCE_FILE="$TEMP_DIR/probe.json"
BUILD_LOG="$TEMP_DIR/build.log"
K3S_PEER_CIDRS="$PEERS"
k3s() { echo 'k3s version v1.36.3+k3s1'; }
run_privileged() {
  [[ "$*" == "env BOREALIS_K3S_PROBE_CONFORMANCE_FILE=$K3S_PROBE_CONFORMANCE_FILE bash $K3S_CLUSTER_ASSET_DIR/run-probe-conformance.sh" ]] || return 81
  echo trial >> "$TEMP_DIR/calls"
  if [[ "$OUTCOME" == missing ]]; then return 0; fi
  [[ "$OUTCOME" == pass ]] || return 1
  echo '{"id":"pod-restart-policy-liveness-delay-guard-v1","status":"passed","k3s_version":"v1.36.3+k3s1","trials":10}' > "$K3S_PROBE_CONFORMANCE_FILE"
}
ensure_standalone_probe_conformance
'''
            opts = {"TEMP_DIR": directory, "PEERS": "", "OUTCOME": "pass"}
            def run():
                return self.run_engine_library(setup, extra_env=opts)
            self.assertEqual(run().returncode, 0)
            calls = pathlib.Path(directory, "calls")
            self.assertEqual(calls.read_text().splitlines(), ["trial"])
            self.assertEqual(run().returncode, 0)
            self.assertEqual(calls.read_text().splitlines(), ["trial"])
            record = pathlib.Path(directory, "probe.json")
            record.write_text(record.read_text().replace("v1.36.3", "v1.36.2"))
            opts["OUTCOME"] = "fail"
            result = run()
            self.assertEqual(result.returncode, 0)
            self.assertIn("Cluster conversion is blocked", result.stderr)
            opts["PEERS"] = "192.168.3.18/32,192.168.3.19/32,192.168.3.20/32"
            self.assertNotEqual(run().returncode, 0)
            opts["OUTCOME"] = "missing"
            self.assertNotEqual(run().returncode, 0)
            self.assertEqual(calls.read_text().splitlines(), ["trial"] * 4)

    def test_joining_host_prerequisites_exit_before_engine_setup(self):
        result = self.run_engine_library(
            '''
ensure_git_dependency() { echo verified-git; }
run_privileged() { [[ "$*" == "systemctl daemon-reload" ]] || exit 79; echo reloaded-systemd; }
ensure_gum_bootstrap() { exit 77; }
sync_and_reexec_if_needed() { exit 78; }
main --joining-host-prerequisites
'''
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.splitlines()[-2:], ["verified-git", "reloaded-systemd"])

    def test_runtime_secret_publishes_sizing_without_pinning_standalone_installer(self):
        with tempfile.TemporaryDirectory() as directory:
            result = self.run_engine_library(r'''
RUNTIME_ENV="$TEST_DIRECTORY/runtime.env"
COMPOSE_ENV="$TEST_DIRECTORY/compose.env"
for inputs in "16 44690" "24 65536 2 32768"; do
  load_profile_tuning $inputs
  printf 'PRESERVED=yes\n' > "$RUNTIME_ENV"
  write_profile_environments
  printf 'local=%s/%s\n' "$(read_env_value BOREALIS_CLUSTER_SIZING_RANK)" "$(read_env_value BOREALIS_CLUSTER_SIZING_MEMORY_MIB)"
  borealis_runtime_env_secret_data "$RUNTIME_ENV"
done
''', extra_env={"TEST_DIRECTORY":directory})
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual([s for s in result.stdout.splitlines() if s.startswith("local=")],
                         ["local=/", "local=2/32768"])
        for key, value in (("PRESERVED", "yes"), ("BOREALIS_CLUSTER_SIZING_RANK", "2"),
                           ("BOREALIS_CLUSTER_SIZING_MEMORY_MIB", "32768")):
            encoded = base64.b64encode(value.encode()).decode()
            self.assertEqual(result.stdout.count(f'  {key}: "{encoded}"\n'), 2)

    def test_cluster_sizing_preserves_source_tuning_on_larger_target(self):
        def tuning(cpu, memory, rank="", reference=""):
            result = self.run_engine_library(
                r'''load_profile_tuning "$TEST_CPU" "$TEST_MEMORY" "$TEST_RANK" "$TEST_REFERENCE"
for key in PROFILE_RANK PROFILE_NAME PROFILE_DB_POOL_SIZE PROFILE_SITE_WORKER_CONCURRENCY PROFILE_POSTGRES_SHARED_BUFFERS PROFILE_POSTGRES_EFFECTIVE_CACHE_SIZE PROFILE_POSTGRES_DB_MEMORY_LIMIT PROFILE_API_BACKEND_MEMORY_LIMIT PROFILE_SITE_WORKER_MEMORY_LIMIT PROFILE_CPU_RANK PROFILE_MEMORY_RANK PROFILE_HOST_VCPU PROFILE_HOST_MEMORY_MIB PROFILE_CLUSTER_SIZING_RANK PROFILE_CLUSTER_SIZING_MEMORY_MIB; do
  printf '%s=%s\n' "$key" "${!key}"
done
''', extra_env={"TEST_CPU":str(cpu), "TEST_MEMORY":str(memory), "TEST_RANK":rank, "TEST_REFERENCE":reference})
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            return dict(line.split("=", 1) for line in result.stdout.splitlines())

        for rank, cpu, memory in (("0", 16, 15989), ("1", 8, 24576), ("1", 16, 44689), ("2", 16, 44690), ("2", 24, 98304)):
            with self.subTest(rank=rank):
                source = tuning(cpu, memory)
                reference = "32768" if rank == "2" else str(memory)
                target = tuning(32, 131072, rank, reference)
                self.assertEqual(source["PROFILE_RANK"], rank)
                for key in source:
                    if key.startswith("PROFILE_HOST_") or key in ("PROFILE_CPU_RANK", "PROFILE_MEMORY_RANK", "PROFILE_CLUSTER_SIZING_RANK", "PROFILE_CLUSTER_SIZING_MEMORY_MIB"):
                        continue
                    self.assertEqual(target[key], source[key], key)
                self.assertEqual(target["PROFILE_HOST_VCPU"], "32")
                self.assertEqual(target["PROFILE_HOST_MEMORY_MIB"], "131072")
                self.assertEqual(target["PROFILE_CLUSTER_SIZING_RANK"], rank)
                self.assertEqual(target["PROFILE_CLUSTER_SIZING_MEMORY_MIB"], reference)
        # A CPU-limited source can have far more RAM than its profile needs.
        # A smaller target can retain exact capped tuning if capacity fits.
        target = tuning(8, 32768, "0", "131072")
        self.assertEqual(target["PROFILE_POSTGRES_DB_MEMORY_LIMIT"], "4608m")

    def test_cluster_sizing_rejects_partial_invalid_or_insufficient_contract(self):
        cases = (
            (16, 32768, "0", ""), (16, 32768, "", "15989"),
            (16, 32768, "4", "15989"), (16, 32768, "00", "15989"),
            (16, 32768, "0", "015989"), (16, 32768, "0", "-1"),
            (16, 32768, "0", "1000000000"), (16, 32768, "0", "1+2"),
            (16, 32768, "2", "15989"), (8, 32768, "2", "32768"),
            (16, 16384, "2", "32768"), (1, 1024, "0", "15989"),
            (0, 32768, "0", "15989"), (16, 0, "0", "15989"),
        )
        for cpu, memory, rank, reference in cases:
            with self.subTest(cpu=cpu, memory=memory, rank=rank, reference=reference):
                result = self.run_engine_library(
                    'load_profile_tuning "$TEST_CPU" "$TEST_MEMORY" "$TEST_RANK" "$TEST_REFERENCE"\nprintf "UNSAFE SUCCESS\\n"',
                    extra_env={"TEST_CPU":str(cpu), "TEST_MEMORY":str(memory), "TEST_RANK":rank, "TEST_REFERENCE":reference})
                self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertNotIn("UNSAFE SUCCESS", result.stdout)

    def test_cluster_sizing_contract_survives_hydration_and_redeploy(self):
        for mode in ("standalone", "legacy cluster", "retained", "prejoin", "partial", "missing source", "changed host"):
            with self.subTest(mode=mode), tempfile.TemporaryDirectory() as temp_dir:
                env_file = pathlib.Path(temp_dir) / "compose.env"
                lines = []
                if mode in ("legacy cluster", "retained", "changed host"):
                    lines += ["BOREALIS_DEPLOYMENT_PROFILE_RANK=0", "BOREALIS_DEPLOYMENT_HOST_MEMORY_MIB=15989"]
                if mode in ("retained", "prejoin", "changed host", "partial"):
                    lines += ["BOREALIS_CLUSTER_SIZING_RANK=0"]
                    if mode != "partial":
                        lines += ["BOREALIS_CLUSTER_SIZING_MEMORY_MIB=15989"]
                if mode == "changed host":
                    lines[0:2] = ["BOREALIS_DEPLOYMENT_PROFILE_RANK=2", "BOREALIS_DEPLOYMENT_HOST_MEMORY_MIB=32768"]
                env_file.write_text("\n".join(lines) + "\n")
                result = self.run_engine_library(r'''
COMPOSE_ENV="$TEST_ENV_FILE"
cluster_mode_enabled() { [[ "$TEST_MODE" != standalone && "$TEST_MODE" != prejoin ]]; }
detect_host_vcpu() { printf '16\n'; }
detect_host_memory_mib() { printf '32768\n'; }
# Ambient process variables must not override controller-hydrated file.
BOREALIS_CLUSTER_SIZING_RANK=3
BOREALIS_CLUSTER_SIZING_MEMORY_MIB=131072
load_deployment_profile_tuning
printf '%s:%s:%s:%s\n' "$PROFILE_RANK" "$PROFILE_CLUSTER_SIZING_RANK" "$PROFILE_CLUSTER_SIZING_MEMORY_MIB" "$PROFILE_HOST_MEMORY_MIB"
''', extra_env={"TEST_ENV_FILE":str(env_file), "TEST_MODE":mode})
                if mode in ("partial", "missing source"):
                    self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                else:
                    self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                    expected = "1:::32768" if mode == "standalone" else "0:0:15989:32768"
                    self.assertEqual(result.stdout.strip(), expected)

    def test_join_preparation_provisions_identity_and_build_dependencies(self):
        for case in ("fresh", "existing", "joined_group", "missing_python", "uid_collision", "package_failure", "docker_unreachable"):
            with self.subTest(case=case), tempfile.TemporaryDirectory() as temp_dir:
                root = pathlib.Path(temp_dir)
                for name in ("passwd", "group", "calls"):
                    (root / name).touch()
                if case != "missing_python":
                    (root / "python3").touch()
                if case in ("existing", "joined_group"):
                    (root / "group").write_text("borealis-engine:x:64646:\n")
                if case == "existing":
                    (root / "passwd").write_text("borealis-engine:x:64646:64646::/nonexistent:/usr/sbin/nologin\n")
                    (root / "docker").touch()
                if case == "uid_collision":
                    (root / "passwd").write_text("foreign-user:x:64646:1000::/home/foreign:/bin/bash\n")
                result = self.run_engine_library(
                    r'''
ENGINE_RUNTIME_USER=borealis-engine
ENGINE_RUNTIME_GROUP=borealis-engine
ENGINE_RUNTIME_UID=64646
ENGINE_RUNTIME_GID=64646
K3S_PEER_CIDRS=192.168.50.0/24
getent() {
  local db="$1" name="${2:-}"
  awk -F: -v name="$name" 'name == "" || $1 == name' "$BOREALIS_TEST_STATE/$db"
}
groupadd() { printf '%s\n' '--key'; }
useradd() { printf '%s\n' '--key'; }
run_privileged() {
  printf '%s\n' "$*" >>"$BOREALIS_TEST_STATE/calls"
  case "$1" in
    groupadd) printf 'borealis-engine:x:64646:\n' >>"$BOREALIS_TEST_STATE/group" ;;
    useradd) printf 'borealis-engine:x:64646:64646::/nonexistent:/usr/sbin/nologin\n' >>"$BOREALIS_TEST_STATE/passwd" ;;
    systemctl) return 0 ;;
    *) return 91 ;;
  esac
}
command_exists() {
  case "$1" in
    systemctl) return 0 ;;
    python3) [[ -e "$BOREALIS_TEST_STATE/python3" ]] ;;
    docker) [[ -e "$BOREALIS_TEST_STATE/docker" ]] ;;
    *) return 92 ;;
  esac
}
detect_distro() { DISTRO_ID=ubuntu; }
install_engine_apt_dependencies() {
  printf 'INSTALL PACKAGES\n' >>"$BOREALIS_TEST_STATE/calls"
  [[ "$BOREALIS_TEST_CASE" != package_failure ]] || return 73
  : >"$BOREALIS_TEST_STATE/docker"
  : >"$BOREALIS_TEST_STATE/python3"
}
python3() {
  [[ -e "$BOREALIS_TEST_STATE/python3" ]] || return 127
  command python3 "$@"
}
docker() {
  [[ "$1" == info && -e "$BOREALIS_TEST_STATE/docker" && "$BOREALIS_TEST_CASE" != docker_unreachable ]]
}
systemctl() { return 1; }
ensure_k3s_install_dependencies() { printf 'K3S PREREQUISITES\n'; }
ensure_longhorn_node_dependencies() { printf 'STORAGE PREREQUISITES\n'; }
ensure_cluster_node_host_dependencies
printf 'HOST READY\n'
''',
                    extra_env={"BOREALIS_TEST_STATE": str(root), "BOREALIS_TEST_CASE": case},
                )
                calls = (root / "calls").read_text()
                if case in ("fresh", "existing", "joined_group", "missing_python"):
                    self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                    self.assertIn("HOST READY", result.stdout)
                    self.assertIn("borealis-engine:x:64646:64646:", (root / "passwd").read_text())
                    if case == "existing":
                        self.assertNotIn("useradd", calls)
                        self.assertNotIn("groupadd", calls)
                        self.assertNotIn("INSTALL PACKAGES", calls)
                    else:
                        self.assertIn("--no-create-home", calls)
                        self.assertIn("INSTALL PACKAGES", calls)
                        if case == "joined_group":
                            self.assertNotIn("groupadd", calls)
                else:
                    self.assertNotEqual(result.returncode, 0)
                    self.assertNotIn("HOST READY", result.stdout)
                    self.assertNotIn("K3S PREREQUISITES", result.stdout)
                    self.assertNotIn("STORAGE PREREQUISITES", result.stdout)
                    if case == "uid_collision":
                        self.assertIn("already belongs to foreign-user", result.stderr)
                        self.assertNotIn("useradd", calls)
                        self.assertNotIn("INSTALL PACKAGES", calls)
                    elif case == "package_failure":
                        self.assertEqual(result.returncode, 73)
                    else:
                        self.assertIn("Docker daemon unreachable", result.stderr)

    def test_cluster_runtime_hydration_precedes_fresh_preparation(self):
        for case in ("fresh", "stale", "invalid_key", "multiline", "missing_peer", "missing_hostname", "prepare_failure", "missing_hostname_existing", "prepare_failure_existing", "render_failure_existing"):
            with self.subTest(case=case), tempfile.TemporaryDirectory() as temp_dir:
                root = pathlib.Path(temp_dir)
                temporary = root / "temporary"
                temporary.mkdir()
                # Synthetic input only; emulate Kubernetes' JSON response stream.
                literal_value = "test-only-$(touch SHOULD_NOT_EXIST)-`false`-$literal=tail"
                values = {
                    "BOREALIS_ENGINE_NETWORK_MODE": "public",
                    "BOREALIS_K3S_PEER_CIDRS": "192.168.50.0/24",
                    "BOREALIS_PUBLIC_HOSTNAME": "cluster.example.test",
                    "BOREALIS_DATABASE_URL": "postgresql://borealis@borealis-postgres-rw.borealis.svc:5432/borealis",
                    "POSTGRES_PASSWORD": literal_value,
                    "BOREALIS_PROJECT_ROOT": "/original-node",
                }
                if case == "invalid_key":
                    values["not-a-valid-key"] = "value"
                elif case == "multiline":
                    values["POSTGRES_PASSWORD"] = "first\nsecond"
                elif case == "missing_peer":
                    del values["BOREALIS_K3S_PEER_CIDRS"]
                elif case.startswith("missing_hostname"):
                    del values["BOREALIS_PUBLIC_HOSTNAME"]
                response_payload = json.dumps({
                    "data": {key: base64.b64encode(value.encode()).decode() for key, value in values.items()}
                })
                compose = root / "compose.env"
                runtime = root / "runtime.env"
                previous = {}
                if case == "stale" or case.endswith("_existing"):
                    compose.write_text("BOREALIS_PUBLIC_HOSTNAME=stale.example.test\nPOSTGRES_PASSWORD=stale\n")
                    runtime.write_text("BOREALIS_PROJECT_ROOT=/previous-node\nBOREALIS_DATABASE_URL=postgresql://borealis@obsolete.example.test/borealis\n")
                    for path, mode in ((compose, 0o640), (runtime, 0o600)):
                        path.chmod(mode)
                        previous[path] = (path.read_bytes(), mode, path.stat().st_uid, path.stat().st_gid)
                result = self.run_engine_library(
                    r'''
COMPOSE_ENV="$BOREALIS_TEST_STATE/compose.env"
RUNTIME_ENV="$BOREALIS_TEST_STATE/runtime.env"
BUILD_LOG="$BOREALIS_TEST_STATE/build.log"
unset BOREALIS_PUBLIC_HOSTNAME BOREALIS_ENGINE_NETWORK_MODE
k3s_kubectl() { printf '%s\n' "$BOREALIS_TEST_RUNTIME_PAYLOAD"; }
run_privileged() { "$@"; }
ensure_engine_runtime_identity() { :; }
ensure_service_tree() { [[ "$BOREALIS_TEST_CASE" != prepare_failure* ]] || return 71; }
seed_webui_runtime_source() { :; }
prune_empty_legacy_runtime_paths() { :; }
load_existing_image_tags() { :; }
resolve_acme_email() { printf 'admin@example.test\n'; }
resolve_traefik_trusted_proxy_ips() { printf '192.168.50.0/24\n'; }
write_compose_env() {
  [[ "$1" == prod && "$2" == cluster.example.test ]] || return 72
  if [[ "$BOREALIS_TEST_CASE" == render_failure_existing ]]; then
    printf 'partial runtime\n' >"$RUNTIME_ENV"
    printf 'partial compose\n' >"$COMPOSE_ENV"
    chmod 0600 "$COMPOSE_ENV"
    return 73
  fi
  local password="$(read_env_value POSTGRES_PASSWORD)"
  local database_url
  database_url="$(runtime_cnpg_database_url || true)"
  database_url="${database_url:-postgresql://borealis@postgres-db.borealis.svc:5432/borealis}"
  printf 'BOREALIS_PROJECT_ROOT=/joining-node\nPOSTGRES_PASSWORD=%s\nBOREALIS_DATABASE_URL=%s\n' "$password" "$database_url" >"$RUNTIME_ENV"
  cp "$RUNTIME_ENV" "$COMPOSE_ENV"
  chmod 0600 "$RUNTIME_ENV" "$COMPOSE_ENV"
}
prepare_cluster_node_runtime
''',
                    extra_env={"BOREALIS_TEST_STATE": str(root), "BOREALIS_TEST_CASE": case, "TMPDIR": str(temporary), "BOREALIS_TEST_RUNTIME_PAYLOAD": response_payload},
                )
                self.assertEqual(list(temporary.iterdir()), [], "temporary Secret leaked")
                self.assertFalse((REPO_ROOT / "SHOULD_NOT_EXIST").exists())
                if case in ("fresh", "stale"):
                    self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                    self.assertIn("BOREALIS_PROJECT_ROOT=/joining-node", compose.read_text())
                    self.assertIn("POSTGRES_PASSWORD=" + literal_value, compose.read_text())
                    self.assertIn("BOREALIS_PROJECT_ROOT=/original-node", runtime.read_text())
                    self.assertIn("BOREALIS_PUBLIC_HOSTNAME=cluster.example.test", runtime.read_text())
                    for path in (compose, runtime):
                        self.assertEqual(path.stat().st_mode & 0o777, 0o600)
                        self.assertIn("BOREALIS_DATABASE_URL=" + values["BOREALIS_DATABASE_URL"], path.read_text())
                else:
                    self.assertNotEqual(result.returncode, 0)
                    for path in (compose, runtime):
                        if path in previous:
                            metadata = path.stat()
                            self.assertEqual((path.read_bytes(), metadata.st_mode & 0o777, metadata.st_uid, metadata.st_gid), previous[path])
                        else:
                            self.assertFalse(path.exists())

    def test_k3s_shutdown_policy_restarts_once_on_install(self):
        script = r"""
        for stage in log_section validate_k3s_baseline_settings ensure_systemctl_for_k3s \
            ensure_k3s_install_dependencies ensure_k3s_api_firewall log_status \
            enable_k3s_conditional_image_imports ensure_k3s_service_running; do
            eval "$stage() { :; }"
        done
        write_k3s_borealis_config() { return 1; }
        write_k3s_registries_config() { return 1; }
        install_k3s_if_missing() { return 1; }
        verify_k3s_kubeconfig() { exit 0; }
        BUILD_LOG=/dev/null
        run_privileged() {
            case "$1" in
                cmp) cmp -s "$3" "$TEST_DROPIN" ;;
                install) install -m 0644 "$5" "$TEST_DROPIN" ;;
                systemctl) echo "$*" >> "$TEST_EVENTS" ;;
                *) exit 1 ;;
            esac
        }
        ensure_k3s_cluster_baseline
        """
        with tempfile.TemporaryDirectory() as directory:
            dropin = pathlib.Path(directory) / "shutdown.conf"
            events = pathlib.Path(directory) / "systemctl"
            for _ in range(2):
                result = self.run_engine_library(script, extra_env={
                    "TEST_DROPIN": str(dropin), "TEST_EVENTS": str(events),
                })
                self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(events.read_text().splitlines(), [
                "systemctl daemon-reload", "systemctl restart k3s.service",
            ])
            policy = REPO_ROOT / "Data/Engine/Containers/api-backend/internal/clusterbootstrap/k3s-graceful-shutdown.conf"
            self.assertEqual(dropin.read_bytes(), policy.read_bytes())

    def test_k3s_conditional_import_cache_preserves_native_state(self):
        with tempfile.TemporaryDirectory() as directory:
            images = pathlib.Path(directory) / "agent" / "images"
            cache = images / ".cache.json"
            def enable():
                return self.run_engine_library(
                    'run_privileged() { "$@"; }\nenable_k3s_conditional_image_imports',
                    extra_env={"BOREALIS_K3S_IMAGE_IMPORT_DIR": str(images)},
                )
            self.assertEqual(enable().returncode, 0)
            self.assertEqual((cache.read_bytes(), cache.stat().st_mode & 0o777), (b"", 0o600))
            cache.write_bytes(b'{"native": "metadata"}')
            before = cache.stat()
            self.assertEqual(enable().returncode, 0)
            self.assertEqual(cache.read_bytes(), b'{"native": "metadata"}')
            self.assertEqual(cache.stat().st_mtime_ns, before.st_mtime_ns)
            archive = images / ("borealis-api-backend-" + "a" * 16 + ".tar")
            operator = images / "operator.tar"
            when = 1_700_000_000_123_456_789
            for file in (archive, operator):
                file.write_bytes(b"original")
                os.utime(file, ns=(when, when))
            for _ in range(2):
                self.assertEqual(enable().returncode, 0)
                self.assertEqual(archive.stat().st_mtime_ns, 1_700_000_001_000_000_000)
                self.assertEqual(archive.read_bytes(), b"original")
                self.assertEqual(operator.stat().st_mtime_ns, when)
            pending = images / (archive.name + ".pending.123")
            pending.write_bytes(b"changed!")
            os.utime(pending, ns=(when, when))
            result = subprocess.run(["python3", "-I", str(REPO_ROOT / "Data/Engine/K3s/k3s_image_import.py"),
                                     "publish", str(images), pending.name, archive.name], check=False)
            self.assertEqual(result.returncode, 0)
            self.assertEqual(pending.stat().st_mtime_ns, 1_700_000_002_000_000_000)
            retained = images / "retained"
            cache.rename(retained)
            cache.symlink_to(retained)
            self.assertNotEqual(enable().returncode, 0)
            self.assertEqual(retained.read_bytes(), b'{"native": "metadata"}')

    def test_engine_redeploy_preserves_newer_installed_k3s(self):
        result = self.run_engine_library(
            r'''
K3S_INSTALL_VERSION="v1.36.3+k3s1"
k3s_cluster_installed() { return 0; }
k3s() { printf 'k3s version v1.36.4+k3s1\n'; }
log_status() { :; }
run_privileged() { printf 'UNEXPECTED INSTALLER\n'; return 99; }
if install_k3s_if_missing; then
    exit 88
else
    result=$?
    [[ "$result" -eq 1 ]] || exit "$result"
fi
k3s --version
'''
        )
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("v1.36.4+k3s1", result.stdout)
        self.assertNotIn("UNEXPECTED INSTALLER", result.stdout)

    def test_longhorn_multipath_guard_fails_closed_for_genuine_map(self):
        result = self.run_engine_library(
            r'''
systemd_unit_file_exists() { return 0; }
run_privileged() { echo active; }
classify_longhorn_multipath_maps() {
  [[ "$1" == "other" ]] && printf '%s\n' 'production-san'
}
ensure_longhorn_multipath_compatibility
'''
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("multipathd manages non-Longhorn map(s): production-san", result.stderr)
        self.assertIn("Configure Longhorn device blacklist", result.stderr)

    def test_longhorn_multipath_guard_disables_only_fixed_units_without_maps(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            state = pathlib.Path(temp_dir) / "disabled"
            calls = pathlib.Path(temp_dir) / "calls"
            build_log = pathlib.Path(temp_dir) / "build.log"
            result = self.run_engine_library(
                r'''
BUILD_LOG="$BOREALIS_TEST_BUILD_LOG"
systemd_unit_file_exists() { return 0; }
classify_longhorn_multipath_maps() { return 0; }
run_privileged() {
  if [[ "$1" == "systemctl" && "$2" == "disable" && "$3" == "--now" ]]; then
    printf '%s\n' "$*" >"$BOREALIS_TEST_CALLS"
    : >"$BOREALIS_TEST_STATE"
    return 0
  fi
  if [[ "$2" == "show" ]]; then
    if [[ ! -e "$BOREALIS_TEST_STATE" ]]; then
      echo active
    elif [[ "$4" == "--property=ActiveState" ]]; then
      echo inactive
    elif [[ "$4" == "--property=UnitFileState" ]]; then
      echo disabled
    fi
    return 0
  fi
  return 70
}
ensure_longhorn_multipath_compatibility
''',
                extra_env={
                    "BOREALIS_TEST_BUILD_LOG": str(build_log),
                    "BOREALIS_TEST_CALLS": str(calls),
                    "BOREALIS_TEST_STATE": str(state),
                },
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(
                calls.read_text(encoding="utf-8").strip(),
                "systemctl disable --now multipathd.service multipathd.socket",
            )

    def test_longhorn_static_multipath_socket_requires_no_activation(self):
        for activity, dependency, success in [
            ("inactive", "", True),
            ("active", "", False),
            ("inactive", "sockets.target", False),
        ]:
            with self.subTest(activity=activity, dependency=dependency), tempfile.TemporaryDirectory() as tmp:
                result = self.run_engine_library(
                    r'''
BUILD_LOG="$TEST_LOG"
systemd_unit_file_exists() { return 0; }
classify_longhorn_multipath_maps() { return 0; }
run_privileged() {
  case "$2/$3/$4" in
    show/multipathd.service/--property=ActiveState) echo inactive ;;
    show/multipathd.service/--property=UnitFileState) echo disabled ;;
    show/multipathd.socket/--property=ActiveState) echo "$TEST_ACTIVITY" ;;
    show/multipathd.socket/--property=UnitFileState) echo static ;;
    show/multipathd.socket/--value) echo "$TEST_DEPENDENCY" ;;
    disable/--now/*) echo 'disable attempted' ;;
    *) exit 91 ;;
  esac
}
ensure_longhorn_multipath_compatibility
''',
                    extra_env={"TEST_ACTIVITY": activity, "TEST_DEPENDENCY": dependency,
                               "TEST_LOG": str(pathlib.Path(tmp) / "build.log")},
                )
                self.assertEqual(result.returncode == 0, success, result.stdout + result.stderr)
                if success:
                    self.assertFalse((pathlib.Path(tmp) / "build.log").exists())
                else:
                    self.assertIn("multipathd.socket did not reach a quiescent state", result.stderr)

    def test_debian_longhorn_dependency_install_waits_for_apt_lock(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            root = pathlib.Path(temp_dir)
            calls = root / "calls"
            installed = root / "installed"
            build_log = root / "build.log"
            result = self.run_engine_library(
                r'''
BUILD_LOG="$BOREALIS_TEST_BUILD_LOG"
detect_distro() { DISTRO_ID=ubuntu; }
command_exists() {
  [[ "$1" == "iscsiadm" && -e "$BOREALIS_TEST_INSTALLED" ]]
}
run_privileged() {
  printf '%s\n' "$*" >>"$BOREALIS_TEST_CALLS"
  if [[ "$*" == *"install -y open-iscsi" ]]; then
    : >"$BOREALIS_TEST_INSTALLED"
  fi
}
ensure_longhorn_iscsi_package
''',
                extra_env={
                    "BOREALIS_TEST_BUILD_LOG": str(build_log),
                    "BOREALIS_TEST_CALLS": str(calls),
                    "BOREALIS_TEST_INSTALLED": str(installed),
                },
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(
                calls.read_text(encoding="utf-8").splitlines(),
                [
                    "apt-get -o DPkg::Lock::Timeout=300 update -qq",
                    "apt-get -o DPkg::Lock::Timeout=300 install -y open-iscsi",
                ],
            )

    def test_longhorn_probe_guard_waits_for_csi_daemonset_creation(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            root = pathlib.Path(temp_dir)
            calls = root / "calls"
            build_log = root / "build.log"
            result = self.run_engine_library(
                r'''
BUILD_LOG="$BOREALIS_TEST_BUILD_LOG"
K3S_LONGHORN_NAMESPACE=longhorn-system
K3S_LONGHORN_ROLLOUT_TIMEOUT=17s
log_status() { :; }
k3s_kubectl() {
  printf '%s\n' "$*" >>"$BOREALIS_TEST_CALLS"
}
ensure_longhorn_csi_probe_guard
''',
                extra_env={
                    "BOREALIS_TEST_BUILD_LOG": str(build_log),
                    "BOREALIS_TEST_CALLS": str(calls),
                },
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            commands = calls.read_text(encoding="utf-8").splitlines()
            creation = commands.index(
                "-n longhorn-system wait --for=create daemonset/longhorn-csi-plugin --timeout=17s"
            )
            patch = next(
                index
                for index, command in enumerate(commands)
                if "patch daemonset/longhorn-csi-plugin" in command
            )
            rollout = commands.index(
                "-n longhorn-system rollout status daemonset/longhorn-csi-plugin --timeout=17s"
            )
            self.assertLess(creation, patch)
            self.assertLess(patch, rollout)

    def test_sudo_checkout_owner_requires_matching_nonroot_account(self):
        result = self.run_engine_library(
            r'''
id() {
  case "$1" in
    -u) printf '%s\n' '1234' ;;
    -g) printf '%s\n' '2345' ;;
    *) return 64 ;;
  esac
}
SUDO_USER=operator
SUDO_UID=1234
SUDO_GID=2345
[[ "$(sudo_invoking_owner)" == "1234:2345" ]]
SUDO_UID=9999
if sudo_invoking_owner >/dev/null 2>&1; then
  exit 70
fi
'''
        )
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_unattended_source_bootstrap_preserves_input_and_uses_account_home(self):
        with tempfile.TemporaryDirectory() as directory:
            target = pathlib.Path(directory) / "Engine.sh"
            target.write_text('#!/bin/bash\nread -r line\nprintf "%s\\n" "$HOME" "$line" "$@"\n')
            target.chmod(0o755)
            env = dict(os.environ, BOREALIS_ENGINE_LIBRARY_MODE="1")
            env.pop("HOME", None)
            account = subprocess.check_output(["getent", "passwd", str(os.geteuid())], text=True)
            result = subprocess.run(
                ["bash", "-c", '''
source "$1"
source_available() { return 1; }
sync_repo() { :; }
log() { :; }
INSTALL_DIR="$2"
LAUNCH_ARGS=(deploy prod)
sync_and_reexec_if_needed
''', "bootstrap-test", str(REPO_ROOT / "Engine.sh"), directory],
                env=env, input="piped input\n", capture_output=True, text=True, start_new_session=True,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout.splitlines(), [account.split(":")[5], "piped input", "deploy", "prod"])
            preserved = self.run_engine_library('printf "%s" "$HOME"', extra_env={"HOME": directory})
            self.assertEqual(preserved.stdout, directory)

    def test_engine_release_version_uses_clean_commit_backed_development_identity(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            repo = pathlib.Path(temp_dir) / "repo"
            repo.mkdir()
            subprocess.run(["git", "init"], cwd=repo, check=True, capture_output=True)
            subprocess.run(
                ["git", "config", "user.email", "borealis-tests@example.invalid"],
                cwd=repo,
                check=True,
            )
            subprocess.run(
                ["git", "config", "user.name", "Borealis Tests"],
                cwd=repo,
                check=True,
            )
            tracked = repo / "tracked.txt"
            tracked.write_text("clean\n", encoding="utf-8")
            subprocess.run(["git", "add", "tracked.txt"], cwd=repo, check=True)
            subprocess.run(["git", "commit", "-m", "test baseline"], cwd=repo, check=True, capture_output=True)
            sha = subprocess.run(
                ["git", "rev-parse", "HEAD"],
                cwd=repo,
                check=True,
                capture_output=True,
                text=True,
            ).stdout.strip()

            result = self.run_engine_library(
                'SCRIPT_DIR="$BOREALIS_TEST_GIT_ROOT"\nengine_release_version',
                extra_env={"BOREALIS_TEST_GIT_ROOT": str(repo)},
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout.strip(), f"dev-{sha[:12]}")

            subprocess.run(["git", "tag", "2026.09.1-rc.2"], cwd=repo, check=True)
            result = self.run_engine_library(
                'SCRIPT_DIR="$BOREALIS_TEST_GIT_ROOT"\nengine_release_version',
                extra_env={"BOREALIS_TEST_GIT_ROOT": str(repo)},
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout.strip(), "2026.09.1-rc.2")

            subprocess.run(["git", "tag", "2026.09.1"], cwd=repo, check=True)
            result = self.run_engine_library(
                'SCRIPT_DIR="$BOREALIS_TEST_GIT_ROOT"\nengine_release_version',
                extra_env={"BOREALIS_TEST_GIT_ROOT": str(repo)},
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout.strip(), "2026.09.1")

            tracked.write_text("dirty\n", encoding="utf-8")
            result = self.run_engine_library(
                'SCRIPT_DIR="$BOREALIS_TEST_GIT_ROOT"\nengine_release_version',
                extra_env={"BOREALIS_TEST_GIT_ROOT": str(repo)},
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout.strip(), "")

            result = self.run_engine_library(
                r'''git() {
  if [[ "$*" == *" status --porcelain --untracked-files=normal" ]]; then
    return 1
  fi
  command git "$@"
}
SCRIPT_DIR="$BOREALIS_TEST_GIT_ROOT"
engine_release_version''',
                extra_env={"BOREALIS_TEST_GIT_ROOT": str(repo)},
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout.strip(), "")

            tracked.write_text("clean\n", encoding="utf-8")
            subprocess.run(["git", "tag", "-d", "2026.09.1", "2026.09.1-rc.2"], cwd=repo, check=True, capture_output=True)
            tracked.write_text("dirty\n", encoding="utf-8")
            result = self.run_engine_library(
                'SCRIPT_DIR="$BOREALIS_TEST_GIT_ROOT"\nengine_release_version',
                extra_env={"BOREALIS_TEST_GIT_ROOT": str(repo)},
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout.strip(), "")

    def test_repo_sync_reowns_source_but_prunes_runtime_state(self):
        engine = (REPO_ROOT / "Engine.sh").read_text(encoding="utf-8")
        owner_start = engine.index("reconcile_install_checkout_owner() {")
        owner_end = engine.index("\nvalidate_numeric_id()", owner_start)
        owner_function = engine[owner_start:owner_end]
        for runtime_root in ("Engine", "Engine.old", "Agent"):
            self.assertIn(f' -path "${{install_root}}/{runtime_root}"', owner_function)
        self.assertIn("-prune -o", owner_function)
        self.assertNotIn("chown -R", owner_function)

        sync_start = engine.index("sync_repo() {")
        sync_end = engine.index("\nsource_available()", sync_start)
        sync_function = engine[sync_start:sync_end]
        clean = sync_function.index("git -C \"${INSTALL_DIR}\" clean")
        reconcile = sync_function.index(
            'reconcile_install_checkout_owner "${INSTALL_DIR}"'
        )
        selinux = sync_function.index(
            'restore_selinux_context_if_needed "${INSTALL_DIR}"'
        )
        self.assertLess(clean, reconcile)
        self.assertLess(reconcile, selinux)

        main_start = engine.index("main() {")
        main_end = engine.index(
            '\nif [[ "${BOREALIS_ENGINE_LIBRARY_MODE:-0}" != "1" ]]', main_start
        )
        main_function = engine[main_start:main_end]
        sync = main_function.index("  sync_and_reexec_if_needed")
        local_reconcile = main_function.index(
            '  reconcile_install_checkout_owner "${SCRIPT_DIR}"'
        )
        self.assertLess(sync, local_reconcile)
        self.assertEqual(
            main_function.count('  reconcile_install_checkout_owner "${SCRIPT_DIR}"'),
            2,
        )
        final_reconcile = main_function.rindex(
            '  reconcile_install_checkout_owner "${SCRIPT_DIR}"'
        )
        dispatch_start = main_function.index('  case "${command}" in\n    deploy)')
        dispatch_end = main_function.index("\n  esac\n", dispatch_start)
        self.assertGreater(final_reconcile, dispatch_end)

    def test_cnpg_runtime_url_is_preserved_only_for_cluster_service(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            runtime_env = pathlib.Path(temp_dir) / "runtime.env"
            runtime_env.write_text(
                "BOREALIS_DATABASE_URL=postgresql://borealis:test@borealis-postgres-rw:5432/borealis\n",
                encoding="utf-8",
            )
            result = self.run_engine_library(
                r'''
RUNTIME_ENV="$BOREALIS_TEST_RUNTIME_ENV"
cnpg_url="$(runtime_cnpg_database_url)"
[[ "$cnpg_url" == *"@borealis-postgres-rw:5432/borealis" ]]
printf '%s\n' 'BOREALIS_DATABASE_URL=postgresql://borealis:test@postgres-db.borealis.svc:5432/borealis' >"$RUNTIME_ENV"
if runtime_cnpg_database_url >/dev/null 2>&1; then
  exit 70
fi
''',
                extra_env={"BOREALIS_TEST_RUNTIME_ENV": str(runtime_env)},
            )
            self.assertEqual(result.returncode, 0, result.stderr)

    def test_cnpg_runtime_guard_requires_healthy_primary_and_retired_standalone(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            runtime_env = pathlib.Path(temp_dir) / "runtime.env"
            kubeconfig = pathlib.Path(temp_dir) / "k3s.yaml"
            build_log = pathlib.Path(temp_dir) / "build.log"
            runtime_env.write_text(
                "BOREALIS_DATABASE_URL=postgresql://borealis:test@borealis-postgres-rw:5432/borealis\n",
                encoding="utf-8",
            )
            kubeconfig.write_text("apiVersion: v1\n", encoding="utf-8")
            result = self.run_engine_library(
                r'''
RUNTIME_ENV="$BOREALIS_TEST_RUNTIME_ENV"
K3S_KUBECONFIG="$BOREALIS_TEST_KUBECONFIG"
BUILD_LOG="$BOREALIS_TEST_BUILD_LOG"
k3s_cluster_installed() { return 0; }
k3s_kubectl() {
  case "$*" in
    *'.status.phase'*) printf '%s' 'Cluster in healthy state' ;;
    *'.status.readyInstances'*) printf '%s' '1' ;;
    *'kubernetes.io/service-name=borealis-postgres-rw'*) printf '%s\n' 'borealis-postgres-1' ;;
    *'statefulset/postgres-db'*) printf '%s' '0' ;;
    *) return 1 ;;
  esac
}
cnpg_url="$(runtime_cnpg_database_url)"
verify_cnpg_cutover_runtime "$cnpg_url"
''',
                extra_env={
                    "BOREALIS_TEST_RUNTIME_ENV": str(runtime_env),
                    "BOREALIS_TEST_KUBECONFIG": str(kubeconfig),
                    "BOREALIS_TEST_BUILD_LOG": str(build_log),
                },
            )
            self.assertEqual(result.returncode, 0, result.stderr)

    def test_cluster_operation_watch_reconnects_without_resubmitting(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            counter = pathlib.Path(temp_dir) / "counter"
            counter.write_text("0\n", encoding="utf-8")
            operation_id = "11111111-1111-4111-8111-111111111111"
            result = self.run_engine_library(
                r'''
sleep() { :; }
cluster_api_request() {
  count="$(cat "$BOREALIS_TEST_COUNTER")"
  count=$((count + 1))
  printf '%s\n' "$count" >"$BOREALIS_TEST_COUNTER"
  if [[ "$count" -le 2 ]]; then
    return 22
  fi
  printf '{"operations":[{"id":"%s","state":"succeeded"}]}\n' "$BOREALIS_TEST_OPERATION_ID"
}
cluster_wait_for_operation "$BOREALIS_TEST_OPERATION_ID"
''',
                extra_env={
                    "BOREALIS_TEST_COUNTER": str(counter),
                    "BOREALIS_TEST_OPERATION_ID": operation_id,
                },
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(counter.read_text(encoding="utf-8").strip(), "3")
            self.assertIn("continues; reconnecting", result.stderr)

    def test_hmr_guard_reports_cluster_api_failure_without_json_traceback(self):
        result = self.run_engine_library(
            r'''
cluster_hmr_membership_status() { return 0; }
cluster_api_request() { return 22; }
cluster_hmr_guard prod
'''
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Cluster API unavailable; HMR state was not changed.", result.stderr)
        self.assertNotIn("Traceback", result.stderr)

    def test_hmr_guard_reports_failed_mutation_without_json_traceback(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            counter = pathlib.Path(temp_dir) / "counter"
            counter.write_text("0\n", encoding="utf-8")
            result = self.run_engine_library(
                r'''
cluster_hmr_membership_status() { return 0; }
CLUSTER_NON_HA_ACKNOWLEDGED=1
cluster_api_request() {
  count="$(cat "$BOREALIS_TEST_COUNTER")"
  count=$((count + 1))
  printf '%s\n' "$count" >"$BOREALIS_TEST_COUNTER"
  if [[ "$count" -eq 1 ]]; then
    printf '%s\n' '{"nodes":[{"id":"11111111-1111-4111-8111-111111111111","node_name":"test-node"}],"hmr":{"state":"active"}}'
    return 0
  fi
  return 22
}
cluster_hmr_guard prod all
''',
                extra_env={
                    "BOREALIS_TEST_COUNTER": str(counter),
                    "BOREALIS_CLUSTER_NODE_NAME": "test-node",
                },
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertIn(
                "Cluster HMR request failed; inspect Cluster Management before retrying.",
                result.stderr,
            )
            self.assertNotIn("Traceback", result.stderr)

    def test_clustered_dev_gate_rejects_membership_and_unknown_state(self):
        for case in ("one", "three", "transitional", "lookup_failure", "instance_failure", "missing_config"):
            for service in ("all", "webui-frontend"):
                with self.subTest(case=case, service=service), tempfile.TemporaryDirectory() as temp_dir:
                    config = pathlib.Path(temp_dir) / "kubeconfig"
                    if case != "missing_config":
                        config.write_text("test-only\n", encoding="utf-8")
                    result = self.run_engine_library(
                        r'''
K3S_KUBECONFIG="$BOREALIS_TEST_CONFIG"
k3s_cluster_installed() { return 0; }
k3s_kubectl() {
  [[ "$BOREALIS_TEST_CASE" != lookup_failure ]] || return 1
  case "$*" in
    *"get crd"*) printf 'customresourcedefinition.apiextensions.k8s.io/borealisclusters.borealis.io\n' ;;
    *) [[ "$BOREALIS_TEST_CASE" != instance_failure ]] || return 1
       printf 'borealiscluster.borealis.io/borealis\n' ;;
  esac
}
cluster_api_request() { printf 'UNEXPECTED API MUTATION\n' >&2; return 99; }
CLUSTER_NON_HA_ACKNOWLEDGED=1
cluster_hmr_guard dev "$BOREALIS_TEST_SERVICE"
''',
                        extra_env={"BOREALIS_TEST_CONFIG": str(config), "BOREALIS_TEST_CASE": case, "BOREALIS_TEST_SERVICE": service},
                    )
                    self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                    self.assertRegex(result.stderr, "New clustered HMR entry is disabled|Cluster membership unavailable")
                    self.assertNotIn("UNEXPECTED API MUTATION", result.stderr)

    def test_dev_dispatch_blocks_before_runtime_preparation(self):
        for command in ("main deploy dev", "service_action webui-frontend rebuild dev", "service_action webui-frontend restart dev", "service_action api-backend rebuild dev", "service_action remote-desktop-guacd restart dev", "service_action traefik-edge reload dev"):
            with self.subTest(command=command):
                result = self.run_engine_library(
                    r'''
cluster_hmr_membership_status() { return 0; }
ensure_engine_dependencies() { printf 'UNEXPECTED RUNTIME\n' >&2; exit 99; }
prepare_runtime() { printf 'UNEXPECTED RUNTIME\n' >&2; exit 99; }
''' + command
                )
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("New clustered HMR entry is disabled", result.stderr)
                self.assertNotIn("UNEXPECTED RUNTIME", result.stderr)

    def test_standalone_dev_gate_accepts_confirmed_absence(self):
        for case in ("fresh", "no_crd", "no_cluster"):
            with self.subTest(case=case), tempfile.TemporaryDirectory() as temp_dir:
                config = pathlib.Path(temp_dir) / "kubeconfig"
                if case != "fresh":
                    config.write_text("test-only\n", encoding="utf-8")
                result = self.run_engine_library(
                    r'''
K3S_KUBECONFIG="$BOREALIS_TEST_CONFIG"
RUNTIME_ROOT="$BOREALIS_TEST_CONFIG.engine"
k3s_cluster_installed() { [[ "$BOREALIS_TEST_CASE" != fresh ]]; }
k3s_kubectl() {
  if [[ "$*" == *"get statefulset postgres-db "* ]]; then printf "postgres-db|k3s"; return 0; fi
  if [[ "$*" == *"exec postgres-db-0"* ]]; then
    printf 'f\n'
    return 0
  fi
  if [[ "$BOREALIS_TEST_CASE" == no_cluster && "$*" == *"get crd"* ]]; then
    printf 'customresourcedefinition.apiextensions.k8s.io/borealisclusters.borealis.io\n'
  fi
  return 0
}
cluster_api_request() { printf 'UNEXPECTED API CALL\n' >&2; return 99; }
cluster_hmr_guard dev all || exit "$?"
cluster_hmr_guard dev webui-frontend
''',
                    extra_env={"BOREALIS_TEST_CONFIG": str(config), "BOREALIS_TEST_CASE": case},
                )
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertNotIn("UNEXPECTED API CALL", result.stderr)

    def test_direct_install_classifies_original_database_before_any_mutation(self):
        fixture = r'''
K3S_KUBECONFIG="$TEST_ROOT/config"
INSTALL_DIR="$TEST_ROOT/source"
k3s_cluster_installed() { [[ "$TEST_CASE" != offline ]]; }
k3s_kubectl() {
  case "$*" in
    *'get crd '*) [[ "$TEST_CASE" != crd ]] || printf 'customresourcedefinition/borealisclusters.borealis.io\n' ;;
    *'get borealiscluster/'*) return 0 ;;
    *'SELECT EXISTS (SELECT 1 FROM engine.cluster_state);'*)
      [[ "$*" == *'default_transaction_read_only=on'* ]] || return 99
      case "$TEST_CASE" in
        current|shadow|retained) printf f ;;
        clustered) printf t ;;
        *) return 1 ;;
      esac ;;
    *'starts_with(c.relname,'*) [[ "$TEST_CASE" != db_error ]] || return 1
      [[ "$TEST_CASE" == partial_schema ]] && printf f || printf t ;;
    *'get statefulset postgres-db --ignore-not-found=true'*)
      case "$TEST_CASE" in
        retained) return 0 ;;
        shadow) printf 'postgres-db|docker-compose' ;;
        *) printf 'postgres-db|k3s' ;;
      esac ;;
    *'get pvc postgres-data-postgres-db-0 '*) printf 'persistentvolumeclaim/postgres-data-postgres-db-0' ;;
    *) return 99 ;;
  esac
}
cluster_api_request() { [[ "$1" == GET ]] || exit 97; return 1; }
for stage in collect_initial_deployment_inputs ensure_gum_bootstrap sync_repo reconcile_install_checkout_owner ensure_engine_dependencies prepare_runtime; do
  eval "$stage() { echo effect >>\"$TEST_ROOT/effects\"; exit 73; }"
done
case "$TEST_ENTRY" in
  stable) main --install-dir "$INSTALL_DIR" --release 2026.12.1 --release-sha 1111111111111111111111111111111111111111 --network-mode local deploy prod ;;
  direct) main production ;;
  dev) main deploy dev ;;
  rc) main --install-dir "$INSTALL_DIR" --release-channel qualification --release 2026.12.1-rc.12 deploy prod ;;
esac
'''
        for entry in ("stable", "direct", "dev", "rc"):
            for case in ("legacy", "db_error", "partial_schema", "crd", "offline", "shadow", "retained", "clustered", "current"):
                with self.subTest(entry=entry, case=case), tempfile.TemporaryDirectory() as directory:
                    root = pathlib.Path(directory)
                    (root / "config").write_text("fixture")
                    (root / "source").mkdir()
                    if entry != "rc":
                        (root / "source" / "original").write_text("original")
                    result = self.run_engine_library(fixture, extra_env={
                        "TEST_ROOT": directory, "TEST_CASE": case, "TEST_ENTRY": entry,
                    })
                    if case == "current" and entry != "rc":
                        self.assertEqual(result.returncode, 73, result.stderr)
                    else:
                        self.assertNotEqual(result.returncode, 0)
                        self.assertFalse((root / "effects").exists(), result.stderr)
                        if case == "legacy":
                            self.assertIn("pre-clustering", result.stderr)
                    if entry != "rc":
                        self.assertEqual((root / "source" / "original").read_text(), "original")

    def test_offline_runtime_or_unidentified_directory_is_not_a_fresh_install(self):
        with tempfile.TemporaryDirectory() as directory:
            root = pathlib.Path(directory)
            (root / "Engine").mkdir()
            result = self.run_engine_library(r'''
k3s_cluster_installed() { return 1; }
K3S_KUBECONFIG="$TEST_ROOT/absent"
collect_initial_deployment_inputs() { exit 73; }
main --install-dir "$TEST_ROOT" deploy prod
''', extra_env={"TEST_ROOT": directory})
            self.assertIn("Cluster membership unavailable", result.stderr)
            self.assertNotEqual(result.returncode, 73)

    def test_deploy_requires_known_postgres_owner_before_legacy_cutover(self):
        fixture = r'''
for stage in cluster_hmr_guard log_deploy_header ensure_engine_dependencies ensure_k3s_cluster_baseline \
  ensure_longhorn_storage_baseline ensure_no_host_postgres_conflict prepare_runtime ensure_profile_csi_resources \
  ensure_engine_agent_install_cache build_images ensure_borealis_node_manager export_image_manifest_env write_image_manifest; do
  eval "$stage() { :; }"
done
resolve_engine_network_mode() { printf local; }
ensure_k3s_postgres_statefulset() { printf 'shadow=%s\n' "$2"; exit 0; }
ensure_borealis_operator_bridge() { printf 'preserved\n'; exit 0; }
k3s_kubectl() {
  case "$*" in
    *'get statefulset postgres-db --ignore-not-found=true'*)
      [[ "$TEST_CASE" != api_error ]] || return 1
      printf '%s' "$TEST_STATEFULSET" ;;
    *'get pvc postgres-data-postgres-db-0 --ignore-not-found=true -o name'*)
      [[ "$TEST_CASE" != storage_error ]] || return 1
      printf '%s' "$TEST_PVC" ;;
    *) return 99 ;;
  esac
}
deploy_engine prod
'''
        for case, statefulset, pvc, expected in (
            ("existing", "postgres-db|k3s", "", "preserved"),
            ("shadow", "postgres-db|docker-compose", "", "shadow=docker-compose"),
            ("fresh", "", "", "shadow=docker-compose"),
            ("missing_owner", "postgres-db|", "", None),
            ("wrong_owner", "postgres-db|other", "", None),
            ("api_error", "", "", None),
            ("storage_error", "", "", None),
            ("retained_database", "", "persistentvolumeclaim/postgres-data-postgres-db-0", None),
        ):
            with self.subTest(case=case):
                result = self.run_engine_library(fixture, extra_env={"TEST_CASE": case, "TEST_STATEFULSET": statefulset, "TEST_PVC": pvc})
                if expected:
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertIn(expected, result.stdout.splitlines())
                else:
                    self.assertNotEqual(result.returncode, 0)
                    self.assertNotIn("shadow=", result.stdout)
                    self.assertNotIn("preserved", result.stdout)

    def test_missing_cluster_resource_requires_standalone_database_proof(self):
        for resource in ("no_crd", "no_cluster"):
            for state in ("enabling", "failed_conversion", "unavailable", "invalid"):
                with self.subTest(resource=resource, state=state), tempfile.TemporaryDirectory() as temp_dir:
                    config = pathlib.Path(temp_dir) / "kubeconfig"
                    config.write_text("test-only\n", encoding="utf-8")
                    result = self.run_engine_library(
                        r'''
K3S_KUBECONFIG="$BOREALIS_TEST_CONFIG"
k3s_cluster_installed() { return 0; }
k3s_kubectl() {
  if [[ "$*" == *"exec postgres-db-0"* ]]; then
    [[ "$*" == *"--request-timeout=10s"* && "$*" == *"statement_timeout=5000"* && "$*" == *"default_transaction_read_only=on"* ]] || return 99
    [[ "${!#}" == 'SELECT EXISTS (SELECT 1 FROM engine.cluster_state);' ]] || return 99
    case "$BOREALIS_TEST_STATE" in
      enabling|failed_conversion) printf 't\n' ;;
      unavailable) return 1 ;;
      invalid) printf 'unexpected\n' ;;
    esac
  elif [[ "$BOREALIS_TEST_RESOURCE" == no_cluster && "$*" == *"get crd"* ]]; then
    printf 'customresourcedefinition.apiextensions.k8s.io/borealisclusters.borealis.io\n'
  fi
  return 0
}
cluster_api_request() { printf 'UNEXPECTED API CALL\n' >&2; return 99; }
prepare_runtime() { printf 'UNEXPECTED RUNTIME\n' >&2; exit 99; }
CLUSTER_NON_HA_ACKNOWLEDGED=1
main deploy dev
''',
                        extra_env={"BOREALIS_TEST_CONFIG": str(config), "BOREALIS_TEST_RESOURCE": resource, "BOREALIS_TEST_STATE": state},
                    )
                    self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                    expected = "New clustered HMR entry is disabled" if state in ("enabling", "failed_conversion") else "Cluster membership unavailable"
                    self.assertIn(expected, result.stderr)
                    self.assertNotIn("UNEXPECTED", result.stderr)

    def test_existing_hmr_production_restore_survives_entry_gate(self):
        for state in ("active", "restore_failed"):
            with self.subTest(state=state):
                result = self.run_engine_library(
                    r'''
cluster_hmr_membership_status() { return 0; }
cluster_api_request() {
  if [[ "$1" == GET ]]; then
    printf '{"nodes":[{"id":"11111111-1111-4111-8111-111111111111","node_name":"test-node"}],"hmr":{"state":"%s","node_id":"11111111-1111-4111-8111-111111111111"}}\n' "$BOREALIS_TEST_HMR_STATE"
  else
    [[ "$2" == /api/server/cluster/hmr/exit && "$3" == '{"confirmation":"EXIT HMR"}' ]] || return 99
    printf '{"operation_id":"22222222-2222-4222-8222-222222222222"}\n'
  fi
}
cluster_wait_for_operation() { [[ "$1" == 22222222-2222-4222-8222-222222222222 ]]; }
cluster_hmr_guard prod webui-frontend
''',
                    extra_env={"BOREALIS_TEST_HMR_STATE": state, "BOREALIS_CLUSTER_NODE_NAME": "test-node"},
                )
                self.assertEqual(result.returncode, 10, result.stderr)
                self.assertIn("Pinned production release restored", result.stdout)

    def run_wireguard_healthcheck(self, ip_script: str):
        with tempfile.TemporaryDirectory() as temp_dir:
            root = pathlib.Path(temp_dir)
            fake_bin = root / "bin"
            fake_bin.mkdir()
            control_client = fake_bin / "borealis-wireguard-control-client"
            control_client.write_text(
                "#!/bin/sh\nprintf '%s\\n' '{\"returncode\":0,\"stdout\":\"standby\",\"stderr\":\"\"}'\n",
                encoding="utf-8",
            )
            control_client.chmod(0o755)
            fake_ip = fake_bin / "ip"
            fake_ip.write_text(ip_script, encoding="utf-8")
            fake_ip.chmod(0o755)
            socket_path = root / "control.sock"
            listener = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            listener.bind(str(socket_path))
            try:
                env = os.environ.copy()
                env.update(
                    {
                        "PATH": f"{fake_bin}{os.pathsep}{env['PATH']}",
                        "BOREALIS_WIREGUARD_CONTROL_SOCKET": str(socket_path),
                        "BOREALIS_CLUSTER_EDGE_VIP": "192.168.50.20",
                    }
                )
                return subprocess.run(
                    [
                        "sh",
                        str(
                            REPO_ROOT
                            / "Data/Engine/Containers/wireguard-tunnel/healthcheck.sh"
                        ),
                    ],
                    env=env,
                    capture_output=True,
                    text=True,
                    check=False,
                )
            finally:
                listener.close()

    def test_wireguard_readiness_accepts_clean_cluster_standby(self):
        result = self.run_wireguard_healthcheck(
            """#!/bin/sh
case "$*" in
  "-o -4 address show") printf '%s\\n' '2: ens18 inet 192.168.50.21/24 scope global ens18' ;;
  "link show dev borealis-wg") exit 1 ;;
  *) exit 70 ;;
esac
"""
        )
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_wireguard_readiness_rejects_stale_standby_interface(self):
        result = self.run_wireguard_healthcheck(
            """#!/bin/sh
case "$*" in
  "-o -4 address show") printf '%s\\n' '2: ens18 inet 192.168.50.21/24 scope global ens18' ;;
  "link show dev borealis-wg") exit 0 ;;
  *) exit 70 ;;
esac
"""
        )
        self.assertNotEqual(result.returncode, 0)

    def test_wireguard_rollout_failure_collects_pod_diagnostics(self):
        engine = (REPO_ROOT / "Engine.sh").read_text(encoding="utf-8")
        diagnostics_start = engine.index(
            "append_k3s_wireguard_rollout_diagnostics() {"
        )
        diagnostics_end = engine.index(
            "\nrender_k3s_wireguard_tunnel_manifest()", diagnostics_start
        )
        diagnostics = engine[diagnostics_start:diagnostics_end]
        for marker in (
            "describe deployment/wireguard-tunnel",
            'describe "pod/${pod_name}"',
            'logs "pod/${pod_name}" -c wireguard-tunnel --tail=240',
            'logs "pod/${pod_name}" -c wireguard-tunnel --previous --tail=240',
            "Services/wireguard-tunnel/logs/control.log",
        ):
            self.assertIn(marker, diagnostics)
        self.assertGreaterEqual(
            engine.count("    append_k3s_wireguard_rollout_diagnostics"), 2
        )

    def test_wireguard_runtime_directories_allow_control_group_writes(self):
        engine = (REPO_ROOT / "Engine.sh").read_text(encoding="utf-8")
        ownership_start = engine.index("apply_runtime_service_ownership() {")
        ownership_end = engine.index(
            "\napply_deploy_env_file_permissions()", ownership_start
        )
        ownership = engine[ownership_start:ownership_end]
        self.assertIn('path="${RUNTIME_ROOT}/Services/wireguard-tunnel"', ownership)
        self.assertIn('chmod g+x -- "${path}"', ownership)
        for directory in ("secrets", "config"):
            self.assertIn(
                f'chmod 0770 "${{RUNTIME_ROOT}}/Services/wireguard-tunnel/{directory}"',
                ownership,
            )
            self.assertNotIn(
                f'chmod 0750 "${{RUNTIME_ROOT}}/Services/wireguard-tunnel/{directory}"',
                ownership,
            )
        self.assertIn(
            'find "${RUNTIME_ROOT}/Services/wireguard-tunnel/secrets" "${RUNTIME_ROOT}/Services/wireguard-tunnel/config"',
            ownership,
        )
        self.assertIn("-type f -exec chmod 0640 {} +", ownership)

    @unittest.skipUnless(os.geteuid() == 0, "requires root or a mapped-root test namespace")
    def test_wireguard_control_socket_after_private_join_preparation(self):
        with tempfile.TemporaryDirectory() as directory:
            result = self.run_engine_library(
                r'''
RUNTIME_ROOT="$TEST_DIRECTORY"
BOREALIS_ENGINE_RUNTIME_OWNER_UID=64646
BOREALIS_ENGINE_RUNTIME_OWNER_GID=64646
umask 077
mkdir -m 0755 "$RUNTIME_ROOT/Services"
service="$RUNTIME_ROOT/Services/wireguard-tunnel"
mkdir -p "$service"/{config,secrets,logs,run}
touch "$service/secrets/server_private.key"
chown -R 64646:64646 "$service"
chmod 0775 "$service/run"
bind_control_socket() {
  setpriv --regid=64646 --clear-groups --bounding-set=-all python3 -I -c '
import socket, sys
with socket.socket(socket.AF_UNIX) as s:
    s.bind(sys.argv[1])
' "$service/run/control.sock"
}
[[ "$(stat -c %a "$service")" == 700 ]]
if bind_control_socket 2>"$RUNTIME_ROOT/denied"; then exit 1; fi
grep -q 'PermissionError' "$RUNTIME_ROOT/denied"
apply_runtime_service_ownership
[[ "$(stat -c %a "$service")" == 710 ]]
[[ "$(stat -c %a "$service/run")" == 775 && "$(stat -c %a "$service/logs")" == 775 ]]
[[ "$(stat -c %a "$service/config")" == 770 && "$(stat -c %a "$service/secrets")" == 770 ]]
[[ "$(stat -c %a "$service/secrets/server_private.key")" == 640 && "$(umask)" == 0077 ]]
bind_control_socket
[[ -S "$service/run/control.sock" ]]
chmod 0755 "$service"
apply_runtime_service_ownership
[[ "$(stat -c %a "$service")" == 755 ]]
''',
                extra_env={"TEST_DIRECTORY": directory},
            )
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_wireguard_retry_resets_stale_progress_deadline(self):
        engine = (REPO_ROOT / "Engine.sh").read_text(encoding="utf-8")
        detector_start = engine.index(
            "k3s_wireguard_progress_deadline_exceeded() {"
        )
        detector_end = engine.index(
            "\nappend_k3s_wireguard_rollout_diagnostics()", detector_start
        )
        detector = engine[detector_start:detector_end]
        self.assertIn('get deployment/wireguard-tunnel', detector)
        self.assertIn('== "ProgressDeadlineExceeded"', detector)

        reconcile_start = engine.index("ensure_k3s_wireguard_tunnel() {")
        reconcile_end = engine.index(
            "\nk3s_traefik_edge_healthcheck()", reconcile_start
        )
        reconcile = engine[reconcile_start:reconcile_end]
        self.assertIn('"runtime_permissions=dirs-0770-files-0640"', reconcile)
        current = reconcile.index("if k3s_manifest_config_current")
        failed = reconcile.index("if ! k3s_wireguard_progress_deadline_exceeded")
        restart = reconcile.index(
            'rollout restart "deployment/wireguard-tunnel"'
        )
        wait = reconcile.index('rollout status "deployment/wireguard-tunnel"')
        self.assertLess(current, failed)
        self.assertLess(failed, restart)
        self.assertLess(restart, wait)

    def test_public_traefik_uses_tls_alpn_challenge(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            root = pathlib.Path(temp_dir)
            executable_dir = root / "bin"
            executable_dir.mkdir()
            traefik = executable_dir / "traefik"
            traefik.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
            traefik.chmod(0o755)
            env = os.environ.copy()
            env.update(
                {
                    "PATH": f"{executable_dir}:{env['PATH']}",
                    "BOREALIS_PROJECT_ROOT": str(root),
                    "BOREALIS_PUBLIC_HOSTNAME": "engine.example.test",
                    "BOREALIS_PUBLIC_HOSTNAME_ALIASES": "engine.example.test",
                    "BOREALIS_ENGINE_DEPLOYMENT_PROFILE": "externally-accessible",
                    "BOREALIS_ACME_EMAIL": "operator@example.test",
                }
            )
            result = subprocess.run(
                [
                    "sh",
                    str(
                        REPO_ROOT
                        / "Data/Engine/Containers/traefik-edge/entrypoint.sh"
                    ),
                ],
                cwd=REPO_ROOT,
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            service_root = root / "Engine/Services/traefik-edge"
            static_config = (service_root / "config/traefik.yml").read_text(
                encoding="utf-8"
            )
            self.assertIn("tlsChallenge: {}", static_config)
            self.assertNotIn("httpChallenge:", static_config)
            dynamic_config = (
                service_root / "config/dynamic/core.yml"
            ).read_text(encoding="utf-8")
            self.assertNotIn("/.well-known/acme-challenge/", dynamic_config)

    def test_public_tls_readiness_requires_trusted_hostname_certificate(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            root = pathlib.Path(temp_dir)
            calls = root / "calls"
            build_log = root / "build.log"
            traefik_log = root / "traefik.log"
            traefik_log.write_text("", encoding="utf-8")
            result = self.run_engine_library(
                r'''
BUILD_LOG="$BOREALIS_TEST_BUILD_LOG"
RUNTIME_ROOT="$BOREALIS_TEST_RUNTIME_ROOT"
read_env_value() {
  case "$1" in
    BOREALIS_ENGINE_DEPLOYMENT_PROFILE) printf '%s\n' externally-accessible ;;
    BOREALIS_ACME_EMAIL) printf '%s\n' operator@example.test ;;
    BOREALIS_PUBLIC_HOSTNAME) printf '%s\n' engine.example.test ;;
  esac
}
generic_k3s_workload_replicas() { printf '%s\n' 1; }
log_status() { :; }
sleep() { :; }
curl() {
  printf '%s\n' "$*" >>"$BOREALIS_TEST_CALLS"
  [[ "$(wc -l <"$BOREALIS_TEST_CALLS")" -ge 3 ]]
}
wait_for_public_tls_certificate
''',
                extra_env={
                    "BOREALIS_TEST_BUILD_LOG": str(build_log),
                    "BOREALIS_TEST_CALLS": str(calls),
                    "BOREALIS_TEST_RUNTIME_ROOT": str(root),
                },
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            commands = calls.read_text(encoding="utf-8").splitlines()
            self.assertEqual(len(commands), 3)
            for command in commands:
                self.assertIn(
                    "--resolve engine.example.test:443:127.0.0.1", command
                )
                self.assertIn("https://engine.example.test/", command)

    def test_agent_redeploy_reads_running_work_from_cnpg_primary(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            runtime_env = pathlib.Path(temp_dir) / "runtime.env"
            build_log = pathlib.Path(temp_dir) / "build.log"
            command_log = pathlib.Path(temp_dir) / "commands.log"
            runtime_env.write_text("POSTGRES_DB=borealis\n", encoding="utf-8")
            result = self.run_engine_library(
                r'''
RUNTIME_ENV="$BOREALIS_TEST_RUNTIME_ENV"
BUILD_LOG="$BOREALIS_TEST_BUILD_LOG"
cluster_mode_enabled() { return 0; }
k3s_kubectl() {
  printf '%s\n' "$*" >>"$BOREALIS_TEST_COMMAND_LOG"
  case "$*" in
    *'get endpointslice'*'kubernetes.io/service-name=borealis-postgres-rw'*) printf '%s\n' 'borealis-postgres-3' ;;
    *'exec borealis-postgres-3 -c postgres -- psql --dbname=borealis'*) printf '%s\n' '0' ;;
    *) return 1 ;;
  esac
}
agent_redeploy_active_work_count
''',
                extra_env={
                    "BOREALIS_TEST_RUNTIME_ENV": str(runtime_env),
                    "BOREALIS_TEST_BUILD_LOG": str(build_log),
                    "BOREALIS_TEST_COMMAND_LOG": str(command_log),
                },
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout.strip(), "0")
            commands = command_log.read_text(encoding="utf-8")
            self.assertIn("get endpointslice", commands)
            self.assertIn("exec borealis-postgres-3 -c postgres", commands)
            self.assertNotIn("postgres-db-0", commands)

    def test_agent_redeploy_reads_worker_registration_from_cnpg_primary(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            runtime_env = pathlib.Path(temp_dir) / "runtime.env"
            build_log = pathlib.Path(temp_dir) / "build.log"
            command_log = pathlib.Path(temp_dir) / "commands.log"
            runtime_env.write_text("POSTGRES_DB=borealis\n", encoding="utf-8")
            result = self.run_engine_library(
                r'''
RUNTIME_ENV="$BOREALIS_TEST_RUNTIME_ENV"
BUILD_LOG="$BOREALIS_TEST_BUILD_LOG"
cluster_mode_enabled() { return 0; }
k3s_kubectl() {
  printf '%s\n' "$*" >>"$BOREALIS_TEST_COMMAND_LOG"
  case "$*" in
    *'get endpointslice'*'kubernetes.io/service-name=borealis-postgres-rw'*) printf '%s\n' 'borealis-postgres-3' ;;
    *'exec -i borealis-postgres-3 -c postgres -- psql --dbname=borealis'*) printf '%s\n' '1' ;;
    *) return 1 ;;
  esac
}
agent_redeploy_wait_for_worker_registration worker-guid site-worker-candidate 2
''',
                extra_env={
                    "BOREALIS_TEST_RUNTIME_ENV": str(runtime_env),
                    "BOREALIS_TEST_BUILD_LOG": str(build_log),
                    "BOREALIS_TEST_COMMAND_LOG": str(command_log),
                },
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            commands = command_log.read_text(encoding="utf-8")
            self.assertIn("exec -i borealis-postgres-3 -c postgres", commands)
            self.assertIn("-v worker_guid=worker-guid", commands)
            self.assertIn("-v container_name=site-worker-candidate", commands)
            self.assertNotIn("postgres-db-0", commands)

    def test_agent_redeploy_reads_only_admitted_scheduler_images_after_shrink(self):
        # The old CLI compared the stopped template's stale selection to the
        # survivor. Use the production discovery path with a private K3s fixture.
        with tempfile.TemporaryDirectory() as directory:
            fixture = pathlib.Path(directory)
            k3s = fixture / "k3s"
            k3s.write_text("""#!/usr/bin/env python3
import json, os, sys
resource = sys.argv[sys.argv.index("get") + 1]
if resource == "borealiscluster/borealis":
    print(json.dumps({"spec": {"activeSize": 1, "desiredSize": 1}}))
elif resource == "nodes":
    print(json.dumps({"items": [{"metadata": {"name": "one"}, "status": {
        "conditions": [{"type": "Ready", "status": "True"}]}}]}))
elif resource in ("deployments", "pods"):
    print(os.environ[resource.upper()])
else:
    sys.exit(1)
""", encoding="utf-8")
            k3s.chmod(0o700)
            deployments = []
            for node, desired in [("one", 1), ("old", 0)]:
                labels = {"app.kubernetes.io/name": "job-scheduler", "app.kubernetes.io/managed-by": "Engine.sh",
                          "borealis.io/node-workload": "true", "borealis.io/update-candidate": "false",
                          "borealis.io/engine-node": node}
                deployments.append({"metadata": {"name": "job-scheduler-" + node, "generation": 1, "labels": labels},
                                    "spec": {"replicas": desired}, "status": {"observedGeneration": 1, "replicas": desired}})
            pod = {"metadata": {"labels": deployments[0]["metadata"]["labels"]}, "spec": {"nodeName": "one"}}
            result = self.run_engine_library(
                r"""
BUILD_LOG="$BOREALIS_TEST_BUILD_LOG"
cluster_mode_enabled() { return 0; }
k3s_kubectl() {
  case "$*" in
    *'get deployments -l '*) printf '%s\\n' job-scheduler-one job-scheduler-old ;;
    *'get deployment/job-scheduler-one '*) printf current ;;
    *'get deployment/job-scheduler-old '*) printf retired ;;
    *) return 1 ;;
  esac
}
agent_redeploy_scheduler_desired_image
""",
                extra_env={"PATH": directory + os.pathsep + os.environ["PATH"],
                           "DEPLOYMENTS": json.dumps({"items": deployments}),
                           "PODS": json.dumps({"items": [pod]}),
                           "BOREALIS_TEST_BUILD_LOG": str(fixture / "build.log")},
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout.strip(), "current")

    def test_agent_redeploy_pauses_and_restores_named_cluster_schedulers(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            build_log = pathlib.Path(temp_dir) / "build.log"
            command_log = pathlib.Path(temp_dir) / "commands.log"
            result = self.run_engine_library(
                r'''
BUILD_LOG="$BOREALIS_TEST_BUILD_LOG"
agent_redeploy_scheduler_deployments() {
  printf '%s\n' job-scheduler-engine-01 job-scheduler-engine-02
}
k3s_kubectl() {
  printf '%s\n' "$*" >>"$BOREALIS_TEST_COMMAND_LOG"
  case "$*" in
    *'get deployment/job-scheduler-engine-01 -o jsonpath={.spec.replicas}'*) printf '%s' '1' ;;
    *'get deployment/job-scheduler-engine-02 -o jsonpath={.spec.replicas}'*) printf '%s' '0' ;;
    *) return 0 ;;
  esac
}
agent_redeploy_pause_schedulers
[[ "$AGENT_REDEPLOY_SCHEDULER_PAUSED" -eq 1 ]]
agent_redeploy_set_scheduler_worker_image borealis-engine/site-worker:sha-target
agent_redeploy_restore_schedulers
[[ "$AGENT_REDEPLOY_SCHEDULER_PAUSED" -eq 0 ]]
''',
                extra_env={
                    "BOREALIS_TEST_BUILD_LOG": str(build_log),
                    "BOREALIS_TEST_COMMAND_LOG": str(command_log),
                },
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            commands = command_log.read_text(encoding="utf-8")
            self.assertIn(
                "scale deployment/job-scheduler-engine-01 --replicas=0", commands
            )
            self.assertIn(
                "set env deployment/job-scheduler-engine-01 "
                "BOREALIS_SITE_WORKER_IMAGE=borealis-engine/site-worker:sha-target",
                commands,
            )
            self.assertIn(
                "scale deployment/job-scheduler-engine-01 --replicas=1", commands
            )
            self.assertIn(
                "scale deployment/job-scheduler-engine-02 --replicas=0", commands
            )
            self.assertNotIn("scale deployment/job-scheduler --replicas", commands)
            self.assertNotIn("set env deployment/job-scheduler ", commands)

    def test_agent_redeploy_retries_transient_candidate_health(self):
        result = self.run_engine_library(
            r'''
attempts=0
sleep() { :; }
agent_redeploy_probe_pod() {
  attempts=$((attempts + 1))
  ((attempts >= 3))
}
agent_redeploy_wait_for_pod_health candidate 65001 worker-guid 7 5
[[ "$attempts" -eq 3 ]]
'''
        )
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_cnpg_runtime_guard_rejects_active_standalone_database(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            runtime_env = pathlib.Path(temp_dir) / "runtime.env"
            kubeconfig = pathlib.Path(temp_dir) / "k3s.yaml"
            build_log = pathlib.Path(temp_dir) / "build.log"
            runtime_env.write_text(
                "BOREALIS_DATABASE_URL=postgresql://borealis:test@borealis-postgres-rw:5432/borealis\n",
                encoding="utf-8",
            )
            kubeconfig.write_text("apiVersion: v1\n", encoding="utf-8")
            result = self.run_engine_library(
                r'''
RUNTIME_ENV="$BOREALIS_TEST_RUNTIME_ENV"
K3S_KUBECONFIG="$BOREALIS_TEST_KUBECONFIG"
BUILD_LOG="$BOREALIS_TEST_BUILD_LOG"
k3s_cluster_installed() { return 0; }
k3s_kubectl() {
  case "$*" in
    *'.status.phase'*) printf '%s' 'Cluster in healthy state' ;;
    *'.status.readyInstances'*) printf '%s' '1' ;;
    *'kubernetes.io/service-name=borealis-postgres-rw'*) printf '%s\n' 'borealis-postgres-1' ;;
    *'statefulset/postgres-db'*) printf '%s' '1' ;;
    *) return 1 ;;
  esac
}
cnpg_url="$(runtime_cnpg_database_url)"
verify_cnpg_cutover_runtime "$cnpg_url"
''',
                extra_env={
                    "BOREALIS_TEST_RUNTIME_ENV": str(runtime_env),
                    "BOREALIS_TEST_KUBECONFIG": str(kubeconfig),
                    "BOREALIS_TEST_BUILD_LOG": str(build_log),
                },
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("standalone PostgreSQL is not scaled to zero", result.stderr)

    def test_cutover_waits_for_worker_recreation_before_readiness(self):
        workflow = (
            REPO_ROOT / "Data/Engine/K3s/cluster/cluster-node-workflow.sh"
        ).read_text(encoding="utf-8")
        self.assertLess(workflow.index("trap restore_cluster_services EXIT"), workflow.index("writer_guard drain"))
        self.assertLess(workflow.index("writer_guard commit"), workflow.rindex("writer_guard restore"))
        guard = (REPO_ROOT / "Data/Engine/K3s/cluster/conversion_writers.py").read_text()
        self.assertIn('wait_for(lambda: workers_ready(state["workers"]), 300', guard)

    def test_root_cluster_workflow_uses_scoped_pinned_git_revision(self):
        workflow = (
            REPO_ROOT / "Data/Engine/K3s/cluster/cluster-node-workflow.sh"
        ).read_text(encoding="utf-8")
        self.assertIn(
            'git -c "safe.directory=${repo_root}" -C "${repo_root}" rev-parse "${baseline_revision}^{commit}"',
            workflow,
        )
        self.assertIn("Pinned cluster baseline SHA required.", workflow)
        self.assertIn('[[ "${revision}" == "${baseline_revision}" ]]', workflow)
        self.assertNotIn("git config --global", workflow)

    def test_cluster_controller_passes_recorded_baseline_to_enrollment(self):
        controller = (
            REPO_ROOT
            / "Data/Engine/Containers/api-backend/cmd/api-backend/cluster_controller.go"
        ).read_text(encoding="utf-8")
        manager = (
            REPO_ROOT
            / "Data/Engine/Containers/api-backend/cmd/borealis-node-manager/main.go"
        ).read_text(encoding="utf-8")
        self.assertIn(
            '"--target-sha", cleanText(operation.Payload["baseline_sha"])',
            controller,
        )
        self.assertIn('"BOREALIS_CLUSTER_BASELINE_SHA="+baselineSHA', manager)
        engine = (REPO_ROOT / "Engine.sh").read_text(encoding="utf-8")
        enable = engine.split("cluster_enable_engine() {", 1)[1].split("ensure_cluster_node_host_dependencies()", 1)[0]
        self.assertLess(enable.index('cluster-node-workflow.sh" enable'),
                        enable.index("ensure_cluster_controller_baseline after-handoff"))

    def test_cluster_redeploy_refreshes_host_node_manager_after_candidate_exists(self):
        engine = (REPO_ROOT / "Engine.sh").read_text(encoding="utf-8")
        function_start = engine.index("cluster_node_redeploy() {")
        function_end = engine.index("\nrender_cluster_schema_phase_job_manifest()", function_start)
        function = engine[function_start:function_end]
        reconcile = function.index('python3 "${K3S_CLUSTER_ASSET_DIR}/reconcile-node-workloads.py"')
        refresh = function.index(
            'schedule_borealis_node_manager_refresh "${CLUSTER_TARGET_REVISION}"'
        )
        self.assertLess(reconcile, refresh)
        self.assertIn('"${staged_binary}" activate-update', engine)
        self.assertIn('--source-root "${SCRIPT_DIR}"', engine)
        self.assertIn("--on-active=5s", engine)
        self.assertNotIn('/bin/sh -c', engine[engine.index("schedule_borealis_node_manager_refresh() {"):function_start])

    def test_prepared_redeploy_uses_published_images_and_hydrates_runtime(self):
        roles = "api-backend borealis-operator job-scheduler postgres-db remote-desktop-guacd site-worker traefik-edge webui-frontend wireguard-tunnel".split()
        revision = "d" * 40
        services, listing, content = {}, [], []
        for role in roles:
            digest = "sha256:" + hashlib.sha256(role.encode()).hexdigest()
            repository = "borealis-engine/" + role
            image = "docker.io/" + repository + "@" + digest
            tag = "docker.io/" + repository + ":release-" + revision
            services[role] = {"image": image, "archive_reference": tag, "manifest_digest": digest}
            listing.append(f"{image} type {digest}")
            content.append(f"{digest} containerd.io/distribution.source.docker.io={repository}")
        for channel in ("stable", "development"):
            with self.subTest(channel=channel), tempfile.TemporaryDirectory() as directory:
                root = pathlib.Path(directory)
                manifest = {"source_sha": revision, "release": "2026.12.1", "services": services}
                if channel == "development":
                    manifest.update(channel=channel, release="dev-" + "a" * 64)
                raw = json.dumps(manifest).encode()
                path = root / "Engine/Deploy/image-manifest.json"
                path.parent.mkdir(parents=True)
                path.write_bytes(raw)
                (root / "images").write_text("\n".join(listing))
                (root / "content").write_text("\n".join(content))
                workflow = root / "cluster-node-workflow.sh"
                workflow.write_text('#!/bin/bash\n[[ "$1" == redeploy && "$BOREALIS_CLUSTER_API_IMAGE" == "$TEST_API_IMAGE" ]]\n')
                workflow.chmod(0o755)
                env = {"TEST_DIRECTORY": directory, "TEST_REVISION": revision,
                       "TEST_API_IMAGE": services["api-backend"]["image"], "TEST_DIGEST": hashlib.sha256(raw).hexdigest()}
                script = r'''
SCRIPT_DIR="$TEST_DIRECTORY"
IMAGE_MANIFEST="$SCRIPT_DIR/Engine/Deploy/image-manifest.json"
CLUSTER_STAGED_REVISION_FILE="$TEST_DIRECTORY/missing"
K3S_CLUSTER_ASSET_DIR="$TEST_DIRECTORY"
BOREALIS_CLUSTER_DEPLOYMENT_MODE=candidate
BOREALIS_CLUSTER_NODE_NAME=borealis-node-02
K3S_KUBECONFIG="$IMAGE_MANIFEST"
git() { [[ "$*" == *"rev-parse HEAD" ]] && echo "$TEST_REVISION"; }
k3s_cluster_installed() { return 0; }
k3s_kubectl() {
  [[ "$*" == "-n borealis get borealiscluster/borealis -o jsonpath="* ]] || return 81
  echo observed >> "$TEST_DIRECTORY/reads"
  case "${!#}" in
    'jsonpath={.spec.activeSize}') printf '%s' "${TEST_STATE%%:*}" ;;
    'jsonpath={.spec.activeSize}:{.spec.desiredSize}:{.spec.baselineSHA}') printf '%s' "$TEST_STATE" ;;
    *) return 82 ;;
  esac
  return "${TEST_EXIT:-0}"
}
if [[ -n "${ORDINARY:-}" ]]; then
  CLUSTER_TARGET_REVISION="$TEST_REVISION"
  validate_cluster_node_revision "$ORDINARY"
  exit 0
fi
ensure_gum_bootstrap() { exit 61; }
sync_and_reexec_if_needed() { exit 62; }
stage_cluster_node_revision_images() { exit 63; }
schedule_borealis_node_manager_refresh() { exit 64; }
prepare_cluster_node_runtime() { echo hydrated; }
k3s_ctr() {
  case "$*" in "images ls") cat "$TEST_DIRECTORY/images";; "content ls") cat "$TEST_DIRECTORY/content";; *) exit 65;; esac
}
python3() {
  if [[ "$1" == "$TEST_DIRECTORY/reconcile-node-workloads.py" ]]; then
    [[ "$*" == *"--image-manifest $IMAGE_MANIFEST --admission --candidate" ]] && echo reconciled
  else
    command python3 "$@"
  fi
}
main --cluster-node-redeploy --revision "$TEST_REVISION" "$TEST_DIGEST"
'''
                # The replacement already has three voters but only two admitted
                # applications. Exercise the real node revision and mode guards.
                reads = root / "reads"
                for active in (1, 3, 2):
                    reads.write_text("")
                    env["TEST_STATE"] = f"{active}:3:{revision}"
                    result = self.run_engine_library(script, extra_env=env)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(result.stdout.splitlines(), ["hydrated", "reconciled"])
                    self.assertEqual(reads.read_text().splitlines(), ["observed"])
                if channel == "development":
                    # The protected manager checked the journal-bound files.
                    # The original singleton has no peer list to hydrate.
                    result = self.run_engine_library(script, extra_env={**env, "TEST_STATE": f"1:1:{revision}",
                                                                       "BOREALIS_C2_PREPARED_MEMBER": "verified-selector"})
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(result.stdout.splitlines(), ["reconciled"])
                for changes in ({"TEST_STATE": "2:1:" + revision}, {"TEST_STATE": "2:3:" + "a" * 40},
                                {"TEST_STATE": "2:3:"}, {"TEST_STATE": "2"}, {"TEST_STATE": "0:3:" + revision},
                                {"TEST_EXIT": "1"}, {"ORDINARY": "image staging"}, {"ORDINARY": "redeploy"}):
                    with self.subTest(rejection=changes):
                        result = self.run_engine_library(script, extra_env={**env, **changes})
                        self.assertNotEqual(result.returncode, 0)
                        self.assertNotIn("hydrated", result.stdout)
                        self.assertIn("requires enabled Borealis cluster", result.stderr)
                path.write_bytes(raw + b" ")
                result = self.run_engine_library(script, extra_env=env)
                self.assertNotEqual(result.returncode, 0)
                self.assertNotIn("hydrated", result.stdout)
                self.assertIn("Prepared image manifest changed", result.stderr)
                path.write_bytes(raw)
                (root / "images").write_text(listing[0].rsplit(" ", 1)[0] + " sha256:" + "0" * 64)
                result = self.run_engine_library(script, extra_env=env)
                self.assertNotEqual(result.returncode, 0)
                self.assertNotIn("hydrated", result.stdout)
                self.assertIn("conflicts with an existing digest reference", result.stderr)

    def test_development_refresh_selects_packaged_helper_even_with_matching_marker(self):
        # Exercise the real dispatcher and hash a running executable. Only the
        # privileged service/socket and marker operations are simulated.
        script = r"""
revision="$(git rev-parse HEAD)"
BOREALIS_NODE_MANAGER_BINARY="$(readlink /proc/$$/exe)"
BOREALIS_CLUSTER_SNAPSHOT_CANDIDATE="dev-$(printf '%064d' 1)"
BOREALIS_CLUSTER_SNAPSHOT_MANAGER_SHA256="$(sha256sum "$BOREALIS_NODE_MANAGER_BINARY" | cut -d' ' -f1)"
marker="$revision"
run_privileged() {
  case "$1" in
    cat) printf '%s\n' "$marker";;
    systemctl) case "$*" in *MainPID*) echo "$$";; *NeedDaemonReload*) echo no;; *) return 0;; esac;;
    cmp) return 0;;
    test) if [[ "$2" == -S ]]; then return 0; fi; command test "${@:2}";;
    systemd-run) printf '%s\n' "$*";;
    *) "$@";;
  esac
}
record_borealis_node_manager_revision() { echo "record $1"; }
schedule_borealis_node_manager_refresh "$revision"
marker=older
schedule_borealis_node_manager_refresh "$revision"
marker="$revision"
BOREALIS_CLUSTER_SNAPSHOT_MANAGER_SHA256="$(printf '%064d' 0)"
schedule_borealis_node_manager_refresh "$revision"
"""
        result = self.run_engine_library(script)
        self.assertEqual(result.returncode, 0, result.stderr)
        outputs = result.stdout.strip().splitlines()
        self.assertEqual(len(outputs), 2, outputs)
        self.assertTrue(outputs[0].startswith("record "))
        self.assertIn("--development-candidate dev-", outputs[1])
        self.assertIn("EnvironmentFile=/etc/borealis/development-catalog.env", outputs[1])
        self.assertNotIn("api-backend/dist", outputs[1])

    def test_pair_approval_notifies_every_joiner(self):
        store = (
            REPO_ROOT
            / "Data/Engine/Containers/api-backend/cmd/api-backend/server_cluster_store.go"
        ).read_text(encoding="utf-8")
        self.assertIn("for _, approvedAdmissionID := range ids", store)
        self.assertIn(
            "insertClusterEvent(ctx, tx, operationID, approvedAdmissionID",
            store,
        )


if __name__ == "__main__":
    unittest.main()
