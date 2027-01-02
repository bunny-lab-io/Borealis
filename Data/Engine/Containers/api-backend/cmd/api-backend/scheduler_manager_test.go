package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestSchedulerWallClockMinute(t *testing.T) {
	due := time.Date(2026, 12, 12, 18, 3, 0, 0, time.UTC)
	for _, test := range []struct{ now, want time.Time }{
		{due.Add(-2 * time.Minute), due.Add(-time.Minute)},
		{due.Add(-time.Nanosecond), due},
		{due, due.Add(time.Minute)},
		{due.Add(18 * time.Second), due.Add(time.Minute)},
	} {
		if got := nextScheduledMinute(test.now); !got.Equal(test.want) {
			t.Errorf("next tick after %v = %v, want %v", test.now, got, test.want)
		}
	}
}

func TestSchedulerCandidateCannotAcquireLeadership(t *testing.T) {
	t.Setenv("BOREALIS_SCHEDULER_LEADERSHIP_ELIGIBLE", "false")
	if schedulerLeadershipEligible() {
		t.Fatal("isolated scheduler candidate remained leadership eligible")
	}
	t.Setenv("BOREALIS_SCHEDULER_LEADERSHIP_ELIGIBLE", "true")
	if !schedulerLeadershipEligible() {
		t.Fatal("promoted scheduler did not regain leadership eligibility")
	}
}

func TestSchedulerManagerComputeNextRunMatchesPythonIntervals(t *testing.T) {
	start := int64(1700000042)
	last := int64(1700000105)
	now := int64(1700000400)

	if got := schedulerComputeNextRun("immediately", &start, nil, now); got == nil || *got != schedulerFloorMinute(now) {
		t.Fatalf("immediate first run mismatch: %v", got)
	}
	if got := schedulerComputeNextRun("immediately", &start, &last, now); got != nil {
		t.Fatalf("immediate repeated unexpectedly: %v", *got)
	}
	if got := schedulerComputeNextRun("once", &start, nil, now); got == nil || *got != schedulerFloorMinute(start) {
		t.Fatalf("once run mismatch: %v", got)
	}
	if got := schedulerComputeNextRun("every_15_minutes", &start, &last, now); got == nil || *got != schedulerFloorMinute(last)+15*60 {
		t.Fatalf("interval run mismatch: %v", got)
	}
}

func TestExpireTimedOutAgentMaintenanceRunsCancelsQueuedWork(t *testing.T) {
	state := &schedulerTimeoutDriverState{}
	driverName := fmt.Sprintf("scheduler-agent-maintenance-timeout-%d", time.Now().UnixNano())
	sql.Register(driverName, schedulerTimeoutDriver{state: state})
	db, err := sql.Open(driverName, "")
	if err != nil {
		t.Fatalf("open fake db: %v", err)
	}
	defer db.Close()

	manager := &goSchedulerManager{store: &postgresOperatorStore{db: db}}
	if err := manager.expireTimedOutAgentMaintenanceRuns(context.Background()); err != nil {
		t.Fatalf("expire timed-out maintenance runs: %v", err)
	}
	if !state.committed {
		t.Fatal("timeout transaction did not commit")
	}
	sequence := strings.Join(state.execs, "\n")
	workIndex := strings.Index(sequence, "update engine.job_scheduler_work_items")
	targetIndex := strings.Index(sequence, "update engine.scheduled_job_run_targets")
	if workIndex < 0 {
		t.Fatalf("queued work cancellation missing: %s", sequence)
	}
	if targetIndex < 0 || workIndex > targetIndex {
		t.Fatalf("queued work must be cancelled before timeout bookkeeping: %s", sequence)
	}
	if len(state.workArgs) != 6 || state.workArgs[0] != workStatusCancelled || state.workArgs[5] != workStatusQueued {
		t.Fatalf("unexpected queued work cancellation arguments: %+v", state.workArgs)
	}
}

func TestScheduledParseTSUsesEngineTimezoneForWallClockInput(t *testing.T) {
	t.Setenv("BOREALIS_ENGINE_HOST_TIMEZONE", "America/Denver")
	loc, err := time.LoadLocation("America/Denver")
	if err != nil {
		t.Fatal(err)
	}

	got := scheduledParseTS("2026-06-25T00:00")
	want := time.Date(2026, time.June, 25, 0, 0, 0, 0, loc).Unix()
	if !got.Valid || got.Int64 != want {
		t.Fatalf("expected Denver wall clock epoch %d, got %#v", want, got)
	}

	absolute := scheduledParseTS("2026-06-25T00:00:00Z")
	wantUTC := time.Date(2026, time.June, 25, 0, 0, 0, 0, time.UTC).Unix()
	if !absolute.Valid || absolute.Int64 != wantUTC {
		t.Fatalf("expected RFC3339 UTC epoch %d, got %#v", wantUTC, absolute)
	}
}

