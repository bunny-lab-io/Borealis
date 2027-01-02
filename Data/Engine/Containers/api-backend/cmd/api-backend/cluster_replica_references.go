package main

import (
	"context"
	"errors"
	"fmt"
)

// Kubernetes PVC protection covers existing Pod consumers. Also reject
// queued work, clone sources, pending snapshots, and either attachment layer.
func (v replicaCustody) referenced(kind string, item map[string]any) bool {
	spec := clusterSSHStorageMap(item, "spec")
	if len(spec) == 0 {
		return true
	}
	switch kind {
	case "VolumeAttachment":
		// An outstanding CSI request is a reference even when attached=false.
		// Inline or unreadable sources cannot prove absence of the retained handle.
		source := clusterSSHStorageMap(spec, "source")
		name := clusterSSHStorageText(source, "persistentVolumeName")
		return !clusterSSHStorageName(name) || name == v.Volume.PV || source["inlineVolumeSpec"] != nil
	case "VolumeSnapshot":
		source := clusterSSHStorageMap(spec, "source")
		name := clusterSSHStorageText(source, "persistentVolumeClaimName")
		if name == "" {
			return source["persistentVolumeClaimName"] != nil || !clusterSSHStorageName(clusterSSHStorageText(source, "volumeSnapshotContentName"))
		}
		return !clusterSSHStorageName(name) || source["volumeSnapshotContentName"] != nil || name == v.Volume.Claim && nestedMap(item, "status")["readyToUse"] != true
	case "PersistentVolumeClaim":
		for _, key := range []string{"dataSource", "dataSourceRef"} {
			if spec[key] == nil {
				continue
			}
			ref := clusterSSHStorageMap(spec, key)
			if clusterSSHStorageText(ref, "kind") == "" || clusterSSHStorageText(ref, "name") == "" {
				return true
			}
			if ref["kind"] == "PersistentVolumeClaim" && ref["name"] == v.Volume.Claim {
				return true
			}
		}
		return false
	case "Job", "Deployment":
		spec = nestedMap(nestedMap(spec, "template"), "spec")
	case "Pod":
	default:
		return true
	}
	if len(anySlice(spec["containers"])) == 0 {
		return true
	}
	volumes, ok := spec["volumes"].([]any)
	if !ok && spec["volumes"] != nil {
		return true
	}
	for _, raw := range volumes {
		volume, ok := raw.(map[string]any)
		if !ok || len(volume) == 0 {
			return true
		}
		if volume["persistentVolumeClaim"] == nil {
			continue
		}
		name := clusterSSHStorageText(clusterSSHStorageMap(volume, "persistentVolumeClaim"), "claimName")
		if !clusterSSHStorageName(name) || name == v.Volume.Claim {
			return true
		}
	}
	return false
}

func (v replicaCustody) noTickets(obj map[string]any) bool {
	id, ok := clusterSSHStorageMetadata(obj, "longhorn.io/v1beta2", "VolumeAttachment", "longhorn-system")
	refs := anySlice(nestedMap(obj, "metadata")["ownerReferences"])
	spec, status := nestedMap(obj, "spec"), nestedMap(obj, "status")
	tickets, hasTickets := spec["attachmentTickets"].(map[string]any)
	results, hasStatus := status["attachmentTicketStatuses"].(map[string]any)
	if !ok || id.Name != v.Volume.PV || len(refs) != 1 || spec["volume"] != v.Volume.PV || !hasTickets || len(tickets) != 0 || !hasStatus || len(results) != 0 {
		return false
	}
	owner, _ := refs[0].(map[string]any)
	return owner["apiVersion"] == "longhorn.io/v1beta2" && owner["kind"] == "Volume" && owner["name"] == id.Name && owner["uid"] == v.Volume.VolumeUID
}

func (v replicaCustody) backupReady(pg, backup, snapshot map[string]any) bool {
	name := clusterActionJobName(v.Removal, fmt.Sprintf("attempt:%d:snapshot", v.Attempt))
	if !replicaRecoveryBackup(backup, pg, v.Removal, name) || nestedMap(backup, "metadata")["uid"] != v.BackupUID {
		return false
	}
	id, ok := clusterSSHStorageMetadata(snapshot, "snapshot.storage.k8s.io/v1", "VolumeSnapshot", "borealis")
	meta, status := nestedMap(snapshot, "metadata"), nestedMap(snapshot, "status")
	refs := anySlice(meta["ownerReferences"])
	if !ok || id.Name != name || len(refs) != 1 || status["readyToUse"] != true || status["error"] != nil || !clusterSSHStorageName(cleanText(status["boundVolumeSnapshotContentName"])) {
		return false
	}
	ref, _ := refs[0].(map[string]any)
	return ref["apiVersion"] == "postgresql.cnpg.io/v1" && ref["kind"] == "Backup" && ref["name"] == name && ref["uid"] == v.BackupUID && ref["controller"] == true &&
		nestedMap(nestedMap(snapshot, "spec"), "source")["persistentVolumeClaimName"] == nestedMap(nestedMap(backup, "status"), "instanceID")["podName"]
}

