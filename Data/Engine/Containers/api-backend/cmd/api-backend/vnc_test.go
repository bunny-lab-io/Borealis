package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

type fakeVNCStore struct {
	profile operatorProfile
}

func (s *fakeVNCStore) lookupOperator(_ context.Context, username string, fallbackRole string) (operatorProfile, error) {
	profile := s.profile
	if profile.Username == "" {
		profile.Username = username
	}
	if profile.Role == "" {
		profile.Role = fallbackRole
	}
	return profile, nil
}

func vncTestAuth(store *fakeVNCStore) *authService {
	return &authService{
		verifier: &tokenVerifier{
			secret: []byte("test-secret"),
			maxAge: time.Hour,
			now:    func() time.Time { return time.Unix(1700000010, 0) },
		},
		store:   store,
		timeout: time.Second,
	}
}

func TestVNCViewersHandlerReportsGuacdReady(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	defer listener.Close()
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			_ = conn.Close()
		}
	}()
	_, portText, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatalf("split listener addr failed: %v", err)
	}
	t.Setenv("BOREALIS_GUACAMOLE_ENABLED", "1")
	t.Setenv("BOREALIS_GUACD_HOST", "127.0.0.1")
	t.Setenv("BOREALIS_GUACD_PORT", portText)
	t.Setenv("BOREALIS_GUACAMOLE_VNC_WS_PATH", "remote-desktop/vnc/guacamole/")

	mux := http.NewServeMux()
	registerVNCRoutes(mux, vncTestAuth(&fakeVNCStore{profile: operatorProfile{Username: "operator", Role: "Admin"}}), nil, nil)

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/vnc/viewers", nil)
	request.Header.Set("Authorization", "Bearer "+testAuthToken)
	mux.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", recorder.Code, recorder.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("response decode failed: %v", err)
	}
	guacamole := payload["guacamole"].(map[string]any)
	if guacamole["available"] != true || guacamole["reason"] != "ready" || guacamole["ws_path"] != "/remote-desktop/vnc/guacamole" {
		t.Fatalf("unexpected guacamole payload %#v", guacamole)
	}
	if payload["default_protocol"] != "vnc" {
		t.Fatalf("unexpected default protocol %#v", payload["default_protocol"])
	}
	protocols, ok := payload["protocols"].([]any)
	if !ok || len(protocols) != 2 || protocols[1].(map[string]any)["id"] != "rdp" {
		t.Fatalf("unexpected protocol options %#v", payload["protocols"])
	}
	port, _ := strconv.ParseFloat(portText, 64)
	if guacamole["port"] != port {
		t.Fatalf("unexpected guacd port %#v", guacamole["port"])
	}
}

func TestVNCViewersHandlerReportsDisabled(t *testing.T) {
	t.Setenv("BOREALIS_GUACAMOLE_ENABLED", "0")
	mux := http.NewServeMux()
	registerVNCRoutes(mux, vncTestAuth(&fakeVNCStore{profile: operatorProfile{Username: "operator", Role: "Admin"}}), nil, nil)

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/vnc/viewers", nil)
	request.Header.Set("Authorization", "Bearer "+testAuthToken)
	mux.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", recorder.Code, recorder.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("response decode failed: %v", err)
	}
	guacamole := payload["guacamole"].(map[string]any)
	if guacamole["enabled"] != false || guacamole["available"] != false || guacamole["reason"] != "disabled" {
		t.Fatalf("unexpected disabled payload %#v", guacamole)
	}
}

func TestVNCSessionRoutesUseGoHandler(t *testing.T) {
	mux := http.NewServeMux()
	registerVNCRoutes(mux, vncTestAuth(&fakeVNCStore{profile: operatorProfile{Username: "operator", Role: "Admin"}}), nil, nil)

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/vnc/establish", nil)
	request.Header.Set("Authorization", "Bearer "+testAuthToken)
	mux.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected Go validation 400, got %d body=%s", recorder.Code, recorder.Body.String())
	}
}

