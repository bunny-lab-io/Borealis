"""Observe a planned Borealis outage. Never scale, drain, annotate or power off."""
import argparse
from concurrent.futures import FIRST_COMPLETED, ThreadPoolExecutor, wait
import json
import pathlib
import runpy
import subprocess
import sys
import time
from urllib.parse import urlencode

terminal = runpy.run_path(str(pathlib.Path(__file__).with_name("conversion_writers.py")))["terminal"]
DB = "postgres-db"
CNPG = "borealis-postgres"


class Blocked(Exception):
    pass


def require(ok, reason):
    if not ok:
        raise Blocked(reason)


def kube(*args, timeout=12, stdin=None):
    return subprocess.check_output(
        ["k3s", "kubectl", "-n", "borealis", *args], stderr=subprocess.DEVNULL,
        text=True, timeout=timeout, input=stdin,
    )


def get(resource):
    return json.loads(kube("get", resource, "-o", "json"))


def items(resource):
    data = get(resource)
    result = {row["metadata"]["name"]: row for row in data["items"]}
    require(len(result) == len(data["items"]), "duplicate resource identity")
    return result


def uid(row):
    meta = row["metadata"]
    require(meta["uid"] and not meta.get("deletionTimestamp"), "missing or terminating identity")
    return meta["uid"]


def condition(obj, kind, reason=None):
    matches = [c for c in obj["status"]["conditions"] if c["type"] == kind]
    return len(matches) == 1 and matches[0]["status"] == "True" and (
        reason is None or matches[0].get("reason") == reason)


def database(nodes, sts):
    # A converted single Engine can retain the old zero-replica StatefulSet.
    api = kube("api-resources", "--api-group=postgresql.cnpg.io", "-o", "name").split()
    resource = "clusters.postgresql.cnpg.io"
    discovered = any(name == resource for name in api)
    require(discovered or not api, "incomplete CNPG discovery")
    clusters = items(resource) if discovered else {}
    if clusters:
        require(set(clusters) == {CNPG} and clusters[CNPG]["spec"]["instances"] == len(nodes),
                "database membership mismatch")
        require(not sts or sts[DB]["spec"]["replicas"] == 0, "legacy database still enabled")
        return clusters[CNPG]
    require(len(nodes) == 1 and DB in sts, "unknown database topology")
    return None


def volumes(converted, count):
    claims = items("pvc")
    expected = {"borealis-agent-artifacts"}
    if converted:
        expected.update(f"{CNPG}-{i}" for i in range(1, count + 1))
    else:
        expected.add("postgres-data-postgres-db-0")
    require(expected <= claims.keys(), "required serving claims missing")
    native = {v["metadata"]["name"]: v for v in
              json.loads(kube("-n", "longhorn-system", "get", "volumes.longhorn.io", "-o", "json"))["items"]}
    result = {}
    for name, claim in claims.items():
        pv_name = claim["spec"]["volumeName"]
        pv = get("pv/" + pv_name)
        csi = pv["spec"]["csi"]
        handle = csi["volumeHandle"]
        require(claim["status"]["phase"] == pv["status"]["phase"] == "Bound"
                and pv["spec"]["claimRef"]["uid"] == uid(claim)
                and csi["driver"] == "driver.longhorn.io" and handle in native,
                "unverified storage binding " + name)
        result[name] = [uid(claim), pv_name, uid(pv), handle, uid(native[handle])]
    require(len({row[3] for row in result.values()}) == len(result), "duplicate storage handles")
    return result, native


def observe():
    started = time.monotonic()
    nodes, deploy, sts = items("nodes"), items("deployments"), items("statefulsets")
    require(len(nodes) in (1, 3) and deploy and set(sts) <= {DB}, "unexpected members or workloads")
    require(all(condition(n, "Ready") for n in nodes.values()), "member not Ready")
    db = database(nodes, sts)
    converted = db is not None
    bindings, storage = volumes(converted, len(nodes))
    workloads = {**deploy, **sts}
    require(len(workloads) == len(deploy) + len(sts), "ambiguous workload names")
    for name, obj in workloads.items():
        require(obj["status"]["observedGeneration"] == obj["metadata"]["generation"],
                "controller has not observed " + name)
    record = dict(version=1, captured=int(time.time()), namespace=uid(get("namespace/borealis")),
                  system=uid(get("namespace/kube-system")), topology="converted" if converted else "standalone",
                  members={n: [uid(v), v["spec"].get("unschedulable", False)] for n, v in nodes.items()},
                  database=uid(db or sts[DB]), volumes=bindings,
                  hibernation=(db or {}).get("metadata", {}).get("annotations", {}).get("cnpg.io/hibernation"),
                  generations={n: v["metadata"]["generation"] for n, v in workloads.items()},
                  workloads={n: [uid(v), v["spec"]["replicas"]] for n, v in workloads.items()})
    require(time.monotonic() - started <= 30, "observations took too long")
    return record, db, workloads, storage


