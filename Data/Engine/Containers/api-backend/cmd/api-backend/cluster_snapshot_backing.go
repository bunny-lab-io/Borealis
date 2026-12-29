package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const (
	snapshotReceiptKey = "verified_recovery_point"
	recoveryBackups    = "/apis/postgresql.cnpg.io/v1/namespaces/borealis/backups/"
	recoverySnapshots  = "/apis/snapshot.storage.k8s.io/v1/namespaces/borealis/volumesnapshots/"
	recoveryContents   = "/apis/snapshot.storage.k8s.io/v1/volumesnapshotcontents/"
	recoveryLonghorn   = "/apis/longhorn.io/v1beta2/namespaces/longhorn-system/"
)

var errBackingPending = errors.New("snapshot backing temporarily unavailable")

func snapshotBoundary(op clusterControllerOperation, step string) bool {
	switch op.Kind {
	case "engine_update":
		return step == "expand_schema" || step == "finalize_schema" || strings.HasSuffix(step, ":promote_candidate")
	case "k3s_update":
		return strings.HasSuffix(step, ":apply_k3s_upgrade")
	case "node_remove":
		return step == "prepare_postgres_removal" && plannedClusterRemoval(op)
	case "postgres_switchover":
		return step == "postgres_role_change"
	}
	return false
}

// The receipt records identity, never permission to rely on an earlier Ready state.
// A retry may have a new attempt number while resuming after pre_change_snapshot.
func (r *kubernetesClusterStepRunner) recheckRecoveryPoint(ctx context.Context, op clusterControllerOperation) error {
	receipt := nestedMap(op.Payload, snapshotReceiptKey)
	attempt := coerceInt64(receipt["attempt"])
	if attempt < 1 || attempt > op.Attempt {
		return errors.New("missing original pre-change snapshot receipt")
	}
	op.Attempt = attempt
	name := clusterActionJobName(op.ID, fmt.Sprintf("attempt:%d:snapshot", attempt))
	backup, err := r.backingObject(ctx, recoveryBackups+name)
	if err != nil {
		return err
	}
	_, err = r.proveRecoveryPoint(ctx, op, backup, nil, nil, receipt)
	return err
}

