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
)

// Older admissions have no independent volume reference. They retain the
// existing operator restore procedure and cannot issue an artifact challenge.
var errLegacyArtifactRestore = errors.New("maintenance predates the shared-storage reference")

type clusterRecoveryArtifactAuthority struct {
	clusterRecoveryArtifactReference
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
	err := db.QueryRowContext(ctx, `SELECT c.cluster_id,c.active_size,c.desired_size,o.current_step,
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
	JOIN engine.cluster_operations o ON o.id=c.active_operation_id
	JOIN engine.cluster_nodes n ON n.id=o.target_node_id AND n.membership_state='Active' AND n.application_state='drained'
	LEFT JOIN engine.cluster_operation_events e ON e.operation_id=c.config_json::jsonb->>'current_admission_operation_id'
		AND e.cluster_id=c.cluster_id AND e.event_type='membership_admitted'
	WHERE c.id=1 AND c.enabled=1 AND c.hmr_state='inactive'
	AND o.id=$3 AND o.target_node_id=$4 AND o.attempt=$5 AND o.kind='node_maintenance'
	AND o.state='running' AND o.payload_json::jsonb->>'action'='exit'
	AND o.current_step IN ('node:'||n.id||':minimum_ready_soak','node:'||n.id||':minimum_role_soak')
	AND l.expires_at>floor(extract(epoch FROM clock_timestamp()))::bigint`,
		clusterControllerLeaseName, holder, operationID, nodeID, attempt).Scan(&s.ClusterID, &activeSize, &desiredSize, &step, &s.AdmissionID, &originPresent, &markerPresent, &marker, &origin, &status, &recorded, &roster)
	if errors.Is(err, sql.ErrNoRows) {
		return authority, fmt.Errorf("shared-storage check requires the current restore and controller lease: %w", errClusterConflict)
	}
	if err != nil {
		if ctx.Err() != nil {
			return authority, ctx.Err()
		}
		return authority, fmt.Errorf("could not read shared-storage restore authority: %w", errClusterUnavailable)
	}
	if !markerPresent && status == "" && recorded == "" && (!originPresent || (activeSize != 3 && s.AdmissionID == "")) {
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
	member, err := readAutomaticRecoveryAdmittedNode(ctx, db, s, nodeID, holder)
	if err != nil {
		return authority, fmt.Errorf("original member identity unavailable for shared-storage check: %w", errClusterConflict)
	}
	return clusterRecoveryArtifactAuthority{clusterRecoveryArtifactReference: reference, AdmissionID: s.AdmissionID, Step: step, Node: member}, nil
}

func (r *kubernetesClusterStepRunner) verifyMaintenanceArtifact(ctx context.Context, op clusterControllerOperation, node clusterControllerNode, client *http.Client) error {
	if op.Kind != "node_maintenance" || cleanText(op.Payload["action"]) != "exit" {
		return nil
	}
	if r.db == nil || r.kube == nil || r.kube.httpClient == nil || r.namespace != "borealis" || node.ID != op.TargetNodeID {
		return errClusterConflict
	}
	start := time.Now()
	authority, err := readRecoveryArtifactAuthority(ctx, r.db, r.controllerHolder, op.ID, op.Attempt, node.ID)
	if errors.Is(err, errLegacyArtifactRestore) {
		return nil
	}
	if err != nil {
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
		return fmt.Errorf("returning API Pod or its original storage is unavailable: %w", err)
	}
	if !responses.clean() {
		return errors.New("returning API Pod or storage lookup did not finish cleanly")
	}
	request := clusterRecoveryArtifactRequest{
		Version: 1, ID: newClusterUUID(), OperationID: op.ID, Attempt: op.Attempt, Step: op.CurrentStep, AdmissionID: authority.AdmissionID,
		Node: authority.Node, Pod: target.Pod, PodUID: target.PodUID, ArtifactID: authority.ArtifactID,
		ExpiresAt: time.Now().Add(clusterControllerLeaseAcquireTimeout).Unix(),
	}
	digest, err := readMaintenanceArtifactRPC(timeout, client, target, request, os.Getenv("BOREALIS_OPERATOR_SECRET"))
	if err != nil {
		return fmt.Errorf("returning API Pod failed the shared-storage read after %d ms: %w", time.Since(start).Milliseconds(), err)
	}
	if digest != authority.ManifestSHA256 {
		return errors.New("returning API Pod read unexpected shared-storage contents")
	}
	verified, err := check()
	if err != nil || verified != target || !responses.clean() {
		return errors.New("returning API Pod or mounted volume changed during the shared-storage read")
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
		return errors.New("shared-storage read lost its original restore authority")
	}
	err = insertClusterEvent(timeout, tx, op.ID, "", authority.Node.ClusterID, "maintenance_shared_storage_verified", "running", "Returning Engine read the expected file from its original shared volume.", map[string]any{
		"step": op.CurrentStep, "attempt": op.Attempt, "node_id": node.ID, "pod_uid": target.PodUID, "elapsed_ms": time.Since(start).Milliseconds(),
	}, time.Now().Unix())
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
		return "", fmt.Errorf("storage check returned HTTP %d", response.StatusCode)
	}
	if readErr != nil || closeErr != nil || ctx.Err() != nil || len(wire) > clusterRecoveryArtifactWireLimit || response.Header.Get("Content-Type") != clusterSSHSourceBrokerMedia {
		return "", errors.New("storage check response was incomplete or invalid")
	}
	return decodeRecoveryArtifactResponse(secret, q, wire, time.Now())
}
