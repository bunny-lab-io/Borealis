package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestProtectedOperatorExclusiveEdge(t *testing.T) {
	w, p := testLaunchObservation(t)
	o := borealisOperator{protected: w}
	t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "1")
	t.Setenv("BOREALIS_INSTALLATION_ID", p.Origin.Installation)
	for _, tc := range []struct {
		vip, direct string
		ok          bool
	}{{"", "", false}, {"10.0.2.10", "10.0.2.11", false}, {"", "10.0.2.11", true}, {"10.0.2.10", "", true}, {"", "192.0.2.11", false}, {"", "127.0.0.1", false}} {
		t.Setenv("BOREALIS_CLUSTER_EDGE_VIP", tc.vip)
		t.Setenv("BOREALIS_ENGINE_DIRECT_EDGE_IP", tc.direct)
		if o.protectedEdge() != tc.ok {
			t.Fatalf("edge selection %v", tc)
		}
	}
}

func TestProtectedWorkerCredentialAudience(t *testing.T) {
	w, p := testLaunchObservation(t)
	t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "1")
	t.Setenv("BOREALIS_INSTALLATION_ID", p.Origin.Installation)
	t.Setenv("BOREALIS_ENGINE_DIRECT_EDGE_IP", "10.0.2.11")
	t.Setenv("BOREALIS_CLUSTER_EDGE_VIP", "")
	if protectedBuild {
		o := borealisOperator{protected: w}
		for _, key := range []string{"BOREALIS_SITE_WORKER_RUNTIME_SECRET_NAME", "BOREALIS_API_BACKEND_RUNTIME_SECRET_NAME"} {
			t.Setenv(key, initialAppSecret)
			if o.protectedEdge() {
				t.Fatal("accepted application Secret as a runtime configuration source")
			}
			t.Setenv(key, "")
		}
	}
	for _, protection := range []*expansionWriter{nil, w} {
		o := borealisOperator{namespace: "borealis", protected: protection}
		pod := o.siteWorkerPodManifest("site-worker-site-1", "site-worker-site-1", "10.43.0.2", 1, "Site", "site", schedulerK3sSiteWorkerGUID(1), "fixture", "small", borealisOperatorResourceProfile{}, 56001, 61001)
		spec := pod["spec"].(map[string]any)
		worker := spec["containers"].([]map[string]any)[0]
		if strings.Contains(mustJSON(spec["initContainers"]), initialAppSecret) || strings.Contains(mustJSON(worker["envFrom"]), initialAppSecret) {
			t.Fatal("Worker credential audience expanded")
		}
		var got, want []map[string]any
		for _, env := range worker["env"].([]map[string]any) {
			if env["name"] == "BOREALIS_DB_SSLMODE" || env["name"] == "BOREALIS_DATABASE_URL" {
				got = append(got, env)
			}
		}
		if protectedBuild && protection != nil {
			want = []map[string]any{initialApplicationURL(), {"name": "BOREALIS_DB_SSLMODE", "value": "require"}}
		}
		if !sourceJSONEqual(got, want) {
			t.Fatal("unexpected Site Worker database bindings")
		}
	}
}

