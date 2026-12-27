package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// CNPG 1.30 allocates the first vacant serial. A detached, retained PVC can
// still occupy that name. Only a replacement with original custody may free it.
func replacementSlot(pg map[string]any) (string, error) {
	s := nestedMap(pg, "status")
	names := anySlice(s["instanceNames"])
	reports := nestedMap(s, "instancesReportedState")
	primary := cleanText(s["currentPrimary"])
	if len(names) != 2 || len(reports) != 2 || !sourceJSONEqual(s["readyInstances"], 2) || !sourceJSONEqual(s["instances"], 2) ||
		!sourceJSONEqual(nestedMap(pg, "spec")["instances"], 2) || !managedFailoverQuorum(pg) || !replicaRemovalSize(pg) ||
		!clusterSSHStorageEmptyList(nestedMap(s, "instancesStatus")["failed"]) || s["targetPrimary"] != primary || nestedMap(reports, primary)["isPrimary"] != true {
		return "", errors.New("replacement requires two stable PostgreSQL survivors and failover quorum")
	}
	seen := map[string]bool{}
	for _, raw := range names {
		name, ok := raw.(string)
		if !ok || !removableInstance(name) || seen[name] || nestedMap(reports, name)["isPrimary"] != (name == primary) {
			return "", errors.New("ambiguous surviving replica identities")
		}
		seen[name] = true
	}
	for i := 1; i <= 3; i++ {
		name := "borealis-postgres-" + strconv.Itoa(i)
		if !seen[name] {
			return name, nil
		}
	}
	return "", errClusterConflict
}

func (v replicaCustody) preserved(pv, vol map[string]any, released bool) error {
	a := v.Volume
	pi, pok := clusterSSHStorageMetadata(pv, "v1", "PersistentVolume", "")
	vi, vok := clusterSSHStorageMetadata(vol, "longhorn.io/v1beta2", "Volume", "longhorn-system")
	ps, vs, vt := nestedMap(pv, "spec"), nestedMap(vol, "spec"), nestedMap(vol, "status")
	ref, csi := nestedMap(ps, "claimRef"), nestedMap(ps, "csi")
	if !v.valid() || !pok || !vok || pi.UID != a.PVUID || vi.UID != a.VolumeUID || pi.Name != a.PV || vi.Name != a.PV ||
		ps["persistentVolumeReclaimPolicy"] != "Retain" || ps["storageClassName"] != a.StorageClass ||
		ref["namespace"] != "borealis" || ref["name"] != a.Claim || ref["uid"] != a.ClaimUID || ref["kind"] != "PersistentVolumeClaim" ||
		csi["driver"] != clusterLonghornCSIDriver || csi["volumeHandle"] != a.PV || !clusterSSHPostgresVolumeAffinity(ps["nodeAffinity"], v.Node) {
		return errors.New("retired PV, Retain policy, original claim reference or Longhorn identity changed")
	}
	size, ok := clusterSSHStorageBytes(nestedMap(ps, "capacity")["storage"])
	if !ok || size != a.Bytes || vs["size"] != strconv.FormatUint(a.Bytes, 10) || vs["dataLocality"] != "strict-local" || !sourceJSONEqual(vs["numberOfReplicas"], 1) ||
		vt["state"] != "detached" || vs["nodeID"] != "" || vt["currentNodeID"] != "" || !clusterSSHStorageEmptyText(vt["pendingNodeID"]) ||
		!clusterSSHStorageEmptyText(vs["migrationNodeID"]) || !clusterSSHStorageEmptyText(vt["currentMigrationNodeID"]) {
		return errors.New("retired volume size, placement or detachment unverified")
	}
	if released && nestedMap(pv, "status")["phase"] != "Released" {
		return errReplicaReleasePending
	}
	return nil
}

var errReplicaReleasePending = errors.New("waiting for original claim release and retained PV")