func TestRemoteDesktopEstablishRejectsProtocolAndRDPInputBeforeDeviceLookup(t *testing.T) {
	for _, testCase := range []struct {
		name string
		body string
		err  string
	}{
		{name: "protocol", body: `{"agent_id":"LAB-AIO-01_SYSTEM","protocol":"telnet"}`, err: "invalid_protocol"},
		{name: "credential", body: `{"agent_id":"LAB-AIO-01_SYSTEM","protocol":"rdp","credential_id":4.5}`, err: "invalid_rdp_credentials"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			mux := http.NewServeMux()
			registerVNCRoutes(mux, vncTestAuth(&fakeVNCStore{profile: operatorProfile{Username: "operator", Role: "Admin"}}), nil, nil)
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/api/vnc/establish", strings.NewReader(testCase.body))
			request.Header.Set("Authorization", "Bearer "+testAuthToken)
			request.Header.Set("Content-Type", "application/json")
			mux.ServeHTTP(recorder, request)
			if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), testCase.err) {
				t.Fatalf("expected validation error %q, got %d body=%s", testCase.err, recorder.Code, recorder.Body.String())
			}
		})
	}
}

func TestRequestVNCServerCredentialConsumesWorkerCallEnvelope(t *testing.T) {
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/remote-ops/host-service/call" {
			t.Fatalf("unexpected worker path %s", r.URL.Path)
		}
		if got := r.Header.Get(internalTokenHeader); got != goInternalToken([]byte("test-secret")) {
			t.Fatalf("unexpected internal token %q", got)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode worker request: %v", err)
		}
		if body["event_name"] != "vnc_credential_request" || body["hostname"] != "LAB-OPERATOR-01" {
			t.Fatalf("unexpected worker body %#v", body)
		}
		if body["timeout_seconds"] != float64(1) {
			t.Fatalf("unexpected timeout %#v", body["timeout_seconds"])
		}
		payload := body["payload"].(map[string]any)
		if payload["timeout_seconds"] != float64(1) {
			t.Fatalf("Agent payload missing readiness timeout %#v", payload)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"called": true,
			"response": map[string]any{
				"request_id":             payload["request_id"],
				"controller_password":    "12345678",
				"credential_revision":    12345,
				"display_topology":       []map[string]any{{"id": "1", "width": 1024, "height": 768}},
				"display_virtual_bounds": map[string]any{"width": 1024, "height": 768},
			},
		})
	}))
	defer worker.Close()

	credential, err := requestVNCServerCredential(
		context.Background(),
		vncTestAuth(&fakeVNCStore{}),
		routeForTestWorker(t, worker.URL),
		"LAB-OPERATOR-01",
		"system",
		"LAB-OPERATOR-01_SYSTEM",
		"vnc_establish",
		1,
	)
	if err != nil {
		t.Fatalf("expected credential, got error %v", err)
	}
	if credential.ControllerPassword != "12345678" || credential.CredentialRevision != 12345 {
		t.Fatalf("unexpected credential %#v", credential)
	}
	if len(credential.DisplayTopology) != 1 || credential.DisplayVirtualBounds["width"] != float64(1024) {
		t.Fatalf("display data missing %#v", credential)
	}
}

func TestRequestVNCServerCredentialRejectsAgentNotReady(t *testing.T) {
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode worker request: %v", err)
		}
		payload := body["payload"].(map[string]any)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"called": true,
			"response": map[string]any{
				"status":         "error",
				"error":          "vnc_service_not_ready",
				"detail":         "UltraVNC service is STOP_PENDING",
				"request_id":     payload["request_id"],
				"ready":          false,
				"service_state":  "STOP_PENDING",
				"listener_state": "listening",
			},
		})
	}))
	defer worker.Close()

	_, err := requestVNCServerCredential(
		context.Background(),
		vncTestAuth(&fakeVNCStore{}),
		routeForTestWorker(t, worker.URL),
		"LAB-CA-01",
		"system",
		"LAB-CA-01_SYSTEM",
		"vnc_establish",
		1,
	)
	if err == nil || err.Error() != "UltraVNC service is STOP_PENDING" {
		t.Fatalf("expected agent readiness error, got %v", err)
	}
}

