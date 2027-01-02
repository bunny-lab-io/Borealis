package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// This capability belongs behind the existing controller boundary. API
// workers must not acquire a Kubernetes token to call it. The future guarded
// broker supplies current Aegis/worker authority; no preparation phase is
// activated by constructing this reader.
func (r *kubernetesClusterStepRunner) newSSHSourceNetworkRead(authority clusterSSHPreparationAuthorityRead) clusterSSHSourceNetworkRead {
	read := r.newSSHSourceObservationRead(authority, false)
	return func(ctx context.Context, member clusterSSHSourceMember) (clusterbootstrap.SourceNetwork, error) {
		value, err := read(ctx, member)
		return value.Network, err
	}
}

var errSSHSourceJobDeadline = errors.New("source observation Job exceeded its active deadline")

// Only a known, read-only observation Job may be replaced. A lost creation
// acknowledgement, changed Pod, rejected receipt or expired authority stops here.
func reobserveExpiredSourceJob(read clusterSSHSourceNetworkRead) clusterSSHSourceNetworkRead {
	return func(ctx context.Context, member clusterSSHSourceMember) (clusterbootstrap.SourceNetwork, error) {
		network, err := read(ctx, member)
		if err != errSSHSourceJobDeadline {
			return network, err
		}
		select {
		case <-ctx.Done():
			return clusterbootstrap.SourceNetwork{}, ctx.Err()
		case <-time.After(time.Second):
		}
		return read(ctx, member)
	}
}

type clusterSSHSourceVIPObservation struct {
	value   clusterbootstrap.SourceVIPNetwork
	started time.Time
}
type clusterSSHSourceVIPRead func(context.Context, clusterSSHSourceMember) (clusterSSHSourceVIPObservation, error)

func (r *kubernetesClusterStepRunner) newSSHSourceVIPRead(authority clusterSSHPreparationAuthorityRead) clusterSSHSourceVIPRead {
	read := r.newSSHSourceObservationRead(authority, true)
	return func(ctx context.Context, member clusterSSHSourceMember) (clusterSSHSourceVIPObservation, error) {
		started := time.Now()
		value, err := read(ctx, member)
		if err != nil || ctx.Err() != nil {
			return clusterSSHSourceVIPObservation{}, clusterbootstrap.ErrPreparationConfig
		}
		return clusterSSHSourceVIPObservation{value, started}, nil
	}
}

func (r *kubernetesClusterStepRunner) newSSHSourceObservationRead(authority clusterSSHPreparationAuthorityRead, inspectVIP bool) func(context.Context, clusterSSHSourceMember) (clusterbootstrap.SourceVIPNetwork, error) {
	return func(parent context.Context, member clusterSSHSourceMember) (clusterbootstrap.SourceVIPNetwork, error) {
		fail := func() (clusterbootstrap.SourceVIPNetwork, error) {
			return clusterbootstrap.SourceVIPNetwork{}, clusterbootstrap.ErrPreparationConfig
		}
		if r == nil || r.kube == nil || r.namespace != "borealis" || r.controllerHolder == "" || authority == nil ||
			!borealisOperatorImmutableImageRefPattern.MatchString(r.actionImage) {
			return fail()
		}
		ctx, cancel := context.WithTimeout(parent, 30*time.Second)
		defer cancel()
		before, err := authority(ctx)
		if err != nil || before.Baseline.Validate() != nil || !validClusterSSHObservationLease(before.Lease) ||
			before.Lease.ControllerHolder != r.controllerHolder || validateClusterSSHInspectionCohort(before.Cohort, before.Source) != nil {
			return fail()
		}
		found := false
		for _, source := range before.Source.Members {
			if source == member {
				found = true
			}
		}
		if !found {
			return fail()
		}
		address := ""
		if inspectVIP {
			address = before.Source.ControlPlaneVIP
			if !clusterbootstrap.ValidVIPRequest(address) || address != before.Source.EdgeVIP {
				return fail()
			}
		}
		// Own canonical bytes: authority readers may reuse nested allocations.
		original := before
		original.Cohort.ObservedAt = 0
		frozen, err := json.Marshal(original)
		if err != nil {
			return fail()
		}
		check := func() bool {
			after, err := authority(ctx)
			if err != nil || ctx.Err() != nil || validateClusterSSHInspectionCohort(after.Cohort, after.Source) != nil {
				return false
			}
			after.Cohort.ObservedAt = 0
			wire, err := json.Marshal(after)
			return err == nil && bytes.Equal(wire, frozen)
		}
		return r.readSSHSourceObservation(ctx, member, before.Lease.OperationID, before.K3sVersion, address, inspectVIP, check)
	}
}

