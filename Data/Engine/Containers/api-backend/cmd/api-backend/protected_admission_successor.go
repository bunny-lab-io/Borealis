package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"time"
)

// The lease owner and the approved inspection owner may differ. Parse the
// original preparation under its recorded executor, never under a replacement
// supplied by the caller. A subsequent transaction verifies the live owner.
func preparedExecutor(payload string) string {
	var p struct {
		Approval clusterSSHPreparationAuthorization `json:"ssh_preparation_authorization"`
	}
	if len(payload) > 256<<10 || json.Unmarshal([]byte(payload), &p) != nil || p.Approval.ControllerHolder == "" {
		return ""
	}
	return pairExecutionHolder(p.Approval.ControllerHolder, payload)
}

// Target generations are immutable past preparation. Their maximum and the
// latest effect/continuation form a lower bound, never a grant issuer.
func (b protectedPair) priorGeneration(ctx context.Context, tx *sql.Tx) (int64, error) {
	var n int64
	op := b.w.proof.operation
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(max((details_json::jsonb->>'generation')::bigint),0)
 FROM engine.cluster_operation_events WHERE operation_id=$1 AND cluster_id=$2
 AND event_type IN ('expansion_mutation','ssh_pair_continued') AND (details_json::jsonb->>'attempt')::bigint=$3`, op.ID, b.w.origin.Installation, op.Attempt).Scan(&n)
	if err != nil {
		return 0, err
	}
	for _, t := range b.binding.authority.receipt.Targets {
		n = max(n, t.Generation)
	}
	if n <= 0 {
		return 0, errExpansionHeld
	}
	return n, nil
}

// Called only under the current controller lease, original prepared binding
// and exclusive SQL drain lock, after target-specific readback/invalidation.
// Keep the original authorization, target receipts and preparation deadline.
func (b protectedPair) continuePair(ctx context.Context, tx *sql.Tx, now time.Time) error {
	a := b.binding.authority
	owner := b.w.proof.operation
	mapping, ok := automaticPair(a.payload)
	if !ok {
		var p struct {
			Auto         json.RawMessage                   `json:"ssh_pair_auto"`
			Confirmation clusterSSHPreparationConfirmation `json:"ssh_preparation_confirmation"`
		}
		if json.Unmarshal([]byte(a.payload), &p) != nil || len(p.Auto) != 0 || pairRecoveryOffset(a.payload) != 0 ||
			p.Confirmation.ConfirmedAt <= 0 || p.Confirmation.ConfirmedAt > now.Unix() {
			return errExpansionHeld
		}
		mapping.After = p.Confirmation.ConfirmedAt
	}
	if b.executor == "" || owner.Holder == b.executor || mapping.After > now.Unix() || owner.Holder != b.binding.holder {
		return errExpansionHeld
	}
	mapping.Controller = owner.Holder
	var next string
	if err := tx.QueryRowContext(ctx, `UPDATE engine.cluster_operations SET payload_json=jsonb_set(payload_json::jsonb,'{ssh_pair_auto}',$1::jsonb)::text,updated_at=$2
 WHERE id=$3 AND payload_json=$4 AND current_step=$5 AND state='running' AND attempt=$6 RETURNING payload_json`, marshalClusterJSON(mapping), now.Unix(), owner.ID, a.payload, b.binding.operation.CurrentStep, owner.Attempt).Scan(&next); err != nil {
		return err
	}
	// Only the established automatic-pair mapping is eligible. Revalidate
	// signed content and all targets before the transaction can commit.
	if parsed, valid := automaticPair(next); !valid || parsed != mapping {
		return errExpansionHeld
	}
	if _, err := parseClusterSSHPreparedAuthority(next, a.baseline, a.queue, b.binding.operation, owner.Holder); err != nil {
		return errors.Join(errExpansionHeld, err)
	}
	if err := recordPairContinuation(ctx, tx, owner, b.w.origin.Installation, b.executor, b.binding.operation.CurrentStep, now.Unix()); err != nil {
		return err
	}
	b.binding.authority.payload = next
	if _, err := b.binding.clock(ctx, tx, b.binding.operation.CurrentStep, 0); err != nil {
		return err
	}
	return commitExpansion(tx)
}

// A previously admitted pair cannot be reassigned merely by changing the
// lease holder. Its immutable boot decision and live verified generation are
// both required. Historical generations can veto, never issue, execution.
func (m protectedMembership) checkBootOwner(ctx context.Context, tx *sql.Tx, op clusterControllerOperation, holder string) error {
	if m.owner.Holder != holder || m.owner.ID != op.ID || m.owner.Attempt != op.Attempt || m.owner.Generation <= 0 {
		return errExpansionHeld
	}
	var previous string
	var generation int64
	err := tx.QueryRowContext(ctx, `SELECT details_json::jsonb->>'holder',(details_json::jsonb->>'generation')::bigint
 FROM engine.cluster_operation_events WHERE operation_id=$1 AND cluster_id=$2 AND details_json::jsonb->>'attempt'=$3::bigint::text
 AND event_type IN ('ssh_pair_workloads_started','ssh_pair_continued','member_boot_requested','member_boot_enabled','member_boot_unconfirmed')
 ORDER BY id DESC LIMIT 1`, op.ID, m.origin.Installation, op.Attempt).Scan(&previous, &generation)
	if err != nil || previous == "" || generation <= 0 || m.owner.Generation < generation || previous != holder && m.owner.Generation == generation {
		return errors.Join(errExpansionHeld, err)
	}
	return nil
}

// Use the original decision and locks to journal an attempted Job. A lost
// response can be reconciled from the exact Job or a committed node receipt.
// TTL expiry cannot turn an unknown outcome into permission to submit again.
func (c *clusterController) reserveProtectedBoot(ctx context.Context, op clusterControllerOperation, receipt clusterMemberBootPlan, member clusterSSHAdmittedMember, charge nativeJobCharge, m protectedMembership) error {
	if m.check == nil || m.check(ctx) != nil {
		return errExpansionHeld
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, confirmed, err := c.readAdmittedBootAuthority(ctx, tx, op)
	if err != nil || !reflect.DeepEqual(current, receipt) || confirmed[member.NodeID] {
		return errors.Join(errExpansionHeld, err)
	}
	var pending bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='member_boot_requested' AND details_json::jsonb->>'node_id'=$2)`, op.ID, member.NodeID).Scan(&pending)
	if err != nil || pending {
		return errors.Join(errExpansionHeld, err)
	}
	if charge.Owner != m.owner || charge.Cluster != current.ClusterID || charge.Node != member.NodeID || charge.NodeUID != member.NodeUID || charge.Approval != current.PayloadSHA256 {
		return errExpansionHeld
	}
	if err = charge.issue(ctx, tx, "member_boot_requested", c.now().Unix()); err != nil {
		return err
	}
	if err = c.checkMemberBootLease(ctx, tx); err != nil {
		return err
	}
	return commitExpansion(tx)
}

func recordPairContinuation(ctx context.Context, tx *sql.Tx, owner operationOwner, cluster, previous, step string, now int64) error {
	details := map[string]any{"attempt": owner.Attempt, "generation": owner.Generation, "previous_holder": previous, "holder": owner.Holder, "step": step}
	return insertClusterEvent(ctx, tx, owner.ID, "", cluster, "ssh_pair_continued", "running", "Reconciled the original paired operation under its fenced successor.", details, now)
}
