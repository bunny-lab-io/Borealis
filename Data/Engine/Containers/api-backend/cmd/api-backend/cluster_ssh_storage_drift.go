package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// Both observations have already passed current serving and sizing checks.
// Bind the inputs of the calculation, never its receipt, runtime metadata,
// attachment health or the identities of replaceable replica processes.
func storagePlanDifference(a, b clusterSSHStorageRequirements) string {
	if len(a.Volumes) != len(b.Volumes) {
		return "Volumes.length"
	}
	for i, x := range a.Volumes {
		y := b.Volumes[i] // ordered by unique claim, enforced by validClusterSSHServingStorage
		switch {
		case x.Claim != y.Claim || x.ClaimUID != y.ClaimUID || x.PV != y.PV || x.PVUID != y.PVUID || x.VolumeUID != y.VolumeUID:
			return fmt.Sprintf("Volumes[%d].Binding", i)
		case x.Bytes != y.Bytes:
			return fmt.Sprintf("Volumes[%d].Bytes", i)
		case x.StorageClass != y.StorageClass || x.Role != y.Role || x.Node != y.Node || x.DataLocality != y.DataLocality || x.Replicas != y.Replicas:
			return fmt.Sprintf("Volumes[%d].Placement", i)
		case x.EngineImage != y.EngineImage:
			return fmt.Sprintf("Volumes[%d].EngineImage", i)
		}
	}
	if !slices.Equal(replicaInputs(a.ReplicaImages), replicaInputs(b.ReplicaImages)) {
		return "ReplicaImages"
	}
	x, y := a.Policy, b.Policy
	if x.DefaultPath != y.DefaultPath || x.Version != y.Version || x.ReservedPercent != y.ReservedPercent || x.MinimalAvailablePercent != y.MinimalAvailablePercent || x.OverProvisioningPercent != y.OverProvisioningPercent || x.DefaultReplicas != y.DefaultReplicas || !slices.Equal(x.Classes, y.Classes) {
		return "Policy"
	}
	if !slices.Equal(a.Applications, b.Applications) || !slices.Equal(a.SiteWorkers, b.SiteWorkers) || a.WorkerPolicy != b.WorkerPolicy {
		return "ApplicationDemand"
	}
	if !slices.Equal(a.LonghornPlugin, b.LonghornPlugin) {
		return "LonghornPlugin"
	}
	switch {
	case a.PostgresImage != b.PostgresImage || a.CNPGOperatorResolved != b.CNPGOperatorResolved || a.CNPGOperatorImage != b.CNPGOperatorImage:
		return "DatabaseImages"
	case a.LonghornCSISocketPath != b.LonghornCSISocketPath || a.LonghornDriverImages != b.LonghornDriverImages || a.LonghornAttacherImage != b.LonghornAttacherImage || a.LonghornCSIImages != b.LonghornCSIImages:
		return "CSIDriver"
	case a.LonghornManagerImages != b.LonghornManagerImages || a.LonghornUIResolved != b.LonghornUIResolved || a.LonghornUIImage != b.LonghornUIImage:
		return "LonghornImages"
	case a.SnapshotControllerResolved != b.SnapshotControllerResolved || a.SnapshotControllerImage != b.SnapshotControllerImage || a.SystemUpgradeImages != b.SystemUpgradeImages || a.CertManagerImages != b.CertManagerImages:
		return "AddonImages"
	case a.KubeVIP != b.KubeVIP:
		return "KubeVIP"
	case a.LonghornInstanceManagerResources != b.LonghornInstanceManagerResources || a.LonghornManagerResources != b.LonghornManagerResources || a.LonghornPluginResources != b.LonghornPluginResources:
		return "LonghornNodeDemand"
	case a.LonghornSnapshotterResources != b.LonghornSnapshotterResources || a.LonghornResizerResources != b.LonghornResizerResources ||
		a.LonghornProvisionerResources != b.LonghornProvisionerResources || a.LonghornAttacherResources != b.LonghornAttacherResources || a.LonghornDriverResources != b.LonghornDriverResources || a.LonghornUIResources != b.LonghornUIResources:
		return "LonghornControllerDemand"
	case a.CertManagerWebhookResources != b.CertManagerWebhookResources || a.CertManagerCainjectorResources != b.CertManagerCainjectorResources || a.CertManagerResources != b.CertManagerResources:
		return "CertificateDemand"
	case a.PostgresResources != b.PostgresResources || a.CNPGOperatorResources != b.CNPGOperatorResources || a.SnapshotResources != b.SnapshotResources || a.SystemUpgradeResources != b.SystemUpgradeResources:
		return "InfrastructureDemand"
	}
	return ""
}

