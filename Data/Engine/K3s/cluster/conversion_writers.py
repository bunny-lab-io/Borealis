"""Bounded writer handoff for standalone cluster conversion. Run on the original Engine."""
import base64
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlsplit

NAMESPACE = os.environ.get("BOREALIS_K3S_NAMESPACE", "borealis")
WRITERS = ("api-backend", "borealis-operator", "job-scheduler", "borealis-cluster-controller")
WORKER = "site-worker"
NAME = "app.kubernetes.io/name"
MANAGER = "app.kubernetes.io/managed-by"
SOURCE = "postgres-db"
TARGET = "borealis-postgres-rw"


def require(ok, message):
    if not ok:
        raise RuntimeError(message)


def terminal(pod):
    """Only concede a historical execution when every container has really exited."""
    if not pod.get("metadata", {}).get("uid"):
        return False
    status = pod.get("status") or {}
    if pod.get("metadata", {}).get("deletionTimestamp") or status.get("phase") not in ("Succeeded", "Failed"):
        return False
    spec = pod.get("spec") or {}
    if not spec.get("containers"):
        return False
    for prefix in ("", "init", "ephemeral"):
        names = [c["name"] for c in spec.get(prefix + "Containers" if prefix else "containers", [])]
        states = status.get(prefix + "ContainerStatuses" if prefix else "containerStatuses", [])
        if sorted(names) != sorted(c["name"] for c in states):
            return False
        for c in states:
            state = c.get("state") or {}
            if c.get("ready") is not False or set(state) != {"terminated"}:
                return False
            ended = state["terminated"] or {}
            if not ended.get("finishedAt") or type(ended.get("exitCode")) is not int:
                return False
    return True


def run(*args, data=None, timeout=25):
    # Neither argv, output nor stderr belongs in diagnostics (may contain credentials).
    try:
        return subprocess.run(["k3s", "kubectl", "-n", NAMESPACE, *args], check=True,
                              input=data, capture_output=True, text=True, timeout=timeout).stdout
    except (subprocess.SubprocessError, OSError):
        raise RuntimeError(f"kubectl {args[0]} {args[1]} failed or timed out") from None


def get(resource, *args):
    for attempt in range(3):
        try:
            obj = json.loads(run("get", resource, *args, "-o", "json", "--request-timeout=10s"))
            require(isinstance(obj, dict), f"{resource}: invalid response")
            return obj
        except (RuntimeError, ValueError):
            if attempt == 2:
                raise
            time.sleep(1 + attempt)


def items(resource, *args):
    response = get(resource, *args)
    require(isinstance(response.get("items"), list) and not response.get("metadata", {}).get("continue"),
            f"{resource}: incomplete listing")
    return response["items"]


def wait_for(check, timeout, reason):
    deadline = time.monotonic() + timeout
    while not check():
        if time.monotonic() >= deadline:
            raise RuntimeError(reason)
        time.sleep(2)


def executions(selector):
    return [p for p in items("pods", "-l", selector) if not terminal(p)]


def wait_stopped(selector, timeout):
    wait_for(lambda: not executions(selector), timeout, f"{selector}: writer still active or uncertain")


def identity(obj):
    meta = obj["metadata"]
    require(meta.get("uid") and not meta.get("deletionTimestamp"), f"{meta['name']}: uncertain ownership")
    return meta["uid"]


def capture(obj):
    count = obj["spec"]["replicas"]
    require(type(count) is int and count >= 0, "Invalid replica count")
    return dict(uid=identity(obj), replicas=count, generation=obj["metadata"]["generation"])


def scale(resource, original, count):
    """CAS against a specific controller generation. Reconcile an uncertain reply once."""
    current = capture(get(resource))
    require(current["uid"] == original["uid"], f"{resource}: owner changed")
    if current["replicas"] == count:
        require(current["generation"] in (original["generation"], original["generation"] + (2 if count else 1)),
                f"{resource}: unexpected generation")
        return
    require((current == original and count == 0) or
            (current["generation"] == original["generation"] + 1 and current["replicas"] == 0
             and count == original["replicas"]), f"{resource}: conflicting change")
    patch = [{"op": "test", "path": "/metadata/uid", "value": current["uid"]},
             {"op": "test", "path": "/metadata/generation", "value": current["generation"]},
             {"op": "test", "path": "/spec/replicas", "value": current["replicas"]},
             {"op": "replace", "path": "/spec/replicas", "value": count}]
    try:
        run("patch", resource, "--type=json", "-p", json.dumps(patch))
    except RuntimeError:
        print(f"{resource}: uncertain scale response, reconciling", file=sys.stderr)
    require(capture(get(resource)) == dict(current, generation=current["generation"] + 1, replicas=count),
            f"{resource}: desired replica count {count} not established")


