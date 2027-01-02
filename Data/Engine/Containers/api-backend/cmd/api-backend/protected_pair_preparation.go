package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const pairSnapshotAnnotation = "engine.borealis.io/pair-recovery-request"

// Inspection is still a singleton operation. Neither an approved request nor
// target host observations establish voting membership or recovery coverage.
func pairInspection(op clusterControllerOperation) bool {
	if op.Kind != "ssh_onboarding" {
		return false
	}
	switch op.CurrentStep {
	case "preflight":
		return op.State == "queued" || op.State == "running"
	case clusterSSHInspectionOperationStep:
		return op.State == "running"
	case clusterSSHQualificationStep:
		return op.State == "waiting"
	}
	return false
}

// Only the original SQL member may seek tenure during the joins. The
// pending operation cannot prove a live roster, admission or a grant.
func pairAwaitingTargets(op clusterControllerOperation) bool {
	return op.Kind == "ssh_onboarding" && op.State == "running" && op.CurrentStep == clusterSSHPreparationOperationStep &&
		op.Payload["require_member_boot"] == true && sourceJSONEqual(op.Payload["target_count"], 2) && op.Payload["ssh_preparation"] == nil &&
		op.Payload["ssh_preparation_authorization"] != nil && op.Payload["ssh_preparation_confirmation"] != nil && op.Payload[snapshotReceiptKey] != nil
}

func pairRecoverySource(d firstDatabase, f expansionFence, node string, r map[string]any) bool {
	return d.ClusterUID == f.Database && d.SystemID == f.System && d.NodeID == node && d.VolumeHandle == "pvc-"+d.ClaimUID &&
		r["cluster_uid"] == d.ClusterUID && r["claim_uid"] == d.ClaimUID && r["pv_uid"] == d.PVUID && r["volume_uid"] == d.VolumeUID
}

// The guarded controller owns a single confirmed operation while application
// grants are suspended. Never install this pool in the ordinary controller.
type pairPreparation struct {
	w                     expansionWriter
	op                    clusterControllerOperation
	source                firstDatabase
	until                 time.Time
	raw, address, history string
	namespace             string
	member                clusterSSHSourceMember
	backup                pairBackup
}

