package main

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func exerciseProtectedQueue(t *testing.T) {
	for _, mode := range []string{"committed", "lost response"} {
		t.Run(mode, func(t *testing.T) {
			store, _, ctx, source, pair, _ := sshQueueFixture(t)
			schedulerOwnershipFixture(t)
			db := store.db
			s := newExpansionTrial()
			s.now = time.Now()
			s.origin.Installation, s.origin.Epoch = source.ClusterID, 1
			var address string
			var expiry int64
			if err := db.QueryRowContext(ctx, `SELECT holder, expires_at, host(inet_server_addr()),system_identifier::text,timeline_id
 FROM engine.cluster_application_leases CROSS JOIN pg_catalog.pg_control_system() CROSS JOIN pg_catalog.pg_control_checkpoint()
 WHERE name=$1`, clusterControllerLeaseName).Scan(&s.g.owner.Holder, &expiry, &address, &s.origin.System, &s.p.timeline); err != nil {
				t.Fatal(err)
			}
			s.p.system, s.g.until = s.origin.System, time.Unix(expiry, 0)
			clusterSSHStorageMap(clusterSSHStorageMap(s.cr, "metadata"), "annotations")[expansionClosureKey] = expansionWire(s.origin)
			f := runtimeFixtureFor(s, 1, 1)
			f.m[0].address = address
			f.e.ServingSHA, f.e.State.BaselineSHA = source.SHA, source.SHA
			f.e.ServingRelease, f.e.State.BaselineRelease = source.Release, source.Release
			spec := clusterSSHStorageMap(s.cr, "spec")
			spec["baselineSHA"], spec["baselineRelease"] = source.SHA, source.Release
			// sshQueueFixture starts with an existing VIP, not direct access.
			f.e.State.ControlPlaneVIP, f.e.State.EdgeVIP = source.ControlVIP, source.EdgeVIP
			delete(spec, "accessMode")
			spec["clusterVIP"] = source.EdgeVIP
			if _, err := db.ExecContext(ctx, `UPDATE engine.cluster_state SET config_json=jsonb_set(config_json::jsonb,'{expansion_drain}',to_jsonb($1::text))::text WHERE id=1`, expansionWire(s.origin)); err != nil {
				t.Fatal(err)
			}
			w := expansionWriter{origin: s.origin, runtime: new(expansionRuntime), observe: func(context.Context, *sql.Tx) (expansionObservation, error) { return f.o, nil }}
			refresh := func() {
				f.e.ObservedAt = time.Now()
				if err := w.refreshRuntime(ctx, db, f.e, f.m); err != nil {
					t.Fatal("runtime", err)
				}
			}
			refresh()
			source, err := readClusterSSHQueueSource(ctx, db)
			if err != nil {
				t.Fatal(err)
			}
			inner := db
			if mode == "lost response" {
				inner = dropExpansionCommitResponse(t)
			}
			pool := sql.OpenDB(protectedConnector{pool: inner, writer: w})
			defer pool.Close()
			pool.SetMaxIdleConns(0)
			guarded := &postgresOperatorStore{db: pool}
			id := pair[0].Binding.OperationID
			// No arbitrary operation-state write may borrow this exception.
			if _, err := pool.ExecContext(ctx, "UPDATE engine.cluster_state SET active_operation_id=$1 WHERE id=1", id); !errors.Is(err, errExpansionHeld) {
				t.Fatal("ordinary transition", err)
			}
			refresh()
			const actor = "admission-test"
			if _, err := guarded.queueClusterSSHInspections(ctx, actor, source, pair[:1]); err == nil {
				t.Fatal("accepted a single target")
			}
			// The ordinary singleton still runs without an expansion witness.
			denyPair := func() {
				t.Helper()
				if _, err := guarded.queueClusterSSHInspections(ctx, actor, source, pair); !errors.Is(err, errExpansionHeld) {
					t.Fatal("queued without a complete proof provider", err)
				}
			}
			denyPair()
			w.selectProof = func(context.Context, string, int64) (expansionWriter, error) {
				t.Fatal("selected pair before reservation")
				return expansionWriter{}, errExpansionHeld
			}
			refresh()
			denyPair()
			w.witness = func(context.Context, *sql.Tx, expansionObservation) (expansionRead, error) {
				t.Fatal("requested a witness before reservation")
				return expansionRead{}, errExpansionHeld
			}
			refresh()
			var reply protectedObservation
			reply.bind(w.runtime.latest.Load())
			if !reply.PairReady || reply.Settlement {
				t.Fatal("lost pair capability at the broker")
			}
			stale := source
			stale.databaseSystemID = ""
			if _, err := guarded.queueClusterSSHInspections(ctx, actor, stale, pair); err == nil {
				t.Fatal("accepted legacy source")
			}
			w.runtime.revoke()
			if _, err := guarded.queueClusterSSHInspections(ctx, actor, source, pair); err == nil {
				t.Fatal("queued after revocation")
			}
			refresh()
			result, err := guarded.queueClusterSSHInspections(ctx, actor, source, pair)
			if mode == "committed" && (err != nil || result["operation_id"] != id) || mode == "lost response" && (result != nil || err == nil) {
				t.Fatal("queue outcome", mode, err)
			}
			if _, err := w.currentRuntimeGrant(); err == nil {
				t.Fatal("queue retained ordinary grant")
			}
			if _, err := guarded.queueClusterSSHInspections(ctx, actor, source, pair); err == nil {
				t.Fatal("replayed original pair")
			}
			var retained bool
			err = db.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM engine.cluster_state s JOIN engine.cluster_operations o ON s.active_operation_id=o.id
 WHERE s.id=1 AND s.active_size=1 AND s.desired_size=1 AND o.id=$1 AND o.state='queued' AND o.current_step='preflight'
 AND (SELECT count(*) FROM engine.cluster_operation_events WHERE operation_id=o.id AND event_type='ssh_inspection_queued')=1
 AND (SELECT count(*) FROM engine.cluster_onboarding_targets t JOIN engine.cluster_onboarding_credentials c ON c.target_id=t.id WHERE t.operation_id=o.id)=2)`, id).Scan(&retained)
			if err != nil || !retained {
				t.Fatal("independent paired reservation", mode, err)
			}
			checkQueuedPairInspection(t, ctx, db, s, source, id, address)
		})
	}
}
