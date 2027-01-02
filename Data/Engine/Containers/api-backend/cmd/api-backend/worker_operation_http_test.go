package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestProtectedAPISendsRejectMissingAuthority(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "unexpected", http.StatusConflict)
	}))
	defer server.Close()
	t.Setenv("BOREALIS_INTERNAL_API_BASE_URL", server.URL)
	t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "true")
	ctx := context.Background()
	pool := sql.OpenDB(protectedConnector{})
	defer pool.Close()
	auth := testInternalSchedulerAuth()
	auth.store = &postgresOperatorStore{db: pool}
	route := routeForTestWorker(t, server.URL)
	route.podUID = newClusterUUID()
	body := map[string]any{"action": "test"}
	if _, status, detail := emitWorkerHostServiceEvent(ctx, auth, route, body, time.Second); status != 503 || workerHostServiceDispatchRetryable(nil, status, detail) {
		t.Fatal("retryable event refusal")
	}
	if _, status, _ := callWorkerHostServiceEvent(ctx, auth, route, body, time.Second); status != 503 {
		t.Fatal("call", status)
	}
	if _, _, err := remoteFilePostWorkerJSON(ctx, auth, route, "/probe", body, time.Second); err == nil {
		t.Fatal("file")
	}
	if _, err := postWatchdogWorkerJSON(ctx, auth, route, "/probe", body, time.Second); err == nil {
		t.Fatal("watchdog")
	}
	if _, err := workflowInternalJSON(ctx, auth, http.MethodPost, "/probe", body, time.Second); !errors.Is(err, errExpansionHeld) {
		t.Fatal("workflow", err)
	}
	if calls.Load() != 0 {
		t.Fatal("contacted target without authority")
	}
}

// The current 1/1 PG fixture supplies real shared locks and a verified runtime.
func testProtectedAPISends(t *testing.T, ctx context.Context, cfg gatewayConfig, db *sql.DB, grant expansionGrant) {
	t.Helper()
	auth := testInternalSchedulerAuth()
	auth.store = &postgresOperatorStore{db: db}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/replay", http.StatusTemporaryRedirect)
			return
		}
		if r.URL.Path != "/probe" || r.Method != http.MethodPost {
			t.Errorf("unexpected effect %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()
	t.Setenv("BOREALIS_INTERNAL_API_BASE_URL", server.URL)
	t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "true")
	handler := runtimeAdmission(cfg, auth, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if current, ok := r.Context().Value(protectedRequestGrantKey{}).(expansionGrant); !ok || !current.coversGrant(grant, time.Now()) {
			t.Fatal("missing current grant")
		}
		if result, err := workflowInternalJSON(r.Context(), auth, http.MethodPost, "/probe", map[string]any{"marker": 1}, time.Second); err != nil || result["ok"] != true {
			t.Fatal("current send", err)
		}
		if _, err := workflowInternalJSON(r.Context(), auth, http.MethodPost, "/redirect", map[string]any{"marker": 2}, time.Second); err == nil {
			t.Fatal("replay")
		}
		route := routeForTestWorker(t, server.URL)
		route.podUID = newClusterUUID()
		route.SiteID = 1
		if _, status, _ := callWorkerHostServiceEvent(r.Context(), auth, route, nil, time.Second); status != 503 {
			t.Fatal("stale route", status)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	out := httptest.NewRecorder()
	handler.ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/dispatch", nil).WithContext(ctx))
	if out.Code != 204 || calls.Load() != 2 {
		t.Fatalf("dispatch status %d, effects %d", out.Code, calls.Load())
	}
	for _, mode := range []string{"superseded", "expired"} {
		old := grant
		if mode == "superseded" {
			old.scope = new(byte)
		} else {
			old.until = time.Now().Add(-time.Second)
		}
		stale := context.WithValue(ctx, protectedRequestGrantKey{}, old)
		if _, err := workflowInternalJSON(stale, auth, http.MethodPost, "/probe", nil, time.Second); !errors.Is(err, errExpansionHeld) {
			t.Fatal(mode, err)
		}
	}
	if calls.Load() != 2 {
		t.Fatal("stale caller sent work")
	}
}
