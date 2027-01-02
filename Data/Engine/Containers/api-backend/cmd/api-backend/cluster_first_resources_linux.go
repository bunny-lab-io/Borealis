//go:build borealis_c2 && !borealis_initial_db

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"os/exec"
	"strings"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

type firstResources struct {
	Cluster      json.RawMessage
	Operand      string
	Dependencies []map[string]any
	Deployments  map[string]map[string]any
}

// The only input comes from the image inventory verified against the original
// private generation and the exclusively held first-host allocation.
func renderFirstHost(ctx context.Context, s clusterbootstrap.FirstHostSample, images map[string]string, p clusterbootstrap.InitialReceipt) (firstResources, error) {
	var resources firstResources
	workloads := !p.Reached(initialWireGuard) || p.Reached(bootstrapRecordCR)
	request := map[string]any{"Revision": s.Intent.Seed.SourceSHA, "Release": s.Intent.Release, "Installation": s.Intent.Seed.ClusterID,
		"Node": s.Node.Hostname, "Address": s.Node.Address, "K3s": s.Node.K3sVersion, "Images": images, "Workloads": workloads, "Sealed": p.Reached(bootstrapSeal)}
	raw, err := json.Marshal(request)
	if err != nil {
		return firstResources{}, errInitialNative
	}
	child := exec.CommandContext(ctx, "/usr/bin/python3", "-I", "-B", "/opt/Borealis/Data/Engine/K3s/cluster/render-first-host.py")
	child.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
	child.Stdin = bytes.NewReader(raw)
	child.Stderr = io.Discard
	data, err := child.Output()
	defer clear(data)
	if err != nil || len(data) > 4<<20 {
		return firstResources{}, errInitialNative
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	if decoder.Decode(&resources) != nil || decoder.Decode(&struct{}{}) != io.EOF ||
		len(resources.Dependencies) < 2 || workloads && len(resources.Deployments) != len(permanentRoles)+1 {
		return firstResources{}, errInitialNative
	}
	if workloads && !resources.boundWorkloads(s.Node.Hostname, s.Intent.Seed, images, s.Node.Address) {
		return firstResources{}, errInitialNative
	}
	return resources, ctx.Err()
}

// Verify installed templates against the existing runtime selectors before
// creating anything. This does not confer authority to launch other roles.
func (d firstResources) boundWorkloads(node string, s installationSeed, images map[string]string, ip string) bool {
	for _, role := range append(permanentRoles[:len(permanentRoles):len(permanentRoles)], initialControllerRole) {
		dep := d.Deployments[role]
		template := nestedMap(nestedMap(dep, "spec"), "template")
		meta := nestedMap(dep, "metadata")
		key := role
		if role == initialControllerRole {
			key = "api-backend"
		}
		if dep["kind"] != "Deployment" || dep["apiVersion"] != "apps/v1" || meta["namespace"] != "borealis" || meta["name"] != nodeWorkloadDeploymentName(role, node) ||
			!sourceCount(nestedMap(dep, "spec")["replicas"], 1) || !recoveryApplicationContainer(nestedMap(template, "spec"), role, images[key]) {
			return false
		}
		for _, m := range []map[string]any{meta, nestedMap(template, "metadata")} {
			if !recoveryApplicationLabels(nestedMap(m, "labels"), role, node) || nestedMap(m, "annotations")["borealis.io/revision"] != s.SourceSHA {
				return false
			}
		}
	}
	raw, err := json.Marshal(d.Deployments["borealis-operator"])
	return err == nil && initialDirectEdge(raw, s.ClusterID, ip)
}

type firstObject struct {
	clusterNativeObservationObject
	prefix, plural, group string
	missing               bool
}

func (o *firstObject) readMissing(path string, body io.Reader) error {
	missing, err := originalResourceMissing(path, o.prefix, o.plural, o.group, body)
	o.missing = missing
	return err
}

func (o firstObject) read(ctx context.Context, k *kubernetesAPIClient, name string) (map[string]any, error) {
	if k.clusterSSHPrivateJSON(ctx, http.MethodGet, o.prefix+name, nil, &o) != nil || o.missing != (o.clusterNativeObservationObject == nil) {
		return nil, errInitialNative
	}
	return o.clusterNativeObservationObject, ctx.Err()
}

// Limit the release renderer to the original namespace and existing launcher
// responsibilities. No caller-provided manifest, identity, URL, patch or
// arbitrary resource kind can cross this boundary.
func firstTarget(obj map[string]any, node string) (firstObject, string, error) {
	meta := clusterSSHStorageMap(obj, "metadata")
	name := clusterSSHStorageText(meta, "name")
	ns := "borealis"
	v, plural := "v1", ""
	switch obj["kind"] {
	case "StorageClass":
		ns, v = "", "storage.k8s.io/v1"
		if name == "borealis-longhorn-local" {
			plural = "storageclasses"
		}
	case "VolumeSnapshotClass":
		ns, v = "", "snapshot.storage.k8s.io/v1"
		if name == "borealis-longhorn-snapshot" {
			plural = "volumesnapshotclasses"
		}
	case "ScheduledBackup":
		v = "postgresql.cnpg.io/v1"
		if name == "borealis-postgres-daily" {
			plural = "scheduledbackups"
		}
	case "Secret":
		if textInSet(name, "borealis-api-backend-runtime-env", "borealis-operator-auth", "borealis-site-worker-runtime-env", "borealis-job-scheduler-runtime-env", "borealis-wireguard-tunnel-runtime-env", "borealis-traefik-edge-runtime-env") && obj["type"] == "Opaque" && len(clusterSSHStorageMap(obj, "data")) != 0 && clusterSSHStorageMap(obj, "data")["BOREALIS_DATABASE_URL"] == nil {
			plural = "secrets"
		}
	case "Service":
		if textInSet(name, "api-backend", "webui-frontend", "remote-desktop-guacd", "borealis-operator", "borealis-cluster-source") {
			plural = "services"
		}
	case "ServiceAccount":
		if name == "borealis-operator" {
			plural = "serviceaccounts"
		}
	case "Role", "RoleBinding":
		v = "rbac.authorization.k8s.io/v1"
		if name == "borealis-operator-controller" {
			plural = strings.ToLower(clusterSSHStorageText(obj, "kind")) + "s"
		}
	case "Deployment":
		v = "apps/v1"
		if name == nodeWorkloadDeploymentName(initialControllerRole, node) {
			plural = "deployments"
		}
	}
	if plural == "" || obj["apiVersion"] != v || clusterSSHStorageText(meta, "namespace") != ns || meta["uid"] != nil || meta["ownerReferences"] != nil || meta["resourceVersion"] != nil || obj["status"] != nil {
		return firstObject{}, "", errInitialNative
	}
	group, prefix := "", "/api/v1/"
	if g, _, ok := strings.Cut(v, "/"); ok {
		group, prefix = g, "/apis/"+v+"/"
	}
	if ns != "" {
		prefix += "namespaces/" + ns + "/"
	}
	return firstObject{prefix: prefix + plural + "/", plural: plural, group: group}, name, nil
}

func firstBoundContent(have, want map[string]any, owner string) (clusterSSHStorageIdentity, bool) {
	meta := clusterSSHStorageMap(want, "metadata")
	actual := clusterSSHStorageMap(have, "metadata")
	id, ok := clusterSSHStorageMetadata(have, clusterSSHStorageText(want, "apiVersion"), clusterSSHStorageText(want, "kind"), clusterSSHStorageText(meta, "namespace"))
	if !ok || id.Name != meta["name"] || clusterSSHStorageMap(actual, "annotations")[initialOwnerAnnotation] != owner || !clusterSSHStorageEmptyList(actual["ownerReferences"]) {
		return id, false
	}
	for key, value := range want {
		switch key {
		case "metadata":
			for key, v := range clusterSSHStorageMap(meta, "annotations") {
				if clusterSSHStorageMap(actual, "annotations")[key] != v {
					return id, false
				}
			}
			for label, v := range clusterSSHStorageMap(meta, "labels") {
				if clusterSSHStorageMap(actual, "labels")[label] != v {
					return id, false
				}
			}
		case "spec":
			spec := clusterSSHStorageMap(have, "spec")
			switch want["kind"] {
			case "Deployment":
				// Pod, ReplicaSet, controller ownership and live placement
				// are separately checked before binding and sealing.
				expected := clusterSSHStorageMap(want, "spec")
				if !sourceJSONEqual(spec["selector"], expected["selector"]) || !sourceCount(spec["replicas"], 1) ||
					!firstControllerSpec(clusterSSHStorageMap(clusterSSHStorageMap(spec, "template"), "spec"), clusterSSHStorageMap(clusterSSHStorageMap(expected, "template"), "spec")) {
					return id, false
				}
			case "Service":
				expected := clusterSSHStorageMap(want, "spec")
				if spec["type"] != "ClusterIP" || !sourceJSONEqual(spec["selector"], expected["selector"]) ||
					spec["externalName"] != nil || !clusterSSHStorageEmptyList(spec["externalIPs"]) || expected["clusterIP"] == "None" && spec["clusterIP"] != "None" {
					return id, false
				}
				ports := anySlice(spec["ports"])
				declared := anySlice(expected["ports"])
				if len(ports) != len(declared) || len(ports) == 0 {
					return id, false
				}
				for i, port := range ports {
					actual, _ := port.(map[string]any)
					want, _ := declared[i].(map[string]any)
					if actual["protocol"] != "TCP" || actual["name"] != want["name"] || actual["port"] != want["port"] || actual["targetPort"] != want["targetPort"] {
						return id, false
					}
				}
			case "ScheduledBackup":
				for field, w := range clusterSSHStorageMap(want, "spec") {
					if !sourceJSONEqual(spec[field], w) {
						return id, false
					}
				}
			default:
				return id, false
			}
		default:
			if !sourceJSONEqual(have[key], value) {
				return id, false
			}
		}
	}
	return id, true
}

func firstControllerSpec(actual, want map[string]any) bool {
	if actual["serviceAccountName"] != initialControllerRole || actual["automountServiceAccountToken"] != true ||
		!clusterSSHStorageEmptyList(actual["initContainers"]) || actual["hostNetwork"] == true || actual["hostPID"] == true || actual["hostIPC"] == true {
		return false
	}
	return firstContainerSpec(actual, want) && sourceJSONEqual(actual["securityContext"], want["securityContext"]) && sourceJSONEqual(actual["volumes"], want["volumes"]) && sourceJSONEqual(actual["affinity"], want["affinity"])
}

// A Pod admission decision can differ from its verified Deployment. Compare
// the running process with the release recipe, accounting only for the bound
// node, the default service links setting and Kubernetes' projected token.
func firstControllerPod(actual, want map[string]any, node string) bool {
	containers := anySlice(actual["containers"])
	if len(containers) != 1 || node == "" || actual["nodeName"] != node {
		return false
	}
	c, ok := containers[0].(map[string]any)
	base := len(anySlice(want["volumes"]))
	if !ok || len(anySlice(actual["volumes"])) != base+1 {
		return false
	}
	mounts, volumes, ok := clusterSSHServiceAccountMounts(c["volumeMounts"], actual["volumes"], base, true)
	if !ok {
		return false
	}
	pod, container := maps.Clone(actual), maps.Clone(c)
	delete(pod, "nodeName")
	if pod["enableServiceLinks"] == true && want["enableServiceLinks"] == nil {
		delete(pod, "enableServiceLinks")
	}
	container["volumeMounts"] = mounts
	pod["volumes"], pod["containers"] = volumes, []any{container}
	return postSealPodSpec(pod, want, initialControllerRole)
}

func firstContainerSpec(actual, want map[string]any) bool {
	ca, cw := anySlice(actual["containers"]), anySlice(want["containers"])
	if len(ca) != 1 || len(cw) != 1 {
		return false
	}
	c, _ := ca[0].(map[string]any)
	w, _ := cw[0].(map[string]any)
	for _, key := range []string{"name", "command", "args", "image", "imagePullPolicy", "envFrom", "securityContext", "volumeMounts", "lifecycle"} {
		if !sourceJSONEqual(c[key], w[key]) {
			return false
		}
	}
	declared, got := anySlice(w["env"]), anySlice(c["env"])
	if len(declared) != len(got) {
		return false
	}
	for i, x := range got {
		have, _ := x.(map[string]any)
		expected, _ := declared[i].(map[string]any)
		field := clusterSSHStorageMap(clusterSSHStorageMap(have, "valueFrom"), "fieldRef")
		// EnvVar.value is omitempty. An explicit empty VIP in the recipe
		// remains a named empty literal. Never accept a missing variable
		// or an alternate source as that literal.
		if expected["value"] == "" && len(expected) == 2 && len(have) == 1 && have["name"] == expected["name"] {
			continue
		}
		if field != nil && len(have) == 2 && len(nestedMap(have, "valueFrom")) == 1 && len(field) == 2 && field["apiVersion"] == "v1" && clusterSSHStorageMap(clusterSSHStorageMap(expected, "valueFrom"), "fieldRef")["apiVersion"] == nil {
			field = map[string]any{"fieldPath": field["fieldPath"]}
			have = map[string]any{"name": have["name"], "valueFrom": map[string]any{"fieldRef": field}}
		}
		if !sourceJSONEqual(have, expected) {
			return false
		}
	}
	return true
}

func firstEnsure(ctx context.Context, k *kubernetesAPIClient, obj map[string]any, node, owner string, create bool, guard func(context.Context) error) (map[string]any, error) {
	target, name, err := firstTarget(obj, node)
	if err != nil || !clusterBootstrapDigestPattern.MatchString(owner) {
		return nil, errInitialNative
	}
	have, err := target.read(ctx, k, name)
	if err != nil {
		return nil, err
	}
	var uid string
	if have == nil {
		if !create || guard(ctx) != nil {
			return nil, errInitialNative
		}
		meta := clusterSSHStorageMap(obj, "metadata")
		if meta["annotations"] == nil {
			meta["annotations"] = map[string]any{}
		}
		clusterSSHStorageMap(meta, "annotations")[initialOwnerAnnotation] = owner
		var reply clusterNativeObservationObject
		if k.clusterSSHPrivateJSON(ctx, http.MethodPost, strings.TrimSuffix(target.prefix, "/")+"?fieldValidation=Strict", obj, &reply) == nil {
			id, ok := firstBoundContent(reply, obj, owner)
			if !ok {
				return nil, clusterbootstrap.ErrMutationUnknown
			}
			uid = id.UID
		}
		have, err = target.read(ctx, k, name)
		if err != nil || have == nil {
			return nil, clusterbootstrap.ErrMutationUnknown
		}
	}
	id, ok := firstBoundContent(have, obj, owner)
	if !ok || uid != "" && id.UID != uid {
		return nil, errInitialNative
	}
	return have, guard(ctx)
}

func (d firstResources) prepare(ctx context.Context, k *kubernetesAPIClient, p clusterbootstrap.InitialReceipt, m topologyMember, owner string, guard func(context.Context) error) error {
	if err := firstHostLabels(ctx, k, m, !p.Reached(initialWireGuard), guard); err != nil {
		return errors.Join(err, clusterbootstrap.FirstLabels)
	}
	return d.ensureDependencies(ctx, k, p, m.Name, owner, guard)
}

// The authenticated operator clients consume a numeric Service address. Bind
// both projections to the same independently verified allocation, including
// after a lost create response. Never edit or reread the host environment.
func (d firstResources) ensureDependencies(ctx context.Context, k *kubernetesAPIClient, p clusterbootstrap.InitialReceipt, node, owner string, guard func(context.Context) error) error {
	const key = "BOREALIS_OPERATOR_BASE_URL"
	var operatorURL string
	seen := map[string]bool{}
	for _, obj := range d.Dependencies {
		kind := clusterSSHStorageText(obj, "kind")
		id := kind + "/" + clusterSSHStorageText(clusterSSHStorageMap(obj, "metadata"), "name")
		if seen[id] || kind == "Deployment" {
			return errInitialNative
		}
		seen[id] = true
		if kind == "ScheduledBackup" && !p.Reached(bootstrapRecordCR) {
			continue
		}
		if id == "Secret/borealis-api-backend-runtime-env" || id == "Secret/borealis-job-scheduler-runtime-env" {
			data := clusterSSHStorageMap(obj, "data")
			if operatorURL == "" || data[key] != "" {
				return errInitialNative
			}
			obj = maps.Clone(obj)
			obj["data"] = maps.Clone(data)
			clusterSSHStorageMap(obj, "data")[key] = operatorURL
		}
		create := !p.Reached(initialWireGuard) || kind == "ScheduledBackup" && !p.Reached(initialController)
		have, err := firstEnsure(ctx, k, obj, node, owner, create, guard)
		if err != nil {
			return err
		}
		if id == "Service/borealis-operator" {
			spec := clusterSSHStorageMap(have, "spec")
			ip, _ := spec["clusterIP"].(string)
			ports := anySlice(spec["ports"])
			if !recoveryApplicationIP(ip) || !sourceJSONEqual(spec["clusterIPs"], []string{ip}) || len(ports) != 1 {
				return errInitialNative
			}
			port, _ := ports[0].(map[string]any)
			if !sourceCount(port["port"], 8088) || port["targetPort"] != "http" {
				return errInitialNative
			}
			operatorURL = base64.StdEncoding.EncodeToString([]byte("http://" + ip + ":8088"))
		}
	}
	required := 2
	if !p.Reached(initialWireGuard) || p.Reached(bootstrapRecordCR) {
		required = 17
	}
	if len(seen) != required {
		return errInitialNative
	}
	return nil
}

// Before selecting the initial server key and again before sealing, bind
// the shared artifact claim to its exact allocation, UID, CSI handle and
// backing volume. No application may be consuming it at either boundary.
func firstArtifactStorage(get initialGet, allocation string) error {
	return initialArtifactBinding(get, allocation, "")
}

// A claimed controller may observe the original local RWX mount while
// its API is serving. The pre-seal installer still requires full detachment.
func initialArtifactBinding(get initialGet, allocation, node string) error {
	claim, err := get(clusterSSHStorageClaimsPath + "/" + clusterSharedArtifactPVCName)
	spec := clusterSSHStorageMap(claim, "spec")
	meta := clusterSSHStorageMap(claim, "metadata")
	name := clusterSSHStorageText(spec, "volumeName")
	if err != nil || !clusterBootstrapDigestPattern.MatchString(allocation) || clusterSSHStorageMap(meta, "annotations")[initialOwnerAnnotation] != allocation ||
		!clusterSSHStorageEmptyList(meta["ownerReferences"]) || !clusterSSHStorageName(name) || spec["dataSource"] != nil || spec["dataSourceRef"] != nil {
		return errInitialNative
	}
	pv, err := get(clusterSSHStoragePVPrefix + name)
	if err != nil || clusterSSHStorageMap(pv, "spec")["persistentVolumeReclaimPolicy"] != "Delete" {
		return errInitialNative
	}
	obj, err := get(clusterSSHStorageVolumePrefix + name)
	if err != nil {
		return errInitialNative
	}
	s := clusterSSHStorageMap(obj, "spec")
	st := clusterSSHStorageMap(obj, "status")
	vs := clusterSSHStorageMap(st, "kubernetesStatus")
	if !clusterSSHStorageEmptyText(s["fromBackup"]) || s["accessMode"] != "rwx" {
		return errInitialNative
	}
	if st["state"] == "creating" || st["state"] == "detaching" || vs["pvStatus"] == nil {
		return errInitialProvisioning
	}
	v, err := inspectClusterVolumeBinding(claim, pv, obj)
	if err != nil || v.Claim != clusterSharedArtifactPVCName || v.StorageClass != "borealis-longhorn" || v.Bytes != 4<<30 || v.Replicas != 1 ||
		v.DataLocality != "disabled" || !textInSet(v.Robustness, "unknown", "healthy") {
		return errInitialNative
	}
	if v.State == "detached" && clusterSSHStorageEmptyText(s["nodeID"]) && clusterSSHStorageEmptyText(st["currentNodeID"]) && clusterSSHStorageEmptyList(vs["workloadsStatus"]) {
		return nil
	}
	if node == "" || v.State != "attached" || v.Robustness != "healthy" || s["nodeID"] != node || st["currentNodeID"] != node {
		return errInitialNative
	}
	// Longhorn may still be updating the consumer list. Corroborate the
	// assigned Pod against the same API ReplicaSet checked by placement.
	consumers := anySlice(vs["workloadsStatus"])
	if len(consumers) != 1 {
		return errInitialProvisioning
	}
	w, _ := consumers[0].(map[string]any)
	pod := clusterSSHStorageText(w, "podName")
	if !clusterSSHStorageName(pod) || w["workloadType"] != "ReplicaSet" {
		return errInitialNative
	}
	active, err := get("/api/v1/namespaces/borealis/pods/" + pod)
	rs, owned := maintenanceArtifactReplicaSetOwner(active, nodeWorkloadDeploymentName("api-backend", node))
	id, valid := clusterSSHStorageMetadata(active, "v1", "Pod", "borealis")
	if err != nil || !owned || !valid || id.Name != pod || w["workloadName"] != rs.Name ||
		nestedMap(active, "spec")["nodeName"] != node || initialCompletedPod(active) {
		return errInitialNative
	}
	return nil
}

func firstHostLabels(ctx context.Context, k *kubernetesAPIClient, m topologyMember, create bool, guard func(context.Context) error) error {
	path := "/api/v1/nodes/" + m.Name
	obj, err := initialKubeReader(ctx, k)(path)
	if err != nil {
		return err
	}
	required := map[string]string{"borealis.io/engine-node": "true", "borealis.io/application-state": "active", "borealis.io/control-plane-eligible": "true", "borealis.io/edge-eligible": "true", "borealis.io/scheduler-eligible": "true", "borealis.io/postgres-primary-eligible": "true"}
	for attempt := 0; attempt < 2; attempt++ {
		id, ok := clusterSSHStorageMetadata(obj, "v1", "Node", "")
		labels := clusterSSHStorageMap(clusterSSHStorageMap(obj, "metadata"), "labels")
		if !ok || id.Name != m.Name || id.UID != m.UID || labels["kubernetes.io/hostname"] != m.Name ||
			clusterSSHStorageMap(obj, "spec")["unschedulable"] == true || !validSourceConditions(clusterSSHStorageMap(obj, "status")) || !sourceConditionTrue(clusterSSHStorageMap(obj, "status"), "Ready") ||
			clusterSSHStorageMap(clusterSSHStorageMap(obj, "status"), "nodeInfo")["machineID"] != m.MachineID {
			return errInitialNative
		}
		missing := map[string]string{}
		for key, v := range required {
			if actual, present := labels[key]; !present {
				missing[key] = v
			} else if actual != v {
				return errInitialNative
			}
		}
		if len(missing) == 0 {
			return nil
		}
		if !create || attempt != 0 || guard(ctx) != nil {
			return errInitialNative
		}
		patch := map[string]any{"metadata": map[string]any{"uid": id.UID, "resourceVersion": id.Revision, "labels": missing}}
		var reply clusterNativeObservationObject
		_ = k.clusterSSHPrivateJSON(ctx, http.MethodPatch, path, patch, &reply)
		obj, err = initialKubeReader(ctx, k)(path)
		if err != nil {
			return clusterbootstrap.ErrMutationUnknown
		}
	}
	return clusterbootstrap.ErrMutationUnknown
}

func (d firstResources) controller(ctx context.Context, k *kubernetesAPIClient, p clusterbootstrap.InitialReceipt, m topologyMember, owner string, images map[string]string, r *initialRead) error {
	r.Controller = bootstrapObject{Read: observationAbsent}
	get := initialKubeReader(ctx, k)
	deps, err := get.byRole(maintenanceAPIOwnerPrefix+"deployments", "apps/v1", "Deployment", "app.kubernetes.io/name", append([]string{initialControllerRole}, permanentRoles[:]...))
	if err != nil {
		return err
	}
	if len(deps) == 0 {
		if p.Reached(initialBindController) {
			return errInitialNative
		}
		return nil
	}
	expected := d.Deployments[initialControllerRole]
	dep := deps[initialControllerRole]
	id, ok := firstBoundContent(dep, expected, owner)
	if len(deps) != 1 || !ok || !p.Reached(initialController) || id.Name != nodeWorkloadDeploymentName(initialControllerRole, m.Name) {
		return errInitialNative
	}
	r.Controller = bootstrapObject{observationPresent, p.Binding.Seed, id.UID, true}
	if !p.Reached(initialBindController) {
		return nil
	}
	pods, err := get.byRole("/api/v1/namespaces/borealis/pods", "v1", "Pod", "app.kubernetes.io/name", []string{initialControllerRole})
	if err != nil {
		return err
	}
	pod := pods[initialControllerRole]
	if p.ControllerUID != id.UID {
		return errInitialNative
	}
	// The process legitimately refuses startup before the exact origin
	// is committed. Wait for its ordinary restart without dispatching even
	// an inspection Job. A later positive decision still verifies the live
	// Deployment, ReplicaSet and running container independently.
	if pod == nil || clusterSSHStorageMap(pod, "status")["phase"] == "Pending" {
		return errInitialProvisioning
	}
	states := anySlice(clusterSSHStorageMap(pod, "status")["containerStatuses"])
	if len(states) == 1 {
		state, _ := states[0].(map[string]any)
		status := clusterSSHStorageMap(state, "state")
		if state["started"] == false || status["waiting"] != nil || status["terminated"] != nil {
			return errInitialProvisioning
		}
	}
	status := nestedMap(dep, "status")
	if !sourceJSONEqual(nestedMap(dep, "metadata")["generation"], status["observedGeneration"]) || !sourceCount(status["updatedReplicas"], 1) {
		return errInitialProvisioning
	}
	uid := clusterSSHStorageText(clusterSSHStorageMap(pod, "metadata"), "uid")
	plan := initialControllerPlan{member: m, images: images, podUID: uid, deploymentUID: id.UID}
	started, err := plan.rolePlacement(get, initialControllerRole, p.Binding.Seed.SourceSHA, dep, pod, false, true)
	if err != nil {
		return err
	}
	if !started || len(states) != 1 {
		return errInitialNative
	}
	state, _ := states[0].(map[string]any)
	if state["started"] != true {
		return errInitialProvisioning
	}
	template := clusterSSHStorageMap(clusterSSHStorageMap(expected, "spec"), "template")
	if !firstControllerPod(clusterSSHStorageMap(pod, "spec"), clusterSSHStorageMap(template, "spec"), m.Name) {
		return errInitialNative
	}
	r.ControllerStarted = true
	return ctx.Err()
}

func (d firstResources) createController(ctx context.Context, k *kubernetesAPIClient, node string, owner string, guard func(context.Context) error) error {
	obj := d.Deployments[initialControllerRole]
	if obj["kind"] != "Deployment" {
		return errInitialNative
	}
	_, err := firstEnsure(ctx, k, obj, node, owner, true, guard)
	return err
}

func firstHostResolution(ctx context.Context, step bootstrapAction, r initialRead) (observedResource, error) {
	if !r.Current || !r.NoConflicts || ctx.Err() != nil {
		return observationUnknown, clusterbootstrap.ErrMutationUnknown
	}
	// The advisory-locked inspection proves no committed installation
	// under the same operator and database. The fixed schema and seed
	// transactions serialize and compare their own durable identities again.
	// No receipt, Job absence or elapsed time independently proves vacancy.
	o := r.Bootstrap
	vacant := r.SchemaJob == observationAbsent && !r.SchemaJobOwned && o.SQL == observationAbsent &&
		o.Live.Exclusive && o.Live.PositiveVacancy && o.Live.storageMatches(o.First, o.Receipt) &&
		o.Projection.Read == observationAbsent && o.Receipt.ProjectionUID == "" && o.Claim == observationAbsent &&
		!o.Sealed && o.HostLocked && o.OriginalHostVerified && o.Origin.Valid() && o.Origin.Intent == o.Receipt.Seed
	switch step {
	case initialDependencies:
		if r.DependenciesReady && r.Dependencies == observationPresent {
			return observationPresent, nil
		}
	case initialWireGuard:
		if r.WireGuard.Bound() {
			return observationPresent, nil
		}
	case bootstrapCreateDB:
		if r.Bootstrap.Database.InitialFieldsMatch && r.Bootstrap.Database.UID != "" {
			return observationPresent, nil
		}
	case initialSchema:
		if vacant && !r.SchemaCommitted && !o.Live.SchemaVerified {
			return observationAbsent, nil
		}
		if r.SchemaCommitted && r.Bootstrap.Live.SchemaVerified {
			return observationPresent, nil
		}
	case bootstrapSeedSQL:
		if vacant && r.SchemaCommitted && o.Live.SchemaVerified {
			return observationAbsent, nil
		}
		if r.Bootstrap.SQL == observationPresent && r.Bootstrap.SQLSeed == r.Bootstrap.Receipt.Seed {
			return observationPresent, nil
		}
	case bootstrapCreateCR:
		if r.Bootstrap.Projection.InitialFieldsMatch && r.Bootstrap.Projection.UID != "" {
			return observationPresent, nil
		}
	case initialController:
		if r.Controller.InitialFieldsMatch && r.Controller.UID != "" {
			return observationPresent, nil
		}
	}
	return observationUnknown, clusterbootstrap.ErrMutationUnknown
}

// A passive read of native custody can race the final controller start
// check. It cannot apply work or obtain a lease before the durable seal.
func firstPassiveRead(obj map[string]any, p clusterbootstrap.InitialReceipt, m topologyMember, image string) bool {
	if !p.Reached(initialBindController) {
		return false
	}
	meta := clusterSSHStorageMap(obj, "metadata")
	spec := clusterSSHStorageMap(obj, "spec")
	if obj["kind"] == "Job" {
		spec = clusterSSHStorageMap(clusterSSHStorageMap(spec, "template"), "spec")
	}
	containers := anySlice(spec["containers"])
	if len(containers) != 1 {
		return false
	}
	container, _ := containers[0].(map[string]any)
	args := anySlice(container["args"])
	if len(args) != 2 {
		return false
	}
	raw, _ := args[1].(string)
	q, err := clusterbootstrap.DecodeInitialRequest(raw, time.Now())
	if err != nil || q.Action != clusterbootstrap.ObserveInitial || q.Deployment != p.ControllerUID || q.Node != m.Name {
		return false
	}
	a := initialAuthority{initialIntent: p.Identity.Intent, Member: m}
	name, want := a.job(q, image)
	if obj["kind"] == "Job" {
		return validClusterSSHSourceJob(obj, want, clusterSSHStorageText(meta, "uid"))
	}
	labels := clusterSSHStorageMap(meta, "labels")
	refs := anySlice(meta["ownerReferences"])
	if len(refs) != 1 || labels["batch.kubernetes.io/job-name"] != name {
		return false
	}
	ref, _ := refs[0].(map[string]any)
	return ref["name"] == name && ref["kind"] == "Job" && ref["controller"] == true && vipScopeUUID(clusterSSHStorageText(ref, "uid")) &&
		ref["uid"] == labels["batch.kubernetes.io/controller-uid"] && validClusterSSHSourcePodSpec(spec, nestedMap(nestedMap(nestedMap(want, "spec"), "template"), "spec"))
}

func firstHostQuiescent(ctx context.Context, k *kubernetesAPIClient, p clusterbootstrap.InitialReceipt, m topologyMember, image string) error {
	get := initialKubeReader(ctx, k)
	// Never infer settlement from an absent Job alone. Retained terminal
	// objects are history; outstanding SQL work must finish first.
	for _, query := range []struct{ prefix, version, kind string }{
		{initialJobPath, "batch/v1", "Job"}, {"/api/v1/namespaces/borealis/pods", "v1", "Pod"},
	} {
		list, err := get(query.prefix + "?limit=128")
		if err != nil {
			return err
		}
		items, ok := clusterSSHTypedListItems(list, query.version, query.kind, 128)
		if !ok {
			return errInitialNative
		}
		for _, obj := range items {
			if _, valid := clusterSSHStorageMetadata(obj, query.version, query.kind, "borealis"); !valid {
				return errInitialNative
			}
			meta := clusterSSHStorageMap(obj, "metadata")
			labels := clusterSSHStorageMap(meta, "labels")
			status := clusterSSHStorageMap(obj, "status")
			if query.kind == "Pod" && initialCompletedPod(obj) || query.kind == "Job" && validSourceConditions(status) &&
				sourceCount(status["active"], 0) && sourceCount(status["terminating"], 0) && (sourceConditionTrue(status, "Complete") || sourceConditionTrue(status, "Failed")) {
				continue
			}
			if p.Reached(bootstrapCreateDB) && labels["cnpg.io/cluster"] == "borealis-postgres" {
				if !p.Reached(bootstrapRecordDB) {
					continue
				} // only the create acknowledgement may advance
				if !clusterSSHStorageOwner(obj, clusterSSHStorageIdentity{Name: "borealis-postgres", UID: p.Binding.DatabaseUID}) {
					// CNPG init Pods may be owned by a generated Job. Wait
					// for the full terminal proof, never authorize from labels.
					return errInitialProvisioning
				}
				continue
			}
			if p.Reached(initialController) && labels["app.kubernetes.io/name"] == initialControllerRole && query.kind == "Pod" {
				continue
			}
			if firstPassiveRead(obj, p, m, image) {
				continue
			}
			if p.Reached(bootstrapCreateDB) && labels["app.kubernetes.io/name"] == "borealis-initial-db" &&
				(query.kind == "Pod" || labels["borealis.io/operation-id"] == p.Binding.Seed.OperationID) {
				return errInitialProvisioning
			}
			return errors.Join(errInitialNative, errors.New("unexpected live executor in first-host namespace"))
		}
	}
	return ctx.Err()
}
