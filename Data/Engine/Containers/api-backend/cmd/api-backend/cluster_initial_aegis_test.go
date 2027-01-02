package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The headless peer Service also selects the first API. Test that setup and a
// later cold unlock can each reach that API's own mandatory mTLS listener.
// Refuse nonempty storage before the real setup handler can migrate anything.
func exerciseInitialSetupSelfFanout(t *testing.T, db *sql.DB, current func(context.Context) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var empty bool
	if err := db.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT FROM engine.aegis_cipher_state)
        AND NOT EXISTS(SELECT FROM engine.credentials) AND NOT EXISTS(SELECT FROM engine.github_token)
        AND NOT EXISTS(SELECT FROM engine.users) AND NOT EXISTS(SELECT FROM engine.user_passkeys)`).Scan(&empty); err != nil || !empty {
		t.Fatal("requires empty disposable bootstrap fixture", err)
	}
	t.Setenv("BOREALIS_AEGIS_CLUSTER_FANOUT_ENABLED", "1")
	t.Setenv("BOREALIS_AEGIS_CLUSTER_LISTEN_HOST", "127.0.0.1")
	t.Setenv("BOREALIS_AEGIS_CLUSTER_PEER_HOST", "127.0.0.1")
	now := time.Now().Truncate(time.Second)
	ca := newAegisTestCA(t, now, 1)
	projection := newAegisTestProjection(t, now, ca.identity(t, now, 10, time.Hour), ca.pem)
	if protectedBuild {
		// The isolated fixture has no Kubernetes DNS. Keep the installed
		// Service identity for mutual authentication over the local listener.
		projection.loader.serverName = "api-backend-aegis.borealis.svc"
		t.Setenv("BOREALIS_AEGIS_CLUSTER_PEER_HOST", projection.loader.serverName)
	}
	start := func(action, phase string) {
		t.Helper()
		store := &postgresOperatorStore{db: db}
		service := newGoAegisService(db, nil)
		auth := &authService{store: store, aegis: service, aegisTLS: projection.loader, timeout: 10 * time.Second,
			bootstrapGate: &goBootstrapGate{store: store, aegis: service}}
		t.Setenv("BOREALIS_AEGIS_CLUSTER_PORT", "0")
		server, exited, err := startScopedAegisServer(auth, current)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			server.Close()
			if err := <-exited; err != nil {
				t.Error(err)
			}
		}()
		_, port, err := net.SplitHostPort(server.Addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("BOREALIS_AEGIS_CLUSTER_PORT", port)
		gateway := initialSetupGateway(auth, current)
		state := httptest.NewRecorder()
		gateway.ServeHTTP(state, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/bootstrap/state", nil))
		var status struct {
			Phase string
			Peers int `json:"cluster_replicas_unlocked"`
		}
		if state.Code != 200 || json.Unmarshal(state.Body.Bytes(), &status) != nil || status.Phase != phase {
			t.Fatalf("unexpected initial %s phase, HTTP %d", action, state.Code)
		}
		request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/bootstrap/aegis/"+action, strings.NewReader(`{"cipher":"isolated-engine-setup-fixture"}`))
		request.Header.Set("Content-Type", "application/json")
		result := httptest.NewRecorder()
		gateway.ServeHTTP(result, request)
		if result.Code != http.StatusOK || json.Unmarshal(result.Body.Bytes(), &status) != nil ||
			status.Phase != bootstrapPhaseAdminSetupRequired || status.Peers != 1 {
			t.Fatalf("%s did not reach the local API over mTLS, HTTP %d peers %d", action, result.Code, status.Peers)
		}
		if protectedBuild {
			pending := context.WithValue(ctx, pendingFanoutKey{}, current)
			t.Setenv("BOREALIS_AEGIS_CLUSTER_PEER_HOST", "foreign.borealis.svc")
			if n, err := fanoutAegisClusterKey(pending, auth); n != 0 || err == nil {
				t.Fatal("self fanout bypassed peer identity")
			}
			t.Setenv("BOREALIS_AEGIS_CLUSTER_PEER_HOST", projection.loader.serverName)
			stale := context.WithValue(ctx, pendingFanoutKey{}, func(context.Context) bool { return false })
			if n, err := fanoutAegisClusterKey(stale, auth); n != 0 || err == nil {
				t.Fatal("self fanout accepted expired controller")
			}
		}
		successor := newGoAegisService(db, nil)
		defer successor.clearActiveKey()
		if err := resumeSetupKey(ctx, &authService{aegis: successor}, service); err != nil {
			t.Fatal("failed in-memory setup handoff", err)
		}
		if _, err := service.activeKey(); err == nil {
			t.Fatal("setup retained key after transfer")
		}
		if _, err := successor.activeKey(); err != nil {
			t.Fatal("new gateway missing verified key")
		}
	}
	start("setup", bootstrapPhaseAegisSetupRequired)
	var token string
	if err := db.QueryRowContext(ctx, `SELECT verification_token FROM engine.aegis_cipher_state WHERE id=1`).Scan(&token); err != nil || token == "" {
		t.Fatal("missing fixture state", err)
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 2*time.Second)
		defer stop()
		result, err := db.ExecContext(cleanup, `DELETE FROM engine.aegis_cipher_state WHERE id=1 AND verification_token=$1`, token)
		if err != nil {
			t.Error(err)
			return
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			t.Error("fixture state cleanup", n, err)
		}
	}()
	start("unlock", bootstrapPhaseAegisUnlockRequired)
}
