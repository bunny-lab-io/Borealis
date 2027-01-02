package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lib/pq"
)

func schedulerWorkerPolicySnapshot(site int64, guid string) map[string]any {
	return map[string]any{"site_id": site, "worker_guid": guid, "name": "site-worker-" + guid,
		"configured_image": "borealis-engine/site-worker:local", "kubernetes_phase": "Running", "ready": true,
		"network_mode": "cluster-ip", "service_cluster_ip": "10.43.0.20", "labels": map[string]any{}}
}

func TestSchedulerWorkerInventoryPreservesAgentRotation(t *testing.T) {
	for _, mode := range []string{"empty", "ordinary", "completed rotation", "candidate", "false candidate", "null candidate", "unknown labels", "terminating", "duplicate site", "duplicate GUID", "missing site", "missing GUID"} {
		t.Run(mode, func(t *testing.T) {
			worker := schedulerWorkerPolicySnapshot(1, schedulerK3sSiteWorkerGUID(1))
			workers := []map[string]any{worker}
			valid := false
			switch mode {
			case "empty":
				workers, valid = nil, true
			case "ordinary":
				valid = true
			case "completed rotation":
				worker["name"] = "site-worker-promoted-build"
				worker["labels"] = map[string]any{"borealis.io/redeploy-agent-revision": "retained-revision"}
				valid = true
			case "candidate":
				worker["labels"] = map[string]any{"borealis.io/redeploy-agent-candidate": "true"}
			case "false candidate":
				worker["labels"] = map[string]any{"borealis.io/redeploy-agent-candidate": "false"}
			case "null candidate":
				worker["labels"] = map[string]any{"borealis.io/redeploy-agent-candidate": nil}
			case "unknown labels":
				worker["labels"] = nil
			case "terminating":
				worker["deletion_timestamp"] = "2026-11-02T12:00:00Z"
			case "duplicate site":
				workers = append(workers, schedulerWorkerPolicySnapshot(1, "another-guid"))
			case "duplicate GUID":
				workers = append(workers, schedulerWorkerPolicySnapshot(2, cleanText(worker["worker_guid"])))
			case "missing site":
				delete(worker, "site_id")
			case "missing GUID":
				delete(worker, "worker_guid")
			}
			if err := validateSchedulerWorkerInventory(workers); (err == nil) != valid {
				t.Fatalf("inventory validity=%v: %v", valid, err)
			}
		})
	}
	// Failure remains sticky between periodic inventories and performs no SQL or
	// network work. A zero manager would panic if any worker maintenance escaped.
	if observed, err := (&goSchedulerManager{}).reconcileSiteWorkerLifecycle(context.Background(), false, false, 300); err != nil || observed {
		t.Fatal("unknown inventory escaped lifecycle gate", err)
	}
}

