package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"
)

var clusterEtcdMemberNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,127}$`)

type clusterRemovalFence struct {
	JobUID         string `json:"job_uid,omitempty"`
	Retired        bool   `json:"retired,omitempty"`
	OperationID    string `json:"operation_id"`
	NodeID         string `json:"node_id"`
	NodeName       string `json:"node_name"`
	NodeUID        string `json:"node_uid"`
	EtcdMemberName string `json:"etcd_member_name"`
	ActionAttempt  int64  `json:"action_attempt"`
	ActionImage    string `json:"action_image"`
	AcknowledgedAt int64  `json:"acknowledged_at"`
}

func plannedClusterRemoval(operation clusterControllerOperation) bool {
	emergency, _ := operation.Payload["emergency"].(bool)
	return operation.Kind == "node_remove" && !emergency
}

func removalFenceRequired(nodeName string) error {
	return fmt.Errorf("node %s lacks matching durable removal fence acknowledgement; restore the same target and retry, or externally power it off and use emergency removal with TARGET IS POWERED OFF and EMERGENCY REMOVE NODE", nodeName)
}

func removalFenceRecord(operation clusterControllerOperation, node clusterControllerNode) (clusterRemovalFence, bool, error) {
	raw, exists := mapStringAny(operation.Payload["removal_fences"])[node.ID]
	if !exists {
		return clusterRemovalFence{}, false, nil
	}
	var fence clusterRemovalFence
	encoded, err := json.Marshal(raw)
	if err != nil || json.Unmarshal(encoded, &fence) != nil {
		return fence, true, errors.New("invalid durable removal fence record")
	}
	if !plannedClusterRemoval(operation) || !clusterUUIDRE.MatchString(fence.OperationID) ||
		fence.OperationID != operation.ID || fence.NodeID != node.ID || !clusterUUIDRE.MatchString(fence.NodeID) ||
		fence.NodeName != node.Name || !clusterControllerNodeRegex.MatchString(fence.NodeName) ||
		!clusterUUIDRE.MatchString(fence.NodeUID) || !clusterEtcdMemberNameRE.MatchString(fence.EtcdMemberName) ||
		fence.ActionAttempt < 1 || fence.ActionAttempt > operation.Attempt || fence.AcknowledgedAt < 0 ||
		(fence.AcknowledgedAt == 0 && (fence.JobUID != "" || fence.Retired)) ||
		(fence.AcknowledgedAt > 0 && !clusterUUIDRE.MatchString(fence.JobUID)) ||
		fence.ActionImage != clusterOperationActionImage(operation, "") || !borealisOperatorImmutableImageRefPattern.MatchString(fence.ActionImage) {
		return fence, true, errors.New("durable removal fence operation or target identity mismatch")
	}
	return fence, true, nil
}

func setRemovalFenceRecord(operation clusterControllerOperation, fence clusterRemovalFence) {
	records := mapStringAny(operation.Payload["removal_fences"])
	records[fence.NodeID] = fence
	operation.Payload["removal_fences"] = records
}

func validateRemovalNodeIdentity(observed map[string]any, fence clusterRemovalFence) error {
	metadata := nestedMap(observed, "metadata")
	annotations := clusterStringMap(metadata["annotations"])
	member, removed := annotations[clusterK3sEtcdNodeNameAnnotation], annotations[clusterK3sEtcdRemovedNameAnnotation]
	if cleanText(metadata["name"]) != fence.NodeName || cleanText(metadata["uid"]) != fence.NodeUID ||
		(member != "" && member != fence.EtcdMemberName) || (removed != "" && removed != fence.EtcdMemberName) ||
		(member == "" && removed == "") {
		return errors.New("Kubernetes UID or etcd member identity differs from durable removal fence")
	}
	return nil
}

func removalNodeReady(observed map[string]any) bool {
	for _, raw := range anySlice(nestedMap(observed, "status")["conditions"]) {
		condition := mapStringAny(raw)
		if cleanText(condition["type"]) == "Ready" {
			return cleanText(condition["status"]) == "True"
		}
	}
	return false
}

func removalFenceAction(operation clusterControllerOperation, fence clusterRemovalFence) (clusterControllerOperation, clusterControllerStep) {
	operation.Attempt = fence.ActionAttempt
	return operation, clusterControllerStep{Name: "node:" + fence.NodeID + ":prepare_member_removal", NodeID: fence.NodeID}
}

func removalFenceArgs(fence clusterRemovalFence) []string {
	return []string{"--operation-id", fence.OperationID, "--node-id", fence.NodeID, "--node-name", fence.NodeName, "--node-uid", fence.NodeUID, "--etcd-member-name", fence.EtcdMemberName}
}

func (r *kubernetesClusterStepRunner) persistFence(ctx context.Context, operation clusterControllerOperation, fence clusterRemovalFence) error {
	if r.persistRemovalFence == nil {
		return errors.New("durable removal fence store is unavailable")
	}
	if err := r.persistRemovalFence(ctx, operation, fence); err != nil {
		return err
	}
	setRemovalFenceRecord(operation, fence)
	return nil
}

// A completed, identity-checked action can recover an acknowledgement lost before
// its database commit. The durable intent predates the Job and pins its arguments.
func (r *kubernetesClusterStepRunner) completedFenceAction(ctx context.Context, operation clusterControllerOperation, fence clusterRemovalFence) (map[string]any, error) {
	action, step := removalFenceAction(operation, fence)
	jobName := clusterActionJobName(action.ID, fmt.Sprintf("attempt:%d:%s", action.Attempt, step.Name))
	args := append(clusterNodeActionArgs(action, "PrepareMemberRemoval"), removalFenceArgs(fence)...)
	expected := clusterActionJobManifest(jobName, r.namespace, fence.NodeName, fence.ActionImage, args, operation.ID, step.Name)
	var job map[string]any
	if err := r.kube.getJSON(ctx, fmt.Sprintf("/apis/batch/v1/namespaces/%s/jobs/%s", r.namespace, jobName), &job); err != nil {
		if kubernetesAPIErrorHasStatus(err, http.StatusNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if err := validateClusterActionJobIdentity(job, expected); err != nil {
		return nil, fmt.Errorf("removal fence acknowledgement Job mismatch: %w", err)
	}
	if coerceInt64(nestedMap(job, "status")["succeeded"]) != 1 {
		return nil, nil
	}
	meta := nestedMap(job, "metadata")
	if !clusterUUIDRE.MatchString(cleanText(meta["uid"])) || meta["deletionTimestamp"] != nil {
		return nil, errors.New("removal Job UID missing or retiring")
	}
	return meta, nil
}

// NotReady and Node deletion cannot prove local termination. The native
// manager writes a terminal result to the original, identity-checked Job.
func (r *kubernetesClusterStepRunner) awaitLocalRetirement(ctx context.Context, op clusterControllerOperation, fence clusterRemovalFence) error {
	if fence.Retired {
		return nil
	}
	wait, cancel := context.WithTimeout(ctx, 6*time.Minute)
	defer cancel()
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		meta, err := r.completedFenceAction(wait, op, fence)
		if err != nil {
			return err
		}
		if meta == nil || cleanText(meta["uid"]) != fence.JobUID {
			return fmt.Errorf("original fence Job for %s unavailable or replaced; keep the Engine fenced", fence.NodeName)
		}
		proof := clusterStringMap(meta["annotations"])["borealis.io/local-retirement"]
		prefix := fence.NodeUID + "/" + fence.JobUID + "/"
		switch proof {
		case prefix + "complete":
			fence.Retired = true
			return r.persistFence(ctx, op, fence)
		case prefix + "grace-expired":
			if !shutdownConfirmed(op, fence, clusterStringMap(meta["annotations"])) {
				return fmt.Errorf("workload grace expired on %s. Keep this removed Engine fenced. Authorize graceful shutdown at its console, then verify power off independently before continuing removal", fence.NodeName)
			}
			fence.Retired = true
			return r.persistFence(ctx, op, fence)
		case prefix + "workloads-incomplete":
			return fmt.Errorf("workloads on %s could not be safely retired; keep the Engine fenced and inspect node manager logs before retry", fence.NodeName)
		case prefix + "unconfirmed":
			return fmt.Errorf("exit, storage detachment or survivor health unconfirmed for %s; keep the Engine fenced and review Cluster Events and node manager logs", fence.NodeName)
		case "":
		default:
			return fmt.Errorf("invalid local retirement receipt for %s; keep the Engine fenced", fence.NodeName)
		}
		select {
		case <-wait.Done():
			return fmt.Errorf("no workload exit receipt for %s; keep the Engine fenced and verify node manager connectivity: %w", fence.NodeName, wait.Err())
		case <-ticker.C:
		}
	}
}

func (r *kubernetesClusterStepRunner) removalFenceStatus(ctx context.Context, operation clusterControllerOperation, node clusterControllerNode) (clusterRemovalFence, map[string]any, error) {
	fence, exists, err := removalFenceRecord(operation, node)
	if err != nil {
		return fence, nil, err
	}
	if !clusterControllerNodeRegex.MatchString(node.Name) {
		return fence, nil, errors.New("invalid removal target name")
	}
	var observed map[string]any
	if err := r.kube.getJSON(ctx, "/api/v1/nodes/"+node.Name, &observed); err != nil {
		if !kubernetesAPIErrorHasStatus(err, http.StatusNotFound) {
			return fence, nil, err
		}
		if !exists || fence.AcknowledgedAt == 0 {
			return fence, nil, removalFenceRequired(node.Name)
		}
		return fence, nil, nil
	}
	if exists {
		if err := validateRemovalNodeIdentity(observed, fence); err != nil {
			return fence, observed, err
		}
		if fence.AcknowledgedAt == 0 {
			completed, err := r.completedFenceAction(ctx, operation, fence)
			if err != nil {
				return fence, observed, err
			}
			if completed != nil {
				fence.JobUID = cleanText(completed["uid"])
				fence.AcknowledgedAt = time.Now().UTC().Unix()
				if err := r.persistFence(ctx, operation, fence); err != nil {
					return fence, observed, err
				}
			}
		}
	}
	if fence.AcknowledgedAt == 0 && !removalNodeReady(observed) {
		return fence, observed, removalFenceRequired(node.Name)
	}
	return fence, observed, nil
}

func (r *kubernetesClusterStepRunner) prepareRemovalFence(ctx context.Context, operation clusterControllerOperation, node clusterControllerNode) error {
	fence, observed, err := r.removalFenceStatus(ctx, operation, node)
	if err != nil || fence.AcknowledgedAt > 0 {
		return err
	}
	if operation.Payload == nil {
		return errors.New("removal operation payload is unavailable")
	}
	if fence.NodeUID == "" {
		fence = clusterRemovalFence{
			OperationID: operation.ID, NodeID: node.ID, NodeName: node.Name,
			NodeUID:        cleanText(nestedMap(observed, "metadata")["uid"]),
			EtcdMemberName: clusterStringMap(nestedMap(observed, "metadata")["annotations"])[clusterK3sEtcdNodeNameAnnotation],
			ActionImage:    clusterOperationActionImage(operation, r.actionImage),
		}
	}
	fence.ActionAttempt = operation.Attempt
	if err := r.persistFence(ctx, operation, fence); err != nil {
		return err
	}
	action, step := removalFenceAction(operation, fence)
	if err := r.nodeActionJob(ctx, action, step, node, "PrepareMemberRemoval"); err != nil {
		return err
	}
	// Recheck the Node and exact successful Job before committing acknowledgement.
	fence, _, err = r.removalFenceStatus(ctx, operation, node)
	if err != nil {
		return err
	}
	if fence.AcknowledgedAt == 0 {
		return removalFenceRequired(node.Name)
	}
	return nil
}

// Finalization cannot infer whole-pair completion from a retained checkpoint:
// older controllers sorted the pair using changing live role ownership. Require
// existing durable acknowledgements and independent absence proof for each target.
// This check never recovers acknowledgements or dispatches another fence action.
func (r *kubernetesClusterStepRunner) requireRemovalCohortAbsent(ctx context.Context, operation clusterControllerOperation, nodes []clusterControllerNode) error {
	targets, err := clusterRemovalNodes(operation, nodes)
	if err != nil {
		return err
	}
	for _, node := range targets {
		fence, exists, err := removalFenceRecord(operation, node)
		if err != nil {
			return err
		}
		if !exists || fence.AcknowledgedAt == 0 {
			return removalFenceRequired(node.Name)
		}
		if !fence.Retired {
			return fmt.Errorf("local workload retirement unconfirmed for %s; keep the Engine fenced", node.Name)
		}
		var observed map[string]any
		if err := r.kube.getJSON(ctx, "/api/v1/nodes/"+node.Name, &observed); err != nil {
			if kubernetesAPIErrorHasStatus(err, http.StatusNotFound) {
				continue
			}
			return err
		}
		if err := validateRemovalNodeIdentity(observed, fence); err != nil {
			return err
		}
		return fmt.Errorf("removal target %s still exists; complete its recorded removal steps before finalizing the pair", node.Name)
	}
	return nil
}

func (c *clusterController) persistRemovalFence(ctx context.Context, operation clusterControllerOperation, fence clusterRemovalFence) error {
	// Validate/encode the narrow payload before acquiring a database connection.
	candidate := operation
	candidate.Payload = map[string]any{"action_image": fence.ActionImage, "removal_fences": map[string]any{fence.NodeID: fence}}
	node := clusterControllerNode{ID: fence.NodeID, Name: fence.NodeName}
	if _, _, err := removalFenceRecord(candidate, node); err != nil {
		return err
	}
	encoded, err := json.Marshal(fence)
	if err != nil {
		return err
	}
	conn, err := c.store.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := c.requireLeaseOwnership(ctx, tx); err != nil {
		return err
	}
	var payloadJSON string
	err = tx.QueryRowContext(ctx, `
		SELECT o.payload_json FROM engine.cluster_operations o
		JOIN engine.cluster_state s ON s.active_operation_id=o.id
		JOIN engine.cluster_nodes n ON n.id=$4 AND n.node_name=$5 AND n.membership_state='Active'
		WHERE o.id=$1 AND o.kind='node_remove' AND o.state='running' AND o.attempt=$2 AND o.current_step=$3 AND o.target_node_id=$6
		FOR UPDATE OF o
	`, operation.ID, operation.Attempt, operation.CurrentStep, node.ID, node.Name, operation.TargetNodeID).Scan(&payloadJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("removal fence operation is no longer current")
	}
	if err != nil {
		return err
	}
	durable := operation
	durable.Payload = parseClusterJSON(payloadJSON)
	if !plannedClusterRemoval(durable) || clusterOperationActionImage(durable, "") != fence.ActionImage {
		return errors.New("removal fence operation contract changed")
	}
	target := false
	for _, id := range clusterRemovalNodeIDs(durable.TargetNodeID, durable.Payload) {
		target = target || id == node.ID
	}
	if !target {
		return errors.New("removal fence target is outside operation")
	}
	previous, exists, err := removalFenceRecord(durable, node)
	if err != nil {
		return err
	}
	if !exists && (fence.AcknowledgedAt != 0 || fence.ActionAttempt != operation.Attempt) {
		return errors.New("removal fence acknowledgement requires prior durable intent")
	}
	if exists {
		if previous == fence {
			return tx.Commit()
		}
		comparison := fence
		if previous.AcknowledgedAt > 0 {
			comparison.Retired = false
			if previous.Retired || !fence.Retired || comparison != previous || operation.CurrentStep != "node:"+node.ID+":verify_member_removed" {
				return errors.New("only verified local retirement can advance an acknowledged fence")
			}
		} else {
			comparison.JobUID = ""
			comparison.AcknowledgedAt, comparison.ActionAttempt = previous.AcknowledgedAt, previous.ActionAttempt
			if comparison != previous || fence.Retired ||
				(fence.AcknowledgedAt != 0 && fence.ActionAttempt != previous.ActionAttempt) ||
				(fence.AcknowledgedAt == 0 && fence.ActionAttempt != operation.Attempt) {
				return errors.New("removal fence identity or acknowledged action cannot change")
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_operations
		SET payload_json=jsonb_set(payload_json::jsonb, '{removal_fences}',
		COALESCE(payload_json::jsonb->'removal_fences','{}'::jsonb) || jsonb_build_object($2::text,$3::jsonb),true)::text,
		updated_at=$4 WHERE id=$1`, operation.ID, node.ID, string(encoded), c.now().UTC().Unix()); err != nil {
		return err
	}
	event := "member_fence_intent"
	if fence.AcknowledgedAt > 0 {
		event = "member_fence_acknowledged"
	}
	message := "Member removal fence evidence recorded."
	if fence.Retired {
		event = "member_workloads_retired"
		message = "Removed Engine confirmed K3s exit and workload retirement after survivor and storage verification."
		if v := mapStringAny(durable.Payload["verified_shutdown"]); cleanText(v["job_uid"]) == fence.JobUID && coerceInt64(v["attempt"]) == operation.Attempt {
			message = "Administrator verified external power off following the local shutdown request. Original incomplete workload evidence retained."
		}
	}
	if err := insertClusterEvent(ctx, tx, operation.ID, "", "", event, "running", message, map[string]any{"fence": fence}, c.now().UTC().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// The console request is separate from the administrator's observation of
// power state at the hypervisor. A timeout, missing Node or lost SSH session
// is never evidence of power-off. Bind the confirmation to one retry only.
func bindRemovalShutdown(op clusterControllerOperation, reference string) bool {
	if op.Kind != "node_remove" || op.State != "failed" || op.Payload["emergency"] != false || !clusterUUIDRE.MatchString(reference) || op.Attempt < 1 {
		return false
	}
	ids := clusterRemovalNodeIDs(op.TargetNodeID, op.Payload)
	if len(ids) != 2 || ids[0] == ids[1] || !clusterUUIDRE.MatchString(ids[0]) || !clusterUUIDRE.MatchString(ids[1]) {
		return false
	}
	for _, id := range ids {
		if op.CurrentStep != "node:"+id+":verify_member_removed" {
			continue
		}
		raw := mapStringAny(mapStringAny(op.Payload["removal_fences"])[id])
		fence, exists, err := removalFenceRecord(op, clusterControllerNode{ID: id, Name: cleanText(raw["node_name"])})
		if err != nil || !exists || fence.Retired || fence.AcknowledgedAt == 0 {
			return false
		}
		op.Payload["verified_shutdown"] = map[string]any{"reference": reference, "node_id": id, "job_uid": fence.JobUID, "attempt": op.Attempt + 1}
		return true
	}
	return false
}

func shutdownConfirmed(op clusterControllerOperation, fence clusterRemovalFence, annotations map[string]string) bool {
	value := mapStringAny(op.Payload["verified_shutdown"])
	code := cleanText(value["reference"])
	return op.CurrentStep == "node:"+fence.NodeID+":verify_member_removed" && op.Attempt > fence.ActionAttempt &&
		coerceInt64(value["attempt"]) == op.Attempt && cleanText(value["node_id"]) == fence.NodeID && cleanText(value["job_uid"]) == fence.JobUID &&
		clusterUUIDRE.MatchString(code) && annotations["borealis.io/removed-engine-shutdown"] == fence.NodeUID+"/"+fence.JobUID+"/shutdown-requested/"+code
}
