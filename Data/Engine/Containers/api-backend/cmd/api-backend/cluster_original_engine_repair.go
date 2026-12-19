package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

const originalRepairStep = clusterbootstrap.OriginalEngineRepairStep
const originalDrainPersisted = "original_host_drain_confirmed"
const originalRepairNeedsOperator = "original_repair_requires_attention"
const originalRepairReadbackRequired = "original_repair_readback_required"

type originalHostRepair struct {
	ConfirmedHostAttempts int    `json:"confirmed_host_attempts,omitempty"`
	RetryAfter            int64  `json:"retry_after,omitempty"`
	LastCheck             string `json:"last_host_check,omitempty"`
	PreflightFailures     int    `json:"preflight_failures,omitempty"`
	ReadbackFailures      int    `json:"readback_failures,omitempty"`
	Unapplied             int    `json:"confirmed_unapplied,omitempty"`
	Outcome               string `json:"startup_outcome,omitempty"`

	Request clusterbootstrap.OriginalEngineRepair `json:"request"`
	Image   string                                `json:"image"`
	JobUID  string                                `json:"job_uid,omitempty"`
	Grant   string                                `json:"grant,omitempty"`
	Issued  int64                                 `json:"issued_count"`
}

func (h originalHostRepair) valid(r clusterAutomaticRecoveryRecord) bool {
	req := h.Request
	_, err := clusterbootstrap.ParseOriginalEngineRepair(req.Args()[4])
	return err == nil && borealisOperatorImmutableImageRefPattern.MatchString(h.Image) && req.Operation == r.OperationID &&
		req.Admission == r.AdmissionID && req.Cluster == r.ClusterID && req.Node == r.NodeName && req.NodeUID == r.NodeUID && req.NodeID == r.NodeID && req.KubeSystemUID == r.KubeSystemUID &&
		req.Job == clusterActionJobName(req.Operation, fmt.Sprintf("%s:%d", originalRepairStep, req.Attempt)) &&
		h.ConfirmedHostAttempts >= 0 && int64(h.ConfirmedHostAttempts) <= h.Issued && h.Issued >= 0 && h.Issued <= req.Attempt && (h.JobUID == "" || vipScopeUUID(h.JobUID)) && (h.Grant == "" || (h.Issued > 0 && req.ValidChallenge(h.Grant, h.JobUID)))
}

func repairOperationPath(operation string) string {
	return "/apis/engine.borealis.io/v1alpha1/namespaces/borealis/borealisclusteroperations/" + operation
}

func readRepairOperation(ctx context.Context, k *kubernetesAPIClient, s automaticMaintenanceState) (clusterSSHStorageIdentity, map[string]any, error) {
	var cr clusterNativeObservationObject
	if err := k.clusterSSHPrivateJSON(ctx, http.MethodGet, repairOperationPath(s.record.OperationID), nil, &cr); err != nil {
		return clusterSSHStorageIdentity{}, nil, err
	}
	meta, ok := clusterSSHStorageMetadata(cr, "engine.borealis.io/v1alpha1", "BorealisClusterOperation", "borealis")
	spec := clusterSSHStorageMap(cr, "spec")
	if !ok || meta.Name != s.record.OperationID || spec["operationID"] != meta.Name || spec["kind"] != "node_maintenance" || spec["targetNodeID"] != s.record.NodeID || spec["step"] != s.step {
		return meta, nil, originalRepairCheck("waiting for original repair operation projection")
	}
	return meta, clusterSSHStorageMap(clusterSSHStorageMap(cr, "metadata"), "annotations"), nil
}

