package main

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

type childOwnership struct{ initialBoundary }

func (childOwnership) controllerOwnership(context.Context, string) (bool, bool, bool, error) {
	return true, true, true, nil
}
func testLaunchObservation(t *testing.T) (*expansionWriter, protectedLaunchProof) {
	s := newExpansionTrial()
	s.now = time.Now().UTC()
	s.origin.Epoch = 1
	s.g.until = s.now.Add(30 * time.Second)
	clusterSSHStorageMap(clusterSSHStorageMap(s.cr, "metadata"), "annotations")[expansionClosureKey] = expansionWire(s.origin)
	w := &expansionWriter{origin: s.origin, runtime: new(expansionRuntime)}
	sample, ok := runtimeFixtureFor(s, 1, 1).sample(*w)
	if !ok {
		t.Fatal("could not observe test primary")
	}
	sample.continuity = "incarnation"
	w.runtime.latest.Store(&sample)
	return w, protectedLaunchProof{Role: "api-backend", Holder: sample.grant.owner.Holder, Generation: sample.grant.owner.Generation, Revision: strings.Repeat("b", 40), Until: sample.until,
		PodUID: "99999999-9999-4999-8999-999999999999", DeploymentUID: "66666666-6666-4666-8666-666666666666",
		ControllerUID: "77777777-7777-4777-8777-777777777777", NodeID: "99999999-9999-4999-8999-999999999998", Origin: s.origin, WireGuard: initialWireGuardFixture()}
}

const observationChildKey = "BOREALIS_BROKER_TEST_CHILD"

func TestProtectedObservationProcess(t *testing.T) {
	src, p := testLaunchObservation(t)
	t.Setenv("BOREALIS_OPERATOR_SECRET", strings.Repeat("isolated", 8))
	if mode := os.Getenv(observationChildKey); mode == "normal" || mode == "vip" || mode == "maintenance" || mode == "resume" {
		p.Resume = mode == "resume"
		if mode == "vip" {
			sample := src.runtime.latest.Load()
			sample.pairReady, sample.access = true, "10.251.0.5"
		}
		if mode == "maintenance" {
			p.Maintenance = &maintenanceProof{Operation: "aaaaaaaa-aaaa-4aaa-baaa-aaaaaaaaaaaa", Attempt: 2,
				Predecessor: "dev-" + strings.Repeat("a", 64), SourceSHA: strings.Repeat("a", 40),
				Target: "dev-" + strings.Repeat("b", 64), Backup: "sha256:" + strings.Repeat("c", 64)}
		}
		startup := &initialControllerStartup{holder: p.Holder, boundary: childOwnership{}, deploymentUID: p.ControllerUID,
			launch: func(ctx context.Context, c *clusterController, role string, target protectedLaunchTarget) (protectedLaunchProof, error) {
				return p, nil
			}}
		controller := clusterController{startup: startup, holder: p.Holder, runner: &kubernetesClusterStepRunner{protected: src}}
		s := httptest.NewServer(controller.healthServer().Handler)
		defer s.Close()
		fmt.Println(s.URL)
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c, closeChild := startObservationChild(t, ctx, p, "normal")
	defer closeChild()
	o, err := c.protectedObservation(ctx, p.Role)
	if err != nil {
		t.Fatal("authenticated private process read", err)
	}
	dst := &expansionWriter{runtime: new(expansionRuntime), origin: p.Origin}
	if err = o.adopt(dst, nil, time.Now()); err != nil {
		t.Fatalf("adopt %v valid=%t size=%d", err, o.Request.valid(o.Launch, time.Now()), o.Size)
	}
	g, err := dst.currentRuntimeGrant()
	if err != nil || g.fence != p.Origin || g.owner.Holder != p.Holder {
		t.Fatal("wrong observation")
	}
	before := dst.runtime.latest.Load()
	if before.access != "Direct" || before.pairReady {
		t.Fatal("lost singleton access mode in authenticated observation")
	}
	dst.runtime.revoke()
	if o.adopt(dst, before, time.Now()) == nil {
		t.Fatal("delayed response crossed revoke")
	}
	if _, err = c.protectedObservation(ctx, "job-scheduler"); err == nil {
		t.Fatal("role substitution")
	}
	t.Setenv("BOREALIS_ENGINE_POD_UID", p.ControllerUID)
	if _, err = c.protectedObservation(ctx, p.Role); err == nil {
		t.Fatal("identity substitution")
	}
	t.Setenv("BOREALIS_ENGINE_POD_UID", p.PodUID)
	// Authenticated ciphertext from a different request must be useless.
	wire, err := sealInternalObservation(c.responseCipher, protectedControllerPath, o)
	if err != nil {
		t.Fatal(err)
	}
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(wire) }))
	defer fake.Close()
	c.peers = func(context.Context) ([]string, error) { return []string{fake.URL}, nil }
	if _, err = c.protectedObservation(ctx, p.Role); err == nil {
		t.Fatal("stale challenge accepted")
	}
	var other protectedObservation
	if openClusterSSHSourceBroker(c.responseCipher, wire, &other) == nil {
		t.Fatal("wrong purpose")
	}
}