// The installer consumes image references per bound volume. A replacement
// replica running the same approved image does not change that input.
func replicaInputs(values []clusterSSHStorageReplicaImage) [][2]string {
	inputs := make([][2]string, 0, len(values))
	for _, v := range values {
		inputs = append(inputs, [2]string{v.VolumeUID, v.Image})
	}
	slices.SortFunc(inputs, func(a, b [2]string) int { return slices.Compare(a[:], b[:]) })
	return slices.Compact(inputs)
}

// Use only after validating the live inventory. Bind the same deployment
// inputs as storagePlanDifference. Current serving health is checked on each
// acquisition, not frozen into the replacement's capacity calculation.
func replacementStoragePlanDigest(r clusterSSHStorageRequirements) (string, error) {
	r.Volumes = slices.Clone(r.Volumes)
	for i := range r.Volumes {
		r.Volumes[i].State = ""
		r.Volumes[i].Robustness = ""
	}
	images := replicaInputs(r.ReplicaImages)
	r.ReplicaImages = nil
	return clusterSSHPreparationDigest(struct {
		Domain        string
		Requirements  clusterSSHStorageRequirements
		ReplicaImages [][2]string
	}{"replacement-storage-plan-v1", r, images})
}

type storageTraceKey struct{}
type storageTrace map[[32]byte]storageResourceTrace
type storageResourceTrace struct {
	receipt  [32]byte
	category string
	fields   map[string][32]byte
}

// Keep fixed field groups only. No object bodies, object names, labels,
// annotations, Secret data or individual field digests leave the controller.
func (t storageTrace) add(path string, receipt [32]byte, kind string, items []map[string]any) {
	if t == nil {
		return
	}
	switch kind {
	case "Node", "Pod", "Deployment", "ReplicaSet", "DaemonSet", "StatefulSet", "PersistentVolumeClaim", "PersistentVolume", "Volume", "Replica", "Cluster", "StorageClass", "ConfigMap", "Service", "InstanceManager", "EngineImage", "Setting":
	default:
		kind = "Other"
	}
	if strings.HasPrefix(path, clusterSSHInstanceNodePrefix) {
		kind = "LonghornNode"
	}
	r := storageResourceTrace{receipt: receipt, category: kind, fields: make(map[string][32]byte)}
	for i, o := range items {
		if i >= 32 {
			break
		}
		for _, key := range []string{
			"metadata.uid", "metadata.generation", "metadata.ownerReferences", "metadata.resourceVersion", "metadata.managedFields", "metadata.labels", "metadata.annotations",
			"spec.nodeName", "spec.nodeID", "spec.volumeName", "spec.volumeSize", "spec.size", "spec.numberOfReplicas", "spec.resources", "spec.replicas", "spec.instances", "spec",
			"status.state", "status.robustness", "status.currentNodeID", "status.capacity", "status.conditions", "status.diskStatus", "status.actualSize", "status.readyInstances", "status.phase", "status.containerStatuses", "status",
		} {
			group, field, nested := strings.Cut(key, ".")
			v, ok := o[group]
			if nested {
				v, ok = clusterSSHStorageMap(o, group)[field]
			}
			if !ok {
				continue
			}
			raw, err := json.Marshal(v)
			if err == nil {
				r.fields[fmt.Sprintf("[%d].%s", i, key)] = sha256.Sum256(raw)
			}
		}
	}
	t[sha256.Sum256([]byte(path))] = r
}

// Compare consecutive successful controller inventories within a single
// execution lease. This is diagnostic only. The worker compares its own
// retained snapshot and may have missed an intervening response.
type storageTraceWindow struct {
	mu   sync.Mutex
	last map[clusterSSHTargetLease]storageTrace
}

func (w *storageTraceWindow) compare(lease clusterSSHTargetLease, next storageTrace) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	prev := w.last[lease]
	if w.last == nil || prev == nil && len(w.last) >= 2 {
		w.last = make(map[clusterSSHTargetLease]storageTrace)
	}
	w.last[lease] = next
	if prev == nil {
		return ""
	}
	var changes []string
	for id, r := range next {
		old, found := prev[id]
		if found && old.receipt == r.receipt {
			continue
		}
		var paths []string
		if !found {
			paths = []string{"added"}
		} else {
			for k, d := range r.fields {
				if old.fields[k] != d {
					paths = append(paths, k)
				}
			}
			for k := range old.fields {
				if _, ok := r.fields[k]; !ok {
					paths = append(paths, k)
				}
			}
			if len(paths) == 0 {
				paths = []string{"other_receipt_fields"}
			}
		}
		slices.Sort(paths)
		changes = append(changes, fmt.Sprintf("%s/%x:%s", r.category, id[:6], strings.Join(paths[:min(12, len(paths))], ",")))
	}
	for id, r := range prev {
		if _, ok := next[id]; !ok {
			changes = append(changes, fmt.Sprintf("%s/%x:removed", r.category, id[:6]))
		}
	}
	slices.Sort(changes)
	return strings.Join(changes[:min(4, len(changes))], " ")
}
