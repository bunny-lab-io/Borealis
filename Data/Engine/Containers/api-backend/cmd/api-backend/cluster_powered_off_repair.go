package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

const poweredOffRepairKey = "externally_fenced_original_repair"
const poweredOffRepairReason = "externally_fenced_repair:"
const poweredOffRepairStep = "original_repair_externally_fenced"

func confirmedSingleEmergencyRemoval(m clusterMutation) bool {
	return m.Kind == "node_remove" && m.Payload["emergency"] == true && m.Payload["fencing_confirmation"] == "TARGET IS POWERED OFF" && cleanText(m.Payload["paired_node_id"]) == "" && vipScopeUUID(m.TargetNodeID)
}

// The caller holds cluster_state FOR UPDATE. The node's physical fence and
// cancellation of the old grant commit only if the removal is queued.
func fencePoweredOffRepair(ctx context.Context, tx *sql.Tx, held, removal, target, actor string) error {
	var raw, cluster, admission, name, id, nodeID, step string
	var attempt int64
	err := tx.QueryRowContext(ctx, `SELECT o.payload_json,o.attempt,c.cluster_id,coalesce(c.config_json::jsonb->>'current_admission_operation_id',''),n.node_name,o.id,n.id,o.current_step
        FROM engine.cluster_state c JOIN engine.cluster_nodes n ON n.membership_state='Active' AND n.application_state='drained'
        JOIN engine.cluster_operations o ON n.drain_reason=('automatic_recovery:'||o.id) AND n.id=o.target_node_id
        WHERE c.id=1 AND o.kind='node_maintenance' AND (
          ($1::text<>'' AND o.id=$1 AND c.active_operation_id=o.id AND o.current_step=$2 AND o.state='running') OR
          ($1='' AND c.active_operation_id IS NULL AND o.current_step IN ($3,$4,$5,$6) AND o.state='waiting'))
        FOR UPDATE OF o,n`, held, originalRepairStep, originalRepairReadbackRequired, originalDrainPersisted, originalAPIStorageVerified, survivingEdgeVerified).Scan(&raw, &attempt, &cluster, &admission, &name, &id, &nodeID, &step)
	if errors.Is(err, sql.ErrNoRows) {
		if held == "" {
			return nil
		}
		return fmt.Errorf("%w: another operation owns the cluster", errClusterConflict)
	}
	if err != nil {
		return err
	}
	payload := parseClusterJSON(raw)
	record, err := parseClusterAutomaticRecovery(payload)
	var stored struct {
		Host originalHostRepair `json:"original_host_repair"`
	}
	if json.Unmarshal([]byte(raw), &stored) != nil {
		return errClusterConflict
	}
	h := stored.Host
	if err != nil || record.Version != 2 || record.Attempt != attempt || record.ClusterID != cluster || record.AdmissionID != admission || record.OperationID != id || nodeID != target || record.NodeID != target || record.NodeName != name ||
		!h.valid(record) || h.Issued < 1 || (!h.Request.VerifyOnly && h.Grant == "") {
		return errClusterConflict
	}
	now := time.Now().UTC().Unix()
	if _, err = tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET state='cancelled',current_step=$2,updated_at=$3,finished_at=$3 WHERE id=$1`, id, poweredOffRepairStep, now); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE engine.cluster_nodes SET drain_reason=$2,updated_at=$3 WHERE id=$1`, target, poweredOffRepairReason+id, now); err != nil {
		return err
	}
	message := "The operator confirmed that the original Engine is powered off. Its last startup repair outcome is unknown."
	known := textInSet(step, originalDrainPersisted, originalAPIStorageVerified, survivingEdgeVerified)
	if known {
		if !textInSet(h.Outcome, "joined_drained", "founding_native_drain") || h.JobUID == "" {
			return errClusterConflict
		}
		message = "The operator confirmed that the original Engine is powered off. Its startup drain was previously verified."
	}
	return insertClusterEvent(ctx, tx, id, "", cluster, poweredOffRepairStep, "cancelled", message, map[string]any{"removal_operation": removal, "actor": actor, "node_id": target, "node_uid": record.NodeUID, "job": h.Request.Job, "job_uid": h.JobUID, "job_generation": h.Request.Attempt, "terminal_effect_known": known, "last_completed_step": step}, now)
}