// Fixed fresh Job transport shared by separately checked claimed and waiting
// proposal callers. Each caller supplies its exact phase check; this helper
// never manufactures a target holder/generation or adopts an earlier Job.
func (r *kubernetesClusterStepRunner) readSSHSourceObservation(ctx context.Context, member clusterSSHSourceMember, operationID, version, address string, inspectVIP bool, check func() bool) (clusterbootstrap.SourceVIPNetwork, error) {
	host := clusterSSHObservationHost{member.NodeUID, member.Name, member.Address, member.MachineID, member.BootID}
	receipt, err := r.readSSHHostObservation(ctx, host, operationID, version, address, inspectVIP, check)
	return receipt.Observation, err
}

// Immutable transport input only. Caller retains its own source or settled
// cohort authority; a prepared host never receives a fabricated source NodeID.
type clusterSSHObservationHost struct {
	NodeUID, Hostname, Address, MachineID, BootID string
}

type clusterSSHHostObservationReceipt struct {
	Observation           clusterbootstrap.SourceVIPNetwork
	Nonce, JobUID, PodUID string
}

func (r *kubernetesClusterStepRunner) readSSHHostObservation(ctx context.Context, host clusterSSHObservationHost, operationID, version, address string, inspectVIP bool, check func() bool) (clusterSSHHostObservationReceipt, error) {
	started := time.Now()
	recordRejection := func(phase string) {
		// These labels are fixed. Never include the manager response, Kubernetes body or credentials.
		if r != nil && r.sourceObservationRejected != nil {
			r.sourceObservationRejected(phase)
		}
		elapsed := time.Since(started).Round(time.Millisecond)
		log.Printf("SSH source observation rejected at %s after %s (context: %v) operation=%s", phase, elapsed, ctx.Err(), operationID)
		if emit, ok := ctx.Value(clusterSSHPreparationObserverKey{}).(func(string)); ok {
			emit(fmt.Sprintf("Source observation status=failed check=%s expected=verified_source_job observed=rejected context=%v elapsed_ms=%d", phase, ctx.Err(), elapsed.Milliseconds()))
		}
	}
	fail := func(phase string) (clusterSSHHostObservationReceipt, error) {
		recordRejection(phase)
		return clusterSSHHostObservationReceipt{}, clusterbootstrap.ErrPreparationConfig
	}
	if r == nil || r.kube == nil || r.namespace != "borealis" || r.controllerHolder == "" || !clusterUUIDRE.MatchString(operationID) || !borealisOperatorImmutableImageRefPattern.MatchString(r.actionImage) || check == nil || ctx.Err() != nil {
		return fail("inputs")
	}
	nonce := newClusterUUID()
	name := "borealis-source-" + strings.ReplaceAll(nonce, "-", "")
	manifest := clusterSSHSourceJobManifest(name, nonce, r.actionImage, host.Hostname, operationID)
	if inspectVIP {
		c := anySlice(nestedMap(nestedMap(nestedMap(manifest, "spec"), "template"), "spec")["containers"])[0].(map[string]any)
		c["command"] = []string{"/usr/local/bin/borealis-node-manager", "source-vip-client"}
		c["args"] = []string{nonce, address}
	}
	var job map[string]any
	// One POST only. Conflict or an uncertain POST receipt fails this read;
	// neither a name lookup nor old successful Job can substitute for it.
	if !check() {
		return fail("authority before Job creation")
	}
	if r.kube.doClusterSSHSourceJSON(ctx, http.MethodPost, "/apis/batch/v1/namespaces/borealis/jobs", manifest, &job) != nil {
		return fail("Job creation")
	}
	uid, _ := nestedMap(job, "metadata")["uid"].(string)
	if !clusterbootstrap.ValidSourceReceiptIdentity(nonce, uid, uid) || !validClusterSSHSourceJob(job, manifest, uid) {
		return fail("created Job identity")
	}
	path := "/apis/batch/v1/namespaces/borealis/jobs/" + name
	podsPath := "/api/v1/namespaces/borealis/pods?labelSelector=" + url.QueryEscape("batch.kubernetes.io/controller-uid="+uid)
	interval := r.jobPollInterval
	if interval <= 0 || interval > time.Second {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	// A newly created Job can finish between the initial GET and the first
	// one-second tick. One early observation leaves later ticks on schedule.
	var earlyPoll <-chan time.Time
	if interval == time.Second {
		timer := time.NewTimer(250 * time.Millisecond)
		defer timer.Stop()
		earlyPoll = timer.C
	}

	nextCheck := time.Now().Add(5 * time.Second)
	observedPodUID := ""
	for {
		if !time.Now().Before(nextCheck) {
			if !check() {
				return fail("authority during Job execution")
			}
			nextCheck = time.Now().Add(5 * time.Second)
		}
		// JSON decoding into a reused map retains omitted keys. Each read
		// must stand alone, including metadata and completion state.
		job = nil
		if r.kube.doClusterSSHSourceJSON(ctx, http.MethodGet, path, nil, &job) != nil {
			return fail("Job status read")
		}
		if !validClusterSSHSourceJob(job, manifest, uid) {
			return fail("observed Job identity")
		}
		status := nestedMap(job, "status")
		if !validSourceConditions(status) {
			return fail("Job failure or invalid conditions")
		}
		if sourceJobDeadlineExceeded(status) {
			recordRejection("Job active deadline exceeded")
			return clusterSSHHostObservationReceipt{}, errSSHSourceJobDeadline
		}
		if !sourceCount(status["failed"], 0) || sourceConditionTrue(status, "Failed") || sourceConditionTrue(status, "FailureTarget") {
			return fail("Job failure or invalid conditions")
		}
		var pods clusterSSHJobPods
		if r.kube.doClusterSSHSourceJSON(ctx, http.MethodGet, podsPath, nil, &pods) != nil {
			return fail("Pod list read")
		}
		if len(pods) == 1 {
			podUID, _ := nestedMap(pods[0], "metadata")["uid"].(string)
			if observedPodUID != "" && podUID != observedPodUID {
				return fail("Pod replacement")
			}
			observedPodUID = podUID
			message, complete, err := clusterSSHSourcePodMessage(pods[0], manifest, nonce, uid)
			if err != nil {
				return fail("Pod contract or exit status")
			}
			var value clusterbootstrap.SourceVIPNetwork
			if message != "" {
				if inspectVIP {
					value, err = clusterbootstrap.ParseSourceVIPReceipt([]byte(message), nonce, uid, podUID, address)
				} else {
					value.Network, err = clusterbootstrap.ParseSourceNetworkReceipt([]byte(message), nonce, uid, podUID)
				}
				if err != nil {
					return fail("receipt integrity")
				}
			}
			network := value.Network
			if complete && sourceConditionTrue(status, "Complete") && sourceCount(status["succeeded"], 1) && sourceCount(status["active"], 0) {
				if network.NodeUID != host.NodeUID || network.Hostname != host.Hostname || network.MachineID != host.MachineID ||
					network.BootID != host.BootID || !network.ManagementLink.MatchesAddress(host.Address) || network.K3sVersion != version {
					return fail("observed host identity")
				}
				if !check() {
					return fail("authority after Job completion")
				}
				return clusterSSHHostObservationReceipt{value, nonce, uid, podUID}, nil
			}
		}
		select {
		case <-ctx.Done():
			return fail("waiting for Job completion")
		case <-earlyPoll:
			earlyPoll = nil
		case <-ticker.C:
			earlyPoll = nil
		}
	}
}

// A controller-UID selector on these single-Pod Jobs must yield a complete
// core PodList before its receipt or absence can be used as evidence.
type clusterSSHJobPods []map[string]any

func (pods *clusterSSHJobPods) UnmarshalJSON(raw []byte) error {
	var list clusterNativeObservationObject
	if err := json.Unmarshal(raw, &list); err != nil {
		return err
	}
	items, ok := clusterSSHTypedListItems(list, "v1", "Pod", 1)
	if !ok {
		return errClusterConflict
	}
	*pods = items
	return nil
}

func clusterSSHSourceJobManifest(name, nonce, image, node, operationID string) map[string]any {
	m := clusterActionJobManifest(name, "borealis", node, image, []string{nonce}, operationID, "source_network:"+nonce)
	spec := m["spec"].(map[string]any)
	spec["completions"], spec["parallelism"], spec["activeDeadlineSeconds"], spec["ttlSecondsAfterFinished"] = 1, 1, 25, 60
	spec["podReplacementPolicy"] = "Failed"
	pod := spec["template"].(map[string]any)["spec"].(map[string]any)
	pod["activeDeadlineSeconds"], pod["terminationGracePeriodSeconds"] = 20, 1
	pod["securityContext"] = map[string]any{"seccompProfile": map[string]any{"type": "RuntimeDefault"}}
	c := anySlice(pod["containers"])[0].(map[string]any)
	c["command"] = []string{"/usr/local/bin/borealis-node-manager", "source-network-client"}
	c["terminationMessagePath"], c["terminationMessagePolicy"] = "/dev/termination-log", "File"
	c["resources"] = map[string]any{"requests": map[string]string{"cpu": "10m", "memory": "32Mi"}, "limits": map[string]string{"cpu": "100m", "memory": "64Mi"}}
	c["env"] = []any{
		map[string]any{"name": "BOREALIS_SOURCE_JOB_UID", "valueFrom": map[string]any{"fieldRef": map[string]any{"apiVersion": "v1", "fieldPath": "metadata.labels['batch.kubernetes.io/controller-uid']"}}},
		map[string]any{"name": "BOREALIS_SOURCE_POD_UID", "valueFrom": map[string]any{"fieldRef": map[string]any{"apiVersion": "v1", "fieldPath": "metadata.uid"}}},
	}
	return m
}

func sourceJSONEqual(a, b any) bool {
	left, err := json.Marshal(a)
	right, other := json.Marshal(b)
	return err == nil && other == nil && bytes.Equal(left, right)
}

func validClusterSSHSourcePodSpec(actual, expected map[string]any) bool {
	for _, key := range []string{"nodeName", "restartPolicy", "serviceAccountName", "automountServiceAccountToken", "activeDeadlineSeconds", "terminationGracePeriodSeconds", "securityContext", "volumes"} {
		if !sourceJSONEqual(actual[key], expected[key]) {
			return false
		}
	}
	for _, key := range []string{"hostNetwork", "hostPID", "hostIPC", "shareProcessNamespace"} {
		if value, exists := actual[key]; exists && value != false {
			return false
		}
	}
	if len(anySlice(actual["initContainers"])) != 0 || len(anySlice(actual["ephemeralContainers"])) != 0 || actual["runtimeClassName"] != nil {
		return false
	}
	containers, wanted := anySlice(actual["containers"]), anySlice(expected["containers"])
	if len(containers) != 1 || len(wanted) != 1 {
		return false
	}
	c, ok := containers[0].(map[string]any)
	w, _ := wanted[0].(map[string]any)
	if !ok || len(anySlice(c["envFrom"])) != 0 || c["lifecycle"] != nil {
		return false
	}
	for _, key := range []string{"livenessProbe", "readinessProbe", "startupProbe", "volumeDevices"} {
		if c[key] != nil {
			return false
		}
	}
	for _, key := range []string{"name", "image", "imagePullPolicy", "command", "args", "securityContext", "resources", "volumeMounts", "env", "terminationMessagePath", "terminationMessagePolicy"} {
		if !sourceJSONEqual(c[key], w[key]) {
			return false
		}
	}
	return true
}

func validClusterSSHSourceJob(actual, expected map[string]any, uid string) bool {
	metadata := nestedMap(actual, "metadata")
	if actual["apiVersion"] != "batch/v1" || actual["kind"] != "Job" || metadata["uid"] != uid || metadata["deletionTimestamp"] != nil ||
		validateClusterActionJobIdentity(actual, expected) != nil {
		return false
	}
	spec, wanted := nestedMap(actual, "spec"), nestedMap(expected, "spec")
	for _, key := range []string{"backoffLimit", "completions", "parallelism", "activeDeadlineSeconds", "ttlSecondsAfterFinished", "podReplacementPolicy"} {
		if !sourceJSONEqual(spec[key], wanted[key]) {
			return false
		}
	}
	for _, key := range []string{"podFailurePolicy", "successPolicy", "backoffLimitPerIndex", "maxFailedIndexes"} {
		if spec[key] != nil {
			return false
		}
	}
	if (spec["completionMode"] != nil && spec["completionMode"] != "NonIndexed") || (spec["managedBy"] != nil && spec["managedBy"] != "kubernetes.io/job-controller") {
		return false
	}
	for _, key := range []string{"manualSelector", "suspend"} {
		if value, exists := spec[key]; exists && value != false {
			return false
		}
	}
	return validClusterSSHSourcePodSpec(nestedMap(nestedMap(spec, "template"), "spec"), nestedMap(nestedMap(wanted, "template"), "spec"))
}

func sourceConditionTrue(status map[string]any, name string) bool {
	count := 0
	for _, value := range anySlice(status["conditions"]) {
		condition, _ := value.(map[string]any)
		if condition["type"] == name && condition["status"] == "True" {
			count++
		}
	}
	return count == 1
}

func sourceCount(value any, expected int) bool {
	return (value == nil && expected == 0) || sourceJSONEqual(value, expected)
}

func sourceJobDeadlineExceeded(status map[string]any) bool {
	if !sourceCount(status["succeeded"], 0) {
		return false
	}
	expired := false
	for _, raw := range anySlice(status["conditions"]) {
		c, _ := raw.(map[string]any)
		if c["status"] != "True" {
			continue
		}
		if (c["type"] != "FailureTarget" && c["type"] != "Failed") || c["reason"] != "DeadlineExceeded" {
			return false
		}
		expired = true
	}
	return expired
}

func validSourceConditions(status map[string]any) bool {
	seen := map[string]bool{}
	for _, value := range anySlice(status["conditions"]) {
		condition, _ := value.(map[string]any)
		name, ok := condition["type"].(string)
		state := condition["status"]
		if !ok || name == "" || seen[name] || (state != "True" && state != "False" && state != "Unknown") {
			return false
		}
		seen[name] = true
	}
	return true
}

func clusterSSHSourcePodResult(pod, manifest map[string]any, nonce, jobUID string) (clusterbootstrap.SourceNetwork, bool, error) {
	message, complete, err := clusterSSHSourcePodMessage(pod, manifest, nonce, jobUID)
	if err != nil || message == "" {
		return clusterbootstrap.SourceNetwork{}, complete, err
	}
	podUID, _ := nestedMap(pod, "metadata")["uid"].(string)
	network, err := clusterbootstrap.ParseSourceNetworkReceipt([]byte(message), nonce, jobUID, podUID)
	if err != nil {
		return clusterbootstrap.SourceNetwork{}, false, clusterbootstrap.ErrPreparationConfig
	}
	return network, complete, nil
}

func clusterSSHSourcePodMessage(pod, manifest map[string]any, nonce, jobUID string) (string, bool, error) {
	fail := func() (string, bool, error) {
		return "", false, clusterbootstrap.ErrPreparationConfig
	}
	metadata, spec, status := nestedMap(pod, "metadata"), nestedMap(pod, "spec"), nestedMap(pod, "status")
	podUID, _ := metadata["uid"].(string)
	owners := anySlice(metadata["ownerReferences"])
	if pod["apiVersion"] != "v1" || pod["kind"] != "Pod" || metadata["namespace"] != "borealis" || metadata["deletionTimestamp"] != nil ||
		!clusterbootstrap.ValidSourceReceiptIdentity(nonce, jobUID, podUID) || len(owners) != 1 ||
		nestedMap(metadata, "labels")["batch.kubernetes.io/controller-uid"] != jobUID ||
		!validClusterSSHSourcePodSpec(spec, nestedMap(nestedMap(nestedMap(manifest, "spec"), "template"), "spec")) {
		return fail()
	}
	owner, _ := owners[0].(map[string]any)
	if owner["apiVersion"] != "batch/v1" || owner["kind"] != "Job" || owner["name"] != nestedMap(manifest, "metadata")["name"] || owner["uid"] != jobUID || owner["controller"] != true {
		return fail()
	}
	phase, _ := status["phase"].(string)
	if phase != "Pending" && phase != "Running" && phase != "Succeeded" && phase != "Failed" {
		return fail()
	}
	statuses := anySlice(status["containerStatuses"])
	if len(statuses) == 0 && phase == "Pending" {
		return "", false, nil
	}
	if len(statuses) != 1 {
		return fail()
	}
	c, _ := statuses[0].(map[string]any)
	if c["name"] != "action" || c["restartCount"] == nil || !sourceCount(c["restartCount"], 0) || len(nestedMap(c, "lastState")) != 0 || len(nestedMap(c, "state")) != 1 {
		return fail()
	}
	terminated := nestedMap(nestedMap(c, "state"), "terminated")
	if phase == "Failed" || phase == "Running" && terminated["reason"] == "Error" {
		// Diagnostic only, after exact Pod spec, immutable owner and single container checks.
		command := clusterStringSlice(anySlice(spec["containers"])[0].(map[string]any)["command"])
		if len(command) == 2 && command[0] == "/usr/local/bin/borealis-node-manager" && command[1] == "source-membership-client" && terminated["reason"] == "Error" {
			if code, ok := terminated["exitCode"].(json.Number); ok {
				n, err := code.Int64()
				if failure := clusterbootstrap.MembershipFailureForExit(int(n)); err == nil && failure != "" {
					return "", false, failure
				}
			}
		}
		return fail()
	}
	if len(terminated) == 0 && phase != "Succeeded" {
		return "", false, nil
	}
	if !sourceCount(terminated["exitCode"], 0) || terminated["exitCode"] == nil || terminated["reason"] != "Completed" {
		return fail()
	}
	message, _ := terminated["message"].(string)
	if message == "" || len(message) > clusterbootstrap.SourceNetworkReceiptLimit {
		return fail()
	}
	return message, phase == "Succeeded", nil
}
