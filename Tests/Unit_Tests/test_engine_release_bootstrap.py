import hashlib
import json
import os
import pathlib
import pty
import subprocess
import tempfile
import unittest


REPO_ROOT = pathlib.Path(__file__).resolve().parents[2]
RELEASE = "2026.09.1"
SOURCE_SHA = "a" * 40
API_BASE = "https://api.example.test"
REPOSITORY = "bunny-lab-io/Borealis"


def sha256(path: pathlib.Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


class EngineReleaseBootstrapTests(unittest.TestCase):
    def test_release_packaging_avoids_admin_only_settings_api(self):
        workflow = (
            REPO_ROOT / ".github/workflows/publish-engine-release-assets.yml"
        ).read_text(encoding="utf-8")
        self.assertNotIn("repos/${GITHUB_REPOSITORY}/immutable-releases", workflow)
        self.assertIn("gh release view", workflow)
        self.assertIn("--json isDraft,isPrerelease,tagName", workflow)
        self.assertNotIn("--clobber", workflow)

    def run_engine_library(self, script: str):
        env = os.environ.copy()
        env["BOREALIS_ENGINE_LIBRARY_MODE"] = "1"
        env["BOREALIS_TEST_REPO_ROOT"] = str(REPO_ROOT)
        return subprocess.run(
            ["bash", "-c", f'source "$BOREALIS_TEST_REPO_ROOT/Engine.sh"\n{script}'],
            cwd=REPO_ROOT,
            env=env,
            capture_output=True,
            text=True,
            check=False,
        )

    def test_first_install_reviews_settings_before_work_and_only_once(self):
        # Exercise the same shell entry point as a fresh installation. Intercept
        # only the source sync and deployment, which would change the host.
        fixture = r"""
source ./Engine.sh
DEPLOY_DIR="$TEST_DIR"
RUNTIME_ROOT="$TEST_DIR/Engine"
detect_host_vcpu() { echo 16; }
detect_host_memory_mib() { echo 47000; }
ensure_gum_bootstrap() { echo bootstrap; }
sync_and_reexec_if_needed() {
  bash -c 'source ./Engine.sh
    DEPLOY_DIR="$TEST_DIR"
    collect_initial_deployment_inputs prod
    echo "reexec $ENGINE_NETWORK_MODE $BOREALIS_PUBLIC_HOSTNAME $BOREALIS_ACME_EMAIL $BOREALIS_TRAEFIK_TRUSTED_PROXY_IPS $K3S_PEER_CIDRS"'
}
reconcile_install_checkout_owner() { :; }
deploy_engine() { echo deployed; }
main "$@" deploy prod
"""
        cases = [
            ([], "public\nborealis.bunny-lab.io\nops@example.test\n192.168.3.17\n192.168.3.16/30,192.168.3.20\ny\n",
             {}, "reexec public borealis.bunny-lab.io ops@example.test 192.168.3.17 192.168.3.16/30,192.168.3.20/32"),
            (["--network-mode", "local"], "engine.example.test\n\ny\n", {}, "reexec local engine.example.test   "),
            ([], "y\n", {"BOREALIS_ENGINE_NETWORK_MODE": "public", "BOREALIS_PUBLIC_HOSTNAME": "engine.example.test",
                          "BOREALIS_ACME_EMAIL": "", "BOREALIS_TRAEFIK_TRUSTED_PROXY_IPS": "", "BOREALIS_K3S_PEER_CIDRS": ""},
             "reexec public engine.example.test   "),
            (["--network-mode", "local"], "engine.example.test\n\nn\n", {}, None),
            ([], "public\nengine.example.test\nbad-email\n", {}, None),
            ([], "public\nengine.example.test\n\n192.168.3.17/24\n", {}, None),
        ]
        for flags, answers, values, expected in cases:
            with self.subTest(flags=flags, answers=answers), tempfile.TemporaryDirectory() as temp:
                master, slave = pty.openpty()
                try:
                    os.write(master, answers.encode())
                    result = subprocess.run(
                        ["bash", "-c", fixture, "bash", *flags], cwd=REPO_ROOT,
                        env={**os.environ, "TEST_DIR": temp, "BOREALIS_ENGINE_LIBRARY_MODE": "1", **values},
                        stdin=slave, capture_output=True, text=True, timeout=10)
                finally:
                    os.close(master)
                    os.close(slave)
                if expected is None:
                    self.assertNotEqual(result.returncode, 0)
                    self.assertNotIn("bootstrap", result.stdout)
                else:
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertIn(expected, result.stdout)
                    self.assertEqual(result.stderr.count("Start deployment with these settings?"), 1)
                    self.assertIn("deployed", result.stdout)
                    warning = "WARNING: Clusters support up to 3 Engines."
                    self.assertEqual(result.stderr.count(warning), 0 if values else 1)
                    if not values:
                        self.assertIn("requires redeployment.\nCluster peer addresses or CIDRs", result.stderr)
                    if flags or values:
                        self.assertNotIn("Engine network mode (", result.stderr)
                        self.assertNotIn("Let's Encrypt email [", result.stderr)
                        self.assertNotIn("Outer reverse proxy IP/CIDR [", result.stderr)

    def test_unattended_setup_checks_required_input_before_download(self):
        with tempfile.TemporaryDirectory() as temp:
            fixture = f"""
DEPLOY_DIR="{temp}"
RUNTIME_ROOT="{temp}/Engine"
unset BOREALIS_PUBLIC_HOSTNAME
ensure_gum_bootstrap() {{ echo downloading; exit 42; }}
"""
            missing = self.run_engine_library(fixture + "main --network-mode local deploy prod </dev/null")
            self.assertNotEqual(missing.returncode, 0)
            self.assertIn("Engine FQDN is required", missing.stderr)
            self.assertNotIn("downloading", missing.stdout)
            pathlib.Path(temp, "compose.env").write_text(
                "BOREALIS_ENGINE_NETWORK_MODE=public\nBOREALIS_PUBLIC_HOSTNAME=engine.example.test\n"
                "BOREALIS_K3S_PEER_CIDRS=192.168.3.16/30,192.168.3.20/32\n")
            configured = self.run_engine_library(fixture + "main deploy prod </dev/null")
            self.assertEqual(configured.returncode, 42, configured.stderr)
            self.assertIn("Cluster peer access: 192.168.3.16/30,192.168.3.20/32", configured.stderr)
            self.assertNotIn("Start deployment with these settings?", configured.stderr)

    def test_final_deployment_message_survives_dashboard_cleanup(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            env_file = pathlib.Path(temp_dir) / "compose.env"
            url = "https://my-engine.example.test"
            env_file.write_text(f"BOREALIS_PUBLIC_BASE_URL={url}\n")
            fixture = f"""
BOREALIS_PUBLIC_HOSTNAME=my-engine.example.test
COMPOSE_ENV="{env_file}"
RUNTIME_ROOT="{temp_dir}/Engine"
ensure_gum_bootstrap() {{ :; }}
sync_and_reexec_if_needed() {{ :; }}
reconcile_install_checkout_owner() {{ :; }}
dashboard_render() {{ echo dashboard-redrawn; }}
deploy_engine() {{
    DASHBOARD_ACTIVE=1
    DASHBOARD_CURSOR_HIDDEN=1
    log_webui_url
}}
"""
            message = f"Borealis Engine Successfully Deployed: {url}"
            result = self.run_engine_library(fixture + "main --network-mode public deploy prod")
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout.splitlines()[-1], message)
            self.assertEqual(result.stdout.count(message), 1)
            self.assertIn("\x1b[?25h\n" + message, result.stdout)

            for failure in (
                "deploy_engine() { return 17; }",
                'reconcile_install_checkout_owner() { if [[ -n "$DASHBOARD_WEBUI_URL" ]]; then return 17; fi; }',
            ):
                with self.subTest(failure=failure):
                    result = self.run_engine_library(fixture + failure + "\nmain --network-mode public deploy prod")
                    self.assertEqual(result.returncode, 17, result.stderr)
                    self.assertNotIn("Successfully Deployed", result.stdout)

    def test_stable_repo_ref_requires_exact_release_identity(self):
        result = self.run_engine_library(
            "RELEASE_CHANNEL=stable\nREQUESTED_RELEASE=\nREQUESTED_RELEASE_SHA=\nresolve_repo_ref"
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("requires exact --release and --release-sha", result.stderr)

        result = self.run_engine_library(
            f"""
RELEASE_CHANNEL=stable
REQUESTED_RELEASE={RELEASE}
REQUESTED_RELEASE_SHA={SOURCE_SHA}
resolve_repo_ref
printf '%s\\n' "$REPO_REF" "$REPO_CHECKOUT_BRANCH"
"""
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(
            result.stdout.splitlines(),
            [RELEASE, f"borealis-release-{RELEASE}"],
        )

    def test_unstable_repo_ref_requires_explicit_channel(self):
        result = self.run_engine_library(
            "RELEASE_CHANNEL=unstable\nREQUESTED_RELEASE=\nREQUESTED_RELEASE_SHA=\nresolve_repo_ref\nprintf '%s\\n' \"$REPO_REF\""
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.splitlines()[-1], "main")

    def test_stable_repo_sync_verifies_tag_and_checked_out_sha(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            root = pathlib.Path(temp_dir)
            source = root / "source"
            source.mkdir()
            subprocess.run(["git", "init"], cwd=source, check=True, capture_output=True)
            subprocess.run(
                ["git", "config", "user.email", "borealis-tests@example.invalid"],
                cwd=source,
                check=True,
            )
            subprocess.run(
                ["git", "config", "user.name", "Borealis Tests"],
                cwd=source,
                check=True,
            )
            (source / "Engine.sh").write_text("release fixture\n", encoding="utf-8")
            subprocess.run(["git", "add", "Engine.sh"], cwd=source, check=True)
            subprocess.run(
                ["git", "commit", "-m", "release fixture"],
                cwd=source,
                check=True,
                capture_output=True,
            )
            source_sha = subprocess.run(
                ["git", "rev-parse", "HEAD"],
                cwd=source,
                check=True,
                capture_output=True,
                text=True,
            ).stdout.strip()
            subprocess.run(["git", "tag", RELEASE], cwd=source, check=True)

            install = root / "install"
            result = self.run_engine_library(
                f"""
INSTALL_DIR={install}
REPO_URL=file://{source}
RELEASE_CHANNEL=stable
REQUESTED_RELEASE={RELEASE}
REQUESTED_RELEASE_SHA={source_sha}
run_privileged() {{ "$@"; }}
reconcile_install_checkout_owner() {{ :; }}
restore_selinux_context_if_needed() {{ :; }}
sync_repo
git -C "$INSTALL_DIR" rev-parse HEAD
"""
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout.splitlines()[-1], source_sha)
            self.assertEqual(
                subprocess.run(
                    ["git", "-C", str(install), "branch", "--show-current"],
                    check=True,
                    capture_output=True,
                    text=True,
                ).stdout.strip(),
                f"borealis-release-{RELEASE}",
            )

            rc = RELEASE + "-rc.31"
            subprocess.run(["git", "tag", rc], cwd=source, check=True)
            result = self.run_engine_library(f"""
INSTALL_DIR={root / 'rc-install'}
REPO_URL=file://{source}
RELEASE_CHANNEL=qualification
REQUESTED_RELEASE={rc}
REQUESTED_RELEASE_SHA={source_sha}
run_privileged() {{ "$@"; }}
reconcile_install_checkout_owner() {{ :; }}
restore_selinux_context_if_needed() {{ :; }}
sync_repo
git -C "$INSTALL_DIR" rev-parse HEAD
""")
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout.splitlines()[-1], source_sha)

            wrong_sha = "b" * 40
            rejected = self.run_engine_library(
                f"""
INSTALL_DIR={root / 'rejected'}
REPO_URL=file://{source}
RELEASE_CHANNEL=stable
REQUESTED_RELEASE={RELEASE}
REQUESTED_RELEASE_SHA={wrong_sha}
run_privileged() {{ "$@"; }}
reconcile_install_checkout_owner() {{ :; }}
restore_selinux_context_if_needed() {{ :; }}
sync_repo
"""
            )
            self.assertNotEqual(rejected.returncode, 0)
            self.assertIn("expected", rejected.stderr)

    def make_release_fixture(self, root: pathlib.Path, *, immutable=True, release=RELEASE, engine_script=None):
        source = root / "source"
        source.mkdir()
        engine = source / "Engine.sh"
        engine.write_text(
            engine_script or "#!/usr/bin/env bash\nprintf '%s\\n' \"$@\" > \"$BOREALIS_TEST_CAPTURE\"\n",
            encoding="utf-8",
        )
        engine.chmod(0o755)

        artifacts = root / "artifacts"
        subprocess.run(
            [
                "python3",
                str(REPO_ROOT / "Tests/tools/build_engine_release_assets.py"),
                "--release",
                release,
                "--repository",
                REPOSITORY,
                "--source-sha",
                SOURCE_SHA,
                "--engine-script",
                str(engine),
                "--bootstrap-script",
                str(REPO_ROOT / "Install-Engine.sh"),
                "--output-dir",
                str(artifacts),
            ],
            check=True,
            cwd=REPO_ROOT,
        )

        names = (
            "Install-Engine.sh",
            "Engine.sh",
            "borealis-engine-install-manifest.json",
            "SHA256SUMS",
        )
        assets = []
        for asset_id, name in enumerate(names, start=1):
            path = artifacts / name
            assets.append(
                {
                    "name": name,
                    "state": "uploaded",
                    "digest": f"sha256:{sha256(path)}",
                    "url": f"{API_BASE}/repos/{REPOSITORY}/releases/assets/{asset_id}",
                }
            )
        release_json = root / "release.json"
        release_json.write_text(
            json.dumps(
                {
                    "tag_name": release,
                    "draft": False,
                    "prerelease": "-rc." in release,
                    "immutable": immutable,
                    "assets": assets,
                }
            ),
            encoding="utf-8",
        )
        tag_json = root / "tag.json"
        tag_json.write_text(
            json.dumps(
                {
                    "object": {
                        "type": "commit",
                        "sha": SOURCE_SHA,
                        "url": f"{API_BASE}/repos/{REPOSITORY}/git/commits/{SOURCE_SHA}",
                    }
                }
            ),
            encoding="utf-8",
        )

        fake_bin = root / "bin"
        fake_bin.mkdir()
        fake_curl = fake_bin / "curl"
        fake_curl.write_text(
            """#!/usr/bin/env bash
set -eu
url=""
output=""
while (($#)); do
  case "$1" in
    -o) output="$2"; shift 2 ;;
    https://*) url="$1"; shift ;;
    *) shift ;;
  esac
done
case "$url" in
  */releases/tags/*) source="$BOREALIS_TEST_RELEASE_JSON" ;;
  */git/ref/tags/*) source="$BOREALIS_TEST_TAG_JSON" ;;
  */releases/assets/1) source="$BOREALIS_TEST_ARTIFACTS/Install-Engine.sh" ;;
  */releases/assets/2) source="$BOREALIS_TEST_ARTIFACTS/Engine.sh" ;;
  */releases/assets/3) source="$BOREALIS_TEST_ARTIFACTS/borealis-engine-install-manifest.json" ;;
  *) printf 'unexpected curl URL: %s\\n' "$url" >&2; exit 70 ;;
esac
cp "$source" "$output"
""",
            encoding="utf-8",
        )
        fake_curl.chmod(0o755)
        return artifacts, fake_bin, release_json, tag_json

    def invoke_bootstrap(
        self,
        root: pathlib.Path,
        artifacts: pathlib.Path,
        fake_bin: pathlib.Path,
        release_json: pathlib.Path,
        tag_json: pathlib.Path,
        *, version=RELEASE, option="--release", launcher=None,
    ):
        capture = root / "engine-args"
        env = os.environ.copy()
        env.update(
            {
                "PATH": f"{fake_bin}{os.pathsep}{env['PATH']}",
                "BOREALIS_GITHUB_API_BASE_URL": API_BASE,
                "BOREALIS_GITHUB_REPOSITORY": REPOSITORY,
                "BOREALIS_TEST_RELEASE_JSON": str(release_json),
                "BOREALIS_TEST_TAG_JSON": str(tag_json),
                "BOREALIS_TEST_ARTIFACTS": str(artifacts),
                "BOREALIS_TEST_CAPTURE": str(capture),
                "BOREALIS_PUBLIC_HOSTNAME": "engine.example.test",
            }
        )
        result = subprocess.run(
            [
                "bash",
                str(launcher or artifacts / "Install-Engine.sh"),
                option,
                version,
                "--network-mode",
                "local",
                "--install-dir",
                str(root / "install"),
            ],
            cwd=root,
            env=env,
            capture_output=True,
            text=True,
            check=False,
        )
        return result, capture

    def run_bootstrap(self, root: pathlib.Path, *, immutable=True):
        artifacts, fake_bin, release_json, tag_json = self.make_release_fixture(
            root, immutable=immutable
        )
        result, capture = self.invoke_bootstrap(
            root, artifacts, fake_bin, release_json, tag_json
        )
        return result, capture, artifacts

    def test_verified_bootstrap_rejects_legacy_before_source_sync(self):
        # Exercise the verified handoff to the actual launcher with read-only
        # database responses. Trap the first possible host change.
        script = (REPO_ROOT / "Engine.sh").read_text()
        entry = 'if [[ "${BOREALIS_ENGINE_LIBRARY_MODE:-0}" != "1" ]]; then'
        self.assertEqual(script.count(entry), 1)
        script = script.replace(entry, r'''
K3S_KUBECONFIG="$BOREALIS_TEST_TAG_JSON"
k3s_cluster_installed() { return 0; }
k3s_kubectl() {
  case "$*" in
    *"get crd"*) return 0 ;;
    *"SELECT EXISTS"*) return 1 ;;
    *"starts_with(c.relname,"*) echo t ;;
    *) return 99 ;;
  esac
}
for stage in ensure_gum_bootstrap sync_repo run_privileged reconcile_install_checkout_owner; do
  eval "$stage() { touch \"$BOREALIS_TEST_CAPTURE\"; exit 99; }"
done
''' + entry)
        with tempfile.TemporaryDirectory() as temp:
            root = pathlib.Path(temp)
            files = self.make_release_fixture(root, engine_script=script)
            result, capture = self.invoke_bootstrap(root, *files)
            self.assertIn("Verified immutable", result.stdout)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("pre-clustering", result.stderr)
            self.assertFalse(capture.exists())
            self.assertFalse((root / "install").exists())

    def test_verified_bootstrap_passes_exact_identity_to_engine(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            root = pathlib.Path(temp_dir)
            result, capture, artifacts = self.run_bootstrap(root)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn(
                f"Verified immutable Borealis Engine release {RELEASE} at {SOURCE_SHA}.",
                result.stdout,
            )
            self.assertEqual(
                capture.read_text(encoding="utf-8").splitlines(),
                [
                    "--install-dir",
                    str(root / "install"),
                    "--repo-url",
                    "https://github.com/bunny-lab-io/Borealis.git",
                    "--release",
                    RELEASE,
                    "--release-sha",
                    SOURCE_SHA,
                    "--network-mode",
                    "local",
                    "deploy",
                    "prod",
                ],
            )
            manifest = json.loads(
                (artifacts / "borealis-engine-install-manifest.json").read_text(
                    encoding="utf-8"
                )
            )
            self.assertEqual(manifest["source_sha"], SOURCE_SHA)
            self.assertIn("linux-amd64", manifest["supported_platforms"])
            self.assertEqual(
                manifest["assets"]["engine"]["sha256"],
                sha256(artifacts / "Engine.sh"),
            )
            self.assertEqual(
                manifest["assets"]["engine"]["url"],
                f"https://github.com/{REPOSITORY}/releases/download/{RELEASE}/Engine.sh",
            )

    def test_native_rc_verifies_bootstrap_manifest_and_release_channel(self):
        rc = RELEASE + "-rc.31"
        with tempfile.TemporaryDirectory() as temp_dir:
            root = pathlib.Path(temp_dir)
            files = self.make_release_fixture(root, release=rc)
            def install():
                return self.invoke_bootstrap(root, *files, launcher=REPO_ROOT / "Engine.sh",
                                             version=rc, option="--prerelease")
            result, capture = install()
            self.assertEqual(result.returncode, 0, result.stderr)
            args = capture.read_text().splitlines()
            for flag, expected in (("--release-channel", "qualification"), ("--release", rc),
                                   ("--release-sha", SOURCE_SHA), ("--network-mode", "local")):
                self.assertEqual(args[args.index(flag) + 1], expected)
            self.assertEqual(args[-2:], ["deploy", "prod"])
            capture.unlink()
            rejected, _ = self.invoke_bootstrap(root, *files, version=rc)
            self.assertNotEqual(rejected.returncode, 0)
            release_json = files[2]
            payload = json.loads(release_json.read_text())
            for field in ("immutable", "prerelease", "draft"):
                release_json.write_text(json.dumps({**payload, field: not payload[field]}))
                self.assertNotEqual(install()[0].returncode, 0, field)
            release_json.write_text(json.dumps(payload))
            bootstrap = files[0] / "Install-Engine.sh"
            bootstrap.write_bytes(bootstrap.read_bytes() + b"# changed")
            self.assertIn("digest mismatch", install()[0].stderr)
            self.assertFalse(capture.exists())

    def test_native_dev_selector_installs_exact_commit_from_fresh_directory(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            root = pathlib.Path(temp_dir)
            source = root / "source"
            subprocess.run(["git", "init", "-q", str(source)], check=True)
            (source / "Engine.sh").write_text("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$(dirname \"$0\")/deployed-args\"\n")
            (source / "Engine.sh").chmod(0o755)
            subprocess.run(["git", "-C", str(source), "add", "."], check=True)
            subprocess.run(["git", "-C", str(source), "-c", "user.name=fixture", "-c",
                            "user.email=fixture@example.invalid", "commit", "-qm", "fixture"], check=True)
            sha = subprocess.check_output(["git", "-C", str(source), "rev-parse", "HEAD"], text=True).strip()
            result = self.run_engine_library(f"""
ensure_gum_bootstrap() {{ :; }}
run_privileged() {{ "$@"; }}
reconcile_install_checkout_owner() {{ :; }}
restore_selinux_context_if_needed() {{ :; }}
BOREALIS_PUBLIC_HOSTNAME=engine.example.test
main --dev-commit {sha} --network-mode local --repo-url file://{source} --install-dir {root}/install
""")
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(subprocess.check_output(["git", "-C", str(root / "install"),
                                                     "rev-parse", "HEAD"], text=True).strip(), sha)
            self.assertEqual((root / "install/deployed-args").read_text().splitlines(), ["deploy", "prod"])
            # The fixture launcher runs through the same re-exec as a real checkout.
            for unsafe in ("main", "abc123", "dev-" + "1" * 64):
                result = self.run_engine_library(f"main --network-mode local --install-dir {root}/empty --dev-commit {unsafe}")
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse((root / "empty").exists())
            before = (source / "Engine.sh").read_bytes()
            rejected = self.run_engine_library(f"main --network-mode public --install-dir {source} --dev-commit {sha}")
            self.assertIn("empty", rejected.stderr)
            self.assertEqual((source / "Engine.sh").read_bytes(), before)

    def test_bootstrap_rejects_mutable_release(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            result, capture, _ = self.run_bootstrap(
                pathlib.Path(temp_dir), immutable=False
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertFalse(capture.exists())
            self.assertIn("requested GitHub release is not immutable", result.stderr)

    def test_bootstrap_rejects_engine_checksum_mismatch(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            root = pathlib.Path(temp_dir)
            artifacts, fake_bin, release_json, tag_json = self.make_release_fixture(root)
            (artifacts / "Engine.sh").write_text("tampered\n", encoding="utf-8")
            result, _ = self.invoke_bootstrap(
                root, artifacts, fake_bin, release_json, tag_json
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("Engine.sh checksum verification failed", result.stderr)

    def test_bootstrap_rejects_tag_release_mismatch(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            root = pathlib.Path(temp_dir)
            artifacts, fake_bin, release_json, tag_json = self.make_release_fixture(root)
            payload = json.loads(release_json.read_text(encoding="utf-8"))
            payload["tag_name"] = "2026.09.2"
            release_json.write_text(json.dumps(payload), encoding="utf-8")
            result, capture = self.invoke_bootstrap(
                root, artifacts, fake_bin, release_json, tag_json
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertFalse(capture.exists())
            self.assertIn("release tag does not match", result.stderr)

    def test_bootstrap_rejects_unavailable_release_metadata(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            root = pathlib.Path(temp_dir)
            artifacts, fake_bin, release_json, tag_json = self.make_release_fixture(root)
            release_json.unlink()
            result, capture = self.invoke_bootstrap(
                root, artifacts, fake_bin, release_json, tag_json
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertFalse(capture.exists())
            self.assertIn("Cannot read published GitHub release", result.stderr)


if __name__ == "__main__":
    unittest.main()