// Preserve the original deletion identity through a cancelled or failed
// removal. A retry for an older operation cannot adopt a later machine.
func bindPoweredOffRepair(ctx context.Context, tx *sql.Tx, m clusterMutation, retry bool) error {
	var target, reason, raw string
	err := tx.QueryRowContext(ctx, `SELECT n.id,n.drain_reason,coalesce(o.payload_json::jsonb#>>'{original_host_repair,request}','')
        FROM engine.cluster_nodes n JOIN engine.cluster_operations o ON o.target_node_id=n.id AND o.kind='node_maintenance' AND (
            (n.drain_reason=$1::text||o.id AND o.current_step=$2 AND o.state='cancelled') OR
            ($3 AND n.drain_reason='automatic_recovery:'||o.id AND o.current_step IN ($4,$5,$6,$7) AND o.state='waiting'))
        WHERE n.membership_state='Active' AND (starts_with(n.drain_reason,$1) OR o.current_step IN ($4,$5,$6,$7))
        FOR UPDATE OF n`, poweredOffRepairReason, poweredOffRepairStep, retry && m.Kind == "node_remove", originalRepairReadbackRequired, originalDrainPersisted, originalAPIStorageVerified, survivingEdgeVerified).Scan(&target, &reason, &raw)
	previous, pinned := m.Payload[poweredOffRepairKey]
	if errors.Is(err, sql.ErrNoRows) {
		if pinned {
			return errClusterConflict
		}
		return nil
	}
	if err != nil {
		return err
	}
	if !strings.HasPrefix(reason, poweredOffRepairReason) {
		return fmt.Errorf("%w: submit a fresh emergency removal after confirming the Engine is powered off", errClusterConflict)
	}
	if !confirmedSingleEmergencyRemoval(m) || m.TargetNodeID != target {
		return fmt.Errorf("%w: finish emergency removal of the externally powered-off Engine first", errClusterConflict)
	}
	var req clusterbootstrap.OriginalEngineRepair
	if json.Unmarshal([]byte(raw), &req) != nil {
		return errClusterConflict
	}
	wire := req.Args()[4]
	if _, err := clusterbootstrap.ParseOriginalEngineRepair(wire); err != nil || !sameClusterSSHStoredJSON([]byte(raw), []byte(wire), 0) || req.NodeID != target || reason != poweredOffRepairReason+req.Operation {
		return errClusterConflict
	}
	if retry && (!pinned || previous != wire) {
		return errClusterConflict
	}
	m.Payload[poweredOffRepairKey] = wire
	return nil
}

