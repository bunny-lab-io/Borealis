package main

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"os"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
	"borealis/api-backend/internal/clusterremote"
)

// Used by pending, claim and dispatch on the original Engine. The clean pair
// and its member/VIPs came from the controller's independently checked proof.
const clusterSSHPrerequisiteSource = `o.payload_json::jsonb->>'joining_host_prerequisites'='true'
 AND o.payload_json::jsonb->>'inspection_only'='false' AND o.payload_json::jsonb->>'prerequisite_phase'='running'
 AND c.id=1 AND c.enabled=1 AND c.active_size=1 AND c.desired_size=1
 AND c.status='Healthy' AND c.hmr_state='inactive' AND c.baseline_release=o.payload_json::jsonb->>'baseline_release'
 AND c.baseline_sha=o.payload_json::jsonb->>'baseline_sha'
 AND c.control_plane_vip=o.payload_json::jsonb#>>'{ssh_inspection,proof,source,ControlPlaneVIP}'
 AND c.edge_vip=o.payload_json::jsonb#>>'{ssh_inspection,proof,source,EdgeVIP}'
 AND EXISTS(SELECT 1 FROM engine.cluster_nodes n WHERE n.membership_state='Active' AND n.application_state='active'
 AND n.id=o.payload_json::jsonb#>>'{ssh_inspection,proof,source,Members,0,NodeID}' AND n.node_name=worker.node_name
 AND n.node_name=o.payload_json::jsonb#>>'{ssh_inspection,proof,source,Members,0,Name}'
 AND n.management_ip=o.payload_json::jsonb#>>'{ssh_inspection,proof,source,Members,0,Address}')
 AND (SELECT count(*) FROM engine.cluster_nodes WHERE membership_state='Active')=1
 AND NOT EXISTS(SELECT 1 FROM engine.cluster_admissions WHERE cluster_id=c.cluster_id AND state IN ('Pending Quorum','Approved','Recovery Required'))
 AND (SELECT count(*) FROM engine.cluster_onboarding_targets WHERE operation_id=o.id)=2`

const clusterSSHPrerequisiteAuthority = clusterSSHPrerequisiteSource + ` AND COALESCE(o.error_text,'')=''
 AND NOT EXISTS(SELECT 1 FROM engine.cluster_onboarding_targets other WHERE other.operation_id=o.id
 AND (other.cluster_id<>c.cluster_id OR other.operation_attempt<>o.attempt OR other.current_step NOT IN ('prerequisites','prerequisite_started','prerequisite_done')))`

const clusterSSHPrerequisiteReadbackAuthority = clusterSSHPrerequisiteSource + ` AND o.error_text='` + clusterSSHPrerequisiteStopReason + `'`

const clusterSSHInspectionClaimSteps = `(t.current_step='inspect' OR (t.current_step='prerequisites' AND ` + clusterSSHPrerequisiteAuthority + `)
 OR (t.current_step='prerequisite_unknown' AND ` + clusterSSHPrerequisiteReadbackAuthority + `))`

type clusterSSHPrerequisiteClient interface {
	PrepareJoiningPrerequisites(context.Context, []byte, *clusterbootstrap.JoiningPrerequisiteScript) error
}

const clusterSSHPrerequisiteStopReason = "Prerequisite stop requested. Dispatched commands retain custody until their outcomes are known."

var errSSHPrerequisiteSource = errors.New("Could not verify the original Engine's GitHub credential and immutable joining-host prerequisite script. Check release identity, asset access, quota and unlocked Credentials.")
var errSSHPrerequisiteDispatch = errors.New("Fresh host identity, clean state or prerequisite execution authority changed before dispatch.")
var errClusterSSHPrerequisiteResidue = errors.New("The clean-host check could not confirm both targets are free of prior Borealis preparation, node-manager and removal state. Select clean Ubuntu hosts.")
var errSSHPrerequisiteUncertain = errors.New("The joining-host prerequisite command was dispatched and its final effects need reconciliation. Automatic replay is disabled.")

