package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// One protected admission tick. The ordinary controller owns membership and
// lease renewal. Never run the old count-only path for a protected pair.
// A receipt in cluster_operation_events is evidence of intent, not a grant.
type protectedPair struct {
	w           expansionWriter
	kube        *kubernetesAPIClient
	db          *sql.DB
	binding     clusterSSHPreparedStoreBinding
	executor    string
	actionImage string
	resume      func(context.Context) (topologyEvidence, error)
}

func (c *clusterController) protectedPair(ctx context.Context, op clusterControllerOperation, w expansionWriter) (protectedPair, error) {
	var none protectedPair
	if c == nil || c.startup == nil || c.startup.pendingDB == nil {
		return none, errExpansionHeld
	}
	db := c.startup.pendingDB
	r, ok := c.runner.(*kubernetesClusterStepRunner)
	if !ok || r == nil || r.kube == nil || c.store == nil || c.store.db == nil || w.runtime == nil || w.observe == nil || w.witness == nil ||
		c.holder == "" || c.holder != w.proof.operation.Holder || op.ID != w.proof.operation.ID || op.Attempt != w.proof.operation.Attempt ||
		op.Kind != "ssh_onboarding" || !(op.CurrentStep == "apply_membership" || op.CurrentStep == "verify_quorum") || op.State != "running" {
		return none, errExpansionHeld
	}
	var payload string
	var baseline clusterbootstrap.Expected
	if err := db.QueryRowContext(ctx, `SELECT o.payload_json,c.baseline_release,c.baseline_sha FROM engine.cluster_operations o,engine.cluster_state c
  WHERE o.id=$1 AND octet_length(o.payload_json)<=262144 AND c.id=1 AND c.active_operation_id=o.id`, op.ID).Scan(&payload, &baseline.Release, &baseline.SourceSHA); err != nil {
		return none, err
	}
	q, err := readClusterSSHExpansionSource(ctx, db, w.origin, op.ID)
	if err != nil {
		return none, err
	}
	executor := preparedExecutor(payload)
	a, err := parseClusterSSHPreparedAuthority(payload, clusterBaselineExpected(baseline.Release, baseline.SourceSHA), q, op, executor)
	if err != nil || a.authorization.Version != 2 {
		return none, errors.Join(errExpansionHeld, err)
	}
	b, err := readClusterSSHPreparedStoreBinding(ctx, db, a, op, executor)
	if err != nil || len(b.targets) != 2 || a.queue.ClusterID != w.origin.Installation {
		return none, errors.Join(errExpansionHeld, err)
	}
	b.holder = c.holder
	if op.CurrentStep == "apply_membership" {
		b.requiredMarker = clusterSSHPreparedAdmissionRunning
	}
	return protectedPair{w: w, kube: r.kube, db: db, binding: b, executor: executor, actionImage: r.actionImage, resume: c.startup.resume}, nil
}

