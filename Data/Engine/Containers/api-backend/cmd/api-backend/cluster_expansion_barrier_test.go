package main

import (
	"database/sql"
	"testing"
)

// Isolated experiment, never called by the admission runner. This proves the
// SQL drain and the persistence boundary on the disposable PostgreSQL shard.
// All participants must take the same transaction lock before checking the
// durable gate in a *subsequent* READ COMMITTED statement.
func TestExpansionBarrierPostgresDrainAndRestart(t *testing.T) {
	store, ctx, id, _ := clusterAdmissionFixture(t)
	const shared = `SELECT pg_try_advisory_xact_lock_shared(hashtextextended($1,0))`
	const exclusive = `SELECT pg_try_advisory_xact_lock(hashtextextended($1,0))`
	begin := func() *sql.Tx {
		tx, err := store.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		return tx
	}
	lock := func(tx *sql.Tx, query string, want bool) {
		t.Helper()
		var ok bool
		if err := tx.QueryRowContext(ctx, query, id).Scan(&ok); err != nil || ok != want {
			t.Fatalf("lock=%t want=%t err=%v", ok, want, err)
		}
	}
	finish := func(tx *sql.Tx) {
		t.Helper()
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	gate := func(tx *sql.Tx, want string) {
		t.Helper()
		var state string
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(config_json::jsonb->>'fixture_barrier','unknown') FROM engine.cluster_state WHERE cluster_id=$1`, id).Scan(&state)
		if err != nil || state != want {
			t.Fatalf("gate=%q want=%q err=%v", state, want, err)
		}
	}
	change := func(tx *sql.Tx, from, to string, want int64) {
		t.Helper()
		result, err := tx.ExecContext(ctx, `UPDATE engine.cluster_state
 SET config_json=jsonb_set(config_json::jsonb,'{fixture_barrier}',to_jsonb($3::text))::text
 WHERE cluster_id=$1 AND COALESCE(config_json::jsonb->>'fixture_barrier','unknown')=$2`, id, from, to)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := result.RowsAffected(); err != nil || n != want {
			t.Fatalf("changed=%d want=%d err=%v", n, want, err)
		}
	}
	first := begin()
	lock(first, exclusive, true)
	gate(first, "unknown")
	change(first, "unknown", "open:1", 1)
	finish(first)
	writer := begin()
	lock(writer, shared, true)
	gate(writer, "open:1")
	if _, err := writer.ExecContext(ctx, `UPDATE engine.cluster_state SET config_json=jsonb_set(config_json::jsonb,'{fixture_marker}','17')::text WHERE cluster_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	drain := begin()
	lock(drain, exclusive, false) // an earlier business transaction is still open
	finish(drain)
	finish(writer)
	// Closing before the controller crashes must survive its session.
	closeGate := begin()
	lock(closeGate, exclusive, true)
	change(closeGate, "open:1", "closed:2", 1)
	queued := begin()
	lock(queued, shared, false)
	finish(closeGate) // simulate a lost commit reply
	lock(queued, shared, true)
	gate(queued, "closed:2")
	finish(queued)
	restart := begin()
	lock(restart, exclusive, true)
	gate(restart, "closed:2")
	change(restart, "closed:1", "open:2", 0) // superseded owner
	var marker int
	if err := restart.QueryRowContext(ctx, `SELECT config_json::jsonb->>'fixture_marker' FROM engine.cluster_state WHERE cluster_id=$1`, id).Scan(&marker); err != nil || marker != 17 {
		t.Fatal(marker, err)
	}
	change(restart, "closed:2", "open:3", 1)
	if err := restart.Rollback(); err != nil {
		t.Fatal(err)
	}
	retry := begin()
	lock(retry, exclusive, true)
	gate(retry, "closed:2")
	change(retry, "closed:2", "open:3", 1)
	finish(retry)
	next := begin()
	lock(next, shared, true)
	gate(next, "open:3")
	finish(next)
}

// Simulate control decisions from verified observations, NOT a CNPG emulator.
// CNPG must be able to reconcile an accepted mutation without another SQL
// lease write. A conflicting or lost primary is never elected by this code.
type expansionProof struct {
	operation               operationOwner
	uid, version            string
	system, timeline, flush uint64
	marker                  string
}

type expansionRead struct {
	owner                                                    operationOwner
	uid, version                                             string
	primary, marker                                          string
	system, timeline, replay                                 uint64
	instances                                                int
	closed, drained, backup, quorum, authority, sqlAvailable bool
	requiredSync, policyEffective, synchronizedCanary        bool
	// Values are distinct verified member IDs with verified storage.
	ready [3]string
}

func expansionStep(p expansionProof, r expansionRead) string {
	if p.uid == "" || p.uid != r.uid || p.operation.ID == "" || p.operation.Attempt < 1 || p.operation.Generation < 1 ||
		!r.closed || !r.drained || !r.quorum || p.marker == "" || p.flush == 0 || p.system == 0 || p.timeline == 0 {
		return "hold"
	}
	if !r.sqlAvailable || !r.authority || r.owner != p.operation {
		return "observe"
	}
	if p.system != r.system || p.timeline != r.timeline || p.marker != r.marker || r.replay < p.flush || r.primary == "" {
		return "hold"
	}
	if r.instances == 1 && !r.requiredSync {
		if !r.backup || p.version == "" || r.version != p.version {
			return "hold"
		}
		return "conditional count and sync patch"
	}
	if r.instances != 3 || !r.requiredSync {
		return "hold"
	}
	seen := map[string]bool{}
	for _, id := range r.ready {
		if id == "" || seen[id] {
			return "observe"
		}
		seen[id] = true
	}
	if !seen[r.primary] || !r.policyEffective {
		return "observe"
	}
	if !r.synchronizedCanary {
		return "reconcile canary"
	}
	return "conditional reopen"
}

func TestExpansionBarrierReconcilesColdReplicas(t *testing.T) {
	owner := operationOwner{ID: "expand", Holder: "original", Attempt: 1, Generation: 1}
	p := expansionProof{owner, "cnpg", "12", 1<<61 + 1, 8, 1<<60 + 1, "last-committed"}
	r := expansionRead{owner: owner, uid: p.uid, version: p.version, primary: "a", system: p.system, timeline: p.timeline, replay: p.flush, marker: p.marker, instances: 1,
		closed: true, drained: true, backup: true, quorum: true, authority: true, sqlAvailable: true}
	check := func(o expansionRead, want string) {
		t.Helper()
		if step := expansionStep(p, o); step != want {
			t.Fatalf("got %q want %q", step, want)
		}
	}
	check(r, "conditional count and sync patch")
	for _, edit := range []func(*expansionRead){
		func(o *expansionRead) { o.version = "13" },
		func(o *expansionRead) { o.backup = false },
		func(o *expansionRead) { o.drained = false },
	} {
		other := r
		edit(&other)
		check(other, "hold")
	}
	// Lost response, SQL commits stalled, old lease expires. Only the
	// operator's already-authorized reconciliation can advance.
	r.instances, r.version, r.requiredSync = 3, "14", true
	r.sqlAvailable, r.authority = false, false
	check(r, "observe")
	r.ready = [3]string{"a", "b", "c"}
	r.policyEffective = true
	check(r, "observe")
	r.sqlAvailable = true
	check(r, "observe")
	r.authority = true
	r.owner.Generation++ // reacquired claim, stale plan is fenced
	check(r, "observe")
	p.operation = r.owner // verified rebind of the same durable operation
	check(r, "reconcile canary")
	r.synchronizedCanary = true
	check(r, "conditional reopen")
	for _, edit := range []func(*expansionRead){
		func(o *expansionRead) { o.uid = "recreated" },
		func(o *expansionRead) { o.closed = false },
		func(o *expansionRead) { o.quorum = false },
		func(o *expansionRead) { o.marker = "" },
		func(o *expansionRead) { o.system++ },
		func(o *expansionRead) { o.replay-- },
		func(o *expansionRead) { o.requiredSync = false },
		func(o *expansionRead) { o.timeline++; o.replay++; o.primary = "b" },
	} {
		other := r
		edit(&other)
		check(other, "hold")
	}
	r.ready[2] = "b"
	check(r, "observe")
	r.ready[2] = ""
	check(r, "observe")
}