func (c *clusterController) advancePairInspection(ctx context.Context, r *kubernetesClusterStepRunner, w expansionWriter, op clusterControllerOperation, raw string) error {
	if c.startup.resume == nil || r.kube == nil || r.namespace != "borealis" || r.controllerHolder != c.holder || w.witness == nil || w.observe == nil || w.origin.Epoch != 1 ||
		op.Payload["require_member_boot"] != true || !sourceJSONEqual(op.Payload["target_count"], 2) || op.Payload[snapshotReceiptKey] != nil ||
		op.Payload["ssh_preparation_authorization"] != nil || op.Payload["ssh_preparation"] != nil {
		return fmt.Errorf("protected pair preparation request: %w", errExpansionHeld)
	}
	if op.CurrentStep == clusterSSHQualificationStep {
		// The pinned worker and operator must finish qualification before
		// there is anything to authorize. Do not re-scan the installation.
		if op.Payload["ssh_preparation_request"] == nil {
			return nil
		}
		if !sourceJSONEqual(nestedMap(op.Payload, "ssh_qualification")["version"], 2) || op.Payload["ssh_source_staging_required"] != false {
			return errExpansionHeld
		}
	}
	e, err := c.startup.resume(ctx)
	v := projectTopology(e, time.Now())
	f := w.origin
	if err != nil || !e.State.Enabled || e.State.ActiveSize != 1 || e.State.DesiredSize != 1 || e.State.Status != "Healthy" ||
		e.State.HMRState != "inactive" || e.State.ControlPlaneVIP == "" || e.State.ControlPlaneVIP != e.State.EdgeVIP ||
		e.Seed.ClusterID != f.Installation || e.Seed.OperationID != f.Operation || e.ProjectionUID != f.Projection || e.Database.ClusterUID != f.Database || e.Database.SystemID != f.System ||
		e.Operation.Kind != op.Kind || e.Operation.State != op.State || e.Operation.CurrentStep != op.CurrentStep || e.CurrentOwner != w.proof.operation ||
		v.Phase != topologyTransition || v.Votes != 1 || len(e.Nodes) != 1 || !v.ApplicationReady || !e.Quorum || !e.Fenced || !time.Now().Before(e.LeaseUntil) ||
		!vipScopeUUID(e.Database.initial.VolumeUID) || e.Database.initial.NodeID != e.Database.PrimaryNodeID ||
		op.Payload["baseline_release"] != e.State.BaselineRelease || op.Payload["baseline_sha"] != e.State.BaselineSHA {
		return fmt.Errorf("protected pair preparation topology: %w", errors.Join(errExpansionHeld, err))
	}
	db := c.startup.pendingDB
	tx, err := w.begin(ctx, db, true)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	o, _, err := w.pendingSingleton(ctx, tx, e)
	if err != nil || o.gate.owner != w.proof.operation || o.gate.primary.storage != e.Database.initial.VolumeUID {
		return fmt.Errorf("protected pair preparation singleton: %w", errors.Join(errExpansionHeld, err))
	}
	var reconcile string
	if op.CurrentStep == clusterSSHQualificationStep {
		reconcile = op.ID
	}
	if err = checkExpansionIntents(ctx, tx, f.Installation, reconcile, "ssh_pair_backup"); err != nil {
		return err
	}
	until := o.gate.until
	for _, d := range []time.Time{e.LeaseUntil, e.ValidUntil} {
		if d.Before(until) {
			until = d
		}
	}
	if err = tx.Rollback(); err != nil || !time.Now().Before(until) {
		return errors.Join(errExpansionHeld, err)
	}
	ctx, stop := context.WithDeadline(ctx, until)
	defer stop()
	p := &pairPreparation{w: w, op: op, source: e.Database.initial, until: until, raw: raw, address: o.gate.addresses[0], history: o.gate.primary.history, namespace: e.KubeSystemUID, member: e.Nodes[0]}
	ctrl := clusterController{store: &postgresOperatorStore{db: db}, runner: r, holder: c.holder, now: c.now, preparing: p}
	selected, claimed, err := ctrl.claimOperation(ctx)
	if err != nil || !claimed || op.State == "queued" {
		return err
	}
	if selected.CurrentStep == clusterSSHQualificationStep {
		return ctrl.runSSHPreparationParent(ctx, selected, r.kube.getJSON)
	}
	return ctrl.runSSHInspectionParent(ctx, selected, r.kube.getJSON)
}