// The credential-bearing context reaches only the first-party release reader.
// A live check of this host and its pinned binding precedes the durable dispatch.
func (s *postgresOperatorStore) executeSSHPrerequisites(ctx context.Context, auth *authService, lease clusterSSHTargetLease, sealed sealedClusterSSHCredentials, client clusterSSHInspectionClient, sudo []byte, report clusterSSHInspectionReport) error {
	remote, ok := client.(clusterSSHPrerequisiteClient)
	if !ok || report.valid() != nil || !report.NoExistingInstallation || !report.SupportedPlatform || !report.PrerequisiteClean {
		return errSSHPrerequisiteDispatch
	}
	var release, sha string
	if s.db.QueryRowContext(ctx, `SELECT o.payload_json::jsonb->>'baseline_release',o.payload_json::jsonb->>'baseline_sha'
 FROM engine.cluster_operations o JOIN engine.cluster_state c ON c.active_operation_id=o.id
 WHERE o.id=$1 AND o.kind='ssh_onboarding' AND o.attempt=$2 AND o.state='running' AND o.current_step=$3
 AND c.baseline_release=o.payload_json::jsonb->>'baseline_release' AND c.baseline_sha=o.payload_json::jsonb->>'baseline_sha'`,
		lease.OperationID, lease.OperationAttempt, clusterSSHInspectionOperationStep).Scan(&release, &sha) != nil {
		return errSSHPrerequisiteDispatch
	}
	expected := clusterBaselineExpected(release, sha)
	var script *clusterbootstrap.JoiningPrerequisiteScript
	checkCtx, cancel := context.WithTimeout(ctx, clusterGitHubCredentialTimeout)
	err := withClusterGitHubCredential(checkCtx, auth, func(readCtx context.Context) error {
		var err error
		script, err = fetchClusterJoiningPrerequisiteScript(readCtx, expected)
		return err
	})
	cancel()
	if err != nil || script == nil {
		return errSSHPrerequisiteSource
	}
	if err := s.beginSSHPrerequisite(ctx, lease, sealed, report, release, sha); err != nil {
		return errSSHPrerequisiteDispatch
	}
	err = remote.PrepareJoiningPrerequisites(ctx, sudo, script)
	settle, done := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer done()
	return s.settleSSHPrerequisite(settle, lease, true, err)
}

