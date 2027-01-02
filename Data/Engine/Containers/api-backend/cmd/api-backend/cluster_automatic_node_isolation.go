package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"time"
)

const (
	automaticWithdrawingNode = "withdraw_automatic_node_eligibility"
	automaticAwaitOriginal   = "await_original_engine"
)

const automaticOriginalMissing = "automatic_original_member_missing"
const automaticOriginalReturned = "original_engine_return_observed"
const survivingEdgeVerified = "surviving_edge_verified"

// A generic proxy 404, an expired read, or an untyped response cannot prove
// that outstanding UID-conditional writes can no longer affect the old Node.
type automaticNamedNode struct {
	clusterNativeObservationObject
	missing bool
}

func (n *automaticNamedNode) readMissing(path string, body io.Reader) error {
	missing, err := originalResourceMissing(path, "/api/v1/nodes/", "nodes", "", body)
	n.missing = missing
	return err
}
func originalResourceMissing(path, prefix, kind, group string, body io.Reader) (bool, error) {
	name, ok := strings.CutPrefix(path, prefix)
	raw, err := io.ReadAll(io.LimitReader(body, 4097))
	if !ok || !clusterControllerNodeRegex.MatchString(name) || err != nil || len(raw) > 4096 {
		return false, errClusterConflict
	}
	obj, _, err := clusterSSHStorageObject(raw)
	details := clusterSSHStorageMap(obj, "details")
	code, valid := clusterSSHStorageInteger(obj["code"])
	if err != nil || !valid || code != 404 || obj["apiVersion"] != "v1" || obj["kind"] != "Status" || obj["status"] != "Failure" || obj["reason"] != "NotFound" ||
		details["name"] != name || details["kind"] != kind || (details["group"] != group && !(group == "" && details["group"] == nil)) {
		return false, errClusterConflict
	}
	return true, nil
}

type automaticMaintenanceState struct {
	snapshot            clusterAutomaticRecoverySnapshot
	record              clusterAutomaticRecoveryRecord
	members             []clusterAutomaticRecoveryNodeBinding
	step, state, active string
	previousWithdrawal  bool
	host                originalHostRepair
}

