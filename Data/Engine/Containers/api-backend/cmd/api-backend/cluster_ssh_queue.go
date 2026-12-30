package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
)

// Retain the source snapshot across credential encryption. The queue transaction
// compares it again; neither crypto nor configuration parsing holds a connection.
type clusterSSHQueueSource struct {
	ClusterID, Status, HMRState, ActiveOperationID string
	Release, SHA, ConfigJSON, ControlVIP, EdgeVIP  string
	Enabled, ActiveSize, DesiredSize               int64
	Members, Drained, PendingAdmissions            int64
	// Both are database observations from the same SELECT. Legacy wire hashes
	// continue to serialize only the original exported fields.
	databaseSystemID string
	stableConfigJSON string
}

func readClusterSSHQueueSource(ctx context.Context, reader clusterSSHParentReader) (clusterSSHQueueSource, error) {
	return readClusterSSHSource(ctx, reader, "")
}

// During protected expansion, the SQL drainage receipt changes after the
// signed approval. Verify the live value separately. Restore only that one
// field to its original value for the v2 approval comparison. Keep PostgreSQL
// JSONB serialization so unknown fields and numeric precision remain bound.
func readClusterSSHExpansionSource(ctx context.Context, reader clusterSSHParentReader, origin expansionFence, operationID string) (clusterSSHQueueSource, error) {
	if origin.Closed || origin.Epoch != 1 || origin.System == 0 || !vipScopeUUID(origin.Installation) ||
		!vipScopeUUID(origin.Projection) || !vipScopeUUID(origin.Database) || origin.Database == origin.Projection ||
		!vipScopeUUID(origin.Operation) || !vipScopeUUID(operationID) || origin.Operation == operationID {
		return clusterSSHQueueSource{}, errClusterConflict
	}
	start := expansionWire(origin)
	source, err := readClusterSSHSource(ctx, reader, start)
	if err != nil {
		return clusterSSHQueueSource{}, err
	}
	if source.ClusterID != origin.Installation || source.ActiveOperationID != operationID || source.databaseSystemID != strconv.FormatUint(origin.System, 10) ||
		source.ActiveSize != 1 || source.Members != 1 || len(source.ConfigJSON) > 64<<10 || source.stableConfigJSON == "" {
		return clusterSSHQueueSource{}, errClusterConflict
	}
	var receipt string
	var f expansionFence
	if clusterBootstrapObject([]byte(source.ConfigJSON), map[string]any{"expansion_drain": &receipt}) != nil ||
		len(receipt) > 2048 || json.Unmarshal([]byte(receipt), &f) != nil || receipt != expansionWire(f) ||
		!recordedExpansionCycle(ctx, reader, origin, operationID, f) {
		return clusterSSHQueueSource{}, errClusterConflict
	}
	return source, nil
}

func readClusterSSHSource(ctx context.Context, reader clusterSSHParentReader, approvedDrain string) (clusterSSHQueueSource, error) {
	var source clusterSSHQueueSource
	const query = `SELECT cluster_id,enabled,status,active_size,desired_size,hmr_state,
 COALESCE(active_operation_id,''),COALESCE(baseline_release,''),COALESCE(baseline_sha,''),config_json,
 COALESCE(control_plane_vip,''),COALESCE(edge_vip,''),
 (SELECT count(*) FROM engine.cluster_nodes WHERE membership_state='Active'),
 (SELECT count(*) FROM engine.cluster_nodes WHERE membership_state='Active' AND application_state<>'active'),
 (SELECT count(*) FROM engine.cluster_admissions WHERE cluster_id=c.cluster_id AND state IN ('Pending Quorum','Approved','Recovery Required')), (SELECT system_identifier::text FROM pg_catalog.pg_control_system() WHERE NOT pg_catalog.pg_is_in_recovery()),
 CASE WHEN octet_length(config_json)<=65536 THEN `
	const tail = `::text ELSE '' END FROM engine.cluster_state c WHERE id=1`
	projection := `(config_json::jsonb - 'database_runtime')`
	var args []any
	if approvedDrain != "" {
		projection = `jsonb_set(config_json::jsonb - 'database_runtime','{expansion_drain}',to_jsonb($1::text),false)`
		args = []any{approvedDrain}
	}
	err := reader.QueryRowContext(ctx, query+projection+tail, args...).Scan(&source.ClusterID, &source.Enabled, &source.Status, &source.ActiveSize, &source.DesiredSize,
		&source.HMRState, &source.ActiveOperationID, &source.Release, &source.SHA, &source.ConfigJSON, &source.ControlVIP, &source.EdgeVIP,
		&source.Members, &source.Drained, &source.PendingAdmissions, &source.databaseSystemID, &source.stableConfigJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return source, errClusterConflict
	}
	if err != nil {
		return source, errClusterUnavailable
	}
	return source, nil
}

