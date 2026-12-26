package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
)

type clusterRemovalIdentity struct {
	id   string
	name string
}

type clusterRemovalCompletion struct {
	targets []clusterControllerNode
	census  []clusterRemovalIdentity
	payload string
}

// Shape the original observation before borrowing a SQL connection. Role,
// application and probe observations may change without replacing a member.
func prepareClusterRemovalCompletion(operation clusterControllerOperation, nodes []clusterControllerNode) (clusterRemovalCompletion, error) {
	var completion clusterRemovalCompletion
	if operation.CurrentStep != "verify_quorum" || operation.Attempt < 1 {
		return completion, fmt.Errorf("%w: removal is not at final quorum verification", errClusterConflict)
	}
	targets, err := clusterRemovalNodes(operation, nodes)
	if err != nil {
		return completion, err
	}
	if !currentReleaseClusterRemovalSupported(int64(len(nodes))) || coerceInt64(operation.Payload["target_size"]) != int64(len(nodes)-len(targets)) {
		return completion, fmt.Errorf("%w: removal size does not match original active census", errClusterConflict)
	}
	payload, err := json.Marshal(operation.Payload)
	if err != nil {
		return completion, err
	}
	completion.targets, completion.payload = targets, string(payload)
	for _, node := range nodes {
		completion.census = append(completion.census, clusterRemovalIdentity{id: node.ID, name: node.Name})
	}
	sort.Slice(completion.census, func(i, j int) bool { return completion.census[i].id < completion.census[j].id })
	return completion, nil
}