// The SQL reservation outlives the current controller. Job identity and the
// one host nonce it can answer are committed before publishing the grant.
func (c *clusterController) saveOriginalRepair(ctx context.Context, s automaticMaintenanceState, h originalHostRepair, step, event, message string) error {
	if !h.valid(s.record) {
		return errClusterConflict
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockClusterAutomaticRecovery(ctx, tx, s.record.OperationID); err != nil {
		return err
	}
	live, err := readAutomaticMaintenance(ctx, tx, c.holder, s.record.OperationID)
	if err != nil || !reflect.DeepEqual(live, s) {
		return errClusterConflict
	}
	var active any = s.record.OperationID
	state := "running"
	if step != originalRepairStep || (h.Grant == "" && !h.Request.VerifyOnly) {
		active = nil
		state = "waiting"
	}
	raw, err := json.Marshal(h)
	if err != nil {
		return err
	}
	var now int64
	if err = tx.QueryRowContext(ctx, `UPDATE engine.cluster_operations SET current_step=$2,state=$3,error_text=NULL,
        payload_json=jsonb_set(payload_json::jsonb,'{original_host_repair}',$4::jsonb)::text,updated_at=floor(extract(epoch FROM clock_timestamp()))::bigint
        WHERE id=$1 RETURNING updated_at`, s.record.OperationID, step, state, string(raw)).Scan(&now); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE engine.cluster_state SET active_operation_id=$1,updated_at=$2 WHERE id=1`, active, now); err != nil {
		return err
	}
	if err = insertClusterEvent(ctx, tx, s.record.OperationID, "", s.record.ClusterID, event, state, message, map[string]any{
		"node_id": s.record.NodeID, "node_uid": s.record.NodeUID, "controller": c.holder, "job_generation": h.Request.Attempt, "confirmed_host_attempts": h.ConfirmedHostAttempts, "last_host_check": h.LastCheck, "retry_after": h.RetryAfter, "preflight_failures": h.PreflightFailures, "readback_failures": h.ReadbackFailures, "confirmed_unapplied": h.Unapplied,
		"terminal_execution_fenced": step == originalDrainPersisted || step == originalRepairNeedsOperator || step == originalRepairReadbackRequired, "host_grants_reserved": h.Issued, "startup_outcome": h.Outcome, "terminal_effect_known": step == originalDrainPersisted || step == originalRepairNeedsOperator || (step == automaticAwaitOriginal && (h.Grant == "" || h.Outcome == "joined_needs_drain")), "job": h.Request.Job, "job_uid": h.JobUID, "host_action_dispatched": h.Grant != "" || h.Request.VerifyOnly}, now); err != nil {
		return err
	}
	if err = checkClusterAutomaticRecoveryLease(ctx, tx, c.holder); err != nil {
		return err
	}
	return tx.Commit()
}

func (c *clusterController) startOriginalRepair(ctx context.Context, r *kubernetesClusterStepRunner, k *kubernetesAPIClient, s automaticMaintenanceState, machine string) error {
	if s.host.RetryAfter > 0 {
		var ready bool
		if err := c.store.db.QueryRowContext(ctx, `SELECT floor(extract(epoch FROM clock_timestamp()))::bigint >= $1`, s.host.RetryAfter).Scan(&ready); err != nil {
			return err
		}
		if !ready {
			return nil
		}
	}
	if r.namespace != "borealis" || !borealisOperatorImmutableImageRefPattern.MatchString(r.actionImage) {
		return originalRepairCheck("original Engine repair requires the installed immutable action image")
	}
	cr, _, err := readRepairOperation(ctx, k, s)
	if err != nil {
		return err
	}
	req := clusterbootstrap.OriginalEngineRepair{Cluster: s.record.ClusterID, Admission: s.record.AdmissionID, Operation: s.record.OperationID,
		ResourceUID: cr.UID, Attempt: s.host.Request.Attempt + 1, NodeID: s.record.NodeID, NodeUID: s.record.NodeUID, Node: s.record.NodeName, KubeSystemUID: s.record.KubeSystemUID}
	req.MachineDigest = req.MachineBinding(machine)
	req.Job = clusterActionJobName(req.Operation, fmt.Sprintf("%s:%d", originalRepairStep, req.Attempt))
	h := s.host
	h.Request, h.Image, h.JobUID, h.Grant, h.Outcome = req, r.actionImage, "", "", ""
	h.RetryAfter = 0
	return c.saveOriginalRepair(ctx, s, h, originalRepairStep, originalRepairStep, "The elected controller reserved repair of the original Ubuntu Engine.")
}

func (c *clusterController) runOriginalRepair(ctx context.Context, k *kubernetesAPIClient, bodies *clusterSSHMembershipHTTP, s automaticMaintenanceState) error {
	h := s.host
	req := h.Request
	cr, annotations, err := readRepairOperation(ctx, k, s)
	if err != nil || cr.UID != req.ResourceUID || !bodies.clean() {
		return originalRepairCheck("original operation resource is unavailable or changed")
	}
	collection := "/apis/batch/v1/namespaces/borealis/jobs"
	manifest := clusterActionJobManifest(req.Job, "borealis", req.Node, h.Image, req.Args(), req.Operation, originalRepairStep)
	configureClusterSSHPreparedAdmissionJob(manifest)
	spec := clusterSSHStorageMap(manifest, "spec")
	clusterSSHStorageMap(clusterSSHStorageMap(spec, "template"), "spec")["activeDeadlineSeconds"] = 120
	spec["activeDeadlineSeconds"] = 120
	// Bound Job history. An expired observed Job takes the same read-only
	// path as a lost acknowledgement after a grant.
	spec["ttlSecondsAfterFinished"] = 86400
	var job clusterNativeObservationObject
	var status int
	err = k.clusterSSHPrivateJSONStatus(ctx, http.MethodGet, collection+"/"+req.Job, nil, &job, &status)
	missing := status == http.StatusNotFound && h.JobUID == ""
	if status == http.StatusNotFound && h.JobUID != "" {
		// A plain HTTP 404 cannot retire an observed Job. Verify the exact
		// API Status before treating its disappearance as uncertain execution.
		var absent automaticMissingJob
		if err = k.clusterSSHPrivateJSON(ctx, http.MethodGet, collection+"/"+req.Job, nil, &absent); err != nil || !absent.missing || !bodies.clean() {
			return originalRepairCheck("original repair Job absence is unconfirmed")
		}
		return c.settleFailedOriginalJob(ctx, s, h)
	}
	if !missing {
		if err != nil || !bodies.clean() {
			return originalRepairCheck("cannot confirm original repair Job")
		}
		uid, ok := clusterSSHStorageMetadata(job, "batch/v1", "Job", "borealis")
		if !ok || uid.Name != req.Job || (h.JobUID != "" && h.JobUID != uid.UID) || !validClusterSSHSourceJob(job, manifest, uid.UID) {
			return originalRepairCheck("original repair Job identity changed")
		}
		if h.JobUID == "" {
			h.JobUID = uid.UID
			return c.saveOriginalRepair(ctx, s, h, originalRepairStep, "original_repair_job_observed", "The controller verified the original repair Job identity.")
		}
		st := nestedMap(job, "status")
		complete := resourceConditionTrue(job, "Complete") && sourceCount(st["succeeded"], 1) && sourceCount(st["failed"], 0) && sourceCount(st["active"], 0)
		if resourceConditionTrue(job, "Failed") && sourceCount(st["active"], 0) {
			return c.settleFailedOriginalJob(ctx, s, h)
		}
		if resourceConditionTrue(job, "FailureTarget") || resourceConditionTrue(job, "SuccessCriteriaMet") && !complete || !sourceCount(st["failed"], 0) {
			return originalRepairCheck("waiting for terminating original repair Job")
		}
		if complete || sourceCount(st["active"], 1) {
			var pods clusterSSHJobPods
			path := "/api/v1/namespaces/borealis/pods?labelSelector=" + url.QueryEscape("batch.kubernetes.io/controller-uid="+h.JobUID)
			if err = k.clusterSSHPrivateJSON(ctx, http.MethodGet, path, nil, &pods); err != nil || len(pods) != 1 || !bodies.clean() {
				return originalRepairCheck("original repair Job requires its single owned Pod")
			}
			done, err := validClusterSSHPreparedAdmissionPod(pods[0], manifest, h.JobUID)
			if err != nil || done != complete {
				return originalRepairCheck("waiting for original repair Pod state and Job receipt to agree")
			}
			if complete {
				var receipt clusterbootstrap.OriginalRepairResult
				container := anySlice(nestedMap(pods[0], "status")["containerStatuses"])[0].(map[string]any)
				msg := clusterSSHStorageText(nestedMap(nestedMap(container, "state"), "terminated"), "message")
				if len(msg) > 4096 || json.Unmarshal([]byte(msg), &receipt) != nil || !receipt.Valid(req) || receipt.JobUID != h.JobUID || (!req.VerifyOnly && h.Grant == "") {
					return c.settleFailedOriginalJob(ctx, s, h)
				}
				if !req.VerifyOnly {
					h.ConfirmedHostAttempts++
					h.LastCheck = receipt.Check
				}
				h.Outcome = receipt.Startup
				if receipt.Startup == "startup_attempt_unconfirmed" {
					return c.settleFailedOriginalJob(ctx, s, h)
				}

				h.ReadbackFailures = 0
				if receipt.Startup == "joined_needs_drain" {
					h.Unapplied++
					if h.ConfirmedHostAttempts >= 3 {
						return c.saveOriginalRepair(ctx, s, h, originalRepairNeedsOperator, originalRepairNeedsOperator, "Three repair attempts ended without the required startup drain. Inspect the original Engine or use fenced replacement.")
					}
					if h.Unapplied >= 3 {
						if err = c.store.db.QueryRowContext(ctx, `SELECT floor(extract(epoch FROM clock_timestamp()))::bigint+300`).Scan(&h.RetryAfter); err != nil {
							return err
						}
					}
					return c.saveOriginalRepair(ctx, s, h, automaticAwaitOriginal, automaticAwaitOriginal, "The host readback found that startup still needs repair. A fresh readiness check can retry.")
				}
				return c.saveOriginalRepair(ctx, s, h, originalDrainPersisted, originalDrainPersisted, "The original host confirmed its startup configuration and native drain. Workloads and roles remain fenced.")
			}
		}
		if req.VerifyOnly {
			return nil
		}
		started, err := time.Parse(time.RFC3339Nano, cleanText(st["startTime"]))
		if err != nil || !time.Now().Before(started.Add(120*time.Second)) {
			return originalRepairCheck("original repair Job lacks a live execution window")
		}
		if !sourceCount(st["active"], 1) {
			return nil
		}
	}
	machine, err := originalRecoveryMachine(ctx, c.store.db, s.record)
	if err != nil || req.MachineBinding(machine) != req.MachineDigest {
		return originalRepairCheck("admitted machine changed before original Engine repair")
	}
	ready, err := observeReturningEngine(ctx, k, s, machine)
	if err != nil || !ready || !bodies.clean() {
		return originalRepairCheck("original Engine and surviving pair are not ready for repair")
	}
	// No SQL connection is held across Kubernetes network operations.
	current := func() error {
		live, err := readAutomaticMaintenance(ctx, c.store.db, c.holder, req.Operation)
		if err != nil || !reflect.DeepEqual(live, s) || ctx.Err() != nil || !bodies.clean() {
			return errClusterConflict
		}
		return nil
	}
	if missing {
		if err = current(); err != nil {
			return err
		}
		if err = k.clusterSSHPrivateJSONStatus(ctx, http.MethodPost, collection, manifest, &job, &status); err != nil && status != http.StatusConflict {
			return originalRepairCheck("original repair Job submission unconfirmed")
		}
		return nil
	}
	var node clusterNativeObservationObject
	if err = k.getClusterAutomaticRecoveryJSON(ctx, "/api/v1/nodes/"+req.Node, &node); err != nil {
		return err
	}
	meta, ok := clusterSSHStorageMetadata(node, "v1", "Node", "")
	nm := clusterSSHStorageMap(node, "metadata")
	challenge := clusterSSHStorageText(clusterSSHStorageMap(nm, "annotations"), clusterbootstrap.RepairChallengeAnnotation)
	if !ok || meta.UID != req.NodeUID || meta.Name != req.Node || !automaticNodeWithdrawn(nm, req.Operation) || !req.ValidChallenge(challenge, h.JobUID) {
		return originalRepairCheck("waiting for this original host and Job to challenge the controller")
	}
	if h.Grant == "" {
		h.Grant = challenge
		h.Issued++
		h.PreflightFailures = 0
		if err = c.saveOriginalRepair(ctx, s, h, originalRepairStep, "original_host_grant_reserved", "The current repair attempt is bound to the original host's fresh challenge."); err != nil {
			return err
		}
		updated, err := readAutomaticMaintenance(ctx, c.store.db, c.holder, req.Operation)
		if err != nil || updated.step != originalRepairStep || updated.host != h {
			return errClusterConflict
		}
		s = updated
	}
	if h.Grant != challenge {
		return originalRepairCheck("repair challenge changed after grant reservation; awaiting original Job settlement")
	}
	if annotations[clusterbootstrap.RepairGrantAnnotation] == challenge {
		return nil
	}
	if err = current(); err != nil {
		return err
	}
	var remaining int64
	err = c.store.db.QueryRowContext(ctx, `SELECT expires_at-floor(extract(epoch FROM clock_timestamp()))::bigint FROM engine.cluster_application_leases WHERE name=$1 AND holder=$2`, clusterControllerLeaseName, c.holder).Scan(&remaining)
	if err != nil || remaining < 12 {
		return originalRepairCheck("controller lease renewal required before host grant")
	}
	patch := map[string]any{"metadata": map[string]any{"uid": cr.UID, "resourceVersion": cr.Revision, "annotations": map[string]string{clusterbootstrap.RepairGrantAnnotation: challenge}}}
	var result clusterNativeObservationObject
	if err = k.clusterSSHPrivateJSON(ctx, http.MethodPatch, repairOperationPath(req.Operation), patch, &result); err != nil || !bodies.clean() {
		return originalRepairCheck("original host repair grant publication unconfirmed")
	}
	return nil
}

// When a mutation may have run, the next pinned Job can only observe the
// startup file. It acquires the host lifecycle mutex and cannot write labels.
func (c *clusterController) settleFailedOriginalJob(ctx context.Context, s automaticMaintenanceState, h originalHostRepair) error {
	if h.Request.VerifyOnly || h.Grant != "" {
		if h.Request.VerifyOnly {
			h.ReadbackFailures++
		}
		if h.ReadbackFailures >= 3 {
			return c.saveOriginalRepair(ctx, s, h, originalRepairReadbackRequired, originalRepairReadbackRequired, "Three inspections could not establish the original host's startup state. Keep it fenced and inspect the Engine.")
		}
		h.Request.VerifyOnly = true
		h.Request.Attempt++
		h.Request.Job = clusterActionJobName(h.Request.Operation, fmt.Sprintf("%s:%d", originalRepairStep, h.Request.Attempt))
		h.JobUID, h.Grant = "", ""
		return c.saveOriginalRepair(ctx, s, h, originalRepairStep, "original_host_readback_reserved", "The previous startup result is uncertain. The next Job can only read the original host configuration.")
	}
	h.PreflightFailures++
	if h.PreflightFailures >= 3 {
		return c.saveOriginalRepair(ctx, s, h, originalRepairNeedsOperator, originalRepairNeedsOperator, "Three Jobs failed to start host repair. Check the original host's node manager and action image. No configuration grant remains active.")
	}
	return c.saveOriginalRepair(ctx, s, h, automaticAwaitOriginal, automaticAwaitOriginal, "The Job ended before a host grant was reserved. The next repair requires a fresh readiness check.")
}

type automaticMissingJob struct {
	clusterNativeObservationObject
	missing bool
}

// These fixed, public check descriptions can be stored without native response bodies.
type originalRepairCheck string

func (check originalRepairCheck) Error() string { return string(check) }
