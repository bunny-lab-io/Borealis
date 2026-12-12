package main

import "borealis/api-backend/internal/clusterbootstrap"

// This recovery path covers the default disk before application admission.
// A scheduled replica, backing image or a second disk requires separate accounting.
type clusterSSHRecoveryDisk struct {
	NodeUID, LonghornNodeUID, UUID, Path, Filesystem string
	Reserved, Maximum, Available                     uint64
}

func clusterSSHRegisteredDisk(node map[string]any, hostname, nodeUID, targetID, longhornUID, path string, approved clusterSSHTargetStorageCapacity) (*clusterSSHRecoveryDisk, error) {
	fail := clusterbootstrap.ErrPreparationConfig
	id, ok := clusterSSHStorageMetadata(node, "longhorn.io/v1beta2", "Node", "longhorn-system")
	if !ok || id.Name != hostname || id.UID != longhornUID || !clusterUUIDRE.MatchString(nodeUID) || approved.TargetID != targetID || approved.StoragePath != path || !approved.Fits || len(approved.Budgets) != 1 || !approved.Budgets[0].Fits {
		return nil, fail
	}
	spec := clusterSSHStorageMap(node, "spec")
	disks := clusterSSHStorageMap(spec, "disks")
	status := clusterSSHStorageMap(clusterSSHStorageMap(node, "status"), "diskStatus")
	if len(disks) != 1 || len(status) != 1 || spec["allowScheduling"] != true || spec["evictionRequested"] != false {
		return nil, fail
	}
	for name := range disks {
		d := clusterSSHStorageMap(disks, name)
		s := clusterSSHStorageMap(status, name)
		dp, dok := clusterSSHStoragePath(clusterSSHStorageText(d, "path"))
		sp, sok := clusterSSHStoragePath(clusterSSHStorageText(s, "diskPath"))
		uuid := clusterSSHStorageText(s, "diskUUID")
		if !dok || !sok || dp != path || sp != path || d["diskType"] != "filesystem" || s["diskType"] != "filesystem" || d["allowScheduling"] != true || d["evictionRequested"] != false || s["diskName"] != name || !clusterUUIDRE.MatchString(uuid) || !sourceConditionTrue(s, "Ready") || !sourceConditionTrue(s, "Schedulable") {
			return nil, fail
		}
		for _, k := range []string{"scheduledReplica", "scheduledBackingImage"} {
			m := clusterSSHStorageMap(s, k)
			if m == nil || len(m) != 0 {
				return nil, fail
			}
		}
		used, uok := clusterSSHStorageInteger(s["storageScheduled"])
		reserved, rok := clusterSSHStorageInteger(d["storageReserved"])
		total, tok := clusterSSHStorageInteger(s["storageMaximum"])
		available, aok := clusterSSHStorageInteger(s["storageAvailable"])
		if !uok || used != 0 || !rok || !tok || !aok || reserved >= total || available > total {
			return nil, fail
		}
		return &clusterSSHRecoveryDisk{nodeUID, longhornUID, uuid, path, approved.Budgets[0].Filesystem, uint64(reserved), uint64(total), uint64(available)}, nil
	}
	return nil, fail
}
