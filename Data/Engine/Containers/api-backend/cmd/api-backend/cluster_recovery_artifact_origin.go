package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"time"
)

const recoveryArtifactOriginKey = "recovery_artifact_origin"
const requireConversionRecoveryArtifact = "require_recovery_artifact"

var recoveryArtifactIDPattern = regexp.MustCompile("^engine-[0-9a-f]{20}$")

func validRecoveryArtifactID(value string) bool { return recoveryArtifactIDPattern.MatchString(value) }

// Captured on the original publisher before the conversion seed and checked
// against the bound volume after it. Admission copies this value, never a
// digest supplied by the Pod being tested.
type clusterRecoveryArtifactReference struct {
	NamespaceUID   string `json:"namespace_uid"`
	PVCUID         string `json:"pvc_uid"`
	PVName         string `json:"pv_name"`
	PVUID          string `json:"pv_uid"`
	LonghornName   string `json:"longhorn_name"`
	LonghornUID    string `json:"longhorn_uid"`
	ArtifactID     string `json:"artifact_id"`
	ManifestSHA256 string `json:"manifest_sha256"`
	ManifestSize   int64  `json:"manifest_size"`
}

func (r clusterRecoveryArtifactReference) valid() bool {
	return vipScopeUUID(r.NamespaceUID) && vipScopeUUID(r.PVCUID) && vipScopeUUID(r.PVUID) && vipScopeUUID(r.LonghornUID) &&
		clusterSSHStorageName(r.PVName) && r.LonghornName == r.PVName && validRecoveryArtifactID(r.ArtifactID) &&
		validClusterSSHPreparationDigest(r.ManifestSHA256) && r.ManifestSize > 0 && r.ManifestSize <= 8192
}

func parseClusterRecoveryArtifactReference(raw []byte) (clusterRecoveryArtifactReference, error) {
	var r clusterRecoveryArtifactReference
	if len(raw) > 2048 || json.Unmarshal(raw, &r) != nil || !r.valid() {
		return clusterRecoveryArtifactReference{}, errClusterConflict
	}
	canonical, err := json.Marshal(r)
	if err != nil || !sameClusterSSHStoredJSON(raw, canonical, 0) {
		return clusterRecoveryArtifactReference{}, errClusterConflict
	}
	return r, nil
}

func (c *clusterController) conversionRecoveryArtifact(ctx context.Context) (*clusterRecoveryArtifactReference, string) {
	runner, ok := c.runner.(*kubernetesClusterStepRunner)
	if !ok || runner == nil || runner.kube == nil || runner.namespace != "borealis" {
		return nil, "conversion controller connection unavailable"
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	read := func(path string) (map[string]any, error) {
		var object clusterNativeObservationObject
		err := runner.kube.clusterSSHPrivateJSON(ctx, http.MethodGet, path, nil, &object)
		return object, err
	}
	return readConversionRecoveryArtifact(read)
}

func readConversionRecoveryArtifact(read func(string) (map[string]any, error)) (*clusterRecoveryArtifactReference, string) {
	cluster, err := read("/apis/engine.borealis.io/v1alpha1/namespaces/borealis/borealisclusters/borealis")
	identity, ok := clusterSSHStorageMetadata(cluster, "engine.borealis.io/v1alpha1", "BorealisCluster", "borealis")
	if err != nil || !ok || identity.Name != "borealis" {
		return nil, "original BorealisCluster unreadable or replaced"
	}
	annotation := clusterSSHStorageMap(clusterSSHStorageMap(cluster, "metadata"), "annotations")
	ref, err := parseClusterRecoveryArtifactReference([]byte(clusterSSHStorageText(annotation, "borealis.io/recovery-artifact")))
	if err != nil {
		return nil, "publisher seed annotation missing or invalid"
	}
	namespace, err := read("/api/v1/namespaces/borealis")
	ns, ok := clusterSSHStorageMetadata(namespace, "v1", "Namespace", "")
	if err != nil || !ok || ns.Name != "borealis" || ns.UID != ref.NamespaceUID {
		return nil, "original borealis namespace unreadable or replaced"
	}
	claim, err := read(clusterSSHStorageClaimsPath + "/" + clusterSharedArtifactPVCName)
	if err != nil {
		return nil, "original artifact PVC unreadable"
	}
	pv, err := read(clusterSSHStoragePVPrefix + ref.PVName)
	if err != nil {
		return nil, "original bound PV unreadable"
	}
	volume, err := read(clusterSSHStorageVolumePrefix + ref.LonghornName)
	bound, bindErr := clusterSSHStorageBoundVolume(claim, pv, volume)
	if err != nil || bindErr != nil || bound.Claim != clusterSharedArtifactPVCName || bound.ClaimUID != ref.PVCUID ||
		bound.PV != ref.PVName || bound.PVUID != ref.PVUID || bound.VolumeUID != ref.LonghornUID ||
		!clusterSSHStorageStrings(clusterSSHStorageMap(claim, "spec")["accessModes"], "ReadWriteMany") {
		return nil, "PVC, PV or Longhorn identity or binding differs from the original seed"
	}
	return &ref, ""
}

func recordAdmittedRecoveryArtifact(config string, details map[string]any) {
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(config), &fields) != nil {
		details["recovery_artifact_status"] = "required"
		return
	}
	if raw, present := fields[recoveryArtifactOriginKey]; present {
		details["recovery_artifact_status"] = "required"
		if ref, err := parseClusterRecoveryArtifactReference(raw); err == nil {
			details["recovery_artifact"] = ref
		}
	}
}

// A failed final read stays at verify_cluster. The existing operation loop
// repeats only read-only verification and records changes of reason once.
func (c *clusterController) recordConversionArtifactWait(ctx context.Context, tx *sql.Tx, op clusterControllerOperation, reason string, now int64) error {
	message := fmt.Sprintf("Waiting for shared Agent storage verification: %s. The controller will recheck this original seed.", reason)
	result, err := tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET error_text=$3,updated_at=$4
 WHERE id=$1 AND attempt=$2 AND kind='cluster_enable' AND state='running' AND current_step='verify_cluster'
 AND EXISTS (SELECT 1 FROM engine.cluster_state WHERE id=1 AND active_operation_id=$1)
 AND COALESCE(error_text,'')<>$3`, op.ID, op.Attempt, message, now)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 1 {
		if err := insertClusterEvent(ctx, tx, op.ID, "", "", "recovery_artifact_verification_pending", "running", message,
			map[string]any{"step": op.CurrentStep, "attempt": op.Attempt, "check": reason}, now); err != nil {
			return err
		}
	}
	if err := checkClusterAutomaticRecoveryLease(ctx, tx, c.holder); err != nil {
		return err
	}
	return tx.Commit()
}
