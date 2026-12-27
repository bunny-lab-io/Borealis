package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestEvictionCustodyPreservesUnknownAgentOutcomes(t *testing.T) {
	ref := map[string]any{"job_id": 7, "site_id": 19, "route_generation": 2, "pod_uid": newClusterUUID(), "node_name": "engine-three", "kind": "quick_job_run", "agent_guid": "A82D1DE4-B6CE-4848-B30E-E0B9EAA10F11"}
	meta := map[string]any{schedulerWorkerAdmissionKey: map[string]any{"version": 1, "operations": map[string]any{strings.Repeat("b", 32): ref}}}
	if !evictedWorkerChargesSafe(mustJSON(meta), 1) {
		t.Fatal("existing Agent execution should retain its receipt across takeover")
	}
	if evictedWorkerChargesSafe(mustJSON(meta), 0) {
		t.Fatal("mismatched worker count")
	}
	for _, kind := range []string{"vnc_start", "vnc_stop", "vnc_refresh", "vnc_credential_request", "patch_install_request", "agent_maintenance_request"} {
		ref["kind"] = kind
		if !evictedWorkerChargesSafe(mustJSON(meta), 1) {
			t.Fatalf("%s blocked original Agent receipt", kind)
		}
	}
	ref["agent_guid"] = ""
	ref["kind"] = "desktop"
	if evictedWorkerChargesSafe(mustJSON(meta), 1) {
		t.Fatal("desktop bridge is not an Agent command")
	}
	ref["kind"] = "ansible"
	if evictedWorkerChargesSafe(mustJSON(meta), 1) {
		t.Fatal("unfinished worker-local work cannot be fenced by withdrawing dispatch")
	}
	for _, raw := range []string{`{}`, `{"worker_admission":null}`, `{"worker_admission":{},"worker_admission":{}}`} {
		if evictedWorkerChargesSafe(raw, 1) {
			t.Fatalf("unknown custody passed: %s", raw)
		}
	}
}