func TestRequestVNCStartReadyConsumesWorkerCallEnvelope(t *testing.T) {
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/remote-ops/host-service/call" {
			t.Fatalf("unexpected worker path %s", r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode worker request: %v", err)
		}
		if body["event_name"] != "vnc_start" || body["hostname"] != "LAB-CAMERA-01" {
			t.Fatalf("unexpected worker body %#v", body)
		}
		if body["timeout_seconds"] != float64(12) {
			t.Fatalf("unexpected timeout %#v", body["timeout_seconds"])
		}
		payload := body["payload"].(map[string]any)
		if payload["session_id"] != "session-1" || payload["agent_id"] != "LAB-CAMERA-01_SYSTEM" {
			t.Fatalf("unexpected start payload %#v", payload)
		}
		if payload["timeout_seconds"] != float64(12) {
			t.Fatalf("Agent payload missing readiness timeout %#v", payload)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"called": true,
			"response": map[string]any{
				"status": "ok",
				"ready":  true,
			},
		})
	}))
	defer worker.Close()

	response, status, workerErr := requestVNCStartReady(
		context.Background(),
		vncTestAuth(&fakeVNCStore{}),
		routeForTestWorker(t, worker.URL),
		"LAB-CAMERA-01",
		"system",
		map[string]any{
			"agent_id":   "LAB-CAMERA-01_SYSTEM",
			"session_id": "session-1",
			"reason":     "vnc_establish",
		},
		12,
	)
	if workerErr != nil || status != http.StatusOK {
		t.Fatalf("expected ready start, status=%d error=%#v", status, workerErr)
	}
	if response["ready"] != true {
		t.Fatalf("unexpected response %#v", response)
	}
}

func TestRequestVNCStartReadyRejectsAgentNotReady(t *testing.T) {
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"called": true,
			"response": map[string]any{
				"status": "ok",
				"ready":  false,
				"detail": "UltraVNC listener still settling",
			},
		})
	}))
	defer worker.Close()

	_, status, workerErr := requestVNCStartReady(
		context.Background(),
		vncTestAuth(&fakeVNCStore{}),
		routeForTestWorker(t, worker.URL),
		"LAB-CAMERA-01",
		"system",
		map[string]any{"agent_id": "LAB-CAMERA-01_SYSTEM", "session_id": "session-1"},
		1,
	)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", status)
	}
	if cleanText(workerErr["error"]) != "vnc_agent_not_ready" || cleanText(workerErr["detail"]) != "UltraVNC listener still settling" {
		t.Fatalf("unexpected error %#v", workerErr)
	}
}

func TestVNCRecordProxyFirstFrameUpdatesSessionSnapshot(t *testing.T) {
	runtime := newVNCRuntime(nil, nil)
	session, participant, created := runtime.ensureSession(
		"agent-1",
		"operator",
		vncCredential{ControllerPassword: "12345678", CredentialRevision: 1},
		true,
	)
	if !created {
		t.Fatalf("expected new session")
	}
	runtime.recordProxyFirstFrame(session.SessionID, participant.ParticipantID, "size")
	snapshot := runtime.sessionSnapshot(session, "operator")
	if snapshot["first_frame_at"] == nil {
		t.Fatalf("first frame was not recorded in session snapshot: %#v", snapshot)
	}
}

func TestVNCPendingStopCancelledOnEstablish(t *testing.T) {
	runtime := newVNCRuntime(nil, nil)
	runtime.scheduleVNCStop(nil, nil, "LAB-CAMERA-01", "system", "agent-1", "operator_disconnect")
	runtime.cancelPendingStop("agent-1", "vnc_establish")
	runtime.mu.Lock()
	_, exists := runtime.stops["agent-1"]
	runtime.mu.Unlock()
	if exists {
		t.Fatalf("pending stop was not cancelled")
	}
}