def ready(obj):
    return not obj["metadata"].get("deletionTimestamp") and any(
        c["type"] == "Ready" and c["status"] == "True" for c in obj["status"].get("conditions", []))


def verify_deployment(name, original):
    resource = "deployment/" + name
    run("rollout", "status", resource, "--timeout=5m", timeout=315)
    verify_ready_replicas(get(resource), name, original)


def verify_ready_replicas(obj, name, original):
    resource = "deployment/" + name
    status = obj["status"]
    require(identity(obj) == original["uid"] and obj["spec"]["replicas"] == original["replicas"]
            and status.get("observedGeneration") == obj["metadata"]["generation"]
            and all(status.get(k, 0) == original["replicas"] for k in
                    ("readyReplicas", "updatedReplicas", "availableReplicas", "replicas")),
            f"{resource}: restoration not ready")


def endpoint(service):
    endpoints = [e for s in items("endpointslices", "-l", "kubernetes.io/service-name=" + service)
                 for e in s.get("endpoints", []) if e["conditions"].get("ready") is True]
    require(len(endpoints) == 1 and not endpoints[0]["conditions"].get("terminating"),
            f"{service}: ambiguous or missing ready endpoint")
    ref = endpoints[0]["targetRef"]
    require(ref["kind"] == "Pod" and ref["namespace"] == NAMESPACE, f"{service}: invalid endpoint")
    return ref


def verify_settings(root, service):
    key = "BOREALIS_DATABASE_URL"
    urls = [line.split("=", 1)[1] for line in (root / "Engine/Deploy/runtime.env").read_text().splitlines()
            if line.startswith(key + "=")]
    require(len(urls) == 1 and urlsplit(urls[0]).hostname in (service, f"{service}.{NAMESPACE}.svc"),
            "Unexpected installed database route")
    for name in ("api-backend", "job-scheduler", WORKER):
        secret = get("secret/borealis-" + name + "-runtime-env")
        identity(secret)
        require(base64.b64decode(secret["data"][key], validate=True) == urls[0].encode(),
                f"{name}: database route differs from host")


def verify_route(root, service, *, checkpoint=None):
    verify_settings(root, service)
    ref = endpoint(service)
    pod = get("pod/" + ref["name"])
    require(identity(pod) == ref["uid"] and ready(pod), f"{service}: database pod not ready")
    sts = get("statefulset/postgres-db")
    if service == SOURCE:
        require(sts["spec"]["replicas"] == 1 and ref["name"] == "postgres-db-0"
                and any(o.get("controller") and o["uid"] == identity(sts) for o in pod["metadata"]["ownerReferences"]),
                "Standalone PostgreSQL owner changed")
    else:
        cluster = get("clusters.postgresql.cnpg.io/borealis-postgres")
        require(sts["spec"]["replicas"] == 0 and not executions(NAME + "=postgres-db")
                and ref["name"] == cluster["status"]["currentPrimary"]
                and any(o["uid"] == identity(cluster) for o in pod["metadata"]["ownerReferences"]),
                "PostgreSQL cutover incomplete")
        if checkpoint is not None:
            # A restarted primary may have a new Pod UID. Bind the database
            # owner, original stopped controller and current conversion instead.
            require(identity(sts) == checkpoint["postgres"]["uid"]
                    and identity(cluster) == checkpoint["cluster"],
                    "Converted database ownership changed")
            operation, attempt = active_owner(ref["name"]).rsplit(":", 1)
            original, previous = checkpoint["owner"].rsplit(":", 1)
            require(operation == original and int(attempt) >= int(previous),
                    "Converted database has a different active operation")
    return ref["uid"]


