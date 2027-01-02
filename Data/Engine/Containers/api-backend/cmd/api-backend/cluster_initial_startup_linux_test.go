package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type passiveLease struct {
	calls atomic.Int32
	held  bool
}

func (l *passiveLease) ExecContext(_ context.Context, q string, args ...any) (sql.Result, error) {
	if !strings.Contains(q, "INSERT INTO engine.cluster_application_leases") || args[0] != clusterControllerLeaseName {
		panic("unexpected controller effect")
	}
	l.calls.Add(1)
	if l.held {
		return driver.RowsAffected(1), nil
	}
	return driver.RowsAffected(0), nil
}

func TestInitialControllerEntry(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	c := custodyFixture(t, dir)
	for _, step := range initialOrder {
		if step == bootstrapSeal {
			break
		}
		if step == bootstrapSeedSQL {
			custodySignal(t, dir, "migration")
		}
		if err := reconcileInitial(ctx, installer, c, time.Now); err != nil {
			t.Fatal(step, err)
		}
	}
	lease := &passiveLease{}
	start := func() *clusterController {
		s := &initialControllerStartup{boundary: custodyFixture(t, dir), deploymentUID: "70000000-0000-4000-8000-000000000000"}
		s.pending = func(c *clusterController, claimed bool) (initialBoundary, error) {
			h := *s.boundary.(*initialCustody)
			h.PendingLease = func(ctx context.Context, r *initialRead) (time.Time, error) {
				if !initialLeaseEligible(*r, claimed, s.deploymentUID) {
					return time.Time{}, errBootstrapPassive
				}
				if owned, err := writeControllerLease(ctx, lease, c.holder, c.now().Unix()); !owned || err != nil {
					return time.Time{}, err
				}
				return c.now().Add(clusterControllerLeaseTTL), nil
			}
			return &h, nil
		}
		store, closeStore, err := s.openStore(gatewayConfig{DatabaseURL: "postgres://test@localhost:1/unused"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(closeStore)
		return &clusterController{startup: s, store: store.(*postgresOperatorStore), holder: fmt.Sprint(os.Getpid()), now: time.Now, leaseTransport: lease}
	}
	tick := func() {
		t.Helper()
		cc := start()
		if err := cc.runOnce(ctx); err != nil || cc.lastPrune.Load() != 0 || !cc.nextSSHCleanup.IsZero() || cc.scratchReady || cc.store.db.Stats().OpenConnections != 0 {
			t.Fatal("unexpected controller work", err)
		}
	}
	cc := start()
	if err := cc.store.db.Close(); err != nil {
		t.Fatal(err)
	}
	health := cc.healthServer().Handler
	check := func(method, url string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		health.ServeHTTP(w, httptest.NewRequest(method, url, nil))
		if w.Code != want || url == "/ready" && !strings.Contains(w.Body.String(), "controller_passive") {
			t.Fatal(url, w.Code, w.Body)
		}
	}
	check("GET", "/startup", 200)
	check("GET", "/live", 200)
	check("GET", "/ready", 503)
	check("POST", clusterSSHJoinBrokerPath, 503)
	tick()
	if lease.calls.Load() != 0 {
		t.Fatal("lease before seal")
	}
	custodySignal(t, dir, "started")
	if err := reconcileInitial(ctx, installer, c, time.Now); err != nil {
		t.Fatal(err)
	}
	tick()
	check("GET", "/ready", 503)
	if lease.calls.Load() != 1 {
		t.Fatal("no lease attempt")
	}
	lease.held = true
	cc.startup.deploymentUID = "wrong"
	if cc.runOnce(ctx) == nil || lease.calls.Load() != 1 {
		t.Fatal("unbound controller")
	}
	cc.startup.deploymentUID = "70000000-0000-4000-8000-000000000000"
	journal := cc.startup.boundary.(*initialCustody)
	read := journal.Read
	journal.Read = func(ctx context.Context, actor initialActor) (initialRead, initialIdentity, error) {
		r, id, err := read(ctx, actor)
		r.Bootstrap.Live.Identity.SystemID++
		return r, id, err
	}
	if err := cc.runOnce(ctx); err == nil || lease.calls.Load() != 1 {
		t.Fatal("lease attempted before database authority", err)
	}
	journal.Read = read
	if err := cc.startup.reconcile(ctx, cc, true); err == nil || lease.calls.Load() != 1 {
		t.Fatal("lease after mismatched claim", err)
	}
	tick() // acknowledgement of claim not retained in this process
	stage, err := cc.startup.stage(ctx)
	if err != nil || !stage.claimed || stage.completed {
		t.Fatal(stage, err)
	}
	check("POST", clusterSSHSourceBrokerPath, 503)
	for _, name := range setupRoles {
		tick()
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	tick()
	if _, err := os.Stat(filepath.Join(dir, "job-scheduler")); !os.IsNotExist(err) {
		t.Fatal("early scheduler")
	}
	custodySignal(t, dir, "setup-complete")
	for range len(permanentRoles) - len(setupRoles) + 1 {
		tick()
	}
	stage, err = cc.startup.stage(ctx)
	if err != nil || !stage.completed || cc.startup.serving(ctx) {
		t.Fatal(stage, err)
	}
	check("POST", clusterSSHSourceBrokerPath, 503)
}

func TestInitialRestrictedSetup(t *testing.T) {
	gate := &authLoginTestGate{state: map[string]any{"phase": bootstrapPhaseAegisUnlockRequired, "configured": true, "locked": true}}
	cipher := &authLoginTestAegis{}
	auth := newAuthLoginTestService(&authLoginTestStore{}, gate, cipher)
	current := true
	var observations int
	gateway := initialSetupGateway(auth, func(context.Context) bool { observations++; return current })
	check := func(method, path string, status int) {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(`{"cipher":"test-unlock"}`))
		req.Header.Set("Content-Type", "application/json")
		gateway.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatal(path, w.Code)
		}
	}
	check("GET", "/startup", 200)
	check("GET", "/live", 200)
	check("GET", "/ready", 503) // no SQL connection
	check("GET", "/api/bootstrap/state", 200)
	check("POST", "/api/bootstrap/admin/recover", 503)
	check("POST", "/internal/cluster/k3s-join-result", 503)
	check("POST", "/api/bootstrap/%61egis/unlock", 503)
	if observations != 2 {
		t.Fatal("unrelated or untrusted request triggered setup observation", observations)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelled := initialSetupGateway(auth, func(ctx context.Context) bool { cancel(); return true })
	w := httptest.NewRecorder()
	cancelled.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "POST", "/api/bootstrap/aegis/unlock", strings.NewReader(`{"cipher":"stale"}`)))
	if w.Code != 503 || cipher.unlockedCipher != "" {
		t.Fatal("cancelled setup action")
	}
	current = false
	check("GET", "/startup", 200)
	check("GET", "/live", 200)
	check("GET", "/api/bootstrap/state", 503)
	check("POST", "/api/bootstrap/aegis/unlock", 503)
	if cipher.unlockedCipher != "" {
		t.Fatal("unauthorized unlock")
	}
	current = true
	check("POST", "/api/bootstrap/aegis/unlock", 200)
	if cipher.unlockedCipher != "test-unlock" {
		t.Fatal("unlock unavailable")
	}
	check("GET", "/api/devices", 503)
}

