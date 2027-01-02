package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"
)

type admissionJobReadKey struct{}

var errAdmissionConnection = errors.New("admission status connection interrupted before headers")

func interruptedAdmissionConnection(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED)
}

// Only for scoped, read-only admission observations. A lost mutation
// acknowledgement must instead be reconciled against its original receipt.
func admissionStatusFailure(ctx context.Context, err error) (string, bool) {
	var status *kubernetesAPIError
	switch {
	case ctx.Err() != nil:
		return "admission_context_ended", false
	case errors.As(err, &status):
		reason := fmt.Sprintf("http_%d", status.StatusCode)
		switch status.StatusCode {
		case 429, 500, 502, 503, 504:
			return reason, true
		}
		return reason, false
	case errors.Is(err, context.DeadlineExceeded):
		return "read_timeout", true
	case errors.Is(err, errAdmissionConnection):
		return "connection_interrupted", true
	default:
		return "response_unverified", false
	}
}

// Prepared admission never adopts an earlier name-only Job. Exact Job/Pod
// custody and bounded host reconciliation keep cancellation from becoming an
// unobserved native action after original controller authority is lost.
func configureClusterSSHPreparedAdmissionJob(manifest map[string]any) {
	spec := clusterSSHStorageMap(manifest, "spec")
	spec["completions"], spec["parallelism"] = 1, 1
	spec["activeDeadlineSeconds"], spec["ttlSecondsAfterFinished"] = 3660, 86400
	spec["podReplacementPolicy"] = "Failed"
	pod := clusterSSHStorageMap(clusterSSHStorageMap(spec, "template"), "spec")
	pod["activeDeadlineSeconds"], pod["terminationGracePeriodSeconds"] = 3600, 1
	pod["securityContext"] = map[string]any{"seccompProfile": map[string]any{"type": "RuntimeDefault"}}
	container := anySlice(pod["containers"])[0].(map[string]any)
	container["terminationMessagePath"], container["terminationMessagePolicy"] = "/dev/termination-log", "File"
	container["resources"] = map[string]any{"requests": map[string]string{"cpu": "10m", "memory": "32Mi"}, "limits": map[string]string{"cpu": "100m", "memory": "64Mi"}}
}

