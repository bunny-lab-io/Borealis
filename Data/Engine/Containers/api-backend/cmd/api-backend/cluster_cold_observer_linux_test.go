//go:build borealis_c2

package main

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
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
	t.Run("paired passive restart", func(t *testing.T) { exercisePairedPassiveRestart(t, db, a, owner) })
	t.Run("current primary and latest tenure", func(t *testing.T) {
		call, end := context.WithTimeout(ctx, clusterControllerLeaseAcquireTimeout)
		defer end()
		tx, err := db.BeginTx(call, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		// Execute the installed SQL read. Missing independent voter
		// evidence must still hold the controller before it can serve.
		requested := false
		k := &kubernetesAPIClient{baseURL: "https://kube.test", httpClient: &http.Client{Transport: bootstrapRoundTripper(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodGet || req.URL.Path != maintenanceAPIOwnerPrefix+"deployments/"+nodeWorkloadDeploymentName(initialControllerRole, a.Member.Name) {
				t.Fatal("unexpected control request")
			}
			requested = true
			return nil, errBootstrapPassive
		})}}
		host := coldRuntime{a: a, db: db, k: k, revision: a.Seed.SourceSHA, holder: owner.Holder, controller: initialControllerPlan{member: a.Member, deploymentUID: a.Deployment, podUID: newClusterUUID()}}
		if _, _, err := host.observe(call, false); err == nil || !requested || host.sampled.Load() != nil {
			t.Fatalf("current membership boundary reached=%t err=%v", requested, err)
		}
		seen := coldPrimary{expansionGate: expansionGate{owner: owner, until: exp}}
		if err := tx.QueryRowContext(call, `WITH wal AS MATERIALIZED (SELECT pg_catalog.pg_current_wal_flush_lsn() AS point)
 SELECT host(inet_server_addr()),left(pg_catalog.pg_walfile_name(point),8),point::text FROM wal`).
			Scan(&seen.addresses[0], &seen.primary.history, &seen.flush); err != nil {
			t.Fatal(err)
		}
		timeline, err := strconv.ParseUint(seen.primary.history, 16, 32)
		if err != nil || timeline != 1 {
			t.Fatal("fresh database timeline", timeline, err)
		}
		seen.primary.timeline = timeline
		check := func(p coldPrimary, allow bool) {
			t.Helper()
			host.sampled.Store(&p)
			g, err := host.locked(call, tx)
			if (err == nil) != allow || allow && (!g.settled || g.owner != owner || g.current != nil) {
				t.Fatalf("control sample accepted=%t, expected %t, err=%v", err == nil, allow, err)
			}
		}
		check(seen, true)
		for _, mutate := range []func(*coldPrimary){
			func(v *coldPrimary) { v.owner.Generation++ },
			func(v *coldPrimary) { v.addresses[0] = "192.0.2.1" },
			func(v *coldPrimary) { v.primary.history = "00000000" },
			func(v *coldPrimary) { v.primary.timeline = 0 },
			func(v *coldPrimary) { v.primary.timeline++ },
			func(v *coldPrimary) { v.primary.timeline = 2; v.primary.history = "00000001@0/10,00000002" },
			func(v *coldPrimary) {
				v.primary.timeline = 2
				v.primary.history = "00000001@7FFFFFFF/FFFFFFFF,00000002"
			},
			func(v *coldPrimary) { v.flush = "0/0" },
			func(v *coldPrimary) { v.flush = "7FFFFFFF/FFFFFFFF" },
		} {
			other := seen
			mutate(&other)
			check(other, false)
		}
		check(seen, true)
		if _, err := tx.ExecContext(call, `INSERT INTO engine.cluster_operation_events(cluster_id,event_type,state,message,details_json,created_at)
 SELECT cluster_id,event_type,'failed','rejected newer tenure',details_json,created_at FROM engine.cluster_operation_events WHERE id=$1`, owner.Generation); err != nil {
			t.Fatal(err)
		}
		if _, _, err := readTenure(call, tx, a.Origin); err != sql.ErrNoRows {
			t.Fatalf("used a disputed or earlier tenure: %v", err)
		}
	})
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

// Deliver a real cancellation at the first check after publication.
// Checking context between adoption and handoff used to strand the grant.
type cancelAfterAdoption struct {
	context.Context
	cancel  context.CancelFunc
	runtime *expansionRuntime
}

func (c cancelAfterAdoption) Err() error {
	if c.runtime.latest.Load() != nil {
		c.cancel()
	}
	return c.Context.Err()
}