// Only the existing locked operation can append the next receipt. A previous
// attempt with an outstanding send blocks this one, even after cancellation.
func readProtectedIntent(ctx context.Context, tx *sql.Tx, f expansionFence, op operationOwner) (*expansionMutation, error) {
	var state, raw string
	err := tx.QueryRowContext(ctx, `SELECT state,details_json::jsonb->>'intent' FROM engine.cluster_operation_events
 WHERE cluster_id=$1 AND operation_id=$2 AND event_type='expansion_mutation' ORDER BY id DESC LIMIT 1`, f.Installation, op.ID).Scan(&state, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	var m expansionMutation
	if err != nil || len(raw) > 4096 || json.Unmarshal([]byte(raw), &m) != nil || expansionWire(m) != raw || m.Owner.ID != op.ID || !m.boundTo(f) ||
		m.Before == "" || m.Target.Revision == "" || m.Target.UID == "" || !m.validWALAction() || m.patch(false) == nil {
		return nil, errors.Join(errExpansionHeld, err)
	}
	switch state {
	case "applied", "invalidated":
		return nil, nil
	case "pending":
		if m.Owner.Attempt == op.Attempt {
			return &m, nil
		}
	}
	return nil, errExpansionHeld
}
func (b protectedPair) record(ctx context.Context, tx *sql.Tx, m expansionMutation, state string, now time.Time) error {
	if err := insertClusterEvent(ctx, tx, m.Owner.ID, "", m.From.Installation, "expansion_mutation", state,
		"Protected database expansion "+m.Action, map[string]any{"intent": expansionWire(m), "attempt": m.Owner.Attempt,
			"generation": m.Owner.Generation, "target": m.Target.UID}, now.Unix()); err != nil {
		return err
	}
	if _, err := b.binding.clock(ctx, tx, b.binding.operation.CurrentStep, 0); err != nil {
		return err
	}
	return commitExpansion(tx)
}

// A lease can be renewed while the setup key is locked or the recovery
// checkpoint is unavailable. Neither condition permits a pair mutation.
// Sample outside the single-connection control transaction, then bind that
// observation to the verified operation and the transaction's timeline.
func (b protectedPair) resumeWindow(ctx context.Context) (uint64, time.Time, error) {
	if b.resume == nil || ctx.Err() != nil {
		return 0, time.Time{}, errExpansionHeld
	}
	step := b.binding.operation.CurrentStep
	if step == "" {
		step = "apply_membership"
	}
	e, err := b.resume(ctx)
	f := b.w.origin
	if err != nil || ctx.Err() != nil || !e.State.Enabled || e.Seed.ClusterID != f.Installation ||
		e.Seed.OperationID != f.Operation || e.Database.ClusterUID != f.Database ||
		e.Database.SystemID != f.System || e.ProjectionUID != f.Projection || e.Database.Timeline == 0 ||
		e.CurrentOwner != b.w.proof.operation || e.Operation.Kind != "ssh_onboarding" ||
		e.Operation.CurrentStep != step || !projectTopology(e, time.Now()).CanResume {
		return 0, time.Time{}, errors.Join(errExpansionHeld, err)
	}
	until := e.ValidUntil
	if e.LeaseUntil.Before(until) {
		until = e.LeaseUntil
	}
	return e.Database.Timeline, until, nil
}

// A new intent can send once, in the creating call only. Every later tick,
// even after a lost COMMIT reply, is restricted to observation or conditional
// invalidation under a verified successor. A request timeout is not a denial.
func (b protectedPair) reconcile(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, clusterControllerLeaseAcquireTimeout)
	defer cancel()
	w := b.w
	if w.runtime == nil || b.kube == nil || w.witness == nil || b.binding.operation.ID != w.proof.operation.ID {
		return "hold", errExpansionHeld
	}
	w.runtime.revoke()
	timeline, until, blocked := b.resumeWindow(ctx)
	if blocked == nil {
		limited, stop := context.WithDeadline(ctx, until)
		defer stop()
		ctx = limited
	}
	var first *expansionMutation
	for {
		tx, err := w.begin(ctx, b.db, true)
		if err != nil {
			return "hold", err
		}
		defer tx.Rollback()
		if _, err = b.binding.lockForExpansion(ctx, tx, w.origin); err != nil {
			return "hold", err
		}
		m, err := readProtectedIntent(ctx, tx, w.origin, w.proof.operation)
		if err != nil {
			return "hold", err
		}
		o, err := w.observe(ctx, tx)
		if err != nil {
			return "observe", err
		}
		w.readPolicyWAL(o)
		g, now, err := w.checkPairObservation(ctx, tx, o, b.executor)
		if err != nil || g.current != nil || !g.settled || g.pending != nil && (m == nil || *g.pending != *m) {
			return "hold", errors.Join(errExpansionHeld, err)
		}
		// Preserve independent observation while held, including any lost
		// reply. Defer all writes, including intent receipts, until eligible.
		if blocked != nil || timeline != g.primary.timeline || !now.Before(until) {
			return "observe", errors.Join(errExpansionHeld, blocked)
		}
		prior, err := b.priorGeneration(ctx, tx)
		successor := b.executor != g.owner.Holder
		if err != nil || g.owner.Generation < prior || successor && g.owner.Generation == prior {
			return "hold", errors.Join(errExpansionHeld, errors.New("controller claim generation does not fence the previous prepared execution"), err)
		}
		g.pending = m
		if m != nil {
			obj := o.cluster
			if m.Action == "protect replicas" {
				obj = o.database
			}
			if result := m.outcome(obj); result != "unresolved" {
				if err = b.record(ctx, tx, *m, result, now); err != nil {
					return "observe", err
				}
				return result, nil
			}
		}
		if first != nil && (m == nil || *m != *first) {
			return "hold", errExpansionHeld
		}
		if err := settledExpansionEffects(ctx, tx, w.origin.Installation); err != nil {
			return "hold", err
		}
		if m == nil {
			if err := settledExpansionIntents(ctx, tx, w.origin.Installation); err != nil {
				return "hold", err
			}
			if b.binding.operation.CurrentStep == "apply_membership" {
				_, _, pending, err := readPreparedJobs(ctx, tx, w.origin.Installation, g.owner)
				if err != nil {
					return "hold", err
				}
				if pending != nil {
					if err = tx.Rollback(); err != nil {
						return "hold", err
					}
					return "observe", b.recoverPreparedJob(ctx, *pending)
				}
			}
			if successor {
				return "continued", b.continuePair(ctx, tx, now)
			}
		}
		// Backup coverage is needed for the actual count/policy change,
		// never to close, observe a lost response or fence a stale send.
		var r expansionRead
		if (m == nil || first != nil && (m.Action == "protect replicas" || m.Action == checkpointWAL)) &&
			g.quorum == w.origin.transition(g.owner.ID, true) && g.sql == g.quorum && g.drained &&
			sourceJSONEqual(nestedMap(o.database, "spec")["instances"], 1) {
			r, err = w.checkpointRead(ctx, tx, g, o, first)
			if err != nil {
				return "hold", err
			}
		}
		if m == nil {
			step := g.next(w.proof, w.origin, now)
			if step == "drain and record SQL" || step == "prepare SQL for reopen" {
				if err = tx.Rollback(); err != nil {
					return "hold", err
				}
				receiptTimeline, expires, err := b.resumeWindow(ctx)
				if err != nil || receiptTimeline != g.primary.timeline {
					return "hold", errors.Join(errExpansionHeld, err)
				}
				receiptCtx, stop := context.WithDeadline(ctx, expires)
				defer stop()
				// Receipt takes its own exclusive lock. Revalidate both the original
				// pair and absence of an outstanding send under that same lock.
				observe := w.observe
				w.observe = func(ctx context.Context, tx *sql.Tx) (expansionObservation, error) {
					if _, err := b.binding.lockForExpansion(ctx, tx, w.origin); err != nil {
						return expansionObservation{}, err
					}
					p, err := readProtectedIntent(ctx, tx, w.origin, w.proof.operation)
					if p != nil || err != nil {
						return expansionObservation{}, errors.Join(errExpansionHeld, err)
					}
					if err := settledExpansionIntents(ctx, tx, w.origin.Installation); err != nil {
						return expansionObservation{}, err
					}
					observation, err := observe(ctx, tx)
					if err != nil || observation.gate.primary.timeline != receiptTimeline {
						return expansionObservation{}, errors.Join(errExpansionHeld, err)
					}
					return observation, nil
				}
				return step, w.receipt(receiptCtx, b.db, step == "prepare SQL for reopen")
			}
			next, ok := g.plan(w.proof, w.origin, r, o.cluster, o.database, now)
			if !ok {
				if step == "complete" && w.appliedExpansion(o) {
					return step, nil
				}
				if step == "observe" {
					return step, nil
				}
				return "hold", errExpansionHeld
			}
			if next.Before == "" || next.Target.Revision == "" {
				return "hold", errExpansionHeld
			}
			if err = b.record(ctx, tx, next, "pending", now); err != nil {
				return "observe", err
			}
			first = &next
			continue
		}
		if _, err = b.binding.clock(ctx, tx, b.binding.operation.CurrentStep, 0); err != nil {
			return "hold", err
		}
		if err = tx.Rollback(); err != nil {
			return "hold", err
		}
		b.w = w
		return b.submit(ctx, g, o, r, first)
	}
}