func testEvictedWorkerFence(t *testing.T) {
	m, ctx, _ := schedulerOwnershipFixture(t)
	site := int64(8192670)
	guid := schedulerK3sSiteWorkerGUID(site)
	t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "1")
	t.Setenv("BOREALIS_DEPLOYMENT_PROFILE_RANK", "2")
	t.Setenv("BOREALIS_TRAEFIK_DYNAMIC_CONFIG_DIR", t.TempDir())
	image := "borealis-engine/site-worker:sha-0123456789abcdef"
	t.Setenv("BOREALIS_STAGED_SITE_WORKER_IMAGE", image)
	t.Setenv("BOREALIS_SITE_WORKER_IMAGE", image)
	s := schedulerAdmissionSnapshot(site)
	for k, v := range schedulerWorkerPolicySnapshot(site, guid) {
		s[k] = v
	}
	s["name"] = siteWorkerPodNameForSite(site)
	s["operator_launch_image"] = image
	s["configured_image"] = image
	s["worker_signing_keys_hidden"] = true
	uid := s["uid"].(string)
	defer m.store.db.ExecContext(ctx, "DELETE FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1", guid)
	defer m.store.db.ExecContext(ctx, "DELETE FROM engine.job_scheduler_workers WHERE worker_guid=$1", guid)
	owner := schedulerTestOwner(t, m, ctx, "power-cut/"+newClusterUUID())
	current := copyMap(s)
	deletes := 0
	launches := 0
	other := schedulerAdmissionSnapshot(site + 1)
	other["name"] = siteWorkerPodNameForSite(site + 1)
	other["deletion_timestamp"] = "2026-12-13T12:01:00Z"
	other["labels"] = map[string]any{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req borealisOperatorCommandRequest
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			w.WriteHeader(400)
			return
		}
		switch req.Verb {
		case "ListSiteWorkers":
			workers := []any{current}
			if current == nil {
				workers = []any{other}
			}
			writeJSON(w, 200, map[string]any{"ok": true, "verb": req.Verb, "result": map[string]any{"workers": workers}})
		case "LaunchSiteWorker":
			if current != nil || req.Params["worker_guid"] != guid {
				t.Error("unexpected replacement")
			}
			launches++
			writeJSON(w, 200, map[string]any{"ok": true, "verb": req.Verb, "result": map[string]any{"remote_ops_host": "10.43.0.20"}})
		case "RetireSiteWorker":
			if current == nil && req.Params["reason"] == "missing_pod_cleanup" && req.Params["worker_guid"] == guid {
				writeJSON(w, 200, map[string]any{"ok": true, "verb": req.Verb, "result": map[string]any{"missing": true}})
				return
			}
			var fenced bool
			if err := m.store.db.QueryRowContext(ctx, `SELECT metadata_json::jsonb->>'fenced_worker_pod_uid'=$2 AND metadata_json::jsonb->'worker_placement'='null'::jsonb FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1`, guid, uid).Scan(&fenced); err != nil || !fenced {
				t.Errorf("delete before durable withdrawal: %v", err)
			}
			if req.Params["reason"] != fencedWorkerRetirement || req.Params["expected_pod_uid"] != uid {
				t.Errorf("unbound deletion: %v", req.Params)
			}
			deletes++
			w.WriteHeader(http.StatusConflict) // lost response or still deleting
		default:
			t.Errorf("unexpected operation %s", req.Verb)
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	m.operator = &borealisOperatorClient{baseURL: server.URL, token: "test", httpClient: server.Client()}
	if err := m.reconcileK3sSiteWorkers(owner); err != nil {
		t.Fatal(err)
	}
	var original string
	if err := m.store.db.QueryRowContext(ctx, `SELECT metadata_json FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1`, guid).Scan(&original); err != nil {
		t.Fatal(err)
	}
	corrupt := strings.TrimSuffix(original, "}") + `,"worker_admission":{"version":1,"operations":{"unconfirmed":{}}},"worker_admission":{"version":1,"operations":{}}}`
	if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_worker_routes SET metadata_json=$2 WHERE worker_guid=$1`, guid, corrupt); err != nil {
		t.Fatal(err)
	}
	if err := m.withdrawObservedWorkerPlacement(owner, s); err == nil {
		t.Fatal("duplicate ledger normalized before revocation")
	}
	var unchanged string
	if err := m.store.db.QueryRowContext(ctx, `SELECT metadata_json FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1`, guid).Scan(&unchanged); err != nil || unchanged != corrupt {
		t.Fatal("uncertain custody was overwritten", err)
	}
	if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_worker_routes SET metadata_json=$2 WHERE worker_guid=$1`, guid, original); err != nil {
		t.Fatal(err)
	}
	// The endpoint may have executed this job before the power loss.
	// Neither deletion nor replacement may erase its charge or replay it.
	charge := map[string]any{"site_id": site, "job_id": 91, "route_generation": 1, "node_name": s["node_name"], "pod_uid": uid, "kind": "quick_job_run", "agent_guid": "A82D1DE4-B6CE-4848-B30E-E0B9EAA10F11"}
	ledger := mustJSON(map[string]any{"version": 1, "operations": map[string]any{strings.Repeat("b", 32): charge}})
	if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_worker_routes SET metadata_json=jsonb_set(metadata_json::jsonb,'{worker_admission}',$2::jsonb)::text WHERE worker_guid=$1`, guid, ledger); err != nil {
		t.Fatal(err)
	}
	if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_workers SET claimed_count=1 WHERE worker_guid=$1`, guid); err != nil {
		t.Fatal(err)
	}
	// Lose the Worker before its synchronous RPC can cancel. Only the first
	// activity has an exact pre-grant binding to this evicted Pod.
	var expected, outstanding map[string]any
	json.Unmarshal([]byte(ledger), &expected)
	json.Unmarshal([]byte(ledger), &outstanding)
	var ids []int64
	for i, kind := range []string{"file_management_request", "shell", "file_management_request", "shell", "vnc_start", "agent_maintenance_request", "patch_install_request"} {
		var id int64
		if err := m.store.db.QueryRowContext(ctx, `INSERT INTO engine.activity_history(hostname,script_name,script_path,status,ran_at)
		 VALUES('eviction','fixture','fixture','Running',1) RETURNING id`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		defer m.store.db.ExecContext(ctx, "DELETE FROM engine.activity_history WHERE id=$1", id)
		ids = append(ids, id)
		ref := copyMap(charge)
		ref["job_id"], ref["kind"] = id, kind
		if i == 3 {
			ref["pod_uid"] = newClusterUUID()
		}
		token := strings.Repeat([]string{"a", "c", "d", "e", "1", "2", "3"}[i], 32)
		op := copyMap(ref)
		op["worker_guid"], op["version"], op["token"] = guid, 1, token
		if i == 1 || i == 5 {
			op["grant_nonce"] = strings.Repeat("f", 32)
		}
		if i == 2 {
			op["route_generation"] = 42
		}
		if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.activity_history SET metadata_json=$2 WHERE id=$1`, id, mustJSON(map[string]any{"worker_operation": op})); err != nil {
			t.Fatal(err)
		}
		outstanding["operations"].(map[string]any)[token] = ref
		if i != 0 && i != 4 && i != 6 {
			expected["operations"].(map[string]any)[token] = ref
		}
	}
	ledger = mustJSON(expected)
	if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_worker_routes SET metadata_json=jsonb_set(metadata_json::jsonb,'{worker_admission}',$2::jsonb)::text WHERE worker_guid=$1`, guid, mustJSON(outstanding)); err != nil {
		t.Fatal(err)
	}
	if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_workers SET claimed_count=8 WHERE worker_guid=$1`, guid); err != nil {
		t.Fatal(err)
	}
	current["ready"] = false
	if err := m.reconcileK3sSiteWorkers(owner); err != nil || deletes != 0 {
		t.Fatal("readiness alone triggered retirement", err, deletes)
	}
	current["deletion_timestamp"] = "2026-12-13T12:00:00Z"
	if err := m.reconcileK3sSiteWorkers(owner); !errors.Is(err, errSchedulerWorkerTerminating) || deletes != 0 {
		t.Fatal("ordinary deletion triggered force", err, deletes)
	}
	current["taint_eviction"] = true
	// The preserved Pod belongs to the preceding release. Only its verified
	// runnable image is equivalent; new workers must use the new selection.
	previous := "docker.io/borealis-engine/site-worker@sha256:" + strings.Repeat("a", 64)
	t.Setenv("BOREALIS_EQUIVALENT_SITE_WORKER_IMAGE", previous)
	current["configured_image"] = previous
	current["operator_launch_image"] = previous
	for want := 1; want <= 3; want++ {
		if err := m.reconcileK3sSiteWorkers(owner); !errors.Is(err, errSchedulerWorkerTerminating) || deletes != want {
			t.Fatal("expected idempotent exact-UID retry", err, deletes)
		}
	}
	current = copyMap(s)
	if err := m.reconcileK3sSiteWorkers(owner); err == nil {
		t.Fatal("old Pod regained admission after lost delete response")
	}
	current = nil
	if err := m.reconcileK3sSiteWorkers(owner); !errors.Is(err, errSchedulerWorkerTerminating) || launches != 1 {
		t.Fatalf("fenced site failed to relaunch while unrelated site terminating: %v launches=%d", err, launches)
	}
	current = copyMap(s)
	current["uid"] = newClusterUUID()
	current["node_name"] = "engine-two"
	if err := m.reconcileK3sSiteWorkers(owner); err != nil {
		t.Fatal("successor failed to acquire placement", err)
	}
	var restored string
	if err := m.store.db.QueryRowContext(ctx, `SELECT metadata_json::jsonb#>>'{worker_placement,pod_uid}' FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1 AND NOT(metadata_json::jsonb ? 'worker_replacement_pending')`, guid).Scan(&restored); err != nil || restored != current["uid"] {
		t.Fatal("wrong successor identity", restored, err)
	}
	for i, id := range ids {
		var status string
		if err := m.store.db.QueryRowContext(ctx, `SELECT status FROM engine.activity_history WHERE id=$1`, id).Scan(&status); err != nil || status != []string{"Failed", "Running", "Running", "Running", "Failed", "Running", "Failed"}[i] {
			t.Fatalf("eviction case %d status %q err %v", i, status, err)
		}
	}
	var retained bool
	if err := m.store.db.QueryRowContext(ctx, `SELECT r.metadata_json::jsonb->'worker_admission'=$2::jsonb AND w.claimed_count=5
    FROM engine.job_scheduler_worker_routes r JOIN engine.job_scheduler_workers w USING(worker_guid) WHERE r.worker_guid=$1`, guid, ledger).Scan(&retained); err != nil || !retained {
		t.Fatal("unknown endpoint job lost at replacement", err)
	}
}