// This authority is valid only while the exact incident owns the SQL drain.
// A wait leaves room for operator-approved recovery. A native write reserves
// the normal operation slot before it is sent and retains it across restart.
func readAutomaticMaintenance(ctx context.Context, db clusterAutomaticRecoveryReader, holder, id string) (automaticMaintenanceState, error) {
	var s automaticMaintenanceState
	var payload, target string
	var attempt int64
	err := db.QueryRowContext(ctx, `SELECT c.xmin::text,c.cluster_id,c.config_json::jsonb->>'current_admission_operation_id',coalesce(c.active_operation_id,''),
		o.state,o.current_step,o.payload_json,o.target_node_id,o.attempt,
        EXISTS (SELECT 1 FROM engine.cluster_operation_events e WHERE e.operation_id=o.id AND e.cluster_id=c.cluster_id
            AND e.event_type=$5 AND e.details_json::jsonb->>'node_uid'=o.payload_json::jsonb#>>'{automatic_recovery,node_uid}')
		FROM engine.cluster_state c JOIN engine.cluster_application_leases l ON l.name=$1 AND l.holder=$2
		JOIN engine.cluster_operations o ON o.id=$3 AND o.kind='node_maintenance'
		WHERE c.id=1 AND c.enabled=1 AND c.active_size=3 AND c.desired_size=3 AND c.hmr_state='inactive'
		AND c.status IN ('Healthy','Degraded Quorum','Degraded Database') AND l.expires_at>floor(extract(epoch FROM clock_timestamp()))::bigint
		AND EXISTS(SELECT 1 FROM engine.cluster_operation_events e WHERE e.operation_id=o.id AND e.cluster_id=c.cluster_id
			AND e.event_type=$4 AND e.details_json::jsonb->>'admission_id'=c.config_json::jsonb->>'current_admission_operation_id')`,
		clusterControllerLeaseName, holder, id, automaticDispatchWithdrawn, automaticAwaitOriginal).Scan(&s.snapshot.Revision, &s.snapshot.ClusterID, &s.snapshot.AdmissionID, &s.active, &s.state, &s.step, &payload, &target, &attempt, &s.previousWithdrawal)
	if err != nil {
		return s, err
	}
	s.record, err = parseClusterAutomaticRecovery(parseClusterJSON(payload))
	r := s.record
	var stored struct {
		Host originalHostRepair `json:"original_host_repair"`
	}
	if json.Unmarshal([]byte(payload), &stored) != nil {
		return s, errClusterConflict
	}
	s.host = stored.Host
	if s.host != (originalHostRepair{}) && !s.host.valid(r) {
		return s, errClusterConflict
	}
	if (s.step == originalRepairStep || s.step == originalDrainPersisted || s.step == originalAPIStorageVerified || s.step == survivingEdgeVerified) && s.host.Request.Operation != id {
		return s, errClusterConflict
	}
	if err != nil || r.Version != 2 || r.OperationID != id || r.Attempt != attempt || r.ClusterID != s.snapshot.ClusterID || r.AdmissionID != s.snapshot.AdmissionID || r.NodeID != target {
		return s, errClusterConflict
	}
	switch s.step {
	case automaticDispatchWithdrawn, automaticAwaitOriginal, automaticOriginalReturned, originalDrainPersisted, originalAPIStorageVerified, survivingEdgeVerified, originalRepairNeedsOperator, originalRepairReadbackRequired:
		if s.active != "" || s.state != "waiting" {
			return s, errClusterConflict
		}
	case originalRepairStep:
		// A pending write-capable Job cannot run the host action without its
		// fresh grant. Manual recovery may take the slot until that grant is reserved.
		if s.host.Grant == "" && !s.host.Request.VerifyOnly {
			if s.active != "" || s.state != "waiting" {
				return s, errClusterConflict
			}
		} else if s.active != id || s.state != "running" {
			return s, errClusterConflict
		}
	case automaticWithdrawingNode:
		if s.active != id || s.state != "running" {
			return s, errClusterConflict
		}
	default:
		return s, errClusterConflict
	}
	nodes, err := readClusterActiveNodes(ctx, db, false)
	if err != nil || len(nodes) != 3 {
		return s, errClusterConflict
	}
	for _, n := range nodes {
		if n.ID == r.NodeID {
			if n.Name != r.NodeName || n.ApplicationState != "drained" || n.DrainReason != automaticDrainReason(id) {
				return s, errClusterConflict
			}
		} else if n.ApplicationState != "active" || n.DrainReason != "" {
			return s, errClusterConflict
		}
		s.snapshot.Nodes = append(s.snapshot.Nodes, clusterControllerNode{ID: n.ID, Name: n.Name, ApplicationState: n.ApplicationState, DrainReason: n.DrainReason})
	}
	s.members, err = readAutomaticRecoveryAdmittedNodes(ctx, db, s.snapshot, holder)
	if err != nil {
		return s, err
	}
	for _, b := range s.members {
		if b.NodeID == target && b.NodeUID == r.NodeUID && b.KubeSystemUID == r.KubeSystemUID {
			return s, nil
		}
	}
	return s, errClusterConflict
}

func (c *clusterController) commitAutomaticNodeStep(ctx context.Context, expected automaticMaintenanceState, next string, revision string) error {
	return c.commitAutomaticNodeObservation(ctx, expected, next, revision, "", 0)
}

