package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/netip"
	"net/url"
	"path"
	"strings"
)

type clusterRecoveryArtifactTarget struct {
	Pod, PodUID, PodIP, ContainerID       string
	DeploymentUID, ReplicaSetUID, ImageID string
	Port                                  int
}

const maintenanceAPIOwnerPrefix = "/apis/apps/v1/namespaces/borealis/"

func maintenanceArtifactPodsPath(node string) string {
	selector := "app.kubernetes.io/name=api-backend,borealis.io/engine-node=" + node + ",borealis.io/node-workload=true,borealis.io/update-candidate=false,borealis.io/traffic-state=active"
	return "/api/v1/namespaces/borealis/pods?" + url.Values{
		"fieldSelector": {"spec.nodeName=" + node}, "labelSelector": {selector}, "limit": {"2"},
	}.Encode()
}

// Match deployment_name in reconcile-node-workloads.py, including long hostnames.
func maintenanceAPIDeploymentName(node string) string {
	return nodeWorkloadDeploymentName("api-backend", node)
}

func nodeWorkloadDeploymentName(app, node string) string {
	prefix := app + "-"
	if len(prefix)+len(node) <= 63 {
		return prefix + node
	}
	hash := sha256.Sum256([]byte(node))
	return fmt.Sprintf("%s%s-%x", prefix, node[:63-len(prefix)-9], hash[:4])
}

