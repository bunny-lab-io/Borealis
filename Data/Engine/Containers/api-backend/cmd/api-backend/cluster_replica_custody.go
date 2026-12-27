package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// The failed Engine can be replaced with a new host using the same name.
// Cluster, data, and operation identities survive that transition independently.
type replicaCustody struct {
	Removal   string                  `json:"removal"`
	Node      string                  `json:"node"`
	NodeID    string                  `json:"node_id"`
	Attempt   int64                   `json:"attempt"`
	OwnerUID  string                  `json:"owner_uid"`
	PodUID    string                  `json:"pod_uid"`
	SystemID  string                  `json:"system_id"`
	BackupUID string                  `json:"backup_uid"`
	Volume    clusterSSHStorageVolume `json:"volume"`
}

func sameReplicaBinding(a, b clusterSSHStorageVolume) bool {
	return a.Claim == b.Claim && a.ClaimUID == b.ClaimUID && a.PV == b.PV && a.PVUID == b.PVUID && a.VolumeUID == b.VolumeUID && a.Bytes == b.Bytes && a.StorageClass == b.StorageClass
}

func (v replicaCustody) valid() bool {
	a := v.Volume
	for _, uid := range []string{v.Removal, v.NodeID, v.OwnerUID, v.PodUID, v.BackupUID, a.ClaimUID, a.PVUID, a.VolumeUID} {
		if !vipScopeUUID(uid) {
			return false
		}
	}
	return v.Attempt > 0 && clusterControllerNodeRegex.MatchString(v.Node) && v.SystemID != "" &&
		removableInstance(a.Claim) && a.PV == "pvc-"+a.ClaimUID && a.State == "detached" &&
		a.StorageClass == "borealis-longhorn-local" && a.Bytes > 0 && a.DataLocality == "strict-local" && a.Replicas == 1
}

func (v replicaCustody) receipt() string {
	return v.Removal + "/" + v.OwnerUID + "/" + v.PodUID + "/" + v.Volume.ClaimUID
}

// Serialize the receipt with operation settlement. An interrupted detach may
// see a newer object revision, but must never replace the original binding.
func (r *kubernetesClusterStepRunner) rememberReplicaCustody(ctx context.Context, op clusterControllerOperation, v replicaCustody) error {
	if !v.valid() || v.Removal != op.ID || v.NodeID != op.TargetNodeID || v.Attempt != op.Attempt {
		return errors.New("invalid retired PostgreSQL binding")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var cluster string
	err = tx.QueryRowContext(ctx, `SELECT c.cluster_id FROM engine.cluster_state c JOIN engine.cluster_operations o ON o.id=c.active_operation_id
 JOIN engine.cluster_application_leases l ON l.name=$1 AND l.holder=$2
 WHERE c.id=1 AND o.id=$3 AND o.kind='node_remove' AND o.state='running' AND o.current_step='scale_postgres_membership'
 AND o.attempt=$4 AND o.target_node_id=$5 AND l.expires_at>extract(epoch FROM clock_timestamp())+5 FOR UPDATE OF o`,
		clusterControllerLeaseName, r.controllerHolder, op.ID, op.Attempt, v.NodeID).Scan(&cluster)
	if err != nil {
		return fmt.Errorf("verify retirement authority: %w", err)
	}
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT details_json FROM engine.cluster_operation_events WHERE operation_id=$1 AND cluster_id=$2 AND event_type='postgres_retirement_custody' ORDER BY id LIMIT 1`, op.ID, cluster).Scan(&raw)
	if err == nil {
		var prior replicaCustody
		if json.Unmarshal([]byte(raw), &prior) != nil || !prior.valid() || prior.receipt() != v.receipt() || !sameReplicaBinding(prior.Volume, v.Volume) || prior.SystemID != v.SystemID || prior.NodeID != v.NodeID || prior.Node != v.Node {
			return errors.New("retired PostgreSQL identity differs from durable custody")
		}
		return tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO engine.cluster_operation_events(operation_id,cluster_id,event_type,state,message,details_json,created_at)
 VALUES ($1,$2,'postgres_retirement_custody','running','Recorded inactive replica, retained storage and backup identities before detach.',$3,floor(extract(epoch FROM clock_timestamp()))::bigint)`, op.ID, cluster, string(data))
	if err != nil {
		return fmt.Errorf("record retired PostgreSQL binding: %w", err)
	}
	return tx.Commit()
}

