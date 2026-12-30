package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

// Resize only after both boot receipts, immutable Node identities, three
// ready database placements, serving workloads and all voters agree.
// Existing edge configuration is never withdrawn or replaced.
func (b protectedPair) projectAdmitted(ctx context.Context, receipt clusterMemberBootPlan) error {
	if b.resume == nil || b.kube == nil || !receipt.valid() {
		return errExpansionHeld
	}
	e, err := b.resume(ctx)
	if err != nil {
		return errors.Join(errExpansionHeld, err)
	}
	v := projectTopology(e, time.Now())
	owner, f, s := b.w.proof.operation, b.w.origin, e.State
	if !v.CanResume || !v.ApplicationReady || v.Votes != 3 || v.Nodes != 3 || len(e.Enrolled) != 3 ||
		e.CurrentOwner != owner || e.Operation.CurrentStep != clusterActivateMemberBoot || e.Operation.Kind != "ssh_onboarding" ||
		s.Status != "Pending Quorum" || s.ActiveSize != 3 || s.DesiredSize != 3 || s.EdgeVIP == "" || s.ControlPlaneVIP != s.EdgeVIP || !s.Enabled ||
		receipt.ClusterID != f.Installation || receipt.ClusterID != s.ClusterID || receipt.KubeSystemUID != e.KubeSystemUID ||
		receipt.OperationID != owner.ID || receipt.Attempt != owner.Attempt || e.ProjectionUID != f.Projection ||
		e.Database.ClusterUID != f.Database || e.Database.SystemID != f.System || len(e.Database.ReadyNodes) != 3 || !e.Database.Synchronous {
		return errExpansionHeld
	}
	members := map[string]topologyMember{}
	for _, m := range e.Enrolled {
		members[m.NodeID] = m
	}
	for _, m := range receipt.Members {
		live := members[m.NodeID]
		if live.UID != m.NodeUID || live.Name != m.NodeName {
			return errExpansionHeld
		}
	}
	until := e.ValidUntil
	if e.LeaseUntil.Before(until) {
		until = e.LeaseUntil
	}
	ctx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	// The scoped client rechecks alignment immediately before the CAS.
	return b.kube.resizeProtectedProjection(ctx, f, owner, s)
}

// The immutable open stamp identifies this pair's completed database
// transition. The resize is idempotent. Lost replies require readback, and
// the same conditional patch cannot cover a later close or VIP change.
func (k *kubernetesAPIClient) resizeProtectedProjection(ctx context.Context, f expansionFence, owner operationOwner, s clusterControllerState) error {
	spec, _, err := projectClusterResource(s, true)
	if err != nil || s.ActiveOperation != owner.ID || owner.Attempt <= 0 || owner.ID == f.Operation || !vipScopeUUID(owner.ID) ||
		s.ClusterID != f.Installation || !validClusterBaselineRelease(s.BaselineRelease, s.BaselineSHA) ||
		s.ActiveSize != 3 || s.DesiredSize != 3 || s.ControlPlaneVIP != s.EdgeVIP || s.EdgeVIP == "" ||
		s.HMRState != "inactive" || s.HMRNodeID != "" {
		return errExpansionHeld
	}
	var live clusterNativeObservationObject
	if err = k.clusterSSHPrivateJSON(ctx, http.MethodGet, expansionProjection, nil, &live); err != nil {
		return err
	}
	id, ok := expansionTarget(live, f, false)
	if !ok || !clusterNativeObservationExactKeys(map[string]any(live)) || !openPairProjection(live, f, owner, s) {
		return errExpansionHeld
	}
	current := nestedMap(live, "spec")
	for _, field := range []string{"baselineRelease", "baselineSHA", "releaseChannel", "hmrNodeID"} {
		if !sourceJSONEqual(current[field], spec[field]) {
			return errExpansionHeld
		}
	}
	direct := current["accessMode"] == "Direct" && current["clusterVIP"] == nil
	existing := current["accessMode"] == nil && current["clusterVIP"] == s.EdgeVIP
	if existing && sourceJSONEqual(current["activeSize"], 3) && sourceJSONEqual(current["desiredSize"], 3) {
		return nil
	}
	if (!direct && !existing) || !sourceJSONEqual(current["activeSize"], 1) || !sourceJSONEqual(current["desiredSize"], 1) {
		return errExpansionHeld
	}
	patch := map[string]any{"metadata": map[string]any{"uid": id.UID, "resourceVersion": id.Revision},
		"spec": admittedProjectionFields(s.EdgeVIP)}
	var after clusterNativeObservationObject
	if err = k.submitProtectedCAS(ctx, f, expansionProjection, patch, &after, &s); err != nil {
		return errors.Join(errExpansionCommit, err)
	}
	next, ok := expansionTarget(after, f, false)
	if !ok || next.Revision == id.Revision || !openPairProjection(after, f, owner, s) ||
		expansionAnnotation(after, expansionReceiptKey) != expansionAnnotation(live, expansionReceiptKey) {
		return errExpansionHeld
	}
	for _, field := range []string{"activeSize", "desiredSize", "clusterVIP", "accessMode", "baselineRelease", "baselineSHA", "releaseChannel", "hmrNodeID"} {
		if !sourceJSONEqual(nestedMap(after, "spec")[field], spec[field]) {
			return errExpansionHeld
		}
	}
	return ctx.Err()
}

func openPairProjection(obj map[string]any, f expansionFence, owner operationOwner, s clusterControllerState) bool {
	var m expansionMutation
	stamp := expansionAnnotation(obj, expansionReceiptKey)
	return len(stamp) <= 4096 && json.Unmarshal([]byte(stamp), &m) == nil && m.boundTo(f) && m.Owner.ID == owner.ID && m.Owner.Attempt == owner.Attempt &&
		m.Owner.Generation > 0 && m.Owner.Holder != "" && m.Action == "open quorum" && m.Before != "" && m.outcome(obj) == "applied" &&
		s.Config["expansion_drain"] == expansionAnnotation(obj, expansionClosureKey)
}

func admittedProjectionFields(vip string) map[string]any {
	return map[string]any{"activeSize": 3, "desiredSize": 3, "clusterVIP": vip, "accessMode": nil}
}
