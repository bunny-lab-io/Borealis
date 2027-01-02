package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testBoundWorker(t *testing.T, ctx context.Context, db *sql.DB, w expansionWriter, g expansionGrant) {
	t.Run("launch", func(t *testing.T) { testProtectedWorkerLaunch(t, ctx, db, w) })
	site := int64(427)
	t.Setenv("BOREALIS_OPERATOR_SECRET", strings.Repeat("fixture-", 8))
	t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "1")
	node := "test-node-3"
	t.Cleanup(seedAdmissionPeer(t, &postgresOperatorStore{db: db}, ctx, node, "192.0.2.222"))
	guid, pod := schedulerK3sSiteWorkerGUID(site), newClusterUUID()
	name := siteWorkerPodNameForSite(site)
	placement := map[string]any{"version": 1, "worker_guid": guid, "site_id": site, "route_generation": 1, "pod_uid": pod, "pod_name": name, "node_name": node, "profile_rank": 0}
	meta := map[string]any{"worker_placement": placement}
	_, err := db.ExecContext(ctx, `INSERT INTO engine.job_scheduler_worker_routes(worker_guid,site_id,container_name,route_name,route_path_prefix,route_file_path,upstream_scheme,upstream_host,upstream_port,status,generation,metadata_json,created_at,updated_at)
 VALUES($1,$2,$3,$3,$5,'fixture','http','10.43.12.3',60020,'active',1,$4,1,1)`, guid, site, name, mustJSON(meta), schedulerDefaultRouteRoot+"/"+guid)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := db.ExecContext(ctx, "DELETE FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1", guid); err != nil {
			t.Error(err)
		}
	}()
	proof := workerReporterFixture(t, site, pod)
	pool := sql.OpenDB(protectedConnector{pool: db, writer: w})
	defer pool.Close()
	auth := &authService{store: &postgresOperatorStore{db: pool}}
	// Use the committed route and the current grant. Only the final transport
	// is synthetic. Replacement cannot inherit a request for a different Pod.
	route, err := servingWorkerRoute(ctx, pool, &site)
	if err != nil || route == nil || route.podUID != pod {
		t.Fatalf("committed route: %v", err)
	}
	const destination = "http://10.43.12.3:60020/remote-ops/host-service/event"
	sends := 0
	client := &http.Client{Transport: bootstrapRoundTripper(func(r *http.Request) (*http.Response, error) {
		sends++
		if r.URL.String() != destination || r.Method != http.MethodPost {
			t.Fatal("wrong worker destination")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})}
	deliver := func(target agentWorkerRoute) error {
		req, err := http.NewRequestWithContext(context.WithValue(ctx, protectedRequestGrantKey{}, g), http.MethodPost, destination, nil)
		if err != nil {
			return err
		}
		resp, err := sendApplicationRequest(client, req, auth, &target)
		if resp != nil {
			resp.Body.Close()
		}
		return err
	}
	if err := deliver(*route); err != nil || sends != 1 {
		t.Fatal("current route", err, sends)
	}
	stale := *route
	stale.podUID = newClusterUUID()
	if err := deliver(stale); !errors.Is(err, errExpansionHeld) || sends != 1 {
		t.Fatal("stale route", err, sends)
	}
	h := runtimeAdmission(gatewayConfig{protected: &w}, auth, protectedWorkerAuthority(auth))
	q := workerEffect{Installation: g.fence.Installation, Site: site, Worker: guid, Pod: pod, Node: node, Generation: 1, Effect: "heartbeat", Challenge: strings.Repeat("e", 32)}
	send := func(q workerEffect, auth string, want int) {
		t.Helper()
		raw, _ := json.Marshal(q)
		req := httptest.NewRequest("POST", "/api/internal/job-scheduler/worker-authority", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+auth)
		out := httptest.NewRecorder()
		h.ServeHTTP(out, req)
		if out.Code != want {
			t.Fatalf("Worker observation HTTP %d want %d, %s", out.Code, want, out.Body.String())
		}
		if want == 200 {
			var res map[string]any
			sum := sha256.Sum256(raw)
			if json.Unmarshal(out.Body.Bytes(), &res) != nil || res["challenge"] != q.Challenge || res["binding"] != hex.EncodeToString(sum[:]) || res["owner"] != g.owner.Holder ||
				coerceInt64(res["generation"]) != g.owner.Generation || coerceInt64(res["epoch"]) != int64(g.fence.Epoch) || coerceInt64(res["expires_at_ms"]) > g.until.UnixMilli() || coerceInt64(res["issued_at_ms"]) <= 0 {
				t.Fatal("unbound or stale acknowledgement")
			}
		}
	}
	// The Python worker already owns the charge lock while requesting
	// authority. The API must neither wait for it nor see speculative data.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "UPDATE engine.job_scheduler_worker_routes SET generation=2 WHERE worker_guid=$1", guid); err != nil {
		t.Fatal(err)
	}
	send(q, proof, 200)
	send(q, "", 401)
	other := q
	other.Generation = 2
	send(other, proof, 503)
	other = q
	other.Challenge = ""
	send(other, proof, 400)
	other = q
	other.Installation = pod
	send(other, proof, 503)
	other = q
	other.Node = "different"
	send(other, proof, 503)
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	current := w.runtime.latest.Load()
	frozen := *current
	frozen.settlement = true
	frozen.grant.scope = new(byte)
	w.runtime.latest.Store(&frozen)
	defer w.runtime.latest.Store(current)
	send(q, proof, 503)
	if _, err = pool.ExecContext(ctx, "SELECT 1"); err == nil {
		t.Fatal("ordinary SQL during terminal settlement")
	}
	if _, err = pool.ExecContext(settlementContext(ctx), "SELECT 1"); err != nil {
		t.Fatal("receipt-only path", err)
	}
	t.Run("scheduled_receipt", func(t *testing.T) { testProtectedScheduledReceipt(t, ctx, db, pool, w, q) })
}

func TestProtectedSpawnBinding(t *testing.T) {
	w, p := testLaunchObservation(t)
	t.Setenv("BOREALIS_OPERATOR_SECRET", strings.Repeat("fixture-", 8))
	secret := []byte(strings.Repeat("fixture-", 8))
	o := borealisOperator{protected: w, secret: secret}
	sample := w.runtime.latest.Load()
	permit := protectedSpawn{Fence: p.Origin, Controller: sample.grant.owner, Leader: "fixture", Continuity: sample.continuity, Challenge: p.PodUID, Until: sample.until.UnixMilli()}
	cmd := borealisOperatorCommandRequest{Verb: "LaunchSiteWorker", Params: map[string]any{"site_id": 1}}
	req := httptest.NewRequest(http.MethodPost, "https://operator.test/v1/command", nil)
	call := context.WithValue(req.Context(), protectedReservationContext{}, func() error { return nil })
	if err := bindWorkerLaunch(context.WithValue(call, protectedSpawnContext{}, permit), req, cmd); err != nil {
		t.Fatal(err)
	}
	ctx, err := o.authorizeLaunch(req, cmd)
	if err != nil || !o.canSubmit(ctx) {
		t.Fatal("launch", err)
	}
	cmd.Params["site_id"] = 2
	if _, err = o.authorizeLaunch(req, cmd); err == nil {
		t.Fatal("changed target")
	}
	permit.Until = time.Now().Add(-time.Second).UnixMilli()
	if o.permitsSpawn(permit) {
		t.Fatal("expired leader")
	}
	w.runtime.revoke()
	if o.canSubmit(ctx) {
		t.Fatal("submit after closure")
	}
}