func (c *clusterController) commitAutomaticNodeObservation(ctx context.Context, expected automaticMaintenanceState, next, revision, owner string, elapsed time.Duration) error {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	id := expected.record.OperationID
	if err := lockClusterAutomaticRecovery(ctx, tx, id); err != nil {
		return err
	}
	current, err := readAutomaticMaintenance(ctx, tx, c.holder, id)
	if err != nil || !reflect.DeepEqual(current, expected) {
		return fmt.Errorf("automatic repair ownership changed before %s: %w", next, errClusterConflict)
	}
	var active any
	state := "waiting"
	message := "Kubernetes confirmed the original Engine is ineligible for new placement and roles."
	switch {
	case (expected.step == automaticDispatchWithdrawn || expected.step == automaticAwaitOriginal || expected.step == automaticOriginalReturned) && next == automaticWithdrawingNode:
		state, active, message = "running", id, "The controller reserved withdrawal of Kubernetes eligibility on the original Engine."
	case expected.step == automaticWithdrawingNode && next == automaticAwaitOriginal && revision != "":
	case expected.step == automaticAwaitOriginal && next == automaticOriginalReturned && revision != "":
		message = "All three original Engines report Ready. The returning Ubuntu machine matches admission and remains drained."
	case expected.step == originalAPIStorageVerified && next == survivingEdgeVerified && owner != "" && owner != expected.record.NodeName:
		if !textInSet(owner, activeRoleTransferOwners(expected.snapshot.Nodes, map[string]bool{expected.record.NodeID: true})...) {
			return errClusterConflict
		}
		message = "A surviving Engine renewed the cluster VIP and its WireGuard workload is ready. The returning Engine’s scheduler, HTTPS proxy and WireGuard workloads are ready. It remains drained."
	case expected.step == automaticOriginalReturned && next == automaticAwaitOriginal:
		message = "The original Engine lost return readiness. Its automatic drain remains in place."
	case (expected.step == automaticWithdrawingNode || expected.step == automaticDispatchWithdrawn || expected.step == automaticAwaitOriginal || expected.step == automaticOriginalReturned) && next == automaticOriginalMissing:
		state, message = "failed", "The original Kubernetes Node is absent or has been replaced. Its workloads remain fenced. The cluster can accept a supported member replacement."
	default:
		return errClusterConflict
	}
	var now int64
	if err := tx.QueryRowContext(ctx, `SELECT floor(extract(epoch FROM clock_timestamp()))::bigint`).Scan(&now); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE engine.cluster_state SET active_operation_id=$1,updated_at=$2 WHERE id=1`, active, now); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET state=$2,current_step=$3,updated_at=$4::bigint,
		error_text=CASE WHEN $2='failed' THEN 'original Node absent or replaced' ELSE NULL END,
		finished_at=CASE WHEN $2='failed' THEN $4::bigint ELSE NULL END WHERE id=$1`, id, state, next, now); err != nil {
		return err
	}
	details := map[string]any{"node_id": expected.record.NodeID, "node_uid": expected.record.NodeUID, "controller": c.holder, "attempt": expected.record.Attempt, "node_resource_version": revision, "host_action_dispatched": false}
	if next == survivingEdgeVerified {
		verified, err := verifyAdmittedDatabaseWriter(ctx, tx, expected.record)
		if err != nil {
			return err
		}
		details["original_database_writer_verified"] = verified
		details["streaming_standbys_verified"] = 2
		delete(details, "node_resource_version")
		details["vip_owner"] = owner
		details["elapsed_ms"] = elapsed.Milliseconds()
		details["admission_id"] = expected.record.AdmissionID
		details["host_repair_generation"] = expected.host.Request.Attempt
	}
	if err = insertClusterEvent(ctx, tx, id, "", expected.record.ClusterID, next, state, message, details, now); err != nil {
		return err
	}
	if err = checkClusterAutomaticRecoveryLease(ctx, tx, c.holder); err != nil {
		return err
	}
	return tx.Commit()
}

