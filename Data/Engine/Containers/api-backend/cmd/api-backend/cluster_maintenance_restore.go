package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const maintenanceRestoreWithdrawal = "withdraw_failed_restore_roles"
const maintenanceRoleReceipt = "borealis.io/maintenance-role-operation"

func maintenanceRestoreTrial(op clusterControllerOperation) bool {
	if op.Kind != "node_maintenance" || cleanText(op.Payload["action"]) != "exit" || clusterStepNodeID(op.CurrentStep) != op.TargetNodeID {
		return false
	}
	action := strings.TrimPrefix(op.CurrentStep, "node:"+op.TargetNodeID+":")
	return textInSet(action, "restore_roles", "inspect_role_health", "minimum_role_soak")
}

type maintenanceRestoreState struct {
	nodeName, uid, failedStep, cause string
}

// A short operation transaction protects the exact member, attempt, checkpoint
// and controller. Native observations and label patches run outside it.
func currentMaintenanceRestore(ctx context.Context, db *sql.DB, holder string, op clusterControllerOperation, apply func(*sql.Tx, maintenanceRestoreState) error) error {
	if db == nil || holder == "" || !vipScopeUUID(op.ID) || !vipScopeUUID(op.TargetNodeID) || op.Attempt < 1 {
		return errClusterConflict
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockClusterAutomaticRecovery(ctx, tx, op.ID); err != nil {
		return err
	}
	var s maintenanceRestoreState
	err = tx.QueryRowContext(ctx, `SELECT n.node_name,
		COALESCE(o.payload_json::jsonb->>'maintenance_role_uid',''),
		COALESCE(o.payload_json::jsonb->>'failed_restore_step',''),COALESCE(o.error_text,'')
		FROM engine.cluster_state c JOIN engine.cluster_operations o ON o.id=c.active_operation_id
		JOIN engine.cluster_nodes n ON n.id=o.target_node_id
		WHERE c.id=1 AND c.enabled=1 AND c.hmr_state='inactive' AND o.id=$1 AND o.kind='node_maintenance'
		AND o.state='running' AND o.current_step=$2 AND o.attempt=$3 AND o.target_node_id=$4
		AND o.payload_json::jsonb->>'action'='exit' AND NOT(o.payload_json::jsonb ? 'automatic_recovery')
		AND n.membership_state='Active' AND n.application_state='drained'`, op.ID, op.CurrentStep, op.Attempt, op.TargetNodeID).Scan(&s.nodeName, &s.uid, &s.failedStep, &s.cause)
	if errors.Is(err, sql.ErrNoRows) {
		return errClusterConflict
	}
	if err != nil {
		return err
	}
	if expected := cleanText(op.Payload["maintenance_role_uid"]); expected != "" && expected != s.uid {
		return fmt.Errorf("%w: original maintenance Node UID changed", errClusterConflict)
	}
	if err = checkClusterAutomaticRecoveryLease(ctx, tx, holder); err != nil {
		return err
	}
	if err = apply(tx, s); err != nil {
		return err
	}
	if err = checkClusterAutomaticRecoveryLease(ctx, tx, holder); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *kubernetesClusterStepRunner) maintenanceRoleLabels(ctx context.Context, op clusterControllerOperation, node clusterControllerNode, eligible bool) error {
	if node.ID != op.TargetNodeID || !clusterControllerNodeRegex.MatchString(node.Name) ||
		(eligible && op.CurrentStep != "node:"+node.ID+":restore_roles") || (!eligible && op.CurrentStep != maintenanceRestoreWithdrawal) {
		return errClusterConflict
	}
	path := "/api/v1/nodes/" + node.Name
	var native map[string]any
	if err := r.kube.getJSON(ctx, path, &native); err != nil {
		return err
	}
	meta := nestedMap(native, "metadata")
	uid, version := cleanText(meta["uid"]), cleanText(meta["resourceVersion"])
	if cleanText(meta["name"]) != node.Name || !vipScopeUUID(uid) || version == "" || meta["deletionTimestamp"] != nil ||
		cleanText(nestedMap(meta, "labels")["borealis.io/application-state"]) != "drained" {
		return fmt.Errorf("%w: maintenance target requires its original drained Node", errClusterConflict)
	}
	if err := currentMaintenanceRestore(ctx, r.db, r.controllerHolder, op, func(tx *sql.Tx, s maintenanceRestoreState) error {
		if s.nodeName != node.Name || (s.uid != uid && (s.uid != "" || !eligible)) {
			return fmt.Errorf("%w: maintenance restore Node identity changed or is unavailable", errClusterConflict)
		}
		if s.uid == "" {
			_, err := tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET payload_json=jsonb_set(payload_json::jsonb,'{maintenance_role_uid}',to_jsonb($2::text))::text WHERE id=$1`, op.ID, uid)
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	// Withdrawing changes the operation receipt even if an earlier grant timed
	// out before reaching the API. Its old resourceVersion can no longer win.
	fence := fmt.Sprintf("%s/%d/withdrawn", op.ID, op.Attempt)
	receipt := fence
	if eligible {
		if cleanText(nestedMap(meta, "annotations")[maintenanceRoleReceipt]) == fence {
			return fmt.Errorf("%w: this maintenance attempt already withdrew roles", errClusterConflict)
		}
		receipt = fmt.Sprintf("%s/%d/granted", op.ID, op.Attempt)
	}
	labels := clusterRoleLabels(eligible)
	verified := func(metadata map[string]any) bool {
		if cleanText(metadata["name"]) != node.Name || cleanText(metadata["uid"]) != uid || metadata["deletionTimestamp"] != nil ||
			cleanText(nestedMap(metadata, "annotations")[maintenanceRoleReceipt]) != receipt ||
			cleanText(nestedMap(metadata, "labels")["borealis.io/application-state"]) != "drained" {
			return false
		}
		for key, value := range labels {
			if cleanText(nestedMap(metadata, "labels")[key]) != value {
				return false
			}
		}
		return true
	}
	if verified(meta) {
		return nil
	}
	patch := map[string]any{"metadata": map[string]any{"uid": uid, "resourceVersion": version, "labels": labels,
		"annotations": map[string]string{maintenanceRoleReceipt: receipt}}}
	var result map[string]any
	if err := r.kube.doJSON(ctx, http.MethodPatch, path, patch, "application/merge-patch+json", &result, 10*time.Second); err != nil {
		return err
	}
	if !verified(nestedMap(result, "metadata")) {
		return errors.New("maintenance role patch did not confirm the requested labels on the original Node")
	}
	return nil
}

func (c *clusterController) queueMaintenanceRestoreWithdrawal(ctx context.Context, op clusterControllerOperation, cause error) error {
	cause = maintenanceRestoreReportedError(cause)
	message := truncateClusterError(cause.Error(), 2048)
	err := currentMaintenanceRestore(ctx, c.store.db, c.holder, op, func(tx *sql.Tx, s maintenanceRestoreState) error {
		// This binary pins the native identity before dispatch. A temporary
		// failed read before that point can safely be observed again.
		if s.uid == "" && op.CurrentStep == "node:"+op.TargetNodeID+":restore_roles" {
			return cause
		}
		now := c.now().UTC().Unix()
		_, err := tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET current_step=$2,error_text=$3,
			payload_json=jsonb_set(payload_json::jsonb,'{failed_restore_step}',to_jsonb($4::text))::text,updated_at=$5 WHERE id=$1`,
			op.ID, maintenanceRestoreWithdrawal, message, op.CurrentStep, now)
		if err != nil {
			return err
		}
		return insertClusterEvent(ctx, tx, op.ID, "", "", "maintenance_role_withdrawal_pending", "running",
			"Maintenance restore failed. The controller is withdrawing role eligibility.", map[string]any{"step": op.CurrentStep, "attempt": op.Attempt, "error": message}, now)
	})
	return errors.Join(cause, err)
}

// API error bodies can echo rejected objects. The operation already records
// the exact restore step; retain the HTTP status without exporting the body.
func maintenanceRestoreReportedError(err error) error {
	var apiErr *kubernetesAPIError
	if errors.As(err, &apiErr) {
		return fmt.Errorf("maintenance restore Kubernetes request returned HTTP %d", apiErr.StatusCode)
	}
	return err
}

func (c *clusterController) withdrawFailedMaintenanceRestore(parent context.Context, op clusterControllerOperation) error {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	runner, ok := c.runner.(*kubernetesClusterStepRunner)
	if !ok || runner.kube == nil {
		return errors.New("maintenance role withdrawal requires the native controller")
	}
	nodes, err := c.activeNodes(ctx)
	if err != nil {
		return err
	}
	target := clusterNodeByID(nodes, op.TargetNodeID)
	if err := runner.maintenanceRoleLabels(ctx, op, target, false); err != nil {
		return fmt.Errorf("maintenance role withdrawal pending: %w", maintenanceRestoreReportedError(err))
	}
	if len(nodes) > 1 {
		var eligible []string
		for _, peer := range nodes {
			if peer.ID != target.ID && peer.ApplicationState == "active" {
				eligible = append(eligible, peer.Name)
			}
		}
		if len(eligible) == 0 {
			return errors.New("maintenance role withdrawal has no eligible surviving member")
		}
		if err := runner.waitVIPAndWireGuardOwnersAwayFrom(ctx, target.Name, eligible...); err != nil {
			return fmt.Errorf("maintenance role withdrawal awaiting surviving owner: %w", maintenanceRestoreReportedError(err))
		}
	}
	return currentMaintenanceRestore(ctx, c.store.db, c.holder, op, func(tx *sql.Tx, s maintenanceRestoreState) error {
		failed := op
		failed.CurrentStep = s.failedStep
		if !maintenanceRestoreTrial(failed) || s.nodeName != target.Name || !vipScopeUUID(s.uid) || s.cause == "" {
			return errClusterConflict
		}
		now := c.now().UTC().Unix()
		// Generic retry preserves the failed checkpoint. Rewind to preflight
		// after withdrawing roles so the next attempt repeats both readiness gates.
		if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET state='failed',current_step='preflight',
			payload_json=(payload_json::jsonb-'retry_resume_step')::text,finished_at=$2,updated_at=$2 WHERE id=$1`, op.ID, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_state SET status='Degraded Quorum',active_operation_id=NULL,updated_at=$1 WHERE id=1 AND active_operation_id=$2`, now, op.ID); err != nil {
			return err
		}
		return insertClusterEvent(ctx, tx, op.ID, "", "", "operation_failed", "failed", "Restore failed. Role eligibility was withdrawn and the member remains drained.",
			map[string]any{"step": s.failedStep, "attempt": op.Attempt, "error": s.cause, "node_id": target.ID}, now)
	})
}