// Independent target CAS and strict readback. Do not trust a 2xx response
// as completion. A later tick records the actual outcome under the SQL lock.
func (b protectedPair) submit(ctx context.Context, g expansionGate, o expansionObservation, r expansionRead, first *expansionMutation) (string, error) {
	m := g.pending
	if m == nil || b.kube == nil || b.w.runtime == nil || !m.boundTo(b.w.origin) || g.current != nil || ctx.Err() != nil {
		return "hold", errExpansionHeld
	}
	// The SQL lock was released before network I/O. A restart, locked
	// setup or replacement since reservation must cancel even a first send.
	timeline, until, err := b.resumeWindow(ctx)
	if err != nil || timeline != g.primary.timeline {
		return "hold", errors.Join(errExpansionHeld, err)
	}
	if g.until.Before(until) {
		until = g.until
	}
	ctx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	path, obj := expansionProjection, o.cluster
	if m.Action == "protect replicas" {
		path, obj = clusterSSHStoragePostgresPath, o.database
	}
	var patch map[string]any
	if first != nil {
		if *first != *m || !m.validWALAction() || (m.Action == "protect replicas" && !b.w.recordedWAL(o, *m)) {
			return "hold", errExpansionHeld
		}
		patch = g.firstSubmission(b.w.proof, b.w.origin, r, o.cluster, o.database, time.Now())
	} else {
		patch = g.invalidate(b.w.proof, b.w.origin, obj, time.Now())
	}
	if patch == nil {
		return "observe", errExpansionHeld
	}
	b.w.runtime.revoke()
	var observed clusterNativeObservationObject
	if err := b.kube.protectedPatch(ctx, b.w.origin, path, patch, &observed); err != nil {
		return "observe", errors.Join(errExpansionCommit, err)
	}
	return "observe", nil
}