func TestVNCWorkerSessionNeedsAuthRetryOnlyForAuthFailure(t *testing.T) {
	if !vncWorkerSessionNeedsAuthRetry(map[string]any{"error": "vnc_auth_failed"}) {
		t.Fatalf("expected vnc_auth_failed to request auth retry")
	}
	if !vncErrorNeedsAuthRetry("too_many_auth_failures:Your connection has been rejected to many attempts.") {
		t.Fatalf("expected UltraVNC lockout reason to request auth retry")
	}
	if !vncWorkerSessionIsAuthLockout(map[string]any{"error": "vnc_auth_failed", "detail": "too_many_auth_failures:Your connection has been rejected to many attempts."}) {
		t.Fatalf("expected UltraVNC lockout detail to be detected")
	}
	if vncWorkerSessionNeedsAuthRetry(map[string]any{"error": "vnc_auth_lockout", "detail": "too_many_auth_failures:Your connection has been rejected to many attempts."}) {
		t.Fatalf("UltraVNC lockout should not start credential rotation")
	}
	if got := vncWorkerSessionAuthRetryReason(map[string]any{"error": "vnc_auth_failed", "detail": "too_many_auth_failures:Your connection has been rejected to many attempts."}); got != "too_many_auth_failures:Your connection has been rejected to many attempts." {
		t.Fatalf("expected lockout detail to be preserved, got %q", got)
	}
	if vncWorkerSessionIsAuthLockout(map[string]any{"error": "vnc_auth_failed", "detail": "auth_failed"}) {
		t.Fatalf("plain auth failures should still rotate credentials")
	}
	if vncWorkerSessionNeedsAuthRetry(map[string]any{"error": "vnc_backend_unreachable"}) {
		t.Fatalf("backend reachability errors should not rotate credentials")
	}
	if vncWorkerSessionNeedsAuthRetry(nil) {
		t.Fatalf("nil worker error should not request auth retry")
	}
	if !vncWorkerSessionIsAuthRecoveryPayload(map[string]any{"error": "vnc_auth_retry_settling"}) {
		t.Fatalf("auth retry settling payload should preserve auth recovery state")
	}
	if !vncWorkerSessionIsAuthRecoveryPayload(map[string]any{"error": "vnc_auth_retry_in_progress"}) {
		t.Fatalf("auth retry in-progress payload should preserve auth recovery state")
	}
	if vncWorkerSessionIsAuthRecoveryPayload(map[string]any{"error": "vnc_backend_unreachable"}) {
		t.Fatalf("backend reachability errors should still record generic worker failure")
	}
}

func TestVNCAgentAuthRetryReservationDebouncesPreviousProxyClose(t *testing.T) {
	runtime := newVNCRuntime(nil, nil)
	session, participant, _ := runtime.ensureSession(
		"agent-1",
		"operator",
		vncCredential{ControllerPassword: "secret", CredentialRevision: 1},
		true,
	)
	now := time.Unix(1700001000, 0).UTC()

	if reservation := runtime.reserveAgentAuthRetry("agent-1", now, ""); reservation.Needed {
		t.Fatalf("fresh session should not reserve auth retry: %#v", reservation)
	}
	runtime.recordProxyClose(session.SessionID, participant.ParticipantID, "vnc_auth_failed")
	reservation := runtime.reserveAgentAuthRetry("agent-1", now, "")
	if !reservation.Needed || !reservation.Reserved {
		t.Fatalf("previous proxy auth failure should reserve auth retry: %#v", reservation)
	}
	blocked := runtime.reserveAgentAuthRetry("agent-1", now.Add(10*time.Second), "")
	if !blocked.Needed || blocked.Reserved || blocked.RetryAfterSeconds <= 0 {
		t.Fatalf("second auth retry should be debounced: %#v", blocked)
	}
	runtime.finishAgentAuthRetry("agent-1", false, "vnc_agent_live_credentials_unavailable")
	settling := runtime.reserveAgentAuthRetry("agent-1", now.Add(30*time.Second), "")
	if settling.Needed {
		t.Fatalf("failed auth retry should stop settling after 30 second cooldown: %#v", settling)
	}
	probe := runtime.reserveAgentAuthRetry("agent-1", now.Add(31*time.Second), "")
	if probe.Needed {
		t.Fatalf("settled failed retry should allow normal credential probe before rotating again: %#v", probe)
	}
	if !runtime.agentAuthProbeRequired("agent-1") {
		t.Fatalf("settled failed retry should require worker auth probe before clearing")
	}
	runtime.clearAgentAuthRetryAfterWorkerReady("agent-1")
	if runtime.agentAuthProbeRequired("agent-1") {
		t.Fatalf("worker-ready auth probe should clear retry state")
	}
	runtime.recordProxyClose(session.SessionID, participant.ParticipantID, "vnc_auth_failed")
	stale := runtime.reserveAgentAuthRetry("agent-1", now.Add(31*time.Second), "")
	if !stale.Needed || !stale.Reserved {
		t.Fatalf("fresh auth failure after cooldown should reserve new retry: %#v", stale)
	}
	runtime.recordProxyFirstFrame(session.SessionID, participant.ParticipantID, "size")
	cleared := runtime.reserveAgentAuthRetry("agent-1", now.Add(32*time.Second), "")
	if cleared.Needed {
		t.Fatalf("first frame should clear auth retry state: %#v", cleared)
	}
}