def sql(query, primary=None):
    command = (["exec", "-i", primary, "-c", "postgres", "--", "psql", "-XAtq", "-d", "borealis",
                "-v", "ON_ERROR_STOP=1"] if primary else
               ["exec", "-i", "postgres-db-0", "-c", "postgres-db", "--", "sh", "-c",
                'exec psql -XAtq -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"'])
    return run(*command, data="BEGIN READ ONLY;\n" + query + ";\nCOMMIT;\n").strip()


def active_owner(primary=None):
    owner = sql("""SELECT o.id || ':' || o.attempt FROM engine.cluster_state s
                   JOIN engine.cluster_operations o ON o.id=s.active_operation_id
                   WHERE s.id=1 AND s.enabled=0 AND o.kind='cluster_enable' AND o.state='running'
                     AND o.current_step='apply_cluster_foundation' AND NOT pg_is_in_recovery()""", primary)
    require(owner and "\n" not in owner, "No exclusive conversion authority")
    return owner


def verify_failed_action(operation):
    nodes = items("nodes")
    require(len(nodes) == 1 and ready(nodes[0]), "Expected one ready original Engine")
    jobs = items("jobs", "-l", NAME + "=borealis-node-action")
    require(len(jobs) == 1 and jobs[0]["metadata"]["labels"]["borealis.io/operation-id"] == operation
            and not jobs[0]["status"].get("active") and not jobs[0]["status"].get("terminating")
            and any(c["type"] == "Failed" and c["status"] == "True" for c in jobs[0]["status"]["conditions"])
            and not executions(NAME + "=borealis-node-action"), "Conversion execution not settled")


def verify_empty_target():
    primary = endpoint(TARGET)
    cluster = get("clusters.postgresql.cnpg.io/borealis-postgres")
    pod = get("pod/" + primary["name"])
    require(cluster["spec"]["instances"] == 1 and cluster["status"]["currentPrimary"] == primary["name"]
            and identity(pod) == primary["uid"] and ready(pod)
            and any(ref.get("controller") and ref["uid"] == identity(cluster)
                    for ref in pod["metadata"]["ownerReferences"]),
            "Unverified CNPG primary")
    require(sql("SELECT to_regnamespace('engine') IS NULL AND NOT pg_is_in_recovery()"
                " AND NOT EXISTS (SELECT FROM pg_stat_user_tables)", primary["name"]) == "t",
            "CNPG may already contain application data")


def verify_failed_source(operation, db_id):
    result = sql("""SELECT o.id || ':' || p.system_identifier FROM engine.cluster_state s
                    JOIN engine.cluster_operations o ON o.kind='cluster_enable'
                    CROSS JOIN pg_control_system() p
                    WHERE s.id=1 AND s.enabled=0 AND s.active_size=1 AND s.desired_size=1
                      AND coalesce(s.active_operation_id,'')='' AND s.hmr_state='inactive'
                      AND o.state='failed' AND o.current_step='apply_cluster_foundation'
                      AND o.attempt=1 AND o.finished_at IS NOT NULL AND NOT pg_is_in_recovery()
                      AND NOT EXISTS (SELECT FROM engine.cluster_operations WHERE state NOT IN ('failed','cancelled','succeeded'))
                      AND NOT EXISTS (SELECT FROM engine.activity_history WHERE finished_at IS NULL)
                      AND NOT EXISTS (SELECT FROM engine.job_scheduler_workers WHERE claimed_count<>0)
                      AND NOT EXISTS (SELECT FROM engine.job_scheduler_work_items
                                      WHERE status NOT IN ('succeeded','failed','cancelled','agent_result_committed'))
                      AND NOT EXISTS (SELECT FROM pg_prepared_xacts)""")
    require(result == operation + ":" + db_id, "Standalone authority or failed operation differs")


