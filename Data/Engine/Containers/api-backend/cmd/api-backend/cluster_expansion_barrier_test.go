package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// Isolated experiment, never called by the admission runner. This proves the
// SQL drain and the persistence boundary on the disposable PostgreSQL shard.
// All participants must take the same transaction lock before checking the
// durable gate in a *subsequent* READ COMMITTED statement.
func TestExpansionBarrierPostgresDrainAndRestart(t *testing.T) {
	store, ctx, id, _ := clusterAdmissionFixture(t)
	const shared = expansionShared
	const exclusive = expansionExclusive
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
	// Lose the first canary acknowledgement. Recover by ID under the
	// same lock and never apply the business marker or a second canary.
	for _, expected := range []int64{1, 0} {
		tx := begin()
		lock(tx, exclusive, true)
		gate(tx, "closed:2")
		result, err := tx.ExecContext(ctx, `UPDATE engine.cluster_state
 SET config_json=jsonb_set(config_json::jsonb,'{fixture_canary}',to_jsonb($2::text))::text
 WHERE cluster_id=$1 AND NOT (config_json::jsonb ? 'fixture_canary')`, id, trialOperation)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := result.RowsAffected(); err != nil || n != expected {
			t.Fatalf("canary executions=%d want=%d err=%v", n, expected, err)
		}
		finish(tx)
		var observed string
		if err := store.db.QueryRowContext(ctx, `SELECT config_json::jsonb->>'fixture_canary' FROM engine.cluster_state WHERE cluster_id=$1`, id).Scan(&observed); err != nil || observed != trialOperation {
			t.Fatal("canary missing", err)
		}
	}
	retry := begin()
	lock(retry, exclusive, true)
	gate(retry, "closed:2")
	change(retry, "closed:2", "open:3", 1)
	finish(retry)
	// Consume the actual SQL witness after acquiring the shared lock.
	// Matching open records cannot authorize this application update by
	// themselves. No SQL fixture state is deployed or used as a lease.
	trial := protectedTrial()
	trial.origin.Installation = id
	trial.g.sql.Installation = id
	clusterSSHStorageMap(clusterSSHStorageMap(trial.cr, "metadata"), "annotations")[expansionClosureKey] = expansionWire(trial.g.sql)
	grant := trial.grant()
	grant.fence.Installation = id
	trial.g.current = &grant
	receipt := expansionWire(trial.g.sql)
	bind := begin()
	lock(bind, exclusive, true)
	change(bind, "open:3", receipt, 1)
	finish(bind)
	update := func(want bool) {
		t.Helper()
		tx := begin()
		lock(tx, shared, true)
		var recorded string
		if err := tx.QueryRowContext(ctx, `SELECT config_json::jsonb->>'fixture_barrier' FROM engine.cluster_state WHERE cluster_id=$1`, id).Scan(&recorded); err != nil {
			t.Fatal(err)
		}
		trial.g.sql = expansionFence{}
		if err := json.Unmarshal([]byte(recorded), &trial.g.sql); err != nil {
			t.Fatal(err)
		}
		if trial.write(grant) {
			if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_state SET config_json=jsonb_set(config_json::jsonb,'{fixture_marker}','18')::text WHERE cluster_id=$1 AND config_json::jsonb->>'fixture_marker'='17'`, id); err != nil {
				t.Fatal(err)
			}
		}
		finish(tx)
		expected := 17
		if want {
			expected = 18
		}
		if err := store.db.QueryRowContext(ctx, `SELECT config_json::jsonb->>'fixture_marker' FROM engine.cluster_state WHERE cluster_id=$1`, id).Scan(&marker); err != nil || marker != expected {
			t.Fatalf("marker=%d want=%d err=%v", marker, expected, err)
		}
	}
	trial.g.lease = false
	update(false)
	trial.g.lease = true
	trial.g.settled = false
	update(false)
	trial.g.settled = true
	update(true)
	if trial.effects["write"] != 1 {
		t.Fatal("write count", trial.effects)
	}
	exerciseExpansionTransactions(t, ctx, store.db, id)
}

// Simulate control decisions from verified observations, NOT a CNPG emulator.
// CNPG must be able to reconcile an accepted mutation without another SQL
// lease write. A conflicting or lost primary is never elected by this code.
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

// Reuse the existing disposable PostgreSQL shard. Only the remote control
// observations are synthetic. Exercise the real store and independent readers.
func exerciseExpansionTransactions(t *testing.T, ctx context.Context, db *sql.DB, id string) {
	t.Helper()
	s := protectedTrial()
	if err := db.QueryRowContext(ctx, "SELECT system_identifier::text,timeline_id FROM pg_catalog.pg_control_system() CROSS JOIN pg_catalog.pg_control_checkpoint()").Scan(&s.p.system, &s.p.timeline); err != nil {
		t.Fatal(err)
	}
	s.origin.Installation, s.origin.System = id, s.p.system
	s.now = time.Now()
	s.g.until = s.now.Add(time.Minute)
	s.testedReplicas()
	s.g.canary = s.g.lineup()
	grant := s.grant()
	s.g.current = nil
	ann := clusterSSHStorageMap(clusterSSHStorageMap(s.cr, "metadata"), "annotations")
	ann[expansionClosureKey] = expansionWire(s.origin.transition(s.p.operation.ID, true))
	obs := func(context.Context, *sql.Tx) (expansionObservation, error) {
		return expansionObservation{s.g, s.cr, s.db, s.published}, nil
	}
	w := expansionWriter{proof: s.p, origin: s.origin, observe: obs}
	held := func(err error) {
		t.Helper()
		if !errors.Is(err, errExpansionHeld) {
			t.Fatalf("wanted a safe hold, got %v", err)
		}
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Run("protected_controller_lease", func(t *testing.T) {
		exerciseProtectedLease(t, ctx, db, s.origin, s.p.timeline)
	})
	_, err := db.ExecContext(ctx, `INSERT INTO engine.cluster_application_leases(name,holder,expires_at,updated_at)
 VALUES ($1,$2,$3,$4)`, clusterControllerLeaseName, s.g.owner.Holder, s.g.until.Unix(), s.now.Unix())
	must(err)
	defer func() {
		_, err := db.ExecContext(ctx, "DELETE FROM engine.cluster_application_leases WHERE name=$1 AND holder=$2", clusterControllerLeaseName, s.g.owner.Holder)
		if err != nil {
			t.Error(err)
		}
	}()
	held(w.receipt(ctx, db, false)) // no receipt is not proof of pristine state
	_, err = db.ExecContext(ctx, `UPDATE engine.cluster_state SET control_plane_vip=NULL,edge_vip=NULL,config_json=jsonb_set(config_json::jsonb,'{expansion_drain}',to_jsonb($2::text))::text WHERE cluster_id=$1`, id, expansionWire(s.origin))
	must(err)
	scheduler, schedCtx, enqueue := schedulerOwnershipFixture(t)
	exerciseSingleRuntime(t, ctx, db, w, s)
	before, err := w.begin(ctx, db, false)
	must(err)
	defer before.Rollback()
	held(w.receipt(ctx, db, false))
	must(before.Rollback())
	s.g.primary.timeline++
	held(w.receipt(ctx, db, false)) // Same installation, wrong timeline on the connection.
	s.g.primary.timeline--
	s.g.pending = &expansionMutation{}
	held(w.receipt(ctx, db, false))
	s.g.pending = nil
	lostDB := dropExpansionCommitResponse(t)
	if err := w.receipt(ctx, lostDB, false); !errors.Is(err, errExpansionCommit) || !errors.Is(err, lostReply) {
		t.Fatal("unknown COMMIT result", err)
	}
	// A new backend independently resolves the committed drain after reply loss.
	var durable string
	must(db.QueryRowContext(ctx, "SELECT config_json::jsonb->>'expansion_drain' FROM engine.cluster_state WHERE cluster_id=$1", id).Scan(&durable))
	if durable != expansionWire(s.origin.transition(s.p.operation.ID, true)) {
		t.Fatal("drain lost")
	}
	held(w.receipt(ctx, db, false)) // lost reply cannot repeat the transition
	fq := s.published
	s.published = nil
	held(w.receipt(ctx, db, true))
	s.published = fq
	must(w.receipt(ctx, db, true))
	s.g.current = &grant
	calls := 0
	record := func(ctx context.Context, tx *sql.Tx) error {
		calls++
		return insertClusterEvent(ctx, tx, "", "", id, "write-probe", "observed", "isolated", nil, time.Now().Unix())
	}
	held(w.write(ctx, db, grant, record)) // veto still closed
	ann[expansionClosureKey] = expansionWire(grant.fence)
	stale := grant
	stale.owner.Generation--
	held(w.write(ctx, db, stale, record))
	lost := w
	lost.observe = func(context.Context, *sql.Tx) (expansionObservation, error) {
		return expansionObservation{}, context.DeadlineExceeded
	}
	held(lost.write(ctx, db, grant, record))
	if calls != 0 {
		t.Fatal("rejected entry reached the store")
	}
	for _, revoke := range []func(){
		func() { s.g.current = nil },
		func() { s.g.settled = false },
		func() { s.published = nil },
		func() { delete(ann, expansionClosureKey) },
	} {
		held(w.write(ctx, db, grant, func(ctx context.Context, tx *sql.Tx) error {
			if err := record(ctx, tx); err != nil {
				return err
			}
			revoke()
			return nil
		}))
		ann[expansionClosureKey] = expansionWire(grant.fence)
		s.g.current, s.g.settled, s.published = &grant, true, fq
	}
	count := func(want int) {
		t.Helper()
		var n int
		must(db.QueryRowContext(ctx, `SELECT count(*) FROM engine.cluster_operation_events WHERE cluster_id=$1 AND event_type='write-probe'`, id).Scan(&n))
		if n != want {
			t.Fatal("committed effects", n, want)
		}
	}
	count(0)
	// Cancel after a real store mutation. The parent allows longer than
	// the renewal period, but the adapter must shorten the lock lifetime.
	scope, cancel := context.WithCancel(ctx)
	defer cancel()
	err = w.write(scope, db, grant, func(call context.Context, tx *sql.Tx) error {
		deadline, ok := call.Deadline()
		if !ok || time.Until(deadline) > clusterControllerLeaseAcquireTimeout {
			t.Fatal("writer can outlive renewal interval")
		}
		if err := record(call, tx); err != nil {
			return err
		}
		cancel()
		<-call.Done()
		return call.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation lost", err)
	}
	count(0)
	// A subsequent drain can obtain the same lock. Database/sql may finish
	// cancellation asynchronously, so use the driver's ordinary lock wait
	// bounded by this fixture context rather than sleeping or retrying.
	_, err = db.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, id)
	must(err)
	must(w.write(ctx, db, grant, record))
	count(1)
	// Use the existing scheduler store and leadership on this same shard.
	// No work is sent. An unresolved reservation must preclude a second one.
	owner := schedulerTestOwner(t, scheduler, schedCtx, "scheduler-guard/"+newClusterUUID())
	job := enqueue(schedulerKindServiceAction, "{}")
	item, err := scheduler.claimNextKindWorkItem(owner, []string{schedulerKindServiceAction})
	if err != nil || item == nil || item.ID != job {
		t.Fatal("scheduler claim", err)
	}
	workCtx := context.WithValue(owner, schedulerWorkContextKey{}, *item)
	held(w.reserveDispatch(workCtx, scheduler, stale, "stale"))
	wrong := *item
	wrong.AttemptCount++
	if err := w.reserveDispatch(context.WithValue(owner, schedulerWorkContextKey{}, wrong), scheduler, grant, "foreign"); !errors.Is(err, errSchedulerOwnershipLost) {
		t.Fatal("wrong work generation", err)
	}
	must(w.reserveDispatch(workCtx, scheduler, grant, "reserved"))
	if err := w.reserveDispatch(workCtx, scheduler, grant, "duplicate"); !errors.Is(err, errSchedulerOutcomeUnknown) {
		t.Fatal("duplicate", err)
	}
	var effect string
	must(db.QueryRowContext(ctx, `SELECT payload_json::jsonb#>>'{executions,work,result_id}' FROM engine.job_scheduler_work_items WHERE id=$1`, job).Scan(&effect))
	if effect != "reserved" {
		t.Fatal("overwritten effect", effect)
	}
	// A replacement owner cannot adopt a still-dispatching effect.
	uncertain, err := db.BeginTx(ctx, nil)
	must(err)
	held(settledExpansionEffects(ctx, uncertain, id))
	must(uncertain.Rollback())
	_, err = db.ExecContext(ctx, "UPDATE engine.cluster_application_leases SET expires_at=0 WHERE name=$1 AND holder=$2", clusterControllerLeaseName, s.g.owner.Holder)
	must(err)
	held(w.write(ctx, db, grant, record))
	if calls != 6 {
		t.Fatal("unexpected store invocation", calls)
	}
	count(1)
}
