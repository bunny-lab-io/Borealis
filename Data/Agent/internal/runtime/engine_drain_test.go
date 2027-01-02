package agentruntime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/bunny-lab-io/borealis/go-agent/internal/auth"
	agentconfig "github.com/bunny-lab-io/borealis/go-agent/internal/config"
)

func TestWatchdogDuringEngineDrain(t *testing.T) {
	// Reproduce an unavailable Engine. The service keeps ticking, attempting
	// heartbeats and reconnecting while the last acknowledged heartbeat ages.
	now := time.Unix(1_700_000_000, 0)
	live := watchdogDecisionInput{
		ServiceExists: true, ServiceRunning: true, ServicePID: 42, LivenessPID: 42,
		LastLocalTickAt: now.Add(-10 * time.Second).Unix(), LastHeartbeatAttemptAt: now.Add(-15 * time.Second).Unix(),
		LastHeartbeatSuccessAt: now.Add(-443 * time.Second).Unix(), LastHeartbeatError: "unavailable",
		LastSocketStateAt: now.Add(-65 * time.Second).Unix(), LastSocketState: "disconnected", Now: now,
	}
	for _, state := range []string{"disconnected", "connecting"} {
		in := live
		in.LastSocketState = state
		if d := decideWatchdogRecovery(in); d.Action != "check_liveness" || d.Outcome != "recovering" {
			t.Errorf("%s: live retries caused %+v", state, d)
		}
	}
	if got := decideWatchdogRecovery(live); got.Reason != "engine_reconnect_in_progress" {
		t.Fatalf("unexpected reconnect diagnosis: %+v", got)
	}
	for name, change := range map[string]func(*watchdogDecisionInput){
		"unconfirmed invocation": func(i *watchdogDecisionInput) { i.ServicePID = 0 },
		"future socket":          func(i *watchdogDecisionInput) { i.LastSocketStateAt = now.Unix() + 1 },
		"wedged socket":          func(i *watchdogDecisionInput) { i.LastSocketStateAt = now.Add(-91 * time.Second).Unix() },
		"wedged heartbeat":       func(i *watchdogDecisionInput) { i.LastHeartbeatAttemptAt = now.Add(-241 * time.Second).Unix() },
		"missing progress":       func(i *watchdogDecisionInput) { i.LastHeartbeatAttemptAt = 0 },
		"stale tick":             func(i *watchdogDecisionInput) { i.LastLocalTickAt = now.Add(-181 * time.Second).Unix() },
		"wrong invocation":       func(i *watchdogDecisionInput) { i.LivenessPID++ },
		"unknown socket":         func(i *watchdogDecisionInput) { i.LastSocketState = "" },
		"future attempt":         func(i *watchdogDecisionInput) { i.LastHeartbeatAttemptAt = now.Unix() + 1 },
		"no failed attempt":      func(i *watchdogDecisionInput) { i.LastHeartbeatError = "" },
	} {
		in := live
		change(&in)
		if d := decideWatchdogRecovery(in); d.Action != "restart_service" || d.Outcome != "needed" {
			t.Errorf("%s: %+v", name, d)
		}
	}
}

func TestSocketDisconnectReportStopsWithService(t *testing.T) {
	// Hold the degraded status response while the operating system stops
	// the service. An unavailable Engine must not hold shutdown open.
	reporting, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agent/status" {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		var payload struct{ Phase string }
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
			return
		}
		if payload.Phase == "socket_disconnected" {
			close(reporting)
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		_, _ = io.WriteString(w, "{}")
	}))
	defer server.Close()
	defer close(release)
	cfg := agentconfig.Default()
	cfg.ServerURL = server.URL
	cfg.Agent.GUID = "11111111-1111-4111-8111-111111111111"
	cfg.Tokens.AccessToken = "synthetic-access"
	cfg.Tokens.RefreshToken = "synthetic-refresh"
	cfg.Tokens.AccessExpiresAt = time.Now().Add(time.Hour).Unix()
	client, err := auth.NewClient(filepath.Join(t.TempDir(), "agent.json"), &cfg, "system", auth.WithHostname("fixture"))
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{authClient: client, logger: log.New(io.Discard, "", 0)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.socketLoop(ctx) }()
	select {
	case <-reporting:
	case err := <-done:
		t.Fatal(err)
	case <-time.After(5 * time.Second):
		t.Fatal("no disconnect report")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("disconnect report ignored shutdown")
	}
}