func (s *postgresOperatorStore) beginSSHPrerequisite(ctx context.Context, lease clusterSSHTargetLease, sealed sealedClusterSSHCredentials, r clusterSSHInspectionReport, release, sha string) error {
	if lease.Step != "prerequisites" || r.valid() != nil || !r.NoExistingInstallation || !r.SupportedPlatform || !r.PrerequisiteClean || !sealed.binding.valid() ||
		sealed.binding.OperationID != lease.OperationID || sealed.binding.TargetID != lease.TargetID {
		return errClusterConflict
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return errClusterUnavailable
	}
	defer tx.Rollback()
	if err = lockClusterSSHWorkerAuthority(ctx, tx, lease.OperationID, lease.TargetID); err != nil {
		return err
	}
	var cluster string
	var now int64
	err = tx.QueryRowContext(ctx, `WITH moment AS (SELECT floor(extract(epoch FROM clock_timestamp()))::bigint AS now)
 UPDATE engine.cluster_onboarding_targets t SET current_step='prerequisite_started',updated_at=moment.now
 FROM engine.cluster_operations o,engine.cluster_state c,engine.cluster_application_leases l,engine.cluster_onboarding_credentials p,
 engine.aegis_cipher_state a,moment,(SELECT $18::text AS node_name) worker
 WHERE t.id=$1 AND t.operation_id=$2 AND t.lease_holder=$3 AND t.lease_generation=$4 AND t.current_step='prerequisites'
 AND t.state='running' AND t.lease_expires_at>moment.now AND t.credential_state='available'
 AND t.cluster_id=c.cluster_id AND t.management_ip=$10 AND t.ssh_port=$11 AND t.host_key_fingerprint=$12
 AND t.inspected_attempt=o.attempt AND t.inspected_generation>0 AND t.inspected_at>moment.now-$19
 AND t.inspection_json::jsonb->>'machine_id'=$13 AND t.inspection_json::jsonb->>'boot_id'=$14
 AND t.inspection_json::jsonb->>'hostname'=$15 AND t.inspection_json::jsonb->>'connected_prefix'=$16
 AND t.inspection_json::jsonb->>'os_version'=$17 AND t.inspection_json::jsonb->>'supported_platform'='true'
 AND t.inspection_json::jsonb->>'no_existing_installation'='true' AND t.inspection_json::jsonb->>'prerequisite_clean'='true'
 AND o.id=t.operation_id AND o.kind='ssh_onboarding' AND o.state='running' AND o.current_step='inspect_ssh_targets'
 AND o.attempt=t.operation_attempt AND o.attempt=$5 AND c.active_operation_id=o.id AND c.baseline_release=$20 AND c.baseline_sha=$21
 AND l.name=$6 AND l.holder=$7 AND l.expires_at>moment.now AND t.cluster_id=$22
 AND p.target_id=t.id AND p.expires_at>moment.now AND p.aegis_generation=$8 AND p.ciphertext=$9
 AND a.id=1 AND a.verification_token=p.aegis_generation AND `+clusterSSHPrerequisiteAuthority+`
 RETURNING t.cluster_id,moment.now`, lease.TargetID, lease.OperationID, lease.Holder, lease.Generation, lease.OperationAttempt,
		clusterControllerLeaseName, lease.ControllerHolder, sealed.generation, sealed.ciphertext, sealed.binding.Address, sealed.binding.Port, sealed.binding.Fingerprint,
		r.MachineID, r.BootID, r.Hostname, r.ConnectedPrefix, r.OSVersion, os.Getenv("BOREALIS_ENGINE_NODE_NAME"), clusterSSHFreshEvidenceSeconds, release, sha, sealed.binding.ClusterID).Scan(&cluster, &now)
	if err != nil {
		return errClusterConflict
	}
	details := map[string]any{"target_id": lease.TargetID, "address": sealed.binding.Address, "host_key_fingerprint": sealed.binding.Fingerprint, "machine_id": r.MachineID, "boot_id": r.BootID, "attempt": lease.OperationAttempt, "generation": lease.Generation, "release": release, "source_sha": sha}
	if insertClusterEvent(ctx, tx, lease.OperationID, "", cluster, "ssh_prerequisite_started", "running", "Verified the release and clean host. Dispatching the joining-host prerequisite command.", details, now) != nil || tx.Commit() != nil {
		return errClusterUnavailable
	}
	return nil
}

