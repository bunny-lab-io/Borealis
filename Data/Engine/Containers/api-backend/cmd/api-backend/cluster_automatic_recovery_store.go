package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"time"
)

type clusterAutomaticRecoveryReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type clusterAutomaticRecoverySnapshot struct {
	Revision    string
	ClusterID   string
	AdmissionID string
	Nodes       []clusterControllerNode
}

func readClusterAutomaticRecoverySnapshot(ctx context.Context, db clusterAutomaticRecoveryReader, holder string) (clusterAutomaticRecoverySnapshot, int64, error) {
	var s clusterAutomaticRecoverySnapshot
	var now int64
	err := db.QueryRowContext(ctx, `SELECT c.xmin::text,c.cluster_id,floor(extract(epoch FROM clock_timestamp()))::bigint,
 c.config_json::jsonb->>'current_admission_operation_id'
 FROM engine.cluster_state c JOIN engine.cluster_application_leases l ON l.name=$1
 WHERE c.id=1 AND c.enabled=1 AND c.active_size=3 AND c.desired_size=3 AND c.hmr_state='inactive'
 AND c.status IN ('Healthy','Degraded Quorum','Degraded Database') AND COALESCE(c.active_operation_id,'')=''
 AND l.holder=$2 AND l.expires_at>floor(extract(epoch FROM clock_timestamp()))::bigint`, clusterControllerLeaseName, holder).Scan(&s.Revision, &s.ClusterID, &now, &s.AdmissionID)
	if err != nil || !vipScopeUUID(s.ClusterID) || !vipScopeUUID(s.AdmissionID) {
		return s, 0, errClusterConflict
	}
	rows, err := db.QueryContext(ctx, `SELECT id,node_name,application_state,COALESCE(drain_reason,'')
 FROM engine.cluster_nodes WHERE membership_state='Active' ORDER BY id`)
	if err != nil {
		return s, 0, errClusterConflict
	}
	defer rows.Close()
	for rows.Next() {
		var n clusterControllerNode
		if rows.Scan(&n.ID, &n.Name, &n.ApplicationState, &n.DrainReason) != nil || !clusterUUIDRE.MatchString(n.ID) ||
			!clusterControllerNodeRegex.MatchString(n.Name) || n.ApplicationState != "active" || n.DrainReason != "" {
			return s, 0, errClusterConflict
		}
		s.Nodes = append(s.Nodes, n)
	}
	if rows.Err() != nil || len(s.Nodes) != 3 {
		return s, 0, errClusterConflict
	}
	return s, now, nil
}

// Only the latest completed topology operation can identify this cohort. A
// legacy or invitation-only admission without native identity evidence cannot
// be backfilled by observing a Node after an incident.
func readAutomaticRecoveryAdmittedNodes(ctx context.Context, db clusterAutomaticRecoveryReader, s clusterAutomaticRecoverySnapshot, holder string) ([]clusterAutomaticRecoveryNodeBinding, error) {
	var details, digest, originalHolder string
	var attempt int64
	err := db.QueryRowContext(ctx, `SELECT (SELECT CASE WHEN octet_length(e.details_json)<=16384 THEN e.details_json END FROM engine.cluster_operation_events e
 WHERE e.operation_id=o.id AND e.cluster_id=$2 AND e.event_type='membership_admitted'
),o.attempt,encode(sha256(convert_to(o.payload_json,'UTF8')),'hex'),o.payload_json::jsonb#>>'{ssh_preparation_authorization,controller_holder}'
 FROM engine.cluster_operations o WHERE o.id=$1 AND o.kind='ssh_onboarding' AND o.state='succeeded'
 AND o.current_step='complete' AND octet_length(o.payload_json)<=262144`, s.AdmissionID, s.ClusterID).Scan(&details, &attempt, &digest, &originalHolder)
	var raw json.RawMessage
	if err != nil || clusterBootstrapObject([]byte(details), map[string]any{"admitted_members": &raw}) != nil {
		return nil, errClusterConflict
	}
	receipt, err := parseClusterSSHAdmittedMembers(raw)
	if err != nil || receipt.OperationID != s.AdmissionID || receipt.ClusterID != s.ClusterID || receipt.Attempt != attempt || receipt.Controller != originalHolder ||
		receipt.PayloadSHA256 != digest || len(s.Nodes) != len(receipt.Members) {
		return nil, errClusterConflict
	}
	bindings := make([]clusterAutomaticRecoveryNodeBinding, 0, len(receipt.Members))
	for _, member := range receipt.Members {
		if clusterNodeByID(s.Nodes, member.NodeID).Name != member.NodeName {
			return nil, errClusterConflict
		}
		bindings = append(bindings, clusterAutomaticRecoveryNodeBinding{ClusterID: receipt.ClusterID, KubeSystemUID: receipt.KubeSystemUID, NodeID: member.NodeID, NodeName: member.NodeName, NodeUID: member.NodeUID, Controller: holder})
	}
	return bindings, nil
}

