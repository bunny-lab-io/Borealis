package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
)

const automaticDispatchWithdrawn = "automatic_dispatch_withdrawn"

func automaticDrainReason(operation string) string { return "automatic_recovery:" + operation }

// The SQL dispatch fence is a separate decision from incident detection. It
// needs a fresh original-cohort observation even after controller restart.
// Existing work keeps its generation and charge. The global operation slot
// stays available for an explicitly fenced replacement of an offline member.
func (c *clusterController) reconcileAutomaticIsolation(parent context.Context, runner *kubernetesClusterStepRunner, suspect string) error {
	if err := c.closeRecoveredObservation(parent, runner, suspect); err != nil || suspect == "" {
		return err
	}
	if err := c.recordAutomaticIsolation(parent, runner, suspect); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, clusterControllerLeaseAcquireTimeout)
	defer cancel()
	var id string
	err := c.store.db.QueryRowContext(ctx, `SELECT o.id FROM engine.cluster_operations o JOIN engine.cluster_state c ON c.id=1
		WHERE o.kind='node_maintenance' AND o.target_node_id=$1 AND o.state='waiting' AND o.current_step=$2
		AND o.payload_json::jsonb#>>'{automatic_recovery,cluster_id}'=c.cluster_id
		AND o.payload_json::jsonb#>>'{automatic_recovery,admission_operation_id}'=c.config_json::jsonb->>'current_admission_operation_id'
		AND EXISTS(SELECT 1 FROM engine.cluster_operation_events e WHERE e.operation_id=o.id AND e.cluster_id=c.cluster_id
			AND e.event_type='automatic_recovery_observation_started' AND e.details_json::jsonb ? 'ready_peer_ids')`, suspect, clusterAutomaticRecoveryStep).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	before, err := readClusterAutomaticRecoveryRow(ctx, c.store.db, id)
	if err != nil {
		return err
	}
	s, _, err := readClusterAutomaticRecoverySnapshot(ctx, c.store.db, c.holder)
	r := before.Record
	if err != nil || r.Version != 2 || r.NodeID != suspect || r.AdmissionID != s.AdmissionID || r.ClusterID != s.ClusterID {
		return errClusterConflict
	}
	members, err := readAutomaticRecoveryAdmittedNodes(ctx, c.store.db, s, c.holder)
	if err != nil {
		return err
	}
	health, err := observeOriginalIsolation(ctx, runner, clusterNodeByID(s.Nodes, suspect), members)
	if err != nil {
		return err
	}
	if health.NodeUID != r.NodeUID || health.NodeName != r.NodeName || r.KubeSystemUID != members[0].KubeSystemUID {
		return errClusterConflict
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockClusterAutomaticRecovery(ctx, tx, id); err != nil {
		return err
	}
	current, now, err := readClusterAutomaticRecoverySnapshot(ctx, tx, c.holder)
	if err != nil || !reflect.DeepEqual(current, s) {
		return fmt.Errorf("cluster changed during automatic maintenance entry: %w", errClusterConflict)
	}
	admitted, err := readAutomaticRecoveryAdmittedNodes(ctx, tx, current, c.holder)
	if err != nil || !reflect.DeepEqual(admitted, members) {
		return errClusterConflict
	}
	row, err := readClusterAutomaticRecoveryRow(ctx, tx, id)
	if err != nil || row != before {
		return errClusterConflict
	}
	if _, err = tx.ExecContext(ctx, `UPDATE engine.cluster_nodes SET application_state='drained',drain_reason=$2,updated_at=$3 WHERE id=$1`, r.NodeID, automaticDrainReason(id), now); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE engine.cluster_state SET status='Degraded Quorum',updated_at=$1 WHERE id=1`, now); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET current_step=$2,updated_at=$3 WHERE id=$1`, id, automaticDispatchWithdrawn, now); err != nil {
		return err
	}
	details := map[string]any{"node_id": r.NodeID, "node_uid": r.NodeUID, "admission_id": s.AdmissionID, "attempt": r.Attempt, "controller": c.holder, "ready_peer_ids": health.ReadyPeerIDs, "recovery_deadline": r.RecoveryDeadline, "host_action_dispatched": false}
	if err = insertClusterEvent(ctx, tx, id, "", s.ClusterID, automaticDispatchWithdrawn, "waiting", "New site-worker work is fenced on this Engine. Existing operation ownership is retained.", details, now); err != nil {
		return err
	}
	if err = checkClusterAutomaticRecoveryLease(ctx, tx, c.holder); err != nil {
		return err
	}
	return tx.Commit()
}