def stopped_api(root, operation, uid, db_id):
    """Only the initial, failed, pre-dump conversion of an unconverted single Engine."""
    require(not any((root / "Engine/Backups/ClusterMigration").iterdir()), "Migration artifacts exist")
    verify_failed_action(operation)
    verify_empty_target()
    source = verify_route(root, SOURCE)
    api = get("deployment/api-backend")
    current = capture(api)
    annotations = api["metadata"]["annotations"]
    applied = json.loads(annotations["kubectl.kubernetes.io/last-applied-configuration"])
    bridge = "borealis.io/bridge-config-hash"
    template = api["spec"]["template"]
    original = applied["spec"]["template"]
    require(current == dict(uid=uid, generation=2, replicas=0) and applied["spec"]["replicas"] == 1
            and annotations[bridge] == template["metadata"]["annotations"][bridge]
            == original["metadata"]["annotations"][bridge]
            and template["spec"]["containers"][0]["image"] == original["spec"]["containers"][0]["image"]
            and not executions(NAME + "=api-backend"), "Original API scale or template not established")
    for name in WRITERS[1:]:
        obj = get("deployment/" + name)
        require(obj["spec"]["replicas"] > 0 and obj["status"]["readyReplicas"] == obj["spec"]["replicas"],
                f"{name}: not an API-only interruption")
    verify_failed_source(operation, db_id)
    return dict(current, replicas=1, generation=1), source


def recover_api(root, operation, uid, db_id, apply=False):
    original, source = stopped_api(root, operation, uid, db_id)
    print("Verified failed pre-import conversion", operation, "API owner", uid, flush=True)
    if apply:
        scale("deployment/api-backend", original, 1)
        verify_deployment("api-backend", original)
        require(verify_route(root, SOURCE) == source, "Standalone route changed")
        ref = endpoint("api-backend")
        require(any(identity(p) == ref["uid"] and ready(p) for p in executions(NAME + "=api-backend")),
                "Restored API endpoint not ready")
        print("Original API ready on standalone authority. Conversion remains failed.")



def worker_binding(pod):
    labels = pod["metadata"]["labels"]
    require(labels.get(MANAGER) == "borealis-operator" and labels.get("borealis.io/site-id")
            and labels.get("borealis.io/worker-guid"), "Unexpected Site Worker owner")
    return [labels["borealis.io/site-id"], labels["borealis.io/worker-guid"]]


def stop_workers(original):
    # Never issue a collection delete. A name can be reused between observation and delete.
    selector = NAME + "=" + WORKER
    for p in executions(selector):
        meta = p["metadata"]
        if meta.get("deletionTimestamp"):
            continue
        name = meta["name"]
        require(original.get(name) == [identity(p), *worker_binding(p)], "Worker changed during drain")
        options = {"apiVersion": "v1", "kind": "DeleteOptions",
                   "preconditions": {"uid": identity(p), "resourceVersion": meta["resourceVersion"]}}
        try:
            run("delete", f"--raw=/api/v1/namespaces/{NAMESPACE}/pods/{name}", "-f", "-",
                data=json.dumps(options))
        except RuntimeError:
            # Wait on actual execution even after a lost response; never replay a delete.
            print(f"{name}: uncertain Worker drain, checking execution", file=sys.stderr)
    wait_stopped(selector, 300)


def workers_ready(original):
    live = {p["metadata"]["name"]: p for p in executions(NAME + "=" + WORKER)}
    for name, binding in original.items():
        if name not in live or not ready(live[name]):
            return False
        require(worker_binding(live[name]) == binding[1:], f"{name}: restored Worker identity differs")
    return True


def save(path, state, phase):
    state["phase"] = phase
    with tempfile.NamedTemporaryFile(mode="w", dir=path.parent, delete=False) as f:
        json.dump(state, f)
        f.flush()
        os.fsync(f.fileno())
    os.replace(f.name, path)
    fd = os.open(path.parent, os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)
    print(f"Conversion {state['owner']} {phase}", file=sys.stderr)


def capture_writers(root):
    owner = active_owner()
    source = verify_route(root, SOURCE)
    deployments = {d["metadata"]["name"]: capture(d) for d in items("deployments")
                   if d["metadata"]["name"] in WRITERS}
    require(set(deployments) == set(WRITERS) and deployments["api-backend"]["replicas"] > 0,
            "Original writer replica inventory incomplete")
    workers = {p["metadata"]["name"]: [identity(p), *worker_binding(p)] for p in executions(NAME + "=" + WORKER)}
    return dict(owner=owner, source=source, deployments=deployments, workers=workers,
                postgres=capture(get("statefulset/postgres-db")))