func (v replicaCustody) deleteOptions(pg, claim, pv, vol map[string]any) (map[string]any, error) {
	name, err := replacementSlot(pg)
	if err != nil {
		return nil, err
	}
	owner, ok := clusterSSHStorageMetadata(pg, "postgresql.cnpg.io/v1", "Cluster", "borealis")
	if !ok || owner.Name != "borealis-postgres" || owner.UID != v.OwnerUID || nestedMap(pg, "status")["systemID"] != v.SystemID || name != v.Volume.Claim {
		return nil, errors.New("retirement does not match the replacing cluster or serial")
	}
	if err = v.preserved(pv, vol, false); err != nil {
		return nil, err
	}
	a, err := inspectClusterVolumeBinding(claim, pv, vol)
	meta := nestedMap(claim, "metadata")
	if err != nil || !sameReplicaBinding(a, v.Volume) || !retainedReplicaInventory(owner, claim, pv, vol, a) ||
		nestedMap(meta, "annotations")[removalClaimReceipt] != v.receipt() || nestedMap(meta, "labels")["app.kubernetes.io/managed-by"] != "cloudnative-pg" ||
		!clusterSSHStorageStrings(meta["finalizers"], "kubernetes.io/pvc-protection") {
		return nil, errors.New("expected exact detached PostgreSQL claim, protection and original retirement receipt")
	}
	return map[string]any{"apiVersion": "v1", "kind": "DeleteOptions", "preconditions": map[string]string{"uid": a.ClaimUID, "resourceVersion": cleanText(meta["resourceVersion"])}}, nil
}

// Only the exact read URI can recover from a transport interruption before
// headers. A lost DELETE response still fences all further effects.
func (r *kubernetesClusterStepRunner) replicaStatus(ctx context.Context, path string) (map[string]any, error) {
	return r.removalObject(context.WithValue(ctx, admissionCNPGStatusReadKey{}, path), path)
}

func (r *kubernetesClusterStepRunner) retainedObjects(ctx context.Context, v replicaCustody) (map[string]any, map[string]any, error) {
	if !v.valid() {
		return nil, nil, errClusterConflict
	}
	pv, err := r.replicaStatus(ctx, clusterSSHStoragePVPrefix+v.Volume.PV)
	if err != nil {
		return nil, nil, err
	}
	vol, err := r.replicaStatus(ctx, clusterSSHStorageVolumePrefix+v.Volume.PV)
	return pv, vol, err
}

// A lost response is not an instruction to repeat DELETE. Observe the exact
// UID until it disappears. Native PVC protection and PV ownership stay intact.
func (r *kubernetesClusterStepRunner) awaitReplicaRelease(ctx context.Context, v replicaCustody) error {
	if !v.valid() {
		return errClusterConflict
	}
	for n := 0; n <= pairRecoveryAttempts; n++ {
		if n > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second << uint(n-1)):
			}
			if bound := clusterSSHPreparedAdmissionRuntimeFrom(ctx); bound != nil && (bound.check == nil || bound.check(ctx) != nil) {
				return errClusterConflict
			}
		}
		claim, err := r.replicaStatus(ctx, clusterSSHStorageClaimsPath+"/"+v.Volume.Claim)
		if err == nil {
			if nestedMap(claim, "metadata")["uid"] != v.Volume.ClaimUID {
				return errors.New("retired claim name was reused before scale-up; refusing further mutation")
			}
			continue
		}
		if !kubernetesAPIErrorHasStatus(err, http.StatusNotFound) {
			if _, retry := admissionStatusFailure(ctx, err); retry {
				continue
			}
			return fmt.Errorf("verify retired claim absence: %w", err)
		}
		pv, vol, err := r.retainedObjects(ctx, v)
		if err != nil {
			if _, retry := admissionStatusFailure(ctx, err); retry {
				continue
			}
			return err
		}
		if err = v.preserved(pv, vol, true); !errors.Is(err, errReplicaReleasePending) {
			return err
		}
	}
	return errReplicaReleasePending
}