func TestSchedulerManagerCalendarNextRunPreservesLocalMidnightAcrossDST(t *testing.T) {
	t.Setenv("BOREALIS_ENGINE_HOST_TIMEZONE", "America/Denver")
	loc, err := time.LoadLocation("America/Denver")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, time.March, 8, 0, 0, 0, 0, loc).Unix()
	last := time.Date(2026, time.March, 8, 0, 0, 0, 0, loc).Unix()
	now := time.Date(2026, time.March, 9, 0, 0, 0, 0, loc).Unix()

	got := schedulerComputeNextRun("daily", &start, &last, now)
	want := time.Date(2026, time.March, 9, 0, 0, 0, 0, loc).Unix()
	if got == nil || *got != want {
		t.Fatalf("expected next Denver midnight %d, got %v", want, got)
	}
}

func TestSchedulerManagerMonthlyNextRunPreservesLocalWallClockAcrossDST(t *testing.T) {
	t.Setenv("BOREALIS_ENGINE_HOST_TIMEZONE", "America/Denver")
	loc, err := time.LoadLocation("America/Denver")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, time.October, 25, 0, 0, 0, 0, loc).Unix()
	last := time.Date(2026, time.October, 25, 0, 0, 0, 0, loc).Unix()
	now := time.Date(2026, time.November, 25, 0, 0, 0, 0, loc).Unix()

	got := schedulerComputeNextRun("monthly", &start, &last, now)
	want := time.Date(2026, time.November, 25, 0, 0, 0, 0, loc).Unix()
	if got == nil || *got != want {
		t.Fatalf("expected next Denver monthly wall clock %d, got %v", want, got)
	}
}

func TestSchedulerSiteWorkerLifecycleModeDefaultsToK3sAfterComposeRetirement(t *testing.T) {
	t.Setenv("BOREALIS_SITE_WORKER_LIFECYCLE_MODE", "")
	t.Setenv("BOREALIS_OPERATOR_BASE_URL", "")
	t.Setenv("BOREALIS_OPERATOR_SECRET", "")

	if got := schedulerSiteWorkerLifecycleMode(); got != "k3s" {
		t.Fatalf("expected empty lifecycle mode to default to k3s, got %q", got)
	}

	t.Setenv("BOREALIS_SITE_WORKER_LIFECYCLE_MODE", "surprise")
	if got := schedulerSiteWorkerLifecycleMode(); got != "k3s" {
		t.Fatalf("expected unknown lifecycle mode to fail closed to k3s, got %q", got)
	}
}

func TestSchedulerSiteWorkerLifecycleModeRejectsLegacyDockerModes(t *testing.T) {
	t.Setenv("BOREALIS_SITE_WORKER_LIFECYCLE_MODE", "compose")

	if got := schedulerSiteWorkerLifecycleMode(); got != "k3s" {
		t.Fatalf("expected legacy compose mode to stay k3s, got %q", got)
	}

	t.Setenv("BOREALIS_SITE_WORKER_LIFECYCLE_MODE", "docker")
	if got := schedulerSiteWorkerLifecycleMode(); got != "k3s" {
		t.Fatalf("expected legacy docker mode to stay k3s, got %q", got)
	}

	t.Setenv("BOREALIS_SITE_WORKER_LIFECYCLE_MODE", "site-worker-orchestrator")
	if got := schedulerSiteWorkerLifecycleMode(); got != "k3s" {
		t.Fatalf("expected legacy orchestrator mode to stay k3s, got %q", got)
	}
}

func TestSchedulerWorkerHistorySecondsDefaultsToFiveMinutes(t *testing.T) {
	t.Setenv("BOREALIS_WORKER_HISTORY_SECONDS", "")
	if got := schedulerWorkerHistorySeconds(); got != 300 {
		t.Fatalf("expected default worker history 300 seconds, got %d", got)
	}

	t.Setenv("BOREALIS_WORKER_HISTORY_SECONDS", "30")
	if got := schedulerWorkerHistorySeconds(); got != 60 {
		t.Fatalf("expected worker history minimum 60 seconds, got %d", got)
	}

	t.Setenv("BOREALIS_WORKER_HISTORY_SECONDS", "999999")
	if got := schedulerWorkerHistorySeconds(); got != 86400 {
		t.Fatalf("expected worker history maximum 86400 seconds, got %d", got)
	}
}

func TestSchedulerManagerOnboardingSiteID(t *testing.T) {
	siteID := schedulerOnboardingSiteID([]any{
		map[string]any{"kind": "device", "hostname": "ignored"},
		map[string]any{"kind": "onboarding_scope", "site_id": float64(42)},
	})
	if siteID != 42 {
		t.Fatalf("expected site id 42, got %d", siteID)
	}
}