func readMaintenanceArtifactTarget(ctx context.Context, get func(context.Context, string, any) error, a clusterRecoveryArtifactAuthority) (clusterRecoveryArtifactTarget, error) {
	var zero clusterRecoveryArtifactTarget
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if get == nil || !a.Node.valid() || !a.clusterRecoveryArtifactReference.valid() {
		return zero, errClusterConflict
	}
	read := func(p, version, kind, ns, name, uid string) (map[string]any, error) {
		var object clusterNativeObservationObject
		err := get(ctx, p, &object)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("%s read interrupted: %w", kind, ctxErr)
		}
		if err != nil {
			return nil, fmt.Errorf("%s read failed: %w", kind, errClusterUnavailable)
		}
		// Paths and expected names come from verified authority or the native
		// controller reference. An apps/v1 ReplicaSet appends its hash to a
		// Deployment name, so it may exceed the 63-byte storage label limit.
		meta := clusterSSHStorageMap(object, "metadata")
		if object["apiVersion"] != version || object["kind"] != kind || meta["name"] != name || meta["uid"] != uid ||
			meta["deletionTimestamp"] != nil || clusterSSHStorageText(meta, "resourceVersion") == "" ||
			(ns != "" || meta["namespace"] != nil) && meta["namespace"] != ns {
			return nil, fmt.Errorf("%s identity changed: %w", kind, errClusterConflict)
		}
		return object, nil
	}
	if _, err := read("/api/v1/namespaces/kube-system", "v1", "Namespace", "", "kube-system", a.Node.KubeSystemUID); err != nil {
		return zero, err
	}
	node, err := read("/api/v1/nodes/"+a.Node.NodeName, "v1", "Node", "", a.Node.NodeName, a.Node.NodeUID)
	if err != nil {
		return zero, err
	}
	nodeStatus := clusterSSHStorageMap(node, "status")
	if a.Step == originalDrainPersisted || a.Step == survivingEdgeVerified || a.Step == originalDeferredAgentCheck {
		machine := clusterSSHStorageText(clusterSSHStorageMap(nodeStatus, "nodeInfo"), "machineID")
		if a.Original.MachineBinding(machine) != a.Original.MachineDigest {
			return zero, originalRepairCheck("returning Ubuntu installation differs from the original Engine")
		}
		meta := clusterSSHStorageMap(node, "metadata")
		if a.Step == originalDeferredAgentCheck {
			if clusterSSHStorageMap(meta, "labels")["borealis.io/application-state"] != "active" {
				return zero, originalRepairCheck("returned Engine is not active")
			}
		} else if !automaticNodeWithdrawn(meta, a.Original.Operation) {
			return zero, originalRepairCheck("original Engine placement or drain changed after startup repair and requires inspection")
		}
	}
	if !validSourceConditions(nodeStatus) || !sourceConditionTrue(nodeStatus, "Ready") {
		return zero, fmt.Errorf("original node is not ready: %w", errClusterUnavailable)
	}
	if a.Step == survivingEdgeVerified {
		if clusterSSHStorageMap(node, "spec")["unschedulable"] == true {
			return zero, originalRepairCheck("returning Engine is cordoned")
		}
		for _, raw := range anySlice(nodeStatus["conditions"]) {
			condition, _ := raw.(map[string]any)
			name := clusterSSHStorageText(condition, "type")
			if textInSet(name, "DiskPressure", "MemoryPressure", "PIDPressure") && condition["status"] != "False" {
				return zero, originalRepairCheck("returning Engine has not cleared " + name)
			}
		}
	}
	if _, err := read("/api/v1/namespaces/borealis", "v1", "Namespace", "", "borealis", a.NamespaceUID); err != nil {
		return zero, err
	}
	claim, err := read(clusterSSHStorageClaimsPath+"/"+clusterSharedArtifactPVCName, "v1", "PersistentVolumeClaim", "borealis", clusterSharedArtifactPVCName, a.PVCUID)
	if err != nil {
		return zero, err
	}
	pv, err := read(clusterSSHStoragePVPrefix+a.PVName, "v1", "PersistentVolume", "", a.PVName, a.PVUID)
	if err != nil {
		return zero, err
	}
	volume, err := read(clusterSSHStorageVolumePrefix+a.LonghornName, "longhorn.io/v1beta2", "Volume", "longhorn-system", a.LonghornName, a.LonghornUID)
	if err != nil {
		return zero, err
	}
	if !maintenanceArtifactVolumeBound(claim, pv, volume, a) {
		return zero, fmt.Errorf("original shared volume is not bound and attached: %w", errClusterConflict)
	}
	var list clusterNativeObservationObject
	err = get(ctx, maintenanceArtifactPodsPath(a.Node.NodeName), &list)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return zero, fmt.Errorf("returning API pod list interrupted: %w", ctxErr)
	}
	if err != nil {
		return zero, fmt.Errorf("returning API pod list unavailable: %w", errClusterUnavailable)
	}
	items, ok := clusterSSHStorageList(list, "Pod", "borealis", 2)
	if !ok || len(items) != 1 {
		return zero, fmt.Errorf("expected one active API pod on the returning node: %w", errClusterConflict)
	}
	pod := items[0]
	podID, _ := clusterSSHStorageMetadata(pod, "v1", "Pod", "borealis")
	deploymentName := maintenanceAPIDeploymentName(a.Node.NodeName)
	rsID, ok := maintenanceArtifactReplicaSetOwner(pod, deploymentName)
	if !ok {
		return zero, fmt.Errorf("API pod has no unique ReplicaSet owner: %w", errClusterConflict)
	}
	rs, err := read(maintenanceAPIOwnerPrefix+"replicasets/"+rsID.Name, "apps/v1", "ReplicaSet", "borealis", rsID.Name, rsID.UID)
	if err != nil {
		return zero, err
	}
	deploymentID, ok := clusterSSHLonghornUIOwner(rs, "Deployment")
	if !ok || deploymentID.Name != deploymentName {
		return zero, fmt.Errorf("ReplicaSet does not belong to the returning API deployment: %w", errClusterConflict)
	}
	deployment, err := read(maintenanceAPIOwnerPrefix+"deployments/"+deploymentID.Name, "apps/v1", "Deployment", "borealis", deploymentID.Name, deploymentID.UID)
	if err != nil {
		return zero, err
	}

	status, spec := clusterSSHStorageMap(pod, "status"), clusterSSHStorageMap(pod, "spec")
	podIP := clusterSSHStorageText(status, "podIP")
	cidr, cidrErr := netip.ParsePrefix(clusterSSHStorageText(clusterSSHStorageMap(node, "spec"), "podCIDR"))
	ip, ipErr := netip.ParseAddr(podIP)
	if !recoveryApplicationIP(podIP) || cidrErr != nil || ipErr != nil || !cidr.Addr().IsPrivate() || cidr != cidr.Masked() || !cidr.Contains(ip) || ip == cidr.Addr() || podIP == status["hostIP"] {
		return zero, fmt.Errorf("API pod address is outside its node network: %w", errClusterConflict)
	}
	containers, states := anySlice(spec["containers"]), anySlice(status["containerStatuses"])
	if len(containers) != 1 || len(states) != 1 {
		return zero, fmt.Errorf("expected one running API container: %w", errClusterConflict)
	}
	container, _ := containers[0].(map[string]any)
	runtime, _ := states[0].(map[string]any)
	image := clusterSSHStorageText(container, "image")
	imageID := clusterSSHStorageText(runtime, "imageID")
	imageDigestValid := clusterBootstrapDigestPattern.MatchString(imageID) ||
		strings.Contains(imageID, "@sha256:") && borealisOperatorImmutableImageRefPattern.MatchString(imageID)
	id := clusterSSHStorageText(runtime, "containerID")
	containerDigest, ok := strings.CutPrefix(id, "containerd://")
	if !ok || !validClusterSSHPreparationDigest(containerDigest) || !borealisOperatorImmutableImageRefPattern.MatchString(image) ||
		!imageDigestValid || len(imageID) > 512 || !maintenanceArtifactImageMatches(image, clusterSSHStorageText(runtime, "image"), imageID) {
		return zero, fmt.Errorf("API container image or runtime identity is invalid: %w", errClusterConflict)
	}
	b := clusterAutomaticRecoveryWorkloadBinding{
		Deployment: deploymentID.Name, DeploymentUID: deploymentID.UID, ReplicaSet: rsID.Name, ReplicaSetUID: rsID.UID, Pod: podID.Name, PodUID: podID.UID,
		Image: image, ImageID: imageID, ContainerID: id,
	}
	for _, o := range []map[string]any{pod, rs, deployment} {
		if !recoveryApplicationExactFields(o) {
			return zero, errClusterConflict
		}
	}
	if !recoveryApplicationCurrentRollout(deployment, rs, pod, b, "api-backend", a.Node.NodeName, clusterSSHStorageText(runtime, "image")) {
		return zero, fmt.Errorf("API pod is not ready in its current rollout: %w", errClusterConflict)
	}
	port, valid := maintenanceArtifactMountPort(spec)
	for _, owner := range []map[string]any{rs, deployment} {
		template := clusterSSHStorageMap(clusterSSHStorageMap(owner, "spec"), "template")
		want, matches := maintenanceArtifactMountPort(clusterSSHStorageMap(template, "spec"))
		if !matches || want != port {
			return zero, fmt.Errorf("API rollout changed its shared mount or HTTP port: %w", errClusterConflict)
		}
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if !valid {
		return zero, fmt.Errorf("API pod shared mount or HTTP port unavailable: %w", errClusterConflict)
	}
	return clusterRecoveryArtifactTarget{Pod: b.Pod, PodUID: b.PodUID, PodIP: podIP, ContainerID: id,
		DeploymentUID: b.DeploymentUID, ReplicaSetUID: b.ReplicaSetUID, ImageID: imageID, Port: port}, nil
}

