package main

import (
	"context"
	"database/sql"
	"sync/atomic"
	"testing"
	"time"
)

func TestProtectedControllerLeaseRoute(t *testing.T) {
	now := time.Now()
	e := topologyFixture(1, now)
	origin := trialOrigin(expansionProof{uid: trialDB, system: e.Database.SystemID})
	origin.Installation = e.Seed.ClusterID
	e.Handoff.DatabaseUID, e.Database.ClusterUID = origin.Database, origin.Database
	e.Handoff.ProjectionUID, e.ProjectionUID = origin.Projection, origin.Projection
	e.Database.Timeline = 3
	primary := expansionMember{e.Database.PrimaryNodeID, "borealis-postgres-1", "10.42.0.11"}
	members := []expansionMember{primary}
	// Live credentials still need an independently bound lease bootstrap
	// after a restart. A previous lease or grant is not a prerequisite.
	e.LeaseUntil = now.Add(-time.Second)
	route, ok := controllerRoute(e, members, origin, now)
	if !ok || route.address != primary.address || route.timeline != 3 || route.origin != origin || !route.until.Equal(e.ValidUntil) {
		t.Fatal(route, ok)
	}
	late := e
	late.LeaseUntil = now.Add(-time.Millisecond)
	if _, ok := controllerRoute(late, members, origin, now); ok {
		t.Fatal("renewal proof crossed expiry")
	}
	for _, mutate := range []func(*topologyEvidence){
		func(e *topologyEvidence) { e.CurrentOwner.Generation++ },
		func(e *topologyEvidence) { e.LeaseUntil = time.Time{} },
		func(e *topologyEvidence) { e.Database.Timeline = 0 },
		func(e *topologyEvidence) { e.Database.Timeline = 1 << 32 },
		func(e *topologyEvidence) { e.Database.SystemID++ },
		func(e *topologyEvidence) { e.Fenced = false },
		func(e *topologyEvidence) { e.Quorum = false },
		func(e *topologyEvidence) { e.ValidUntil = now },
		func(e *topologyEvidence) { e.State.Enabled = false },
	} {
		bad := e
		mutate(&bad)
		if _, ok := controllerRoute(bad, members, origin, now); ok {
			t.Fatal("unsafe controller route")
		}
	}
	for _, bad := range [][]expansionMember{nil, {primary, primary}, {{primary.nodeID, primary.member, "127.0.0.1"}}, {{"another", primary.member, primary.address}}} {
		if _, ok := controllerRoute(e, bad, origin, now); ok {
			t.Fatal("unsafe placement", bad)
		}
	}
}

// The disposable schema runs under its own database and role. Substitute
// only those two bound expectations, never permissions, routing or SQL.
type fixtureControllerLease struct {
	tx             *sql.Tx
	database, role string
	paired         bool
	joiningVoters  int
}

func (f fixtureControllerLease) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	want := 17
	if f.paired || f.joiningVoters == 1 {
		want = 19
	}
	if f.joiningVoters > 1 {
		want = 22
	}
	if len(args) != want || args[10] != "borealis" || args[11] != "borealis" {
		return nil, errBootstrapPassive
	}
	args[10], args[11] = f.database, f.role
	return f.tx.ExecContext(ctx, q, args...)
}

