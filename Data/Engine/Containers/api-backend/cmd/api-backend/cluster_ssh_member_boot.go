package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

const clusterActivateMemberBoot = "activate_member_boot"

type clusterMemberBootPlan struct {
	clusterSSHAdmittedMembers
	namespace, image string
}

// The approved successor handoff covers a paired expansion. A single-host
// replacement remains under its own admitting controller's grant.
func (p clusterMemberBootPlan) permitsHolder(holder string) bool {
	if holder == "" {
		return false
	}
	if holder == p.Controller {
		return true
	}
	targets := 0
	for _, member := range p.Members {
		if member.TargetID != "" {
			targets++
		}
	}
	return targets == 2
}

type clusterMemberBootResult struct {
	member               clusterSSHAdmittedMember
	job, jobUID, failure string
	elapsed              time.Duration
}

// Reconcile one bounded step per controller pass. The membership transaction
// already committed and destroyed the SSH credentials. Nothing here can repeat
// membership admission or use the boot receipt as a general execution grant.
func (c *clusterController) activateAdmittedMemberBoot(parent context.Context, op clusterControllerOperation) error {
	r, ok := c.runner.(*kubernetesClusterStepRunner)
	if !ok || r.kube == nil || r.controllerHolder != c.holder || op.Kind != "ssh_onboarding" || op.State != "running" ||
		op.CurrentStep != clusterActivateMemberBoot || op.Payload["require_member_boot"] != true {
		return errClusterConflict
	}
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	read := func() (clusterMemberBootPlan, map[string]bool, error) {
		tx, err := c.store.db.BeginTx(ctx, nil)
		if err != nil {
			return clusterMemberBootPlan{}, nil, err
		}
		defer tx.Rollback()
		receipt, done, err := c.readAdmittedBootAuthority(ctx, tx, op)
		if err != nil {
			return receipt, nil, err
		}
		if err := c.checkMemberBootLease(ctx, tx); err != nil {
			return receipt, nil, err
		}
		return receipt, done, tx.Commit()
	}
	receipt, done, err := read()
	if err != nil {
		return err
	}
	if receipt.namespace != r.namespace {
		return errClusterConflict
	}
	for _, member := range receipt.Members {
		if member.TargetID == "" || done[member.NodeID] {
			continue
		}
		step := "node:" + member.NodeID + ":" + clusterActivateMemberBoot
		name := clusterActionJobName(op.ID, fmt.Sprintf("attempt:%d:%s", op.Attempt, step))
		req := clusterbootstrap.AdmittedMemberBoot{OperationID: op.ID, NodeID: member.NodeID, NodeUID: member.NodeUID, NodeName: member.NodeName, MemberName: member.MemberName, KubeSystemUID: receipt.KubeSystemUID, Namespace: r.namespace, Job: name}
		manifest := clusterActionJobManifest(name, r.namespace, member.NodeName, receipt.image, req.Args(), op.ID, step)
		spec := manifest["spec"].(map[string]any)
		// Failed actions age out for a fresh identity-checked reconciliation.
		// A successful acknowledgement is committed before proceeding to a peer.
		spec["activeDeadlineSeconds"], spec["ttlSecondsAfterFinished"] = 120, 300
		pod := nestedMap(nestedMap(spec, "template"), "spec")
		anySlice(pod["containers"])[0].(map[string]any)["terminationMessagePolicy"] = "FallbackToLogsOnError"
		var job map[string]any
		path := "/apis/batch/v1/namespaces/" + r.namespace + "/jobs"
		started := time.Now()
		// Preserve time in this pass to record a native read or submission timeout.
		deadline, _ := ctx.Deadline()
		native, stop := context.WithDeadline(ctx, deadline.Add(-3*time.Second))
		defer stop()
		record := func(failure string) error {
			return c.recordMemberBootResult(ctx, op, receipt, clusterMemberBootResult{
				member: member, job: name, jobUID: cleanText(nestedMap(job, "metadata")["uid"]), failure: failure, elapsed: time.Since(started),
			})
		}
		reject := func(check string, cause error) error {
			var apiErr *kubernetesAPIError
			if errors.As(cause, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode <= 599 {
				check = fmt.Sprintf("%s_http_%d", check, apiErr.StatusCode)
			} else if errors.Is(cause, context.DeadlineExceeded) {
				check += "_deadline"
			} else if errors.Is(cause, context.Canceled) {
				check += "_cancelled"
			}
			if err := record(check); err != nil {
				return err
			}
			return fmt.Errorf("admitted boot check %s: %w", check, errClusterConflict)
		}
		var observed nativeJobObservation
		m := c.currentMembership()
		if m != nil {
			nativeJobDefaults(manifest)
			charge := nativeJobCharge{Owner: m.owner, Node: member.NodeID, NodeUID: member.NodeUID, Approval: receipt.PayloadSHA256, Action: clusterbootstrap.AdmittedMemberBootVerb, Cluster: receipt.ClusterID, Phase: op.CurrentStep}
			observed, err = charge.previous(native, c.store.db, manifest)
			if err != nil {
				return err
			}
			if observed.Result != "" {
				if err := observed.result(); err != nil {
					return err
				}
				if check, err := r.verifyAdmittedBootTarget(native, req); err != nil {
					return reject(check, err)
				}
				return c.recordMemberBootResult(ctx, op, receipt, clusterMemberBootResult{member: member, job: name, jobUID: observed.JobUID, elapsed: time.Since(started)})
			}
		}
		err := r.kube.getJSON(native, path+"/"+name, &job)
		if kubernetesAPIErrorHasStatus(err, http.StatusNotFound) {
			if check, err := r.verifyAdmittedBootTarget(native, req); err != nil {
				return reject(check, err)
			}
			current, confirmed, err := read()
			if err != nil || !reflect.DeepEqual(receipt, current) {
				return errClusterConflict
			}
			if confirmed[member.NodeID] {
				return nil
			}
			if m != nil {
				if err = c.reserveProtectedBoot(native, op, receipt, member, observed.Charge, *m); err != nil {
					return err
				}
			}
			err = r.kube.doJSON(native, http.MethodPost, path, manifest, "application/json", &job, 10*time.Second)
			if kubernetesAPIErrorHasStatus(err, http.StatusConflict) {
				return nil
			}
			if err != nil {
				return reject("job_submit_unconfirmed", err)
			}
		} else if err != nil {
			return reject("job_lookup", err)
		}
		if err := validateClusterActionJobIdentity(job, manifest); err != nil {
			return reject("job_identity", err)
		}
		metadata := nestedMap(job, "metadata")
		if !vipScopeUUID(cleanText(metadata["uid"])) || metadata["deletionTimestamp"] != nil {
			return reject("job_identity", errClusterConflict)
		}
		if m != nil {
			if err = observed.identify(job, manifest); err != nil {
				return err
			}
			if !resourceConditionTrue(job, "Complete") && !resourceConditionTrue(job, "Failed") {
				return observed.persist(native, c.store.db, m.owner)
			}
			if err = observed.observe(native, r.kube, c.store.db, m.owner, job, manifest); err != nil {
				return err
			}
		}
		if resourceConditionTrue(job, "Failed") || coerceInt64(nestedMap(job, "status")["failed"]) > 0 {
			return record(r.memberBootFailure(native, job))
		}
		if coerceInt64(nestedMap(job, "status")["succeeded"]) != 1 || coerceInt64(nestedMap(job, "status")["active"]) != 0 || !resourceConditionTrue(job, "Complete") {
			return nil
		}
		if check, err := r.verifyAdmittedBootTarget(native, req); err != nil {
			return reject(check, err)
		}
		return record("")
	}
	if m := c.currentMembership(); m != nil {
		if m.project == nil {
			return errExpansionHeld
		}
		if err := m.project(ctx, receipt); err != nil {
			return err
		}
	}
	return c.recordMemberBootResult(ctx, op, receipt, clusterMemberBootResult{})
}

func (r *kubernetesClusterStepRunner) verifyAdmittedBootTarget(ctx context.Context, req clusterbootstrap.AdmittedMemberBoot) (string, error) {
	var ns struct {
		Metadata struct {
			UID               string
			DeletionTimestamp *string
		}
	}
	var nativeNode json.RawMessage
	if err := r.kube.getJSON(ctx, "/api/v1/namespaces/kube-system", &ns); err != nil {
		return "cluster_identity_read", err
	}
	if ns.Metadata.UID != req.KubeSystemUID || ns.Metadata.DeletionTimestamp != nil {
		return "cluster_identity_changed", errClusterConflict
	}
	if err := r.kube.getJSON(ctx, "/api/v1/nodes/"+req.NodeName, &nativeNode); err != nil {
		return "voter_identity_read", err
	}
	if err := req.VerifyNode(nativeNode); err != nil {
		return "voter_identity_changed", err
	}
	return "", nil
}

// Keep only fixed check names and the numeric process status after Kubernetes
// collects a failed Job. Do not persist subprocess text or Pod logs.
func (r *kubernetesClusterStepRunner) memberBootFailure(ctx context.Context, job map[string]any) string {
	for _, raw := range anySlice(nestedMap(job, "status")["conditions"]) {
		condition := mapStringAny(raw)
		if condition["type"] == "Failed" && condition["status"] == "True" && condition["reason"] == "DeadlineExceeded" {
			return "job_deadline_exceeded"
		}
	}
	meta := nestedMap(job, "metadata")
	uid := cleanText(meta["uid"])
	var pods clusterSSHJobPods
	if !clusterUUIDRE.MatchString(uid) || r.kube.getJSON(ctx, "/api/v1/namespaces/"+r.namespace+"/pods?labelSelector="+url.QueryEscape("batch.kubernetes.io/controller-uid="+uid), &pods) != nil || len(pods) != 1 {
		return "job_failed"
	}
	owners := anySlice(nestedMap(pods[0], "metadata")["ownerReferences"])
	statuses := anySlice(nestedMap(pods[0], "status")["containerStatuses"])
	if len(owners) != 1 || mapStringAny(owners[0])["uid"] != uid || len(statuses) != 1 || mapStringAny(statuses[0])["name"] != "action" {
		return "job_failed"
	}
	termination := nestedMap(nestedMap(mapStringAny(statuses[0]), "state"), "terminated")
	exitCode, validExit := clusterSSHStorageInteger(termination["exitCode"])
	if !validExit || exitCode < 1 || exitCode > 255 {
		return "job_failed"
	}
	message := cleanText(termination["message"])
	for _, check := range []struct{ prefix, code string }{
		{"member removal fence", "persistent_removal_fence"}, {"boot activation Job deadline elapsed", "job_deadline_exceeded"},
		{"boot activation Job", "action_job_identity"}, {"action Job is already terminating", "action_job_terminating"},
		{"activation cluster UID", "cluster_uid"}, {"native voter UID", "voter_identity"}, {"expected original loaded active", "systemd_unit_state"},
		{"enable admitted k3s.service", "systemd_enable"}, {"boot activation remains unconfirmed", "systemd_is_enabled"},
		{"boot verification failed", "acknowledgement_identity"},
	} {
		if strings.Contains(message, check.prefix) {
			return fmt.Sprintf("%s_exit_%d", check.code, exitCode)
		}
	}
	return fmt.Sprintf("action_exit_%d", exitCode)
}

func (c *clusterController) readAdmittedBootAuthority(ctx context.Context, tx *sql.Tx, op clusterControllerOperation) (clusterMemberBootPlan, map[string]bool, error) {
	var receipt clusterMemberBootPlan
	var clusterID, payload, encoded string
	var owner string
	// Lock the reserved operation and cluster, and pin the executing controller lease. No
	// Kubernetes or host calls run with this transaction or its connection held.
	err := tx.QueryRowContext(ctx, `SELECT s.cluster_id,o.payload_json,o.payload_json::jsonb#>>'{ssh_preparation_authorization,controller_holder}',
 (SELECT e.details_json FROM engine.cluster_operation_events e
 WHERE e.operation_id=o.id AND e.cluster_id=s.cluster_id AND e.event_type='membership_admitted')
 FROM engine.cluster_state s JOIN engine.cluster_operations o ON s.active_operation_id=o.id
 JOIN engine.cluster_application_leases l ON l.name=$4 AND l.holder=$3 AND l.expires_at>EXTRACT(epoch FROM clock_timestamp())
 WHERE s.id=1 AND s.enabled=1 AND s.active_size=3 AND s.desired_size=3 AND s.hmr_state='inactive'
 AND (SELECT count(*) FROM engine.cluster_nodes WHERE membership_state='Active')=3
 AND o.id=$1 AND o.attempt=$2 AND o.kind='ssh_onboarding' AND o.state='running' AND o.current_step='activate_member_boot'
 AND o.payload_json::jsonb->'require_member_boot'='true'::jsonb
 FOR UPDATE OF s,o FOR SHARE OF l`, op.ID, op.Attempt, c.holder, clusterControllerLeaseName).Scan(&clusterID, &payload, &owner, &encoded)
	if err != nil {
		return receipt, nil, err
	}
	var details struct {
		Members json.RawMessage `json:"admitted_members"`
		Grant   struct {
			Verb, Namespace, Image string
			Hash                   string `json:"admitted_members_sha256"`
		} `json:"member_boot_authorization"`
	}
	if json.Unmarshal([]byte(encoded), &details) != nil || details.Grant.Verb != clusterbootstrap.AdmittedMemberBootVerb ||
		details.Grant.Namespace != "borealis" || !borealisOperatorImmutableImageRefPattern.MatchString(details.Grant.Image) {
		return receipt, nil, errClusterConflict
	}
	receipt.namespace, receipt.image = details.Grant.Namespace, details.Grant.Image
	receipt.clusterSSHAdmittedMembers, err = parseClusterSSHAdmittedMembers(details.Members)
	canonical, marshalErr := json.Marshal(receipt.clusterSSHAdmittedMembers)
	if c.currentMembership() != nil {
		owner = pairExecutionHolder(owner, payload)
		if err = c.currentMembership().checkBootOwner(ctx, tx, op, c.holder); err != nil {
			return receipt, nil, err
		}
	}
	if err != nil || marshalErr != nil || details.Grant.Hash != fmt.Sprintf("%x", sha256.Sum256(canonical)) || receipt.Controller != owner || receipt.ClusterID != clusterID ||
		receipt.OperationID != op.ID || receipt.Attempt != op.Attempt || receipt.PayloadSHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(payload))) ||
		!reflect.DeepEqual(parseClusterJSON(payload), op.Payload) || !receipt.permitsHolder(c.holder) {
		return receipt, nil, errClusterConflict
	}
	done := map[string]bool{}
	for _, member := range receipt.Members {
		var joined, confirmed bool
		if err := tx.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM engine.cluster_nodes n WHERE n.id=$1 AND n.node_name=$2 AND n.membership_state='Active'
 AND ($3='' OR EXISTS(SELECT 1 FROM engine.cluster_onboarding_targets t WHERE t.id=$3 AND t.operation_id=$4 AND t.cluster_id=$5 AND t.operation_attempt=$6 AND t.state='joined' AND t.current_step='complete'))),
 EXISTS(SELECT 1 FROM engine.cluster_operation_events WHERE operation_id=$4 AND cluster_id=$5 AND event_type='member_boot_enabled'
 AND details_json::jsonb->>'node_id'=$1 AND details_json::jsonb->>'node_uid'=$7 AND details_json::jsonb->>'attempt'=($6::bigint)::text)`,
			member.NodeID, member.NodeName, member.TargetID, op.ID, clusterID, op.Attempt, member.NodeUID).Scan(&joined, &confirmed); err != nil || !joined {
			return receipt, nil, errClusterConflict
		}
		done[member.NodeID] = confirmed
	}
	return receipt, done, nil
}

func (c *clusterController) recordMemberBootResult(ctx context.Context, op clusterControllerOperation, expected clusterMemberBootPlan, result clusterMemberBootResult) error {
	if m := c.currentMembership(); m != nil && m.check(ctx) != nil {
		return errExpansionHeld
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, done, err := c.readAdmittedBootAuthority(ctx, tx, op)
	if err != nil || !reflect.DeepEqual(expected, current) {
		return errClusterConflict
	}
	now := c.now().Unix()
	member := result.member
	if member.NodeID == "" {
		for _, m := range current.Members {
			if m.TargetID != "" && !done[m.NodeID] {
				return errClusterConflict
			}
		}
		if _, err = tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET state='succeeded',current_step='complete',finished_at=$2,updated_at=$2,error_text=NULL WHERE id=$1`, op.ID, now); err != nil {
			return err
		}
		var affected sql.Result
		affected, err = tx.ExecContext(ctx, `UPDATE engine.cluster_state SET active_operation_id=NULL,status=CASE WHEN $3::boolean THEN 'Healthy' ELSE status END,config_json=(jsonb_set(COALESCE(NULLIF(config_json,''),'{}')::jsonb-'current_recovery_artifact_admission_id','{current_admission_operation_id}',to_jsonb($2::text))
			|| CASE WHEN config_json::jsonb ? 'recovery_artifact_origin' THEN jsonb_build_object('current_recovery_artifact_admission_id',$2::text) ELSE '{}'::jsonb END)::text,updated_at=$1 WHERE id=1 AND active_operation_id=$2 AND (NOT $3::boolean OR status='Pending Quorum')`, now, op.ID, c.currentMembership() != nil)
		if err != nil {
			return err
		}
		if count, err := affected.RowsAffected(); err != nil || count != 1 {
			return errClusterConflict
		}
		err = insertClusterEvent(ctx, tx, op.ID, "", current.ClusterID, "operation_succeeded", "succeeded", "Admitted membership and K3s boot activation verified on every joining member.", map[string]any{"attempt": op.Attempt, "step": clusterActivateMemberBoot}, now)
	} else if !done[member.NodeID] {
		details := map[string]any{"attempt": op.Attempt, "node_id": member.NodeID, "node_uid": member.NodeUID, "target_id": member.TargetID, "job": result.job, "step": clusterActivateMemberBoot, "observation_elapsed_ms": result.elapsed.Milliseconds()}
		if m := c.currentMembership(); m != nil {
			details["holder"], details["generation"] = m.owner.Holder, m.owner.Generation
		}
		jobIdentity := result.job
		if vipScopeUUID(result.jobUID) {
			details["job_uid"] = result.jobUID
			jobIdentity += " (" + result.jobUID + ")"
		}
		if result.failure == "" {
			if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET error_text=NULL,updated_at=$2 WHERE id=$1`, op.ID, now); err != nil {
				return err
			}
			err = insertClusterEvent(ctx, tx, op.ID, "", current.ClusterID, "member_boot_enabled", "running", "K3s service is enabled for boot on "+member.NodeName+".", details, now)
		} else {
			details["failed_check"], details["effects"] = result.failure, "membership_committed_boot_unconfirmed"
			message := "K3s boot activation unconfirmed on " + member.NodeName + " (" + result.failure + "). Membership is committed. Action Job " + jobIdentity + ". The controller will recheck the same admitted voter."
			r, e := tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET error_text=$2,updated_at=$3 WHERE id=$1 AND COALESCE(error_text,'')<>$2`, op.ID, message, now)
			if e != nil {
				return e
			}
			if n, e := r.RowsAffected(); e != nil {
				return e
			} else if n == 1 {
				err = insertClusterEvent(ctx, tx, op.ID, "", current.ClusterID, "member_boot_unconfirmed", "running", message, details, now)
			}
		}
	}
	if err != nil {
		return err
	}
	if err := c.checkMemberBootLease(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (c *clusterController) checkMemberBootLease(ctx context.Context, tx *sql.Tx) error {
	var valid bool
	if err := tx.QueryRowContext(ctx, `SELECT expires_at>EXTRACT(epoch FROM clock_timestamp()) FROM engine.cluster_application_leases WHERE name=$1 AND holder=$2`, clusterControllerLeaseName, c.holder).Scan(&valid); err != nil || !valid {
		return errors.New("controller lease expired during admitted boot reconciliation")
	}
	return nil
}