func TestSchedulerManagerOnboardingScopeEntries(t *testing.T) {
	entries := schedulerOnboardingScopeEntries([]any{
		map[string]any{"kind": "onboarding_scope", "entries": "10.0.0.10, lab-host\n10.0.0.10"},
		map[string]any{"type": "onboarding_scope", "scope": []any{"win-host:5985", "192.168.10.0/30"}},
		map[string]any{"kind": "onboarding_scope", "targets": []string{"[2001:db8::1]:2222"}},
	})
	expected := []string{"10.0.0.10", "lab-host", "win-host:5985", "192.168.10.0/30", "[2001:db8::1]:2222"}
	if len(entries) != len(expected) {
		t.Fatalf("unexpected entries %#v", entries)
	}
	for i := range expected {
		if entries[i] != expected[i] {
			t.Fatalf("entry %d expected %q got %q", i, expected[i], entries[i])
		}
	}
	host, port := schedulerOnboardingEntryEndpoint("win-host:5985", 22)
	if host != "win-host" || port != 5985 {
		t.Fatalf("unexpected endpoint host=%q port=%d", host, port)
	}
	host, port = schedulerOnboardingEntryEndpoint("[2001:db8::1]:2222", 22)
	if host != "2001:db8::1" || port != 2222 {
		t.Fatalf("unexpected IPv6 endpoint host=%q port=%d", host, port)
	}
}

func TestSchedulerManagerExpirationParser(t *testing.T) {
	cases := map[string]int64{"30m": 1800, "1h": 3600, "2d": 172800, "45": 2700}
	for input, expected := range cases {
		got := schedulerParseExpiration(input)
		if got == nil || *got != expected {
			t.Fatalf("expiration %s expected %d got %v", input, expected, got)
		}
	}
	if got := schedulerParseExpiration("no_expire"); got != nil {
		t.Fatalf("no_expire should be nil, got %d", *got)
	}
}

func TestSchedulerRunTimeoutFallsBackToOrphanTimeout(t *testing.T) {
	orphan := int64(3600)
	if got := scheduledRunTimeoutSeconds("no_expire", "", orphan); got == nil || *got != orphan {
		t.Fatalf("expected orphan fallback %d, got %v", orphan, got)
	}
	if got := scheduledRunTimeoutSeconds("1h", "", orphan); got == nil || *got != 3600 {
		t.Fatalf("expected explicit expiration, got %v", got)
	}
	if got := scheduledRunTimeoutSeconds("no_expire", "workflow", orphan); got != nil {
		t.Fatalf("workflow runs should not use script orphan timeout, got %v", got)
	}
	if got := scheduledRunTimeoutSeconds("no_expire", "", 0); got != nil {
		t.Fatalf("disabled orphan timeout should stay disabled, got %v", got)
	}
}

func TestDurationForOperator(t *testing.T) {
	cases := map[int64]string{45: "45s", 1800: "30m", 7200: "2h", 172800: "2d"}
	for seconds, expected := range cases {
		if got := durationForOperator(seconds); got != expected {
			t.Fatalf("duration %d expected %q got %q", seconds, expected, got)
		}
	}
}

func TestSchedulerManagerRouteYAMLIncludesRemoteDesktop(t *testing.T) {
	route := schedulerBuildRoute("worker-1", "site-worker-worker-1", 7, 56001, schedulerWorkerRouteMetadataForHost("worker-1", "127.0.0.1", 56001, 61001, "borealis-operator"))
	content := schedulerRouteYAML(route)
	for _, expected := range []string{
		"borealis-site-worker-worker-1-remote-desktop",
		"(Path(`/_borealis/site-workers/worker-1/remote-desktop/vnc`) || PathPrefix(`/_borealis/site-workers/worker-1/remote-desktop/vnc/`))",
		"\"http://127.0.0.1:61001\"",
	} {
		if !strings.Contains(content, expected) {
			t.Fatalf("route yaml missing %q:\n%s", expected, content)
		}
	}
}

func TestSchedulerManagerRouteYAMLIncludesHostnameAliases(t *testing.T) {
	t.Setenv("BOREALIS_PUBLIC_HOSTNAME", "engine.example.test")
	t.Setenv("BOREALIS_PUBLIC_HOSTNAME_ALIASES", "engine.example.test,alias.example.test")
	route := schedulerBuildRoute("worker-1", "site-worker-worker-1", 7, 56001, schedulerWorkerRouteMetadataForHost("worker-1", "127.0.0.1", 56001, 61001, "borealis-operator"))

	content := schedulerRouteYAML(route)

	for _, expected := range []string{
		"(Host(`engine.example.test`) || Host(`alias.example.test`)) && (Path(`/_borealis/site-workers/worker-1`) || PathPrefix(`/_borealis/site-workers/worker-1/`))",
		"(Host(`engine.example.test`) || Host(`alias.example.test`)) && (Path(`/_borealis/site-workers/worker-1/remote-desktop/vnc`) || PathPrefix(`/_borealis/site-workers/worker-1/remote-desktop/vnc/`))",
	} {
		if !strings.Contains(content, expected) {
			t.Fatalf("route yaml missing %q:\n%s", expected, content)
		}
	}
}