// Use the incident's original namespace, Node UID and Ubuntu identity even
// when another machine has since registered with the same hostname.
func (r *kubernetesClusterStepRunner) checkPoweredOffRepairNode(ctx context.Context, op clusterControllerOperation, node clusterControllerNode, remove bool) error {
	raw, ok := op.Payload[poweredOffRepairKey].(string)
	req, err := clusterbootstrap.ParseOriginalEngineRepair(raw)
	if !ok || err != nil || !confirmedSingleEmergencyRemoval(clusterMutation{Kind: op.Kind, TargetNodeID: op.TargetNodeID, Payload: op.Payload}) || node.ID != req.NodeID || node.ID != op.TargetNodeID || node.Name != req.Node {
		return errClusterConflict
	}
	if r.db == nil || r.kube == nil {
		return errClusterConflict
	}
	authorized := func() error {
		var current bool
		err := r.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM engine.cluster_state c
            JOIN engine.cluster_operations o ON o.id=c.active_operation_id
            JOIN engine.cluster_application_leases l ON l.name=$1 AND l.holder=$2
            JOIN engine.cluster_nodes n ON n.id=o.target_node_id
            WHERE c.id=1 AND c.cluster_id=$3 AND c.enabled=1 AND c.active_size=3 AND c.desired_size=3
            AND o.id=$4 AND o.kind='node_remove' AND o.state='running' AND o.attempt=$5 AND o.current_step=$6
            AND o.payload_json::jsonb->>$7=$8 AND n.id=$9 AND n.node_name=$10 AND n.membership_state='Active'
            AND n.application_state='drained' AND n.drain_reason=$11
            AND coalesce(c.config_json::jsonb->>'current_admission_operation_id',$12)=$12
            AND l.expires_at>floor(extract(epoch FROM clock_timestamp()))::bigint)`,
			clusterControllerLeaseName, r.controllerHolder, req.Cluster, op.ID, op.Attempt, op.CurrentStep, poweredOffRepairKey, raw, node.ID, node.Name, poweredOffRepairReason+req.Operation, req.Admission).Scan(&current)
		if err != nil {
			return err
		}
		if !current {
			return errClusterConflict
		}
		return nil
	}
	if err := authorized(); err != nil {
		return err
	}
	k, bodies := scopedRecoveryKubeReader(r.kube)
	var ns clusterNativeObservationObject
	if err = k.getClusterAutomaticRecoveryJSON(ctx, "/api/v1/namespaces/kube-system", &ns); err != nil {
		return err
	}
	namespace, ok := clusterSSHStorageMetadata(ns, "v1", "Namespace", "")
	if !ok || namespace.Name != "kube-system" || namespace.UID != req.KubeSystemUID || !bodies.clean() {
		return errClusterConflict
	}
	path := "/api/v1/nodes/" + req.Node
	var native automaticNamedNode
	if err = k.getClusterAutomaticRecoveryJSON(ctx, path, &native); err != nil || !bodies.clean() {
		return fmt.Errorf("%w: could not verify original Node or its absence", errClusterConflict)
	}
	if native.missing {
		return nil
	}
	// A foreground deletion may still be completing on the exact original UID.
	m := clusterSSHStorageMap(native.clusterNativeObservationObject, "metadata")
	terminating := m["deletionTimestamp"] != nil
	if terminating {
		if _, err := time.Parse(time.RFC3339Nano, clusterSSHStorageText(m, "deletionTimestamp")); err != nil {
			return errClusterConflict
		}
		delete(m, "deletionTimestamp")
	}
	meta, ok := clusterSSHStorageMetadata(native.clusterNativeObservationObject, "v1", "Node", "")
	machine := clusterSSHStorageText(clusterSSHStorageMap(clusterSSHStorageMap(native.clusterNativeObservationObject, "status"), "nodeInfo"), "machineID")
	if !ok || meta.Name != req.Node || meta.UID != req.NodeUID || req.MachineBinding(machine) != req.MachineDigest {
		return fmt.Errorf("%w: powered-off original Engine identity differs", errClusterConflict)
	}
	if !remove {
		return errOriginalRepairNodeStillPresent
	}
	if terminating {
		return nil
	}
	if err := authorized(); err != nil {
		return err
	}
	var status int
	var result clusterNativeObservationObject
	options := map[string]any{"apiVersion": "v1", "kind": "DeleteOptions", "propagationPolicy": "Foreground", "preconditions": map[string]string{"uid": req.NodeUID, "resourceVersion": meta.Revision}}
	if err = k.clusterSSHPrivateJSONStatus(ctx, http.MethodDelete, path, options, &result, &status); err != nil || (status != http.StatusOK && status != http.StatusAccepted) || !bodies.clean() {
		return fmt.Errorf("%w: original Node deletion unconfirmed", errClusterConflict)
	}
	return nil
}

var errOriginalRepairNodeStillPresent = errors.New("waiting for the externally fenced original Node to be removed")
