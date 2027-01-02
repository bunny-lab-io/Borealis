package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"
)

// A single source's native membership view, bracketed by original prepared SQL
// authority and controller Node/namespace reads. Never an admission capability.
type clusterSSHPreparedMembershipObservation struct {
	Prepared              clusterSSHPreparedObservation
	Native                clusterbootstrap.MembershipObservation
	Nonce, JobUID, PodUID string
}

type clusterSSHMembershipReceipt struct {
	Observation           clusterbootstrap.MembershipObservation
	Nonce, JobUID, PodUID string
}

// Only original controller can call this composed adapter. No runtime polling,
// target lease, preparation retry or cluster state transition is installed.
func (c *clusterController) observeClusterSSHPreparedMembership(parent context.Context, operation clusterControllerOperation) (clusterSSHPreparedMembershipObservation, error) {
	fail := func() (clusterSSHPreparedMembershipObservation, error) {
		return clusterSSHPreparedMembershipObservation{}, errClusterConflict
	}
	if c == nil || parent.Err() != nil {
		return fail()
	}
	runner, ok := c.runner.(*kubernetesClusterStepRunner)
	if !ok || runner == nil || runner.kube == nil || runner.controllerHolder != c.holder {
		return fail()
	}
	ctx, cancel := context.WithTimeout(parent, 60*time.Second)
	defer cancel()
	before, started, err := c.loadClusterSSHPreparedAuthority(ctx, operation)
	if err != nil {
		return fail()
	}
	check := func(checkCtx context.Context) bool {
		current, _, err := c.loadClusterSSHPreparedAuthority(checkCtx, operation)
		return err == nil && checkCtx.Err() == nil && runner.controllerHolder == c.holder && reflect.DeepEqual(before, current)
	}
	nodes, targets, err := readClusterSSHPreparedMembershipNodes(ctx, runner.kube.getClusterSSHNodeCohortJSON, before)
	if err != nil {
		return fail()
	}
	selected := before.receipt.Targets[0].Prejoin.Receipt.Source
	var member clusterSSHSourceMember
	for _, source := range before.proof.Source.Members {
		if source.NodeID == selected.SourceID && source.NodeUID == selected.SourceUID {
			member = source
		}
	}
	if member.NodeID == "" {
		return fail()
	}
	sourceCtx, sourceCancel := context.WithTimeout(ctx, 30*time.Second)
	network, err := runner.readSSHSourceObservation(sourceCtx, member, operation.ID, before.version, "", false, func() bool {
		return check(sourceCtx)
	})
	sourceCancel()
	if err != nil {
		return fail()
	}
	request := clusterbootstrap.MembershipObservationRequest{Source: selected, Network: network.Network, KubeSystemUID: before.proof.Source.KubeSystemUID, Nodes: nodes}
	for _, target := range before.receipt.Targets {
		request.Prepared = append(request.Prepared, clusterbootstrap.MembershipPreparedTarget{Expected: target.Prejoin.Expected, Receipt: target.Prejoin.Receipt})
	}
	membershipCtx, membershipCancel := context.WithTimeout(ctx, 30*time.Second)
	receipt, err := runner.readSSHPreparedMembership(membershipCtx, operation.ID, request, func() bool { return check(membershipCtx) })
	membershipCancel()
	if err != nil {
		return fail()
	}
	afterNodes, afterTargets, err := readClusterSSHPreparedMembershipNodes(ctx, runner.kube.getClusterSSHNodeCohortJSON, before)
	if err != nil || !reflect.DeepEqual(nodes, afterNodes) || !reflect.DeepEqual(targets, afterTargets) {
		return fail()
	}
	after, finished, err := c.loadClusterSSHPreparedAuthority(ctx, operation)
	if err != nil || ctx.Err() != nil || finished < started || runner.controllerHolder != c.holder || !reflect.DeepEqual(before, after) || !receipt.Observation.Valid(request) {
		return fail()
	}
	sum := sha256.Sum256([]byte(before.payload))
	prepared := clusterSSHPreparedObservation{operation.ID, c.holder, hex.EncodeToString(sum[:]), before.queue.ClusterID, before.proof.Source.KubeSystemUID, operation.Attempt, finished, targets}
	return clusterSSHPreparedMembershipObservation{prepared, receipt.Observation, receipt.Nonce, receipt.JobUID, receipt.PodUID}, nil
}