func TestSchedulerManagerSiteWorkerImageMatch(t *testing.T) {
	if !schedulerSiteWorkerImageMatches(map[string]any{"configured_image": "site-worker:new"}, "site-worker:new") {
		t.Fatalf("expected configured image to match")
	}
	if schedulerSiteWorkerImageMatches(map[string]any{"configured_image": "site-worker:old", "image": "site-worker:old"}, "site-worker:new") {
		t.Fatalf("stale configured image should not match")
	}
}

func TestSchedulerK3sSiteWorkerTerminalPhase(t *testing.T) {
	for _, phase := range []string{"Failed", "failed", "Succeeded", "succeeded"} {
		if !schedulerK3sSiteWorkerTerminal(map[string]any{"kubernetes_phase": phase}) {
			t.Fatalf("phase %s should be terminal", phase)
		}
	}
	for _, phase := range []string{"Running", "Pending", ""} {
		if schedulerK3sSiteWorkerTerminal(map[string]any{"kubernetes_phase": phase}) {
			t.Fatalf("phase %s should not be terminal", phase)
		}
	}
}

func TestSchedulerK3sSiteWorkerServiceHostRequiresClusterIPRoute(t *testing.T) {
	host, reason := schedulerK3sSiteWorkerServiceHost(map[string]any{
		"network_mode":    "host-loopback",
		"remote_ops_host": "127.0.0.1",
	})
	if host != "127.0.0.1" || reason != "cluster_ip_route_migration" {
		t.Fatalf("expected host-loopback migration, host=%q reason=%q", host, reason)
	}

	host, reason = schedulerK3sSiteWorkerServiceHost(map[string]any{
		"network_mode": "cluster-ip",
	})
	if host != "" || reason != "cluster_ip_service_missing" {
		t.Fatalf("expected missing service migration, host=%q reason=%q", host, reason)
	}

	host, reason = schedulerK3sSiteWorkerServiceHost(map[string]any{
		"network_mode":       "cluster-ip",
		"service_cluster_ip": "10.43.10.9",
		"remote_ops_host":    "site-worker-test.borealis.svc.cluster.local",
	})
	if host != "10.43.10.9" || reason != "" {
		t.Fatalf("expected ClusterIP route host, host=%q reason=%q", host, reason)
	}
}

func TestSchedulerK3sSiteWorkerGUIDStableBySite(t *testing.T) {
	first := schedulerK3sSiteWorkerGUID(7)
	second := schedulerK3sSiteWorkerGUID(7)
	other := schedulerK3sSiteWorkerGUID(8)
	if first == "" {
		t.Fatal("expected stable worker guid")
	}
	if first != second {
		t.Fatalf("site worker guid changed for same site: %q != %q", first, second)
	}
	if first == other {
		t.Fatalf("site worker guid should differ per site: %q", first)
	}
	if !borealisOperatorKubernetesNameAllowed(first) {
		t.Fatalf("site worker guid must remain Kubernetes label-safe: %q", first)
	}
}

func TestSchedulerWorkerPortBoundsRangeBeforeHashModulo(t *testing.T) {
	t.Setenv("BOREALIS_TEST_WORKER_PORT_BASE", "65000")
	t.Setenv("BOREALIS_TEST_WORKER_PORT_RANGE", "999999")

	port := schedulerWorkerPort(
		"worker-1",
		7,
		"BOREALIS_TEST_WORKER_PORT_BASE",
		"BOREALIS_TEST_WORKER_PORT_RANGE",
		56000,
		2000,
	)
	if port < 65000 || port > 65534 {
		t.Fatalf("worker port out of bounded range: %d", port)
	}
}

