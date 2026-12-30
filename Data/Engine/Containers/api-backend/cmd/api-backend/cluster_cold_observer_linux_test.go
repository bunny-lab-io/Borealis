//go:build borealis_c2

package main

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Use the pending controller's actual enablement transaction, not a
// fabricated grant or a second schema. The cold API must not be able to
// change application data, even through an implicit statement.
func exerciseColdReadback(t *testing.T, ctx context.Context, db *sql.DB, a initialAuthority) {
	t.Helper()
	owner, exp, err := readTenure(ctx, db, a.Origin)
	if err != nil || owner.Holder == "" || owner.Generation < 1 || owner.ID != "" || !time.Now().Before(exp) {
		t.Fatal("enabled tenure", err)
	}
	p := protectedLaunchProof{Resume: true, Holder: owner.Holder, Generation: owner.Generation, Revision: a.Seed.SourceSHA, NodeID: a.Member.NodeID, Origin: a.Origin, Role: "api-backend", Until: time.Now().Add(time.Second), WireGuard: a.WireGuard}
	if p.Until.After(exp) {
		p.Until = exp
	}
	current := p
	pool := sql.OpenDB(protectedConnector{setup: func(context.Context) (protectedLaunchProof, error) { return current, nil }, pool: db, writer: expansionWriter{origin: a.Origin}})
	defer pool.Close()
	var mode string
	read := func() error {
		return pool.QueryRowContext(ctx, "SELECT current_setting('transaction_read_only')").Scan(&mode)
	}
	if err := read(); err != nil || mode != "on" {
		t.Fatal("read-only restart", mode, err)
	}
	if _, err = pool.ExecContext(ctx, "UPDATE engine.cluster_state SET status=status WHERE id=1"); err == nil {
		t.Fatal("restart admitted ordinary mutation")
	}
	for _, mutate := range []func(*protectedLaunchProof){
		func(x *protectedLaunchProof) { x.Generation++ }, func(x *protectedLaunchProof) { x.Holder = "foreign" }, func(x *protectedLaunchProof) { x.NodeID = newClusterUUID() },
		func(x *protectedLaunchProof) { x.Revision = testPrivateSource().SHA }, func(x *protectedLaunchProof) { x.Until = time.Now() },
		func(x *protectedLaunchProof) {
			x.Maintenance = &maintenanceProof{Operation: newClusterUUID(), Attempt: 1}
		},
	} {
		current = p
		mutate(&current)
		if read() == nil {
			t.Fatal("accepted stale or unrelated restart authority")
		}
	}
	current = p
	if err := read(); err != nil {
		t.Fatal("could not reobserve after rejection", err)
	}
}

func TestProtectedResumeSurface(t *testing.T) {
	_, p := testLaunchObservation(t)
	p.Resume = true
	gate := &authLoginTestGate{state: map[string]any{"phase": bootstrapPhaseAegisUnlockRequired, "configured": true, "locked": true}}
	auth := newAuthLoginTestService(&authLoginTestStore{}, gate, &authLoginTestAegis{})
	serve := resumeGateway(auth, nil, func(c context.Context) (protectedLaunchProof, error) { return p, c.Err() })
	for route, status := range map[string]int{
		"GET /api/bootstrap/state": 200, "POST /api/bootstrap/aegis/unlock": 400,
		"GET /api/bootstrap/state?x=1": 503, "POST /api/bootstrap/aegis/unlock?x=1": 503,
		"GET /startup": 200, "GET /health": 200, "POST /api/agent/heartbeat": 401, "POST /api/bootstrap/admin/setup": 503, "POST /api/bootstrap/aegis/setup": 503, "POST /api/agent/heartbeat?x=1": 503, "GET /api/cluster": 503,
	} {
		var method, path string
		for i, c := range route {
			if c == ' ' {
				method, path = route[:i], route[i+1:]
				break
			}
		}
		rec := httptest.NewRecorder()
		serve.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		if rec.Code != status {
			t.Errorf("%s returned %d", route, rec.Code)
		}
	}
	p.Until = time.Now()
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/ready", nil),
		httptest.NewRequest(http.MethodGet, "/api/bootstrap/state", nil),
		httptest.NewRequest(http.MethodPost, "/api/bootstrap/aegis/unlock", nil),
	} {
		rec := httptest.NewRecorder()
		serve.ServeHTTP(rec, req)
		if rec.Code != 503 {
			t.Fatalf("stale authority served %s", req.URL.Path)
		}
	}
}

func TestProtectedColdTenure(t *testing.T) {
	_, p := testLaunchObservation(t)
	p.Resume = true
	last := p
	observe, done := setupObserver(p, func(context.Context, string) (protectedLaunchProof, error) { return last, nil })
	ctx := context.Background()
	if _, err := observe(ctx); err != nil {
		t.Fatal(err)
	}
	p.Until = time.Now()
	observe, done = setupObserver(p, func(context.Context, string) (protectedLaunchProof, error) { return last, nil })
	last.DeploymentUID = newClusterUUID()
	if _, err := observe(ctx); err == nil {
		t.Fatal("foreign Deployment")
	}
	select {
	case <-done:
		t.Fatal("released on foreign observation")
	default:
	}
	last = p
	last.Resume = false
	last.Until = time.Now().Add(time.Second)
	if _, err := observe(ctx); err == nil {
		t.Fatal("ordinary launch retained restricted mux")
	}
	select {
	case <-done:
	default:
		t.Fatal("missed handoff")
	}
}

func TestProtectedColdVoterObservationScope(t *testing.T) {
	now := time.Now()
	o := operationOwner{ID: newClusterUUID(), Holder: "first", Attempt: 1, Generation: 2}
	v := coldVoter{o, newClusterUUID(), now.Add(clusterControllerLeaseTTL)}
	renewed := v.until.Add(time.Minute)
	if !v.applies(o, renewed, now) || v.applies(o, renewed, v.until) || v.applies(o, time.Time{}, now) {
		t.Fatal("lease renewal changed the lifetime of native evidence")
	}
	for _, change := range []func(*operationOwner){
		func(p *operationOwner) { p.ID = newClusterUUID() },
		func(p *operationOwner) { p.Holder = "second" },
		func(p *operationOwner) { p.Attempt++ },
		func(p *operationOwner) { p.Generation++ },
	} {
		other := o
		change(&other)
		if v.applies(other, renewed, now) {
			t.Fatal("native observation crossed an ownership boundary")
		}
	}
}
