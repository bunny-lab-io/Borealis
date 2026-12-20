import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


SCRIPT = Path(__file__).resolve().parents[2] / "Data/Engine/K3s/cluster/run-probe-conformance.sh"
EVENTS = """initial container-started
initial startup-probe:success
initial liveness-probe:failure
initial received-SIGTERM
replacement container-started
""" + "replacement startup-probe:failure\n" * 5 + "replacement received-SIGTERM\n"

K3S = r"""#!/bin/bash
set -eu
case "$*" in
    --version) echo 'k3s version v1.36.3+k3s1' ;;
    'kubectl get node/'*|'kubectl create namespace '*|'kubectl delete namespace '*) ;;
    *' apply -f -') cat >/dev/null ;;
    *' wait '*restartCount*) test "$MODE" != timeout ;;
    *' wait '*started*) ;;
    *' exec '*'/state/fail-liveness') ;;
    *' logs '*)
        echo read >>"$READS"
        if [[ "$MODE" == tenth && $(wc -l <"$READS") -eq 10 ]]; then exit 1; fi
        printf '%s' "$EVENTS"
        ;;
    *' get pod '*restartCount*) echo "$STATUS" ;;
    *' get pod '*containerID*) echo initial-id ;;
    *) echo "unexpected command" >&2; exit 2 ;;
esac
"""


class ProbeConformance(unittest.TestCase):
    def run_probe(self, events=EVENTS, status="2 observer-id", mode="normal", success=False):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            for name, source in (("k3s", K3S), ("sleep", "#!/bin/sh\nexit 0\n")):
                (root / name).write_text(source)
                (root / name).chmod(0o755)
            result = root / "result"
            result.write_text("stale")
            reads = root / "reads"
            env = dict(os.environ, PATH=d + ":" + os.environ["PATH"], STATUS=status, MODE=mode,
                       READS=str(reads), BOREALIS_K3S_PROBE_CONFORMANCE_FILE=str(result),
                       EVENTS="".join("2026-12-20T02:42:01Z " + e + "\n" for e in events.splitlines()))
            proc = subprocess.run(["bash", str(SCRIPT)], env=env, capture_output=True, text=True, timeout=15)
            if success:
                self.assertEqual(proc.returncode, 0, proc.stderr)
                self.assertEqual(json.loads(result.read_text())["trials"], 10)
                self.assertEqual(len(reads.read_text().splitlines()), 10)
            else:
                self.assertNotEqual(proc.returncode, 0)
                self.assertIn("failed on trial", proc.stderr)
                self.assertFalse(result.exists())
                if mode == "tenth":
                    self.assertIn("trial 10/10", proc.stderr)

    def test_delayed_read_after_replacement_stops(self):
        self.run_probe(success=True)
        self.run_probe(EVENTS.replace("initial liveness", "initial liveness-probe:success\ninitial liveness"), success=True)

    def test_reject_incomplete_or_contradictory_history(self):
        for events in ("", EVENTS.replace("replacement startup-probe:failure\n", "", 1),
                       EVENTS.replace("replacement startup", "replacement liveness-probe:success\nreplacement startup", 1),
                       EVENTS + "replacement container-started\n", EVENTS.replace("initial liveness", "initial startup")):
            with self.subTest(events=events):
                self.run_probe(events)
        for status in ("2 initial-id", "3 observer-id", "1 observer-id", "2"):
            with self.subTest(status=status):
                self.run_probe(status=status)
        self.run_probe(mode="timeout")
        self.run_probe(mode="tenth")
