package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func submitAgentResultHTTP(t *testing.T, store *postgresOperatorStore, r schedulerAgentResult, wantStatus int) {
	t.Helper()
	token := workerReporterFixture(t, r.Site, r.Pod)
	mux := http.NewServeMux()
	registerInternalSchedulerRoutes(mux, &authService{store: store}, nil, nil)
	raw, _ := json.Marshal(r)
	req := httptest.NewRequest("POST", "/api/internal/job-scheduler/agent-result", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != wantStatus {
		t.Fatalf("result HTTP %d, want %d: %s", w.Code, wantStatus, w.Body.String())
	}
	if wantStatus == http.StatusOK {
		expected := mustJSON(map[string]any{"status": "committed", "job_id": r.Job, "worker_operation": map[string]any{"token": r.Token, "version": 1}})
		if !sameClusterSSHStoredJSON(w.Body.Bytes(), []byte(expected), 0) {
			t.Fatal("unexpected replay acknowledgement")
		}
	}
}

func TestSchedulerPostgresAgentResultHandoff(t *testing.T) {
	t.Setenv("BOREALIS_OPERATOR_SECRET", strings.Repeat("fixture-", 8))
	t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "1")
	f := newPolicyEnforcementSQLFixture(t)
	ctx, db := f.ctx, f.m.store.db
	node := "rc-result-" + newClusterUUID()
	t.Cleanup(seedAdmissionPeer(t, f.m.store, ctx, node, "192.0.2.136"))
	worker, pod := schedulerK3sSiteWorkerGUID(f.siteID), newClusterUUID()
	name := siteWorkerPodNameForSite(f.siteID)
	r := schedulerAgentResult{Site: f.siteID, Pod: pod, Generation: 1, Agent: f.guid, Token: strings.ReplaceAll(newClusterUUID(), "-", ""), Status: "Completed", Stdout: "reported ✓\n", Stderr: ""}
	if err := db.QueryRowContext(ctx, `INSERT INTO engine.activity_history(hostname,script_name,script_path,status,ran_at) VALUES($1,'fixture','fixture','Running',1) RETURNING id`, f.hostname).Scan(&r.Job); err != nil {
		t.Fatal(err)
	}
	ref := map[string]any{"job_id": r.Job, "node_name": node, "pod_uid": pod, "route_generation": 1, "site_id": f.siteID, "kind": "quick_job_run", "agent_guid": r.Agent}
	op := copyMap(ref)
	op["version"], op["token"], op["worker_guid"], op["grant_nonce"] = 1, r.Token, worker, strings.Repeat("a", 32)
	f.exec(`UPDATE engine.activity_history SET metadata_json=$1 WHERE id=$2`, mustJSON(map[string]any{"worker_operation": op}), r.Job)
	placement := map[string]any{"version": 1, "worker_guid": worker, "site_id": f.siteID, "route_generation": 1, "pod_uid": pod, "pod_name": name, "node_name": node, "profile_rank": 0}
	meta := map[string]any{"worker_placement": placement, "worker_admission": map[string]any{"version": 1, "operations": map[string]any{r.Token: ref}}}
	f.exec(`INSERT INTO engine.job_scheduler_worker_routes(worker_guid,site_id,container_name,route_name,route_path_prefix,route_file_path,upstream_scheme,upstream_host,upstream_port,status,generation,metadata_json,created_at,updated_at)
		VALUES($1,$2,$3,$3,'/worker','fixture','http','10.43.12.3',60020,'active',1,$4,1,1)`, worker, f.siteID, name, mustJSON(meta))
	f.exec(`INSERT INTO engine.job_scheduler_workers(worker_guid,container_name,site_id,status,started_at,last_seen_at,claimed_count,created_at,updated_at) VALUES($1,$2,$3,'running',1,1,1,1,1)`, worker, name, f.siteID)
	held, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Rollback()
	if e := settledExpansionEffects(ctx, held, trialInstallation); e != errOutstandingReceipts {
		t.Fatal("live route charge must prevent drain but permit settlement", e)
	}
	if err := held.Rollback(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM engine.job_scheduler_work_items WHERE kind=$1 AND site_id=$2`, agentResultKind, f.siteID)
	})
	submit := func(report schedulerAgentResult, want bool) {
		t.Helper()
		ack, err := report.submit(ctx, db)
		if err != nil || ack != want {
			t.Fatalf("ack=%v want=%v err=%v", ack, want, err)
		}
	}
	assertActivity := func(status string, count int64) {
		t.Helper()
		var gotStatus string
		var gotCount int64
		if err := db.QueryRowContext(ctx, `SELECT h.status,w.claimed_count FROM engine.activity_history h,engine.job_scheduler_workers w WHERE h.id=$1 AND w.worker_guid=$2`, r.Job, worker).Scan(&gotStatus, &gotCount); err != nil || gotStatus != status || count != gotCount {
			t.Fatalf("activity=%s count=%d err=%v", gotStatus, gotCount, err)
		}
	}
	submitAgentResultHTTP(t, f.m.store, r, http.StatusAccepted)
	submit(r, false)
	// Changing the queue status cannot manufacture an elected acknowledgement.
	f.exec(`UPDATE engine.job_scheduler_work_items SET status=$1 WHERE kind=$2 AND site_id=$3`, agentResultCommitted, agentResultKind, r.Site)
	if _, err := r.submit(ctx, db); !errors.Is(err, errResultBinding) {
		t.Fatal("unverified queue acknowledgement", err)
	}
	f.exec(`UPDATE engine.job_scheduler_work_items SET status=$1 WHERE kind=$2 AND site_id=$3`, agentResultPending, agentResultKind, r.Site)
	conflict := r
	conflict.Stdout = "different"
	if _, err := conflict.submit(ctx, db); !errors.Is(err, errResultBinding) {
		t.Fatal("conflicting pending report", err)
	}
	if err := f.m.processAgentResults(ctx); err == nil {
		t.Fatal("unelected scheduler consumed result")
	}
	assertActivity("Running", 1)
	previous := r
	r.Pod, r.Generation = newClusterUUID(), 2
	placement["pod_uid"], placement["route_generation"] = r.Pod, 2
	f.exec(`UPDATE engine.job_scheduler_worker_routes SET generation=2,metadata_json=$2 WHERE worker_guid=$1`, worker, mustJSON(meta))
	if err := f.m.processAgentResults(f.owner); err == nil {
		t.Fatal("settled via replaced Pod")
	}
	assertActivity("Running", 1)
	if _, err := previous.submit(ctx, db); err == nil {
		t.Fatal("replaced Pod still authorized")
	}
	submit(r, false)
	// Withhold the original charge. Neither the receipt nor the acknowledgement
	// can become visible if the capacity update fails.
	f.exec(`UPDATE engine.job_scheduler_workers SET claimed_count=0 WHERE worker_guid=$1`, worker)
	if err := f.m.processAgentResults(f.owner); err == nil {
		t.Fatal("unaccounted capacity accepted")
	}
	assertActivity("Running", 0)
	f.exec(`UPDATE engine.job_scheduler_workers SET claimed_count=1 WHERE worker_guid=$1`, worker)
	f.exec(`UPDATE engine.job_scheduler_work_items SET available_at=0 WHERE kind=$1 AND site_id=$2`, agentResultKind, f.siteID)
	f.exec(`DELETE FROM engine.cluster_application_leases WHERE name='scheduler-leader'`)
	next := schedulerTestOwner(t, f.m, ctx, "successor/"+newClusterUUID())
	if err := f.m.processAgentResults(next); err != nil {
		t.Fatal(err)
	}
	assertActivity("Success", 0)
	var output string
	if err := db.QueryRowContext(ctx, `SELECT stdout FROM engine.activity_history WHERE id=$1`, r.Job).Scan(&output); err != nil || output != r.Stdout {
		t.Fatal("result output missing", err)
	}
	submitAgentResultHTTP(t, f.m.store, r, http.StatusOK)
	submit(r, true)
	conflict = r
	conflict.Status = "Failed"
	if _, err := conflict.submit(ctx, db); !errors.Is(err, errResultBinding) {
		t.Fatal("conflicting committed report", err)
	}
	if _, err := previous.submit(ctx, db); err == nil {
		t.Fatal("old Pod received acknowledgement")
	}
	f.exec(`UPDATE engine.activity_history SET stdout='changed after commit' WHERE id=$1`, r.Job)
	if _, err := r.submit(ctx, db); !errors.Is(err, errResultBinding) {
		t.Fatal("acknowledged changed activity output", err)
	}
	f.exec(`UPDATE engine.activity_history SET stdout=$1 WHERE id=$2`, r.Stdout, r.Job)
	// After cached acknowledgement expiry, only the elected scheduler can
	// certify the retained tombstone again; the charge stays at zero.
	f.exec(`DELETE FROM engine.job_scheduler_work_items WHERE kind=$1 AND site_id=$2`, agentResultKind, r.Site)
	submit(r, false)
	if err := f.m.processAgentResults(next); err != nil {
		t.Fatal(err)
	}
	submit(r, true)
	f.exec(`UPDATE engine.devices SET status='revoked' WHERE guid=$1`, r.Agent)
	if _, err := r.submit(ctx, db); err == nil {
		t.Fatal("revoked device received acknowledgement")
	}
	assertActivity("Success", 0)
}

func TestAgentResultHTTPRejectsInvalidIdentityAndInput(t *testing.T) {
	t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "1")
	now := time.Now().Unix()
	claims, _ := json.Marshal(map[string]any{"aud": []string{workerIdentityAudience}, "iat": now, "exp": now + 600})
	token := "fixture." + base64.RawURLEncoding.EncodeToString(claims) + ".fixture"
	for _, tc := range []struct {
		method, token, body string
		want                int
	}{
		{"GET", "", "", http.StatusMethodNotAllowed},
		{"POST", "", "{}", 401},
		{"POST", token, "{}", 400},
		{"POST", token, `{"site_id":1,"site_id":1}`, 400},
	} {
		req := httptest.NewRequest(tc.method, "/api/internal/job-scheduler/agent-result", strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+tc.token)
		w := httptest.NewRecorder()
		schedulerAgentResultHandler(nil).ServeHTTP(w, req)
		if w.Code != tc.want || strings.Contains(w.Body.String(), token) {
			t.Fatal(w.Code)
		}
	}
}

func workerReporterFixture(t *testing.T, site int64, pod string) string {
	t.Helper()
	now := time.Now().Unix()
	claims, _ := json.Marshal(map[string]any{"aud": []string{workerIdentityAudience}, "iat": now, "exp": now + 600})
	token := "fixture." + base64.RawURLEncoding.EncodeToString(claims) + ".fixture"
	kube := workerIdentityKubeFixture(t, site, pod, token, "serving")
	t.Cleanup(kube.Close)
	operator := borealisOperator{secret: []byte(os.Getenv("BOREALIS_OPERATOR_SECRET")), namespace: "borealis", kube: &kubernetesAPIClient{baseURL: kube.URL, token: "operator-fixture", httpClient: kube.Client()}}
	bridge := httptest.NewServer(operator.handler())
	t.Cleanup(bridge.Close)
	t.Setenv("BOREALIS_OPERATOR_BASE_URL", bridge.URL)
	return token
}