func TestVNCAuthRetryStateSurvivesStaleParticipantCleanup(t *testing.T) {
	runtime := newVNCRuntime(nil, nil)
	session, participant, _ := runtime.ensureSession(
		"agent-1",
		"operator",
		vncCredential{ControllerPassword: "secret", CredentialRevision: 1},
		true,
	)
	runtime.recordProxyClose(session.SessionID, participant.ParticipantID, "vnc_auth_failed")
	if reservation := runtime.reserveAgentAuthRetry("agent-1", time.Now().UTC(), ""); !reservation.Needed || !reservation.Reserved {
		t.Fatalf("expected auth retry reservation before cleanup: %#v", reservation)
	}
	runtime.finishAgentAuthRetry("agent-1", false, "vnc_agent_live_credentials_unavailable")
	participant.LastActivityAt = time.Now().UTC().Add(-2 * time.Minute)
	participant.ActiveConnections = 0

	retained := runtime.sessionByAgent("agent-1")
	if retained == nil {
		t.Fatalf("auth retry settle state should survive stale participant cleanup")
	}
	if !runtime.agentAuthProbeRequired("agent-1") {
		t.Fatalf("retained auth retry state should require worker auth probe")
	}
}

func TestVNCAuthLockoutMarksSettleWithoutRotation(t *testing.T) {
	t.Setenv("BOREALIS_VNC_AUTH_RETRY_COOLDOWN_SECONDS", "30")
	t.Setenv("BOREALIS_VNC_AUTH_LOCKOUT_COOLDOWN_SECONDS", "30")

	runtime := newVNCRuntime(nil, nil)
	runtime.ensureSession(
		"agent-1",
		"operator",
		vncCredential{ControllerPassword: "secret", CredentialRevision: 1},
		true,
	)
	now := time.Unix(1700002000, 0).UTC()
	runtime.markAgentAuthRetrySettling("agent-1", "too_many_auth_failures:Your connection has been rejected to many attempts.")
	runtime.mu.Lock()
	session := runtime.byID[runtime.byAgent["agent-1"]]
	session.AuthRetryStartedAt = now
	session.AuthRetryCompletedAt = now
	runtime.mu.Unlock()

	reservation := runtime.reserveAgentAuthRetry("agent-1", now.Add(10*time.Second), "")
	if !reservation.Needed || reservation.Reserved {
		t.Fatalf("lockout should settle without immediate rotation: %#v", reservation)
	}
	if reservation.RetryAfterSeconds > 20 {
		t.Fatalf("lockout retry hint should stay inside 30 second SLA: %#v", reservation)
	}
	afterLockout := runtime.reserveAgentAuthRetry("agent-1", now.Add(31*time.Second), "")
	if afterLockout.Needed {
		t.Fatalf("expired lockout cooldown should allow normal credential auth probe: %#v", afterLockout)
	}
	if !runtime.agentAuthProbeRequired("agent-1") {
		t.Fatalf("lockout settle state should still require auth probe")
	}
}

func TestVNCFailedCredentialRecoveryUsesFastSettleCooldown(t *testing.T) {
	t.Setenv("BOREALIS_VNC_AUTH_RETRY_COOLDOWN_SECONDS", "30")
	t.Setenv("BOREALIS_VNC_AUTH_LOCKOUT_COOLDOWN_SECONDS", "30")

	runtime := newVNCRuntime(nil, nil)
	runtime.ensureSession(
		"agent-1",
		"operator",
		vncCredential{ControllerPassword: "secret", CredentialRevision: 1},
		true,
	)
	now := time.Unix(1700002500, 0).UTC()
	runtime.finishAgentAuthRetry("agent-1", false, "vnc_agent_live_credentials_unavailable")
	runtime.mu.Lock()
	session := runtime.byID[runtime.byAgent["agent-1"]]
	session.AuthRetryStartedAt = now
	session.AuthRetryCompletedAt = now
	runtime.mu.Unlock()

	stillSettling := runtime.reserveAgentAuthRetry("agent-1", now.Add(10*time.Second), "")
	if !stillSettling.Needed || stillSettling.Reserved || stillSettling.RetryAfterSeconds > 20 {
		t.Fatalf("failed credential recovery should return fast retry hint: %#v", stillSettling)
	}
	afterSettle := runtime.reserveAgentAuthRetry("agent-1", now.Add(31*time.Second), "")
	if afterSettle.Needed {
		t.Fatalf("expired failed credential recovery cooldown should allow normal credential probe: %#v", afterSettle)
	}
}