// New approvals bind all operator configuration, including unknown nested fields.
// JSONB may reorder keys and whitespace when the controller publishes database health.
func (source clusterSSHQueueSource) approvalSource(version int) (clusterSSHQueueSource, error) {
	if version == 1 {
		return source, nil
	}
	if version != 2 || source.databaseSystemID == "" || source.stableConfigJSON == "" || len(source.ConfigJSON) > 64<<10 {
		return source, errClusterConflict
	}
	decoder := json.NewDecoder(strings.NewReader(source.ConfigJSON))
	decoder.UseNumber()
	value, err := clusterSSHPrivateJSONValue(decoder, 0)
	config, ok := value.(map[string]any)
	if err != nil || !ok {
		return source, errClusterConflict
	}
	if _, err = decoder.Token(); err != io.EOF {
		return source, errClusterConflict
	}
	if v, present := config["database_runtime"]; present {
		runtime, ok := v.(map[string]any)
		if !ok || !validSSHApprovalDatabaseRuntime(runtime) {
			return source, errClusterConflict
		}
	}
	source.ConfigJSON = source.stableConfigJSON
	return source, nil
}

func validSSHApprovalDatabaseRuntime(runtime map[string]any) bool {
	configured, ok := runtime["configured_instances"].(json.Number)
	if !ok {
		return false
	}
	n, err := configured.Int64()
	if err != nil || n < 1 || n > 3 {
		return false
	}
	primary, ok := runtime["primary_pod"].(string)
	phase, phaseOK := runtime["phase"].(string)
	if !ok || !clusterSSHStorageInstanceRE.MatchString(primary) || !phaseOK || phase != "Cluster in healthy state" {
		return false
	}
	cluster := map[string]any{"spec": map[string]any{"instances": n}, "status": map[string]any{"phase": phase, "currentPrimary": primary, "readyInstances": n}}
	return sourceJSONEqual(runtime, clusterDatabaseRuntimeState(cluster, n))
}

func (source clusterSSHQueueSource) approvalDigest(version int) (string, error) {
	stable, err := source.approvalSource(version)
	if err != nil {
		return "", err
	}
	if version == 1 {
		return clusterSSHPreparationDigest(stable)
	}
	return clusterSSHPreparationDigest(struct {
		Source           clusterSSHQueueSource
		DatabaseSystemID string
	}{stable, stable.databaseSystemID})
}

func (source clusterSSHQueueSource) validate() (int, error) {
	expected, err := currentReleaseAdmissionBatchSize(source.ActiveSize, source.DesiredSize, source.Status)
	if err != nil || source.Enabled != 1 || !clusterUUIDRE.MatchString(source.ClusterID) || source.ActiveOperationID != "" ||
		source.HMRState != "inactive" || source.Members != source.ActiveSize || source.Drained != 0 || source.PendingAdmissions != 0 ||
		(source.ActiveSize == 1 && source.Status != "Healthy") || !validClusterBaselineRelease(source.Release, source.SHA) ||
		len(source.ConfigJSON) > 64<<10 || clusterDatabaseRuntimeRequiresRecovery(source.ConfigJSON) {
		return 0, errClusterConflict
	}
	var config map[string]any
	if json.Unmarshal([]byte(source.ConfigJSON), &config) != nil || !clusterK3sRE.MatchString(cleanText(config["k3s_version"])) {
		return 0, errClusterConflict
	}
	// Recorded identity need not already be a published bootstrap release for
	// read-only inspection. Immutable publication is a later preparation gate.
	return expected, nil
}

// The caller reads source, binds newly generated operation/target IDs and seals
// credentials with Aegis before calling here. No plaintext credential is accepted.
func (s *postgresOperatorStore) queueClusterSSHInspections(ctx context.Context, actor string, source clusterSSHQueueSource, targets []clusterSSHPlannedTarget) (map[string]any, error) {
	if d, ok := s.db.Driver().(protectedDriver); ok {
		if d.enqueue == nil {
			return nil, errClusterUnavailable
		}
		return d.enqueue(ctx, actor, source, targets)
	}
	return queueSSHInspections(ctx, s.db, nil, actor, source, targets)
}