def ensure_source(root, state):
    require(verify_route(root, SOURCE) == state["source"] and active_owner() == state["owner"],
            "Standalone database authority changed")


def drained(state):
    # Fence a concurrent scale-up, including one whose new Pod has not appeared yet.
    observed = {d["metadata"]["name"]: capture(d) for d in items("deployments")
                if d["metadata"]["name"] in WRITERS}
    for name, orig in state["deployments"].items():
        expected = dict(orig, replicas=0, generation=orig["generation"] + int(orig["replicas"] > 0))
        require(observed.get(name) == expected, f"{name}: drain ownership changed")
    selector = NAME + " in (" + ",".join((*WRITERS, WORKER)) + ")"
    require(not executions(selector), "Database writers not quiescent")


def drain(root, state):
    ensure_source(root, state)
    for name in WRITERS:
        print(f"Stopping {name}", file=sys.stderr)
        scale("deployment/" + name, state["deployments"][name], 0)
        wait_stopped(NAME + "=" + name, 180)
    stop_workers(state["workers"])
    drained(state)


def restore(root, state):
    require(set(state["deployments"]) == set(WRITERS), "Incomplete writer recovery record")
    if state["phase"] == "switching":
        # No acknowledged switch: only resume if observations prove one end of the transition.
        state["phase"] = "draining" if get("statefulset/postgres-db")["spec"]["replicas"] == 1 else "cutover"
    if state["phase"] == "draining":
        ensure_source(root, state)
        service = SOURCE
    else:
        # Once any route may have changed, only the committed destination is safe.
        require(state["phase"] == "cutover" and verify_route(root, TARGET) == state["target"],
                "Unsettled database cutover; writers held for reconciliation")
        service = TARGET
        require(active_owner(endpoint(TARGET)["name"]) == state["owner"], "Imported execution authority differs")
    errors = []
    for name, original in state["deployments"].items():
        try:
            scale("deployment/" + name, original, original["replicas"])
        except (RuntimeError, KeyError, ValueError) as exc:
            errors.append(f"{name}: {exc}")
    for name, original in state["deployments"].items():
        try:
            verify_deployment(name, original)
        except (RuntimeError, KeyError, ValueError) as exc:
            errors.append(f"{name}: {exc}")
    require(not errors, "Writer restoration failed: " + "; ".join(errors))
    if state["workers"]:
        wait_for(lambda: workers_ready(state["workers"]), 300, "Site Workers not restored")
    require(verify_route(root, service) == state["source" if service == SOURCE else "target"],
            "Restored database route changed")
    if service == SOURCE:
        # The intent to switch did not commit. Source authority was verified
        # before and after restoring the original writer counts.
        state.pop("cluster", None)


def verify_untouched_drain(root, state):
    """The exclusive writer lock is held. No effects may be adopted or compensated here."""
    path = root / "Engine/Backups/ClusterMigration"
    require(state["phase"] == "draining" and not state.get("cluster") and not state.get("target")
            and {p.name for p in path.iterdir()} == {"writers.json", "writers.lock"},
            "Cannot establish a pre-dump drain")
    require(state["workers"] == {} and not executions(NAME + "=" + WORKER),
            "Site Worker execution requires reconciliation")
    require(set(state["deployments"]) == set(WRITERS), "Incomplete writer recovery record")
    for name, original in state["deployments"].items():
        obj = get("deployment/" + name)
        require(original["replicas"] > 0 and capture(obj) == original, f"{name}: original scale or owner changed")
        verify_ready_replicas(obj, name, original)
    require(capture(get("statefulset/postgres-db")) == state["postgres"]
            and verify_route(root, SOURCE) == state["source"], "Standalone database identity or route changed")
    verify_empty_target()


def retry_untouched_drain(root, state):
    owner = active_owner()
    if owner == state["owner"]:
        return False  # Same attempt still owns normal partial-drain compensation.
    operation, attempt = owner.rsplit(":", 1)
    previous, number = state["owner"].rsplit(":", 1)
    require(operation and operation == previous and int(attempt) > int(number) > 0, "Different or stale conversion owner")
    verify_untouched_drain(root, state)
    require(active_owner() == owner, "Conversion authority changed during reconciliation")
    print(f"Verified unchanged drain {state['owner']} for retry {owner}", file=sys.stderr)
    state["owner"] = owner
    return True