// Caller holds controller lease and cluster_state locks, in that order. Lock
// the operation and whole Active identity census before any settlement writes.
// The cluster lock serializes membership changes through the existing store.
func (c *clusterController) requireRemovalCompletion(ctx context.Context, tx *sql.Tx, operation clusterControllerOperation, completion clusterRemovalCompletion, activeSize int64) error {
	var id string
	err := tx.QueryRowContext(ctx, `SELECT o.id FROM engine.cluster_operations o
		JOIN engine.cluster_state s ON s.id=1 AND s.active_operation_id=o.id
		WHERE o.id=$1 AND o.kind='node_remove' AND o.state='running'
		AND o.current_step='verify_quorum' AND o.attempt=$2
		AND o.target_node_id=$3 AND COALESCE(o.target_release,'')=$4 AND COALESCE(o.target_sha,'')=$5
		AND o.payload_json::jsonb=$6::jsonb FOR UPDATE OF o`, operation.ID, operation.Attempt, operation.TargetNodeID, operation.TargetRelease, operation.TargetSHA, completion.payload).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: removal operation reservation changed", errClusterConflict)
	}
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,node_name FROM engine.cluster_nodes WHERE membership_state='Active' ORDER BY id FOR UPDATE`)
	if err != nil {
		return err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var identity clusterRemovalIdentity
		if err := rows.Scan(&identity.id, &identity.name); err != nil {
			return err
		}
		if count >= len(completion.census) || identity != completion.census[count] {
			return fmt.Errorf("%w: removal active member identity changed", errClusterConflict)
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if count != len(completion.census) || activeSize != int64(count) {
		return fmt.Errorf("%w: removal active census changed", errClusterConflict)
	}
	// Initial ownership was checked before waiting for cluster/operation/member
	// locks. Recheck current time only after every wait, before the first write.
	return c.requireLeaseOwnership(ctx, tx)
}

// A joined SSH target reserves its address until removal commits. Release only
// the admission that matches this persistent fence. Legacy and unrelated
// reservations stay untouched, even if a hostname or IP has been reused.
func completeFencedSSHTarget(ctx context.Context, tx *sql.Tx, op clusterControllerOperation, node clusterControllerNode, now int64) error {
	if confirmedSingleEmergencyRemoval(clusterMutation{Kind: op.Kind, TargetNodeID: op.TargetNodeID, Payload: op.Payload}) {
		if op.TargetNodeID != node.ID || op.CurrentStep != "verify_quorum" || !sourceJSONEqual(op.Payload["target_size"], 2) {
			return errClusterConflict
		}
		// An external power fence cannot supply a local retirement receipt.
		// Only the admission pinned while the cluster was locked can bind
		// this tombstone to a prior SSH reservation.
		var raw []byte
		var admission, cluster string
		var attempt int64
		err := tx.QueryRowContext(ctx, `SELECT e.details_json::jsonb->'admitted_members',a.id,s.cluster_id,a.attempt
 FROM engine.cluster_state s JOIN engine.cluster_operations a ON a.id=COALESCE(s.config_json::jsonb->>'current_admission_operation_id',NULLIF($2::text,''))
 JOIN engine.cluster_operation_events e ON e.operation_id=a.id AND e.cluster_id=s.cluster_id AND e.event_type='membership_admitted'
 WHERE s.id=1 AND s.active_operation_id=$1 AND a.kind='ssh_onboarding' AND a.state='succeeded' AND a.current_step='complete'
 AND (SELECT count(*) FROM engine.cluster_operation_events WHERE operation_id=a.id AND event_type='membership_admitted')=1`, op.ID, removedAdmissionForSettlement(op, node.ID)).Scan(&raw, &admission, &cluster, &attempt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		receipt, err := parseClusterSSHAdmittedMembers(raw)
		if err != nil || receipt.OperationID != admission || receipt.ClusterID != cluster || receipt.Attempt != attempt {
			return nil
		}
		for _, m := range receipt.Members {
			if m.NodeID == node.ID && m.NodeName == node.Name && m.TargetID != "" {
				return settleRemovedSSHTarget(ctx, tx, node, now, m.NodeUID, m.MemberName, admission)
			}
		}
		return nil
	}
	fence, found, err := removalFenceRecord(op, node)
	if err != nil {
		return err
	}
	if !found || !fence.Retired {
		return removalFenceRequired(node.Name)
	}
	return settleRemovedSSHTarget(ctx, tx, node, now, fence.NodeUID, fence.EtcdMemberName, "")
}

func settleRemovedSSHTarget(ctx context.Context, tx *sql.Tx, node clusterControllerNode, now int64, uid, member, admission string) error {
	_, err := tx.ExecContext(ctx, `UPDATE engine.cluster_onboarding_targets t
 SET state='completed', updated_at=$1
 FROM engine.cluster_nodes n, engine.cluster_operations a, engine.cluster_operation_events e
 WHERE n.id=$2 AND n.node_name=$3 AND n.membership_state='Removed'
 AND t.management_ip=n.management_ip AND t.cluster_id=(SELECT cluster_id FROM engine.cluster_state WHERE id=1)
 AND t.state='joined' AND t.current_step='complete' AND t.credential_state='required'
 AND t.lease_holder='' AND t.lease_expires_at=0
 AND NOT EXISTS (SELECT 1 FROM engine.cluster_onboarding_credentials WHERE target_id=t.id)
 AND ($6::text='' OR a.id=$6) AND a.id=t.operation_id AND a.kind='ssh_onboarding' AND a.state='succeeded' AND a.current_step='complete'
 AND e.operation_id=a.id AND e.cluster_id=t.cluster_id AND e.event_type='membership_admitted'
 AND (e.details_json::jsonb->'admitted_members') @> jsonb_build_object(
    'version',1,'operation_id',a.id,'cluster_id',t.cluster_id,'attempt',a.attempt,
    'members',jsonb_build_array(jsonb_build_object('node_id',n.id,'node_name',n.node_name,
      'target_id',t.id,'node_uid',$4::text,'etcd_member_name',$5::text)))`,
		now, node.ID, node.Name, uid, member, admission)
	if err != nil {
		return fmt.Errorf("settle fenced SSH reservation for %s: %w", node.Name, err)
	}
	return nil
}

// A failed membership step clears the active admission. On retry, only use
// the original operation's reference to close records for the removed node.
// Never restore it in cluster_state or use it to authorize execution.
func removedAdmissionForSettlement(op clusterControllerOperation, target string) string {
	id := cleanText(op.Payload["removed_admission_id"])
	if op.Attempt > 1 && op.CurrentStep == "verify_quorum" && op.TargetNodeID == target && vipScopeUUID(id) &&
		confirmedSingleEmergencyRemoval(clusterMutation{Kind: op.Kind, TargetNodeID: op.TargetNodeID, Payload: op.Payload}) {
		return id
	}
	return ""
}
