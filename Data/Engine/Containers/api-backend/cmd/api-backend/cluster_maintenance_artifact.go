package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Older admissions have no independent volume reference. They retain the
// existing operator restore procedure and cannot issue an artifact challenge.
var errLegacyArtifactRestore = errors.New("maintenance predates the shared-storage reference")

const originalAPIStorageVerified = "original_api_storage_verified"

// A probe rejection carries only its numeric status. No remote body or URL
// enters the durable recovery event.
type recoveryProbeHTTPStatus int

func (status recoveryProbeHTTPStatus) Error() string {
	return fmt.Sprintf("probe returned HTTP %d", status)
}
func (status recoveryProbeHTTPStatus) Unwrap() error { return errClusterConflict }

type clusterRecoveryArtifactAuthority struct {
	clusterRecoveryArtifactReference
	Original    clusterbootstrap.OriginalEngineRepair
	Revision    string
	AdmissionID string
	Step        string
	Node        clusterAutomaticRecoveryNodeBinding
}

func readRecoveryArtifactAuthority(ctx context.Context, db clusterAutomaticRecoveryReader, holder, operationID string, attempt int64, nodeID string) (clusterRecoveryArtifactAuthority, error) {
	var authority clusterRecoveryArtifactAuthority
	if db == nil || holder == "" || !vipScopeUUID(operationID) || !vipScopeUUID(nodeID) || attempt < 1 {
		return authority, errClusterConflict
	}
	var s clusterAutomaticRecoverySnapshot
	var originPresent, markerPresent bool
	var marker, origin, recorded, status, roster, step string
	var activeSize, desiredSize int
	var revision string
	err := db.QueryRowContext(ctx, `SELECT c.xmin::text,c.cluster_id,c.active_size,c.desired_size,o.current_step,
		COALESCE(c.config_json::jsonb->>'current_admission_operation_id',''),
		c.config_json::jsonb ? 'recovery_artifact_origin',
		c.config_json::jsonb ? 'current_recovery_artifact_admission_id',
		COALESCE(c.config_json::jsonb->>'current_recovery_artifact_admission_id',''),
		COALESCE((c.config_json::jsonb->'recovery_artifact_origin')::text,''),
		COALESCE(e.details_json::jsonb->>'recovery_artifact_status',''),
		COALESCE((e.details_json::jsonb->'recovery_artifact')::text,''),
		(SELECT json_agg(json_build_object('ID',n.id,'Name',n.node_name) ORDER BY n.id)::text
		 FROM engine.cluster_nodes n WHERE n.membership_state='Active')
	FROM engine.cluster_state c
	JOIN engine.cluster_application_leases l ON l.name=$1 AND l.holder=$2
	JOIN engine.cluster_operations o ON o.id=$3
	JOIN engine.cluster_nodes n ON n.id=o.target_node_id AND n.membership_state='Active'
	LEFT JOIN engine.cluster_operation_events e ON e.operation_id=c.config_json::jsonb->>'current_admission_operation_id'
		AND e.cluster_id=c.cluster_id AND e.event_type='membership_admitted'
	WHERE c.id=1 AND c.enabled=1 AND c.hmr_state='inactive'
	AND o.target_node_id=$4 AND o.attempt=$5 AND o.kind='node_maintenance'
	AND ((n.application_state='drained' AND o.id=c.active_operation_id AND o.state='running' AND o.payload_json::jsonb->>'action'='exit'
	      AND o.current_step IN ('node:'||n.id||':minimum_ready_soak','node:'||n.id||':minimum_role_soak'))
	     OR (n.application_state='drained' AND c.active_operation_id IS NULL AND o.state='waiting' AND o.current_step IN ($6,$7))
	     OR (n.application_state='active' AND COALESCE(n.drain_reason,'')='' AND c.active_operation_id IS NULL AND o.state='succeeded' AND o.current_step=$8
	         AND o.payload_json::jsonb#>>'{automatic_recovery,admission_operation_id}'=c.config_json::jsonb->>'current_admission_operation_id'
	         AND o.payload_json::jsonb#>>'{automatic_recovery,node_uid}' IS NOT NULL
	         AND EXISTS(SELECT 1 FROM engine.cluster_operation_events done JOIN engine.cluster_operations child
	             ON child.id=done.details_json::jsonb->>'operator_operation' AND child.state='succeeded' AND child.kind='node_maintenance'
	             AND child.target_node_id=n.id AND child.payload_json::jsonb->>'supersedes_automatic_incident'=o.id
	             AND child.payload_json::jsonb->>'action'='exit'
	             WHERE done.cluster_id=c.cluster_id AND done.operation_id=o.id AND done.event_type=$8)
	         AND NOT EXISTS(SELECT 1 FROM engine.cluster_operations newer WHERE newer.target_node_id=n.id AND newer.kind='node_maintenance'
	              AND newer.payload_json::jsonb ? 'automatic_recovery' AND (newer.created_at,newer.id)>(o.created_at,o.id))))
	AND l.expires_at>floor(extract(epoch FROM clock_timestamp()))::bigint`,
		clusterControllerLeaseName, holder, operationID, nodeID, attempt, originalDrainPersisted, survivingEdgeVerified, originalDeferredAgentCheck).Scan(&revision, &s.ClusterID, &activeSize, &desiredSize, &step, &s.AdmissionID, &originPresent, &markerPresent, &marker, &origin, &status, &recorded, &roster)
	if errors.Is(err, sql.ErrNoRows) {
		return authority, fmt.Errorf("shared-storage check requires the current restore and controller lease: %w", errClusterConflict)
	}
	if err != nil {
		if ctx.Err() != nil {
			return authority, ctx.Err()
		}
		return authority, fmt.Errorf("could not read shared-storage restore authority: %w", errClusterUnavailable)
	}
	if step != originalDeferredAgentCheck && step != originalDrainPersisted && step != survivingEdgeVerified && !markerPresent && status == "" && recorded == "" && (!originPresent || (activeSize != 3 && s.AdmissionID == "")) {
		return authority, errLegacyArtifactRestore
	}
	if !originPresent || !markerPresent || !vipScopeUUID(marker) || marker != s.AdmissionID || status != "required" ||
		activeSize != 3 || desiredSize != 3 || json.Unmarshal([]byte(roster), &s.Nodes) != nil || len(s.Nodes) != 3 {
		return authority, fmt.Errorf("original shared-storage admission is missing or no longer current: %w", errClusterConflict)
	}
	reference, err := parseClusterRecoveryArtifactReference([]byte(recorded))
	if err != nil || recorded != origin {
		return authority, fmt.Errorf("shared-storage reference differs from the original conversion: %w", errClusterConflict)
	}
	authority.clusterRecoveryArtifactReference = reference
	authority.AdmissionID, authority.Step = s.AdmissionID, step
	if step == originalDrainPersisted || step == survivingEdgeVerified {
		incident, err := readAutomaticMaintenance(ctx, db, holder, operationID)
		if err != nil || incident.step != step || incident.snapshot.Revision != revision || incident.record.Attempt != attempt ||
			incident.host.JobUID == "" || !textInSet(incident.host.Outcome, "joined_drained", "founding_native_drain") {
			return authority, fmt.Errorf("original startup repair evidence unavailable: %w", errClusterConflict)
		}
		for _, member := range incident.members {
			if member.NodeID == nodeID && member.NodeUID == incident.record.NodeUID {
				authority.Original, authority.Node, authority.Revision = incident.host.Request, member, revision
				return authority, nil
			}
		}
		return authority, errClusterConflict
	}
	member, err := readAutomaticRecoveryAdmittedNode(ctx, db, s, nodeID, holder)
	if err != nil {
		return authority, fmt.Errorf("original member identity unavailable for shared-storage check: %w", errClusterConflict)
	}
	authority.Node = member
	if step == originalDeferredAgentCheck {
		var payload string
		if err := db.QueryRowContext(ctx, `SELECT payload_json FROM engine.cluster_operations WHERE id=$1`, operationID).Scan(&payload); err != nil {
			return authority, err
		}
		record, err := parseClusterAutomaticRecovery(parseClusterJSON(payload))
		var stored struct {
			Host originalHostRepair `json:"original_host_repair"`
		}
		if err != nil || record.OperationID != operationID || record.AdmissionID != s.AdmissionID || record.ClusterID != s.ClusterID ||
			record.NodeUID != member.NodeUID || record.KubeSystemUID != member.KubeSystemUID || record.NodeID != nodeID || record.Attempt != attempt ||
			json.Unmarshal([]byte(payload), &stored) != nil || !stored.Host.valid(record) || stored.Host.JobUID == "" ||
			!textInSet(stored.Host.Outcome, "joined_drained", "founding_native_drain") {
			return authority, errClusterConflict
		}
		authority.Original, authority.Revision = stored.Host.Request, revision
	}
	return authority, nil
}