func testProtectedWorkerLaunch(t *testing.T, ctx context.Context, db *sql.DB, w expansionWriter) {
	const site int64 = 426
	guid := schedulerK3sSiteWorkerGUID(site)
	name := siteWorkerPodNameForSite(site)
	image := "borealis-engine/site-worker:sha-123456789abc"
	leader := "worker-fixture/" + newClusterUUID()
	t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "1")
	t.Setenv("BOREALIS_OPERATOR_SECRET", strings.Repeat("fixture-", 8))
	t.Setenv("BOREALIS_SITE_WORKER_IMAGE", image)
	t.Setenv("BOREALIS_DEPLOYMENT_PROFILE_RANK", "0")
	t.Setenv("BOREALIS_CLUSTER_SIZING_RANK", "0")
	_, err := db.ExecContext(ctx, "INSERT INTO engine.cluster_application_leases(name,holder,expires_at,updated_at) VALUES('scheduler-leader',$1,$2,$3)", leader, time.Now().Unix()+20, time.Now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, table := range []string{"job_scheduler_worker_routes", "job_scheduler_workers"} {
			if _, err := db.ExecContext(ctx, "DELETE FROM engine."+table+" WHERE worker_guid=$1 AND site_id=$2", guid, site); err != nil {
				t.Error(err)
			}
		}
		if _, err := db.ExecContext(ctx, "DELETE FROM engine.cluster_application_leases WHERE name='scheduler-leader' AND holder=$1", leader); err != nil {
			t.Error(err)
		}
	}()
	pool := sql.OpenDB(protectedConnector{pool: db, writer: w})
	defer pool.Close()
	pool.SetMaxOpenConns(1)
	owner := context.WithValue(ctx, schedulerOwnerContextKey{}, leader)
	m := goSchedulerManager{cfg: gatewayConfig{protected: &w}, store: &postgresOperatorStore{db: pool}}
	testProtectedWorkRenewal(t, owner, db, &m, leader)
	var submits atomic.Int32
	var inventory atomic.Value
	inventory.Store([]map[string]any{})
	o := borealisOperator{protected: &w, secret: []byte(strings.Repeat("fixture-", 8))}
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		var cmd borealisOperatorCommandRequest
		if json.NewDecoder(r.Body).Decode(&cmd) != nil {
			t.Error("command")
			return
		}
		switch cmd.Verb {
		case "LaunchSiteWorker":
			if _, err := o.authorizeLaunch(r, cmd); err != nil {
				t.Error("invalid launch", err)
			}
			submits.Add(1)
			// Ambiguous delivery. Never use a successful POST as readback either.
			rw.WriteHeader(502)
		case "ListSiteWorkers":
			_ = json.NewEncoder(rw).Encode(map[string]any{"ok": true, "verb": cmd.Verb, "result": map[string]any{"workers": inventory.Load()}})
		default:
			t.Errorf("unexpected operator mutation %q", cmd.Verb)
		}
	}))
	defer server.Close()
	m.operator = &borealisOperatorClient{baseURL: "%not-a-url", token: "fixture", httpClient: server.Client()}
	issue := func() error { return m.spawnK3sSiteWorker(owner, site, "test", guid, name, 60020, 61000) }
	exists := func(status string) bool {
		var ok bool
		if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT FROM engine.job_scheduler_workers WHERE worker_guid=$1 AND site_id=$2 AND ($3='' OR status=$3))", guid, site, status).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if err := issue(); err == nil || exists("") {
		t.Fatal("pre-send refusal reserved a launch", err)
	}
	m.operator.baseURL = server.URL
	if err := issue(); err == nil || !exists("starting") || submits.Load() != 1 {
		t.Fatal("uncertain launch not charged", err, submits.Load())
	}
	if err := issue(); err == nil || submits.Load() != 1 {
		t.Fatal("duplicate launch")
	}
	pod := schedulerWorkerPolicySnapshot(site, guid)
	pod["configured_image"], pod["name"], pod["node_name"], pod["uid"], pod["worker_signing_keys_hidden"] = image, name, "test-node-3", newClusterUUID(), true
	inventory.Store([]map[string]any{pod})
	if err := m.reconcileK3sSiteWorkers(owner); err == nil || !exists("starting") {
		t.Fatal("routed without observed Service", err)
	}
	service := o.siteWorkerServiceManifest(name, site, "test", "test", guid, 60020, 61000)
	service = operatorInventoryClone(t, service)
	clusterSSHStorageMap(service, "spec")["clusterIP"] = pod["service_cluster_ip"]
	attachBorealisSiteWorkerServiceSummary(pod, summarizeBorealisSiteWorkerService(service), "borealis")
	inventory.Store([]map[string]any{pod})
	if err := m.reconcileK3sSiteWorkers(owner); err != nil || !exists("running") {
		t.Fatal("native readback failed", err)
	}
	var active bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1 AND site_id=$2 AND status='active' AND metadata_json::jsonb#>>'{worker_placement,pod_uid}'=$3)", guid, site, pod["uid"]).Scan(&active); err != nil || !active || submits.Load() != 1 {
		t.Fatal("readback missed exact native identity", err)
	}
}

func TestProtectedOperatorServiceEvidence(t *testing.T) {
	for _, mode := range []string{"valid", "missing", "deleting", "duplicate", "selector", "port", "wrong-address", "incomplete"} {
		t.Run(mode, func(t *testing.T) {
			pod, svc := operatorInventoryFixture(t, false)
			inventory, err := projectOperatorSiteWorkerInventory([]map[string]any{pod}, []map[string]any{svc}, "borealis")
			if err != nil {
				t.Fatal(err)
			}
			worker := summarizeBorealisSiteWorkerPod(pod)
			guid := schedulerK3sSiteWorkerGUID(7)
			host, _ := schedulerK3sSiteWorkerServiceHost(worker)
			if protectedWorkerService(worker, 7, guid, host) {
				t.Fatal("trusted annotation without Service")
			}
			service := &inventory.Services[0]
			switch mode {
			case "missing":
				inventory.Services = nil
			case "deleting":
				now := time.Now().UTC().Format(time.RFC3339)
				service.Metadata.DeletionTimestamp = &now
			case "duplicate":
				inventory.Services = append(inventory.Services, *service)
			case "selector":
				delete(service.Selector, "borealis.io/site-id")
			case "port":
				service.Ports[0].Port++
			case "wrong-address":
				ip := "10.43.0.13"
				service.ClusterIP = &ip
			case "incomplete":
				inventory = nil
			}
			bound := protectedServiceBindings([]map[string]any{pod}, inventory)
			if bound[cleanText(worker["uid"])] == guid {
				attachBorealisSiteWorkerServiceSummary(worker, summarizeBorealisSiteWorkerService(svc), "borealis")
			}
			if protectedWorkerService(worker, 7, guid, host) != (mode == "valid") {
				t.Fatal("effective service identity", mode)
			}
		})
	}
}