func TestSchedulerWorkerPolicyPostgresPreservesUncertainOwnership(t *testing.T) {
	t.Run("route follows verified Pod readiness", testSchedulerWorkerReadiness)
	t.Run("power loss fences device control before retirement", testEvictedWorkerFence)
	t.Run("one delayed cleanup cannot block another fenced site", testIndependentFencedSites)
	t.Run("worker observation commits with route", testWorkerObservationCommit)
	t.Run("release handoff preserves only the admitted healthy worker", testSchedulerOldWorkerImage)
	t.Run("completed release retires idle previous worker gracefully", testIdlePreviousWorker)

	for _, mode := range []string{"initial inventory failure", "periodic inventory failure", "legacy retirement failure", "terminal retirement failure", "image retirement failure", "signing mount retirement failure", "route retirement failure", "missing service retirement failure", "late retirement failure", "delete acknowledgement only", "post-delete inventory failure", "replacement during deletion", "Service cleanup failure", "delayed Service cleanup recovery", "candidate", "unknown candidate", "terminating", "unrelated site terminating", "duplicate GUID", "confirmed absence", "completed rotation"} {
		t.Run(mode, func(t *testing.T) {
			m, ctx, insert := schedulerOwnershipFixture(t)
			t.Setenv("BOREALIS_TRAEFIK_DYNAMIC_CONFIG_DIR", t.TempDir())
			t.Setenv("BOREALIS_SITE_WORKER_IMAGE", "borealis-engine/site-worker:local")
			const previousSite, site, missingSite int64 = 8192001, 8192002, 8192003
			guid := schedulerK3sSiteWorkerGUID(site)
			if mode == "legacy retirement failure" {
				guid = newClusterUUID()
			}
			previousGUID, missingGUID := schedulerK3sSiteWorkerGUID(previousSite), schedulerK3sSiteWorkerGUID(missingSite)
			guids := []string{guid, missingGUID, previousGUID}
			t.Cleanup(func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_, _ = m.store.db.ExecContext(cleanup, `DELETE FROM engine.job_scheduler_worker_routes WHERE worker_guid=ANY($1)`, pq.Array(guids))
				_, _ = m.store.db.ExecContext(cleanup, `DELETE FROM engine.job_scheduler_workers WHERE worker_guid=ANY($1)`, pq.Array(guids))
			})
			for i, id := range []int64{site, missingSite, previousSite} {
				name := "original-" + guids[i]
				metadata := schedulerWorkerRouteMetadataForHost(guids[i], "10.43.0.20", 8123, 8124, "borealis-operator")
				if err := m.upsertWorker(ctx, guids[i], name, id, schedulerWorkerObservation{status: schedulerWorkerStatusRunning, lanes: []string{"scheduled_job"}, taskLinks: []map[string]any{{"preserve": "old work"}}}, 8123, metadata); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_workers SET last_seen_at=$1,updated_at=$1 WHERE worker_guid=ANY($2)`, time.Now().Unix()-5000, pq.Array(guids)); err != nil {
				t.Fatal(err)
			}
			workID := insert("policy_fixture", `{"ownership_version":1,"execution_id":"preserved-original-execution"}`)
			if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_work_items SET site_id=$1,worker_guid=$2,status='running',lease_owner='original-owner',lease_expires_at=$3,attempt_count=2 WHERE id=$4`, site, guid, time.Now().Unix()+60, workID); err != nil {
				t.Fatal(err)
			}
			queuedID := insert("policy_fixture", `{"preserve":"queued demand"}`)
			if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_work_items SET site_id=$1 WHERE id=$2`, site, queuedID); err != nil {
				t.Fatal(err)
			}
			workIDs := pq.Array([]int64{workID, queuedID})
			snapshot := func(table string, column string, values any) string {
				t.Helper()
				var value string
				query := fmt.Sprintf("SELECT COALESCE(jsonb_agg(to_jsonb(t) ORDER BY %s)::text,'[]') FROM engine.%s t WHERE %s=ANY($1)", column, table, column)
				if err := m.store.db.QueryRowContext(ctx, query, values).Scan(&value); err != nil {
					t.Fatal(err)
				}
				return value
			}
			preserved := pq.Array([]string{guid, missingGUID})
			beforeWorker := snapshot("job_scheduler_workers", "worker_guid", preserved)
			beforeRoute := snapshot("job_scheduler_worker_routes", "worker_guid", preserved)
			beforeWork := snapshot("job_scheduler_work_items", "id", workIDs)
			var files []string
			for _, id := range []string{guid, missingGUID} {
				var file string
				if err := m.store.db.QueryRowContext(ctx, `SELECT route_file_path FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1`, id).Scan(&file); err != nil {
					t.Fatal(err)
				}
				files = append(files, file)
			}
			var mu sync.Mutex
			var calls []string
			retired := false
			cleanupAllowed := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req borealisOperatorCommandRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					http.Error(w, "invalid fixture", http.StatusBadRequest)
					return
				}
				if m.store.db.Stats().InUse != 0 {
					t.Error("SQL connection retained during operator HTTP")
				}
				mu.Lock()
				defer mu.Unlock()
				calls = append(calls, req.Verb)
				result := map[string]any{}
				switch req.Verb {
				case "ListSiteWorkers":
					if strings.Contains(mode, "inventory failure") && (mode != "post-delete inventory failure" || retired) {
						http.Error(w, "fixture inventory unavailable", http.StatusServiceUnavailable)
						return
					}
					worker := schedulerWorkerPolicySnapshot(site, guid)
					worker["uid"] = "1a974525-5b1a-44eb-99d8-d6cd26296c47"
					switch mode {
					case "terminal retirement failure", "delete acknowledgement only", "post-delete inventory failure", "replacement during deletion", "confirmed absence":
						worker["kubernetes_phase"] = "Failed"
					case "image retirement failure", "late retirement failure":
						worker["configured_image"] = "old-image"
					case "signing mount retirement failure":
						worker["worker_signing_keys_hidden"], worker["uid"] = false, newClusterUUID()
					case "route retirement failure":
						worker["network_mode"] = "host-loopback"
					case "missing service retirement failure":
						delete(worker, "service_cluster_ip")
					case "candidate":
						worker["labels"] = map[string]any{"borealis.io/redeploy-agent-candidate": "true"}
					case "unknown candidate":
						worker["labels"] = map[string]any{"borealis.io/redeploy-agent-candidate": false}
					case "unrelated site terminating":
						worker["uid"], worker["node_name"] = newClusterUUID(), "engine-02"
						fallthrough
					case "terminating":
						worker["deletion_timestamp"] = "2026-11-02T12:00:00Z"
					case "completed rotation":
						worker["name"] = "site-worker-promoted-build"
					}
					workers := []map[string]any{worker}
					if strings.Contains(mode, "Service cleanup") {
						workers = []map[string]any{}
					}
					if mode == "late retirement failure" || mode == "unrelated site terminating" {
						workers = append(workers, schedulerWorkerPolicySnapshot(previousSite, previousGUID))
					}
					if mode == "duplicate GUID" {
						workers = append(workers, schedulerWorkerPolicySnapshot(site, guid))
					}
					if mode == "replacement during deletion" && retired {
						workers = []map[string]any{schedulerWorkerPolicySnapshot(site, "different-worker")}
					}
					if mode == "confirmed absence" && retired {
						workers = []map[string]any{}
					}
					result["workers"] = workers
				case "RetireSiteWorker":
					if req.Params["reason"] == "terminal_phase" && req.Params["expected_pod_uid"] != "1a974525-5b1a-44eb-99d8-d6cd26296c47" {
						t.Error("scheduler did not bind retirement to the observed terminal Pod")
					}
					retired = true
					if strings.Contains(mode, "retirement failure") || strings.Contains(mode, "Service cleanup") && !cleanupAllowed {
						http.Error(w, "fixture retirement uncertain", http.StatusServiceUnavailable)
						return
					}
				case "LaunchSiteWorker":
					t.Error("worker replacement launched without complete ownership proof")
					http.Error(w, "unexpected replacement", http.StatusConflict)
					return
				default:
					t.Errorf("unexpected operator verb %s", req.Verb)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "verb": req.Verb, "result": result})
			}))
			defer server.Close()
			m.operator = &borealisOperatorClient{baseURL: server.URL, token: "fixture-token", httpClient: server.Client()}
			if mode == "confirmed absence" || mode == "completed rotation" {
				if err := m.reconcileK3sSiteWorkers(ctx); err != nil {
					t.Fatal("confirmed native inventory rejected", err)
				}
				var status, name string
				if err := m.store.db.QueryRowContext(ctx, `SELECT status,container_name FROM engine.job_scheduler_workers WHERE worker_guid=$1`, guid).Scan(&status, &name); err != nil {
					t.Fatal(err)
				}
				if mode == "confirmed absence" && status != schedulerWorkerStatusLost || mode == "completed rotation" && (status != schedulerWorkerStatusRunning || name != "site-worker-promoted-build") {
					t.Fatalf("confirmed lifecycle state=%s name=%s", status, name)
				}
			} else {
				observed, err := m.reconcileSiteWorkerLifecycle(ctx, true, mode != "initial inventory failure", 300)
				if err == nil || observed {
					t.Fatal("uncertain inventory kept worker lifecycle enabled")
				}
				mu.Lock()
				count := len(calls)
				mu.Unlock()
				if observed, err = m.reconcileSiteWorkerLifecycle(ctx, false, observed, 300); err != nil || observed {
					t.Fatal("uncertainty did not survive between inventory periods", err)
				}
				mu.Lock()
				if len(calls) != count {
					t.Error("blocked lifecycle performed operator action")
				}
				mu.Unlock()
				if snapshot("job_scheduler_workers", "worker_guid", preserved) != beforeWorker || snapshot("job_scheduler_worker_routes", "worker_guid", preserved) != beforeRoute {
					t.Fatal("uncertain or omitted original worker ownership changed")
				}
				for _, file := range files {
					if !strings.HasPrefix(file, filepath.Clean(os.Getenv("BOREALIS_TRAEFIK_DYNAMIC_CONFIG_DIR"))+string(os.PathSeparator)) {
						t.Fatal("fixture route escaped temporary directory")
					}
					if _, err := os.Stat(file); err != nil {
						t.Fatal("original route file removed under uncertainty", err)
					}
				}
				if mode == "unrelated site terminating" {
					var name string
					if err := m.store.db.QueryRowContext(ctx, `SELECT container_name FROM engine.job_scheduler_workers WHERE worker_guid=$1`, previousGUID).Scan(&name); err != nil || name != "site-worker-"+previousGUID {
						t.Fatal("unaffected worker was not reconciled", name, err)
					}
				}
				if mode == "delayed Service cleanup recovery" {
					mu.Lock()
					cleanupAllowed = true
					mu.Unlock()
					if err := m.reconcileK3sSiteWorkers(ctx); err != nil {
						t.Fatal("Service-only retirement could not reconcile", err)
					}
					var status string
					if err := m.store.db.QueryRowContext(ctx, `SELECT status FROM engine.job_scheduler_workers WHERE worker_guid=$1`, guid).Scan(&status); err != nil || status != schedulerWorkerStatusLost {
						t.Fatal("proved Service cleanup did not release old worker", err, status)
					}
				}
			}
			if snapshot("job_scheduler_work_items", "id", workIDs) != beforeWork {
				t.Fatal("worker reconciliation rewrote original work/execution evidence")
			}
		})
	}
	t.Run("accepted CREATE lost response", testSchedulerWorkerAcceptedCreateLostResponse)
}

func testSchedulerWorkerReadiness(t *testing.T) {
	m, ctx, _ := schedulerOwnershipFixture(t)
	t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "1")
	t.Setenv("BOREALIS_DEPLOYMENT_PROFILE_RANK", "2")
	t.Setenv("BOREALIS_TRAEFIK_DYNAMIC_CONFIG_DIR", t.TempDir())
	t.Setenv("BOREALIS_SITE_WORKER_IMAGE", "borealis-engine/site-worker:local")
	site := int64(8192609)
	snapshot := schedulerAdmissionSnapshot(site)
	guid := schedulerK3sSiteWorkerGUID(site)
	for key, value := range schedulerWorkerPolicySnapshot(site, guid) {
		snapshot[key] = value
	}
	snapshot["name"] = siteWorkerPodNameForSite(site)
	defer m.store.db.ExecContext(ctx, `DELETE FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1`, guid)
	defer m.store.db.ExecContext(ctx, `DELETE FROM engine.job_scheduler_workers WHERE worker_guid=$1`, guid)
	t.Cleanup(seedAdmissionPeer(t, m.store, ctx, "engine-one", "192.0.2.71"))
	owner := schedulerTestOwner(t, m, ctx, "readiness/"+newClusterUUID())
	var current atomic.Value
	var other atomic.Value
	var retireCount sync.Map
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req borealisOperatorCommandRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err == nil && req.Verb == "RetireSiteWorker" {
			if req.Params["reason"] == "worker_signing_mount_upgrade" {
				uid := cleanText(req.Params["expected_pod_uid"])
				if !vipScopeUUID(uid) {
					t.Error("retirement omitted native Pod UID")
				}
				count, _ := retireCount.LoadOrStore(uid, new(atomic.Int32))
				count.(*atomic.Int32).Add(1)
				if second, ok := other.Load().(map[string]any); ok && second != nil && second["uid"] == uid {
					other.Store(map[string]any(nil))
					_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "verb": req.Verb, "result": map[string]any{"ok": true}})
					return
				}
			}
			http.Error(w, "retirement unavailable", http.StatusServiceUnavailable)
			return
		} else if err != nil || req.Verb != "ListSiteWorkers" {
			t.Errorf("unexpected operator call %q: %v", req.Verb, err)
			http.Error(w, "unexpected call", http.StatusBadRequest)
			return
		}
		workers := []map[string]any{current.Load().(map[string]any)}
		if second, ok := other.Load().(map[string]any); ok && second != nil {
			workers = append(workers, second)
		}
		result := map[string]any{"workers": workers}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "verb": req.Verb, "result": result})
	}))
	defer server.Close()
	m.operator = &borealisOperatorClient{baseURL: server.URL, token: "fixture-token", httpClient: server.Client()}
	reconcile := func(ready, terminating bool) {
		t.Helper()
		snapshot["ready"] = ready
		delete(snapshot, "deletion_timestamp")
		var want error
		if terminating {
			snapshot["deletion_timestamp"] = "2026-12-11T12:00:00Z"
			want = errSchedulerWorkerTerminating
		}
		current.Store(copyMap(snapshot))
		if err := m.reconcileK3sSiteWorkers(owner); !errors.Is(err, want) {
			t.Fatalf("reconcile ready=%v terminating=%v: %v", ready, terminating, err)
		}
	}
	check := func(available bool) int64 {
		t.Helper()
		route, err := servingWorkerRoute(ctx, m.store.db, &site)
		if err != nil || (route != nil) != available {
			t.Fatalf("route available=%v want %v, err %v", route != nil, available, err)
		}
		var g int64
		if err := m.store.db.QueryRowContext(ctx, `SELECT generation FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1 AND status='active'`, guid).Scan(&g); err != nil {
			t.Fatal(err)
		}
		return g
	}
	reconcile(false, false)
	check(false)
	reconcile(true, false)
	before := check(true)
	// Keep the prior worker's accounting through withdrawal and replacement.
	const ledger = `{"version":1,"operations":{"original":{"job_id":7}}}`
	if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_worker_routes SET metadata_json=jsonb_set(metadata_json::jsonb,'{worker_admission}',$2::jsonb)::text WHERE worker_guid=$1`, guid, ledger); err != nil {
		t.Fatal(err)
	}
	old := copyMap(snapshot)
	if err := m.withdrawObservedWorkerPlacement(ctx, old); !errors.Is(err, errSchedulerOwnershipLost) {
		t.Fatal("withdrawal without scheduler ownership", err)
	}
	t.Setenv("BOREALIS_CLUSTER_SIZING_RANK", "3") // A successor may revoke the old Pod despite a different capacity profile.
	reconcile(true, true)
	after := check(false)
	reconcile(false, true)
	if after != before+1 || check(false) != after {
		t.Fatal("termination did not withdraw exactly once")
	}
	t.Setenv("BOREALIS_CLUSTER_SIZING_RANK", "2")
	snapshot["uid"] = newClusterUUID()
	reconcile(true, false)
	replacement := check(true)
	if err := m.withdrawObservedWorkerPlacement(owner, old); err != nil || check(true) != replacement {
		t.Fatal("stale termination affected replacement", err)
	}
	reconcile(false, false)
	check(false)
	reconcile(true, false)
	check(true)
	// Promotion withdraws the incumbent even if its Pod stays Ready and native
	// retirement fails. A retry must preserve both generation and accounting.
	t.Setenv("BOREALIS_STAGED_SITE_WORKER_IMAGE", os.Getenv("BOREALIS_SITE_WORKER_IMAGE"))
	snapshot["worker_signing_keys_hidden"] = false
	current.Store(copyMap(snapshot))
	second := schedulerAdmissionSnapshot(site + 1)
	for key, value := range schedulerWorkerPolicySnapshot(site+1, schedulerK3sSiteWorkerGUID(site+1)) {
		second[key] = value
	}
	second["name"], second["worker_signing_keys_hidden"] = siteWorkerPodNameForSite(site+1), false
	secondSite := site + 1
	secondGUID := cleanText(second["worker_guid"])
	secondMeta := schedulerWorkerRouteMetadataForHost(secondGUID, "10.43.2.8", 60022, 61012, "borealis-operator")
	secondMeta[schedulerWorkerPlacementKey] = schedulerWorkerPlacement(second)
	if err := seedSchedulerWorkerRoute(t, m, owner, secondGUID, cleanText(second["name"]), secondSite, 60022, secondMeta); err != nil {
		t.Fatal(err)
	}
	defer m.store.db.ExecContext(ctx, `DELETE FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1`, secondGUID)
	if route, err := servingWorkerRoute(ctx, m.store.db, &secondSite); err != nil || route == nil {
		t.Fatal("second site did not start with an eligible route", err)
	}
	other.Store(second)
	generation := check(true)
	for i := 0; i < 2; i++ {
		if err := m.reconcileK3sSiteWorkers(owner); err == nil || !strings.Contains(err.Error(), "worker_signing_mount_upgrade") {
			t.Fatalf("expected signing mount retirement failure, got %v", err)
		}
		if check(false) != generation+1 {
			t.Fatal("legacy worker eligibility did not withdraw exactly once")
		}
	}
	for uid, expected := range map[string]int32{cleanText(snapshot["uid"]): 2, cleanText(second["uid"]): 1} {
		counter, ok := retireCount.Load(uid)
		if !ok || counter.(*atomic.Int32).Load() != expected {
			t.Fatal("one site's failed retirement starved another site")
		}
	}
	if route, err := servingWorkerRoute(ctx, m.store.db, &secondSite); err != nil || route != nil {
		t.Fatal("second site retained its legacy route", err)
	}
	snapshot["worker_signing_keys_hidden"] = true
	reconcile(true, false)
	check(true)
	snapshot["kubernetes_phase"], snapshot["ready"] = "Failed", false
	current.Store(copyMap(snapshot))
	if err := m.reconcileK3sSiteWorkers(owner); err == nil || !strings.Contains(err.Error(), "retire terminal site-worker") {
		t.Fatalf("expected the retirement failure, got %v", err)
	}
	check(false)
	var retained bool
	if err := m.store.db.QueryRowContext(ctx, `SELECT metadata_json::jsonb->'worker_admission'=$2::jsonb FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1`, guid, ledger).Scan(&retained); err != nil || !retained {
		t.Fatal("worker accounting changed", err)
	}
}

func testSchedulerOldWorkerImage(t *testing.T) {
	m, ctx, _ := schedulerOwnershipFixture(t)
	t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "1")
	t.Setenv("BOREALIS_DEPLOYMENT_PROFILE_RANK", "1")
	t.Setenv("BOREALIS_TRAEFIK_DYNAMIC_CONFIG_DIR", t.TempDir())
	const old = "borealis-engine/site-worker:sha-111111111111"
	const target = "borealis-engine/site-worker:sha-222222222222"
	t.Setenv("BOREALIS_STAGED_SITE_WORKER_IMAGE", target)
	t.Setenv("BOREALIS_PREVIOUS_SITE_WORKER_IMAGE", old)
	const site = 8192608
	s := schedulerAdmissionSnapshot(site)
	guid := cleanText(s["worker_guid"])
	s["name"] = siteWorkerPodNameForSite(site)
	s["ready"], s["kubernetes_phase"], s["configured_image"] = true, "Running", old
	check := func(desired string, want bool) {
		t.Helper()
		got, err := m.reconcileWorkerImage(ctx, s, desired)
		if err != nil || got != want {
			t.Fatalf("image preservation = %v want %v err %v", got, want, err)
		}
	}
	check(target, false)
	metadata := schedulerWorkerRouteMetadataForHost(guid, "10.43.2.8", 60022, 61012, "borealis-operator")
	metadata[schedulerWorkerPlacementKey] = schedulerWorkerPlacement(s)
	owner := schedulerTestOwner(t, m, ctx, "handoff/"+newClusterUUID())
	defer m.store.db.ExecContext(ctx, `DELETE FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1`, guid)
	if err := seedSchedulerWorkerRoute(t, m, owner, guid, siteWorkerPodNameForSite(site), site, 60022, metadata); err != nil {
		t.Fatal(err)
	}
	check(target, true)
	s["operator_launch_image"] = ""
	check(target, false)
	s["operator_launch_image"] = old
	t.Setenv("BOREALIS_PREVIOUS_SITE_WORKER_IMAGE", target)
	check(target, true)
	s["configured_image"] = "borealis-engine/site-worker:sha-333333333333"
	check(target, false)
	s["configured_image"] = old
	s["ready"], s["kubernetes_phase"] = false, "Pending"
	check(target, false)
	s["ready"], s["kubernetes_phase"] = true, "Running"
	s["uid"] = newClusterUUID()
	check(target, false)
	s["configured_image"] = target
	s["ready"], s["kubernetes_phase"] = false, "Pending"
	check(old, true)
}