def compare(saved, current):
    require(0 <= time.time() - saved["captured"] <= 7200, "expired preparation record")
    for key in ("version", "namespace", "system", "topology", "database", "volumes"):
        require(saved[key] == current[key], "changed " + key)
    for key in ("members", "workloads"):
        require(saved[key].keys() == current[key].keys(), "changed " + key)
        for name, (identity, previous) in saved[key].items():
            actual, value = current[key][name]
            require(identity == actual, "identity changed " + name)
            if key == "members":
                require(type(previous) is bool and value is True, "check prior cordon and cordon " + name)
            else:
                expected = saved["generations"][name] + int(previous != value)
                require(current["generations"][name] == expected, "unexpected rollout or stale record " + name)
                require(type(previous) is int and previous >= 0 and value in (0, previous),
                        "unrecorded replica change " + name)


POD_PATH = "/api/v1/namespaces/borealis/pods"
WATCH_SECONDS = 8


def resource_version(obj):
    version = obj["metadata"]["resourceVersion"]
    # Kubernetes reserves "0" for an unpinned read. Never order or normalize versions.
    require(isinstance(version, str) and version and version != "0"
            and version.isprintable() and not any(c.isspace() for c in version),
            "invalid Pod history reference")
    return version


def pod_list():
    pods = json.loads(kube("get", "--raw", POD_PATH))
    require(pods["kind"] == "PodList" and pods["apiVersion"] == "v1"
            and isinstance(pods["items"], list) and pods["metadata"].get("continue", "") == "",
            "incomplete native Pod list")
    version = resource_version(pods)
    for pod in pods["items"]:
        require(pod.get("kind", "Pod") == "Pod" and pod.get("apiVersion", "v1") == "v1"
                and pod["metadata"]["namespace"] == "borealis" and pod["metadata"]["uid"]
                and pod["metadata"]["name"], "invalid Pod identity")
    return pods["items"], version


def controller(obj, kind):
    owners = [ref for ref in obj["metadata"].get("ownerReferences", []) if ref.get("controller") is True]
    if len(owners) == 1 and owners[0].get("apiVersion") == "apps/v1" and owners[0].get("kind") == kind:
        return owners[0]
    return {}


def application_history(record):
    # Only pre-existing exits owned by the captured Deployments can be history.
    history = {}
    replicas = None
    for pod in pod_list()[0]:
        owner = controller(pod, "ReplicaSet")
        if not owner or not terminal(pod):
            continue
        if replicas is None:
            replicas = items("replicasets")
        rs = replicas.get(owner["name"])
        if not rs or uid(rs) != owner["uid"]:
            continue
        parent = controller(rs, "Deployment")
        name = parent.get("name")
        if name and name != DB and name in record["workloads"] and parent["uid"] == record["workloads"][name][0]:
            history[uid(pod)] = [pod["metadata"]["name"], owner["name"], owner["uid"]]
    return history


def pod_history(version):
    query = urlencode(dict(watch="true", resourceVersion=version,
                           allowWatchBookmarks="true", timeoutSeconds=WATCH_SECONDS))
    start = time.monotonic()
    raw = kube("get", "--raw", POD_PATH + "?" + query)
    require(time.monotonic() - start >= WATCH_SECONDS and (not raw or raw.endswith("\n")),
            "short or incomplete Pod watch")
    bookmarks = set()
    for line in raw.splitlines():
        event = json.loads(line)
        kind, pod = event["type"], event["object"]
        require(kind in ("MODIFIED", "DELETED", "BOOKMARK") and pod["kind"] == "Pod"
                and pod["apiVersion"] == "v1", "new Pod or interrupted history")
        observed = resource_version(pod)
        if kind == "BOOKMARK":
            bookmarks.add(observed)
        else:
            require(pod["metadata"]["namespace"] == "borealis" and pod["metadata"]["uid"]
                    and pod["metadata"]["name"], "invalid Pod event")
    return bookmarks