type rejectBareHeartbeat struct{ t *testing.T }

func (r rejectBareHeartbeat) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	r.t.Fatal("used raw scheduler lease transport for private work progress")
	return nil, errExpansionHeld
}

func TestProtectedSchedulerNoBareRenewal(t *testing.T) {
	pool := sql.OpenDB(protectedConnector{})
	defer pool.Close()
	m := goSchedulerManager{cfg: gatewayConfig{protected: &expansionWriter{}}, store: &postgresOperatorStore{db: pool}, leaseTransport: rejectBareHeartbeat{t}}
	ctx := context.WithValue(context.Background(), schedulerOwnerContextKey{}, "owner")
	if ok, err := m.heartbeatWorkItem(ctx, schedulerWorkItem{ID: 1, LeaseOwner: "owner", AttemptCount: 1}); ok || !errors.Is(err, errExpansionHeld) {
		t.Fatal("unbound heartbeat", err)
	}
}

func testProtectedWorkRenewal(t *testing.T, owner context.Context, db *sql.DB, m *goSchedulerManager, leader string) {
	t.Helper()
	m.leaseTransport = rejectBareHeartbeat{t}
	now := time.Now().Unix()
	item := schedulerWorkItem{LeaseOwner: leader, AttemptCount: 1, Kind: schedulerKindScheduledRun}
	if err := db.QueryRowContext(owner, `INSERT INTO engine.job_scheduler_work_items(kind,lane,payload_json,status,attempt_count,priority,available_at,created_at,updated_at,lease_owner,lease_expires_at)
  VALUES($1,'scheduled_job','{}',$2,1,1,$3,$3,$3,$4,$5) RETURNING id`, item.Kind, workStatusRunning, now, leader, now+30).Scan(&item.ID); err != nil {
		t.Fatal(err)
	}
	defer db.ExecContext(owner, "DELETE FROM engine.job_scheduler_work_items WHERE id=$1", item.ID)
	if ok, err := m.heartbeatWorkItem(owner, item); !ok || err != nil {
		t.Fatal("bound heartbeat", err)
	}
	grant := m.cfg.protected.runtime.latest.Load()
	held := *grant
	held.settlement = true
	m.cfg.protected.runtime.latest.Store(&held)
	ok, err := m.heartbeatWorkItem(owner, item)
	m.cfg.protected.runtime.latest.Store(grant)
	if ok || !errors.Is(err, errExpansionHeld) {
		t.Fatal("renewed while settlement only", err)
	}
	rec := schedulerExecutionRecord{ID: fmt.Sprintf("work:%d:work", item.ID), State: "dispatching", Generation: 1, Holder: leader}
	if err := db.QueryRowContext(owner, `INSERT INTO engine.activity_history(hostname,script_path,script_name,script_type,ran_at,status,metadata_json)
 VALUES('fixture','fixture','fixture','shell',1,'Running',$1) RETURNING id`, mustJSON(map[string]any{"scheduler_execution_id": rec.ID})).Scan(&rec.ActivityID); err != nil {
		t.Fatal(err)
	}
	defer db.ExecContext(owner, "DELETE FROM engine.activity_history WHERE id=$1", rec.ActivityID)
	if _, err := db.ExecContext(owner, "UPDATE engine.job_scheduler_work_items SET payload_json=$1 WHERE id=$2", mustJSON(map[string]any{"executions": map[string]any{"work": rec}}), item.ID); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(owner, schedulerWorkContextKey{}, item)
	if err := m.markScheduledActivityFailed(ctx, rec.ActivityID, "reply missing"); err != nil {
		t.Fatal(err)
	}
	var stderr string
	if err := db.QueryRowContext(ctx, "SELECT stderr FROM engine.activity_history WHERE id=$1", rec.ActivityID).Scan(&stderr); err != nil || !strings.Contains(stderr, rec.ID) {
		t.Fatal("missing pending diagnostic", err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE engine.activity_history SET status='Success',finished_at=$1,stderr='original' WHERE id=$2", now, rec.ActivityID); err != nil {
		t.Fatal(err)
	}
	if err := m.markScheduledActivityFailed(ctx, rec.ActivityID, "reply missing"); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, "SELECT stderr FROM engine.activity_history WHERE id=$1", rec.ActivityID).Scan(&stderr); err != nil || stderr != "original" {
		t.Fatal("corrupted terminal evidence", err)
	}
}