func TestSchedulerRemoveOrphanRouteFiles(t *testing.T) {
	routeDir := t.TempDir()
	t.Setenv("BOREALIS_TRAEFIK_DYNAMIC_CONFIG_DIR", routeDir)
	active := filepath.Join(routeDir, "site-worker-active.yml")
	orphan := filepath.Join(routeDir, "site-worker-orphan.yml")
	other := filepath.Join(routeDir, "core.yml")
	for _, path := range []string{active, orphan, other} {
		if err := os.WriteFile(path, []byte("http: {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	schedulerRemoveOrphanRouteFiles([]string{active})

	if _, err := os.Stat(active); err != nil {
		t.Fatalf("active route removed: %v", err)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan route still present or unexpected error: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("non-site-worker route removed: %v", err)
	}
}

func TestSchedulerSiteWorkerSocketIOAsyncModeDefaultsToEventlet(t *testing.T) {
	t.Setenv("BOREALIS_SITE_WORKER_SOCKETIO_ASYNC_MODE", "")
	if got := schedulerSiteWorkerSocketIOAsyncMode(); got != "eventlet" {
		t.Fatalf("expected eventlet default, got %q", got)
	}
	t.Setenv("BOREALIS_SITE_WORKER_SOCKETIO_ASYNC_MODE", "threading")
	if got := schedulerSiteWorkerSocketIOAsyncMode(); got != "threading" {
		t.Fatalf("expected explicit threading, got %q", got)
	}
}

func TestSchedulerManagerTraefikReloadUsesOperator(t *testing.T) {
	t.Setenv("BOREALIS_TRAEFIK_EDGE_RUNTIME_OWNER", "k3s")
	var received borealisOperatorCommandRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/command" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":     true,
			"verb":   received.Verb,
			"result": map[string]any{"ok": true, "service_key": "traefik-edge"},
		})
	}))
	defer server.Close()

	manager := &goSchedulerManager{
		secret: []byte("test-secret"),
		operator: &borealisOperatorClient{
			baseURL:    server.URL,
			token:      "test-token",
			httpClient: server.Client(),
		},
	}
	err := manager.runServiceAction(context.Background(), map[string]any{
		"service_key": "traefik-edge",
		"action":      map[string]any{"action": "reload"},
	})
	if err != nil {
		t.Fatalf("run service action: %v", err)
	}
	if received.Verb != "RestartKnownWorkload" || cleanText(received.Params["service_key"]) != "traefik-edge" {
		t.Fatalf("unexpected operator payload %+v", received)
	}
}

func TestSchedulerManagerK3sServiceActionUsesOperator(t *testing.T) {
	t.Setenv("BOREALIS_WEBUI_TRAFFIC_OWNER", "k3s")
	var received borealisOperatorCommandRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/command" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":     true,
			"verb":   received.Verb,
			"result": map[string]any{"ok": true, "service_key": "webui-frontend"},
		})
	}))
	defer server.Close()

	manager := &goSchedulerManager{
		operator: &borealisOperatorClient{
			baseURL:    server.URL,
			token:      "operator-token",
			httpClient: server.Client(),
		},
	}
	err := manager.runServiceAction(context.Background(), map[string]any{
		"service_key": "webui-frontend",
		"action":      map[string]any{"action": "restart"},
	})
	if err != nil {
		t.Fatalf("run service action: %v", err)
	}
	if received.Verb != "RestartKnownWorkload" {
		t.Fatalf("unexpected operator verb %q", received.Verb)
	}
	params := schedulerAnyMap(received.Params)
	if params["service_key"] != "webui-frontend" {
		t.Fatalf("unexpected operator params %#v", received.Params)
	}
}

func TestSchedulerManagerRejectsWebUIRebuildHelper(t *testing.T) {
	manager := &goSchedulerManager{}
	err := manager.runServiceAction(context.Background(), map[string]any{
		"service_key": "webui-frontend",
		"action":      map[string]any{"action": "rebuild", "mode": "prod"},
	})
	if err == nil {
		t.Fatal("expected webui rebuild helper rejection")
	}
	if !strings.Contains(err.Error(), "unsupported service action") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestSchedulerManagerK3sPostgresRestartUsesOperator(t *testing.T) {
	t.Setenv("BOREALIS_POSTGRES_TRAFFIC_OWNER", "k3s")
	var received borealisOperatorCommandRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/command" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":     true,
			"verb":   received.Verb,
			"result": map[string]any{"ok": true, "service_key": "postgres-db"},
		})
	}))
	defer server.Close()

	manager := &goSchedulerManager{
		operator: &borealisOperatorClient{
			baseURL:    server.URL,
			token:      "operator-token",
			httpClient: server.Client(),
		},
	}
	err := manager.runServiceAction(context.Background(), map[string]any{
		"service_key": "postgres-db",
		"action":      map[string]any{"action": "restart"},
	})
	if err != nil {
		t.Fatalf("run service action: %v", err)
	}
	if received.Verb != "RestartKnownWorkload" {
		t.Fatalf("unexpected operator verb %q", received.Verb)
	}
	params := schedulerAnyMap(received.Params)
	if params["service_key"] != "postgres-db" {
		t.Fatalf("unexpected operator params %#v", received.Params)
	}
}