// Capture the same complete strict Node body used by existing source/target
// identity proof. Additional annotations never come from an unrelated read.
func readClusterSSHPreparedMembershipNodes(ctx context.Context, getJSON func(context.Context, string, any) error, a clusterSSHPreparedAuthority) ([]clusterbootstrap.MembershipNodeExpectation, map[string]clusterbootstrap.K3sJoinedNode, error) {
	return readClusterSSHPreparedMembershipNodesForPhase(ctx, getJSON, a, clusterSSHPreparationOperationStep)
}

func readClusterSSHPreparedMembershipNodesForPhase(ctx context.Context, getJSON func(context.Context, string, any) error, a clusterSSHPreparedAuthority, phase string) ([]clusterbootstrap.MembershipNodeExpectation, map[string]clusterbootstrap.K3sJoinedNode, error) {
	fail := func() ([]clusterbootstrap.MembershipNodeExpectation, map[string]clusterbootstrap.K3sJoinedNode, error) {
		return nil, nil, errClusterConflict
	}
	if getJSON == nil || !clusterSSHPreparedAuthorityPhase(phase) {
		return fail()
	}
	observed, err := pairSourceBoot(a.payload, a.proof.Source, true)
	if err != nil {
		return fail()
	}
	var parseTarget func([]byte, clusterSSHInspectedTarget) (clusterbootstrap.K3sJoinedNode, error)
	if phase != clusterSSHPreparationOperationStep {
		parseTarget = func(raw []byte, target clusterSSHInspectedTarget) (clusterbootstrap.K3sJoinedNode, error) {
			if phase == "verify_quorum" {
				var node clusterNativeObservationObject
				if json.Unmarshal(raw, &node) != nil {
					return clusterbootstrap.K3sJoinedNode{}, errClusterConflict
				}
				labels := clusterSSHStorageMap(clusterSSHStorageMap(node, "metadata"), "labels")
				if labels["borealis.io/application-state"] != "active" {
					return clusterbootstrap.K3sJoinedNode{}, errClusterConflict
				}
				for _, role := range []string{"control-plane", "edge", "scheduler", "postgres-primary"} {
					if labels["borealis.io/"+role+"-eligible"] != "true" {
						return clusterbootstrap.K3sJoinedNode{}, errClusterConflict
					}
				}
			}
			for _, prepared := range a.receipt.Targets {
				if prepared.TargetID == target.Binding.TargetID && prepared.Prejoin != nil {
					return clusterbootstrap.ParsePreparedAdmissionNode(raw, clusterbootstrap.PreparedAdmissionRequest{
						Version: 1, Action: "InspectHealth", Expected: prepared.Prejoin.Expected, Receipt: prepared.Prejoin.Receipt,
					})
				}
			}
			return clusterbootstrap.K3sJoinedNode{}, errClusterConflict
		}
	}
	nodes, targets, err := readSSHMembershipNodes(ctx, getJSON, a.proof.Cohort, observed, a.version, parseTarget)
	if err != nil || len(nodes) != 3 || len(targets) != len(a.receipt.Targets) {
		return fail()
	}
	for _, target := range a.receipt.Targets {
		receipt := target.Prejoin.Receipt
		if targets[target.TargetID] != receipt.Node || !slices.Contains(nodes, clusterbootstrap.MembershipNodeExpectation{Node: receipt.Node, MemberName: receipt.MemberName}) {
			return fail()
		}
	}
	return nodes, targets, nil
}

