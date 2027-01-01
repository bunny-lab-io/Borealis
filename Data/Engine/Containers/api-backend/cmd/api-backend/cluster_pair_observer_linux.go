package main

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Existing operations and previously admitted membership must remain
// observable on cold startup. Do not advertise fresh pair enqueue until
// the inspection and recovery-point producers can also run from that host.
// selectProof retains its checkpoint reader only for an identified pair.
func (b *coldRuntime) recoveryWriter() (expansionWriter, error) {
	w, err := (protectedExpansionEvidence{gate: b.locked, proof: b.pairProof, witness: b.pairCheckpoint}).writer(b.k, b.a.Origin)
	w.witness = nil
	return w, err
}

// The SQL tenure event supplies the generation. An operation id from the
// caller cannot turn an unrelated lease into admission authority. Historical
// selection recovers the witness only, without activating the old operation.
func (b *coldRuntime) pairProof(ctx context.Context, id string, attempt int64) (expansionProof, error) {
	f := b.a.Origin
	if b.db == nil || !vipScopeUUID(id) || attempt < 1 || id == f.Operation {
		return expansionProof{}, errExpansionHeld
	}
	o, until, err := readTenure(ctx, b.db, f)
	if err != nil || o.Holder != b.holder || !time.Now().Before(until) || o.Generation <= 0 {
		return expansionProof{}, errors.Join(errExpansionHeld, err)
	}
	if o.ID == "" && o.Attempt == 0 {
		var admitted bool
		err = b.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM engine.cluster_state s JOIN engine.cluster_operations o
   ON o.id=s.config_json::jsonb->>'current_admission_operation_id'
   WHERE s.id=1 AND s.cluster_id=$1 AND s.active_operation_id IS NULL AND s.active_size=3 AND s.desired_size=3
   AND o.id=$2 AND o.attempt=$3 AND o.kind='ssh_onboarding' AND o.state='succeeded' AND o.current_step='complete'
   AND o.finished_at IS NOT NULL AND coalesce(o.error_text,'')='')`, f.Installation, id, attempt).Scan(&admitted)
		if err != nil || !admitted {
			return expansionProof{}, errors.Join(errExpansionHeld, err)
		}
		o.ID, o.Attempt = id, attempt
	}
	if o.ID != id || o.Attempt != attempt || ctx.Err() != nil || !time.Now().Before(until) {
		return expansionProof{}, errExpansionHeld
	}
	return expansionProof{operation: o, system: f.System, uid: f.Database}, nil
}

// checkpointRead already locked the approved operation and verified the
// committed SQL drain on this connection. Require independent backing evidence
// from the same bounded recovery window and the still-closed projection.
func (b *coldRuntime) pairCheckpoint(ctx context.Context, tx *sql.Tx, o expansionObservation) (expansionRead, error) {
	s := b.sampled.Load()
	g, f := o.gate, b.a.Origin
	closed, ok := readExpansionClosure(o.cluster, o.database, f)
	db, bound := expansionTarget(o.database, f, true)
	if tx == nil || s == nil || !s.recovery || s.owner != g.owner || s.primary != g.primary || s.addresses != g.addresses ||
		!time.Now().Before(s.until) || !bound || !ok || closed != f.transition(g.owner.ID, true) || !g.drained ||
		g.owner.Holder != b.holder || !g.votes || !g.lease || !g.sqlCommits || !time.Now().Before(g.until) {
		return expansionRead{}, errExpansionHeld
	}
	var end sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT pg_catalog.pg_current_wal_flush_lsn()::text
 WHERE NOT pg_catalog.pg_is_in_recovery() AND NOT EXISTS(SELECT FROM pg_catalog.pg_stat_replication)
 AND current_setting('synchronous_standby_names')='' AND current_setting('synchronous_commit')='on'`).Scan(&end)
	replay, valid := recoveryDatabaseWAL(end)
	if err != nil || !valid || b.sampled.Load() != s || ctx.Err() != nil || !time.Now().Before(s.until) {
		return expansionRead{}, errors.Join(errExpansionHeld, err)
	}
	return expansionRead{owner: g.owner, uid: db.UID, version: db.Revision, primary: g.primary.member, system: g.primary.system, timeline: g.primary.timeline,
		replay: replay, instances: 1, closed: true, drained: true, backup: true, quorum: true, authority: true, sqlAvailable: true}, nil
}