def settle_untouched_drain(root, operation, db_id, expected_digest, apply=False):
    """Older installations cannot reconcile this intent on Retry. Only settle an inert local checkpoint."""
    import fcntl
    import hashlib

    path = root / "Engine/Backups/ClusterMigration/writers.json"
    require(not path.is_symlink() and not path.with_suffix(".lock").is_symlink(), "Unexpected writer journal link")
    with open(path.with_suffix(".lock"), "rb") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        raw = path.read_bytes()
        require(hashlib.sha256(raw).hexdigest() == expected_digest, "Writer receipt differs from retained copy")
        state = json.loads(raw)
        require(state["owner"] == operation + ":1", "Not the initial failed conversion")
        verify_failed_action(operation)
        verify_untouched_drain(root, state)
        verify_failed_source(operation, db_id)
        require(path.read_bytes() == raw, "Writer receipt changed during reconciliation")
        print("Verified unchanged original writers and standalone authority", operation, flush=True)
        if apply:
            save(path, state, "restored")
            print("No scale or database change. Conversion remains failed.")


def handoff(root, action, primary=None):
    path = root / "Engine/Backups/ClusterMigration/writers.json"
    state = json.loads(path.read_text()) if path.exists() else None
    if action == "verify":
        require(state and state["phase"] == "restored" and state.get("cluster"),
                "Missing completed database handoff")
        verify_route(root, TARGET, checkpoint=state)
    elif action == "prepare":
        if state and state["phase"] == "draining" and retry_untouched_drain(root, state):
            save(path, state, "draining")
            print("standalone")
            return
        if state and state["phase"] in ("draining", "switching", "cutover"):
            restore(root, state)
            save(path, state, "restored")
        if state and state.get("cluster"):
            require(state["phase"] == "restored", "Unsettled database handoff")
            verify_route(root, TARGET, checkpoint=state)
            print("converted")
            return
        require(get("statefulset/postgres-db")["spec"]["replicas"] == 1,
                "Missing completed database handoff for stopped standalone PostgreSQL")
        state = capture_writers(root)
        save(path, state, "draining")
        print("standalone")
    elif action == "drain":
        require(state["phase"] == "draining", "No shutdown intent")
        drain(root, state)
    elif action == "switch":
        ensure_source(root, state)
        drained(state)
        ref = endpoint(TARGET)
        require(ref["name"] == primary and active_owner(primary) == state["owner"],
                "Import target or copied conversion authority differs")
        state["target"] = ref["uid"]
        state["cluster"] = identity(get("clusters.postgresql.cnpg.io/borealis-postgres"))
        save(path, state, "switching")
    elif action == "commit":
        require(state["phase"] == "switching", "No routing switch intent")
        verify_settings(root, TARGET)
        require(endpoint(TARGET)["uid"] == state["target"], "Destination changed before cutover")
        drained(state)
        scale("statefulset/postgres-db", state["postgres"], 0)
        wait_stopped(NAME + "=postgres-db", 180)
        save(path, state, "cutover")
    elif action == "restore":
        restore(root, state)
        save(path, state, "restored")
    else:
        raise RuntimeError("Invalid conversion phase")


if __name__ == "__main__":
    if len(sys.argv) == 6 and sys.argv[1] == "recover-api" and sys.argv[5] in ("check", "restore"):
        recover_api(Path.cwd(), *sys.argv[2:5], apply=sys.argv[5] == "restore")
    elif len(sys.argv) == 6 and sys.argv[1] == "reconcile-drain" and sys.argv[5] in ("check", "settle"):
        settle_untouched_drain(Path.cwd(), *sys.argv[2:5], apply=sys.argv[5] == "settle")
    elif len(sys.argv) in (2, 3):
        handoff(Path(__file__).resolve().parents[4], *sys.argv[1:])
    else:
        raise SystemExit("Expected recover-api FAILED_OPERATION API_UID DATABASE_SYSTEM_ID check|restore "
                         "or reconcile-drain FAILED_OPERATION DATABASE_SYSTEM_ID WRITER_SHA256 check|settle")