// A short outage can end between detection and maintenance entry. Close only
// the untouched original observation so the next member can report an outage.
func (c *clusterController) closeRecoveredObservation(parent context.Context, runner *kubernetesClusterStepRunner, suspect string) error {
	ctx, cancel := context.WithTimeout(parent, clusterControllerLeaseAcquireTimeout)
	defer cancel()
	var id string
	err := c.store.db.QueryRowContext(ctx, `SELECT o.id FROM engine.cluster_state c JOIN engine.cluster_operations o
		ON o.payload_json::jsonb#>>'{automatic_recovery,admission_operation_id}'=c.config_json::jsonb->>'current_admission_operation_id'
		WHERE c.id=1 AND o.kind='node_maintenance' AND o.state='waiting' AND o.current_step=$1 AND o.target_node_id<>$2
		AND o.payload_json::jsonb#>>'{automatic_recovery,cluster_id}'=c.cluster_id
		AND EXISTS(SELECT 1 FROM engine.cluster_operation_events e WHERE e.operation_id=o.id AND e.cluster_id=c.cluster_id
			AND e.event_type='automatic_recovery_observation_started' AND e.details_json::jsonb ? 'ready_peer_ids')`, clusterAutomaticRecoveryStep, suspect).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	before, err := readClusterAutomaticRecoveryRow(ctx, c.store.db, id)
	if err != nil {
		return err
	}
	r := before.Record
	s, _, err := readClusterAutomaticRecoverySnapshot(ctx, c.store.db, c.holder)
	if err != nil || r.Version != 2 || r.AdmissionID != s.AdmissionID || r.ClusterID != s.ClusterID {
		return errClusterConflict
	}
	member, err := readAutomaticRecoveryAdmittedNode(ctx, c.store.db, s, r.NodeID, c.holder)
	if err != nil || member.NodeUID != r.NodeUID || member.KubeSystemUID != r.KubeSystemUID || runner == nil || runner.kube == nil || runner.kube.httpClient == nil || runner.controllerHolder != c.holder {
		return errClusterConflict
	}
	kube, bodies := scopedRecoveryKubeReader(runner.kube)
	h, err := readClusterAutomaticRecoveryNodeHealth(ctx, kube.getClusterAutomaticRecoveryJSON, member)
	if err != nil || !bodies.clean() {
		return errClusterConflict
	}
	if !h.Node {
		return nil
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockClusterAutomaticRecovery(ctx, tx, id); err != nil {
		return err
	}
	current, now, err := readClusterAutomaticRecoverySnapshot(ctx, tx, c.holder)
	if err != nil || !reflect.DeepEqual(current, s) {
		return errClusterConflict
	}
	row, err := readClusterAutomaticRecoveryRow(ctx, tx, id)
	if err != nil || row != before {
		return errClusterConflict
	}
	b, err := readAutomaticRecoveryAdmittedNode(ctx, tx, current, r.NodeID, c.holder)
	if err != nil || b != member {
		return errClusterConflict
	}
	if _, err = tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET state='cancelled',finished_at=$2,updated_at=$2 WHERE id=$1`, id, now); err != nil {
		return err
	}
	if err = insertClusterEvent(ctx, tx, id, "", r.ClusterID, "automatic_observation_closed", "cancelled", "The original Engine recovered before maintenance started.", automaticRecoveryEventDetails(r), now); err != nil {
		return err
	}
	if err = checkClusterAutomaticRecoveryLease(ctx, tx, c.holder); err != nil {
		return err
	}
	return tx.Commit()
}
