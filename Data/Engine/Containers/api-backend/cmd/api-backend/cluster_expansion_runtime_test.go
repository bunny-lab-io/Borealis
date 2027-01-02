package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"
)

// Drop only the successful commit acknowledgement, never synthesize a SQL
// success. An independent ordinary connection must find the committed effect.
type expansionDropConnection struct{ driver.Connector }
type expansionDropSession struct{ driver.Conn }
type expansionDropCommit struct{ driver.Tx }

func (d expansionDropConnection) Connect(ctx context.Context) (driver.Conn, error) {
	c, err := d.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return expansionDropSession{c}, nil
}
func (c expansionDropSession) BeginTx(ctx context.Context, options driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, options)
	if err != nil {
		return nil, err
	}
	return expansionDropCommit{tx}, nil
}
func (t expansionDropCommit) Commit() error {
	if err := t.Tx.Commit(); err != nil {
		return err
	}
	return lostReply
}
func dropExpansionCommitResponse(t *testing.T) *sql.DB {
	c, err := pq.NewConnector(os.Getenv("BOREALIS_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(expansionDropConnection{c})
	t.Cleanup(func() { db.Close() })
	return db
}

type runtimeFixture struct {
	e       topologyEvidence
	o       expansionObservation
	m       []expansionMember
	sql     expansionSQL
	senders []expansionSender
}

func runtimeFixtureFor(s *expansionTrial, size, ready int) runtimeFixture {
	now, expires := s.now, s.g.until.Unix()
	e := topologyFixture(size, now)
	e.Seed.ClusterID, e.Seed.OperationID = s.origin.Installation, s.origin.Operation
	e.State.ClusterID, e.Handoff.Seed = e.Seed.ClusterID, e.Seed
	e.ProjectionUID, e.Handoff.ProjectionUID = s.origin.Projection, s.origin.Projection
	e.Database.ClusterUID, e.Handoff.DatabaseUID = s.origin.Database, s.origin.Database
	e.Database.SystemID, e.DatabaseSystemID = s.origin.System, s.origin.System
	e.CurrentOwner = operationOwner{Holder: s.g.owner.Holder, Generation: s.g.owner.Generation}
	e.ExpectedOwner = e.CurrentOwner
	e.LeaseUntil = time.Unix(expires, 0)
	e.Database.ReadyNodes = e.Database.ReadyNodes[:ready]
	g := s.g
	g.owner, g.current, g.until = e.CurrentOwner, nil, e.LeaseUntil
	g.primary = expansionPrimary{"borealis-postgres-1", "pv-1", "test history", s.p.system, s.p.timeline}
	e.Database.Timeline = g.primary.timeline
	g.replicas = [3]expansionReplica{}
	s.db["status"] = map[string]any{"currentPrimary": g.primary.member, "targetPrimary": g.primary.member, "readyInstances": ready}
	s.cr["spec"] = map[string]any{"activeSize": size, "desiredSize": size, "baselineSHA": e.ServingSHA, "baselineRelease": e.ServingRelease}
	spec := clusterSSHStorageMap(s.cr, "spec")
	if size == 1 {
		spec["accessMode"] = "Direct"
	} else {
		spec["clusterVIP"] = e.State.EdgeVIP
	}

	row := expansionSQL{updated: now.Unix(), expires: expires, now: now, active: int64(size), desired: int64(size),
		idle: true, receipt: expansionAnnotation(s.cr, expansionClosureKey), address: "10.22.0.1"}
	var members []expansionMember
	var senders []expansionSender
	for i := range size {
		pod := fmt.Sprintf("borealis-postgres-%d", i+1)
		member := expansionMember{e.Enrolled[i].NodeID, pod, fmt.Sprintf("10.22.0.%d", i+1)}
		members = append(members, member)
		r := expansionReplica{member: pod, storage: fmt.Sprintf("pv-%d", i+1)}
		if i < ready {
			r.acknowledged, r.system, r.timeline, r.replay, r.history, r.fencedOldPrimary = s.p.marker, s.p.system, s.p.timeline, s.p.flush, g.primary.history, true
			if i > 0 {
				point := sql.NullString{String: fmt.Sprintf("%X/%X", s.p.flush>>32, uint32(s.p.flush)), Valid: true}
				senders = append(senders, expansionSender{pod, member.address, "streaming", "quorum", point, point, point, point})
			}
		}
		g.replicas[i] = r
	}
	if size == 3 {
		row.admission = s.p.operation.ID
		g.canary = g.lineup()
		s.published["status"] = map[string]any{"primary": g.primary.member, "method": "any", "standbyNumber": 1, "standbyNames": []any{members[1].member, members[2].member}}
		row.policy = `ANY 1 ("borealis-postgres-2","borealis-postgres-3")`
		var unavailable string
		if ready == 2 {
			unavailable = members[2].member
			clusterSSHStorageMap(s.published, "status")["standbyNames"] = []any{members[1].member}
			row.policy = `ANY 1 ("borealis-postgres-2")`
		}
		base, _ := s.origin.cycle(row.admission, g.sql)
		g.canaryFence = base.transition(row.admission, true)
		for i := range members {
			g.addresses[i] = members[i].address
		}
		e.renewal = &renewalCanary{drain: g.sql, until: e.LeaseUntil,
			earlier: renewalHorizon{e.ObservedAt.Add(-time.Second), e.LeaseUntil, s.p.flush},
			renewalProof: renewalProof{
				unavailable: unavailable, owner: g.owner, fence: g.canaryFence, lineup: g.canary,
				policy: row.policy, addresses: g.addresses, stamp: expansionAnnotation(s.db, expansionReceiptKey)}}
	}
	return runtimeFixture{e, expansionObservation{g, s.cr, s.db, s.published}, members, row, senders}
}

func (f runtimeFixture) sample(w expansionWriter) (expansionSample, bool) {
	return w.runtimeSample(f.e, f.m, f.o, f.sql, f.senders)
}

func exerciseSingleRuntime(t *testing.T, ctx context.Context, db *sql.DB, w expansionWriter, s *expansionTrial) {
	t.Run("controller_reacquisition_probe", func(t *testing.T) { testResumedProbe(t, ctx, db) })
	t.Helper()
	initial := newExpansionTrial()
	initial.g, initial.origin, initial.p, initial.now = s.g, s.origin, s.p, s.now
	initial.g.protected = false
	clusterSSHStorageMap(clusterSSHStorageMap(initial.cr, "metadata"), "annotations")[expansionClosureKey] = expansionWire(s.origin)
	// Give the existing lease a real tenure event and a normal 20-second
	// duration. Backdate the first sample so renewal needs no clock sleep.
	if err := db.QueryRowContext(ctx, `INSERT INTO engine.cluster_operation_events(cluster_id,event_type,state,message,details_json,created_at)
 VALUES ($1,'controller_tenure','succeeded','Isolated overlapping renewal.',
 jsonb_build_object('holder',$2::text,'database',$3::text,'projection',$4::text)::text,$5)
 RETURNING id`, initial.origin.Installation, initial.g.owner.Holder, initial.origin.Database, initial.origin.Projection, s.now.Unix()-3).Scan(&initial.g.owner.Generation); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE engine.cluster_application_leases SET updated_at=updated_at-2, expires_at=updated_at+18 WHERE name=$1`, clusterControllerLeaseName); err != nil {
		t.Fatal(err)
	}
	initial.g.until = time.Unix(s.now.Unix()+18, 0)
	f := runtimeFixtureFor(initial, 1, 1)
	if err := db.QueryRowContext(ctx, `SELECT host(inet_server_addr())`).Scan(&f.m[0].address); err != nil {
		t.Fatal(err)
	}
	observations := 0
	k := &kubernetesAPIClient{baseURL: "https://kube.test", httpClient: &http.Client{Transport: bootstrapRoundTripper(func(req *http.Request) (*http.Response, error) {
		objects := map[string]any{clusterSSHStoragePostgresPath: f.o.database, expansionProjection: f.o.cluster}
		if req.Method != http.MethodGet || objects[req.URL.Path] == nil {
			t.Fatal("unexpected controller effect", req.Method, req.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(expansionWire(objects[req.URL.Path])))}, nil
	})}}
	w, err := protectedExpansionWriter(k, s.origin, expansionProof{}, func(context.Context, *sql.Tx) (expansionGate, error) { observations++; return f.o.gate, nil })
	if err != nil {
		t.Fatal(err)
	}
	refresh := func() error {
		f.e.ObservedAt = time.Now()
		return w.refreshRuntime(ctx, db, f.e, f.m)
	}
	if err := refresh(); err != nil {
		t.Fatal("single runtime admission", err)
	}
	grant, err := w.currentRuntimeGrant()
	if err != nil {
		t.Fatal(err)
	}
	oldRequest := context.WithValue(ctx, protectedRequestGrantKey{}, grant)
	t.Run("process_bound_worker_observation", func(t *testing.T) { testBoundWorker(t, ctx, db, w, grant) })
	testProtectedRuntimePool(t, db, w, grant)
	if observations != 1 {
		t.Fatal("ordinary work repeated controller discovery", observations)
	}
	// An inconsistent access projection revokes the previous grant.
	spec := clusterSSHStorageMap(f.o.cluster, "spec")
	delete(spec, "accessMode")
	spec["clusterVIP"] = "10.0.0.9"
	if err := refresh(); !errors.Is(err, errExpansionHeld) {
		t.Fatal("conflicting projection", err)
	}
	if _, err := w.currentRuntimeGrant(); !errors.Is(err, errExpansionHeld) {
		t.Fatal("retained mismatched grant", err)
	}
	delete(spec, "clusterVIP")
	spec["accessMode"] = "Direct"
	if err := refresh(); err != nil {
		t.Fatal("restored projection", err)
	}
	if next, err := w.currentRuntimeGrant(); err != nil || next.scope == grant.scope {
		t.Fatal("grant continuity across projection disagreement", err)
	}
	f.o.gate.settled = false
	if refresh() == nil {
		t.Fatal("issued authority with prior effect unresolved")
	}
	f.o.gate.settled = true
	if err = refresh(); err != nil {
		t.Fatal(err)
	}
	f.o.gate.pending = &expansionMutation{}
	if refresh() == nil {
		t.Fatal("unresolved mutation permitted")
	}
	if _, err = w.currentRuntimeGrant(); !errors.Is(err, errExpansionHeld) {
		t.Fatal("retained grant")
	}
	f.o.gate.pending = nil
	if err = refresh(); err != nil {
		t.Fatal(err)
	}
	// The callback is clear, but an abandoned operation still has an
	// uncertain Kubernetes send. Neither a receipt for a different target
	// nor an earlier observation can release the grant.
	pending := expansionMutation{From: s.origin, Owner: s.p.operation, Action: "close quorum"}
	event := func(state string, m expansionMutation) {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err = insertClusterEvent(ctx, tx, m.Owner.ID, "", m.From.Installation, "expansion_mutation", state, "isolated",
			map[string]any{"intent": expansionWire(m)}, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	event("applied", pending)
	event("pending", pending)
	other := pending
	other.Action = "protect replicas"
	event("applied", other)
	if !errors.Is(refresh(), errExpansionHeld) {
		t.Fatal("unsettled expansion event admitted a writer")
	}
	if _, err = w.currentRuntimeGrant(); !errors.Is(err, errExpansionHeld) {
		t.Fatal("retained grant across unsettled expansion event")
	}
	event("invalidated", pending)
	if err = refresh(); err != nil {
		t.Fatal("could not resume after confirmed invalidation", err)
	}
	grant, err = w.currentRuntimeGrant()
	if err != nil {
		t.Fatal(err)
	}
	// A renewed lease under unchanged custody must not roll back a live
	// application transaction when the controller refreshes its observations.
	beforeRenewal := w.runtime.latest.Load()
	if err = db.QueryRowContext(ctx, `UPDATE engine.cluster_application_leases
 SET updated_at=t.stamp,expires_at=t.stamp+20
 FROM (SELECT floor(extract(epoch FROM clock_timestamp()))::bigint AS stamp) t
 WHERE name=$1 RETURNING to_timestamp(expires_at)`, clusterControllerLeaseName).Scan(&f.e.LeaseUntil); err != nil {
		t.Fatal(err)
	}
	f.o.gate.until = f.e.LeaseUntil
	if err = w.write(ctx, db, grant, func(call context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(call, "SELECT 1")
		return err
	}); err != nil {
		t.Fatal("continuous same-owner lease renewal before follower refresh", err)
	}
	if after := w.runtime.latest.Load(); after != beforeRenewal || after.grant != grant {
		t.Fatal("renewal replaced the follower sample or extended its grant")
	}
	// Keep the SQL holder unchanged. Each follower sees a different
	// contradiction inside its own isolated transaction.
	for name, query := range map[string]string{
		"missing tenure": `DELETE FROM engine.cluster_operation_events WHERE event_type='controller_tenure' AND cluster_id=$1`,
		"new tenure": `INSERT INTO engine.cluster_operation_events(cluster_id,event_type,state,message,details_json,created_at)
 SELECT cluster_id,event_type,state,message,details_json,created_at FROM engine.cluster_operation_events
 WHERE event_type='controller_tenure' AND cluster_id=$1 ORDER BY id DESC LIMIT 1`,
		"foreign database": `UPDATE engine.cluster_operation_events SET details_json=jsonb_set(details_json::jsonb,'{database}','"other"')::text
 WHERE event_type='controller_tenure' AND cluster_id=$1`,
	} {
		t.Run(name, func(t *testing.T) {
			tx, err := w.begin(ctx, db, false)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			result, err := tx.ExecContext(ctx, query, w.origin.Installation)
			if err != nil {
				t.Fatal(err)
			}
			if n, err := result.RowsAffected(); err != nil || n < 1 {
				t.Fatal("missing tenure fixture", n, err)
			}
			follower := w
			follower.runtime = new(expansionRuntime)
			follower.runtime.latest.Store(beforeRenewal)
			if err := follower.runtimeCheck(ctx, tx, grant); !errors.Is(err, errExpansionHeld) {
				t.Fatal("disputed tenure accepted", err)
			}
			if _, err := follower.currentRuntimeGrant(); !errors.Is(err, errExpansionHeld) {
				t.Fatal("disputed sample retained", err)
			}
		})
	}
	if err = refresh(); err != nil {
		t.Fatal(err)
	}
	for _, revoke := range []bool{false, true} {
		err = w.write(ctx, db, grant, func(call context.Context, tx *sql.Tx) error {
			if err := insertClusterEvent(call, tx, "", "", w.origin.Installation, "scope-probe", "observed", "isolated", nil, time.Now().Unix()); err != nil {
				return err
			}
			if revoke {
				w.runtime.revoke()
			}
			return refresh()
		})
		if (!revoke && err != nil) || (revoke && !errors.Is(err, errExpansionHeld)) {
			t.Fatal("controller refresh during transaction", revoke, err)
		}
	}
	var committed int
	if err = db.QueryRowContext(ctx, `SELECT count(*) FROM engine.cluster_operation_events WHERE cluster_id=$1 AND event_type='scope-probe'`,
		w.origin.Installation).Scan(&committed); err != nil || committed != 1 {
		t.Fatal("scope commits", committed, err)
	}
	renewed, err := w.currentRuntimeGrant()
	if err != nil || renewed.scope == grant.scope {
		t.Fatal("re-authorization retained a revoked scope", err)
	}
	grant = renewed
	pool := sql.OpenDB(protectedConnector{pool: db, writer: w})
	defer pool.Close()
	if _, e := pool.ExecContext(oldRequest, "SELECT 1"); !errors.Is(e, errExpansionHeld) {
		t.Fatal("stale request rebound to new grant", e)
	}
	// Prime the stronger snapshot before a lease transfer. A later row
	// lock must reject the old owner, even with an unchanged local sample.
	strict := sql.TxOptions{Isolation: sql.LevelRepeatableRead}
	stale, err := db.BeginTx(ctx, &strict)
	if err != nil {
		t.Fatal(err)
	}
	defer stale.Rollback()
	var locked bool
	if err = stale.QueryRowContext(ctx, expansionShared, w.origin.Installation).Scan(&locked); err != nil || !locked {
		t.Fatal("no controlled snapshot", err)
	}
	// The controller changes in SQL without any local cache notification.
	if _, err = db.ExecContext(ctx, "UPDATE engine.cluster_application_leases SET holder='successor' WHERE name=$1", clusterControllerLeaseName); err != nil {
		t.Fatal(err)
	}
	if err = w.runtimeCheckOptions(ctx, stale, grant, strict); !errors.Is(err, errExpansionHeld) {
		t.Fatal("stale snapshot retained authority", err)
	}
	if err = stale.Rollback(); err != nil {
		t.Fatal(err)
	}
	err = w.write(ctx, db, grant, func(context.Context, *sql.Tx) error { t.Fatal("former holder wrote"); return nil })
	if !errors.Is(err, errExpansionHeld) {
		t.Fatal(err)
	}
	if _, err = w.currentRuntimeGrant(); !errors.Is(err, errExpansionHeld) {
		t.Fatal("retained former holder after confirmed SQL lease transfer")
	}
	// Test both independently durable Worker signals in private uncommitted
	// fixtures. No active workload, deployment or real command is involved.
	for _, stmt := range []string{
		`INSERT INTO engine.job_scheduler_workers (worker_guid,container_name,status,started_at,last_seen_at,claimed_count,created_at,updated_at)
 VALUES($1,'probe','lost',1,1,1,1,1)`,
		`INSERT INTO engine.job_scheduler_worker_routes (worker_guid,site_id,container_name,route_name,route_path_prefix,route_file_path,upstream_scheme,upstream_host,status,metadata_json,created_at,updated_at)
 VALUES($1,1,'probe','probe','/private','/private','https','test.invalid','lost','{"worker_admission":{"version":1,"operations":{"uncertain":{}}}}',1,1)`,
	} {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err = tx.ExecContext(ctx, stmt, newClusterUUID()); err != nil {
			t.Fatal(err)
		}
		if err = settledExpansionEffects(ctx, tx, w.origin.Installation); !errors.Is(err, errExpansionHeld) {
			t.Fatal("unsettled worker", err)
		}
		if err = tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = db.ExecContext(ctx, "UPDATE engine.cluster_application_leases SET holder=$2 WHERE name=$1", clusterControllerLeaseName, s.g.owner.Holder); err != nil {
		t.Fatal(err)
	}
}

func TestExpansionRuntimeOverlappingRenewal(t *testing.T) {
	trial := newExpansionTrial()
	trial.g.until = trial.now.Add(clusterControllerLeaseTTL)
	fixture := runtimeFixtureFor(trial, 1, 1)
	s, ok := fixture.sample(expansionWriter{origin: trial.origin})
	if !ok {
		t.Fatal("missing singleton observation")
	}
	row := fixture.sql
	row.updated, row.expires = s.renewal+1, s.expiry+1
	row.now = row.now.Add(time.Second)
	if !s.overlapsRenewal(row) {
		t.Fatalf("continuous renewal rejected, first lease %d..%d", s.renewal, s.expiry)
	}
	for name, alter := range map[string]func(*expansionSample, *expansionSQL){
		"gap":             func(s *expansionSample, r *expansionSQL) { r.updated, r.expires = s.expiry, s.expiry+20 },
		"shortened":       func(s *expansionSample, r *expansionSQL) { r.expires = s.expiry - 1 },
		"longer duration": func(_ *expansionSample, r *expansionSQL) { r.expires++ },
		"future":          func(_ *expansionSample, r *expansionSQL) { r.now = r.now.Add(-time.Second) },
		"expired grant":   func(s *expansionSample, r *expansionSQL) { s.grant.until = r.now },
		"closed":          func(_ *expansionSample, r *expansionSQL) { r.receipt = "" },
		"operation":       func(_ *expansionSample, r *expansionSQL) { r.idle = false },
		"settlement":      func(s *expansionSample, _ *expansionSQL) { s.settlement = true },
		"policy":          func(_ *expansionSample, r *expansionSQL) { r.policy = "other" },
		"route":           func(_ *expansionSample, r *expansionSQL) { r.address = "other" },
		"paired": func(s *expansionSample, r *expansionSQL) {
			s.size, r.active, r.desired, r.admission = 3, 3, 3, s.grant.fence.Operation
		},
	} {
		other, changed := s, row
		alter(&other, &changed)
		if other.overlapsRenewal(changed) {
			t.Errorf("accepted %s", name)
		}
	}
}

func TestExpansionRuntimeObservationContinuity(t *testing.T) {
	s := newExpansionTrial()
	w := expansionWriter{origin: s.origin}
	old, ok := runtimeFixtureFor(s, 1, 1).sample(w)
	if !ok {
		t.Fatal("no baseline grant")
	}
	next := old
	next.observed = old.observed.Add(time.Second)
	next.until = old.until.Add(time.Second)
	next.grant.until = next.until
	next.renewal++
	next.expiry++
	if !next.continues(&old, next.observed) || !next.grant.coversGrant(old.grant, next.observed) ||
		next.continues(&old, old.until) || next.grant.coversGrant(old.grant, old.until) {
		t.Fatal("refresh must preserve the original transaction deadline")
	}
	for label, change := range map[string]func(*expansionSample){
		"generation":        func(n *expansionSample) { n.grant.owner.Generation++ },
		"witness changed":   func(n *expansionSample) { n.historical.marker = "other" },
		"voter changed":     func(n *expansionSample) { n.roster = map[string]admittedVoter{"other": {}} },
		"holder":            func(n *expansionSample) { n.grant.owner.Holder = "other" },
		"lineage":           func(n *expansionSample) { n.grant.lineup.primary.history = "fork" },
		"fence":             func(n *expansionSample) { n.grant.fence.Epoch++ },
		"lease gap":         func(n *expansionSample) { n.renewal = old.expiry },
		"lease shortened":   func(n *expansionSample) { n.expiry = old.expiry - 1 },
		"stale observation": func(n *expansionSample) { n.observed = old.observed.Add(-time.Second) },
		"policy":            func(n *expansionSample) { n.policy = "different" },
		"access":            func(n *expansionSample) { n.access = "10.0.0.8" },
		"address":           func(n *expansionSample) { n.address = "different" },
	} {
		altered := next
		change(&altered)
		if altered.continues(&old, next.observed) {
			t.Fatal("preserved stale grant", label)
		}
	}
}

func checkRuntimeAccess(t *testing.T, w expansionWriter, f runtimeFixture) {
	t.Helper()
	f.o.cluster = maps.Clone(f.o.cluster)
	original := clusterSSHStorageMap(f.o.cluster, "spec")
	spec := maps.Clone(original)
	f.o.cluster["spec"] = spec
	for _, id := range []string{"missing", "wrong VIP", "both"} {
		delete(spec, "accessMode")
		delete(spec, "clusterVIP")
		switch id {
		case "wrong VIP":
			spec["clusterVIP"] = "10.0.0.9"
		case "both":
			spec["accessMode"], spec["clusterVIP"] = "Direct", "10.0.0.8"
		}
		if _, ok := f.sample(w); ok {
			t.Errorf("accepted %s at %d/%d", id, len(f.e.Database.ReadyNodes), f.e.State.DesiredSize)
		}
	}
	f.o.cluster["spec"] = original
	if _, ok := f.sample(w); !ok {
		t.Fatal("matching projection did not recover")
	}
	if f.e.State.EdgeVIP == "" {
		f.e.State.EdgeVIP, f.e.State.ControlPlaneVIP = "10.0.0.8", "10.0.0.8"
		if _, ok := f.sample(w); ok {
			t.Error("discarded retained VIP")
		}
		delete(spec, "accessMode")
		spec["clusterVIP"] = f.e.State.EdgeVIP
		f.o.cluster["spec"] = spec
		if _, ok := f.sample(w); !ok {
			t.Fatal("retained singleton VIP refused")
		}
	}
}

// Use the original request planner and targeted CAS model for every step.
// The control path has to establish 3/3 before issuing an opening stamp.
// Ordinary application writes subsequently survive a single missing sender.
func TestExpansionOrdinaryRuntimeTransition(t *testing.T) {
	s := newExpansionTrial()
	clusterSSHStorageMap(s.cr, "metadata")["generation"] = json.Number("1")
	clusterSSHStorageMap(s.db, "metadata")["generation"] = json.Number("1")
	w := expansionWriter{proof: s.p, origin: s.origin}
	if _, ok := runtimeFixtureFor(s, 1, 1).sample(w); !ok {
		t.Fatal("1/1 unavailable")
	}
	checkRuntimeAccess(t, w, runtimeFixtureFor(s, 1, 1))
	for _, stage := range []string{"close quorum", "protect replicas", "open quorum"} {
		m, ok := s.plan()
		if !ok || m.Action != stage {
			t.Fatal(stage, m)
		}
		obj := s.cr
		if stage == "protect replicas" {
			obj = s.db
		}
		s.g.pending = &m
		if !s.deliver(t, obj, s.firstSubmission()) {
			t.Fatal("CAS", stage)
		}
		s.g.pending = nil
		switch stage {
		case "close quorum":
			if _, ok := runtimeFixtureFor(s, 1, 1).sample(w); ok {
				t.Fatal("revived initial grant")
			}
			s.g.sql, s.g.drained = s.origin.transition(s.p.operation.ID, true), true
		case "protect replicas":
			s.testedReplicas()
			s.g.canary = s.g.lineup()
			clusterSSHStorageMap(s.db, "status")["readyInstances"] = 2
			if g, _ := s.observe(); g.next(s.p, s.origin, s.now) == "prepare SQL for reopen" {
				t.Fatal("2/3 completed expansion")
			}
			clusterSSHStorageMap(s.db, "status")["readyInstances"] = 3
			if g, _ := s.observe(); g.next(s.p, s.origin, s.now) != "prepare SQL for reopen" {
				t.Fatal("3/3 not aligned")
			}
			s.g.sql = s.origin.transition(s.p.operation.ID, false)
		}
	}
	for _, ready := range []int{3, 2, 3} {
		f := runtimeFixtureFor(s, 3, ready)
		if _, ok := f.sample(w); !ok {
			t.Fatal("healthy runtime held", ready)
		}
		checkRuntimeAccess(t, w, f)
		for _, changed := range []string{"", newClusterUUID()} {
			moved := f
			moved.sql.admission = changed
			if _, ok := moved.sample(w); ok {
				t.Fatal("unbound SQL admission authorized runtime", ready)
			}
		}
		if view := projectTopology(f.e, f.sql.now); view.Eligible != (ready == 3) || !view.RuntimeCandidate {
			t.Fatal(view)
		}
	}
	// ANY 1 permits replay lag on the other healthy standby. Only the
	// original expansion checkpoint is mandatory on both of them.
	full := runtimeFixtureFor(s, 3, 3)
	point := s.p.flush + 552
	full.e.renewal.earlier.flush = point
	if _, ok := full.sample(w); ok {
		t.Fatal("neither sender covers the renewal")
	}
	later := sql.NullString{String: fmt.Sprintf("%X/%X", point>>32, uint32(point)), Valid: true}
	fast := &full.senders[1]
	fast.sent, fast.written, fast.flush, fast.replay = later, later, later, later
	if _, ok := full.sample(w); !ok {
		t.Fatal("required both senders to replay an ANY 1 renewal")
	}
	// A concurrent policy reload can change both the publication and SQL
	// between the lease observation and the final grant. Even if those two
	// agree, neither can add the unavailable standby to this canary.
	changed := runtimeFixtureFor(s, 3, 2)
	changed.sql.policy = `ANY 1 ("borealis-postgres-2","borealis-postgres-3")`
	clusterSSHStorageMap(changed.o.publication, "status")["standbyNames"] = []any{changed.m[1].member, changed.m[2].member}
	if _, ok := changed.sample(w); ok {
		t.Fatal("policy drift revived an unavailable standby under the prior canary")
	}
	// FQ excludes the primary even when the SQL sender list retains its
	// name. A returning known peer in catchup does not establish durability.
	unproved := runtimeFixtureFor(s, 3, 2)
	returning := unproved.senders[0]
	returning.name, returning.address = unproved.m[2].member, unproved.m[2].address
	unproved.senders = append(unproved.senders, returning)
	if _, ok := unproved.sample(w); ok {
		t.Fatal("unverified returning sender could supply the sole synchronous ACK")
	}
	recovering := runtimeFixtureFor(s, 3, 2)
	recovering.sql.policy = `ANY 1 ("borealis-postgres-1", "borealis-postgres-2")`
	clusterSSHStorageMap(recovering.o.publication, "status")["standbyNames"] = []any{recovering.m[1].member}
	recovering.e.renewal.policy = recovering.sql.policy
	recovering.senders = append(recovering.senders, expansionSender{name: recovering.m[2].member, address: recovering.m[2].address, state: "catchup", sync: "async"})
	if _, ok := recovering.sample(w); !ok {
		t.Fatal("known peer catchup blocks surviving quorum")
	}
	recovering.senders = recovering.senders[1:]
	if _, ok := recovering.sample(w); ok {
		t.Fatal("catchup counted as acknowledgement")
	}
	// A transient refusal must not replay expansion or strand ordinary work.
	for label, alter := range map[string]func(*runtimeFixture){
		"timeline mismatch":  func(f *runtimeFixture) { f.e.Database.Timeline++ },
		"one voter":          func(f *runtimeFixture) { f.e.Quorum = false },
		"expired":            func(f *runtimeFixture) { f.sql.now = f.e.LeaseUntil },
		"unverified primary": func(f *runtimeFixture) { f.e.Database.PrimaryNodeID = f.e.Enrolled[2].NodeID },
		"empty publication":  func(f *runtimeFixture) { f.o.publication = nil },
		"stale primary":      func(f *runtimeFixture) { clusterSSHStorageMap(f.o.publication, "status")["primary"] = "formerly" },
		"stale identity": func(f *runtimeFixture) {
			clusterSSHStorageMap(f.o.publication, "status")["standbyNames"] = []any{"borealis-postgres-3"}
		},
		"no protection":     func(f *runtimeFixture) { f.sql.policy = "" },
		"no durable sender": func(f *runtimeFixture) { f.senders[0].sync = "async" },
		"missing receiver":  func(f *runtimeFixture) { f.senders[0].written.Valid = false },
		"unproved replay":   func(f *runtimeFixture) { f.senders[0].replay.Valid = false },
		"missing send":      func(f *runtimeFixture) { f.senders[0].sent.Valid = false },
		"replay gap":        func(f *runtimeFixture) { f.senders[0].replay.String = "0/1" },
		"flush gap":         func(f *runtimeFixture) { f.senders[0].flush.String = "0/1" },
		"unknown session":   func(f *runtimeFixture) { f.senders[0].address = f.m[2].address },
		"lost SQL receipt":  func(f *runtimeFixture) { f.sql.receipt = "" },
		"generation moved":  func(f *runtimeFixture) { f.o.gate.owner.Generation++ },
		"stale observation": func(f *runtimeFixture) { f.e.ObservedAt = f.sql.now.Add(-time.Minute) },
		"unknown effect":    func(f *runtimeFixture) { f.o.gate.settled = false },
		"delayed close":     func(f *runtimeFixture) { f.o.gate.pending = &expansionMutation{} },
		"expired horizon":   func(f *runtimeFixture) { f.e.renewal.earlier.until = f.sql.now },
		"missing horizon":   func(f *runtimeFixture) { f.e.renewal.earlier.flush = 0 },
		"missing renewal":   func(f *runtimeFixture) { f.e.renewal = nil },
		"renewal owner":     func(f *runtimeFixture) { f.e.renewal.owner.Generation++ },
		"renewal epoch":     func(f *runtimeFixture) { f.e.renewal.fence.Epoch += 2 },
		"renewal role":      func(f *runtimeFixture) { f.e.renewal.unavailable = f.m[1].member },
		"renewal policy":    func(f *runtimeFixture) { f.e.renewal.policy = "ANY 1 (other)" },
		"renewal receipt":   func(f *runtimeFixture) { f.e.renewal.stamp = "" },
		"renewal route":     func(f *runtimeFixture) { f.e.renewal.addresses[1] = "10.22.0.9" },
		"canary absent":     func(f *runtimeFixture) { f.o.gate.canary = expansionLineup{} },
	} {
		f := runtimeFixtureFor(s, 3, 2)
		alter(&f)
		if _, ok := f.sample(w); ok {
			t.Fatal("admitted", label)
		}
		if _, ok := runtimeFixtureFor(s, 3, 2).sample(w); !ok {
			t.Fatal("did not resume after", label)
		}
	}
	if s.effects["open quorum"] != 1 || s.effects["protect replicas"] != 1 || s.effects["close quorum"] != 1 {
		t.Fatal(s.effects)
	}
	// Protection lost at an opening must not permanently strand the pair.
	// Exercise a second loss too. No count or policy submission is repeated.
	for round := 0; round < 2; round++ {
		s.testedReplicas()
		old := s.g.sql
		delete(s.published, "status")
		close, ok := s.plan()
		if !ok || close.Action != "reclose quorum" || !close.boundTo(s.origin) || !s.deliver(t, s.cr, close.patch(false)) {
			t.Fatal("re-close", round)
		}
		reclosed := close.closure()
		s.testedReplicas()
		s.g.canary = s.g.lineup()
		g, _ := s.observe()
		if g.next(s.p, s.origin, s.now) != "hold" {
			t.Fatal("unsettled close")
		}
		s.g.reclosed = reclosed
		g, _ = s.observe()
		if g.next(s.p, s.origin, s.now) != "drain and record SQL" {
			t.Fatal("missing drain")
		}
		s.g.sql = reclosed
		if s.g.next(s.p, s.origin, s.now) != "observe" {
			t.Fatal("accepted stale canary")
		}
		s.g.canaryFence = reclosed
		if s.g.next(s.p, s.origin, s.now) != "prepare SQL for reopen" {
			t.Fatal("re-drain stranded")
		}
		s.g.sql = old.transition(s.p.operation.ID, false)
		open, ok := s.plan()
		if !ok || open.Action != "open quorum" || open.From != old || !open.boundTo(s.origin) {
			t.Fatal("reopen", open)
		}
		s.g.pending = &open
		patch := s.firstSubmission()
		if !s.deliver(t, s.cr, patch) || s.deliver(t, s.cr, patch) || open.outcome(s.cr) != "applied" || close.outcome(s.cr) != "unresolved" {
			t.Fatal("lost acknowledgement")
		}
		s.g.pending = nil
		g, _ = s.observe()
		if g.next(s.p, s.origin, s.now) != "complete" || s.effects["protect replicas"] != 1 {
			t.Fatal("policy replay or transition stranded")
		}
		if _, ok := runtimeFixtureFor(s, 3, 2).sample(w); !ok {
			t.Fatal("recovery did not carry into runtime")
		}
	}
	f := runtimeFixtureFor(s, 3, 2)
	delete(clusterSSHStorageMap(clusterSSHStorageMap(s.cr, "metadata"), "annotations"), expansionReceiptKey)
	if _, ok := f.sample(w); ok {
		t.Fatal("missing durable opening receipt")
	}
}

// This uses the canonical PG seed before any controller lease exists. The
// caller rolls back the entire fixture transaction before checking startup.
func exerciseInitialExpansionReceipt(t *testing.T, ctx context.Context, tx *sql.Tx, s installationSeed, f expansionFence) {
	t.Helper()
	if err := seedExpansionReceipt(ctx, tx, f, s, true); !errors.Is(err, errExpansionHeld) {
		t.Fatal("missing SQL after projection", err)
	}
	for _, bound := range []bool{false, false, true} {
		if err := seedExpansionReceipt(ctx, tx, f, s, bound); err != nil {
			t.Fatal("initial receipt", err)
		}
	}
	other := f
	other.Database = newClusterUUID()
	if err := seedExpansionReceipt(ctx, tx, other, s, false); !errors.Is(err, errExpansionHeld) {
		t.Fatal("overwrote foreign origin", err)
	}
}

func TestExpansionPendingProjectionIdentity(t *testing.T) {
	s := newExpansionTrial()
	seed := testSeed()
	seed.ClusterID = s.origin.Installation
	seed.OperationID = s.origin.Operation
	r := initialRead{}
	r.Bootstrap.Receipt = bootstrapDecision{Seed: seed, DatabaseUID: s.origin.Database, ProjectionUID: s.origin.Projection}
	r.Bootstrap.First.SystemID = s.origin.System
	f, err := initialExpansionOrigin(r)
	if err != nil || f.Epoch != 1 {
		t.Fatal("initial identity", err)
	}
	ann := clusterSSHStorageMap(clusterSSHStorageMap(s.cr, "metadata"), "annotations")
	ann[initialOwnerAnnotation] = "trusted"
	delete(ann, expansionClosureKey)
	s.cr["spec"] = map[string]any{"accessMode": "Direct", "baselineSHA": seed.SourceSHA, "activeSize": 1, "desiredSize": 1}
	check := func(exists, valid bool) {
		t.Helper()
		_, seen, err := initialExpansionProjection(s.cr, f, seed.SourceSHA, "trusted")
		if (err == nil) != valid || seen != exists {
			t.Fatal("initial binding", seen, err)
		}
	}
	check(false, true)
	ann[expansionClosureKey] = expansionWire(f)
	check(true, true)
	for _, key := range []string{initialOwnerAnnotation, expansionClosureKey, expansionReceiptKey} {
		saved, had := ann[key]
		ann[key] = "foreign"
		check(false, false)
		if had {
			ann[key] = saved
		} else {
			delete(ann, key)
		}
	}
	clusterSSHStorageMap(s.cr, "metadata")["uid"] = newClusterUUID()
	check(false, false)
}

func TestExpansionReceiverWAL(t *testing.T) {
	const marker = 1<<32 + 0x1234
	position := func(n uint64) sql.NullString {
		return sql.NullString{String: fmt.Sprintf("%X/%X", n>>32, uint32(n)), Valid: true}
	}
	s := expansionSender{sent: position(marker + 23), written: position(marker + 19), flush: position(marker), replay: position(marker - 552)}
	if durable, applied := s.coverage(marker); !durable || applied != marker-552 {
		t.Fatal("replay lag misclassified as loss or readiness")
	}
	s.replay = s.flush
	if durable, applied := s.coverage(marker); !durable || applied != marker {
		t.Fatal("caught-up standby rejected")
	}
	s.flush = position(marker - 1)
	if durable, applied := s.coverage(marker); durable || applied != 0 {
		t.Fatal("replay proved an unflushed commit")
	}
	s.flush, s.written = position(marker), position(marker+24)
	if durable, applied := s.coverage(marker); durable || applied != 0 {
		t.Fatal("receipt beyond the sent position")
	}
}
