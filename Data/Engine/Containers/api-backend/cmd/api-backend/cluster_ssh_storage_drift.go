package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
)

// Requirements are typed broker values. Only compiled field names and indices
// can enter a checkpoint, never a map key or a value supplied by Kubernetes.
func storageRequirementChange(a, b reflect.Value) string {
	switch a.Kind() {
	case reflect.Struct:
		for i := 0; i < a.NumField(); i++ {
			if a.Field(i).CanInterface() && !reflect.DeepEqual(a.Field(i).Interface(), b.Field(i).Interface()) {
				return "." + a.Type().Field(i).Name + storageRequirementChange(a.Field(i), b.Field(i))
			}
		}
	case reflect.Slice:
		if a.Len() != b.Len() {
			return ".length"
		}
		for i := 0; i < a.Len(); i++ {
			if !reflect.DeepEqual(a.Index(i).Interface(), b.Index(i).Interface()) {
				return fmt.Sprintf("[%d]", i) + storageRequirementChange(a.Index(i), b.Index(i))
			}
		}
	}
	return ""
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