func TestSchedulerManagerK3sWireGuardReconcileUsesControlSocket(t *testing.T) {
	t.Setenv("BOREALIS_WIREGUARD_TUNNEL_RUNTIME_OWNER", "k3s")
	socketPath := filepath.Join(t.TempDir(), "control.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen unix socket: %v", err)
	}
	defer listener.Close()
	t.Setenv("BOREALIS_WIREGUARD_CONTROL_SOCKET", socketPath)

	received := make(chan map[string]any, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var payload map[string]any
		if err := json.NewDecoder(conn).Decode(&payload); err != nil {
			return
		}
		received <- payload
		_ = json.NewEncoder(conn).Encode(map[string]any{
			"returncode": 0,
			"stdout":     "ok",
			"stderr":     "",
		})
	}()

	manager := &goSchedulerManager{}
	err = manager.runServiceAction(context.Background(), map[string]any{
		"service_key": "wireguard-tunnel",
		"action":      map[string]any{"action": "reconcile"},
	})
	if err != nil {
		t.Fatalf("run service action: %v", err)
	}
	select {
	case payload := <-received:
		if payload["command"] != "reconcile" {
			t.Fatalf("unexpected wireguard payload %#v", payload)
		}
	case <-time.After(time.Second):
		t.Fatal("wireguard control socket did not receive command")
	}
}

func TestSchedulerManagerK3sWireGuardReconcileFailsWhenSocketMissing(t *testing.T) {
	t.Setenv("BOREALIS_WIREGUARD_TUNNEL_RUNTIME_OWNER", "k3s")
	t.Setenv("BOREALIS_WIREGUARD_CONTROL_SOCKET", filepath.Join(t.TempDir(), "missing.sock"))
	manager := &goSchedulerManager{}
	err := manager.runServiceAction(context.Background(), map[string]any{
		"service_key": "wireguard-tunnel",
		"action":      map[string]any{"action": "reconcile"},
	})
	if err == nil {
		t.Fatal("expected missing wireguard control socket error")
	}
	if !strings.Contains(err.Error(), "wireguard control socket action failed") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestSchedulerManagerK3sWireGuardReconcileNonzeroCompletes(t *testing.T) {
	t.Setenv("BOREALIS_WIREGUARD_TUNNEL_RUNTIME_OWNER", "k3s")
	socketPath := filepath.Join(t.TempDir(), "control.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen unix socket: %v", err)
	}
	defer listener.Close()
	t.Setenv("BOREALIS_WIREGUARD_CONTROL_SOCKET", socketPath)

	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var payload map[string]any
		if err := json.NewDecoder(conn).Decode(&payload); err != nil {
			return
		}
		_ = json.NewEncoder(conn).Encode(map[string]any{
			"returncode": 1,
			"stdout":     "",
			"stderr":     "wg interface unavailable",
		})
	}()

	manager := &goSchedulerManager{}
	err = manager.runServiceAction(context.Background(), map[string]any{
		"service_key": "wireguard-tunnel",
		"action":      map[string]any{"action": "reconcile"},
	})
	if err != nil {
		t.Fatalf("run service action: %v", err)
	}
}

func TestSchedulerManagerCallsSiteWorkerHostService(t *testing.T) {
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/remote-ops/host-service/call" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		if got := r.Header.Get(internalTokenHeader); got != goInternalToken([]byte("test-secret")) {
			t.Fatalf("unexpected internal token %q", got)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if body["event_name"] != "agent_maintenance_request" {
			t.Fatalf("unexpected body %#v", body)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"called":   true,
			"response": map[string]any{"status": "ok", "operation_id": "op-1"},
		})
	}))
	defer worker.Close()

	manager := &goSchedulerManager{secret: []byte("test-secret"), httpClient: worker.Client()}
	response, state, err := manager.callSiteWorkerHostService(context.Background(), routeForTestWorker(t, worker.URL), map[string]any{
		"hostname":     "LAB-OPERATOR-01",
		"service_mode": "system",
		"event_name":   "agent_maintenance_request",
		"payload":      map[string]any{"operation_id": "op-1"},
	}, time.Second)
	if err != nil || state != "called" || response["status"] != "ok" {
		t.Fatalf("unexpected call response state=%s response=%#v err=%v", state, response, err)
	}
}

func TestSchedulerInternalJSONHonorsRequestTimeoutBeyondSharedClientTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(50 * time.Millisecond)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ready"})
	}))
	defer server.Close()

	manager := &goSchedulerManager{
		apiBase:    server.URL,
		httpClient: &http.Client{Timeout: 10 * time.Millisecond},
	}
	payload, err := manager.internalJSON(context.Background(), http.MethodGet, "/vpn-ready", nil, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("internal request should honor request timeout: %v", err)
	}
	if cleanText(payload["status"]) != "ready" {
		t.Fatalf("unexpected response %#v", payload)
	}
}