// Dispatch opens a command channel only on the already inspected SSH connection.
// A different boot of that same clean host ends every process and connection
// from the original boot. This observation records stopped, possibly partial
// effects and never supplies permission to run the prerequisite command again.
func (s *postgresOperatorStore) confirmSSHPrerequisiteReboot(ctx context.Context, lease clusterSSHTargetLease, sealed sealedClusterSSHCredentials, r clusterSSHInspectionReport) error {
	if lease.Step != "prerequisite_unknown" || r.valid() != nil || !r.NoExistingInstallation || !r.SupportedPlatform || !r.PrerequisiteClean ||
		!sealed.binding.valid() || sealed.binding.OperationID != lease.OperationID || sealed.binding.TargetID != lease.TargetID {
		return errClusterConflict
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return errClusterUnavailable
	}
	defer tx.Rollback()
	if err = lockClusterSSHWorkerAuthority(ctx, tx, lease.OperationID, lease.TargetID); err != nil {
		return err
	}
	var cluster, previousBoot string
	var now, started int64
	err = tx.QueryRowContext(ctx, `WITH moment AS (SELECT floor(extract(epoch FROM clock_timestamp()))::bigint AS now)
 UPDATE engine.cluster_onboarding_targets t SET current_step='prerequisite_stopped',state='queued',lease_holder='',lease_expires_at=0,updated_at=moment.now
 FROM engine.cluster_operations o,engine.cluster_state c,engine.cluster_application_leases l,engine.cluster_onboarding_credentials p,
 engine.aegis_cipher_state a,moment,(SELECT $15::text AS node_name) worker
 WHERE t.id=$1 AND t.operation_id=$2 AND t.lease_holder=$3 AND t.lease_generation=$4 AND t.operation_attempt=$5
 AND t.current_step='prerequisite_unknown' AND t.state='running' AND t.lease_expires_at>moment.now AND t.credential_state='available'
 AND t.management_ip=$6 AND t.ssh_port=$7 AND t.host_key_fingerprint=$8 AND t.inspected_attempt=o.attempt AND t.inspected_generation>0
 AND t.inspection_json::jsonb->>'machine_id'=$9 AND t.inspection_json::jsonb->>'boot_id'<>$10
 AND t.inspection_json::jsonb->>'hostname'=$11 AND t.inspection_json::jsonb->>'connected_prefix'=$12
 AND p.target_id=t.id AND p.expires_at>moment.now AND p.aegis_generation=$13 AND p.ciphertext=$14
 AND a.id=1 AND a.verification_token=p.aegis_generation
 AND o.id=t.operation_id AND o.attempt=t.operation_attempt AND o.state='running' AND o.kind='ssh_onboarding' AND o.current_step='inspect_ssh_targets'
 AND c.active_operation_id=o.id AND c.cluster_id=t.cluster_id AND t.cluster_id=$16 AND l.name=$17 AND l.holder=$18 AND l.expires_at>moment.now
 AND `+clusterSSHPrerequisiteReadbackAuthority+`
 RETURNING t.cluster_id,t.inspection_json::jsonb->>'boot_id',moment.now,
 (SELECT created_at FROM engine.cluster_operation_events WHERE operation_id=o.id AND cluster_id=t.cluster_id AND event_type='ssh_prerequisite_started'
 AND details_json::jsonb->>'target_id'=t.id AND details_json::jsonb->>'attempt'=o.attempt::text
 AND details_json::jsonb->>'address'=t.management_ip AND details_json::jsonb->>'host_key_fingerprint'=t.host_key_fingerprint
 AND details_json::jsonb->>'machine_id'=$9 AND details_json::jsonb->>'boot_id'=t.inspection_json::jsonb->>'boot_id')`,
		lease.TargetID, lease.OperationID, lease.Holder, lease.Generation, lease.OperationAttempt, sealed.binding.Address, sealed.binding.Port, sealed.binding.Fingerprint,
		r.MachineID, r.BootID, r.Hostname, r.ConnectedPrefix, sealed.generation, sealed.ciphertext, os.Getenv("BOREALIS_ENGINE_NODE_NAME"), sealed.binding.ClusterID,
		clusterControllerLeaseName, lease.ControllerHolder).Scan(&cluster, &previousBoot, &now, &started)
	if err != nil || !vipScopeUUID(previousBoot) || previousBoot == r.BootID || started > now {
		return errClusterConflict
	}
	details := map[string]any{"target_id": lease.TargetID, "address": sealed.binding.Address, "attempt": lease.OperationAttempt, "generation": lease.Generation, "previous_boot_id": previousBoot, "observed_boot_id": r.BootID, "elapsed_seconds": now - started, "effects": "stopped_packages_may_remain"}
	if insertClusterEvent(ctx, tx, lease.OperationID, "", cluster, "ssh_prerequisite_stopped", "queued", "Verified a new boot on the original clean host. The old command has stopped. Installed packages may remain.", details, now) != nil || tx.Commit() != nil {
		return errClusterUnavailable
	}
	return nil
}