func testIndependentFencedSites(t *testing.T) {
	m, ctx, _ := schedulerOwnershipFixture(t)
	t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "1")
	t.Setenv("BOREALIS_TRAEFIK_DYNAMIC_CONFIG_DIR", t.TempDir())
	owner := schedulerTestOwner(t, m, ctx, "multiple-sites/"+newClusterUUID())
	const first, second int64 = 8192681, 8192682
	for _, site := range []int64{first, second} {
		guid := schedulerK3sSiteWorkerGUID(site)
		defer m.store.db.ExecContext(ctx, "DELETE FROM engine.job_scheduler_workers WHERE worker_guid=$1", guid)
		defer m.store.db.ExecContext(ctx, "DELETE FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1", guid)
		meta := schedulerWorkerRouteMetadataForHost(guid, "10.43.0.20", 8123, 8124, "borealis-operator")
		if err := m.upsertWorker(owner, guid, siteWorkerPodNameForSite(site), site, schedulerWorkerObservation{status: schedulerWorkerStatusRunning}, 8123, meta); err != nil {
			t.Fatal(err)
		}
		if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_worker_routes SET metadata_json =
			(metadata_json::jsonb || jsonb_build_object('worker_placement',NULL,'fenced_worker_pod_uid',$2::text,'worker_replacement_pending',true))::text
			WHERE worker_guid=$1`, guid, newClusterUUID()); err != nil {
			t.Fatal(err)
		}
	}
	var launches atomic.Int32
	var cleanupStatus atomic.Int32
	cleanupStatus.Store(http.StatusBadGateway)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req borealisOperatorCommandRequest
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("invalid operator request")
			w.WriteHeader(400)
			return
		}
		result := map[string]any{}
		switch req.Verb {
		case "RetireSiteWorker":
			if req.Params["reason"] != "missing_pod_cleanup" {
				t.Error("unexpected retirement")
			}
			if req.Params["worker_guid"] == schedulerK3sSiteWorkerGUID(first) {
				writeJSON(w, int(cleanupStatus.Load()), map[string]any{"ok": false})
				return
			}
			result["missing"] = true
		case "ListSiteWorkers":
			result["workers"] = []any{}
		case "LaunchSiteWorker":
			if req.Params["worker_guid"] != schedulerK3sSiteWorkerGUID(second) {
				t.Error("attempted launch through uncertain cleanup")
			}
			launches.Add(1)
			result["remote_ops_host"] = "10.43.0.21"
		default:
			t.Errorf("unexpected verb %s", req.Verb)
		}
		writeJSON(w, 200, map[string]any{"ok": true, "verb": req.Verb, "result": result})
	}))
	defer server.Close()
	m.operator = &borealisOperatorClient{baseURL: server.URL, token: "test", httpClient: server.Client()}
	if err := m.reconcileK3sSiteWorkers(owner); err == nil || !strings.Contains(err.Error(), "502") || launches.Load() != 0 {
		t.Fatalf("uncertain operator availability must halt replacement: %v, launches=%d", err, launches.Load())
	}
	cleanupStatus.Store(http.StatusConflict)
	err := m.reconcileK3sSiteWorkers(owner)
	if !errors.Is(err, errSiteWorkerRetirementConflict) || !strings.Contains(err.Error(), "site 8192681") || launches.Load() != 1 {
		t.Fatalf("expected one blocked cleanup and one independent launch, got %v, launches=%d", err, launches.Load())
	}
	var preserved bool
	if err := m.store.db.QueryRowContext(ctx, `SELECT status='active' AND metadata_json::jsonb->'worker_placement'='null'::jsonb
		AND metadata_json::jsonb->>'worker_replacement_pending'='true' FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1`,
		schedulerK3sSiteWorkerGUID(first)).Scan(&preserved); err != nil || !preserved {
		t.Fatal("failed cleanup lost the fenced reservation", err)
	}
}

func TestOperatorPowerLossRetiresOnlyTheEvictedUID(t *testing.T) {
	const site int64 = 23
	image := "borealis-engine/site-worker:sha-0123456789abcdef"
	guid := schedulerK3sSiteWorkerGUID(site)
	t.Setenv("BOREALIS_OPERATOR_SITE_WORKER_IMAGE_ALLOWLIST", image)
	for _, mode := range []string{"evicted", "equivalent incumbent", "unverified incumbent", "ordinary deletion", "stale UID", "already replaced", "not deleting", "preempted"} {
		t.Run(mode, func(t *testing.T) {
			uid := newClusterUUID()
			name := siteWorkerPodNameForSite(site)
			var pod map[string]any
			op := borealisOperator{namespace: "borealis"}
			workerImage := image
			if mode == "equivalent incumbent" || mode == "unverified incumbent" {
				workerImage = "docker.io/borealis-engine/site-worker@sha256:" + strings.Repeat("a", 64)
				if mode == "equivalent incumbent" {
					t.Setenv("BOREALIS_EQUIVALENT_SITE_WORKER_IMAGE", workerImage)
				}
				if borealisOperatorImageAllowedForService("site-worker", workerImage) {
					t.Fatal("retirement proof enabled launch")
				}
			}
			wantDelete := mode == "evicted" || mode == "equivalent incumbent"
			manifest := op.siteWorkerPodManifest(name, name, "10.43.0.2", site, "Site", "site", guid, workerImage, "small", borealisOperatorResourceProfile{}, 56001, 61001)
			if err := json.Unmarshal([]byte(mustJSON(manifest)), &pod); err != nil {
				t.Fatal(err)
			}
			meta := pod["metadata"].(map[string]any)
			meta["uid"] = uid
			meta["deletionTimestamp"] = "2026-12-13T12:00:00Z"
			spec := pod["spec"].(map[string]any)
			spec["nodeName"] = "engine-three"
			tolerations := spec["tolerations"].([]any)
			if len(tolerations) != 2 {
				t.Fatal("power loss tolerations missing")
			}
			for _, item := range tolerations {
				entry := item.(map[string]any)
				if entry["effect"] != "NoExecute" || entry["tolerationSeconds"] != float64(30) {
					t.Fatal("unbounded power loss toleration")
				}
			}
			condition := map[string]any{"type": "DisruptionTarget", "reason": "DeletionByTaintManager", "status": "True"}
			pod["status"] = map[string]any{"conditions": []any{condition}}
			expectedUID := uid
			switch mode {
			case "ordinary deletion":
				condition["status"] = "False"
			case "not deleting":
				delete(meta, "deletionTimestamp")
			case "preempted":
				condition["reason"] = "PreemptionByScheduler"
			case "stale UID":
				expectedUID = newClusterUUID()
			case "already replaced":
				meta["uid"] = newClusterUUID()
			}
			pods := []any{pod}
			var deleted atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					items := []any{}
					if strings.HasSuffix(r.URL.Path, "/pods") && !deleted.Load() {
						items = pods
					}
					writeJSON(w, http.StatusOK, map[string]any{"items": items})
					return
				}
				if !wantDelete || r.Method != "DELETE" || !strings.HasSuffix(r.URL.Path, "/pods/"+name) {
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
					w.WriteHeader(409)
					return
				}
				var opts map[string]any
				if json.NewDecoder(r.Body).Decode(&opts) != nil || opts["gracePeriodSeconds"] != float64(0) || nestedMap(opts, "preconditions")["uid"] != uid {
					t.Errorf("unbound force retirement %v", opts)
				}
				deleted.Store(true)
				writeJSON(w, 200, map[string]any{"status": "Success"})
			}))
			defer server.Close()
			_, code, err := borealisOperatorTestClient(server).retireSiteWorker(context.Background(), borealisOperatorRetireSiteWorkerRequest{WorkerGUID: guid, Reason: fencedWorkerRetirement, ExpectedPodUID: expectedUID})
			if wantDelete {
				if err != nil || !deleted.Load() {
					t.Fatalf("verified eviction failed code=%d err=%v", code, err)
				}
			} else if err == nil || deleted.Load() {
				t.Fatal("ambiguous eviction accepted")
			}
		})
	}
}
