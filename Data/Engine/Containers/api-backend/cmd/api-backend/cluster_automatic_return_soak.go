package main

import (
	"context"
	"errors"
	"reflect"
	"time"
)

// Keep only uninterrupted observations from this process. A restart, lease
// loss, failed check or missed observation discards all elapsed time.
type automaticReturnSoak struct {
	incident, owner, pod string
	attempt              int64
	started, last        time.Time
}

func (w *automaticReturnSoak) observe(id, owner, pod string, attempt int64, now time.Time) (started, complete bool) {
	if w.incident != id || w.owner != owner || w.pod != pod || w.attempt != attempt || w.last.IsZero() ||
		now.Before(w.last) || now.Sub(w.last) > clusterControllerLeaseRenewalGrace {
		*w = automaticReturnSoak{incident: id, owner: owner, pod: pod, attempt: attempt, started: now, last: now}
		return true, false
	}
	w.last = now
	return false, now.Sub(w.started) >= clusterAutomaticHealthyTime
}

func (c *clusterController) observeAutomaticReturn(ctx context.Context, s automaticMaintenanceState, owner string) error {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	id := s.record.OperationID
	if err := lockClusterAutomaticRecovery(ctx, tx, id); err != nil {
		return err
	}
	current, err := readAutomaticMaintenance(ctx, tx, c.holder, id)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(s, current) || s.step != survivingEdgeVerified || !textInSet(owner, activeRoleTransferOwners(s.snapshot.Nodes, map[string]bool{s.record.NodeID: true})...) {
		return errClusterConflict
	}
	ok, err := verifyAdmittedDatabaseWriter(ctx, tx, s.record)
	if err != nil {
		return err
	}
	if !ok {
		return originalRepairCheck("original PostgreSQL writer identity missing from admission")
	}
	var pod, event string
	if err := tx.QueryRowContext(ctx, `SELECT details_json::jsonb->>'pod_uid',event_type FROM engine.cluster_operation_events
		WHERE operation_id=$1 AND event_type IN ($2,$3) AND cluster_id=$4 AND details_json::jsonb @> $5::jsonb
		ORDER BY id DESC LIMIT 1`, id, recoveryAgentPathEvent, recoveryAgentsOfflineEvent, s.record.ClusterID,
		marshalClusterJSON(map[string]any{"attempt": s.record.Attempt, "controller": c.holder, "node_id": s.record.NodeID, "node_uid": s.record.NodeUID})).Scan(&pod, &event); err != nil {
		return err
	}
	if !vipScopeUUID(pod) {
		return errClusterConflict
	}
	now := c.now()
	next := c.returnSoak
	started, complete := next.observe(id, owner, pod, s.record.Attempt, now)
	details := map[string]any{"node_id": s.record.NodeID, "node_uid": s.record.NodeUID, "admission_id": s.record.AdmissionID, "attempt": s.record.Attempt, "controller": c.holder, "vip_owner": owner, "pod_uid": pod, "agent_check": event}
	if started {
		if err := insertClusterEvent(ctx, tx, id, "", s.record.ClusterID, "original_return_soak_started", "waiting", "The original Engine is healthy and remains drained during its five-minute observation.", details, now.Unix()); err != nil {
			return err
		}
	}
	if complete {
		// Never enqueue a second exit for an ambiguous or partially applied
		// earlier restore. A completed exit settles its original incident.
		var previous bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM engine.cluster_operations WHERE kind='node_maintenance' AND
			payload_json::jsonb->>'supersedes_automatic_incident'=$1 AND payload_json::jsonb->>'action'='exit'
			 )`, id).Scan(&previous)
		if err != nil {
			return err
		}
		if previous {
			return originalRepairCheck("previous maintenance exit requires outcome reconciliation")
		}
		payload := map[string]any{"action": "exit", "maintenance_role_uid": s.record.NodeUID, "reason": "Original Engine passed five minutes of recovery checks."}
		queued, err := queueClusterOperation(ctx, tx, "cluster-controller", clusterMutation{Kind: "node_maintenance", TargetNodeID: s.record.NodeID, Payload: payload})
		if err != nil {
			return err
		}
		if payload["supersedes_automatic_incident"] != id {
			return errClusterConflict
		}
		details["restore_operation"] = queued["operation_id"]
		details["elapsed_ms"] = now.Sub(next.started).Milliseconds()
		if err := insertClusterEvent(ctx, tx, id, "", s.record.ClusterID, "original_return_soak_completed", "waiting", "The original Engine passed five uninterrupted minutes of recovery checks. Its maintenance exit is queued.", details, now.Unix()); err != nil {
			return err
		}
	}
	if err := checkClusterAutomaticRecoveryLease(ctx, tx, c.holder); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	c.returnSoak = next
	return nil
}

// A healthy cluster can finish a deferred device check without taking the
// operation slot again. Each probe independently verifies its original member
// and completed restore before and after the signed challenge.
func (c *clusterController) confirmDeferredAgentPaths(ctx context.Context, runner *kubernetesClusterStepRunner) error {
	readCtx, cancel := context.WithTimeout(ctx, clusterControllerLeaseAcquireTimeout)
	defer cancel()
	rows, err := c.store.db.QueryContext(readCtx, `SELECT DISTINCT ON (n.id) o.id,o.attempt,n.id,n.node_name
		FROM engine.cluster_operations o JOIN engine.cluster_nodes n ON n.id=o.target_node_id AND n.membership_state='Active' AND n.application_state='active'
		JOIN engine.cluster_state c ON c.id=1 AND c.active_operation_id IS NULL AND c.hmr_state='inactive'
		WHERE o.kind='node_maintenance' AND o.state='succeeded' AND o.current_step=$1
		AND o.payload_json::jsonb#>>'{automatic_recovery,admission_operation_id}'=c.config_json::jsonb->>'current_admission_operation_id'
		AND NOT EXISTS(SELECT 1 FROM engine.cluster_operations newer WHERE newer.target_node_id=n.id AND newer.kind='node_maintenance' AND newer.payload_json::jsonb ? 'automatic_recovery' AND (newer.created_at,newer.id)>(o.created_at,o.id))
		ORDER BY n.id,o.created_at DESC,o.id DESC LIMIT 3`, originalDeferredAgentCheck)
	if err != nil {
		return err
	}
	type pending struct {
		op   clusterControllerOperation
		node clusterControllerNode
	}
	var work []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.op.ID, &p.op.Attempt, &p.node.ID, &p.node.Name); err != nil {
			rows.Close()
			return err
		}
		p.op.Kind, p.op.CurrentStep, p.op.TargetNodeID = "node_maintenance", originalDeferredAgentCheck, p.node.ID
		work = append(work, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var result error
	for _, p := range work {
		probeCtx, stop := context.WithTimeout(ctx, clusterControllerLeaseAcquireTimeout)
		err := runner.verifyMaintenanceArtifact(probeCtx, p.op, p.node, newRecoveryPodHTTPClient(clusterControllerLeaseAcquireTimeout))
		stop()
		result = errors.Join(result, err)
	}
	return result
}