func readAutomaticRecoveryAdmittedNode(ctx context.Context, db clusterAutomaticRecoveryReader, s clusterAutomaticRecoverySnapshot, nodeID, holder string) (clusterAutomaticRecoveryNodeBinding, error) {
	bindings, err := readAutomaticRecoveryAdmittedNodes(ctx, db, s, holder)
	if err != nil {
		return clusterAutomaticRecoveryNodeBinding{}, err
	}
	for _, b := range bindings {
		if b.NodeID == nodeID {
			return b, nil
		}
	}
	return clusterAutomaticRecoveryNodeBinding{}, errClusterConflict
}

func lockClusterAutomaticRecovery(ctx context.Context, tx *sql.Tx, operationID string) error {
	var present int
	if tx.QueryRowContext(ctx, `SELECT 1 FROM engine.cluster_application_leases WHERE name=$1 FOR UPDATE`, clusterControllerLeaseName).Scan(&present) != nil ||
		tx.QueryRowContext(ctx, `SELECT 1 FROM engine.cluster_state WHERE id=1 FOR UPDATE`).Scan(&present) != nil {
		return errClusterConflict
	}
	if operationID != "" && tx.QueryRowContext(ctx, `SELECT 1 FROM engine.cluster_operations WHERE id=$1 FOR UPDATE`, operationID).Scan(&present) != nil {
		return errClusterConflict
	}
	rows, err := tx.QueryContext(ctx, `SELECT id FROM engine.cluster_nodes WHERE membership_state='Active' ORDER BY id FOR UPDATE`)
	if err != nil {
		return errClusterConflict
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if rows.Scan(&id) != nil {
			return errClusterConflict
		}
	}
	return rows.Err()
}

func checkClusterAutomaticRecoveryLease(ctx context.Context, tx *sql.Tx, holder string) error {
	var present int
	if ctx.Err() != nil || tx.QueryRowContext(ctx, `SELECT 1 FROM engine.cluster_application_leases
 WHERE name=$1 AND holder=$2 AND expires_at>floor(extract(epoch FROM clock_timestamp()))::bigint`, clusterControllerLeaseName, holder).Scan(&present) != nil {
		return errClusterControllerLeaseLost
	}
	return nil
}