func (r *kubernetesClusterStepRunner) verifyMaintenanceArtifact(ctx context.Context, op clusterControllerOperation, node clusterControllerNode, client *http.Client) error {
	postReturn := op.CurrentStep == originalDeferredAgentCheck
	agentCheck := op.CurrentStep == survivingEdgeVerified || postReturn
	automatic := op.CurrentStep == originalDrainPersisted || agentCheck
	if op.Kind != "node_maintenance" || (!automatic && cleanText(op.Payload["action"]) != "exit") {
		return nil
	}
	if r.db == nil || r.kube == nil || r.kube.httpClient == nil || r.namespace != "borealis" || node.ID != op.TargetNodeID {
		return errClusterConflict
	}
	start := time.Now()
	var agent *recoveryAgentTarget
	if agentCheck {
		var err error
		agent, err = selectRecoveryAgent(ctx, r.db, "")
		if err != nil || (postReturn && agent == nil) {
			return err
		}
	}
	authority, err := readRecoveryArtifactAuthority(ctx, r.db, r.controllerHolder, op.ID, op.Attempt, node.ID)
	if !automatic && errors.Is(err, errLegacyArtifactRestore) {
		return nil
	}
	if err != nil {
		if automatic {
			// This reader classifies storage and SQL errors before returning.
			return originalRepairCheck(err.Error())
		}
		return err
	}
	if authority.Step != op.CurrentStep {
		return errClusterConflict
	}
	kube, responses := scopedRecoveryKubeReader(r.kube)
	get := func(ctx context.Context, path string, out any) error {
		return kube.clusterSSHPrivateJSON(ctx, http.MethodGet, path, nil, out)
	}
	timeout, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	check := func() (clusterRecoveryArtifactTarget, error) {
		return readMaintenanceArtifactTarget(timeout, get, authority)
	}
	target, err := check()
	if err != nil {
		if automatic {
			// The native reader emits only fixed resource kinds and check results.
			return originalRepairCheck(err.Error())
		}
		return fmt.Errorf("returning API Pod or its original storage is unavailable: %w", err)
	}
	if !responses.clean() {
		return originalRepairCheck("returning API Pod or storage lookup did not finish cleanly")
	}
	if automatic {
		for _, path := range []string{"/startup", "/live", "/ready"} {
			if err := recoveryApplicationProbeHTTP(timeout, client, target.PodIP, target.Port, path); err != nil {
				return fmt.Errorf("%w: %w", originalRepairCheck("returning API probe failed at "+path), err)
			}
		}
	}
	request := clusterRecoveryArtifactRequest{
		Version: 1, ID: newClusterUUID(), OperationID: op.ID, Attempt: op.Attempt, Step: op.CurrentStep, AdmissionID: authority.AdmissionID,
		Node: authority.Node, Pod: target.Pod, PodUID: target.PodUID, ArtifactID: authority.ArtifactID,
		ExpiresAt: time.Now().Add(clusterControllerLeaseAcquireTimeout).Unix(),
	}
	if agent != nil {
		request.Version, request.Agent = 2, agent
	} else if agentCheck {
		request.Version = 3
	}
	digest, err := readMaintenanceArtifactRPC(timeout, client, target, request, os.Getenv("BOREALIS_OPERATOR_SECRET"))
	if err != nil {
		if agent != nil {
			return fmt.Errorf("%w: %w", originalRepairCheck("returning Engine did not confirm the assigned Agent challenge"), err)
		}
		return fmt.Errorf("%w after %d ms: %w", originalRepairCheck("returning API Pod failed the authenticated shared-storage read"), time.Since(start).Milliseconds(), err)
	}
	if digest != authority.ManifestSHA256 {
		return originalRepairCheck("returning API Pod read unexpected shared-storage contents")
	}
	verified, err := check()
	if automatic && err != nil {
		return originalRepairCheck("after storage read: " + err.Error())
	}
	if err != nil || verified != target || !responses.clean() {
		return originalRepairCheck("returning API Pod or mounted volume changed during the shared-storage read")
	}
	tx, err := r.db.BeginTx(timeout, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockClusterAutomaticRecovery(timeout, tx, op.ID); err != nil {
		return err
	}
	current, err := readRecoveryArtifactAuthority(timeout, tx, r.controllerHolder, op.ID, op.Attempt, node.ID)
	if err != nil || current != authority {
		return originalRepairCheck("shared-storage read lost its original restore authority")
	}
	event, state, message := "maintenance_shared_storage_verified", "running", "Returning Engine read the expected file from its original shared volume."
	now := time.Now().Unix()
	details := map[string]any{"step": op.CurrentStep, "attempt": op.Attempt, "node_id": node.ID, "pod_uid": target.PodUID, "elapsed_ms": time.Since(start).Milliseconds()}
	if agent != nil {
		selected, err := selectRecoveryAgent(timeout, tx, agent.GUID)
		if err != nil || selected == nil || *selected != *agent {
			return originalRepairCheck("Agent assignment changed during the returning Engine check")
		}
		event, state, message = recoveryAgentPathEvent, "waiting", "The returning Engine reached an enrolled Agent through its current Site Worker and verified a fresh signed response."
		details["request_id"] = request.ID
	} else if agentCheck {
		selected, err := selectRecoveryAgent(timeout, tx, "")
		if err != nil {
			return err
		}
		if selected != nil {
			return originalRepairCheck("an Agent returned during the shared-storage check")
		}
		event, state, message = recoveryAgentsOfflineEvent, "waiting", "The returning Engine passed its API and shared-storage checks. Device traffic will be checked when an Agent returns."
	} else if automatic {
		event, state, message = originalAPIStorageVerified, "waiting", "The original Engine passed API startup, liveness and readiness checks and read the expected shared file. Placement and roles remain drained."
		if _, err := tx.ExecContext(timeout, `UPDATE engine.cluster_operations SET current_step=$2,updated_at=$3,error_text=NULL WHERE id=$1`, op.ID, event, now); err != nil {
			return err
		}
		details["controller"], details["node_uid"], details["volume_uid"] = r.controllerHolder, authority.Node.NodeUID, authority.PVUID
		details["host_action_dispatched"], details["terminal_execution_fenced"] = false, true
	}
	if postReturn {
		if _, err := tx.ExecContext(timeout, `UPDATE engine.cluster_operations SET current_step='automatic_recovery_completed',updated_at=$2 WHERE id=$1 AND current_step=$3`, op.ID, now, originalDeferredAgentCheck); err != nil {
			return err
		}
		event, state, message = "post_return_agent_path_verified", "succeeded", "The recovered Engine verified fresh signed traffic from an enrolled Agent after devices returned."
	}
	if agentCheck {
		// A previous proof can suppress a duplicate audit entry only after
		// the current Pod, shared file and current Agent path passed again.
		scope := map[string]any{"attempt": op.Attempt, "node_id": node.ID, "node_uid": authority.Node.NodeUID,
			"pod_uid": target.PodUID, "volume_uid": authority.PVUID, "controller": r.controllerHolder}
		if agent != nil {
			scope["device_guid"], scope["worker_guid"], scope["route_generation"] = agent.GUID, agent.Worker, agent.Generation
			scope["fingerprint"], scope["site_id"] = agent.Fingerprint, agent.Site
		}
		for key, value := range scope {
			details[key] = value
		}
		var duplicate bool
		err := tx.QueryRowContext(timeout, `SELECT coalesce((SELECT event_type=$2 AND details_json::jsonb @> $3::jsonb
			FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type IN ($4,$5)
			ORDER BY id DESC LIMIT 1), false)`, op.ID, event, marshalClusterJSON(scope), recoveryAgentPathEvent, recoveryAgentsOfflineEvent).Scan(&duplicate)
		if err != nil || duplicate {
			return err
		}
	}
	err = insertClusterEvent(timeout, tx, op.ID, "", authority.Node.ClusterID, event, state, message, details, now)
	if err != nil {
		return err
	}
	if err := checkClusterAutomaticRecoveryLease(timeout, tx, r.controllerHolder); err != nil {
		return err
	}
	return tx.Commit()
}

// The endpoint comes from the verified Pod. Never send a bearer credential or
// follow redirects, including redirects to another Pod on the same network.
func readMaintenanceArtifactRPC(ctx context.Context, client *http.Client, target clusterRecoveryArtifactTarget, q clusterRecoveryArtifactRequest, secret string) (string, error) {
	if client == nil || !recoveryApplicationIP(target.PodIP) || target.Port < 1 || target.Port > 65535 || target.PodUID != q.PodUID || target.Pod != q.Pod {
		return "", errClusterConflict
	}
	body, err := encodeRecoveryArtifactRequest(secret, q, time.Now())
	if err != nil {
		return "", err
	}
	address := net.JoinHostPort(target.PodIP, strconv.Itoa(target.Port))
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+address+clusterRecoveryArtifactPath, bytes.NewReader(body))
	if err != nil {
		return "", errClusterConflict
	}
	request.Header.Set("Content-Type", clusterSSHSourceBrokerMedia)
	response, err := client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return "", context.DeadlineExceeded
		}
		return "", fmt.Errorf("could not reach the returning API Pod: %w", errClusterUnavailable)
	}
	wire, readErr := io.ReadAll(io.LimitReader(response.Body, clusterRecoveryArtifactWireLimit+1))
	closeErr := response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", recoveryProbeHTTPStatus(response.StatusCode)
	}
	if readErr != nil || closeErr != nil || ctx.Err() != nil || len(wire) > clusterRecoveryArtifactWireLimit || response.Header.Get("Content-Type") != clusterSSHSourceBrokerMedia {
		return "", errors.New("storage check response was incomplete or invalid")
	}
	return decodeRecoveryArtifactResponse(secret, q, wire, time.Now())
}