// Both paths bind the etcd annotations to the same strict NodeList that
// verified source and inspected target identities. Only admission accepts
// the phase-specific parser for targets that are no longer drained.
func readSSHMembershipNodes(ctx context.Context, getJSON func(context.Context, string, any) error, cohort clusterSSHInspectionCohort, observed clusterSSHSourceCohort, version string,
	parseTarget func([]byte, clusterSSHInspectedTarget) (clusterbootstrap.K3sJoinedNode, error)) ([]clusterbootstrap.MembershipNodeExpectation, map[string]clusterbootstrap.K3sJoinedNode, error) {
	fail := func() ([]clusterbootstrap.MembershipNodeExpectation, map[string]clusterbootstrap.K3sJoinedNode, error) {
		return nil, nil, errClusterConflict
	}
	var raw json.RawMessage
	targets, err := observeClusterSSHJoinedNodesWithParser(ctx, func(ctx context.Context, path string, out any) error {
		if path != "/api/v1/nodes" {
			return getJSON(ctx, path, out)
		}
		if err := getJSON(ctx, path, &raw); err != nil {
			return err
		}
		return json.Unmarshal(raw, out)
	}, cohort, observed, version, parseTarget)
	if err != nil {
		return fail()
	}
	var list struct {
		Items []json.RawMessage `json:"items"`
	}
	if json.Unmarshal(raw, &list) != nil || len(list.Items) != len(observed.Members)+len(targets) {
		return fail()
	}
	nodes := []clusterbootstrap.MembershipNodeExpectation{}
	for _, item := range list.Items {
		var object clusterNativeObservationObject
		if json.Unmarshal(item, &object) != nil {
			return fail()
		}
		metadata, status := clusterSSHStorageMap(object, "metadata"), clusterSSHStorageMap(object, "status")
		if !clusterNativeObservationFieldNames(metadata, "annotations") {
			return fail()
		}
		annotations := clusterSSHStorageMap(metadata, "annotations")
		if !clusterNativeObservationFieldNames(annotations, "etcd.k3s.cattle.io/node-name", "etcd.k3s.cattle.io/removed-node-name") {
			return fail()
		}
		name, _ := metadata["name"].(string)
		memberName, _ := annotations["etcd.k3s.cattle.io/node-name"].(string)
		if !clusterbootstrap.ValidK3sMemberName(memberName, name) {
			return fail()
		}
		if removed, present := annotations["etcd.k3s.cattle.io/removed-node-name"]; present && removed != "" {
			return fail()
		}
		var node clusterbootstrap.K3sJoinedNode
		for _, value := range targets {
			if value.Hostname == name {
				node = value
			}
		}
		for _, source := range observed.Members {
			if source.Name == name {
				info := clusterSSHStorageMap(status, "nodeInfo")
				if !clusterNativeObservationFieldNames(info, "kubeletVersion", "architecture", "operatingSystem") || info["kubeletVersion"] != version || info["architecture"] != "amd64" || info["operatingSystem"] != "linux" {
					return fail()
				}
				node = clusterbootstrap.K3sJoinedNode{NodeUID: source.NodeUID, Hostname: source.Name, MachineID: source.MachineID, BootID: source.BootID, Address: source.Address, K3sVersion: version, Ready: true}
			}
		}
		if node.Hostname == "" || !node.Ready {
			return fail()
		}
		nodes = append(nodes, clusterbootstrap.MembershipNodeExpectation{Node: node, MemberName: memberName})
	}
	slices.SortFunc(nodes, func(a, b clusterbootstrap.MembershipNodeExpectation) int {
		return strings.Compare(a.Node.Hostname, b.Node.Hostname)
	})
	return nodes, targets, nil
}