// Recheck after lock waits. Inspection, backup submission and approval all
// bind the exact phase, confirmed target plan and SQL tenure generation.
func (p *pairPreparation) current(ctx context.Context, tx *sql.Tx) error {
	f, owner := p.w.origin, p.w.proof.operation
	current, expires, err := readTenure(ctx, tx, f)
	if err != nil || current != owner || expires.Before(p.until) || !time.Now().Before(p.until) {
		return errors.Join(errExpansionHeld, err)
	}
	var one int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM engine.cluster_state s JOIN engine.cluster_operations o ON s.active_operation_id=o.id
 WHERE s.id=1 AND s.cluster_id=$1 AND o.id=$2 AND o.attempt=$3 AND o.kind='ssh_onboarding'
 AND o.state=$4 AND o.current_step=$5 AND o.payload_json=$6 AND o.finished_at IS NULL
 AND s.enabled=1 AND s.status='Healthy' AND s.active_size=1 AND s.desired_size=1 AND s.hmr_state='inactive'
 AND s.config_json::jsonb->>'expansion_drain'=$7 AND clock_timestamp()<$8
 AND s.baseline_sha=o.payload_json::jsonb->>'baseline_sha' AND s.baseline_release=o.payload_json::jsonb->>'baseline_release'
 AND NOT pg_is_in_recovery() AND current_setting('synchronous_commit')='on' AND current_setting('synchronous_standby_names')=''
 AND NOT EXISTS(SELECT FROM pg_catalog.pg_stat_replication)
 AND (SELECT system_identifier::text FROM pg_catalog.pg_control_system())=$9
 AND host(inet_server_addr())=$10 AND left(pg_catalog.pg_walfile_name(pg_catalog.pg_current_wal_flush_lsn()),8)=$11
 AND (SELECT count(*) FROM engine.cluster_onboarding_targets WHERE operation_id=o.id AND operation_attempt=o.attempt AND cluster_id=s.cluster_id)=2
 FOR SHARE OF s NOWAIT`, f.Installation, owner.ID, owner.Attempt, p.op.State, p.op.CurrentStep, p.raw, expansionWire(f), p.until, fmt.Sprint(f.System), p.address, p.history).Scan(&one)
	if err != nil {
		return errors.Join(errExpansionHeld, err)
	}
	return nil
}

// The first row reserves the request. Only an observation of that same
// submission can pin a UID. The generation belongs to the submitting tenure,
// even when the same holder has renewed its authority before readback.
type pairBackup struct {
	Request    string `json:"request"`
	Attempt    int64  `json:"attempt"`
	Generation int64  `json:"generation"`
	UID        string `json:"backup_uid"`
}

func readPairBackup(ctx context.Context, db clusterAutomaticRecoveryReader, cluster, operation string, attempt int64) (pairBackup, error) {
	return readBackupEvents(ctx, db, cluster, operation, attempt, "ssh_pair_backup")
}

func readBackupEvents(ctx context.Context, db clusterAutomaticRecoveryReader, cluster, operation string, attempt int64, event string) (pairBackup, error) {
	rows, err := db.QueryContext(ctx, `SELECT state,CASE WHEN octet_length(details_json)<=1024 THEN details_json END
 FROM engine.cluster_operation_events WHERE cluster_id=$1 AND operation_id=$2 AND event_type=$3
 ORDER BY id LIMIT 3`, cluster, operation, event)
	if err != nil {
		return pairBackup{}, errors.Join(errExpansionHeld, err)
	}
	defer rows.Close()
	var reserved pairBackup
	for rows.Next() {
		var state string
		var raw []byte
		var item pairBackup
		if err = rows.Scan(&state, &raw); err != nil || json.Unmarshal(raw, &item) != nil || !sameClusterSSHStoredJSON(raw, []byte(expansionWire(item)), 0) ||
			item.Attempt != attempt || item.Generation < 1 || !validClusterSSHPreparationDigest(item.Request) {
			return pairBackup{}, errExpansionHeld
		}
		if reserved.Request == "" {
			if state != "pending" || item.UID != "" {
				return pairBackup{}, errExpansionHeld
			}
			reserved = item
			continue
		}
		if state != "observed" || reserved.UID != "" || !vipScopeUUID(item.UID) {
			return pairBackup{}, errExpansionHeld
		}
		reserved.UID = item.UID
		if reserved != item {
			return pairBackup{}, errExpansionHeld
		}
	}
	return reserved, rows.Err()
}

func (b pairBackup) matches(receipt map[string]any, f expansionFence, source firstDatabase, confirmation clusterSSHPreparationConfirmation, holder string) bool {
	name := clusterActionJobName(confirmation.OperationID, fmt.Sprintf("attempt:%d:snapshot", confirmation.Attempt))
	return b.UID != "" && receipt["backup_uid"] == b.UID && sourceJSONEqual(receipt["attempt"], b.Attempt) &&
		b.Attempt == confirmation.Attempt && b.Request == pairBackupRequest(f, source, name, confirmation, b.Generation, holder)
}

func pairBackupRequest(f expansionFence, source firstDatabase, name string, confirmation clusterSSHPreparationConfirmation, generation int64, holder string) string {
	return sha256HexText(expansionWire([]any{f, source, name, confirmation, generation, holder}))
}

// Only a previously reserved Backup can bridge an owner change before
// approval. Resolve its historical signer from the last tenure before the
// intent. It cannot grant a lease, change the plan or authorize a new POST.
func (p *pairPreparation) submissionHolder(ctx context.Context, q clusterAutomaticRecoveryReader) (string, error) {
	return backupSubmissionHolder(ctx, q, p.w.origin, p.w.proof.operation, "ssh_pair_backup")
}
func backupSubmissionHolder(ctx context.Context, q clusterAutomaticRecoveryReader, f expansionFence, owner operationOwner, event string) (string, error) {
	var previous string
	var generation int64
	err := q.QueryRowContext(ctx, `SELECT t.proof->>'holder', t.id
 FROM engine.cluster_operation_events b
 LEFT JOIN LATERAL (SELECT id, state, details_json::jsonb AS proof
   FROM engine.cluster_operation_events WHERE cluster_id=b.cluster_id AND event_type='controller_tenure'
   AND id<b.id ORDER BY id DESC LIMIT 1) t ON t.state='succeeded'
   AND t.id=(b.details_json::jsonb->>'generation')::bigint
   AND t.proof->>'database'=$3 AND t.proof->>'projection'=$4
   AND (b.details_json::jsonb->>'attempt')::bigint=$5
 WHERE b.cluster_id=$1 AND b.operation_id=$2 AND b.event_type=$6 AND b.state='pending'
 ORDER BY b.id LIMIT 1`, f.Installation, owner.ID, f.Database, f.Projection, owner.Attempt, event).Scan(&previous, &generation)
	if errors.Is(err, sql.ErrNoRows) {
		return owner.Holder, nil
	}
	if err != nil || previous == "" || len(previous) > 1024 || generation <= 0 || generation > owner.Generation ||
		(previous != owner.Holder && generation == owner.Generation) {
		return "", errors.Join(errExpansionHeld, err)
	}
	return previous, nil
}

// Issue at most once. The operation event precedes the only POST. A restart
// or response loss can only read that exact request, never infer absence
// from a missing object or post a second backup. Pin the first observed UID.
func (c *clusterController) pairSnapshot(ctx context.Context, snapshot clusterSSHPreparationApprovalSnapshot, confirmation clusterSSHPreparationConfirmation, check func(context.Context, *sql.Tx) error) (json.RawMessage, error) {
	p := c.preparing
	r, ok := c.runner.(*kubernetesClusterStepRunner)
	if !ok || r == nil || p == nil || r.protected == nil || r.kube == nil || p.raw != snapshot.work.Payload ||
		p.op.CurrentStep != clusterSSHQualificationStep || len(snapshot.work.Authorization.Targets) != 2 || confirmation.IdentitySource.SourceID != p.source.NodeID ||
		snapshot.work.Authorization.Version != 2 || p.op.Attempt != confirmation.Attempt || p.op.ID != confirmation.OperationID {
		return nil, errExpansionHeld
	}
	src := snapshot.work.Proof.Source
	if len(src.Members) != 1 || src.KubeSystemUID != p.namespace || src.ClusterID != p.w.origin.Installation || src.Members[0].NodeID != p.member.NodeID ||
		src.Members[0].NodeUID != p.member.NodeUID || src.Members[0].BootID != p.member.BootID || src.Members[0].MachineID != p.member.MachineID ||
		src.Members[0].Address != p.member.Address || src.Members[0].Name != p.member.Name {
		return nil, fmt.Errorf("protected pair source identity: %w", errExpansionHeld)
	}
	op, f, owner := p.op, p.w.origin, p.w.proof.operation
	name := clusterActionJobName(op.ID, fmt.Sprintf("attempt:%d:snapshot", op.Attempt))
	tx, err := p.w.begin(ctx, c.store.db, true)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = check(ctx, tx); err != nil {
		return nil, err
	}
	if err = p.current(ctx, tx); err != nil {
		return nil, err
	}
	if err = settledExpansionEffects(ctx, tx, f.Installation); err != nil {
		return nil, err
	}
	prior, err := readPairBackup(ctx, tx, f.Installation, op.ID, op.Attempt)
	if err != nil || prior.Generation > owner.Generation {
		return nil, errors.Join(errExpansionHeld, err)
	}
	first := prior.Request == ""
	signer := snapshot.work.Authorization.ControllerHolder
	if signer != owner.Holder && (first || prior.Generation >= owner.Generation) {
		return nil, errExpansionHeld
	}
	if first {
		prior.Generation = owner.Generation
	}
	request := pairBackupRequest(f, p.source, name, confirmation, prior.Generation, signer)
	if !first && request != prior.Request {
		return nil, errExpansionHeld
	}
	pinned := prior.UID
	record := func(tx *sql.Tx, uid string) error {
		state := "pending"
		if uid != "" {
			state = "observed"
		}
		if err := insertClusterEvent(ctx, tx, op.ID, "", f.Installation, "ssh_pair_backup", state, "Protected preparation recovery point "+state+".",
			map[string]any{"request": request, "attempt": op.Attempt, "generation": prior.Generation, "backup_uid": uid}, time.Now().Unix()); err != nil {
			return err
		}
		if !time.Now().Before(p.until) {
			return errExpansionHeld
		}
		return commitExpansion(tx)
	}
	pin := func(uid string) error {
		if !vipScopeUUID(uid) {
			return errExpansionHeld
		}
		bind, err := p.w.begin(ctx, c.store.db, true)
		if err != nil {
			return err
		}
		defer bind.Rollback()
		if err = check(ctx, bind); err != nil {
			return err
		}
		if err = p.current(ctx, bind); err != nil {
			return err
		}
		pending, err := readPairBackup(ctx, bind, f.Installation, op.ID, op.Attempt)
		if err != nil || pending.Request != request || pending.UID != "" || pending.Generation != prior.Generation {
			return errors.Join(errExpansionHeld, err)
		}
		return record(bind, uid)
	}
	if first {
		// Lock waits can outlive the signed request or the sealed credentials.
		var fresh bool
		if err = tx.QueryRowContext(ctx, `SELECT $2::bigint > extract(epoch FROM clock_timestamp())-$3 AND NOT EXISTS(
		      SELECT FROM engine.cluster_onboarding_targets t JOIN engine.cluster_onboarding_credentials p ON p.target_id=t.id
		      WHERE t.operation_id=$1 AND (p.expires_at<=extract(epoch FROM clock_timestamp())
		        OR t.inspected_at<=extract(epoch FROM clock_timestamp())-$4))`, op.ID, confirmation.ConfirmedAt, clusterSSHFreshEvidenceSeconds, clusterSSHInspectionLifetimeSeconds).Scan(&fresh); err != nil || !fresh {
			return nil, errors.Join(errExpansionHeld, err)
		}
		if err = record(tx, ""); err != nil {
			return nil, err
		}
		if ctx.Err() != nil || !time.Now().Before(p.until) {
			return nil, errExpansionHeld
		}
	} else if err = tx.Rollback(); err != nil {
		return nil, err
	}
	receipt, err := r.protectedSnapshot(ctx, op, name, request, pinned, first, pin)
	if err != nil || !pairRecoverySource(p.source, f, confirmation.IdentitySource.SourceID, receipt) {
		return nil, errors.Join(errExpansionHeld, err)
	}
	p.backup = pairBackup{Request: request, Attempt: op.Attempt, Generation: prior.Generation, UID: cleanText(receipt["backup_uid"])}
	return json.Marshal(receipt)
}

// The exclusive reservation, not a Kubernetes NotFound, determines whether
// submission is permitted. Both flows use the same API and CSI proof.
func (r *kubernetesClusterStepRunner) protectedSnapshot(ctx context.Context, op clusterControllerOperation, name, request, pinned string, first bool, pin func(string) error) (map[string]any, error) {
	var err error
	if first {
		// Save an acknowledged UID before readback. Never adopt a
		// same-name replacement after a delayed or failed GET.
		pinned, err = r.submitCNPGBackup(ctx, op, request)
		if err == nil {
			if err = pin(pinned); err != nil {
				return nil, err
			}
		} else {
			pinned = ""
		}
	}
	backup, getErr := r.backingObject(ctx, recoveryBackups+name)
	if getErr != nil {
		return nil, errors.Join(errExpansionCommit, getErr)
	}
	meta := nestedMap(backup, "metadata")
	uid := cleanText(meta["uid"])
	if !vipScopeUUID(uid) || meta["deletionTimestamp"] != nil || meta["name"] != name || meta["namespace"] != "borealis" ||
		nestedMap(meta, "labels")["borealis.io/operation-id"] != op.ID || nestedMap(meta, "annotations")[pairSnapshotAnnotation] != request ||
		(pinned != "" && uid != pinned) {
		return nil, errExpansionHeld
	}
	if pinned == "" {
		if err = pin(uid); err != nil {
			return nil, err
		}
	}
	switch nestedMap(backup, "status")["phase"] {
	case "failed":
		return nil, errors.New("protected pre-change PostgreSQL backup failed")
	case "completed":
	default:
		return nil, errBackingPending
	}
	return r.proveRecoveryPoint(ctx, op, backup, nil, nil, nil)
}