func (c *clusterController) reconcileAutomaticNodeIsolation(parent context.Context, runner *kubernetesClusterStepRunner, id string) (resultErr error) {
	started := time.Now()
	ctx, cancel := context.WithTimeout(parent, clusterControllerLeaseAcquireTimeout)
	defer cancel()
	if runner == nil || runner.kube == nil || runner.kube.httpClient == nil || runner.controllerHolder != c.holder {
		return errClusterConflict
	}
	s, err := readAutomaticMaintenance(ctx, c.store.db, c.holder, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	check := "verify_original_ready_majority"
	httpStatus := 0
	defer func() {
		if resultErr == nil {
			return
		}
		var hostCheck originalRepairCheck
		if errors.As(resultErr, &hostCheck) {
			check = hostCheck.Error()
		}
		var probeStatus recoveryProbeHTTPStatus
		if errors.As(resultErr, &probeStatus) {
			httpStatus = int(probeStatus)
		}
		class := "unconfirmed"
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(resultErr, context.DeadlineExceeded):
			class = "deadline"
		case errors.Is(ctx.Err(), context.Canceled) || errors.Is(resultErr, context.Canceled):
			class = "cancelled"
		case httpStatus == http.StatusConflict && probeStatus == 0:
			class = "resource_version_conflict"
		case httpStatus >= 300 && httpStatus < 400:
			class = "redirect_rejected"
		case httpStatus == http.StatusUnauthorized || httpStatus == http.StatusForbidden:
			class = "access_rejected"
		case httpStatus >= 400:
			class = "api_rejected"
		}
		noteCtx, stop := context.WithTimeout(context.WithoutCancel(parent), time.Second)
		defer stop()
		if err := c.recordIsolationWait(noteCtx, s, check, class, httpStatus, time.Since(started)); err != nil {
			resultErr = errors.Join(resultErr, err)
		}
	}()
	if s.step == originalDrainPersisted {
		check = "verify_returning_api_and_storage"
		op := clusterControllerOperation{ID: id, Kind: "node_maintenance", TargetNodeID: s.record.NodeID, Attempt: s.record.Attempt, CurrentStep: s.step}
		node := clusterControllerNode{ID: s.record.NodeID, Name: s.record.NodeName}
		return runner.verifyMaintenanceArtifact(ctx, op, node, newRecoveryPodHTTPClient(clusterControllerLeaseAcquireTimeout))
	}
	// Infrastructure is sampled more often than the full return probe. Report
	// failures before the throttle so runOnce resets the window on this pass.
	if s.step == survivingEdgeVerified && c.lastSharedArtifactError != "" {
		return originalRepairCheck("original shared storage has not recovered its healthy replicas")
	}
	if s.step == survivingEdgeVerified && c.returnSoak.incident == id && c.returnSoak.attempt == s.record.Attempt {
		if since := c.now().Sub(c.returnSoak.last); since >= 0 && since < 5*time.Second {
			return nil
		}
	}
	if s.step == originalAPIStorageVerified || s.step == survivingEdgeVerified {
		kube, responses := scopedRecoveryKubeReader(runner.kube)
		machine, err := originalRecoveryMachine(ctx, c.store.db, s.record)
		if err != nil {
			return err
		}
		check = "verify_original_cohort_and_drain"
		verify := func() error {
			ready, err := observeReturningEngine(ctx, kube, s, machine)
			if err != nil {
				return err
			}
			if !ready || !responses.clean() {
				return errClusterConflict
			}
			return nil
		}
		if err := verify(); err != nil {
			return err
		}
		owners := activeRoleTransferOwners(s.snapshot.Nodes, map[string]bool{s.record.NodeID: true})
		if len(owners) != 2 {
			return errClusterConflict
		}
		check = "verify_surviving_vip_renewal_and_wireguard"
		reader := &kubernetesClusterStepRunner{kube: kube, namespace: runner.namespace}
		owner, err := reader.waitForVIPRoleTransfer(ctx, owners, false, reader.recoveryDeploymentReady)
		if err != nil {
			return err
		}
		// Startup repair retains the normal pinned workloads. Check them on
		// the returning Engine while user work and leadership are still fenced.
		for _, role := range []string{"job-scheduler", "traefik-edge", "wireguard-tunnel"} {
			check = "verify_returning_" + role
			ready, err := reader.recoveryDeploymentReady(ctx, s.record.NodeName, role)
			if err != nil {
				return err
			}
			if !ready {
				return originalRepairCheck(check)
			}
		}
		check = "verify_returning_database_replication"
		var pg clusterNativeObservationObject
		if err := kube.clusterSSHPrivateJSON(ctx, http.MethodGet, clusterSSHStoragePostgresPath, nil, &pg); err != nil {
			return err
		}
		if err := runner.verifyThreeMemberReplication(ctx, pg); err != nil {
			return fmt.Errorf("%w: %w", originalRepairCheck("PostgreSQL requires three ready instances and two streaming standbys under the required synchronous policy"), err)
		}
		check = "recheck_original_cohort_and_drain_after_edge"
		if err := verify(); err != nil {
			return err
		}
		if s.step == survivingEdgeVerified {
			check = "verify_returning_engine_health_window"
			op := clusterControllerOperation{ID: id, Kind: "node_maintenance", TargetNodeID: s.record.NodeID, Attempt: s.record.Attempt, CurrentStep: s.step}
			node := clusterControllerNode{ID: s.record.NodeID, Name: s.record.NodeName}
			// Use a fresh bounded request after witnessing the VIP renewal.
			probeCtx, stop := context.WithTimeout(parent, clusterControllerLeaseAcquireTimeout)
			defer stop()
			if err := runner.verifyMaintenanceArtifact(probeCtx, op, node, newRecoveryPodHTTPClient(clusterControllerLeaseAcquireTimeout)); err != nil {
				return err
			}
			return c.observeAutomaticReturn(probeCtx, s, owner)
		}
		return c.commitAutomaticNodeObservation(ctx, s, survivingEdgeVerified, "", owner, time.Since(started))
	}
	if s.step == originalRepairNeedsOperator || s.step == originalRepairReadbackRequired {
		return nil
	}
	kube, responses := scopedRecoveryKubeReader(runner.kube)
	// A K3s restart may republish startup labels after a host grant. Repair
	// only the existing incident drain before submitting its read-only Job.
	readback := s.step == originalRepairStep && s.host.Request.VerifyOnly && s.host.JobUID == ""
	if s.step == originalRepairStep && !readback {
		check = originalRepairStep
		return c.runOriginalRepair(ctx, kube, responses, s)
	}
	var peers []clusterAutomaticRecoveryNodeBinding
	for _, b := range s.members {
		if b.NodeID != s.record.NodeID {
			peers = append(peers, b)
		}
	}
	ready, err := readRecoveryReadiness(ctx, kube.getClusterAutomaticRecoveryJSON, peers)
	if err != nil {
		return err
	}
	if len(ready) != 2 || ready[0] != "True" || ready[1] != "True" {
		return fmt.Errorf("two original Ready peers required: %w", errClusterConflict)
	}
	path := "/api/v1/nodes/" + s.record.NodeName
	check = "verify_original_node_identity_and_drain"
	var native automaticNamedNode
	if err = kube.getClusterAutomaticRecoveryJSON(ctx, path, &native); err != nil || !responses.clean() || ctx.Err() != nil {
		return errClusterConflict
	}
	meta := clusterSSHStorageMap(native.clusterNativeObservationObject, "metadata")
	identity, ok := clusterSSHStorageMetadata(native.clusterNativeObservationObject, "v1", "Node", "")
	if native.missing || (ok && identity.Name == s.record.NodeName && identity.UID != s.record.NodeUID) {
		if readback {
			return originalRepairCheck("original Node unavailable for reserved readback")
		}
		return c.commitAutomaticNodeStep(ctx, s, automaticOriginalMissing, identity.Revision)
	}
	if !ok || identity.Name != s.record.NodeName || identity.UID != s.record.NodeUID {
		return fmt.Errorf("original Node identity unconfirmed: %w", errClusterConflict)
	}
	roles := clusterRoleLabels(false)
	roles["borealis.io/application-state"] = "drained"
	annotations := clusterSSHStorageMap(meta, "annotations")
	if annotations["etcd.k3s.cattle.io/remove"] != nil || annotations["etcd.k3s.cattle.io/removed-node-name"] != nil {
		return fmt.Errorf("native removal in progress: %w", errClusterConflict)
	}
	reason := automaticDrainReason(id)
	if readback {
		if automaticNodeWithdrawn(meta, id) {
			check = originalRepairStep
			return c.runOriginalRepair(ctx, kube, responses, s)
		}
		check = "verify_incident_drain_before_readback"
		if annotations["borealis.io/drain-reason"] != reason || !resourceConditionTrue(native.clusterNativeObservationObject, "Ready") {
			return errClusterConflict
		}
		machine, err := originalRecoveryMachine(ctx, c.store.db, s.record)
		nodeInfo := clusterSSHStorageMap(clusterSSHStorageMap(native.clusterNativeObservationObject, "status"), "nodeInfo")
		if err != nil || s.host.Request.MachineBinding(machine) != s.host.Request.MachineDigest || clusterSSHStorageText(nodeInfo, "machineID") != machine {
			return originalRepairCheck("cannot restore readback drain on an unverified original machine")
		}
	}
	if s.step == automaticAwaitOriginal || s.step == automaticOriginalReturned {
		check = "verify_returned_machine_and_original_ready_cohort"
		if !resourceConditionTrue(native.clusterNativeObservationObject, "Ready") {
			if s.step == automaticOriginalReturned {
				return c.commitAutomaticNodeStep(ctx, s, automaticAwaitOriginal, identity.Revision)
			}
			return nil
		}
		machine, err := originalRecoveryMachine(ctx, c.store.db, s.record)
		if err != nil {
			return err
		}
		if clusterSSHStorageText(clusterSSHStorageMap(clusterSSHStorageMap(native.clusterNativeObservationObject, "status"), "nodeInfo"), "machineID") != machine {
			return errors.New("returning Node differs from Ubuntu machine recorded at admission")
		}
		if !automaticNodeWithdrawn(meta, id) {
			if annotations["borealis.io/drain-reason"] != nil && annotations["borealis.io/drain-reason"] != reason {
				return errors.New("returning Node carries a different drain")
			}
			return c.commitAutomaticNodeStep(ctx, s, automaticWithdrawingNode, identity.Revision)
		}
		ready, err := observeReturningEngine(ctx, kube, s, machine)
		if err != nil || !responses.clean() || ctx.Err() != nil {
			return fmt.Errorf("cannot confirm original Engine return: %w", errClusterConflict)
		}
		if ready && s.step == automaticAwaitOriginal {
			return c.commitAutomaticNodeStep(ctx, s, automaticOriginalReturned, identity.Revision)
		}
		if ready && s.step == automaticOriginalReturned {
			return c.startOriginalRepair(ctx, runner, kube, s, machine)
		}
		if !ready && s.step == automaticOriginalReturned {
			return c.commitAutomaticNodeStep(ctx, s, automaticAwaitOriginal, identity.Revision)
		}
		return nil
	}
	if !automaticNodeWithdrawn(meta, id) && annotations["borealis.io/drain-reason"] != reason {
		if annotations["borealis.io/drain-reason"] != nil {
			return errors.New("original Node carries a different drain")
		}
		if s.previousWithdrawal {
			machine, err := originalRecoveryMachine(ctx, c.store.db, s.record)
			if err != nil || clusterSSHStorageText(clusterSSHStorageMap(clusterSSHStorageMap(native.clusterNativeObservationObject, "status"), "nodeInfo"), "machineID") != machine {
				return errors.New("cannot reapply automatic drain to an unverified Ubuntu machine")
			}
		} else if clusterSSHStorageMap(meta, "labels")["borealis.io/application-state"] != "active" {
			return errors.New("original Node already has a different maintenance state")
		}
	}
	if s.step == automaticDispatchWithdrawn {
		return c.commitAutomaticNodeStep(ctx, s, automaticWithdrawingNode, identity.Revision)
	}
	if !automaticNodeWithdrawn(meta, id) {
		check = "verify_current_withdrawal_authority"
		current, err := readAutomaticMaintenance(ctx, c.store.db, c.holder, id)
		if err != nil || !reflect.DeepEqual(current, s) {
			return errClusterConflict
		}
		patch := map[string]any{"metadata": map[string]any{"uid": identity.UID, "resourceVersion": identity.Revision, "labels": roles,
			"annotations": map[string]string{"borealis.io/drain-reason": reason}}}
		var result clusterNativeObservationObject
		check = "withdraw_node_eligibility"
		if err := kube.clusterSSHPrivateJSONStatus(ctx, http.MethodPatch, path, patch, &result, &httpStatus); err != nil {
			return fmt.Errorf("Node eligibility update awaiting confirmation: %w", maintenanceRestoreReportedError(err))
		}
		check = "verify_node_eligibility_receipt"
		updated, ok := clusterSSHStorageMetadata(result, "v1", "Node", "")
		if !ok || updated.UID != identity.UID || updated.Name != identity.Name || !automaticNodeWithdrawn(clusterSSHStorageMap(result, "metadata"), id) {
			return fmt.Errorf("could not confirm Node eligibility on original member: %w", errClusterConflict)
		}
		check = "confirm_original_node_eligibility"
		var confirmed clusterNativeObservationObject
		if err := kube.getClusterAutomaticRecoveryJSON(ctx, path, &confirmed); err != nil || !responses.clean() || ctx.Err() != nil {
			return fmt.Errorf("fresh eligibility observation unavailable: %w", errClusterConflict)
		}
		identity, ok = clusterSSHStorageMetadata(confirmed, "v1", "Node", "")
		if !ok || identity.UID != updated.UID || identity.Name != updated.Name || !automaticNodeWithdrawn(clusterSSHStorageMap(confirmed, "metadata"), id) {
			return fmt.Errorf("original Node eligibility changed before confirmation: %w", errClusterConflict)
		}
	}
	if readback {
		// Keep the original reservation and the VerifyOnly request intact.
		check = "record_restored_readback_drain"
		return c.saveOriginalRepair(ctx, s, s.host, originalRepairStep, "original_readback_drain_restored", "Restored the original incident drain. Startup still requires read-only verification.")
	}
	check = "commit_confirmed_node_eligibility"
	return c.commitAutomaticNodeStep(ctx, s, automaticAwaitOriginal, identity.Revision)
}