func TestInitialDirectProjection(t *testing.T) {
	seed := testSeed()
	r := unseededFixture(seed).Receipt
	s := clusterControllerState{ClusterID: seed.ClusterID, BaselineSHA: seed.SourceSHA, BaselineRelease: "2026.12.1-rc.13", HMRState: "inactive", ActiveSize: 1, DesiredSize: 1, Status: "Initializing"}
	spec, status, err := initialClusterResource(s, r)
	if err != nil || spec["accessMode"] != "Direct" || spec["clusterVIP"] != nil || status["phase"] != "Initializing" {
		t.Fatal(spec, status, err)
	}
	if _, _, err = clusterResourceState(s); err == nil {
		t.Fatal("legacy path widened")
	}
	s.Enabled = true
	s.Status = "Healthy"
	if _, _, err = initialClusterResource(s, r); err == nil {
		t.Fatal("missing projection identity")
	}
	r.ProjectionUID = "projection"
	if _, _, err = initialClusterResource(s, r); err != nil {
		t.Fatal(err)
	}
	s.EdgeVIP = "10.0.0.10"
	spec, _, err = initialClusterResource(s, r)
	if err != nil || spec["clusterVIP"] != s.EdgeVIP || spec["accessMode"] != nil {
		t.Fatal(spec, err)
	}
	s.DesiredSize = 3
	if _, _, err = initialClusterResource(s, r); err == nil {
		t.Fatal("unexpected expansion")
	}
}