func testSchedulerWorkerAcceptedCreateLostResponse(t *testing.T) {
	m, ctx, insert := schedulerOwnershipFixture(t)
	t.Setenv("BOREALIS_TRAEFIK_DYNAMIC_CONFIG_DIR", t.TempDir())
	t.Setenv("BOREALIS_SITE_WORKER_IMAGE", "borealis-engine/site-worker:local")
	const site int64 = 8192010
	guid := schedulerK3sSiteWorkerGUID(site)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = m.store.db.ExecContext(cleanup, `DELETE FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1`, guid)
		_, _ = m.store.db.ExecContext(cleanup, `DELETE FROM engine.job_scheduler_workers WHERE worker_guid=$1`, guid)
	})
	id := insert("policy_fixture", `{"preserve":"original queued demand"}`)
	if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_work_items SET site_id=$1 WHERE id=$2`, site, id); err != nil {
		t.Fatal(err)
	}
	work := func() string {
		var raw string
		if err := m.store.db.QueryRowContext(ctx, `SELECT to_jsonb(t)::text FROM engine.job_scheduler_work_items t WHERE id=$1`, id).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	before := work()
	var mu sync.Mutex
	launches, accepted := 0, false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req borealisOperatorCommandRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if m.store.db.Stats().InUse != 0 {
			t.Error("SQL connection retained during operator HTTP")
		}
		mu.Lock()
		defer mu.Unlock()
		result := map[string]any{}
		switch req.Verb {
		case "ListSiteWorkers":
			workers := []map[string]any{}
			if accepted {
				workers = append(workers, schedulerWorkerPolicySnapshot(site, guid))
			}
			result["workers"] = workers
		case "LaunchSiteWorker":
			launches++
			accepted = true
			http.Error(w, "accepted CREATE response lost", http.StatusServiceUnavailable)
			return
		default:
			t.Errorf("unexpected operator action %s", req.Verb)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "verb": req.Verb, "result": result})
	}))
	defer server.Close()
	m.operator = &borealisOperatorClient{baseURL: server.URL, token: "fixture-token", httpClient: server.Client()}
	observed, err := m.reconcileSiteWorkerLifecycle(ctx, true, false, 300)
	if err == nil || observed {
		t.Fatal("ambiguous CREATE enabled further worker maintenance")
	}
	var status string
	if err := m.store.db.QueryRowContext(ctx, `SELECT status FROM engine.job_scheduler_workers WHERE worker_guid=$1`, guid).Scan(&status); err != nil || status != schedulerWorkerStatusStarting {
		t.Fatal("ambiguous CREATE discarded original Starting ownership", err, status)
	}
	if observed, err = m.reconcileSiteWorkerLifecycle(ctx, false, observed, 300); err != nil || observed {
		t.Fatal("ambiguous CREATE was retried before fresh inventory", err)
	}
	if observed, err = m.reconcileSiteWorkerLifecycle(ctx, true, observed, 300); err != nil || !observed {
		t.Fatal("fresh accepted Pod did not reconcile original identity", err)
	}
	if err := m.store.db.QueryRowContext(ctx, `SELECT status FROM engine.job_scheduler_workers WHERE worker_guid=$1`, guid).Scan(&status); err != nil || status != schedulerWorkerStatusRunning {
		t.Fatal("accepted Pod did not become observed running worker", err, status)
	}
	mu.Lock()
	defer mu.Unlock()
	if launches != 1 || work() != before {
		t.Fatal("lost response caused replacement or rewrote original work")
	}
}

func testWorkerObservationCommit(t *testing.T) {
	m, ctx, _ := schedulerOwnershipFixture(t)
	t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "1")
	const site int64 = 8192617
	guid := schedulerK3sSiteWorkerGUID(site)
	defer m.store.db.ExecContext(ctx, `DELETE FROM engine.job_scheduler_workers WHERE worker_guid=$1`, guid)
	defer m.store.db.ExecContext(ctx, `DELETE FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1`, guid)
	old := schedulerTestOwner(t, m, ctx, "worker-old/"+newClusterUUID())
	observe := func(owner context.Context, state schedulerWorkerObservation, port int64) error {
		metadata := schedulerWorkerRouteMetadataForHost(guid, "10.43.2.19", port, 61234, "borealis-operator")
		return m.upsertWorker(owner, guid, siteWorkerPodNameForSite(site), site, state, port, metadata)
	}
	code := int64(7)
	starting := schedulerWorkerObservation{status: schedulerWorkerStatusStarting, phase: "Pending", exitCode: &code}
	if err := observe(old, starting, 60012); err != nil {
		t.Fatal(err)
	}
	if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.cluster_application_leases SET expires_at=0 WHERE name='scheduler-leader'`); err != nil {
		t.Fatal(err)
	}
	current := schedulerTestOwner(t, m, ctx, "worker-new/"+newClusterUUID())
	running := schedulerWorkerObservation{status: schedulerWorkerStatusRunning, phase: "Running"}
	for _, port := range []int64{0, 60013} {
		if err := observe(old, running, port); !errors.Is(err, errSchedulerOwnershipLost) {
			t.Fatalf("stale observation at port %d: %v", port, err)
		}
	}
	// Force the worker-row write to fail after the new route has been staged.
	invalid := running
	invalid.status = "invalid\x00status"
	if err := observe(current, invalid, 60013); err == nil {
		t.Fatal("accepted an invalid worker row")
	}
	check := func(want schedulerWorkerObservation, port int64) {
		t.Helper()
		var status, phase string
		var exit *int64
		var gotPort int64
		err := m.store.db.QueryRowContext(ctx, `SELECT w.status,w.docker_state,w.exit_code,r.upstream_port
            FROM engine.job_scheduler_workers w JOIN engine.job_scheduler_worker_routes r USING(worker_guid) WHERE w.worker_guid=$1`, guid).Scan(&status, &phase, &exit, &gotPort)
		if err != nil || status != want.status || phase != want.phase || gotPort != port || (exit == nil) != (want.exitCode == nil) || (exit != nil && *exit != *want.exitCode) {
			t.Fatalf("worker status=%s phase=%s exit=%v route port=%d err=%v", status, phase, exit, gotPort, err)
		}
	}
	check(starting, 60012)
	if err := observe(current, running, 60013); err != nil {
		t.Fatal(err)
	}
	check(running, 60013)
	// The GUID survives replacement. A stale owner cannot clear the stop
	// time. The elected scheduler clears it when the worker returns.
	if err := m.stopWorker(current, guid, schedulerWorkerStatusLost); err != nil {
		t.Fatal(err)
	}
	if err := observe(old, running, 60013); !errors.Is(err, errSchedulerOwnershipLost) {
		t.Fatal("old owner could report a replacement", err)
	}
	checkStopped := func(want bool) {
		t.Helper()
		var stopped bool
		if err := m.store.db.QueryRowContext(ctx, `SELECT stopped_at IS NOT NULL FROM engine.job_scheduler_workers WHERE worker_guid=$1`, guid).Scan(&stopped); err != nil || stopped != want {
			t.Fatalf("stop time present=%t want=%t err=%v", stopped, want, err)
		}
	}
	checkStopped(true)
	if err := observe(current, running, 60013); err != nil {
		t.Fatal(err)
	}
	checkStopped(false)
	t.Run("successful launch across lease loss", func(t *testing.T) {
		const nextSite = site + 1
		nextGUID := schedulerK3sSiteWorkerGUID(nextSite)
		defer m.store.db.ExecContext(ctx, `DELETE FROM engine.job_scheduler_workers WHERE worker_guid=$1`, nextGUID)
		defer m.store.db.ExecContext(ctx, `DELETE FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1`, nextGUID)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var request borealisOperatorCommandRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Verb != "LaunchSiteWorker" {
				t.Errorf("unexpected operator command %q: %v", request.Verb, err)
				http.Error(w, "unexpected", http.StatusBadRequest)
				return
			}
			if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.cluster_application_leases SET expires_at=0 WHERE name='scheduler-leader'`); err != nil {
				t.Error(err)
				http.Error(w, "fixture unavailable", http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "verb": request.Verb, "result": map[string]any{"service": map[string]any{"cluster_ip": "10.43.2.8"}}})
		}))
		defer server.Close()
		m.operator = &borealisOperatorClient{baseURL: server.URL, token: "fixture-token", httpClient: server.Client()}
		err := m.spawnK3sSiteWorker(current, nextSite, "fixture", nextGUID, siteWorkerPodNameForSite(nextSite), 60022, 61012)
		if !errors.Is(err, errSchedulerOwnershipLost) {
			t.Fatalf("expected loss after launch, got %v", err)
		}
		var status string
		var routes int
		err = m.store.db.QueryRowContext(ctx, `SELECT status,(SELECT count(*) FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1)
            FROM engine.job_scheduler_workers WHERE worker_guid=$1`, nextGUID).Scan(&status, &routes)
		if err != nil || status != schedulerWorkerStatusStarting || routes != 0 {
			t.Fatalf("launch status=%q routes=%d: %v", status, routes, err)
		}
	})

}

func testIdlePreviousWorker(t *testing.T) {
	m, ctx, _ := schedulerOwnershipFixture(t)
	t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "1")
	t.Setenv("BOREALIS_DEPLOYMENT_PROFILE_RANK", "1")
	old := "docker.io/borealis-engine/site-worker@sha256:" + strings.Repeat("c", 64)
	next := "docker.io/borealis-engine/site-worker@sha256:" + strings.Repeat("d", 64)
	t.Setenv("BOREALIS_SITE_WORKER_IMAGE", next)
	t.Setenv("BOREALIS_STAGED_SITE_WORKER_IMAGE", next)
	t.Setenv("BOREALIS_PREVIOUS_SITE_WORKER_IMAGE", old)
	t.Setenv("BOREALIS_EQUIVALENT_SITE_WORKER_IMAGE", "")
	const site int64 = 8192668
	s := schedulerAdmissionSnapshot(site)
	guid := schedulerK3sSiteWorkerGUID(site)
	for key, value := range schedulerWorkerPolicySnapshot(site, guid) {
		s[key] = value
	}
	s["name"] = siteWorkerPodNameForSite(site)
	s["ready"], s["kubernetes_phase"], s["configured_image"] = true, "Running", old
	s["operator_launch_image"], s["worker_signing_keys_hidden"] = old, true
	uid := cleanText(s["uid"])
	owner := schedulerTestOwner(t, m, ctx, "idle-rotation/"+newClusterUUID())
	defer m.store.db.ExecContext(ctx, "DELETE FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1", guid)
	defer m.store.db.ExecContext(ctx, "DELETE FROM engine.job_scheduler_workers WHERE worker_guid=$1", guid)
	meta := schedulerWorkerRouteMetadataForHost(guid, "10.43.2.8", 60022, 61012, "borealis-operator")
	meta[schedulerWorkerPlacementKey] = schedulerWorkerPlacement(s)
	if err := m.upsertWorker(owner, guid, cleanText(s["name"]), site, schedulerWorkerObservation{status: schedulerWorkerStatusRunning, phase: "Running"}, 60022, meta); err != nil {
		t.Fatal(err)
	}
	charge := map[string]any{"job_id": 91, "site_id": site, "route_generation": 1, "pod_uid": uid, "node_name": s["node_name"], "kind": "quick_job_run", "agent_guid": "A82D1DE4-B6CE-4848-B30E-E0B9EAA10F11"}
	setCharge := func(pod string) {
		t.Helper()
		charge["pod_uid"] = pod
		ledger := mustJSON(map[string]any{"version": 1, "operations": map[string]any{strings.Repeat("b", 32): charge}})
		if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_worker_routes SET metadata_json=jsonb_set(metadata_json::jsonb,'{worker_admission}',$2::jsonb)::text WHERE worker_guid=$1`, guid, ledger); err != nil {
			t.Fatal(err)
		}
		if _, err := m.store.db.ExecContext(ctx, "UPDATE engine.job_scheduler_workers SET claimed_count=1 WHERE worker_guid=$1", guid); err != nil {
			t.Fatal(err)
		}
	}
	setCharge(uid)
	if retire, err := m.withdrawIdlePreviousWorker(owner, s, next); err != nil || retire {
		t.Fatal("busy original worker retired", retire, err)
	}
	// A previous incarnation's uncertain receipt remains charged after this otherwise idle Pod rotates.
	setCharge(newClusterUUID())
	wrong := copyMap(s)
	wrong["uid"] = newClusterUUID()
	if retire, err := m.withdrawIdlePreviousWorker(owner, wrong, next); err != nil || retire {
		t.Fatal("different incarnation retired", retire, err)
	}
	t.Setenv("BOREALIS_EQUIVALENT_SITE_WORKER_IMAGE", old)
	if retire, err := m.withdrawIdlePreviousWorker(owner, s, next); err != nil || retire {
		t.Fatal("equivalent image caused a needless rotation", retire, err)
	}
	t.Setenv("BOREALIS_EQUIVALENT_SITE_WORKER_IMAGE", "")
	if retire, err := m.withdrawIdlePreviousWorker(ctx, s, next); err == nil || retire {
		t.Fatal("standby could rotate a worker", retire, err)
	}
	// A busy Pod can survive more than one promotion. Its admitted UID and
	// Operator-attested launch image still identify the worker to retire.
	t.Setenv("BOREALIS_PREVIOUS_SITE_WORKER_IMAGE", next)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req borealisOperatorCommandRequest
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("invalid Operator request")
			w.WriteHeader(400)
			return
		}
		switch req.Verb {
		case "ListSiteWorkers":
			writeJSON(w, 200, map[string]any{"ok": true, "verb": req.Verb, "result": map[string]any{"workers": []any{s}}})
		case "RetireSiteWorker":
			if req.Params["reason"] != "stale_image" || req.Params["expected_pod_uid"] != uid || req.Params["worker_guid"] != guid {
				t.Error("graceful retirement not bound to previous Pod")
			}
			requests.Add(1)
			http.Error(w, "response lost", http.StatusServiceUnavailable)
		default:
			t.Error("unexpected command while previous worker still present", req.Verb)
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	m.operator = &borealisOperatorClient{baseURL: server.URL, token: "fixture", httpClient: server.Client()}
	for i := int32(1); i <= 2; i++ {
		if err := m.reconcileK3sSiteWorkers(owner); !errors.Is(err, errSchedulerWorkerTerminating) || requests.Load() != i {
			t.Fatal("reconcile did not retry graceful exact-UID retirement", requests.Load(), err)
		}
	}
	var fenced bool
	if err := m.store.db.QueryRowContext(ctx, `SELECT generation=2 AND metadata_json::jsonb->>'fenced_worker_pod_uid'=$2 AND metadata_json::jsonb->'worker_placement'='null'::jsonb AND metadata_json::jsonb->'worker_replacement_pending'='true'::jsonb AND (SELECT count(*) FROM jsonb_each(metadata_json::jsonb#>'{worker_admission,operations}'))=1 FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1`, guid, uid).Scan(&fenced); err != nil || !fenced {
		t.Fatal("withdrawal lost the original charge or changed generation twice", fenced, err)
	}
}

