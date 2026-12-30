package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"
)

// Only the prepared admission runner gets this short-lived binding. Never
// install its control pool in the ordinary API, controller or background loop.
type protectedMembership struct {
	owner   operationOwner
	origin  expansionFence
	check   func(context.Context) error
	project func(context.Context, clusterMemberBootPlan) error
}

func (c *clusterController) currentMembership() *protectedMembership {
	if r, ok := c.runner.(*kubernetesClusterStepRunner); ok && r != nil && r.protected != nil {
		return r.membership
	}
	return nil
}

// Require live durable protection, both target receipts, current SQL authority,
// effect settlement and the same witnessed lineage, even after a long soak.
func (b protectedPair) aligned(parent context.Context) error {
	ctx, cancel := context.WithTimeout(parent, clusterControllerLeaseAcquireTimeout)
	defer cancel()
	timeline, until, err := b.resumeWindow(ctx)
	if err != nil {
		return err
	}
	ctx, stop := context.WithDeadline(ctx, until)
	defer stop()
	w := b.w
	tx, err := w.begin(ctx, b.db, true)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	o, err := w.observe(ctx, tx)
	if err != nil {
		return err
	}
	g, now, err := w.checkPairObservation(ctx, tx, o, b.executor)
	if err != nil || g.current != nil || g.primary.timeline != timeline || g.next(w.proof, w.origin, now) != "complete" ||
		!w.appliedExpansion(o) || !now.Before(until) {
		return errors.Join(errExpansionHeld, err)
	}
	if err = settledExpansionIntents(ctx, tx, w.origin.Installation); err != nil {
		return err
	}
	if err = settledExpansionEffects(ctx, tx, w.origin.Installation); err != nil {
		return err
	}
	if err = tx.Rollback(); err != nil || ctx.Err() != nil || !time.Now().Before(g.until) {
		return errors.Join(errExpansionHeld, err)
	}
	return nil
}

func (c *clusterController) resumeProtectedMembership(ctx context.Context, op clusterControllerOperation, b protectedPair) error {
	r, ok := c.runner.(*kubernetesClusterStepRunner)
	if !ok || r == nil || r.protected == nil || r.kube == nil || r.kube.httpClient == nil ||
		r.controllerHolder != c.holder || c.holder != b.w.proof.operation.Holder ||
		op.ID != b.w.proof.operation.ID || op.Attempt != b.w.proof.operation.Attempt ||
		op.State != "running" || op.Kind != "ssh_onboarding" || op.Payload["require_member_boot"] != true ||
		!textInSet(op.CurrentStep, clusterSSHPreparationOperationStep, "apply_membership", "verify_quorum", clusterActivateMemberBoot) {
		return errExpansionHeld
	}
	check := b.aligned
	if op.CurrentStep == clusterSSHPreparationOperationStep {
		if op.Payload["ssh_preparation"] == nil || b.executor != c.holder {
			return errExpansionHeld
		}
		check = b.beforeReservation
	}
	if err := check(ctx); err != nil {
		return err
	}
	// No competing grant or ordinary lease renewal. The caller's lease guard
	// owns cancellation for this scoped copy and the underlying SQL lease.
	next := &clusterController{holder: c.holder, now: c.now, store: &postgresOperatorStore{db: b.db}}
	jobs, kube, client := *r, *r.kube, *r.kube.httpClient
	jobs.db = b.db
	jobs.recordOperationSoak = next.recordOperationSoak
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	client.Transport = clusterSSHPreparedAdmissionHTTP{transport, check}
	kube.httpClient = &client
	jobs.kube = &kube
	b.kube = jobs.kube
	jobs.membership = &protectedMembership{owner: b.w.proof.operation, origin: b.w.origin, check: check, project: b.projectAdmitted}
	next.runner = &jobs
	if op.CurrentStep == clusterActivateMemberBoot {
		return next.activateAdmittedMemberBoot(ctx, op)
	}
	return next.runSSHPreparedAdmissionParent(ctx, op)
}

// The initial operation is not yet reserved. Only the settled prepared
// quorum proof may run here, never a membership or database mutation.
func (b protectedPair) beforeReservation(ctx context.Context) error {
	timeline, until, err := b.resumeWindow(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	w := b.w
	tx, err := w.begin(ctx, b.db, true)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	o, err := w.observe(ctx, tx)
	if err != nil {
		return err
	}
	g := o.gate
	f, ok := readExpansionClosure(o.cluster, o.database, w.origin)
	if !ok || f != w.origin || g.current != nil || g.pending != nil || !g.settled || g.primary.timeline != timeline ||
		!sourceJSONEqual(nestedMap(o.database, "spec")["instances"], 1) || !g.controls(w.proof, w.origin, time.Now()) {
		return errExpansionHeld
	}
	row, err := readExpansionSQL(ctx, tx, w.origin, g.primary, g.owner.Holder)
	if err != nil || row.idle || row.active != 1 || row.desired != 1 || row.receipt != expansionWire(w.origin) || !row.now.Before(g.until) || !time.Now().Before(until) {
		return errors.Join(errExpansionHeld, err)
	}
	return ctx.Err()
}

// A previous native submission cannot be disproved by a 404 after Job
// expiry. This event can only veto replay. The existing locked transition
// to verify_quorum records completion of every action and soak together.
func pendingProtectedAdmission(ctx context.Context, tx *sql.Tx, id string) error {
	var attempted bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM engine.cluster_operation_events
 WHERE operation_id=$1 AND event_type='ssh_pair_workloads_started')`, id).Scan(&attempted); err != nil || attempted {
		return errors.Join(errExpansionHeld, errors.New("reconcile the prepared pair's original native actions before resuming"), err)
	}
	return nil
}

func (m protectedMembership) startWorkloads(ctx context.Context, db *sql.DB, op clusterControllerOperation, a clusterSSHPreparedAuthority, holder string) error {
	if op.CurrentStep != "apply_membership" || op.ID != m.owner.ID || op.Attempt != m.owner.Attempt || m.owner.Holder != holder || m.owner.Generation <= 0 || m.check == nil {
		return errExpansionHeld
	}
	b, err := readClusterSSHPreparedStoreBinding(ctx, db, a, op, holder)
	if err != nil {
		return err
	}
	b.requiredMarker = clusterSSHPreparedAdmissionRunning
	if err = m.check(ctx); err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = b.lockForExpansion(ctx, tx, m.origin); err != nil {
		return err
	}
	if err = pendingProtectedAdmission(ctx, tx, op.ID); err != nil {
		return err
	}
	now, err := b.clock(ctx, tx, op.CurrentStep, 0)
	if err != nil {
		return err
	}
	if err = insertClusterEvent(ctx, tx, op.ID, "", m.origin.Installation, "ssh_pair_workloads_started", "running", "The approved pair is entering native workload activation and soak.", map[string]any{
		"attempt": op.Attempt, "generation": m.owner.Generation, "holder": holder, "step": op.CurrentStep,
	}, now); err != nil {
		return err
	}
	return commitExpansion(tx)
}