func (r *kubernetesClusterStepRunner) runClusterSSHPreparedAdmissionJob(ctx context.Context, operation clusterControllerOperation,
	step clusterControllerStep, node clusterControllerNode, manifest map[string]any, request clusterbootstrap.PreparedAdmissionRequest) error {
	bound := clusterSSHPreparedAdmissionRuntimeFrom(ctx)
	if bound == nil || bound.cleanupKube == nil || request.StartBefore <= time.Now().Unix() {
		return errClusterConflict
	}
	configureClusterSSHPreparedAdmissionJob(manifest)
	var evidence *nativeJobObservation
	if m := r.membership; m != nil && !bound.containmentAttempted {
		if r.protected == nil || r.db == nil || r.namespace != "borealis" || m.owner.Holder != r.controllerHolder {
			return errExpansionHeld
		}
		observed, err := m.chargePrepared(ctx, r.db, request, manifest)
		if err != nil || observed.Result != "" {
			return err
		}
		evidence = &observed
	}
	var job map[string]any
	err := r.kube.doJSON(ctx, http.MethodPost, "/apis/batch/v1/namespaces/"+r.namespace+"/jobs", manifest, "application/json", &job, 30*time.Second)
	uid := cleanText(nestedMap(job, "metadata")["uid"])
	if err != nil || !clusterUUIDRE.MatchString(uid) || uid == "00000000-0000-0000-0000-000000000000" || !validClusterSSHSourceJob(job, manifest, uid) {
		// POST failure may be lost acknowledgement. Inspect exact deterministic
		// name only for containment; never adopt it as successful execution.
		path := "/apis/batch/v1/namespaces/" + r.namespace + "/jobs/" + cleanText(nestedMap(manifest, "metadata")["name"])
		job = nil
		if bound.cleanupKube.getJSON(context.WithoutCancel(ctx), path, &job) != nil {
			return errClusterConflict
		}
		uid = cleanText(nestedMap(job, "metadata")["uid"])
		if !clusterUUIDRE.MatchString(uid) || uid == "00000000-0000-0000-0000-000000000000" || !validClusterSSHSourceJob(job, manifest, uid) || evidence != nil && evidence.identify(job, manifest) != nil {
			return errClusterConflict
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
		defer cancel()
		if evidence != nil && (resourceConditionTrue(job, "Complete") || resourceConditionTrue(job, "Failed")) {
			// The lost response did not prove non-execution. Retain any
			// independently verified terminal observation before cleanup.
			if e := evidence.observe(ctx, r.kube, r.db, r.membership.owner, job, manifest); e != nil {
				err = errors.Join(err, e)
			}
		}
		if r.containClusterSSHPreparedAdmissionJob(cleanupCtx, bound.cleanupKube, operation, step, node, manifest, uid, request) != nil {
			return errClusterConflict
		}
		if evidence != nil {
			return errors.Join(errClusterConflict, err)
		}
		return errClusterConflict
	}
	if evidence != nil {
		if err = evidence.identify(job, manifest); err != nil {
			return err
		}
		err = evidence.persist(ctx, r.db, r.membership.owner)
	}
	if err == nil {
		err = r.waitPreparedJobResult(ctx, r.kube, manifest, uid, request, evidence)
	}
	if err == nil {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
	defer cancel()
	if containErr := r.containClusterSSHPreparedAdmissionJob(cleanupCtx, bound.cleanupKube, operation, step, node, manifest, uid, request); containErr != nil {
		return errors.Join(err, containErr)
	}
	return err
}

func (r *kubernetesClusterStepRunner) waitClusterSSHPreparedAdmissionJob(ctx context.Context, kube *kubernetesAPIClient,
	manifest map[string]any, uid string, request clusterbootstrap.PreparedAdmissionRequest) error {
	return r.waitPreparedJobResult(ctx, kube, manifest, uid, request, nil)
}

func (r *kubernetesClusterStepRunner) waitPreparedJobResult(ctx context.Context, kube *kubernetesAPIClient,
	manifest map[string]any, uid string, request clusterbootstrap.PreparedAdmissionRequest, evidence *nativeJobObservation) error {
	name := cleanText(nestedMap(manifest, "metadata")["name"])
	path := "/apis/batch/v1/namespaces/" + r.namespace + "/jobs/" + name
	podsPath := "/api/v1/namespaces/" + r.namespace + "/pods?labelSelector=" + url.QueryEscape("batch.kubernetes.io/controller-uid="+uid)
	interval := r.jobPollInterval
	if interval <= 0 || interval > time.Second {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	started := time.Now()
	exitCode := -1
	retries := 0
	readReason := ""
	reject := func(check string, err error) error {
		if emit, ok := ctx.Value(clusterSSHPreparationObserverKey{}).(func(string)); ok {
			line := fmt.Sprintf("check=%s job_uid=%s elapsed_ms=%d", check, uid, time.Since(started).Milliseconds())
			// Only the validated request supplies identity. Never forward Pod messages.
			if request.Validate() == nil {
				line += fmt.Sprintf(" action=%s target=%s exit_code=%d", request.Action, request.Expected.Target.TargetID, exitCode)
			}
			if readReason != "" {
				line += fmt.Sprintf(" read_reason=%s reobservations=%d", readReason, retries)
			}
			emit(line)
		}
		return err
	}
	// A failed read is not proof that the native action failed. Only the
	// original execution can reobserve. Cleanup has its own deadline and must
	// never borrow this authority. Keep the first Pod UID across all reads.
	bound := clusterSSHPreparedAdmissionRuntimeFrom(ctx)
	jobCtx, podsCtx := ctx, ctx
	canReobserve := bound != nil && bound.check != nil && kube == r.kube && kube != bound.cleanupKube
	if canReobserve {
		jobCtx = context.WithValue(ctx, admissionJobReadKey{}, path)
		podsCtx = context.WithValue(ctx, admissionJobReadKey{}, podsPath)
	}
	reobserve := func(check string, err error) bool {
		var retry bool
		readReason, retry = admissionStatusFailure(ctx, err)
		if !retry {
			return false
		}
		if !canReobserve || retries >= pairRecoveryAttempts {
			return false
		}
		// Source K3s readiness took over three minutes in the observed
		// outage. At normal one-second polling, wait 8/16/32/64/128s.
		// The joined SQL authority guard keeps running throughout.
		delay := (8 * interval) << retries
		log.Printf("SSH admission operation=%s attempt=%d check=%s job_uid=%s reason=%s reobservation=%d delay_ms=%d elapsed_ms=%d", bound.operation.ID, bound.operation.Attempt, check, uid, readReason, retries+1, delay.Milliseconds(), time.Since(started).Milliseconds())
		select {
		case <-ctx.Done():
			readReason = "admission_context_ended"
			return false
		case <-time.After(delay):
		}
		if ctx.Err() != nil || bound.check(ctx) != nil || ctx.Err() != nil {
			readReason = "authority_or_response_custody_unavailable"
			return false
		}
		retries++
		return true
	}
	observedPodUID := ""
	for {
		readReason = ""
		var job map[string]any
		if err := kube.getJSON(jobCtx, path, &job); err != nil {
			if reobserve("admission_job_read", err) {
				continue
			}
			return reject("admission_job_read", errClusterConflict)
		}
		if !validClusterSSHSourceJob(job, manifest, uid) {
			return reject("admission_job_identity", errClusterConflict)
		}
		status := nestedMap(job, "status")
		jobFailed := !sourceCount(status["failed"], 0) || sourceConditionTrue(status, "Failed") || sourceConditionTrue(status, "FailureTarget")
		// A terminal Pod can be observed before or after the Job controller.
		// Never interpret a failed Job alone as a retryable observation.
		if !validSourceConditions(status) || (evidence == nil && jobFailed && (request.Action != "InspectHealth" || !canReobserve ||
			!sourceCount(status["succeeded"], 0) || sourceConditionTrue(status, "Complete") ||
			(!sourceCount(status["failed"], 0) && !sourceCount(status["failed"], 1)))) {
			return reject("admission_job_conditions", errClusterConflict)
		}
		var pods clusterSSHJobPods
		if err := kube.getJSON(podsCtx, podsPath, &pods); err != nil {
			if reobserve("admission_pods_read", err) {
				continue
			}
			return reject("admission_pods_read", errClusterConflict)
		}
		if len(pods) == 1 {
			podUID := cleanText(nestedMap(pods[0], "metadata")["uid"])
			if observedPodUID != "" && podUID != observedPodUID {
				return reject("admission_pod_uid_continuity", errClusterConflict)
			}
			observedPodUID = podUID
			if evidence != nil && (sourceConditionTrue(status, "Complete") || sourceConditionTrue(status, "Failed")) {
				if err := evidence.outcome(job, manifest, pods[0]); err != nil {
					return reject("native_job_outcome", err)
				}
				if err := evidence.persist(ctx, r.db, r.membership.owner); err != nil {
					return reject("native_job_receipt", err)
				}
				return evidence.result()
			}
			complete, err := validClusterSSHPreparedAdmissionPod(pods[0], manifest, uid)
			// In protected mode wait for the Job controller to corroborate
			// an early container termination before recording it.
			if err != nil && !(evidence != nil && err == errAdmissionPodTermination) {
				if err == errAdmissionPodTermination {
					// The contract already proved one action container and its owner.
					container, _ := anySlice(nestedMap(pods[0], "status")["containerStatuses"])[0].(map[string]any)
					terminated := nestedMap(nestedMap(container, "state"), "terminated")
					if n, ok := clusterSSHStorageInteger(terminated["exitCode"]); ok && n <= 255 {
						exitCode = int(n)
					}
					phase := nestedMap(pods[0], "status")["phase"]
					if (phase == "Running" || phase == "Failed") && canReobserve && request.Action == "InspectHealth" && request.Validate() == nil &&
						exitCode == clusterbootstrap.PreparedHealthWindowExit && terminated["reason"] == "Error" && sourceCount(terminated["signal"], 0) &&
						sourceCount(status["succeeded"], 0) && !sourceConditionTrue(status, "Complete") {
						log.Printf("SSH admission operation=%s attempt=%d target=%s generation=%d job_uid=%s check=admission_health_window_closed elapsed_ms=%d", bound.operation.ID, bound.operation.Attempt, request.Expected.Target.TargetID, request.Expected.Target.Generation, uid, time.Since(started).Milliseconds())
						return errAdmissionHealthWindow
					}
					return reject("admission_action_container_termination", err)
				} else {
					return reject("admission_pod_contract", err)
				}
			}
			if !jobFailed && complete && sourceConditionTrue(status, "Complete") && sourceCount(status["succeeded"], 1) && sourceCount(status["active"], 0) {
				return nil
			}
		}
		if jobFailed && evidence == nil {
			return reject("admission_job_conditions", errClusterConflict)
		}
		select {
		case <-ctx.Done():
			return reject("admission_job_wait_context", ctx.Err())
		case <-ticker.C:
		}
	}
}

var errAdmissionHealthWindow = fmt.Errorf("prepared admission health read window closed: %w", errClusterConflict)
var errAdmissionPodTermination = fmt.Errorf("prepared admission action container termination rejected: %w", errClusterConflict)

func validClusterSSHPreparedAdmissionPod(pod, manifest map[string]any, jobUID string) (bool, error) {
	metadata, spec, status := nestedMap(pod, "metadata"), nestedMap(pod, "spec"), nestedMap(pod, "status")
	podUID := cleanText(metadata["uid"])
	namespace := cleanText(nestedMap(manifest, "metadata")["namespace"])
	owners := anySlice(metadata["ownerReferences"])
	if pod["apiVersion"] != "v1" || pod["kind"] != "Pod" || namespace == "" || metadata["namespace"] != namespace || metadata["deletionTimestamp"] != nil ||
		!clusterUUIDRE.MatchString(podUID) || podUID == "00000000-0000-0000-0000-000000000000" || len(owners) != 1 ||
		nestedMap(metadata, "labels")["batch.kubernetes.io/controller-uid"] != jobUID ||
		!validClusterSSHSourcePodSpec(spec, nestedMap(nestedMap(nestedMap(manifest, "spec"), "template"), "spec")) {
		return false, errClusterConflict
	}
	owner, _ := owners[0].(map[string]any)
	if owner["apiVersion"] != "batch/v1" || owner["kind"] != "Job" || owner["name"] != nestedMap(manifest, "metadata")["name"] || owner["uid"] != jobUID || owner["controller"] != true {
		return false, errClusterConflict
	}
	phase := cleanText(status["phase"])
	if phase != "Pending" && phase != "Running" && phase != "Succeeded" && phase != "Failed" {
		return false, errClusterConflict
	}
	statuses := anySlice(status["containerStatuses"])
	if len(statuses) == 0 && phase == "Pending" {
		return false, nil
	}
	if len(statuses) != 1 {
		return false, errClusterConflict
	}
	container, _ := statuses[0].(map[string]any)
	if container["name"] != "action" || !sourceCount(container["restartCount"], 0) || len(nestedMap(container, "lastState")) != 0 || len(nestedMap(container, "state")) != 1 {
		return false, errClusterConflict
	}
	terminated := nestedMap(nestedMap(container, "state"), "terminated")
	if len(terminated) == 0 && phase != "Succeeded" && phase != "Failed" {
		return false, nil
	}
	if !sourceCount(terminated["exitCode"], 0) || terminated["exitCode"] == nil || terminated["reason"] != "Completed" || phase == "Pending" || phase == "Failed" {
		return false, errAdmissionPodTermination
	}
	// Kubelet can report a clean container exit while the Pod is still Running.
	// Keep polling the same Pod and Job for their terminal acknowledgements.
	return phase == "Succeeded", nil
}

func (r *kubernetesClusterStepRunner) containClusterSSHPreparedAdmissionJob(ctx context.Context, kube *kubernetesAPIClient,
	operation clusterControllerOperation, step clusterControllerStep, node clusterControllerNode, manifest map[string]any, uid string,
	request clusterbootstrap.PreparedAdmissionRequest) error {
	name := cleanText(nestedMap(manifest, "metadata")["name"])
	path := "/apis/batch/v1/namespaces/" + r.namespace + "/jobs/" + name
	podsPath := "/api/v1/namespaces/" + r.namespace + "/pods?labelSelector=" + url.QueryEscape("batch.kubernetes.io/controller-uid="+uid)
	deleteOptions := map[string]any{"apiVersion": "v1", "kind": "DeleteOptions", "propagationPolicy": "Foreground", "preconditions": map[string]any{"uid": uid}}
	var deleted map[string]any
	if err := kube.doJSON(ctx, http.MethodDelete, path, deleteOptions, "application/json", &deleted, 10*time.Second); err != nil && !kubernetesAPIErrorHasStatus(err, http.StatusNotFound) {
		return errClusterConflict
	}
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		var job map[string]any
		jobErr := kube.getJSON(ctx, path, &job)
		var pods clusterSSHJobPods
		podsErr := kube.getJSON(ctx, podsPath, &pods)
		if kubernetesAPIErrorHasStatus(jobErr, http.StatusNotFound) && podsErr == nil && len(pods) == 0 {
			break
		}
		if jobErr != nil && !kubernetesAPIErrorHasStatus(jobErr, http.StatusNotFound) || podsErr != nil {
			return errClusterConflict
		}
		select {
		case <-ctx.Done():
			return errClusterConflict
		case <-ticker.C:
		}
	}
	request.Action = "ReconcilePreparedAdmissionStopped"
	request.StartBefore = time.Now().Add(30 * time.Second).Unix()
	encoded, err := clusterbootstrap.EncodePreparedAdmissionRequest(request)
	if err != nil {
		return errClusterConflict
	}
	reconcileName := "borealis-reconcile-" + strings.ReplaceAll(newClusterUUID(), "-", "")
	reconcile := clusterActionJobManifest(reconcileName, r.namespace, node.Name, clusterOperationActionImage(operation, r.actionImage),
		[]string{"client", "--verb", clusterbootstrap.PreparedAdmissionVerb, "--prepared-admission", encoded}, operation.ID, step.Name+":reconcile_stopped")
	configureClusterSSHPreparedAdmissionJob(reconcile)
	var job map[string]any
	if kube.doJSON(ctx, http.MethodPost, "/apis/batch/v1/namespaces/"+r.namespace+"/jobs", reconcile, "application/json", &job, 10*time.Second) != nil {
		return errClusterConflict
	}
	reconcileUID := cleanText(nestedMap(job, "metadata")["uid"])
	if !clusterUUIDRE.MatchString(reconcileUID) || !validClusterSSHSourceJob(job, reconcile, reconcileUID) {
		return errClusterConflict
	}
	if err := r.waitClusterSSHPreparedAdmissionJob(ctx, kube, reconcile, reconcileUID, request); err != nil {
		return fmt.Errorf("prepared admission producer reconciliation failed: %w", err)
	}
	return nil
}

// A paired expansion cannot leave an earlier target active when a later target
// fails. Operation's durable running fence prevents another controller from
// starting admission while this exact-receipt containment finishes without the
// cancelled effects transport.
func (r *kubernetesClusterStepRunner) containClusterSSHPreparedAdmissionTargets(parent context.Context,
	operation clusterControllerOperation, nodes []clusterControllerNode) error {
	bound := clusterSSHPreparedAdmissionRuntimeFrom(parent)
	if bound == nil || bound.cleanupKube == nil || len(nodes) == 0 {
		return errClusterConflict
	}
	// A failed cleanup remains blocked; a second caller cannot replay native
	// drain Jobs or reinterpret uncertain cleanup as fresh authority.
	bound.containmentAttempted = true
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 5*time.Minute)
	defer cancel()
	if r.membership != nil {
		if err := r.membership.holdContainment(ctx, r.db); err != nil {
			return err
		}
	}
	cleanupRunner := *r
	cleanupRunner.kube = bound.cleanupKube
	var result error
	for _, node := range nodes {
		var request clusterbootstrap.PreparedAdmissionRequest
		for _, target := range bound.authority.receipt.Targets {
			if target.TargetID == node.ID && target.Prejoin != nil && target.Prejoin.Receipt.Node.Hostname == node.Name {
				request = clusterbootstrap.PreparedAdmissionRequest{Version: 1, Action: "EnterApplicationDrain",
					StartBefore: time.Now().Add(5 * time.Minute).Unix(), Expected: target.Prejoin.Expected, Receipt: target.Prejoin.Receipt}
			}
		}
		if request.Validate() != nil {
			result = errors.Join(result, errClusterConflict)
			continue
		}
		var object map[string]any
		nodeFenced := false
		path := "/api/v1/nodes/" + node.Name
		if err := bound.cleanupKube.getJSON(ctx, path, &object); err != nil {
			result = errors.Join(result, errClusterConflict)
		} else {
			raw, err := json.Marshal(object)
			parsed, parseErr := clusterbootstrap.ParsePreparedAdmissionNode(raw, request)
			metadata := nestedMap(object, "metadata")
			if err != nil || parseErr != nil || parsed.NodeUID != request.Receipt.Node.NodeUID || cleanText(metadata["resourceVersion"]) == "" {
				result = errors.Join(result, errClusterConflict)
			} else {
				patch := map[string]any{"metadata": map[string]any{"uid": parsed.NodeUID, "resourceVersion": metadata["resourceVersion"], "labels": map[string]string{
					"borealis.io/application-state": "drained", "borealis.io/control-plane-eligible": "false", "borealis.io/edge-eligible": "false",
					"borealis.io/scheduler-eligible": "false", "borealis.io/postgres-primary-eligible": "false",
				}}}
				var output map[string]any
				if err := bound.cleanupKube.doJSON(ctx, http.MethodPatch, path, patch, "application/strategic-merge-patch+json", &output, 10*time.Second); err != nil {
					result = errors.Join(result, errClusterConflict)
				} else {
					nodeFenced = true
				}
			}
		}
		// A same-name replacement is outside this receipt's authority. Only
		// discover its workloads after the exact original Node was fenced.
		if nodeFenced {
			if err := cleanupRunner.stopClusterSSHPreparedWireGuard(ctx, node.Name); err != nil {
				result = errors.Join(result, err)
			}
		}
		encoded, err := clusterbootstrap.EncodePreparedAdmissionRequest(request)
		if err != nil {
			result = errors.Join(result, errClusterConflict)
			continue
		}
		step := clusterControllerStep{Name: "admit:" + node.ID + ":contain_drain", NodeID: node.ID}
		manifest := clusterActionJobManifest(clusterActionJobName(operation.ID, "attempt:"+fmt.Sprint(operation.Attempt)+":"+step.Name), r.namespace,
			node.Name, clusterOperationActionImage(operation, r.actionImage),
			[]string{"client", "--verb", clusterbootstrap.PreparedAdmissionVerb, "--prepared-admission", encoded}, operation.ID, step.Name)
		if err := cleanupRunner.runClusterSSHPreparedAdmissionJob(ctx, operation, step, node, manifest, request); err != nil {
			result = errors.Join(result, err)
		}
	}
	return result
}

func (r *kubernetesClusterStepRunner) stopClusterSSHPreparedWireGuard(ctx context.Context, nodeName string) error {
	if r == nil || r.kube == nil || !clusterControllerNodeRegex.MatchString(nodeName) {
		return errClusterConflict
	}
	selector := "borealis.io/engine-node=" + nodeName + ",borealis.io/node-workload=true,app.kubernetes.io/name=wireguard-tunnel"
	collection := fmt.Sprintf("/apis/apps/v1/namespaces/%s/deployments?labelSelector=%s", r.namespace, url.QueryEscape(selector))
	var deployments map[string]any
	if r.kube.getJSON(ctx, collection, &deployments) != nil || cleanText(nestedMap(deployments, "metadata")["continue"]) != "" {
		return errClusterConflict
	}
	items := anySlice(deployments["items"])
	if len(items) != 1 {
		return errClusterConflict
	}
	deployment, ok := items[0].(map[string]any)
	metadata := nestedMap(deployment, "metadata")
	labels := clusterStringMap(metadata["labels"])
	uid, resourceVersion := cleanText(metadata["uid"]), cleanText(metadata["resourceVersion"])
	name := "wireguard-tunnel-" + nodeName
	if !ok || deployment["apiVersion"] != "apps/v1" || deployment["kind"] != "Deployment" || cleanText(metadata["name"]) != name ||
		cleanText(metadata["namespace"]) != r.namespace || metadata["deletionTimestamp"] != nil || !clusterUUIDRE.MatchString(uid) ||
		uid == "00000000-0000-0000-0000-000000000000" || resourceVersion == "" || labels["app.kubernetes.io/name"] != "wireguard-tunnel" ||
		labels["borealis.io/engine-node"] != nodeName || labels["borealis.io/node-workload"] != "true" {
		return errClusterConflict
	}
	patch := map[string]any{"metadata": map[string]any{"uid": uid, "resourceVersion": resourceVersion}, "spec": map[string]any{"replicas": int64(0)}}
	var output map[string]any
	path := fmt.Sprintf("/apis/apps/v1/namespaces/%s/deployments/%s", r.namespace, name)
	if r.kube.doJSON(ctx, http.MethodPatch, path, patch, "application/merge-patch+json", &output, 10*time.Second) != nil {
		return errClusterConflict
	}
	return nil
}