// Kubernetes derives the ReplicaSet name from the Deployment plus the
// pod-template hash. The exact owner UID fences replacements of either.
func maintenanceArtifactReplicaSetOwner(pod map[string]any, deploymentName string) (clusterSSHStorageIdentity, bool) {
	refs := anySlice(clusterSSHStorageMap(pod, "metadata")["ownerReferences"])
	if len(refs) != 1 {
		return clusterSSHStorageIdentity{}, false
	}
	ref, _ := refs[0].(map[string]any)
	id := clusterSSHStorageIdentity{Name: clusterSSHStorageText(ref, "name"), UID: clusterSSHStorageText(ref, "uid")}
	hash, ok := strings.CutPrefix(id.Name, deploymentName+"-")
	return id, ok && len(hash) <= 10 && clusterSSHStorageNameRE.MatchString(hash) && !strings.Contains(hash, "-") &&
		ref["apiVersion"] == "apps/v1" && ref["kind"] == "ReplicaSet" && ref["controller"] == true && vipScopeUUID(id.UID)
}

func maintenanceArtifactImageMatches(template, running, imageID string) bool {
	// Containerd can display the imported release tag in status.image even
	// when Kubernetes requested a digest. Only the exact pinned ID proves it.
	if repo, _, pinned := strings.Cut(template, "@sha256:"); pinned {
		if imageID != template {
			return false
		}
		if revision, tagged := strings.CutPrefix(running, repo+":release-"); tagged {
			return clusterControllerSHARegex.MatchString(revision)
		}
	}
	if template == running {
		return true
	}
	first, _, hasPath := strings.Cut(template, "/")
	if !hasPath {
		return running == "docker.io/library/"+template
	}
	return !strings.ContainsAny(first, ".:") && first != "localhost" && running == "docker.io/"+template
}

