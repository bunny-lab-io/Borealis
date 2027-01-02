package main

import (
	"context"
	"errors"
	"net/http"
)

// The protected projection is created once by the original installer.
// Ordinary controller reconciliation owns only /status. Lost or conflicting
// spec, identity, VIP and closure evidence is for the owning operation to
// reconcile, never a reason to recreate the CR or replace its annotations.
type protectedProjectionRead struct {
	id           clusterSSHStorageIdentity
	grant        expansionGrant
	effect       string
	status, live map[string]any
}

func (r *kubernetesClusterStepRunner) readProtectedProjection(ctx context.Context, state clusterControllerState) (protectedProjectionRead, error) {
	var p protectedProjectionRead
	w := r.protected
	if w == nil || r.kube == nil || r.namespace != "borealis" || r.controllerHolder == "" || !state.Enabled ||
		state.ClusterID != w.origin.Installation || state.HMRState != "inactive" ||
		state.ControlPlaneVIP != state.EdgeVIP || (state.EdgeVIP == "" && (state.ActiveSize != 1 || state.DesiredSize != 1)) ||
		!validClusterBaselineRelease(state.BaselineRelease, state.BaselineSHA) {
		return p, errExpansionHeld
	}
	grant, err := w.currentRuntimeGrant()
	if err != nil || grant.owner.Holder != r.controllerHolder || state.Config["expansion_drain"] != expansionWire(grant.fence) {
		return p, errExpansionHeld
	}
	spec, status, err := projectClusterResource(state, true)
	if err != nil {
		return p, err
	}
	var obj clusterNativeObservationObject
	if err := r.kube.clusterSSHPrivateJSON(ctx, http.MethodGet, expansionProjection, nil, &obj); err != nil {
		return p, err
	}
	id, ok := expansionTarget(obj, w.origin, false)
	if !ok || !clusterNativeObservationExactKeys(map[string]any(obj)) ||
		expansionAnnotation(obj, expansionClosureKey) != expansionWire(grant.fence) {
		return p, errExpansionHeld
	}
	current := nestedMap(obj, "spec")
	for _, field := range []string{"activeSize", "desiredSize", "accessMode", "clusterVIP", "baselineRelease", "baselineSHA", "releaseChannel", "hmrNodeID"} {
		if !sourceJSONEqual(current[field], spec[field]) {
			return p, errExpansionHeld
		}
	}
	if g, err := w.currentRuntimeGrant(); err != nil || g != grant || ctx.Err() != nil {
		return p, errExpansionHeld
	}
	// The last opening stamp is still required to restore a paired
	// installation. A status-only CAS must leave it exactly as observed.
	effect := expansionAnnotation(obj, expansionReceiptKey)
	if !clusterNativeObservationFieldNames(nestedMap(nestedMap(obj, "metadata"), "annotations"), expansionReceiptKey, expansionClosureKey) ||
		(grant.fence == w.origin) != (effect == "") {
		return p, errExpansionHeld
	}
	return protectedProjectionRead{id: id, grant: grant, effect: effect, status: status, live: nestedMap(obj, "status")}, nil
}

func (r *kubernetesClusterStepRunner) reconcileProtectedProjection(ctx context.Context, state clusterControllerState, observedAt int64) error {
	if observedAt <= 0 {
		return errExpansionHeld
	}
	p, err := r.readProtectedProjection(ctx, state)
	if err != nil {
		return err
	}
	w, id, grant, status, live := r.protected, p.id, p.grant, p.status, p.live
	// Do not duplicate the SQL witness in status. K8s defaulted fields are
	// not ours to delete. Changes to observedAt alone do not cause a write.
	for _, key := range []string{"expansion_drain", "initial_origin", "initial_completion"} {
		delete(clusterSSHStorageMap(status, "configuration"), key)
	}
	changes := make(map[string]any)
	for field, value := range status {
		if !sourceJSONEqual(live[field], value) {
			changes[field] = value
		}
	}
	for _, field := range []string{"activeOperationID", "hmrNodeID"} {
		if status[field] == nil && live[field] != nil {
			changes[field] = nil
		}
	}
	if len(changes) == 0 {
		return nil
	}
	if g, err := w.currentRuntimeGrant(); err != nil || g != grant || ctx.Err() != nil {
		return errExpansionHeld
	}
	changes["observedAt"] = observedAt
	patch := map[string]any{"metadata": map[string]any{"uid": id.UID, "resourceVersion": id.Revision}, "status": changes}
	var updated clusterNativeObservationObject
	if err := r.kube.protectedPatch(ctx, w.origin, expansionProjection+"/status", patch, &updated); err != nil {
		return errors.Join(errExpansionCommit, err)
	}
	next, ok := expansionTarget(updated, w.origin, false)
	if !ok || next.Revision == id.Revision || expansionAnnotation(updated, expansionClosureKey) != expansionWire(grant.fence) ||
		expansionAnnotation(updated, expansionReceiptKey) != p.effect {
		w.runtime.revoke()
		return errExpansionHeld
	}
	return nil
}

// Bind the observed access mode before issuing a runtime grant or advancing
// an update. A singleton may retain its VIP after shrink. Only initial pair
// preparation may reconcile a still-Direct projection with a pending VIP.
func protectedProjectionAccess(s clusterControllerState, spec map[string]any) string {
	vip := s.EdgeVIP
	if s.ControlPlaneVIP != vip {
		return ""
	}
	if vip == "" {
		if s.ActiveSize == 1 && s.DesiredSize == 1 && spec["accessMode"] == "Direct" && spec["clusterVIP"] == nil {
			return "Direct"
		}
		return ""
	}
	if spec["accessMode"] != nil || spec["clusterVIP"] != vip || len(validateClusterIP("cluster_vip", vip)) != 0 {
		return ""
	}
	return vip
}