func TestProtectedPairAccessObservation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	t.Setenv("BOREALIS_OPERATOR_SECRET", strings.Repeat("isolated", 8))
	_, p := testLaunchObservation(t)
	c, stop := startObservationChild(t, ctx, p, "vip")
	defer stop()
	o, err := c.protectedObservation(ctx, p.Role)
	if err != nil {
		t.Fatal(err)
	}
	if o.Access != "10.251.0.5" || !o.PairReady {
		t.Fatal("broker lost the verified singleton VIP")
	}
	dst := &expansionWriter{runtime: new(expansionRuntime), origin: p.Origin}
	// Hold every other field constant, including the continuity string.
	// Only an unchanged VIP may carry an outstanding reservation forward.
	for _, access := range []string{o.Access, o.Access, "10.251.0.6", "", "Direct", "192.0.2.7"} {
		next, before, now := o, dst.runtime.latest.Load(), time.Now()
		next.Access = access
		if err := next.adopt(dst, before, now); err != nil {
			t.Fatal(err)
		}
		s := dst.runtime.latest.Load()
		if s.access != access || s.pairReady != (access == o.Access || access == "10.251.0.6") {
			t.Fatal("unexpected pair capability", access)
		}
		if before != nil && s.grant.coversGrant(before.grant, now) != (before.access == access) {
			t.Fatal("incorrect grant continuity across access change", before.access, access)
		}
	}
}

func startObservationChild(t *testing.T, ctx context.Context, p protectedLaunchProof, mode string) (*clusterSSHSourceBrokerClient, func()) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(ctx, exe, "-test.run=^TestProtectedObservationProcess$")
	child.Env = []string{observationChildKey + "=" + mode, "GORACE=atexit_sleep_ms=0"}
	out, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	in, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	child.Stderr = os.Stderr
	if err = child.Start(); err != nil {
		t.Fatal(err)
	}
	closeChild := func() {
		_ = in.Close()
		_, _ = io.Copy(io.Discard, out)
		if err := child.Wait(); err != nil {
			t.Error(err)
		}
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "http://127.0.0.1:") {
		t.Fatal(line, err)
	}
	t.Setenv("BOREALIS_ENGINE_POD_UID", p.PodUID)
	t.Setenv("BOREALIS_ENGINE_POD_NAME", "backend-1")
	t.Setenv("BOREALIS_ENGINE_NODE_NAME", "borealis-node-01")
	t.Setenv("BOREALIS_INSTALLATION_ID", p.Origin.Installation)
	t.Setenv("BOREALIS_ENGINE_SOURCE_SHA", p.Revision)
	c, err := newClusterSSHSourceBrokerClientFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	c.peers = func(context.Context) ([]string, error) { return []string{strings.TrimSpace(line)}, nil }
	return c, closeChild
}