func (r *kubernetesClusterStepRunner) unreferencedReplica(ctx context.Context, v replicaCustody, pg map[string]any) error {
	if !v.valid() {
		return errClusterConflict
	}
	name := clusterActionJobName(v.Removal, fmt.Sprintf("attempt:%d:snapshot", v.Attempt))
	backup, err := r.removalObject(ctx, "/apis/postgresql.cnpg.io/v1/namespaces/borealis/backups/"+name)
	if err != nil {
		return fmt.Errorf("read retirement backup: %w", err)
	}
	snapshotReady := false
	for _, q := range []struct{ kind, version, path string }{
		{"VolumeSnapshot", "snapshot.storage.k8s.io/v1", "/apis/snapshot.storage.k8s.io/v1/namespaces/borealis/volumesnapshots"},
		{"PersistentVolumeClaim", "v1", clusterSSHStorageClaimsPath},
		{"Deployment", "apps/v1", "/apis/apps/v1/namespaces/borealis/deployments"},
		{"Job", "batch/v1", "/apis/batch/v1/namespaces/borealis/jobs"},
		{"Pod", "v1", "/api/v1/namespaces/borealis/pods"},
		{"VolumeAttachment", "storage.k8s.io/v1", "/apis/storage.k8s.io/v1/volumeattachments"},
	} {
		list, err := r.removalObject(ctx, q.path+"?limit=512")
		if err != nil {
			return fmt.Errorf("read retired replica %s references: %w", q.kind, err)
		}
		items, ok := clusterSSHTypedListItems(list, q.version, q.kind, 512)
		if !ok || clusterSSHStorageText(clusterSSHStorageMap(list, "metadata"), "resourceVersion") == "" {
			return fmt.Errorf("incomplete %s inventory for retired replica", q.kind)
		}
		seen := map[string]bool{}
		for _, item := range items {
			meta := clusterSSHStorageMap(item, "metadata")
			resource := clusterSSHStorageText(meta, "name")
			if resource == "" || seen[resource] || clusterSSHStorageText(meta, "uid") == "" {
				return fmt.Errorf("ambiguous %s inventory", q.kind)
			}
			seen[resource] = true
			if q.kind == "PersistentVolumeClaim" && resource == v.Volume.Claim && meta["uid"] != v.Volume.ClaimUID {
				return errClusterConflict
			}
			if q.kind != "VolumeAttachment" && nestedMap(item, "metadata")["namespace"] != "borealis" {
				return errClusterConflict
			}
			if v.referenced(q.kind, item) {
				return fmt.Errorf("retired PostgreSQL claim %s still referenced by %s", v.Volume.Claim, q.kind)
			}
			if q.kind == "VolumeSnapshot" && v.backupReady(pg, backup, item) {
				if _, err = r.proveRecoveryPoint(ctx, clusterControllerOperation{ID: v.Removal, Attempt: v.Attempt}, backup, pg, item, nil); err != nil {
					return fmt.Errorf("retirement recovery point: %w", err)
				}
				snapshotReady = true
			}
		}
		if q.kind == "PersistentVolumeClaim" || q.kind == "Pod" {
			for _, instance := range anySlice(nestedMap(pg, "status")["instanceNames"]) {
				if !seen[cleanText(instance)] {
					return fmt.Errorf("survivors absent from %s inventory", q.kind)
				}
			}
			if q.kind == "PersistentVolumeClaim" && !seen[v.Volume.Claim] {
				return errors.New("missing retired claim in inventory")
			}
		}
		if q.kind == "VolumeSnapshot" && !snapshotReady {
			return errors.New("retirement backup or ready survivor snapshot unavailable")
		}
	}
	attachment, err := r.removalObject(ctx, "/apis/longhorn.io/v1beta2/namespaces/longhorn-system/volumeattachments/"+v.Volume.PV)
	if err != nil {
		return fmt.Errorf("read retired replica attachment tickets: %w", err)
	}
	if !v.noTickets(attachment) {
		return errors.New("retired Longhorn attachment has pending tickets or uncertain ownership")
	}
	return nil
}