func TestProtectedColdTenure(t *testing.T) {
	source, p := testLaunchObservation(t)
	p.Resume = true
	last := p
	writer := &expansionWriter{origin: p.Origin, runtime: new(expansionRuntime)}
	var interrupt context.CancelFunc
	read := func(ctx context.Context, role string) (protectedObservation, error) {
		o := protectedObservation{Launch: last, Request: protectedObservationRequest{Role: role, Revision: p.Revision, Installation: p.Origin.Installation,
			Target: protectedLaunchTarget{"backend-1", p.PodUID, "borealis-node-01"}, Challenge: newClusterUUID(), Expires: last.Until.UnixMilli()}}
		if !last.Resume {
			o.bind(source.runtime.latest.Load())
		}
		if interrupt != nil {
			interrupt()
		}
		return o, nil
	}
	observe, _, done := setupObserver(p, writer, read)
	ctx := context.Background()
	if _, err := observe(ctx); err != nil {
		t.Fatal(err)
	}
	p.Until = time.Now()
	observe, _, done = setupObserver(p, writer, read)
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
	// Cancel the HTTP probe with a valid normal observation in flight.
	// The next independent report must still be able to publish its grant.
	probe, cancel := context.WithCancel(ctx)
	defer cancel()
	interrupt = cancel
	if _, err := observe(probe); err == nil || probe.Err() == nil || writer.runtime.latest.Load() != nil {
		t.Fatal("canceled sampler stranded the first grant")
	}
	select {
	case <-done:
		t.Fatal("released on canceled observation")
	default:
	}
	interrupt = nil
	retry, stop := context.WithCancel(ctx)
	defer stop()
	report := cancelAfterAdoption{retry, stop, writer.runtime}
	if _, err := observe(report); err == nil || report.Err() != context.Canceled {
		t.Fatal("ordinary launch retained restricted mux")
	}
	select {
	case <-done:
		if _, err := writer.currentRuntimeGrant(); err != nil {
			t.Fatal("handoff without usable fresh grant", err)
		}
	default:
		t.Fatal("missed handoff")
	}
}