func maintenanceArtifactVolumeBound(claim, pv, volume map[string]any, a clusterRecoveryArtifactAuthority) bool {
	cs, ps := clusterSSHStorageMap(claim, "spec"), clusterSSHStorageMap(pv, "spec")
	ref, csi := clusterSSHStorageMap(ps, "claimRef"), clusterSSHStorageMap(ps, "csi")
	vs, status := clusterSSHStorageMap(volume, "spec"), clusterSSHStorageMap(volume, "status")
	ks := clusterSSHStorageMap(status, "kubernetesStatus")
	return clusterSSHStorageMap(claim, "status")["phase"] == "Bound" && clusterSSHStorageMap(pv, "status")["phase"] == "Bound" &&
		cs["volumeName"] == a.PVName && cs["volumeMode"] == "Filesystem" && ps["volumeMode"] == "Filesystem" &&
		clusterSSHStorageStrings(cs["accessModes"], "ReadWriteMany") && clusterSSHStorageStrings(ps["accessModes"], "ReadWriteMany") &&
		ref["apiVersion"] == "v1" && ref["kind"] == "PersistentVolumeClaim" && ref["namespace"] == "borealis" && ref["name"] == clusterSharedArtifactPVCName && ref["uid"] == a.PVCUID &&
		csi["driver"] == clusterLonghornCSIDriver && csi["volumeHandle"] == a.LonghornName && vs["accessMode"] == "rwx" &&
		status["state"] == "attached" && textInSet(clusterSSHStorageText(status, "robustness"), "healthy", "degraded") && ks["namespace"] == "borealis" && ks["pvName"] == a.PVName && ks["pvcName"] == clusterSharedArtifactPVCName && ks["pvStatus"] == "Bound"
}

func maintenanceArtifactMountPort(spec map[string]any) (int, bool) {
	const volumeName = "agent-artifacts"
	foundVolume := false
	for _, raw := range anySlice(spec["volumes"]) {
		v, _ := raw.(map[string]any)
		if v["name"] == volumeName {
			if foundVolume || len(v) != 2 || clusterSSHStorageMap(v, "persistentVolumeClaim")["claimName"] != clusterSharedArtifactPVCName {
				return 0, false
			}
			foundVolume = true
		}
	}
	containers := anySlice(spec["containers"])
	if !foundVolume || len(containers) != 1 {
		return 0, false
	}
	container, _ := containers[0].(map[string]any)
	mounted := false
	for _, raw := range anySlice(container["volumeMounts"]) {
		m, _ := raw.(map[string]any)
		p := clusterSSHStorageText(m, "mountPath")
		clean := path.Clean(p)
		if clean == recoveryArtifactMount+"/"+recoveryManifestName {
			return 0, false
		}
		if m["name"] == volumeName || clean == recoveryArtifactMount {
			if mounted || p != recoveryArtifactMount || m["name"] != volumeName || !clusterNativeObservationFieldNames(m, "subPath", "subPathExpr", "mountPropagation") ||
				!clusterSSHStorageEmptyText(m["subPath"]) || !clusterSSHStorageEmptyText(m["subPathExpr"]) || (m["mountPropagation"] != nil && m["mountPropagation"] != "None") {
				return 0, false
			}
			mounted = true
		}
	}
	port := 0
	for _, raw := range anySlice(container["ports"]) {
		p, _ := raw.(map[string]any)
		if p["name"] == "http" {
			n, ok := clusterSSHStorageInteger(p["containerPort"])
			if !ok || n < 1 || n > 65535 || p["protocol"] != "TCP" || port != 0 {
				return 0, false
			}
			port = int(n)
		}
	}
	return port, mounted && port > 0
}