// Retain earlier incidents for history. Only an observation recorded against
// a different admitted cohort is obsolete. An unbound record or a checkpoint
// that could have dispatched work still blocks a second automatic operation.
func automaticRecoveryPending(ctx context.Context, db clusterAutomaticRecoveryReader) (bool, error) {
	var pending bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM engine.cluster_operations o
		WHERE o.kind='node_maintenance' AND o.state NOT IN ('cancelled','succeeded')
		AND o.payload_json::jsonb ? $1 AND NOT EXISTS(
			SELECT 1 FROM engine.cluster_state c
			JOIN engine.cluster_operation_events started ON started.operation_id=o.id AND started.event_type='automatic_recovery_observation_started'
			JOIN engine.cluster_operation_events admission ON admission.operation_id=o.payload_json::jsonb#>>'{automatic_recovery,admission_operation_id}'
				AND admission.cluster_id=started.cluster_id AND admission.event_type='membership_admitted'
			WHERE c.id=1 AND o.state IN ('waiting','failed') AND (o.current_step=$2 OR (
				o.current_step IN ($3,$4,$5,$6,$7,$8,$9,$10,$11,$12) AND EXISTS (SELECT 1 FROM engine.cluster_operation_events fence
				WHERE fence.operation_id=o.id AND fence.cluster_id=started.cluster_id AND fence.event_type=o.current_step
				AND (fence.details_json::jsonb->'host_action_dispatched'='false'::jsonb OR fence.details_json::jsonb->'terminal_execution_fenced'='true'::jsonb))))
			AND o.payload_json::jsonb#>>'{automatic_recovery,version}'='2'
			AND started.cluster_id=o.payload_json::jsonb#>>'{automatic_recovery,cluster_id}'
			AND started.details_json::jsonb->'runtime_dispatched'='false'::jsonb
			AND (started.cluster_id<>c.cluster_id OR admission.operation_id<>c.config_json::jsonb->>'current_admission_operation_id')
		))`, clusterAutomaticRecoveryField, clusterAutomaticRecoveryStep, automaticDispatchWithdrawn, automaticAwaitOriginal, automaticOriginalMissing, automaticOriginalReturned, originalDrainPersisted, originalRepairNeedsOperator, originalRepairReadbackRequired, originalRepairStep, originalAPIStorageVerified, survivingEdgeVerified).Scan(&pending)
	return pending, err
}

func (c *clusterAutomaticRecoveryCoordinator) reserve(ctx context.Context, nodeID string, observe func(context.Context, clusterControllerNode, []clusterAutomaticRecoveryNodeBinding) (clusterAutomaticRecoveryHealth, error)) (clusterAutomaticRecoveryRecord, error) {
	fail := func() (clusterAutomaticRecoveryRecord, error) {
		return clusterAutomaticRecoveryRecord{}, errClusterConflict
	}
	db := c.controller.store.db
	snapshot, detectedAt, err := readClusterAutomaticRecoverySnapshot(ctx, db, c.controller.holder)
	if err != nil {
		return fail()
	}
	node := clusterNodeByID(snapshot.Nodes, nodeID)
	members, err := readAutomaticRecoveryAdmittedNodes(ctx, db, snapshot, c.controller.holder)
	if err != nil || node.ID == "" {
		return fail()
	}
	var member clusterAutomaticRecoveryNodeBinding
	for _, b := range members {
		if b.NodeID == nodeID {
			member = b
			break
		}
	}
	// The pool is free throughout observation. This boundary grants no host action.
	health, err := observe(ctx, node, members)
	if err != nil {
		return clusterAutomaticRecoveryRecord{}, err
	}
	if health.NodeName != member.NodeName || health.NodeUID != member.NodeUID {
		return fail()
	}
	if health.healthy() {
		return clusterAutomaticRecoveryRecord{}, errClusterAutomaticRecoveryHealthy
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fail()
	}
	defer tx.Rollback()
	if lockClusterAutomaticRecovery(ctx, tx, "") != nil {
		return fail()
	}
	current, now, err := readClusterAutomaticRecoverySnapshot(ctx, tx, c.controller.holder)
	if err != nil || !reflect.DeepEqual(snapshot, current) || now < detectedAt {
		return fail()
	}
	confirmed, err := readAutomaticRecoveryAdmittedNodes(ctx, tx, current, c.controller.holder)
	if err != nil || !reflect.DeepEqual(confirmed, members) {
		return fail()
	}
	if pending, err := automaticRecoveryPending(ctx, tx); err != nil || pending {
		return fail()
	}
	r := clusterAutomaticRecoveryRecord{
		Version: 2, Origin: "automatic", AdmissionID: snapshot.AdmissionID, KubeSystemUID: member.KubeSystemUID, ClusterID: snapshot.ClusterID, OperationID: newClusterUUID(), NodeID: node.ID, NodeName: node.Name, NodeUID: member.NodeUID,
		OriginController: c.controller.holder, Controller: c.controller.holder, Session: c.session, Attempt: 1, Sequence: 1,
		DetectedAt: detectedAt, RecoveryDeadline: detectedAt + int64(clusterAutomaticRecoveryTime/time.Second), LastObservedAt: now,
		Phase: "recovering", Reason: "required_health_unavailable",
	}
	if !r.valid() || now > r.RecoveryDeadline {
		return fail()
	}
	payload := map[string]any{"action": "enter", "reason": clusterAutomaticRecoveryField, clusterAutomaticRecoveryField: r}
	if _, err := tx.ExecContext(ctx, `INSERT INTO engine.cluster_operations(id,kind,state,current_step,target_node_id,requested_by,payload_json,attempt,created_at,updated_at)
 VALUES($1,'node_maintenance','waiting',$2,$3,$4,$5,$6,$7,$7)`, r.OperationID, clusterAutomaticRecoveryStep, r.NodeID, r.OriginController, marshalClusterJSON(payload), r.Attempt, now); err != nil {
		return fail()
	}
	details := automaticRecoveryEventDetails(r)
	message := "Automatic recovery observation recorded; maintenance dispatch remains gated."
	if health.ReadyPeerIDs[0] != "" && health.ReadyPeerIDs[1] != "" {
		details["ready_peer_ids"] = health.ReadyPeerIDs
		details["node_uid"] = member.NodeUID
		message = "Two original Engines reported Ready while this Engine was unavailable. The controller recorded the outage."
	}
	if err := insertClusterEvent(ctx, tx, r.OperationID, "", r.ClusterID, "automatic_recovery_observation_started", "waiting", message, details, now); err != nil {
		return fail()
	}
	if checkClusterAutomaticRecoveryLease(ctx, tx, c.controller.holder) != nil || tx.Commit() != nil {
		return fail()
	}
	return r, nil
}

type clusterAutomaticRecoveryRow struct {
	Record  clusterAutomaticRecoveryRecord
	Payload string
}

func readClusterAutomaticRecoveryRow(ctx context.Context, db clusterAutomaticRecoveryReader, operationID string) (clusterAutomaticRecoveryRow, error) {
	var row clusterAutomaticRecoveryRow
	var target string
	var attempt int64
	err := db.QueryRowContext(ctx, `SELECT target_node_id,attempt,payload_json FROM engine.cluster_operations
 WHERE id=$1 AND kind='node_maintenance' AND state='waiting' AND current_step=$2`, operationID, clusterAutomaticRecoveryStep).Scan(&target, &attempt, &row.Payload)
	if err != nil {
		return row, errClusterConflict
	}
	payload := parseClusterJSON(row.Payload)
	r, err := parseClusterAutomaticRecovery(payload)
	if err != nil || r.OperationID != operationID || r.NodeID != target || r.Attempt != attempt || r.Phase == "blocked" ||
		cleanText(payload["action"]) != "enter" || cleanText(payload["reason"]) != clusterAutomaticRecoveryField {
		return row, errClusterConflict
	}
	row.Record = r
	return row, nil
}

func (c *clusterAutomaticRecoveryCoordinator) observe(ctx context.Context, operationID string, observe clusterAutomaticRecoveryObserve) (clusterAutomaticRecoveryRecord, error) {
	fail := func() (clusterAutomaticRecoveryRecord, error) {
		return clusterAutomaticRecoveryRecord{}, errClusterConflict
	}
	db := c.controller.store.db
	before, err := readClusterAutomaticRecoveryRow(ctx, db, operationID)
	if err != nil {
		return fail()
	}
	snapshot, _, err := readClusterAutomaticRecoverySnapshot(ctx, db, c.controller.holder)
	node := clusterNodeByID(snapshot.Nodes, before.Record.NodeID)
	if err != nil || snapshot.ClusterID != before.Record.ClusterID || snapshot.AdmissionID != before.Record.AdmissionID || node.Name != before.Record.NodeName {
		return fail()
	}
	member, err := readAutomaticRecoveryAdmittedNode(ctx, db, snapshot, node.ID, c.controller.holder)
	if err != nil || member.KubeSystemUID != before.Record.KubeSystemUID || member.NodeUID != before.Record.NodeUID {
		return fail()
	}
	health, observationErr := observe(ctx, node)
	if ctx.Err() != nil {
		return fail()
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fail()
	}
	defer tx.Rollback()
	if lockClusterAutomaticRecovery(ctx, tx, operationID) != nil {
		return fail()
	}
	current, now, err := readClusterAutomaticRecoverySnapshot(ctx, tx, c.controller.holder)
	if err != nil || !reflect.DeepEqual(snapshot, current) {
		return fail()
	}
	row, err := readClusterAutomaticRecoveryRow(ctx, tx, operationID)
	if err != nil || row != before {
		return fail()
	}
	next, err := advanceClusterAutomaticRecovery(row.Record, c.controller.holder, c.session, now, health, observationErr)
	if err != nil || !next.valid() {
		return fail()
	}
	payload := parseClusterJSON(row.Payload)
	payload[clusterAutomaticRecoveryField] = next
	state := "waiting"
	if next.Phase == "blocked" {
		state = "failed"
	}
	// Python bootstrap uses INTEGER timestamps; Go bootstrap uses BIGINT.
	// Type both occurrences explicitly so PostgreSQL infers one parameter type.
	if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET state=$2,payload_json=$3,attempt=$4,updated_at=$5::bigint,
 finished_at=CASE WHEN $2='failed' THEN $5::bigint ELSE NULL END WHERE id=$1`, operationID, state, marshalClusterJSON(payload), next.Attempt, now); err != nil {
		return fail()
	}
	if next.ReturnWatchAt != 0 && row.Record.ReturnWatchAt == 0 {
		if err := insertClusterEvent(ctx, tx, operationID, "", next.ClusterID, "automatic_recovery_window_ended", state, "The recovery window ended. Watching for the original Engine to become healthy.", automaticRecoveryEventDetails(next), now); err != nil {
			return fail()
		}
	}
	if next.Phase != row.Record.Phase || next.Reason != row.Record.Reason || next.HealthySince != row.Record.HealthySince || next.Attempt != row.Record.Attempt {
		if err := insertClusterEvent(ctx, tx, operationID, "", next.ClusterID, "automatic_recovery_observation_changed", state, "Automatic recovery observation changed; runtime authority is unchanged.", automaticRecoveryEventDetails(next), now); err != nil {
			return fail()
		}
	}
	if checkClusterAutomaticRecoveryLease(ctx, tx, c.controller.holder) != nil || tx.Commit() != nil {
		return fail()
	}
	return next, nil
}

func automaticRecoveryEventDetails(r clusterAutomaticRecoveryRecord) map[string]any {
	return map[string]any{"node_id": r.NodeID, "phase": r.Phase, "reason": r.Reason, "attempt": r.Attempt,
		"sequence": r.Sequence, "recovery_deadline": r.RecoveryDeadline, "return_watch_at": r.ReturnWatchAt, "healthy_since": r.HealthySince,
		"healthy_required_seconds": int64(clusterAutomaticHealthyTime / time.Second), "runtime_dispatched": false}
}

// An automatic observation cannot be converted into a mutating retry through
// the generic operator endpoint. Cancelling an untouched waiting observation is
// safe: it never reserved the cluster, changed a drain or dispatched work.
func rejectClusterAutomaticRecoveryRetry(kind, payloadJSON string) error {
	if kind == "node_maintenance" {
		if _, exists := parseClusterJSON(payloadJSON)[clusterAutomaticRecoveryField]; exists {
			return errors.New("automatic recovery observation cannot authorize a maintenance retry")
		}
	}
	return nil
}