// Resolve custody exactly once per replacement. Native removals without a
// retained claim do not grant any deletion authority.
func (r *kubernetesClusterStepRunner) prepareReplicaSlot(ctx context.Context, op clusterControllerOperation, nodes []clusterControllerNode) (result *replicaCustody, resultErr error) {
	stage := "permanent_removal_custody"
	started := time.Now()
	defer func() {
		if resultErr != nil {
			if emit, ok := ctx.Value(clusterSSHPreparationObserverKey{}).(func(string)); ok {
				reason, _ := admissionStatusFailure(ctx, resultErr)
				if errors.Is(resultErr, errReplicaReleasePending) {
					reason = "release_pending"
				}
				emit(fmt.Sprintf("check=admission_retired_claim stage=%s reason=%s elapsed_ms=%d", stage, reason, time.Since(started).Milliseconds()))
			}
		}
	}()
	v, requested, err := r.retiredCustody(ctx, op)
	if err != nil {
		return nil, err
	}
	stage = "database_slot"
	pg, err := r.removalObject(ctx, clusterSSHStoragePostgresPath)
	if err != nil {
		return nil, err
	}
	if sourceJSONEqual(nestedMap(pg, "spec")["instances"], 3) {
		if !v.valid() {
			return nil, nil
		}
		if !requested {
			return nil, errors.New("replacement scale started without retained claim release; inspect existing Job and storage")
		}
		return &v, nil
	}
	name, err := replacementSlot(pg)
	if err != nil {
		return nil, err
	}
	path := clusterSSHStorageClaimsPath + "/" + name
	if !v.valid() {
		if _, err := r.removalObject(ctx, path); !kubernetesAPIErrorHasStatus(err, http.StatusNotFound) {
			return nil, errors.New("replacement claim name not proven free; no original custody record")
		}
		return nil, nil
	}
	owner, ok := clusterSSHStorageMetadata(pg, "postgresql.cnpg.io/v1", "Cluster", "borealis")
	if !ok || owner.UID != v.OwnerUID || name != v.Volume.Claim || nestedMap(pg, "status")["systemID"] != v.SystemID {
		return nil, errors.New("database or expected claim identity changed")
	}
	if requested {
		stage = "prior_release_readback"
		return &v, r.awaitReplicaRelease(ctx, v)
	}
	stage = "synchronous_survivors"
	standby, err := r.survivingReplica(ctx, nodes, pg, v.Node, owner)
	if err != nil {
		return nil, err
	}
	stage = "backup_consumers_attachments"
	if err = r.unreferencedReplica(ctx, v, pg); err != nil {
		return nil, err
	}
	stage = "retained_binding"
	pv, vol, err := r.retainedObjects(ctx, v)
	if err != nil {
		return nil, err
	}
	claim, err := r.removalObject(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("read original detached claim: %w", err)
	}
	current, err := r.removalObject(ctx, clusterSSHStoragePostgresPath)
	if err != nil {
		return nil, err
	}
	if nestedMap(current, "status")["currentPrimary"] != nestedMap(pg, "status")["currentPrimary"] {
		return nil, errors.New("survivor primary changed before claim release")
	}
	options, err := v.deleteOptions(current, claim, pv, vol)
	if err != nil {
		return nil, err
	}
	stage = "release_authority"
	if err = r.recordReleaseIntent(ctx, op, v, standby, cleanText(nestedMap(claim, "metadata")["resourceVersion"])); err != nil {
		return nil, err
	}
	stage = "conditional_release_readback"
	effect := r.kube.doJSON(ctx, http.MethodDelete, path, options, "application/json", nil, 5*time.Second)
	if err = r.awaitReplicaRelease(ctx, v); err != nil {
		return nil, fmt.Errorf("verify retired claim release before scale: %w", errors.Join(effect, err))
	}
	return &v, nil
}

func (r *kubernetesClusterStepRunner) verifyReplacementStorage(ctx context.Context, v replicaCustody, target string) error {
	pv, vol, err := r.retainedObjects(ctx, v)
	if err != nil {
		return err
	}
	if err = v.preserved(pv, vol, true); err != nil {
		return err
	}
	claim, err := r.removalObject(ctx, clusterSSHStorageClaimsPath+"/"+v.Volume.Claim)
	if err != nil {
		return err
	}
	id, ok := clusterSSHStorageMetadata(claim, "v1", "PersistentVolumeClaim", "borealis")
	owner := clusterSSHStorageIdentity{Name: "borealis-postgres", UID: v.OwnerUID}
	if !ok || id.Name != v.Volume.Claim || id.UID == v.Volume.ClaimUID || !clusterSSHStorageOwner(claim, owner) || nestedMap(nestedMap(claim, "metadata"), "annotations")[removalClaimReceipt] != nil {
		return errors.New("replacement did not acquire a fresh CloudNativePG claim")
	}
	fresh, err := r.replicaVolume(ctx, claim, target, false)
	if err != nil {
		return err
	}
	if fresh.PV == v.Volume.PV || fresh.PVUID == v.Volume.PVUID || fresh.VolumeUID == v.Volume.VolumeUID {
		return errors.New("replacement reused retired storage")
	}
	return nil
}