func queueSSHInspections(ctx context.Context, db *sql.DB, guard *expansionWriter, actor string, source clusterSSHQueueSource, targets []clusterSSHPlannedTarget) (map[string]any, error) {
	expected, err := source.validate()
	if err != nil || strings.TrimSpace(actor) == "" || len(actor) > 128 {
		return nil, errClusterConflict
	}
	if err := validateClusterSSHPlannedTargets(targets, expected); err != nil {
		return nil, err
	}
	operationID := targets[0].Binding.OperationID
	prerequisites := targets[0].Prerequisites
	for _, target := range targets {
		if target.Prerequisites != prerequisites || (prerequisites && expected != 2) {
			return nil, errClusterConflict
		}
		if target.Binding.ClusterID != source.ClusterID || target.Binding.OperationID != operationID ||
			target.Binding.Address == source.ControlVIP || target.Binding.Address == source.EdgeVIP {
			return nil, errClusterConflict
		}
	}
	input := map[string]any{"inspection_only": !prerequisites, "baseline_release": source.Release, "baseline_sha": source.SHA,
		"source_k3s_version": cleanText(parseClusterJSON(source.ConfigJSON)["k3s_version"]), "target_count": len(targets), "require_member_boot": true}
	if prerequisites {
		input["joining_host_prerequisites"] = true
	}
	payload := marshalClusterJSON(input)
	var tx *sql.Tx
	var grant expansionGrant
	if guard != nil {
		tx, grant, err = guard.beginQueue(ctx, db, source, operationID)
	} else {
		tx, err = db.BeginTx(ctx, nil)
	}
	if err != nil {
		return nil, errClusterUnavailable
	}
	defer tx.Rollback()
	// All membership/queue mutations serialize on cluster state. Read again only
	// after its lock is held so a waiter cannot commit an earlier source snapshot.
	var present int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM engine.cluster_state WHERE id=1 FOR UPDATE`).Scan(&present); err != nil {
		return nil, errClusterConflict
	}
	current, err := readClusterSSHQueueSource(ctx, tx)
	if err != nil || !queueSourceMatches(source, current, guard != nil) {
		return nil, errClusterConflict
	}
	for _, target := range targets {
		var conflicts int
		if err := tx.QueryRowContext(ctx, `SELECT
 (SELECT count(*) FROM engine.cluster_nodes WHERE membership_state<>'Removed' AND management_ip=$1) +
 (SELECT count(*) FROM engine.cluster_onboarding_targets WHERE state NOT IN ('completed','failed','cancelled')
  AND (management_ip=$1 OR host_key_fingerprint=$2))`, target.Binding.Address, target.Binding.Fingerprint).Scan(&conflicts); err != nil {
			return nil, errClusterUnavailable
		}
		if conflicts != 0 {
			return nil, errClusterConflict
		}
	}
	var now int64
	if err := tx.QueryRowContext(ctx, `SELECT floor(extract(epoch FROM clock_timestamp()))::bigint`).Scan(&now); err != nil {
		return nil, errClusterUnavailable
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO engine.cluster_operations
 (id,kind,state,current_step,requested_by,payload_json,created_at,updated_at)
 VALUES($1,'ssh_onboarding','queued','preflight',$2,$3,$4,$4)`, operationID, actor, payload, now); err != nil {
		return nil, errClusterConflict
	}
	if err := insertClusterSSHPlannedTargets(ctx, tx, operationID, source.ClusterID, targets); err != nil {
		return nil, err
	}
	if guard == nil {
		if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_state SET active_operation_id=$1,updated_at=$2 WHERE id=1`, operationID, now); err != nil {
			return nil, errClusterUnavailable
		}
	}
	details := map[string]any{"target_count": len(targets), "inspection_only": !prerequisites}
	message := "SSH target inspection queued."
	if prerequisites {
		message = "Joining-host prerequisites and inspection requested for the pair. Full installation requires separate approval."
		details["joining_host_prerequisites"] = true
	}
	if insertClusterEvent(ctx, tx, operationID, "", source.ClusterID, "ssh_inspection_queued", "queued", message, details, now) != nil ||
		insertClusterAudit(ctx, tx, actor, "ssh_inspection_queued", operationID, "queued", details, now) != nil {
		return nil, errClusterUnavailable
	}
	if guard == nil {
		err = tx.Commit()
	} else {
		err = guard.commitQueue(ctx, tx, grant, operationID, now)
	}
	if err != nil {
		return nil, errClusterUnavailable
	}
	return map[string]any{"operation_id": operationID, "state": "queued", "current_step": "preflight", "attempt": int64(1), "target_count": len(targets)}, nil
}

type clusterSSHInspectionProgress struct {
	StopRequested bool                                 `json:"stop_requested,omitempty"`
	OperationID   string                               `json:"operation_id"`
	State         string                               `json:"state"`
	Step          string                               `json:"current_step"`
	Attempt       int64                                `json:"attempt"`
	Targets       []clusterSSHInspectionProgressTarget `json:"targets"`
	Qualification *clusterSSHQualificationReport       `json:"qualification,omitempty"`
}

type clusterSSHInspectionProgressTarget struct {
	ID                  string                      `json:"id"`
	Address             string                      `json:"address"`
	Port                int                         `json:"port"`
	Fingerprint         string                      `json:"host_key_fingerprint"`
	State               string                      `json:"state"`
	Step                string                      `json:"current_step"`
	CredentialsReady    bool                        `json:"credentials_available"`
	InspectedAt         int64                       `json:"inspected_at"`
	InspectedAttempt    int64                       `json:"inspected_attempt"`
	InspectedGeneration int64                       `json:"inspected_generation"`
	Report              *clusterSSHInspectionReport `json:"report,omitempty"`
}

// Explicit public projection: never select ciphertext, username, envelope,
// operation payload, raw errors or an Aegis verification token. Historical
// report ownership remains visible even after credential cleanup/cancellation.
func (s *postgresOperatorStore) clusterSSHInspectionProgress(ctx context.Context, operationID string) (clusterSSHInspectionProgress, error) {
	fail := func(err error) (clusterSSHInspectionProgress, error) { return clusterSSHInspectionProgress{}, err }
	if !clusterUUIDRE.MatchString(operationID) {
		return fail(errClusterNotFound)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT o.state,o.current_step,o.attempt,t.id,t.management_ip,t.ssh_port,t.host_key_fingerprint,
 t.state,t.current_step,t.inspected_at,t.inspected_attempt,t.inspected_generation,t.inspection_json,
 (o.state IN ('queued','running','waiting') AND t.state IN ('queued','running','recovery_required')
 AND t.operation_attempt=o.attempt AND t.credential_state='available' AND EXISTS (SELECT 1 FROM engine.cluster_onboarding_credentials p JOIN engine.aegis_cipher_state a
 ON a.id=1 AND a.verification_token=p.aegis_generation WHERE p.target_id=t.id AND p.expires_at>extract(epoch FROM statement_timestamp()))),
 COALESCE((o.payload_json::json->'ssh_qualification')::text,''), COALESCE(o.error_text,'') IN ($2,$3)
 FROM engine.cluster_operations o JOIN engine.cluster_onboarding_targets t ON t.operation_id=o.id
 WHERE o.id=$1 AND o.kind='ssh_onboarding' ORDER BY t.ordinal LIMIT 3`, operationID, clusterSSHPairStopReason, clusterSSHPrerequisiteStopReason)
	if err != nil {
		return fail(errClusterUnavailable)
	}
	progress := clusterSSHInspectionProgress{OperationID: operationID}
	var reports []string
	var qualification string
	for rows.Next() {
		var target clusterSSHInspectionProgressTarget
		var report string
		if err := rows.Scan(&progress.State, &progress.Step, &progress.Attempt, &target.ID, &target.Address, &target.Port, &target.Fingerprint,
			&target.State, &target.Step, &target.InspectedAt, &target.InspectedAttempt, &target.InspectedGeneration, &report, &target.CredentialsReady, &qualification, &progress.StopRequested); err != nil {
			rows.Close()
			return fail(errClusterUnavailable)
		}
		progress.Targets = append(progress.Targets, target)
		reports = append(reports, report)
	}
	scanErr, closeErr := rows.Err(), rows.Close()
	if scanErr != nil || closeErr != nil || len(reports) > 2 {
		return fail(errClusterUnavailable)
	}
	if len(reports) == 0 {
		return fail(errClusterNotFound)
	}
	progress.Qualification, err = parseClusterSSHQualificationReport(qualification, progress.Attempt)
	if err != nil {
		return fail(err)
	}
	if progress.Qualification != nil {
		if len(progress.Qualification.Storage) > 0 && len(progress.Qualification.Storage) != len(progress.Targets) {
			return fail(errClusterUnavailable)
		}
		for _, storage := range progress.Qualification.Storage {
			found := false
			for _, target := range progress.Targets {
				found = found || target.ID == storage.TargetID
			}
			if !found {
				return fail(errClusterUnavailable)
			}
		}
	}
	for i, raw := range reports {
		if raw == "{}" && progress.Targets[i].InspectedAt == 0 {
			continue
		}
		var report clusterSSHInspectionReport
		if len(raw) > 16<<10 || json.Unmarshal([]byte(raw), &report) != nil || report.valid() != nil {
			return fail(errClusterUnavailable)
		}
		canonical, err := json.Marshal(report)
		if err != nil || string(canonical) != raw {
			return fail(errClusterUnavailable)
		}
		// Keep the supplemental clean-host dispatch evidence in the internal pair proof.
		report.PrerequisiteClean = false
		progress.Targets[i].Report = &report
	}
	return progress, nil
}