// Recording the disposition of an issued command conveys no new permission.
// A late worker cannot turn an expired or superseded dispatch into success.
func (s *postgresOperatorStore) settleSSHPrerequisite(ctx context.Context, lease clusterSSHTargetLease, started bool, cause error) error {
	if lease.Step != "prerequisites" || (!started && cause == nil) {
		return errClusterConflict
	}
	from, step, message := "prerequisites", "prerequisite_failed", "Pinned SSH login, sudo or host inspection failed before prerequisite dispatch."
	state := "queued"
	if started {
		from, step, message = "prerequisite_started", "prerequisite_done", "The release-matched joining-host prerequisite command completed."
		if clusterremote.JoiningPrerequisiteNotStarted(cause) {
			step, message = "prerequisite_failed", clusterremote.JoiningPrerequisiteFailure(cause)+". The SSH command did not start."
		} else if clusterremote.JoiningPrerequisiteStopped(cause) {
			step, message = "prerequisite_exit_failed", clusterremote.JoiningPrerequisiteFailure(cause)+". The command and cleanup finished. Installed packages may remain."
		} else if cause != nil {
			step, state, message = "prerequisite_unknown", "recovery_required", clusterremote.JoiningPrerequisiteFailure(cause)+". "+errSSHPrerequisiteUncertain.Error()
		}
	} else if errors.Is(cause, errSSHPrerequisiteSource) {
		message = errSSHPrerequisiteSource.Error()
	} else if errors.Is(cause, errSSHPrerequisiteDispatch) {
		message = errSSHPrerequisiteDispatch.Error()
	}
	return s.recordSSHPrerequisiteOutcome(ctx, lease, from, step, state, message)
}

func (s *postgresOperatorStore) recordSSHPrerequisiteOutcome(ctx context.Context, lease clusterSSHTargetLease, from, step, state, message string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return errClusterUnavailable
	}
	defer tx.Rollback()
	var cluster, address string
	var now, elapsed int64
	err = tx.QueryRowContext(ctx, `WITH moment AS (SELECT floor(extract(epoch FROM clock_timestamp()))::bigint now)
 UPDATE engine.cluster_onboarding_targets t SET current_step=$7,state=$8,lease_holder='',lease_expires_at=0,updated_at=moment.now
 FROM engine.cluster_operations o,engine.cluster_state c,moment
 WHERE t.id=$1 AND t.operation_id=$2 AND t.lease_holder=$3 AND t.lease_generation=$4 AND t.operation_attempt=$5 AND t.current_step=$6
 AND t.state='running' AND t.lease_expires_at>moment.now AND o.id=t.operation_id AND o.attempt=t.operation_attempt
 AND c.active_operation_id=o.id AND o.state='running' AND o.current_step='inspect_ssh_targets' AND o.kind='ssh_onboarding'
 AND o.payload_json::jsonb->>'prerequisite_phase'='running'
 RETURNING t.cluster_id,t.management_ip,moment.now,COALESCE(moment.now-(SELECT max(created_at) FROM engine.cluster_operation_events
 WHERE operation_id=o.id AND event_type='ssh_prerequisite_started' AND details_json::jsonb->>'target_id'=t.id),0)`,
		lease.TargetID, lease.OperationID, lease.Holder, lease.Generation, lease.OperationAttempt, from, step, state).Scan(&cluster, &address, &now, &elapsed)
	if errors.Is(err, sql.ErrNoRows) {
		return errClusterConflict
	}
	if err != nil {
		return errClusterUnavailable
	}
	details := map[string]any{"target_id": lease.TargetID, "address": address, "attempt": lease.OperationAttempt, "generation": lease.Generation, "elapsed_seconds": elapsed, "effects": step}
	if insertClusterEvent(ctx, tx, lease.OperationID, "", cluster, "ssh_"+step, state, message, details, now) != nil || tx.Commit() != nil {
		return errClusterUnavailable
	}
	return nil
}