// Resolve only the last completed emergency removal, never a historical
// receipt found by matching a name. The old SQL row may later be reused.
func (r *kubernetesClusterStepRunner) retiredCustody(ctx context.Context, op clusterControllerOperation) (replicaCustody, bool, error) {
	var v replicaCustody
	if r.db == nil || r.namespace != "borealis" || r.controllerHolder == "" || !vipScopeUUID(op.ID) || !textInSet(op.Kind, "ssh_onboarding", "membership_admit") || op.CurrentStep != "apply_membership" {
		return v, false, errClusterConflict
	}
	var removal, nodeID, node string
	var raw sql.NullString
	var requested bool
	err := r.db.QueryRowContext(ctx, `WITH last_removal AS (
 SELECT m.* FROM engine.cluster_operations m JOIN engine.cluster_operation_events done ON done.operation_id=m.id AND done.event_type='operation_succeeded'
 WHERE m.kind='node_remove' AND m.state='succeeded' AND m.current_step='complete' ORDER BY done.id DESC LIMIT 1)
 SELECT m.id,n.id,n.node_name,(SELECT e.details_json FROM engine.cluster_operation_events e WHERE e.operation_id=m.id AND e.cluster_id=c.cluster_id AND e.event_type='postgres_retirement_custody'),
 EXISTS(SELECT 1 FROM engine.cluster_operation_events e WHERE e.operation_id=c.active_operation_id AND e.cluster_id=c.cluster_id AND e.event_type='postgres_release_intent')
 FROM last_removal m JOIN engine.cluster_nodes n ON n.id=m.target_node_id CROSS JOIN engine.cluster_state c
 WHERE c.id=1 AND c.enabled=1 AND c.active_size=2 AND c.desired_size=3 AND c.active_operation_id=$1
 AND n.membership_state='Removed' AND n.application_state='drained'
 AND m.payload_json::jsonb @> '{"emergency":true,"target_size":2,"fencing_confirmation":"TARGET IS POWERED OFF"}'
 AND COALESCE(m.payload_json::jsonb->>'paired_node_id','')=''
 AND EXISTS(SELECT 1 FROM engine.cluster_operation_events s WHERE s.operation_id=m.id AND s.event_type='operation_step_passed'
 AND s.details_json::jsonb->>'step'='node:'||n.id||':verify_member_removed')`, op.ID).Scan(&removal, &nodeID, &node, &raw, &requested)
	if err != nil {
		return v, false, fmt.Errorf("verify permanent removal and fence: %w", err)
	}
	if !raw.Valid && !requested {
		return v, false, nil
	}
	if json.Unmarshal([]byte(raw.String), &v) != nil || !v.valid() || v.Removal != removal || v.NodeID != nodeID || v.Node != node {
		return v, false, errors.New("retired replica custody does not match permanent removal")
	}
	return v, requested, nil
}

// The generic operation is a projection. In particular, parsing a prepared
// receipt into map[string]any can round a uint64 etcd member ID. Bind the
// locked row to the same original payload as the admission authority checks.
func replicaReleaseAuthority(ctx context.Context, op clusterControllerOperation) (clusterControllerOperation, string, error) {
	if bound := clusterSSHPreparedAdmissionRuntimeFrom(ctx); bound != nil {
		if bound.operation.ID != op.ID || bound.operation.Kind != "ssh_onboarding" || bound.authority.payload == "" || bound.check == nil || bound.check(ctx) != nil {
			return clusterControllerOperation{}, "", errClusterConflict
		}
		return bound.operation, bound.authority.payload, nil
	}
	if op.Kind != "membership_admit" {
		return clusterControllerOperation{}, "", errClusterConflict
	}
	return op, marshalClusterJSON(op.Payload), nil
}

// The single-use intent is committed before sending DELETE. A successor can
// observe its result but cannot send another request using a newer revision.
func (r *kubernetesClusterStepRunner) recordReleaseIntent(ctx context.Context, op clusterControllerOperation, v replicaCustody, standby, revision string) error {
	op, payload, err := replicaReleaseAuthority(ctx, op)
	if err != nil {
		return err
	}
	if !removableInstance(standby) || standby == v.Volume.Claim || revision == "" || !v.valid() {
		return errClusterConflict
	}
	data, err := json.Marshal(map[string]string{"retirement": v.Removal, "claim": v.Volume.Claim, "claim_uid": v.Volume.ClaimUID, "claim_revision": revision, "pv_uid": v.Volume.PVUID, "longhorn_uid": v.Volume.VolumeUID})
	if err != nil {
		return err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var cluster string
	err = tx.QueryRowContext(ctx, `SELECT c.cluster_id FROM engine.cluster_state c
 JOIN engine.cluster_operations o ON o.id=c.active_operation_id JOIN engine.cluster_application_leases l ON l.name=$1 AND l.holder=$2
 WHERE c.id=1 AND c.enabled=1 AND c.active_size=2 AND c.desired_size=3 AND o.id=$3 AND o.state='running'
 AND o.kind=$4 AND o.current_step='apply_membership' AND o.attempt=$5 AND o.payload_json::jsonb=$6::jsonb
 AND EXISTS(SELECT 1 FROM engine.cluster_nodes WHERE id=$7 AND membership_state='Removed' AND application_state='drained')
 AND l.expires_at>extract(epoch FROM clock_timestamp())+7 AND NOT pg_is_in_recovery()
 AND (SELECT system_identifier::text FROM pg_catalog.pg_control_system())=$8 AND current_setting('synchronous_commit')='on'
 AND (SELECT count(*)=1 AND bool_and(application_name=$9 AND state='streaming' AND sync_state IN ('quorum','sync') AND flush_lsn IS NOT NULL) FROM pg_stat_replication)
 FOR UPDATE OF o NOWAIT`, clusterControllerLeaseName, r.controllerHolder, op.ID, op.Kind, op.Attempt, payload, v.NodeID, v.SystemID, standby).Scan(&cluster)
	if err != nil {
		return fmt.Errorf("replacement authority or synchronous surviving database unverified: %w", err)
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO engine.cluster_operation_events(operation_id,cluster_id,event_type,state,message,details_json,created_at)
 SELECT $1,$2,'postgres_release_intent','running','Releasing only the retired claim name. Preserve the original PV and storage.',$3,floor(extract(epoch FROM clock_timestamp()))::bigint
 WHERE NOT EXISTS(SELECT FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='postgres_release_intent')`, op.ID, cluster, string(data))
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return errors.New("claim release already requested; reconcile its effect")
	}
	return tx.Commit()
}