func TestProtectedColdVoterObservationScope(t *testing.T) {
	now := time.Now()
	o := operationOwner{ID: newClusterUUID(), Holder: "first", Attempt: 1, Generation: 2}
	v := coldVoter{owner: o, boot: newClusterUUID(), until: now.Add(clusterControllerLeaseTTL)}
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

func TestProtectedColdVoterRejectsChangedBoot(t *testing.T) {
	o := operationOwner{Holder: "active", Generation: 3}
	exp := time.Now().Add(clusterControllerLeaseTTL)
	ns := sshStorageObject("v1", "Namespace", "", "kube-system")
	node := sshStorageObject("v1", "Node", "", "engine-1")
	node["status"] = map[string]any{"nodeInfo": map[string]any{"bootID": newClusterUUID()}}
	host := coldRuntime{a: initialAuthority{Namespace: nestedMap(ns, "metadata")["uid"].(string)}}
	host.voter.Store(&coldVoter{owner: o, boot: newClusterUUID(), until: exp})
	get := func(path string) (map[string]any, error) {
		switch path {
		case "/api/v1/namespaces/kube-system":
			return ns, nil
		case "/api/v1/nodes?limit=4":
			return map[string]any{"kind": "NodeList", "apiVersion": "v1", "metadata": map[string]any{}, "items": []any{node}}, nil
		default:
			t.Fatal("read storage after boot drift")
			return nil, errExpansionHeld
		}
	}
	if _, err := host.singleton(context.Background(), get, &topologyEvidence{CurrentOwner: o, LeaseUntil: exp}); err == nil || host.voter.Load() != nil {
		t.Fatal("cached voter survived a changed boot")
	}
}

func TestProtectedStagedVoterTarget(t *testing.T) {
	node := newClusterUUID()
	op := clusterControllerOperation{ID: newClusterUUID(), Kind: "engine_update", State: "running"}
	for _, step := range []string{"redeploy_revision", "inspect_candidate_health", "minimum_candidate_soak", "promote_candidate"} {
		op.CurrentStep = "node:" + node + ":" + step
		if !stagedVoterTarget(op, node) || stagedVoterTarget(op, newClusterUUID()) {
			t.Fatal(step)
		}
	}
	for _, change := range []func(*clusterControllerOperation){
		func(o *clusterControllerOperation) { o.CurrentStep = "node:" + node + ":inspect_health" },
		func(o *clusterControllerOperation) { o.CurrentStep = "verify_cluster" },
		func(o *clusterControllerOperation) { o.ID = "" },
		func(o *clusterControllerOperation) { o.State = "queued" },
		func(o *clusterControllerOperation) { o.Kind = "admission" },
	} {
		bad := op
		change(&bad)
		if stagedVoterTarget(bad, node) {
			t.Fatal("accepted outside managed candidate window")
		}
	}
}

func TestProtectedLeaseObservationCannotServe(t *testing.T) {
	now := time.Now()
	e := topologyFixture(1, now)
	f := trialOrigin(expansionProof{uid: trialDB, system: e.Database.SystemID})
	f.Installation = e.Seed.ClusterID
	e.Handoff.DatabaseUID, e.Database.ClusterUID = f.Database, f.Database
	e.Handoff.ProjectionUID, e.ProjectionUID = f.Projection, f.Projection
	e.Database.Timeline = 1
	e.WorkloadsReady, e.EdgeReady, e.KeysVerified, e.Unlocked = false, false, false, false
	primary := expansionMember{e.Database.PrimaryNodeID, "borealis-postgres-1", "10.42.0.11"}
	var scopes []bool
	host := protectedFirstBootHost{custody: initialCustody{Intent: initialIntent{Seed: e.Seed}, Clock: func() time.Time { return now }},
		runtime: func(ctx context.Context, leaseOnly bool) (topologyEvidence, []expansionMember, error) {
			scopes = append(scopes, leaseOnly)
			if !leaseOnly {
				return topologyEvidence{}, nil, errBootstrapPassive
			}
			return e, []expansionMember{primary}, nil
		}}
	w := expansionWriter{origin: f, runtime: new(expansionRuntime)}
	s := &initialControllerStartup{holder: e.CurrentOwner.Holder}
	host.bindRuntime(s, &w)
	ctx := context.Background()
	if _, ok := s.acquire(ctx); !ok {
		t.Fatal("lease unnecessarily depends on setup workloads")
	}
	if v := projectTopology(e, now); v.ApplicationReady || v.Eligible || v.RuntimeCandidate || v.CanResume {
		t.Fatal("partial proof usable for work")
	}
	if _, err := s.resume(ctx); err == nil || s.refreshGrant(ctx) == nil || s.current(ctx) {
		t.Fatal("insufficient runtime proof accepted")
	}
	if len(scopes) != 3 || !scopes[0] || scopes[1] || scopes[2] {
		t.Fatal("incorrect observation scopes", scopes)
	}
	e.Quorum = false
	if _, ok := s.acquire(ctx); ok {
		t.Fatal("lease without quorum")
	}
}

func TestUpdateSourceKeyObservationWhileUnready(t *testing.T) {
	exercisePlacementObjects(t, []string{"all"}, func(t *testing.T, _ string, p initialControllerPlan, _ initialRead, objects map[string]map[string]any, launch map[string]protectedLaunchTarget) {
		const role = "api-backend"
		target := launch[role]
		q := testSQLInspection()
		a := initialAuthority{initialIntent: q.Intent, Member: p.member, Images: p.images, WireGuard: initialWireGuardBinding{Read: observationPresent, UID: newClusterUUID(), PublicDigest: q.Intent.ManifestDigest}}
		b := coldRuntime{a: a, controller: p, revision: a.Seed.SourceSHA, api: &coldAPIStatus{node: p.member.Name}}
		get := func(path string) (map[string]any, error) {
			key, _, _ := strings.Cut(path, "?")
			v := objects[key]
			if key == maintenanceAPIOwnerPrefix+"deployments" || key == "/api/v1/namespaces/borealis/pods" {
				// Match the controller's labelSelector for permanent non-controller roles.
				items := []any{}
				for _, i := range anySlice(v["items"]) {
					if nestedMap(nestedMap(i.(map[string]any), "metadata"), "labels")["app.kubernetes.io/name"] != initialControllerRole {
						items = append(items, i)
					}
				}
				v = copyMap(v)
				v["items"] = items
			}
			result, _, err := clusterSSHStorageObject([]byte(expansionWire(v)))
			return result, err
		}
		var pod map[string]any
		for _, item := range anySlice(objects["/api/v1/namespaces/borealis/pods"]["items"]) {
			v := item.(map[string]any)
			if nestedMap(v, "metadata")["uid"] == target.PodUID {
				pod = v
			}
		}
		status := clusterSSHStorageMap(pod, "status")
		running := anySlice(status["containerStatuses"])[0].(map[string]any)
		running["ready"] = false
		status["conditions"] = []any{map[string]any{"type": "Ready", "status": "False"}}
		report := protectedObservationRequest{Role: role, Target: target, KeyReported: true, Wire: a.WireGuard, Installation: a.Seed.ClusterID, Revision: b.revision, Expires: time.Now().Add(4 * time.Second).UnixMilli()}
		check := func(step string, want bool) {
			t.Helper()
			b.api = &coldAPIStatus{node: p.member.Name}
			b.api.record(report, cleanText(status["podIP"]))
			e := topologyEvidence{ServingRelease: a.Release, ServingSHA: b.revision}
			e.State.BaselineSHA, e.State.BaselineRelease, e.State.ActiveSize = b.revision, a.Release, 1
			e.Operation = clusterControllerOperation{ID: newClusterUUID(), Kind: "engine_update", State: "running", CurrentStep: step, Attempt: 1}
			if err := b.workloads(context.Background(), get, &e, nil); err == nil || e.WorkloadsReady || e.EdgeReady || e.KeysVerified != want || e.Unlocked != want {
				t.Fatalf("step=%s keys=%t ready=%t err=%v", step, e.KeysVerified, e.WorkloadsReady, err)
			}
		}
		check("pre_change_snapshot", true)
		check("verify_cluster", false)
		report.Target.PodUID = newClusterUUID()
		check("pre_change_snapshot", false)
		report.Target = target
		running["state"] = map[string]any{"waiting": map[string]any{}}
		check("pre_change_snapshot", false)
	})
}