func TestProtectedSchedulerWorkerMaintenance(t *testing.T) {
	t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "true")
	const image = "borealis-engine/site-worker:local"
	t.Setenv("BOREALIS_STAGED_SITE_WORKER_IMAGE", image)
	t.Setenv("BOREALIS_SITE_WORKER_IMAGE", image)
	ctx := context.Background()
	origin := newExpansionTrial()
	origin.now = time.Now().UTC()
	origin.g.until = origin.now.Add(time.Minute)
	for _, obj := range []map[string]any{origin.cr, origin.db} {
		clusterSSHStorageMap(obj, "metadata")["generation"] = json.Number("1")
	}
	w := expansionWriter{proof: origin.p, origin: origin.origin, runtime: &expansionRuntime{}}
	sample, ok := runtimeFixtureFor(origin, 1, 1).sample(w)
	if !ok {
		t.Fatal("invalid single-member fixture")
	}
	w.runtime.latest.Store(&sample)
	var inventory atomic.Value
	var lists atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		var command borealisOperatorCommandRequest
		if err := json.NewDecoder(req.Body).Decode(&command); err != nil || command.Verb != "ListSiteWorkers" {
			t.Errorf("unexpected maintenance %q", command.Verb)
			http.Error(rw, "forbidden", http.StatusForbidden)
			return
		}
		lists.Add(1)
		_ = json.NewEncoder(rw).Encode(map[string]any{"ok": true, "verb": command.Verb, "result": map[string]any{"workers": inventory.Load()}})
	}))
	defer server.Close()
	// No SQL handle. Even a valid current sample cannot authorize cleanup
	// of ambiguous placement or a Starting write for a held launch.
	m := goSchedulerManager{cfg: gatewayConfig{protected: &w}, operator: &borealisOperatorClient{baseURL: server.URL, token: "fixture-token", httpClient: server.Client()}}
	inventory.Store([]map[string]any{})
	if observed, err := m.reconcileSiteWorkerLifecycle(ctx, true, false, 60); err != nil || observed {
		t.Fatal(observed, err)
	}
	if observed, err := m.reconcileSiteWorkerLifecycle(ctx, false, true, 60); err != nil || observed || lists.Load() != 1 {
		t.Fatal("cached inventory reused for maintenance", err)
	}
	guid := schedulerK3sSiteWorkerGUID(1)
	if err := m.spawnK3sSiteWorker(ctx, 1, "site", guid, "worker", 1, 2); !errors.Is(err, errExpansionHeld) {
		t.Fatal("launch was not held", err)
	}
	if err := m.runSiteWorkerRecreate(ctx, map[string]any{"worker_guid": guid}); !errors.Is(err, errExpansionHeld) {
		t.Fatal("recreate was not held", err)
	}
	for _, mode := range []string{"failed", "signing", "wrong route", "revoked"} {
		pod := schedulerWorkerPolicySnapshot(1, guid)
		pod["worker_signing_keys_hidden"] = true
		switch mode {
		case "failed":
			pod["kubernetes_phase"] = "Failed"
		case "signing":
			pod["worker_signing_keys_hidden"] = false
		case "wrong route":
			pod["network_mode"] = "host"
		case "revoked":
			w.runtime.revoke()
		}
		inventory.Store([]map[string]any{pod})
		if err := m.reconcileK3sSiteWorkers(ctx); !errors.Is(err, errExpansionHeld) {
			t.Fatal(mode, err)
		}
	}
	if lists.Load() != 5 {
		t.Fatalf("inventory observations %d", lists.Load())
	}
}