func TestSchedulerManagerAgentMaintenanceErrorText(t *testing.T) {
	got := schedulerAgentMaintenanceError("LAB-01", "no_response", nil)
	if !strings.Contains(got, "did not acknowledge") {
		t.Fatalf("unexpected error text %q", got)
	}
}

func TestSchedulerManagerRejectsUnownedScheduledWorkflowWorkItem(t *testing.T) {
	var received map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/internal/job-scheduler/workflow/start" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		if got := r.Header.Get(internalTokenHeader); got != goInternalToken([]byte("test-secret")) {
			t.Fatalf("unexpected internal token %q", got)
		}
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"started": true, "run": map[string]any{"id": 77, "status": workflowStatusPending}})
	}))
	defer server.Close()

	manager := &goSchedulerManager{
		apiBase:    server.URL,
		secret:     []byte("test-secret"),
		httpClient: server.Client(),
	}
	item := schedulerWorkItem{
		Kind:  schedulerKindScheduledWorkflowRun,
		JobID: sql.NullInt64{Int64: 44, Valid: true},
		RunID: sql.NullInt64{Int64: 55, Valid: true},
		Payload: map[string]any{
			"scheduled_ts": int64(1700000000),
			"workflow_component": map[string]any{
				"assembly_guid": "wf-123",
				"name":          "Nightly Workflow",
				"id":            "node-1",
			},
			"workflow_site_scope": map[string]any{"site_id": 7},
		},
	}

	if err := manager.runGlobalWorkItem(context.Background(), item); !errors.Is(err, errSchedulerOwnershipLost) {
		t.Fatalf("unowned workflow dispatch error=%v", err)
	}
	if received != nil {
		t.Fatalf("unowned workflow reached API: %#v", received)
	}
}

func TestSchedulerExecutionHelpersNormalizeScheduledPayloads(t *testing.T) {
	if got := scheduledAnsibleRelPath(`ops\ping.yml`); got != "Ansible_Playbooks/ops/ping.yml" {
		t.Fatalf("unexpected ansible rel path %q", got)
	}
	if got := scheduledEndpointPort("lab-host.example:5986"); got != 5986 {
		t.Fatalf("unexpected endpoint port %d", got)
	}
	overrides := scheduledComponentVariableOverrides(map[string]any{
		"variable_values": map[string]any{"Token": "explicit"},
		"variables": []any{
			map[string]any{"name": "Token", "value": "ignored"},
			map[string]any{"name": "Region", "value": "us-west"},
		},
	})
	if overrides["Token"] != "explicit" || overrides["Region"] != "us-west" {
		t.Fatalf("unexpected overrides %#v", overrides)
	}
	metadata := scheduledActivityMetadata(12, 34, 56, "script", "Patch", "asm-1")
	if metadata["scheduled_job_id"] != int64(12) || metadata["scheduled_job_run_id"] != int64(34) || metadata["assembly_guid"] != "asm-1" {
		t.Fatalf("unexpected metadata %#v", metadata)
	}
}

func testOpenSSHPrivateKey(t *testing.T) string {
	t.Helper()
	_, privateKey, err := ed25519.GenerateKey(bytes.NewReader(bytes.Repeat([]byte{42}, 64)))
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(privateKey, "")
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(block))
}

func TestNormalizeSSHPrivateKeyMaterialRepairsEscapedLineEndings(t *testing.T) {
	raw := "-----BEGIN OPENSSH PRIVATE KEY-----\\r\\nabc\\n-----END OPENSSH PRIVATE KEY-----"
	got := normalizeSSHPrivateKeyMaterial(raw)
	if strings.Contains(got, `\n`) || strings.Contains(got, "\r") {
		t.Fatalf("private key line endings not normalized: %q", got)
	}
	if !strings.HasSuffix(got, "\n") {
		t.Fatalf("expected final newline")
	}
}