func TestVNCAuthLockoutStateSurvivesGenericWorkerReturn(t *testing.T) {
	t.Setenv("BOREALIS_VNC_AUTH_RETRY_COOLDOWN_SECONDS", "30")
	t.Setenv("BOREALIS_VNC_AUTH_LOCKOUT_COOLDOWN_SECONDS", "30")

	runtime := newVNCRuntime(nil, nil)
	session, _, _ := runtime.ensureSession(
		"agent-1",
		"operator",
		vncCredential{ControllerPassword: "secret", CredentialRevision: 1},
		true,
	)
	now := time.Unix(1700003000, 0).UTC()
	lockoutErr := map[string]any{
		"error":  "vnc_auth_failed",
		"detail": "too_many_auth_failures:Your connection has been rejected to many attempts.",
	}
	runtime.markAgentAuthRetrySettling("agent-1", vncWorkerSessionAuthRetryReason(lockoutErr))
	runtime.mu.Lock()
	session.AuthRetryStartedAt = now
	session.AuthRetryCompletedAt = now
	runtime.mu.Unlock()

	if !vncWorkerSessionIsAuthRecoveryPayload(vncAuthRetrySettlingPayload(30)) {
		runtime.recordError(session.SessionID, "worker_guacamole_unavailable")
	}
	blocked := runtime.reserveAgentAuthRetry("agent-1", now.Add(10*time.Second), "")
	if !blocked.Needed || blocked.Reserved || blocked.RetryAfterSeconds > 20 {
		t.Fatalf("generic worker return should not erase lockout cooldown: %#v", blocked)
	}
}

func TestVNCDefaultReadinessWaitsStayInsideOperatorSLA(t *testing.T) {
	cases := map[string]float64{
		"establish_deadline":     defaultVNCEstablishDeadlineSeconds,
		"live_credentials":       defaultVNCLiveCredentialWaitSeconds,
		"start_ready":            defaultVNCStartReadyWaitSeconds,
		"recovery_ready":         defaultVNCRecoveryReadyWaitSeconds,
		"restart_ready":          defaultVNCRestartReadyWaitSeconds,
		"auth_retry_credentials": defaultVNCAuthRetryCredentialWaitSeconds,
		"auth_retry_ready":       defaultVNCAuthRetryReadyWaitSeconds,
		"auth_retry_cooldown":    defaultVNCAuthRetryCooldownSeconds,
		"auth_lockout_cooldown":  defaultVNCAuthLockoutCooldownSeconds,
	}
	for name, got := range cases {
		if got > defaultVNCEstablishDeadlineSeconds {
			t.Fatalf("%s wait exceeds Remote Desktop establish SLA: got %.1fs want <= %.1fs", name, got, float64(defaultVNCEstablishDeadlineSeconds))
		}
	}
}