// Reach the in-flight operation even when the veto excludes ordinary SQL.
// The control connection is not available to ordinary maintenance or brokers.
// A historical proof without this exact active request cannot run a mutation.
func (c *clusterController) advanceProtectedPair(ctx context.Context) (bool, error) {
	r, ok := c.runner.(*kubernetesClusterStepRunner)
	if !ok || r == nil || r.protected == nil {
		return false, nil
	}
	w := *r.protected
	if w.runtime == nil || c.startup == nil || c.startup.pendingDB == nil {
		return true, errBootstrapPassive
	}
	if w.proof.operation.ID == "" && w.selectProof == nil {
		return false, nil
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, clusterControllerLeaseAcquireTimeout)
	defer cancel()
	var op clusterControllerOperation
	var payload string
	err := c.startup.pendingDB.QueryRowContext(ctx, `SELECT o.id,o.kind,o.state,o.current_step,o.attempt,CASE WHEN octet_length(o.payload_json)<=262144 THEN o.payload_json END
 FROM engine.cluster_state s JOIN engine.cluster_operations o ON o.id=s.active_operation_id
 WHERE s.id=1 AND s.cluster_id=$1 AND o.kind='ssh_onboarding'`, w.origin.Installation).Scan(&op.ID, &op.Kind, &op.State, &op.CurrentStep, &op.Attempt, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	w.runtime.revoke()
	if err != nil {
		return true, err
	}
	if w.selectProof != nil {
		w, err = w.selectProof(ctx, op.ID, op.Attempt)
		if err != nil {
			return true, err
		}
	}
	if op.ID != w.proof.operation.ID || op.Attempt != w.proof.operation.Attempt || w.proof.operation.Holder != c.holder {
		return true, errExpansionHeld
	}
	op.Payload = parseClusterJSON(payload)
	if pairInspection(op) {
		return true, c.advancePairInspection(ctx, r, w, op, payload)
	}
	if op.CurrentStep == clusterActivateMemberBoot || op.CurrentStep == clusterSSHPreparationOperationStep {
		b := protectedPair{w: w, kube: r.kube, db: c.startup.pendingDB, resume: c.startup.resume, executor: preparedExecutor(payload), binding: clusterSSHPreparedStoreBinding{operation: op, holder: c.holder}}
		return true, c.resumeProtectedMembership(parent, op, b)
	}
	b, err := c.protectedPair(ctx, op, w)
	if err != nil {
		return true, err
	}
	step, err := b.reconcile(ctx)
	if err != nil {
		return true, err
	}
	if step == "complete" {
		op.Payload = parseClusterJSON(b.binding.authority.payload)
		return true, c.resumeProtectedMembership(parent, op, b)
	}
	return true, nil
}

func (s *initialControllerStartup) keepCurrent(parent context.Context, renewed <-chan struct{}) func() {
	if s.refreshGrant == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		interval := clusterControllerLeaseRenewInterval / 2
		timer := time.NewTimer(interval)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			case <-renewed:
			}
			if ctx.Err() != nil {
				return
			}
			// Failure revokes the observation. The next renewal or bounded
			// tick can restore it only after rechecking the actual authority.
			if err := s.refresh(ctx); err != nil && ctx.Err() != nil {
				return
			}
			timer.Reset(interval)
		}
	}()
	return func() { cancel(); <-done }
}