// The manual operation captured this drain under the cluster lock when it was
// queued. Its verified completion is the receipt even if exit_drain has
// already cleared the node row. Never retire an ambiguous native or host step.
func settleSupersededAutomaticIncident(ctx context.Context, tx *sql.Tx, op clusterControllerOperation, target string, now int64) error {
	id := cleanText(op.Payload["supersedes_automatic_incident"])
	if !vipScopeUUID(id) {
		return nil
	}
	completion := "operator_recovery_completed"
	message := "The approved recovery operation completed for this Engine."
	var automatic, deferred bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM engine.cluster_operation_events WHERE operation_id=$1
		AND event_type='original_return_soak_completed' AND details_json::jsonb->>'restore_operation'=$2),
		COALESCE((SELECT details_json::jsonb->>'agent_check'=$3 FROM engine.cluster_operation_events WHERE operation_id=$1
		AND event_type='original_return_soak_completed' AND details_json::jsonb->>'restore_operation'=$2 ORDER BY id DESC LIMIT 1),false)`,
		id, op.ID, recoveryAgentsOfflineEvent).Scan(&automatic, &deferred); err != nil {
		return err
	}
	if automatic {
		completion = "automatic_recovery_completed"
		message = "The original Engine passed its recovery checks and automatically resumed normal placement."
		if deferred {
			completion = originalDeferredAgentCheck
			message = "The original Engine resumed normal placement. Device traffic will be checked when an Agent reconnects."
		}
	}
	var cluster string
	err := tx.QueryRowContext(ctx, `UPDATE engine.cluster_operations o SET state='succeeded', current_step=$15,
        finished_at=$4,updated_at=$4,error_text=NULL FROM engine.cluster_state c
        WHERE c.id=1 AND c.active_operation_id=$1 AND o.id=$2 AND o.target_node_id=$3 AND o.kind='node_maintenance'
        AND o.state IN ('waiting','failed') AND o.current_step IN ($5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
        AND o.payload_json::jsonb#>>'{automatic_recovery,admission_operation_id}'=COALESCE(c.config_json::jsonb->>'current_admission_operation_id',NULLIF($16::text,''))
        AND o.payload_json::jsonb#>>'{automatic_recovery,cluster_id}'=c.cluster_id
        AND EXISTS(SELECT 1 FROM engine.cluster_operation_events e WHERE e.operation_id=o.id AND e.cluster_id=c.cluster_id
          AND e.event_type=o.current_step AND (e.details_json::jsonb->'host_action_dispatched'='false'::jsonb OR e.details_json::jsonb->'terminal_execution_fenced'='true'::jsonb))
        RETURNING c.cluster_id`, op.ID, id, target, now, automaticDispatchWithdrawn, automaticAwaitOriginal, automaticOriginalMissing, automaticOriginalReturned, originalDrainPersisted, originalRepairNeedsOperator, originalRepairReadbackRequired, originalRepairStep, originalAPIStorageVerified, survivingEdgeVerified, completion, removedAdmissionForSettlement(op, target)).Scan(&cluster)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return insertClusterEvent(ctx, tx, id, "", cluster, completion, "succeeded", message,
		map[string]any{"operator_operation": op.ID, "node_id": target, "kind": op.Kind}, now)
}

// Keep one event per changed observation. Only fixed internal check and class
// names and numerical response status enter durable evidence.
func (c *clusterController) recordIsolationWait(ctx context.Context, s automaticMaintenanceState, check, class string, status int, elapsed time.Duration) error {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	id := s.record.OperationID
	if err = lockClusterAutomaticRecovery(ctx, tx, id); err != nil {
		return err
	}
	current, err := readAutomaticMaintenance(ctx, tx, c.holder, id)
	if err != nil || !reflect.DeepEqual(current, s) {
		return err
	}
	message := fmt.Sprintf("%s: %s (HTTP %d)", check, class, status)
	var now int64
	err = tx.QueryRowContext(ctx, `UPDATE engine.cluster_operations SET error_text=$2,updated_at=floor(extract(epoch FROM clock_timestamp()))::bigint
        WHERE id=$1 AND error_text IS DISTINCT FROM $2 RETURNING updated_at`, id, message).Scan(&now)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = insertClusterEvent(ctx, tx, id, "", s.record.ClusterID, "automatic_isolation_wait", s.state,
		"Automatic maintenance is waiting for confirmation.", map[string]any{
			"step": s.step, "check": check, "classification": class, "http_status": status, "elapsed_ms": elapsed.Milliseconds(), "controller": c.holder,
			"node_id": s.record.NodeID, "node_uid": s.record.NodeUID, "attempt": s.record.Attempt, "host_action_dispatched": s.host.Grant != "" || s.host.Request.VerifyOnly,
			"native_write_may_have_occurred": s.step == automaticWithdrawingNode || (s.step == originalRepairStep && s.host.Request.VerifyOnly)}, now); err != nil {
		return err
	}
	if err = checkClusterAutomaticRecoveryLease(ctx, tx, c.holder); err != nil {
		return err
	}
	return tx.Commit()
}

// Recovery reads the exact active Deployment. Never follow a redirect with the
// controller credential or treat a partial/malformed native reply as readiness.
func (r *kubernetesClusterStepRunner) recoveryDeploymentReady(ctx context.Context, node, app string) (bool, error) {
	return r.selectedDeploymentReady(ctx, node, app, "")
}
func (r *kubernetesClusterStepRunner) selectedDeploymentReady(ctx context.Context, node, app, expectedUID string) (bool, error) {
	if !clusterControllerNodeRegex.MatchString(node) || !textInSet(app, "wireguard-tunnel", "job-scheduler", "traefik-edge") || r.namespace != "borealis" {
		return false, errClusterConflict
	}
	name := nodeWorkloadDeploymentName(app, node)
	var deployment clusterNativeObservationObject
	var code int
	if err := r.kube.clusterSSHPrivateJSONStatus(ctx, http.MethodGet, maintenanceAPIOwnerPrefix+"deployments/"+name, nil, &deployment, &code); err != nil {
		if code >= 300 {
			return false, recoveryProbeHTTPStatus(code)
		}
		return false, err
	}
	id, ok := selectedDeploymentIdentity(deployment, node, app)
	if !ok || expectedUID != "" && id.UID != expectedUID {
		return false, errClusterConflict
	}
	meta, spec := clusterSSHStorageMap(deployment, "metadata"), clusterSSHStorageMap(deployment, "spec")
	status := clusterSSHStorageMap(deployment, "status")
	generation, _ := clusterSSHStorageInteger(meta["generation"])
	observed, _ := clusterSSHStorageInteger(status["observedGeneration"])
	replicas, _ := clusterSSHStorageInteger(spec["replicas"])
	ready, _ := clusterSSHStorageInteger(status["readyReplicas"])
	available, _ := clusterSSHStorageInteger(status["availableReplicas"])
	updated, _ := clusterSSHStorageInteger(status["updatedReplicas"])
	return generation > 0 && generation == observed && replicas == 1 && ready == 1 && available == 1 && updated == 1 && recoverySingleReplica(status), nil
}

// Check the same selector and scheduling constraints before scaling and on readback.
func selectedDeploymentIdentity(deployment map[string]any, node, app string) (clusterSSHStorageIdentity, bool) {
	id, ok := clusterSSHStorageMetadata(deployment, "apps/v1", "Deployment", "borealis")
	meta := clusterSSHStorageMap(deployment, "metadata")
	labels := clusterSSHStorageMap(meta, "labels")
	if !ok || id.Name != nodeWorkloadDeploymentName(app, node) || !recoveryApplicationLabels(labels, app, node) {
		return id, false
	}
	spec := clusterSSHStorageMap(deployment, "spec")
	template := clusterSSHStorageMap(clusterSSHStorageMap(spec, "template"), "spec")
	affinity := clusterSSHStorageMap(clusterSSHStorageMap(template, "affinity"), "nodeAffinity")
	required := clusterSSHStorageMap(affinity, "requiredDuringSchedulingIgnoredDuringExecution")
	// reconcile-node-workloads.py uses exactly one required hostname term.
	terms := anySlice(required["nodeSelectorTerms"])
	if len(terms) != 1 {
		return id, false
	}
	term, _ := terms[0].(map[string]any)
	pinned := false
	for _, item := range anySlice(term["matchExpressions"]) {
		expr, _ := item.(map[string]any)
		if expr["key"] == "kubernetes.io/hostname" && expr["operator"] == "In" && clusterSSHStorageStrings(expr["values"], node) {
			pinned = true
		}
	}
	if !pinned || (template["nodeName"] != nil && template["nodeName"] != node) {
		return id, false
	}
	return id, true
}
