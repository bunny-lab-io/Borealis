package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Earlier coarse reservations and any containment require independent
// reconciliation. Only the new per-action protocol can resume an interrupted
// activation. The synchronous runner can have at most one pending charge.
func readPreparedJobs(ctx context.Context, tx *sql.Tx, cluster string, owner operationOwner) (bool, nativeJobHistory, *nativeJobObservation, error) {
	var started int
	var unsafe bool
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FILTER(WHERE event_type='ssh_pair_workloads_started'),
 COALESCE(bool_or(event_type='ssh_pair_containment' OR details_json::jsonb->>'native_receipts' IS DISTINCT FROM 'true'
 OR details_json::jsonb->>'attempt' IS DISTINCT FROM $3::bigint::text),false)
 FROM engine.cluster_operation_events WHERE operation_id=$1 AND cluster_id=$2
 AND event_type IN ('ssh_pair_workloads_started','ssh_pair_containment')`, owner.ID, cluster, owner.Attempt).Scan(&started, &unsafe); err != nil || unsafe || started > 1 {
		return false, nil, nil, errors.Join(errExpansionHeld, err)
	}
	jobs, err := readNativeJobs(ctx, tx, cluster, owner.ID, "")
	if err != nil || len(jobs) > 0 && started != 1 {
		return false, nil, nil, errors.Join(errExpansionHeld, err)
	}
	var pending *nativeJobObservation
	for _, job := range jobs {
		if job.Charge.Phase != "apply_membership" || !job.Charge.permits(owner) || job.Result == "failed" || job.Charge.StartBefore <= 0 {
			return false, nil, nil, errExpansionHeld
		}
		if job.Result == "" {
			if pending != nil {
				return false, nil, nil, errExpansionHeld
			}
			pending = &job
		}
	}
	return started == 1, jobs, pending, nil
}

func (m *protectedMembership) completed(step string) bool {
	if m == nil {
		return false
	}
	job := clusterActionJobName(m.owner.ID, fmt.Sprintf("attempt:%d:%s", m.owner.Attempt, step))
	return m.prior[job].Result == "complete"
}

// Build the original immutable request, including its historical StartBefore,
// only for comparison. The new owner cannot send it.
func boundPreparedJob(owner operationOwner, a clusterSSHPreparedAuthority, req clusterbootstrap.PreparedAdmissionRequest, manifest map[string]any, old nativeJobObservation) (nativeJobObservation, error) {
	approval, err := clusterSSHPreparationDigest(a.authorization)
	if err != nil || req.Validate() != nil || a.authorization.Version != 2 {
		return nativeJobObservation{}, errExpansionHeld
	}
	if old.Charge.Job != "" {
		req.StartBefore = old.Charge.StartBefore
		encoded, err := clusterbootstrap.EncodePreparedAdmissionRequest(req)
		if err != nil {
			return nativeJobObservation{}, err
		}
		spec := clusterSSHStorageMap(clusterSSHStorageMap(clusterSSHStorageMap(manifest, "spec"), "template"), "spec")
		anySlice(spec["containers"])[0].(map[string]any)["args"] = []string{"client", "--verb", clusterbootstrap.PreparedAdmissionVerb, "--prepared-admission", encoded}
	}
	charge := nativeJobCharge{Cluster: a.queue.ClusterID, Phase: "apply_membership", Owner: owner, Node: req.Expected.Target.TargetID,
		NodeUID: req.Receipt.Node.NodeUID, Action: req.Action, StartBefore: req.StartBefore, Approval: approval}
	if err = charge.bind(manifest, old); err != nil {
		return nativeJobObservation{}, err
	}
	old.Charge = charge
	return old, nil
}

func (b protectedPair) recoverPreparedJob(ctx context.Context, o nativeJobObservation) error {
	c, a := o.Charge, b.binding.authority
	op := b.binding.operation
	if c.Job != clusterActionJobName(op.ID, fmt.Sprintf("attempt:%d:%s", op.Attempt, c.Step)) {
		return errExpansionHeld
	}
	for _, target := range a.receipt.Targets {
		if target.TargetID != c.Node || target.Prejoin == nil {
			continue
		}
		req := clusterbootstrap.PreparedAdmissionRequest{Version: 1, Action: c.Action, StartBefore: c.StartBefore, RequireMemberBoot: true, Expected: target.Prejoin.Expected, Receipt: target.Prejoin.Receipt}
		manifest := clusterActionJobManifest(c.Job, "borealis", req.Receipt.Node.Hostname, clusterOperationActionImage(op, b.actionImage), nil, op.ID, c.Step)
		configureClusterSSHPreparedAdmissionJob(manifest)
		if _, err := boundPreparedJob(b.w.proof.operation, a, req, manifest, o); err != nil {
			return err
		}
		var job map[string]any
		if err := b.kube.getJSON(ctx, "/apis/batch/v1/namespaces/borealis/jobs/"+c.Job, &job); err != nil {
			return errors.Join(errExpansionHeld, err)
		}
		if !resourceConditionTrue(job, "Complete") && !resourceConditionTrue(job, "Failed") {
			return errExpansionHeld
		}
		return o.observe(ctx, b.kube, b.db, b.w.proof.operation, job, manifest)
	}
	return errExpansionHeld
}

func (m *protectedMembership) chargePrepared(ctx context.Context, db *sql.DB, req clusterbootstrap.PreparedAdmissionRequest, manifest map[string]any) (nativeJobObservation, error) {
	name := cleanText(nestedMap(manifest, "metadata")["name"])
	old := m.prior[name]
	observed, err := boundPreparedJob(m.owner, m.binding.authority, req, manifest, old)
	if err != nil {
		return observed, err
	}
	if old.Charge.Job != "" {
		return observed, old.result()
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return observed, err
	}
	defer tx.Rollback()
	now, err := m.binding.lockForExpansion(ctx, tx, m.origin)
	if err != nil {
		return observed, err
	}
	if err = observed.Charge.issue(ctx, tx, "ssh_pair_native", now); err != nil {
		return observed, err
	}
	if _, err = m.binding.clock(ctx, tx, "apply_membership", 0); err != nil {
		return observed, err
	}
	return observed, commitExpansion(tx)
}

// A compensation can supersede earlier successful effects. Fence restart
// durably before any such mutation, including loss of cleanup acknowledgement.
func (m *protectedMembership) holdContainment(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id string
	if err = tx.QueryRowContext(ctx, `SELECT id FROM engine.cluster_operations WHERE id=$1 AND attempt=$2 AND state='running'
 AND current_step='apply_membership' AND payload_json=$3 FOR UPDATE`, m.owner.ID, m.owner.Attempt, m.binding.authority.payload).Scan(&id); err != nil {
		return err
	}
	if err = insertClusterEvent(ctx, tx, m.owner.ID, "", m.origin.Installation, "ssh_pair_containment", "running", "Prepared pair containment requires reconciliation.",
		map[string]any{"attempt": m.owner.Attempt, "holder": m.owner.Holder, "generation": m.owner.Generation}, time.Now().Unix()); err != nil {
		return err
	}
	return commitExpansion(tx)
}