// An expired dispatch has unknown effects even if SSH later delivers a reply.
// Only both successful receipts restart ordinary inspection and qualification.
func (c *clusterController) reconcileSSHPrerequisites(ctx context.Context, op clusterControllerOperation) error {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return errClusterUnavailable
	}
	defer tx.Rollback()
	if err = c.requireLeaseOwnership(ctx, tx); err != nil {
		return err
	}
	var cluster string
	var now int64
	if tx.QueryRowContext(ctx, `SELECT cluster_id FROM engine.cluster_state WHERE id=1 AND active_operation_id=$1 FOR UPDATE`, op.ID).Scan(&cluster) != nil ||
		tx.QueryRowContext(ctx, `SELECT floor(extract(epoch FROM clock_timestamp()))::bigint FROM engine.cluster_operations WHERE id=$1 AND kind='ssh_onboarding'
 AND state='running' AND current_step='inspect_ssh_targets' AND attempt=$2 AND payload_json::jsonb=$3::jsonb AND payload_json::jsonb->>'prerequisite_phase'='running' AND payload_json::jsonb->>'joining_host_prerequisites'='true' FOR UPDATE`, op.ID, op.Attempt, marshalClusterJSON(op.Payload)).Scan(&now) != nil {
		return errClusterConflict
	}
	// A controller restart may discover a dispatched command after its worker
	// died. Retain custody and its last known checkpoint without redispatch.
	rows, err := tx.QueryContext(ctx, `SELECT id,current_step,lease_generation,lease_expires_at,management_ip,
 EXISTS(SELECT 1 FROM engine.cluster_onboarding_credentials p JOIN engine.aegis_cipher_state a ON p.aegis_generation=a.verification_token
 WHERE p.target_id=t.id AND a.id=1 AND p.expires_at>$2) AS available,inspected_at,
 COALESCE((SELECT max(created_at) FROM engine.cluster_operation_events WHERE operation_id=t.operation_id AND event_type='ssh_prerequisite_started'
 AND details_json::jsonb->>'target_id'=t.id),0)
 FROM engine.cluster_onboarding_targets t WHERE operation_id=$1 AND operation_attempt=$3 ORDER BY id FOR UPDATE`, op.ID, now, op.Attempt)
	if err != nil {
		return errClusterUnavailable
	}
	type target struct {
		id, step, address                       string
		generation, expires, inspected, started int64
		available                               bool
	}
	var targets []target
	for rows.Next() {
		var t target
		if rows.Scan(&t.id, &t.step, &t.generation, &t.expires, &t.address, &t.available, &t.inspected, &t.started) != nil {
			rows.Close()
			return errClusterUnavailable
		}
		targets = append(targets, t)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return errClusterUnavailable
	}
	rows.Close()
	if len(targets) != 2 {
		return errClusterSSHCohort
	}
	var stopRequested bool
	if err = tx.QueryRowContext(ctx, `SELECT COALESCE(error_text,'')=$2 FROM engine.cluster_operations WHERE id=$1`, op.ID, clusterSSHPrerequisiteStopReason).Scan(&stopRequested); err != nil {
		return errClusterUnavailable
	}
	var complete, failed, uncertain, inFlight int
	for _, t := range targets {
		step := t.step
		state, message := "queued", ""
		switch step {
		case "prerequisite_done":
			complete++
		case "prerequisite_failed", "prerequisite_exit_failed", "prerequisite_stopped":
			failed++
		case "prerequisite_unknown":
			uncertain++
		case "prerequisite_started":
			if t.expires <= now || !t.available {
				step, state, message = "prerequisite_unknown", "recovery_required", "The SSH worker lease expired before the command outcome was recorded. "
				if !t.available {
					message = "The approved SSH credential became unavailable before the command outcome was recorded. "
				}
				message += errSSHPrerequisiteUncertain.Error()
				uncertain++
			} else {
				inFlight++
			}
		case "prerequisites":
			if stopRequested || !t.available || t.inspected <= now-clusterSSHFreshEvidenceSeconds {
				step, message = "prerequisite_failed", "Prerequisite dispatch was withheld because the SSH credential or clean-host evidence expired."
				if stopRequested {
					message = "Operator stopped this host before prerequisite dispatch."
				}
				failed++
			}
		default:
			return errClusterConflict
		}
		if step != t.step {
			if _, err = tx.ExecContext(ctx, `UPDATE engine.cluster_onboarding_targets SET current_step=$2,state=$3,lease_holder='',lease_expires_at=0,updated_at=$4 WHERE id=$1`, t.id, step, state, now); err != nil {
				return errClusterUnavailable
			}
			details := map[string]any{"target_id": t.id, "address": t.address, "attempt": op.Attempt, "generation": t.generation, "effects": step}
			if t.started > 0 {
				details["elapsed_seconds"] = now - t.started
			}
			if insertClusterEvent(ctx, tx, op.ID, "", cluster, "ssh_"+step, state, message, details, now) != nil {
				return errClusterUnavailable
			}
		}
	}
	if uncertain != 0 || inFlight != 0 || (complete != 2 && failed == 0) {
		return tx.Commit()
	}
	message := "Both joining hosts completed prerequisites. Starting a fresh pinned inspection before qualification."
	event := "ssh_prerequisites_complete"
	state := "running"
	if complete == 2 && !stopRequested {
		if _, err = tx.ExecContext(ctx, `UPDATE engine.cluster_onboarding_targets SET current_step='inspect',state='queued',inspection_json='{}',inspected_at=0,
 inspected_attempt=0,inspected_generation=0,updated_at=$2 WHERE operation_id=$1`, op.ID, now); err != nil {
			return errClusterUnavailable
		}
		payload := maps.Clone(op.Payload)
		payload["prerequisite_phase"] = "completed"
		if _, err = tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET payload_json=$3,updated_at=$2 WHERE id=$1`, op.ID, now, marshalClusterJSON(payload)); err != nil {
			return errClusterUnavailable
		}
	} else {
		event, state, message = "ssh_prerequisites_failed", "failed", "Joining-host prerequisites stopped. Review each host's recorded result before submitting again."
		if stopRequested {
			event, state, message = "ssh_prerequisites_stopped", "cancelled", "The requested stop is complete. All dispatched prerequisite commands have settled. Review per-host outcomes."
		}
		if _, err = tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET state=$4,error_text=$2,finished_at=$3,updated_at=$3 WHERE id=$1`, op.ID, message, now, state); err != nil {
			return errClusterUnavailable
		}
		if _, err = tx.ExecContext(ctx, `UPDATE engine.cluster_onboarding_targets SET state=$3,credential_state='required',lease_holder='',lease_expires_at=0,
 lease_generation=lease_generation+1,updated_at=$2 WHERE operation_id=$1`, op.ID, now, state); err != nil {
			return errClusterUnavailable
		}
		if _, err = tx.ExecContext(ctx, `UPDATE engine.cluster_state SET active_operation_id=NULL,updated_at=$2 WHERE active_operation_id=$1`, op.ID, now); err != nil {
			return errClusterUnavailable
		}
	}
	if insertClusterEvent(ctx, tx, op.ID, "", cluster, event, state, message, map[string]any{"attempt": op.Attempt}, now) != nil || tx.Commit() != nil {
		return errClusterUnavailable
	}
	if state == "failed" || state == "cancelled" {
		return c.store.cleanupClusterSSHCredentials(ctx)
	}
	return nil
}