func TestVNCWaitOverridesClampToEstablishSLA(t *testing.T) {
	t.Setenv("BOREALIS_VNC_ESTABLISH_DEADLINE_SECONDS", "120")
	t.Setenv("BOREALIS_VNC_AUTH_RETRY_COOLDOWN_SECONDS", "120")
	t.Setenv("BOREALIS_VNC_AUTH_LOCKOUT_COOLDOWN_SECONDS", "300")
	t.Setenv("BOREALIS_VNC_START_READY_WAIT_SECONDS", "90")

	if got := vncEstablishTimeout(); got != 75*time.Second {
		t.Fatalf("establish deadline should clamp to 75s, got %s", got)
	}
	if got := vncAuthRetryCooldown(); got != 75*time.Second {
		t.Fatalf("auth retry cooldown should clamp to 75s, got %s", got)
	}
	if got := vncAuthLockoutCooldown(); got != 75*time.Second {
		t.Fatalf("auth lockout cooldown should clamp to 75s, got %s", got)
	}
	deadline := time.Now().Add(20 * time.Second)
	if got := vncBoundedWaitSeconds("BOREALIS_VNC_START_READY_WAIT_SECONDS", defaultVNCStartReadyWaitSeconds, deadline); got > 20 {
		t.Fatalf("bounded wait should clamp to remaining establish budget, got %.1fs", got)
	}
}

func TestRemoteDesktopSlowDeviceBudgets(t *testing.T) {
	if defaultVNCStartReadyWaitSeconds != 60 || defaultVNCLiveCredentialWaitSeconds != 60 {
		t.Fatalf("VNC Agent readiness budgets must allow 60 seconds")
	}
	if defaultVNCEstablishDeadlineSeconds != 75 {
		t.Fatalf("VNC establish budget must preserve post-readiness overhead")
	}
}

func TestProbeRFBServerRequiresBanner(t *testing.T) {
	host, port := startRFBTestServer(t, func(conn net.Conn) {
		time.Sleep(200 * time.Millisecond)
	})

	result := probeRFBServer(host, port, 100*time.Millisecond)
	if result.Ready {
		t.Fatalf("TCP-only listener should not count as RFB ready: %#v", result)
	}
	if result.Stage != "banner_read_timeout" {
		t.Fatalf("TCP-only listener stage=%q want banner_read_timeout", result.Stage)
	}
}

func TestProbeRFBServerAcceptsBanner(t *testing.T) {
	host, port := startRFBTestServer(t, func(conn net.Conn) {
		_, _ = conn.Write([]byte("RFB 003.008\n"))
	})

	result := probeRFBServer(host, port, 500*time.Millisecond)
	if !result.Ready || result.Stage != "rfb_ready" {
		t.Fatalf("RFB banner should count as VNC backend ready: %#v", result)
	}
	if result.BytesRead != 12 || result.Attempts != 1 {
		t.Fatalf("RFB banner diagnostics incomplete: %#v", result)
	}
}

func TestProbeRFBServerClassifiesShortBanner(t *testing.T) {
	host, port := startRFBTestServer(t, func(conn net.Conn) {
		_, _ = conn.Write([]byte("RFB "))
	})

	result := probeRFBServer(host, port, 500*time.Millisecond)
	if result.Ready || result.Stage != "banner_short_read" {
		t.Fatalf("short RFB banner diagnostics wrong: %#v", result)
	}
	if result.BytesRead != 4 {
		t.Fatalf("short RFB banner bytes=%d want 4", result.BytesRead)
	}
}

func TestProbeRFBServerClassifiesInvalidBanner(t *testing.T) {
	host, port := startRFBTestServer(t, func(conn net.Conn) {
		_, _ = conn.Write([]byte("NOT-RFB-DATA"))
	})

	result := probeRFBServer(host, port, 500*time.Millisecond)
	if result.Ready || result.Stage != "invalid_banner" {
		t.Fatalf("invalid RFB banner diagnostics wrong: %#v", result)
	}
}

func TestProbeRFBServerClassifiesDialFailure(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}

	result := probeRFBServer("127.0.0.1", port, 500*time.Millisecond)
	if result.Ready || result.Stage != "dial_failed" {
		t.Fatalf("dial failure diagnostics wrong: %#v", result)
	}
	if result.Error == "" {
		t.Fatalf("dial failure should retain sanitized socket error")
	}
}

func TestVNCRFBProbeFailurePayloadUsesProbeStage(t *testing.T) {
	cases := map[string]string{
		"dial_failed":         "VNC backend did not accept a TCP connection before readiness timeout.",
		"banner_read_timeout": "VNC backend accepted TCP but did not send a complete RFB banner before readiness timeout.",
		"banner_short_read":   "VNC backend closed the connection before sending a complete RFB banner.",
		"invalid_banner":      "VNC backend accepted TCP but returned an invalid RFB banner.",
	}
	for stage, detail := range cases {
		result := vncRFBProbeFailurePayload(vncRFBProbeResult{Stage: stage, Attempts: 3, ElapsedMS: 1250}, "10.255.0.100", 5900, 6)
		if result["detail"] != detail || result["probe_stage"] != stage {
			t.Fatalf("stage %s payload=%#v", stage, result)
		}
		if result["probe_attempts"] != 3 || result["probe_elapsed_ms"] != int64(1250) {
			t.Fatalf("stage %s diagnostics missing: %#v", stage, result)
		}
	}
}