func (r *kubernetesClusterStepRunner) backingObject(ctx context.Context, path string) (map[string]any, error) {
	obj, err := r.replicaStatus(ctx, path)
	if err == nil {
		return obj, nil
	}
	var apiErr *kubernetesAPIError
	if errors.As(err, &apiErr) {
		switch {
		case apiErr.StatusCode == http.StatusNotFound:
			return nil, fmt.Errorf("required recovery object missing: %s", path)
		case apiErr.StatusCode == 429 || apiErr.StatusCode >= 500:
			return nil, fmt.Errorf("%w: %s (HTTP %d)", errBackingPending, path, apiErr.StatusCode)
		default:
			return nil, fmt.Errorf("recovery object inaccessible: %s (HTTP %d)", path, apiErr.StatusCode)
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, fmt.Errorf("%w: cannot verify %s", errBackingPending, path)
}

func (r *kubernetesClusterStepRunner) proveRecoveryPoint(ctx context.Context, op clusterControllerOperation, backup, pg, snapshot, expected map[string]any) (map[string]any, error) {
	name := clusterActionJobName(op.ID, fmt.Sprintf("attempt:%d:snapshot", op.Attempt))
	meta := nestedMap(backup, "metadata")
	if !clusterUUIDRE.MatchString(op.ID) || op.Attempt < 1 || r.namespace != "borealis" || meta["name"] != name || nestedMap(meta, "labels")["borealis.io/operation-id"] != op.ID ||
		(expected != nil && expected["backup_uid"] != meta["uid"]) {
		return nil, errors.New("pre-change backup owner or identity mismatch")
	}
	var err error
	if pg == nil {
		pg, err = r.backingObject(ctx, clusterSSHStoragePostgresPath)
		if err != nil {
			return nil, err
		}
	}
	owner, ok := clusterSSHStorageMetadata(pg, "postgresql.cnpg.io/v1", "Cluster", "borealis")
	if !ok || owner.Name != "borealis-postgres" || !replicaRecoveryBackup(backup, pg, op.ID, name) {
		return nil, errors.New("invalid completed PostgreSQL backup or instance")
	}
	if snapshot == nil {
		snapshot, err = r.backingObject(ctx, recoverySnapshots+name)
		if err != nil {
			return nil, err
		}
	}
	custody := replicaCustody{Removal: op.ID, Attempt: op.Attempt, BackupUID: cleanText(meta["uid"])}
	if !custody.backupReady(pg, backup, snapshot) {
		return nil, errors.New("recovery snapshot ownership or readiness unverified")
	}
	uid := cleanText(nestedMap(snapshot, "metadata")["uid"])
	contentName := "snapcontent-" + uid
	if nestedMap(snapshot, "status")["boundVolumeSnapshotContentName"] != contentName ||
		nestedMap(snapshot, "spec")["volumeSnapshotClassName"] != "borealis-longhorn-snapshot" {
		return nil, errors.New("unexpected PostgreSQL snapshot class or binding")
	}
	content, err := r.backingObject(ctx, recoveryContents+contentName)
	if err != nil {
		return nil, err
	}
	cid, ok := clusterSSHStorageMetadata(content, "snapshot.storage.k8s.io/v1", "VolumeSnapshotContent", "")
	spec, status := nestedMap(content, "spec"), nestedMap(content, "status")
	ref := nestedMap(spec, "volumeSnapshotRef")
	if !ok || cid.Name != contentName || spec["driver"] != clusterLonghornCSIDriver || spec["volumeSnapshotClassName"] != "borealis-longhorn-snapshot" ||
		ref["name"] != name || ref["namespace"] != "borealis" || ref["uid"] != uid || ref["kind"] != "VolumeSnapshot" || ref["apiVersion"] != "snapshot.storage.k8s.io/v1" || status["readyToUse"] != true || status["error"] != nil {
		return nil, errors.New("PostgreSQL snapshot content is not bound and ready")
	}
	claimName := cleanText(nestedMap(nestedMap(snapshot, "spec"), "source")["persistentVolumeClaimName"])
	if !clusterSSHStorageName(claimName) || !strings.HasPrefix(claimName, "borealis-postgres-") {
		return nil, errors.New("unexpected snapshot source")
	}
	claim, err := r.backingObject(ctx, clusterSSHStorageClaimsPath+"/"+claimName)
	if err != nil {
		return nil, err
	}
	claimID, ok := clusterSSHStorageMetadata(claim, "v1", "PersistentVolumeClaim", "borealis")
	volume := "pvc-" + claimID.UID
	point := "snapshot-" + uid
	if !ok || claimID.Name != claimName || !clusterSSHStorageOwner(claim, owner) || nestedMap(claim, "spec")["volumeName"] != volume ||
		nestedMap(spec, "source")["volumeHandle"] != volume || status["snapshotHandle"] != "snap://"+volume+"/"+point {
		return nil, errors.New("PostgreSQL snapshot source or storage handle mismatch")
	}
	pv, err := r.backingObject(ctx, clusterSSHStoragePVPrefix+volume)
	if err != nil {
		return nil, err
	}
	vol, err := r.backingObject(ctx, clusterSSHStorageVolumePrefix+volume)
	if err != nil {
		return nil, err
	}
	binding, err := inspectClusterVolumeBinding(claim, pv, vol)
	if err != nil || binding.PV != volume || binding.StorageClass != "borealis-longhorn-local" || binding.Replicas != 1 || binding.DataLocality != "strict-local" {
		return nil, errors.New("PostgreSQL snapshot volume binding invalid")
	}
	receipt := map[string]any{
		"attempt": op.Attempt, "backup_uid": meta["uid"], "cluster_uid": owner.UID,
		"snapshot_uid": uid, "content_uid": cid.UID, "claim_uid": claimID.UID,
		"pv_uid": binding.PVUID, "volume_uid": binding.VolumeUID,
	}
	if expected != nil {
		for k, v := range receipt {
			if k != "attempt" && expected[k] != v {
				return nil, fmt.Errorf("recovery point identity changed: %s", k)
			}
		}
	}
	for retry := 0; ; retry++ {
		err = r.longhornPoint(ctx, binding, point)
		if !errors.Is(err, errBackingPending) || retry >= 2 {
			return receipt, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(retry+1) * time.Second):
		}
	}
}

func belongsToVolume(obj map[string]any, v clusterSSHStorageVolume) bool {
	refs := anySlice(nestedMap(obj, "metadata")["ownerReferences"])
	if len(refs) != 1 {
		return false
	}
	owner, _ := refs[0].(map[string]any)
	return owner["apiVersion"] == "longhorn.io/v1beta2" && owner["kind"] == "Volume" && owner["name"] == v.PV && owner["uid"] == v.VolumeUID
}

// Obtain the active engine name from the volume-scoped replica inventory, not
// a suffix convention. A completed CNPG record and both CSI Ready bits can
// survive deletion of the snapshot from the Longhorn engine.
func (r *kubernetesClusterStepRunner) longhornPoint(ctx context.Context, v clusterSSHStorageVolume, point string) error {
	snap, err := r.backingObject(ctx, recoveryLonghorn+"snapshots/"+point)
	if err != nil {
		return err
	}
	id, ok := clusterSSHStorageMetadata(snap, "longhorn.io/v1beta2", "Snapshot", "longhorn-system")
	status := nestedMap(snap, "status")
	if !ok || id.Name != point || !belongsToVolume(snap, v) || nestedMap(snap, "spec")["volume"] != v.PV || status["markRemoved"] != false {
		return errors.New("Longhorn recovery snapshot removed or misbound")
	}
	if status["readyToUse"] != true || !clusterSSHStorageEmptyText(status["error"]) {
		return fmt.Errorf("%w: Longhorn snapshot not ready", errBackingPending)
	}
	list, err := r.backingObject(ctx, clusterSSHStorageReplicasPath(v.PV))
	if err != nil {
		return err
	}
	replicas, ok := clusterSSHStorageList(list, "Replica", "longhorn-system", clusterSSHStorageReplicaLimit)
	if !ok {
		return errors.New("incomplete Longhorn backup replica inventory")
	}
	engine := ""
	for _, replica := range replicas {
		spec := nestedMap(replica, "spec")
		if !belongsToVolume(replica, v) || spec["volumeName"] != v.PV {
			return errors.New("Longhorn backup replica ownership mismatch")
		}
		if spec["active"] == false {
			continue
		}
		current := cleanText(spec["engineName"])
		if engine != "" || spec["active"] != true || !clusterSSHStorageName(current) || !strings.HasPrefix(current, v.PV+"-e-") {
			return errors.New("ambiguous Longhorn backup engine")
		}
		if nestedMap(replica, "status")["currentState"] != "running" || spec["failedAt"] != "" || cleanText(spec["healthyAt"]) == "" {
			return fmt.Errorf("%w: Longhorn backup replica unhealthy", errBackingPending)
		}
		engine = current
	}
	if engine == "" {
		return fmt.Errorf("%w: no active backup engine", errBackingPending)
	}
	obj, err := r.backingObject(ctx, recoveryLonghorn+"engines/"+engine)
	if err != nil {
		return err
	}
	id, ok = clusterSSHStorageMetadata(obj, "longhorn.io/v1beta2", "Engine", "longhorn-system")
	spec, observed := nestedMap(obj, "spec"), nestedMap(obj, "status")
	if !ok || id.Name != engine || !belongsToVolume(obj, v) || spec["volumeName"] != v.PV {
		return errors.New("Longhorn engine identity changed")
	}
	if spec["active"] != true || observed["currentState"] != "running" || observed["snapshotsError"] != "" {
		return fmt.Errorf("%w: Longhorn engine cannot confirm snapshots", errBackingPending)
	}
	points := nestedMap(observed, "snapshots")
	if points["volume-head"] == nil {
		return fmt.Errorf("%w: incomplete Longhorn snapshot inventory", errBackingPending)
	}
	current := nestedMap(points, point)
	if current["name"] != point || current["removed"] != false {
		return errors.New("recovery point missing or removed from running Longhorn engine")
	}
	return nil
}