// Use the ordinary handler after unlock, a new authenticated broker process
// and the barrier fixture's real PostgreSQL pool. Kubernetes placement is
// supplied by the child. A passive response cannot reach the ordinary mux.
func testResumedProbe(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Setenv("BOREALIS_OPERATOR_SECRET", strings.Repeat("isolated", 8))
	w, p := testLaunchObservation(t)
	pool := sql.OpenDB(protectedConnector{pool: db, writer: *w})
	defer pool.Close()
	a := new(goAegisService)
	a.setActiveKey(make([]byte, aegisKeyLength))
	defer a.clearActiveKey()
	auth := &authService{store: &postgresOperatorStore{db: pool}, aegis: a}
	cfg := gatewayConfig{protected: w, initialWireGuard: p.WireGuard}
	defer observeAPIKey(cfg, a)()
	guard := runtimeAdmission(cfg, auth, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("passive path entered ordinary mux") }))
	check := func(method, path string, status int) {
		t.Helper()
		rw := httptest.NewRecorder()
		guard.ServeHTTP(rw, httptest.NewRequest(method, path, nil))
		if rw.Code != status {
			t.Fatalf("%s %s: expected %d, got %d", method, path, status, rw.Code)
		}
		if status == 200 && (!strings.Contains(rw.Body.String(), `"admitted":false`) || strings.Contains(rw.Body.String(), `"phase":"ready"`)) {
			t.Fatal("ordinary readiness without grant")
		}
	}
	w.runtime.revoke()
	for range 2 {
		check("GET", "/ready", 503)
	}
	c, closeChild := startObservationChild(t, ctx, p, "resume")
	o, err := c.protectedObservation(ctx, p.Role)
	closeChild()
	if err != nil || !o.Launch.Resume || !p.sameProcess(o.Launch) || o.Request.Wire != p.WireGuard {
		t.Fatal("missing authenticated resume proof", err)
	}
	previous := w.runtime.latest.Load()
	w.followReply(ctx, p, previous, o, nil)
	check("GET", "/ready", 200)
	check("GET", "/api/bootstrap/state", 503)
	check("GET", "/ready?scope=other", 503)
	check("GET", "/r%65ady", 503)
	check("POST", "/ready", 503)
	if _, err := pool.ExecContext(ctx, "SELECT 1"); !errors.Is(err, errExpansionHeld) {
		t.Fatal("unrestricted SQL", err)
	}
	if _, err := w.observedGrant(true); err == nil {
		t.Fatal("passive grant")
	}
	// A probe has no fallback when withdrawn, locked, draining or foreign.
	func() {
		old := apiDraining.Swap(true)
		defer apiDraining.Store(old)
		check("GET", "/ready", 503)
	}()
	a.clearActiveKey()
	check("GET", "/ready", 503)
	a.setActiveKey(make([]byte, aegisKeyLength))
	for _, damage := range []func(*protectedObservation){
		func(x *protectedObservation) { x.Request.KeyReported = false },
		func(x *protectedObservation) { x.Request.Wire = initialWireGuardBinding{} },
		func(x *protectedObservation) { x.Launch.DeploymentUID = x.Launch.NodeID },
		func(x *protectedObservation) { x.Launch.Until = time.Now() },
		func(x *protectedObservation) { x.Launch.Maintenance = &maintenanceProof{} },
		func(x *protectedObservation) { x.Launch.Generation = 0 },
	} {
		other := o
		damage(&other)
		w.followReply(ctx, p, w.runtime.latest.Load(), other, nil)
		check("GET", "/ready", 503)
	}
	c, closeChild = startObservationChild(t, ctx, p, "resume")
	o, err = c.protectedObservation(ctx, p.Role)
	closeChild()
	w.followReply(ctx, p, w.runtime.latest.Load(), o, err)
	check("GET", "/ready", 200)
	if err := pool.Close(); err != nil {
		t.Fatal(err)
	}
	check("GET", "/ready", 503)
	w.followReply(ctx, p, w.runtime.latest.Load(), o, context.Canceled)
	if w.runtime.passive.Load() != nil {
		t.Fatal("failed observation retained")
	}
	c, closeChild = startObservationChild(t, ctx, p, "normal")
	o, err = c.protectedObservation(ctx, p.Role)
	closeChild()
	w.followReply(ctx, p, w.runtime.latest.Load(), o, err)
	if _, err := w.currentRuntimeGrant(); err != nil || w.runtime.passive.Load() != nil {
		t.Fatal("fresh serving proof required", err)
	}
}
