package main

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"
)

// The ordinary protected pool requires idle membership through commit. Its
// only exception here is the fixed, already authenticated pair inspection
// transaction. No arbitrary statement or unguarded connection is exposed.
type protectedQueueFunc func(context.Context, string, clusterSSHQueueSource, []clusterSSHPlannedTarget) (map[string]any, error)

func (c protectedConnector) enqueuePair(ctx context.Context, actor string, source clusterSSHQueueSource, targets []clusterSSHPlannedTarget) (map[string]any, error) {
	if c.pool == nil || c.writer.runtime == nil || source.ActiveSize != 1 || source.DesiredSize != 1 || len(targets) != 2 {
		return nil, errClusterConflict
	}
	// The cold singleton can serve without having a paired WAL witness.
	// Do not durably queue work that its controller cannot reconcile.
	if sample := c.writer.runtime.latest.Load(); sample == nil || !sample.pairReady {
		return nil, errExpansionHeld
	}
	ctx, cancel := context.WithTimeout(ctx, clusterControllerLeaseAcquireTimeout)
	defer cancel()
	return queueSSHInspections(ctx, c.pool, &c.writer, actor, source, targets)
}

func queueSourceMatches(before, locked clusterSSHQueueSource, guard *expansionWriter) bool {
	if guard == nil {
		return before == locked
	}
	// A positive broker sample can predate both source reads. Confirm
	// the shared VIP required for inspection under the cluster state lock.
	sample := guard.runtime.latest.Load()
	if sample == nil || !sample.pairReady || locked.ControlVIP != locked.EdgeVIP || sample.access != locked.EdgeVIP {
		return false
	}
	// Only the verified v2 projection may drop the independently validated
	// database health report. Unknown fields and the system ID stay bound.
	a, err := before.approvalSource(2)
	b, other := locked.approvalSource(2)
	return err == nil && other == nil && a == b
}

func (w expansionWriter) beginQueue(ctx context.Context, db *sql.DB, source clusterSSHQueueSource, operation string) (*sql.Tx, expansionGrant, error) {
	if operation == w.origin.Operation || !vipScopeUUID(operation) || source.ClusterID != w.origin.Installation ||
		source.databaseSystemID != strconv.FormatUint(w.origin.System, 10) {
		return nil, expansionGrant{}, errExpansionHeld
	}
	return w.lockSingle(ctx, db)
}
func (w expansionWriter) lockSingle(ctx context.Context, db *sql.DB) (*sql.Tx, expansionGrant, error) {
	grant, err := w.currentRuntimeGrant()
	admitted, scoped := ctx.Value(protectedRequestGrantKey{}).(expansionGrant)
	if err != nil || w.origin.Epoch != 1 || w.proof != (expansionProof{}) || grant.fence != w.origin ||
		(scoped && !grant.coversGrant(admitted, time.Now())) || (!scoped && w.observe == nil) {
		return nil, expansionGrant{}, errExpansionHeld
	}
	tx, err := w.lockInstallation(ctx, db, true)
	if err != nil {
		return nil, expansionGrant{}, err
	}
	// A lost response between Service and Pod creation remains charged.
	var starting bool
	if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM engine.job_scheduler_workers WHERE status='starting')`).Scan(&starting) != nil || starting || w.runtimeCheck(ctx, tx, grant) != nil || settledExpansionIntents(ctx, tx, w.origin.Installation) != nil ||
		settledExpansionEffects(ctx, tx, w.origin.Installation) != nil {
		_ = tx.Rollback()
		return nil, expansionGrant{}, errExpansionHeld
	}
	return tx, grant, nil
}

func (w expansionWriter) commitQueue(ctx context.Context, tx *sql.Tx, grant expansionGrant, operation string, now int64) error {
	// All work so far, including both encrypted targets and audit, remains
	// rollback-only until the last idle-state check on this locked connection.
	if err := w.runtimeCheck(ctx, tx, grant); err != nil {
		return err
	}
	var id string
	if err := tx.QueryRowContext(ctx, `UPDATE engine.cluster_state s SET active_operation_id=$1,updated_at=$2
 WHERE s.id=1 AND s.cluster_id=$3 AND s.active_operation_id IS NULL AND s.active_size=1 AND s.desired_size=1
 AND EXISTS(SELECT FROM engine.cluster_operations o WHERE o.id=$1 AND o.kind='ssh_onboarding' AND o.attempt=1
 AND o.state='queued' AND o.current_step='preflight')
 AND clock_timestamp()<$4 RETURNING active_operation_id`, operation, now, w.origin.Installation, grant.until).Scan(&id); err != nil || id != operation {
		return errors.Join(errExpansionHeld, err)
	}
	// The authenticated observation can change while the targets are staged.
	sample := w.runtime.latest.Load()
	if live, err := sample.verifiedGrant(w.origin, false); err != nil || !sample.pairReady || !live.coversGrant(grant, time.Now()) || ctx.Err() != nil {
		return errExpansionHeld
	}
	// The first durable reservation or unknown commit outcome transfers
	// responsibility to reconciliation. It never authorizes another enqueue.
	if !w.runtime.latest.CompareAndSwap(sample, &expansionSample{until: time.Now()}) {
		return errExpansionHeld
	}
	return commitExpansion(tx)
}