func exerciseProtectedLease(t *testing.T, ctx context.Context, db *sql.DB, origin expansionFence, timeline uint64) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	actual := fixtureControllerLease{tx: tx}
	route := controllerLeaseRoute{origin: origin, timeline: timeline, until: time.Now().Add(time.Minute)}
	if err := tx.QueryRowContext(ctx, "SELECT current_database(),current_user,host(inet_server_addr())").Scan(&actual.database, &actual.role, &route.address); err != nil {
		t.Fatal(err)
	}
	check := func(r controllerLeaseRoute, executor leaseExecutor, holder string, want bool) {
		t.Helper()
		if got, err := r.acquire(ctx, executor, holder); err != nil || got != want {
			t.Fatalf("lease granted=%v, want %v: %v", got, want, err)
		}
	}
	// No receipt yet. Check that a failed insert did not consume the lease.
	check(route, actual, "wrong", false)
	if _, err = tx.ExecContext(ctx, `UPDATE engine.cluster_state SET config_json=jsonb_set(config_json::jsonb,'{expansion_drain}',to_jsonb($2::text))::text WHERE cluster_id=$1`,
		origin.Installation, expansionWire(origin.transition(trialOperation, true))); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*controllerLeaseRoute){
		func(r *controllerLeaseRoute) { r.origin.Installation = newClusterUUID() },
		func(r *controllerLeaseRoute) { r.origin.Projection = newClusterUUID() },
		func(r *controllerLeaseRoute) { r.origin.Database = newClusterUUID() },
		func(r *controllerLeaseRoute) { r.origin.System++ },
		func(r *controllerLeaseRoute) { r.timeline++ },
		func(r *controllerLeaseRoute) { r.address = "192.0.2.123" },
	} {
		bad := route
		change(&bad)
		check(bad, actual, "wrong", false)
	}
	wrong := actual
	wrong.database += "_other"
	check(route, wrong, "wrong", false)
	wrong = actual
	wrong.role += "_other"
	check(route, wrong, "wrong", false)
	check(route, actual, "current", true)
	check(route, actual, "current", false) // delayed first-acquisition reply
	reread := func() {
		t.Helper()
		if err := tx.QueryRowContext(ctx, `SELECT l.holder,l.expires_at,(SELECT max(id) FROM engine.cluster_operation_events WHERE cluster_id=$1 AND event_type='controller_tenure'),coalesce(s.active_operation_id,''),coalesce(op.attempt,0)
 FROM engine.cluster_application_leases l CROSS JOIN engine.cluster_state s LEFT JOIN engine.cluster_operations op ON op.id=s.active_operation_id WHERE s.id=1 AND l.name=$2`, origin.Installation, clusterControllerLeaseName).Scan(&route.predecessor.Holder, &route.expires, &route.predecessor.Generation, &route.predecessor.ID, &route.predecessor.Attempt); err != nil {
			t.Fatal(err)
		}
	}
	reread()
	check(route, actual, "competitor", false)
	bad := route
	bad.timeline++
	check(bad, actual, "current", false)
	check(route, actual, "current", true)
	count := func(want int) {
		t.Helper()
		var got int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM engine.cluster_operation_events WHERE cluster_id=$1 AND event_type='controller_tenure'", origin.Installation).Scan(&got); err != nil || got != want {
			t.Fatalf("tenures %d want %d: %v", got, want, err)
		}
	}
	count(1)
	// The isolated server has no synchronous peers. Execute the actual
	// paired renewal statement and require the mismatch to prevent any
	// canary receipt. SQL-only failures must not break ordinary renewal.
	reread()
	var slot atomic.Pointer[renewalCanary]
	closed := origin.transition(trialOperation, true)
	stale := route
	stale.canary = &renewalCanary{renewalProof: renewalProof{
		owner: route.predecessor, policy: "ANY 1 (missing)", stamp: "stale", fence: closed,
		addresses: [3]string{route.address}, lineup: expansionLineup{primary: expansionPrimary{system: origin.System, timeline: timeline}},
	}, drain: closed, record: &slot, until: time.Unix(route.expires, 0)}
	paired := actual
	paired.paired = true
	check(stale, paired, "current", false)
	if slot.Load() != nil {
		t.Fatal("asynchronous renewal armed a canary")
	}
	check(route, actual, "current", true)
	for i, holder := range []string{"current", "successor"} {
		if _, err := tx.ExecContext(ctx, "UPDATE engine.cluster_application_leases SET expires_at=1 WHERE name=$1", clusterControllerLeaseName); err != nil {
			t.Fatal(err)
		}
		check(route, actual, holder, false)
		reread()
		check(route, actual, holder, true)
		reread()
		count(i + 2)
	}
}