func startRFBTestServer(t *testing.T, handler func(net.Conn)) (string, int) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() {
		_ = listener.Close()
	})
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		handler(conn)
	}()
	addr := listener.Addr().(*net.TCPAddr)
	return "127.0.0.1", addr.Port
}

func TestNormalizePerformancePreferencePreservesSpeedBias(t *testing.T) {
	cases := map[any]int{
		-4:    -2,
		-2:    -2,
		-1:    -1,
		0:     0,
		1:     1,
		2:     2,
		4:     2,
		" -2": -2,
		"2":   2,
	}
	for input, expected := range cases {
		if got := normalizePerformancePreference(input); got != expected {
			t.Fatalf("normalizePerformancePreference(%#v)=%d want %d", input, got, expected)
		}
	}
}

func TestNormalizeVNCImageCodec(t *testing.T) {
	cases := map[any]string{
		"jpg":     "jpeg",
		"jpeg":    "jpeg",
		"JPEG":    "jpeg",
		"png":     "png",
		" PNG ":   "png",
		"webp":    "",
		"unknown": "",
		"":        "",
		nil:       "",
	}
	for input, expected := range cases {
		if got := normalizeVNCImageCodec(input); got != expected {
			t.Fatalf("normalizeVNCImageCodec(%#v)=%q want %q", input, got, expected)
		}
	}
}

func TestVNCRemoteSessionObservation(t *testing.T) {
	// The browser can refresh on an API replica other than the one that
	// admitted its session. Only the original Worker can confirm this viewer.
	auth, store := testAuthServiceWithStore(operatorProfile{ID: 7, Username: "operator", Role: "Admin"})
	const agent = "LAB-OPERATOR-01_SYSTEM"
	const id = "1234567890abcdef1234567890abcdef"
	const viewer = "22222222222222222222222222222222"
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if r.URL.Path != "/remote-desktop/vnc/participant" || r.Method != http.MethodPost ||
			r.Header.Get(internalTokenHeader) != goInternalToken([]byte("test-secret")) ||
			json.NewDecoder(r.Body).Decode(&body) != nil || body["session_id"] != id ||
			body["agent_id"] != agent || body["operator_id"] != "operator" || body["worker_guid"] != "worker-1" || body["route_generation"] != float64(1) {
			t.Error("invalid private observation")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"participant_id": viewer, "password": "must-not-proxy"})
	}))
	defer worker.Close()
	site := int64(1)
	store.remoteOpsResult = remoteOpsSessionResult{Device: remoteOpsSessionDevice{AgentID: agent, GUID: "00000000-0000-4000-8000-000000000123", SiteID: &site}, Route: routeForTestWorker(t, worker.URL)}
	replica := &vncRuntime{}
	get := func(query string) string {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/vnc/sessions?"+query, nil)
		req.Header.Set("Authorization", "Bearer "+testAuthToken)
		vncSessionsHandler(auth, replica)(rec, req)
		if rec.Code != 200 || strings.Contains(rec.Body.String(), "must-not-proxy") {
			t.Fatal("incorrect session filter")
		}
		return rec.Body.String()
	}
	query := "agent_id=" + agent + "&session_id=" + id
	if !strings.Contains(get(query), viewer) {
		t.Fatal("a valid viewer disappeared on a second API replica")
	}
	if len(replica.byID) > 0 || strings.Contains(get("agent_id="+agent), viewer) || strings.Contains(get(query+"0"), viewer) {
		t.Fatal("unexpected session discovery")
	}
	store.remoteOpsErr = context.Canceled
	store.remoteOpsStatus = http.StatusForbidden
	if strings.Contains(get(query), viewer) {
		t.Fatal("returned a viewer outside current device scope")
	}
}