def verify_history(start, end):
    # A bookmark on an old watch alone might precede the final observation.
    # A common bookmark proves replay reached the final list without ordering opaque versions.
    with ThreadPoolExecutor(max_workers=2) as pool:
        # Kubernetes may omit bookmarks even on a complete, quiet watch.
        # Replay both windows from their original anchors. Never combine partial attempts.
        for attempt in range(3):
            watches = [pool.submit(pod_history, rv) for rv in (start, end)]
            done, _ = wait(watches, timeout=2, return_when=FIRST_COMPLETED)
            if not done:
                # A consistent list can advance a quiet API watch cache. Its
                # response is never a substitute for proof from both streams.
                pod_list()
            replay, recent = (watch.result() for watch in watches)
            if replay & recent:
                return
            if attempt < 2:
                print("Keep power on. Rechecking Pod history from the original observations.",
                      file=sys.stderr, flush=True)
    raise Blocked("no common Pod watch bookmark after three observations")


def stopped(saved, current, db, workloads, final):
    compare(saved, current)
    require(not items("cronjobs"), "scheduled Kubernetes Jobs present")
    for job in items("jobs").values():
        require((condition(job, "Complete") or condition(job, "Failed"))
                and not job["status"].get("active"), "Kubernetes Job still active")
    for name, obj in workloads.items():
        if name != DB or db or final:
            require(obj["spec"]["replicas"] == 0 and obj["status"].get("replicas", 0) == 0,
                    "waiting for replicas of " + name)
    pods, version = pod_list()
    database_pods = set()
    for pod in pods:
        meta = pod["metadata"]
        previous = saved.get("history", {}).get(meta.get("uid"))
        if previous is not None:
            replica = controller(pod, "ReplicaSet")
            require(replica and terminal(pod) and previous == [meta["name"], replica["name"], replica["uid"]],
                    "historical application Pod identity or exit changed")
            continue
        owner = next((v for v in meta.get("ownerReferences", []) if v.get("controller")), {})
        if owner.get("kind") == "Job" and pod["status"]["phase"] in ("Succeeded", "Failed"):
            continue
        if owner.get("kind") == "DaemonSet" and owner["name"] == "borealis-wireguard-routes":
            require(owner["uid"] == uid(get("daemonset/borealis-wireguard-routes")), "unknown route Pod")
            continue
        require(not final and owner.get("uid") == saved["database"], "client or database Pod remains")
        database_pods.add(meta["name"])
    if final and db:
        require(current["hibernation"] == "on" and condition(db, "cnpg.io/hibernation", "Hibernated"),
                "CloudNativePG hibernation unconfirmed")
    return database_pods, version


def detached(record, storage, attachments):
    attached = {a["spec"]["source"]["persistentVolumeName"] for a in attachments.values()}
    for name, (_, pv, _, handle, identity) in record["volumes"].items():
        volume = storage[handle]
        require(uid(volume) == identity and volume["status"]["state"] == "detached"
                and not volume["spec"].get("nodeID") and pv not in attached,
                "storage still attached or unknown " + name)


