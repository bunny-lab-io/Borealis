package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

func (c *clusterController) advanceClusterSSHPreparedAdmission(ctx context.Context, operation clusterControllerOperation, original clusterSSHPreparedAuthority) error {
	return c.settleClusterSSHPreparedAdmission(ctx, operation, original, clusterSSHPreparedObservation{}, false)
}

func (c *clusterController) finishClusterSSHPreparedAdmission(ctx context.Context, operation clusterControllerOperation, original clusterSSHPreparedAuthority, observed clusterSSHPreparedObservation) error {
	deadline, bounded := ctx.Deadline()
	if !bounded || time.Until(deadline) > 60*time.Second || !clusterSSHPreparedAdmissionSameObserved(operation, c.holder, original, observed) {
		return errClusterConflict
	}
	return c.settleClusterSSHPreparedAdmission(ctx, operation, original, observed, true)
}

// The existing membership runner proves deployment and soaks. This transaction
// retains its normal member-row behavior without manufacturing invitation rows
// or changing the original SSH operation kind/attempt. Native journals remain.
func (c *clusterController) settleClusterSSHPreparedAdmission(ctx context.Context, operation clusterControllerOperation, original clusterSSHPreparedAuthority, observed clusterSSHPreparedObservation, complete bool) error {
	if c == nil || c.store == nil || c.store.db == nil || operation.Kind != "ssh_onboarding" ||
		(!complete && operation.CurrentStep != "apply_membership") || (complete && operation.CurrentStep != "verify_quorum") {
		return errClusterConflict
	}
	b, err := readClusterSSHPreparedStoreBinding(ctx, c.store.db, original, operation, c.holder)
	if err != nil {
		return err
	}
	roles := marshalClusterJSON(map[string]any{"k3s_version": original.version})
	const health = `{"startup":"passed","readiness":"passed","liveness":"passed","direct_endpoint":"passed","service":"passed","database":"passed","scheduler":"passed","agent_path":"passed","wireguard":"passed"}`
	event, message := "operation_step_completed", "Prepared targets completed admission deployment and health soaks; final quorum verification remains."
	state := "running"
	bootRequired := operation.Payload["require_member_boot"] == true
	if _, ok := operation.Payload["require_member_boot"]; ok && !bootRequired {
		return errClusterConflict
	}
	if complete {
		event, message = "membership_admitted", "Prepared cohort admitted after deployment, health soaks and independent quorum verification. Verifying K3s boot activation on the admitted hosts."
		if !bootRequired {
			event, state, message = "operation_succeeded", "succeeded", "Prepared cohort admitted under its original release contract. K3s boot persistence was not verified."
		}
	}
	details := map[string]any{"kind": operation.Kind, "attempt": operation.Attempt, "step": operation.CurrentStep}
	if complete && bootRequired {
		recordAdmittedRecoveryArtifact(original.queue.ConfigJSON, details)
	}
	member := c.currentMembership()
	if member != nil {
		if !bootRequired || member.check(ctx) != nil {
			return errExpansionHeld
		}
		if !complete {
			b.requiredMarker = clusterSSHPreparedAdmissionRunning
		}
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return errClusterConflict
	}
	defer tx.Rollback()
	var now int64
	if member == nil {
		now, err = b.lock(ctx, tx)
	} else {
		now, err = b.lockForExpansion(ctx, tx, member.origin)
	}
	if err != nil {
		return err
	}
	var currentError string
	if tx.QueryRowContext(ctx, `SELECT COALESCE(error_text,'') FROM engine.cluster_operations WHERE id=$1`, operation.ID).Scan(&currentError) != nil ||
		(!complete && currentError != clusterSSHPreparedAdmissionRunning) || (complete && currentError != "") {
		return errClusterConflict
	}
	// Existing SHARE locks retain these exact expiries until commit, including
	// after credential deletion. No terminal write may outlive their authority.
	var expiresAt int64
	if tx.QueryRowContext(ctx, `SELECT LEAST(l.expires_at,MIN(p.expires_at))
 FROM engine.cluster_application_leases l,engine.cluster_onboarding_credentials p
 JOIN engine.cluster_onboarding_targets t ON t.id=p.target_id
 WHERE l.name=$1 AND l.holder=$2 AND t.operation_id=$3 GROUP BY l.expires_at`,
		clusterControllerLeaseName, b.holder, operation.ID).Scan(&expiresAt) != nil {
		return errClusterConflict
	}
	if complete {
		durableIDs := make(map[string]string, len(original.proof.Cohort.Targets))
		for _, target := range original.proof.Cohort.Targets {
			var durableID string
			err := tx.QueryRowContext(ctx, `INSERT INTO engine.cluster_nodes
 (id,node_name,hostname,management_ip,architecture,os_version,membership_state,application_state,release_tag,release_sha,drain_reason,roles_json,probe_health_json,last_seen_at,created_at,updated_at)
 VALUES($1,$2,$2,$3,$4,$5,'Active','active',$6,$7,NULL,$8,$9,$10,$10,$10)
 ON CONFLICT(node_name) DO UPDATE SET hostname=EXCLUDED.hostname,management_ip=EXCLUDED.management_ip,
 architecture=EXCLUDED.architecture,os_version=EXCLUDED.os_version,membership_state='Active',application_state='active',
 release_tag=EXCLUDED.release_tag,release_sha=EXCLUDED.release_sha,drain_reason=NULL,roles_json=EXCLUDED.roles_json,
 probe_health_json=EXCLUDED.probe_health_json,last_seen_at=EXCLUDED.last_seen_at,updated_at=EXCLUDED.updated_at
 WHERE engine.cluster_nodes.membership_state='Removed' OR engine.cluster_nodes.id=EXCLUDED.id RETURNING id`,
				target.Binding.TargetID, target.Report.Hostname, target.Binding.Address, target.Report.Architecture, target.Report.OSVersion,
				original.baseline.Release, original.baseline.SourceSHA, roles, health, now).Scan(&durableID)
			if err != nil || durableID == "" {
				return errClusterConflict
			}
			durableIDs[target.Binding.TargetID] = durableID
		}
		if bootRequired {
			// Retain the writer identity in the original admission transaction.
			// CNPG promotion changes the primary, but preserves this identifier.
			var systemID string
			if err := tx.QueryRowContext(ctx, `SELECT system_identifier::text FROM pg_catalog.pg_control_system() WHERE NOT pg_catalog.pg_is_in_recovery()`).Scan(&systemID); err != nil || systemID != original.queue.databaseSystemID {
				return fmt.Errorf("original PostgreSQL writer identity changed before admission: %w", errClusterConflict)
			}
			details["postgres_system_identifier"] = systemID
			encoded, err := encodeClusterSSHAdmittedMembers(operation, original, observed, durableIDs)
			if err != nil {
				return err
			}
			runner, ok := c.runner.(*kubernetesClusterStepRunner)
			if !ok || runner.controllerHolder != c.holder || runner.namespace != "borealis" {
				return errClusterConflict
			}
			image := clusterOperationActionImage(operation, runner.actionImage)
			if !borealisOperatorImmutableImageRefPattern.MatchString(image) {
				return errClusterConflict
			}
			details["admitted_members"] = json.RawMessage(encoded)
			// Original admission authority grants only enablement of these exact
			// newly admitted voters. A future controller may deliver and verify the
			// immutable grant while the original reservation is still held.
			details["member_boot_authorization"] = map[string]any{
				"verb": clusterbootstrap.AdmittedMemberBootVerb, "namespace": runner.namespace, "image": image,
				"admitted_members_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(encoded))),
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO engine.cluster_operation_events
 (operation_id,cluster_id,event_type,state,message,details_json,created_at) VALUES($1,$2,$3,$4,$5,$6,$7)`,
		operation.ID, original.queue.ClusterID, event, state, message, marshalClusterJSON(details), now); err != nil {
		return errClusterConflict
	}
	proofTime := int64(0)
	if complete {
		proofTime = observed.ObservedAt
	}
	if now, err = b.clock(ctx, tx, operation.CurrentStep, proofTime); err != nil || c.holder != b.holder || ctx.Err() != nil {
		return errClusterConflict
	}
	if !complete {
		_, err = tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET current_step='verify_quorum',error_text=NULL,updated_at=$2 WHERE id=$1`, operation.ID, now)
	} else {
		if _, err = tx.ExecContext(ctx, `UPDATE engine.cluster_onboarding_targets SET state='joined',current_step='complete',credential_state='required',updated_at=$2 WHERE operation_id=$1`, operation.ID, now); err == nil {
			_, err = tx.ExecContext(ctx, `DELETE FROM engine.cluster_onboarding_credentials WHERE target_id IN (SELECT id FROM engine.cluster_onboarding_targets WHERE operation_id=$1)`, operation.ID)
		}
		if err == nil {
			_, err = tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET current_step=CASE WHEN $3 THEN 'activate_member_boot' ELSE 'complete' END,state=CASE WHEN $3 THEN 'running' ELSE 'succeeded' END,error_text=NULL,finished_at=CASE WHEN $3 THEN NULL ELSE $2::bigint END,updated_at=$2 WHERE id=$1`, operation.ID, now, bootRequired)
		}
		if err == nil {
			result, stateErr := tx.ExecContext(ctx, `UPDATE engine.cluster_state SET active_size=3,desired_size=3,status=CASE WHEN $4::boolean THEN 'Pending Quorum' ELSE 'Healthy' END,
 config_json=CASE WHEN (config_json::jsonb ?| array['current_admission_operation_id','current_recovery_artifact_admission_id']) THEN (config_json::jsonb-'current_admission_operation_id'-'current_recovery_artifact_admission_id')::text ELSE config_json END,
 active_operation_id=CASE WHEN $3 THEN active_operation_id ELSE NULL END,updated_at=$2 WHERE id=1 AND active_operation_id=$1 AND (SELECT count(*) FROM engine.cluster_nodes WHERE membership_state='Active')=3`, operation.ID, now, bootRequired, member != nil)
			if stateErr != nil {
				return errClusterConflict
			}
			if count, countErr := result.RowsAffected(); countErr != nil || count != 1 {
				return errClusterConflict
			}
		}
	}
	if err != nil {
		return errClusterConflict
	}
	// DELETE and final state writes can wait on locks too. Check database time
	// after those waits; the deleted credentials cannot be queried by b.clock.
	var current bool
	if tx.QueryRowContext(ctx, `WITH moment AS MATERIALIZED (SELECT extract(epoch FROM clock_timestamp()) AS now)
 SELECT moment.now<$1 AND ($2::bigint=0 OR ($2::bigint<=moment.now AND $2::bigint>moment.now-60)) FROM moment`,
		expiresAt, proofTime).Scan(&current) != nil || !current || c.holder != b.holder || ctx.Err() != nil || tx.Commit() != nil {
		return errClusterConflict
	}
	return nil
}