func TestScheduledSSHPrivateKeyContentNormalizesAndParses(t *testing.T) {
	key := testOpenSSHPrivateKey(t)
	escaped := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(key), "\n", `\n`), "\r", "")
	got, err := scheduledSSHPrivateKeyContent(map[string]any{
		"private_key": escaped,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got == "" || strings.Contains(got, `\n`) || !strings.HasSuffix(got, "\n") {
		t.Fatalf("unexpected normalized key content")
	}
}

func TestScheduledSSHPrivateKeyContentFallsBackToPasswordOnInvalidKey(t *testing.T) {
	got, err := scheduledSSHPrivateKeyContent(map[string]any{
		"private_key": "not a private key",
		"password":    "secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Fatalf("invalid key with password should use password-only auth")
	}
}

func TestScheduledSSHPrivateKeyContentRejectsInvalidKeyWithoutPassword(t *testing.T) {
	_, err := scheduledSSHPrivateKeyContent(map[string]any{
		"private_key": "not a private key",
	})
	if err == nil || !strings.Contains(err.Error(), "could not be parsed") {
		t.Fatalf("expected invalid private key error, got %v", err)
	}
}

func TestAnsibleSSHPrivateKeyContentUsesContextInPassphraseError(t *testing.T) {
	_, err := ansibleSSHPrivateKeyContent(map[string]any{
		"private_key":            testOpenSSHPrivateKey(t),
		"private_key_passphrase": "phrase",
	}, "workflow Ansible runs")
	if err == nil || !strings.Contains(err.Error(), "workflow Ansible runs") {
		t.Fatalf("expected workflow context in passphrase error, got %v", err)
	}
}

func TestApplyScheduledSSHCredentialHostVarsUsesDocumentedAuthFlags(t *testing.T) {
	hostVars := map[string]any{}
	applyScheduledSSHCredentialHostVars(hostVars, map[string]any{
		"username":        "ops",
		"password":        "secret",
		"become_method":   "sudo",
		"become_username": "root",
		"become_password": "become-secret",
	}, scheduledSSHPrivateKeyPath)

	if hostVars["ansible_user"] != "ops" || hostVars["ansible_password"] != "secret" || hostVars["ansible_ssh_password_mechanism"] != "sshpass" {
		t.Fatalf("missing scheduled ssh auth vars %#v", hostVars)
	}
	if hostVars["ansible_ssh_private_key_file"] != scheduledSSHPrivateKeyPath || !strings.Contains(cleanText(hostVars["ansible_ssh_extra_args"]), "PreferredAuthentications") {
		t.Fatalf("missing scheduled private-key vars %#v", hostVars)
	}
	if hostVars["ansible_become"] != true || hostVars["ansible_become_method"] != "sudo" || hostVars["ansible_become_user"] != "root" || hostVars["ansible_become_password"] != "become-secret" {
		t.Fatalf("missing scheduled become vars %#v", hostVars)
	}
}

type schedulerTimeoutDriverState struct {
	execs     []string
	workArgs  []any
	committed bool
}

type schedulerTimeoutDriver struct {
	state *schedulerTimeoutDriverState
}

func (d schedulerTimeoutDriver) Open(_ string) (driver.Conn, error) {
	return &schedulerTimeoutConn{state: d.state}, nil
}

type schedulerTimeoutConn struct {
	state *schedulerTimeoutDriverState
}

func (c *schedulerTimeoutConn) Prepare(_ string) (driver.Stmt, error) {
	return nil, errors.New("prepare unsupported")
}

func (c *schedulerTimeoutConn) Close() error {
	return nil
}

func (c *schedulerTimeoutConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *schedulerTimeoutConn) BeginTx(_ context.Context, _ driver.TxOptions) (driver.Tx, error) {
	return schedulerTimeoutTx{state: c.state}, nil
}

func (c *schedulerTimeoutConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	normalized := strings.ToLower(strings.Join(strings.Fields(query), " "))
	if strings.Contains(normalized, "update engine.scheduled_job_runs as r") {
		return &schedulerTimeoutRows{
			columns: []string{"id"},
			values:  [][]driver.Value{{int64(77)}},
		}, nil
	}
	return nil, fmt.Errorf("unexpected query: %s", normalized)
}

func (c *schedulerTimeoutConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	normalized := strings.ToLower(strings.Join(strings.Fields(query), " "))
	c.state.execs = append(c.state.execs, normalized)
	if strings.Contains(normalized, "update engine.job_scheduler_work_items") {
		c.state.workArgs = make([]any, 0, len(args))
		for _, arg := range args {
			c.state.workArgs = append(c.state.workArgs, arg.Value)
		}
	}
	return driver.RowsAffected(1), nil
}

type schedulerTimeoutTx struct {
	state *schedulerTimeoutDriverState
}

func (tx schedulerTimeoutTx) Commit() error {
	tx.state.committed = true
	return nil
}

func (tx schedulerTimeoutTx) Rollback() error {
	return nil
}

type schedulerTimeoutRows struct {
	columns []string
	values  [][]driver.Value
	index   int
}

func (r *schedulerTimeoutRows) Columns() []string {
	return r.columns
}

func (r *schedulerTimeoutRows) Close() error {
	return nil
}

func (r *schedulerTimeoutRows) Next(dest []driver.Value) error {
	if r.index >= len(r.values) {
		return io.EOF
	}
	copy(dest, r.values[r.index])
	r.index++
	return nil
}