def verify_database(db, pods, members):
    name = db["status"]["currentPrimary"] if db else "postgres-db-0"
    require(name in pods and len(pods) == len(members), "database participants unknown")
    sql = """BEGIN READ ONLY;
    SELECT NOT pg_is_in_recovery()
      AND NOT EXISTS (SELECT FROM pg_stat_activity WHERE backend_type='client backend' AND pid<>pg_backend_pid())
      AND NOT EXISTS (SELECT FROM pg_prepared_xacts)
      AND NOT EXISTS (SELECT FROM engine.cluster_state WHERE coalesce(active_operation_id,'')<>'' OR hmr_state<>'inactive')
      AND NOT EXISTS (SELECT FROM engine.cluster_operations WHERE state NOT IN ('cancelled','succeeded','failed'))
      AND NOT EXISTS (SELECT FROM engine.job_scheduler_work_items WHERE status='running')
      AND NOT EXISTS (SELECT FROM engine.job_scheduler_workers WHERE claimed_count<>0)
      AND NOT EXISTS (SELECT FROM engine.job_scheduler_worker_routes
          WHERE coalesce(metadata_json::jsonb#>'{worker_admission,operations}','{}'::jsonb)<>'{}'::jsonb
          OR metadata_json::jsonb->>'worker_replacement_pending'='true');
    COMMIT;"""
    if db:
        sql = sql.replace("SELECT NOT pg_is_in_recovery()", """SELECT NOT pg_is_in_recovery()
          AND EXISTS (SELECT FROM engine.cluster_state WHERE enabled=1 AND active_size=desired_size
          AND active_size=jsonb_array_length(:'members'::jsonb))
          AND (SELECT array_agg(node_name::text ORDER BY node_name) FROM engine.cluster_nodes
          WHERE membership_state='Active' AND application_state='active' AND coalesce(drain_reason,'')='')
          = ARRAY(SELECT jsonb_array_elements_text(:'members'::jsonb) ORDER BY 1)""")
    else:
        sql = sql.replace("SELECT NOT pg_is_in_recovery()", """SELECT NOT pg_is_in_recovery()
          AND NOT EXISTS (SELECT FROM engine.cluster_state WHERE enabled=1)""")
    cmd = ["exec", "-i", name, "-c", "postgres" if db else DB, "--"]
    if db:
        cmd += ["psql", "-XAtq", "-v", "ON_ERROR_STOP=1", "-v", "members=" + json.dumps(list(members)),
                "-d", "borealis"]
    else:
        cmd += ["sh", "-c", 'exec psql -XAtq -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"']
    require(kube(*cmd, stdin=sql).strip() == "t", "database clients, conflicting operations or unresolved work remain")


def run(args):
    record, db, workloads, storage = observe()
    print(record["topology"], *sorted(record["members"]), "— whole installation outage", file=sys.stderr)
    if args.action == "capture":
        require(not args.record, "capture writes to standard output")
        require(any(v["spec"]["replicas"] > 0 for n, v in workloads.items() if n != DB),
                "no active applications to record")
        require(record["hibernation"] in (None, "off") and
                (condition(db, "Ready") if db else workloads[DB]["spec"]["replicas"] == 1),
                "capture before stopping the database")
        for name, obj in workloads.items():
            require(obj["status"].get("readyReplicas", 0) == obj["spec"]["replicas"], "rollout " + name)
        record["history"] = application_history(record)
        print(json.dumps(record, sort_keys=True, indent=2))
        return
    saved = json.loads(pathlib.Path(args.record).read_text())
    require(any(v[1] > 0 for n, v in saved["workloads"].items() if n != DB)
            and saved["hibernation"] == record["hibernation"] and record["hibernation"] in (None, "off"),
            "original replica or hibernation record unavailable")
    require(db or saved["workloads"][DB][1] == workloads[DB]["spec"]["replicas"] == 1,
            "original database state unavailable")
    pods, version = stopped(saved, record, db, workloads, False)
    verify_history(version, pod_list()[1])
    verify_database(db, pods, record["members"])
    print("Clients stopped. Keep changes frozen. Stop PostgreSQL now in the second console.", flush=True)
    if not db:
        logs = kube("logs", "postgres-db-0", "-c", DB, "--tail=0", "--follow", timeout=240)
        require("database system is shut down" in logs, "clean PostgreSQL shutdown unconfirmed")
    else:
        deadline = time.monotonic() + 240
        while not condition(get("clusters.postgresql.cnpg.io/" + CNPG), "cnpg.io/hibernation", "Hibernated"):
            require(time.monotonic() < deadline, "waiting for hibernation")
            time.sleep(4)
    print("Database stopped. Checking storage detachment.", flush=True)
    deadline = time.monotonic() + 150
    while True:
        current, db, workloads, storage = observe()
        stopped(saved, current, db, workloads, True)
        try:
            detached(current, storage, items("volumeattachments.storage.k8s.io"))
            break
        except Blocked:
            if time.monotonic() >= deadline:
                raise
            time.sleep(5)
    verify_history(version, pod_list()[1])
    require(0 <= time.time() - current["captured"] <= 30, "final observation expired")
    print("Native shutdown checks passed for this observation only. Confirm the external checklist before power-off.")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("capture", "watch"))
    parser.add_argument("record", nargs="?")
    try:
        run(parser.parse_args())
    except Blocked as exc:
        sys.exit(f"KEEP POWER ON — {exc}. Review the saved checklist and resume or cancel.")
    except (OSError, ValueError, KeyError, TypeError, AttributeError, IndexError, subprocess.SubprocessError) as exc:
        sys.exit(f"KEEP POWER ON — incomplete observation ({type(exc).__name__}). Restore access or cancel.")