// Fixed fresh Job only. Existing security, owner-chain, nonce and immutable
// manifest validators remain shared; no prior completed Job can be adopted.
func (r *kubernetesClusterStepRunner) readSSHPreparedMembership(ctx context.Context, operationID string, request clusterbootstrap.MembershipObservationRequest, check func() bool) (clusterSSHMembershipReceipt, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	started := time.Now()
	fail := func(check string) (clusterSSHMembershipReceipt, error) {
		if emit, ok := ctx.Value(clusterSSHPreparationObserverKey{}).(func(string)); ok {
			observed := "rejected"
			if ctx.Err() == context.DeadlineExceeded {
				observed = "deadline_exceeded"
			} else if ctx.Err() == context.Canceled {
				observed = "canceled"
			}
			emit(fmt.Sprintf("check=%s observed=%s elapsed_ms=%d", check, observed, time.Since(started).Milliseconds()))
		}
		return clusterSSHMembershipReceipt{}, errClusterConflict
	}
	payload, err := clusterbootstrap.EncodeMembershipObservationRequest(request)
	if err != nil {
		return fail("valid_membership_request")
	}
	expected := request.BeforeAdmission
	if expected == nil {
		expected = &request.Prepared[0].Expected
	}
	if operationID != expected.Target.OperationID || r == nil || r.kube == nil || r.namespace != "borealis" || r.controllerHolder == "" || !clusterUUIDRE.MatchString(operationID) || !borealisOperatorImmutableImageRefPattern.MatchString(r.actionImage) || check == nil || ctx.Err() != nil {
		return fail("valid_membership_request")
	}
	request, err = clusterbootstrap.DecodeMembershipObservationRequest(payload)
	if err != nil {
		return fail("decoded_request_binding")
	}
	nonce := newClusterUUID()
	name := "borealis-source-" + strings.ReplaceAll(nonce, "-", "")
	manifest := clusterSSHSourceJobManifest(name, nonce, r.actionImage, request.Network.Hostname, operationID)
	container := anySlice(nestedMap(nestedMap(nestedMap(manifest, "spec"), "template"), "spec")["containers"])[0].(map[string]any)
	container["command"] = []string{"/usr/local/bin/borealis-node-manager", "source-membership-client"}
	container["args"] = []string{nonce, payload}
	var job map[string]any
	if !check() {
		return fail("current_authority_before_membership_job")
	}
	if r.kube.preparedMembershipJobJSON(ctx, http.MethodPost, "/apis/batch/v1/namespaces/borealis/jobs", manifest, &job) != nil {
		return fail("membership_job_creation")
	}
	uid, _ := nestedMap(job, "metadata")["uid"].(string)
	if !clusterbootstrap.ValidSourceReceiptIdentity(nonce, uid, uid) || !validClusterSSHSourceJob(job, manifest, uid) {
		return fail("created_job_identity")
	}
	path := "/apis/batch/v1/namespaces/borealis/jobs/" + name
	podsPath := "/api/v1/namespaces/borealis/pods?labelSelector=" + url.QueryEscape("batch.kubernetes.io/controller-uid="+uid)
	interval := r.jobPollInterval
	if interval <= 0 || interval > time.Second {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	nextCheck := time.Now().Add(5 * time.Second)
	observedPodUID := ""
	for {
		if !time.Now().Before(nextCheck) {
			if !check() {
				return fail("current_job_authority")
			}
			nextCheck = time.Now().Add(5 * time.Second)
		}
		job = nil
		if r.kube.preparedMembershipJobJSON(ctx, http.MethodGet, path, nil, &job) != nil || !validClusterSSHSourceJob(job, manifest, uid) {
			return fail("membership_job_status_and_identity")
		}
		status := nestedMap(job, "status")
		if !validSourceConditions(status) {
			return fail("successful_job_conditions")
		}
		jobFailed := !sourceCount(status["failed"], 0) || sourceConditionTrue(status, "Failed") || sourceConditionTrue(status, "FailureTarget")
		var pods clusterSSHJobPods
		if r.kube.preparedMembershipJobJSON(ctx, http.MethodGet, podsPath, nil, &pods) != nil {
			return fail("membership_job_pods")
		}
		if len(pods) == 1 {
			podUID, _ := nestedMap(pods[0], "metadata")["uid"].(string)
			if observedPodUID != "" && observedPodUID != podUID {
				return fail("stable_membership_pod_uid")
			}
			observedPodUID = podUID
			message, complete, err := clusterSSHSourcePodMessage(pods[0], manifest, nonce, uid)
			if failure, ok := err.(clusterbootstrap.MembershipFailure); ok {
				return fail(failure.Error() + " host=" + request.Network.Hostname)
			}
			if err != nil {
				return fail("verified_membership_pod_status")
			}
			var value clusterbootstrap.MembershipObservation
			if message != "" {
				value, err = clusterbootstrap.ParseMembershipObservationReceipt([]byte(message), request, nonce, uid, podUID)
				if err != nil {
					return fail("verified_native_membership_receipt")
				}
			}
			if !jobFailed && complete && sourceConditionTrue(status, "Complete") && sourceCount(status["succeeded"], 1) && sourceCount(status["active"], 0) {
				if !value.Valid(request) || !check() || ctx.Err() != nil {
					return fail("final_membership_receipt_and_authority")
				}
				return clusterSSHMembershipReceipt{value, nonce, uid, podUID}, nil
			}
		}
		if jobFailed {
			return fail("successful_job_conditions")
		}
		select {
		case <-ctx.Done():
			return fail("membership_job_deadline")
		case <-ticker.C:
		}
	}
}

// Validate every raw Job/Pod field before typed projection can hide duplicate
// keys or aliases. Existing fixed transport retains paths, bounds and auth.
func (c *kubernetesAPIClient) preparedMembershipJobJSON(ctx context.Context, method, path string, body, out any) error {
	var raw json.RawMessage
	if c.doClusterSSHSourceJSON(ctx, method, path, body, &raw) != nil {
		return errClusterConflict
	}
	var object clusterNativeObservationObject
	if json.Unmarshal(raw, &object) != nil || !clusterNativeObservationFieldNames(clusterSSHStorageMap(object, "status"), "active", "failed", "succeeded", "conditions") || !clusterNativeObservationFieldNames(object, "items") || !clusterNativeObservationFieldNames(clusterSSHStorageMap(object, "metadata"), "continue", "remainingItemCount") {
		return errClusterConflict
	}
	objects := []map[string]any{object}
	for _, item := range anySlice(object["items"]) {
		child, ok := item.(map[string]any)
		if !ok {
			return errClusterConflict
		}
		objects = append(objects, child)
	}
	for _, value := range objects {
		// Optional fields cannot be hidden by case aliases while required canonical
		// fields remain present. Compare their spelling before shared map validators.
		metadata, status, spec := clusterSSHStorageMap(value, "metadata"), clusterSSHStorageMap(value, "status"), clusterSSHStorageMap(value, "spec")
		if !clusterNativeObservationFieldNames(value, "apiVersion", "kind", "metadata", "status", "spec") || !clusterNativeObservationFieldNames(metadata, "deletionTimestamp", "ownerReferences") || !clusterNativeObservationFieldNames(status, "active", "failed", "succeeded", "conditions", "phase", "containerStatuses") || !clusterNativeObservationFieldNames(spec, "podFailurePolicy", "successPolicy", "backoffLimitPerIndex", "maxFailedIndexes", "completionMode", "managedBy", "manualSelector", "suspend") {
			return errClusterConflict
		}
		pod := spec
		if value["kind"] == "Job" {
			pod = clusterSSHStorageMap(clusterSSHStorageMap(spec, "template"), "spec")
		}
		if !clusterNativeObservationFieldNames(pod, "hostNetwork", "hostPID", "hostIPC", "shareProcessNamespace", "initContainers", "ephemeralContainers", "runtimeClassName") {
			return errClusterConflict
		}
		for _, item := range anySlice(status["containerStatuses"]) {
			entry, ok := item.(map[string]any)
			if !ok || !clusterNativeObservationFieldNames(entry, "name", "restartCount", "lastState", "state") {
				return errClusterConflict
			}
		}
	}
	return json.Unmarshal(raw, out)
}

// A joined peer is never projected away. Bracket the native quorum read
// with current SQL ownership and identical, complete Kubernetes observations.
func (r *kubernetesClusterStepRunner) verifyPairOriginalVoter(ctx context.Context, a clusterSSHPreparationAuthority, v clusterSSHPreparationSnapshot, owner clusterSSHPreparationAuthorityRead) string {
	if len(a.Source.Members) != 1 || len(a.Cohort.Targets) != 2 || a.IdentitySource == nil || len(v.Sources) != 1 {
		return "pair recovery cohort unavailable"
	}
	check := func() bool {
		current, err := owner(ctx)
		return err == nil && current.Lease == a.Lease && current.PayloadSHA256 == a.PayloadSHA256
	}
	read := func() []clusterbootstrap.MembershipNodeExpectation {
		if !check() {
			return nil
		}
		nodes, _, err := readSSHMembershipNodes(ctx, r.kube.getClusterSSHNodeCohortJSON, a.Cohort, a.Source, a.K3sVersion, nil)
		if err != nil {
			return nil
		}
		for i, n := range nodes {
			if n.Node.NodeUID == a.IdentitySource.SourceUID {
				nodes[0], nodes[i] = nodes[i], nodes[0]
				return nodes
			}
		}
		return nil
	}
	nodes := read()
	if nodes == nil {
		return "pair recovery ownership or drained Kubernetes cohort unavailable"
	}
	request := clusterbootstrap.MembershipObservationRequest{BeforeAdmission: &v.Expected, RecoveringPair: len(nodes) > 1,
		Source: *a.IdentitySource, Network: v.Sources[0], KubeSystemUID: a.Source.KubeSystemUID, Nodes: nodes,
		RequireListenerProof: true, RequiredListenerProofVersion: clusterbootstrap.MembershipQuorumProofVersion}
	receipt, err := r.readSSHPreparedMembership(ctx, a.Lease.OperationID, request, check)
	if err != nil || !receipt.Observation.Valid(request) {
		return fmt.Sprintf("pair recovery native quorum proof unavailable for %d expected voters", len(nodes))
	}
	if !slices.Equal(nodes, read()) || !check() {
		return "pair recovery Kubernetes cohort or ownership changed"
	}
	return ""
}
