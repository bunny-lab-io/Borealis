package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

const initialControllerRole = "borealis-cluster-controller"

// A complete, scoped list per kind. Never grant creation based on an omitted
// list item alone. The native executor separately proves absence and settlement.
type initialGet func(string) (map[string]any, error)

func (get initialGet) byRole(path, version, kind, key string, roles []string) (map[string]map[string]any, error) {
	found, err := get.groupRoles(path, version, kind, key, roles, nil)
	return found[""], err
}

// Keep the bootstrap singleton's global uniqueness rule. Once the approved
// pair is present, uniqueness is per verified node and role instead.
type engineRoles map[string]map[string]map[string]any

func (get initialGet) groupRoles(path, version, kind, key string, roles, nodes []string) (engineRoles, error) {
	path += "?labelSelector=" + url.QueryEscape(key+" in ("+strings.Join(roles, ",")+")") + "&limit=128"
	list, err := get(path)
	if err != nil {
		return nil, err
	}
	objects, ok := clusterSSHTypedListItems(list, version, kind, 128)
	if !ok {
		return nil, fmt.Errorf("%s inventory incomplete: %w", kind, errBootstrapPassive)
	}
	grouped := engineRoles{}
	seen := make(map[string]bool)
	for _, obj := range objects {
		id, ok := clusterSSHStorageMetadata(obj, version, kind, "borealis")
		role := clusterSSHStorageText(clusterSSHStorageMap(clusterSSHStorageMap(obj, "metadata"), "labels"), key)
		if !ok || !slices.Contains(roles, role) || seen[id.UID] || seen[id.Name] {
			return nil, fmt.Errorf("%s identity disputed: %w", kind, errBootstrapPassive)
		}
		seen[id.UID], seen[id.Name] = true, true
		if kind == "Pod" && initialCompletedPod(obj) {
			continue
		}
		node := ""
		if nodes != nil {
			node = clusterSSHStorageText(nestedMap(nestedMap(obj, "metadata"), "labels"), "borealis.io/engine-node")
			if node == "" || !slices.Contains(nodes, node) {
				return nil, errBootstrapPassive
			}
		}
		if grouped[node] == nil {
			grouped[node] = map[string]map[string]any{}
		}
		byRole := grouped[node]
		if byRole[role] != nil {
			return nil, fmt.Errorf("multiple %s objects for %s: %w", kind, role, errBootstrapPassive)
		}
		byRole[role] = obj
	}
	return grouped, nil
}

func initialKubeReader(ctx context.Context, kube *kubernetesAPIClient) initialGet {
	return initialGet(func(path string) (map[string]any, error) {
		var obj clusterNativeObservationObject
		if err := kube.clusterSSHPrivateJSON(ctx, http.MethodGet, path, nil, &obj); err != nil || ctx.Err() != nil || !recoveryApplicationExactFields(obj) {
			return nil, fmt.Errorf("initial placement observation unavailable: %w", errBootstrapPassive)
		}
		return obj, nil
	})
}

func (p initialControllerPlan) placement(ctx context.Context, kube *kubernetesAPIClient, r *initialRead, revision string, claimed bool) error {
	get := initialKubeReader(ctx, kube)
	node, err := get("/api/v1/nodes/" + p.member.Name)
	if err != nil {
		return err
	}
	id, ok := clusterSSHStorageMetadata(node, "v1", "Node", "")
	spec, status := clusterSSHStorageMap(node, "spec"), clusterSSHStorageMap(node, "status")
	labels := clusterSSHStorageMap(clusterSSHStorageMap(node, "metadata"), "labels")
	if !ok || id.Name != p.member.Name || id.UID != p.member.UID || clusterSSHStorageMap(status, "nodeInfo")["machineID"] != p.member.MachineID ||
		labels["kubernetes.io/hostname"] != p.member.Name || !validSourceConditions(status) || !sourceConditionTrue(status, "Ready") ||
		spec == nil || spec["unschedulable"] != nil && spec["unschedulable"] != false {
		return fmt.Errorf("initial Node identity or readiness: %w", errBootstrapPassive)
	}
	r.SetupInputs.NodeReady, r.SetupInputs.Schedulable = true, true
	r.SetupInputs.Labels = map[string]string{}
	for _, key := range []string{"kubernetes.io/hostname", "borealis.io/engine-node", "borealis.io/edge-eligible", "borealis.io/application-state", "borealis.io/scheduler-eligible"} {
		r.SetupInputs.Labels[key] = clusterSSHStorageText(labels, key)
	}
	roles := []string{initialControllerRole}
	if claimed {
		roles = append(roles, permanentRoles[:]...)
	}
	const app = "app.kubernetes.io/name"
	deployments, err := get.byRole(maintenanceAPIOwnerPrefix+"deployments", "apps/v1", "Deployment", app, roles)
	if err != nil {
		return err
	}
	pods, err := get.byRole("/api/v1/namespaces/borealis/pods", "v1", "Pod", app, roles)
	if err != nil {
		return err
	}
	// In the installed child, use the same complete lists for immutable
	// recipe ownership, live rollout and placement. A missing list entry
	// never suffices for creation, which rechecks the fixed name directly.
	if p.verifyRole != nil {
		r.Roles = make(map[string]initialRole, len(permanentRoles))
	}
	for _, role := range roles {
		dep, pod := deployments[role], pods[role]
		binding := r.Roles[role]
		if p.verifyRole != nil {
			got, err := p.verifyRole(role, dep)
			if err != nil {
				return err
			}
			if role == initialControllerRole {
				if got.Read != observationPresent || !got.Owned || got.UID != p.deploymentUID {
					return errBootstrapPassive
				}
			} else {
				binding = got
				r.Roles[role] = got
			}
		}
		if role == initialControllerRole {
			binding = initialRole{Read: observationPresent, UID: p.deploymentUID, Owned: true}
		}
		if binding == (initialRole{Read: observationAbsent}) && dep == nil && pod == nil {
			continue
		}
		if binding.Read != observationPresent || !binding.Owned || binding.UID == "" || dep == nil ||
			clusterSSHStorageMap(dep, "metadata")["uid"] != binding.UID {
			return fmt.Errorf("%s ownership mismatch: %w", role, errBootstrapPassive)
		}
		ready, err := p.roleOnTarget(get, role, revision, dep, pod, true)
		if err != nil {
			return fmt.Errorf("%s rollout: %w", role, err)
		}
		if role == initialControllerRole {
			// /ready deliberately fails before claim. Require the actual peer
			// to have started, never wait on our own readiness under lock.
			r.ControllerReady = ready
			continue
		}
		binding.Ready = ready
		r.Roles[role] = binding
	}
	if claimed && r.Setup && r.Roles["api-backend"].Ready && r.Roles["webui-frontend"].Ready && r.Roles["traefik-edge"].Ready {
		r.Setup, err = p.setupRoutes(get, pods)
		if r.Setup && err == nil {
			api := pods["api-backend"]
			id := nestedMap(api, "metadata")
			r.apiPodIP = clusterSSHStorageText(nestedMap(api, "status"), "podIP")
			target := protectedLaunchTarget{clusterSSHStorageText(id, "name"), clusterSSHStorageText(id, "uid"), p.member.Name}
			r.apiWitness = setupWitness(target, r.apiPodIP, r.WireGuard)
		}
		if err != nil {
			return err
		}
	} else {
		r.Setup = false
	}
	return ctx.Err()
}

func (p initialControllerPlan) roleOnTarget(get initialGet, role, revision string, dep, pod map[string]any, requireReady bool) (bool, error) {
	return p.rolePlacement(get, role, revision, dep, pod, requireReady, false)
}

// Only the passive observer runs before the startup probe can complete.
// Even here require the current controller's live container and rollout.
func (p initialControllerPlan) rolePlacement(get initialGet, role, revision string, dep, pod map[string]any, requireReady, observing bool) (bool, error) {
	return p.selectedRole(get, role, revision, dep, pod, requireReady, observing, false)
}
func (p initialControllerPlan) selectedRole(get initialGet, role, revision string, dep, pod map[string]any, requireReady, observing, candidate bool) (bool, error) {
	checkLabels := recoveryApplicationLabels
	if candidate {
		checkLabels = maintenanceCandidateLabels
	}
	imageRole := role
	if role == initialControllerRole {
		imageRole = "api-backend"
	}
	image := p.images[imageRole]
	if !(clusterbootstrap.InitialWorkload{Role: imageRole}).ValidImage(image) {
		return false, errBootstrapPassive
	}
	name := nodeWorkloadDeploymentName(role, p.member.Name)
	if candidate {
		name = maintenanceCandidateName(role, p.member.Name)
	}
	meta := clusterSSHStorageMap(dep, "metadata")
	template := clusterSSHStorageMap(clusterSSHStorageMap(dep, "spec"), "template")
	if meta["name"] != name || !clusterSSHStorageEmptyList(meta["ownerReferences"]) ||
		clusterSSHStorageMap(meta, "annotations")["borealis.io/revision"] != revision ||
		!checkLabels(clusterSSHStorageMap(meta, "labels"), role, p.member.Name) ||
		!recoveryApplicationContainer(clusterSSHStorageMap(template, "spec"), role, image) ||
		clusterSSHStorageMap(clusterSSHStorageMap(template, "metadata"), "annotations")["borealis.io/revision"] != revision {
		return false, errBootstrapPassive
	}
	if pod == nil && role != initialControllerRole {
		return false, nil
	}
	rsID, ok := maintenanceArtifactReplicaSetOwner(pod, name)
	podMeta := clusterSSHStorageMap(pod, "metadata")
	if !ok || !checkLabels(clusterSSHStorageMap(podMeta, "labels"), role, p.member.Name) ||
		clusterSSHStorageMap(podMeta, "annotations")["borealis.io/revision"] != revision ||
		(role == initialControllerRole && podMeta["uid"] != p.podUID) {
		return false, errBootstrapPassive
	}
	rs, err := get(maintenanceAPIOwnerPrefix + "replicasets/" + rsID.Name)
	if err != nil {
		return false, err
	}
	// A generated ReplicaSet can exceed 63 characters. Only accept the
	// exact Deployment name plus its already checked pod-template hash.
	id, valid := checkedKubeMetadata(rs, "apps/v1", "ReplicaSet", "borealis", func(value string) bool { return value == rsID.Name })
	parent, owned := clusterSSHLonghornUIOwner(rs, "Deployment")
	if !valid || id.Name != rsID.Name || id.UID != rsID.UID || !owned || parent.Name != name || parent.UID != meta["uid"] {
		return false, errBootstrapPassive
	}
	status, spec := clusterSSHStorageMap(pod, "status"), clusterSSHStorageMap(pod, "spec")
	states := anySlice(status["containerStatuses"])
	if status["phase"] == "Pending" && role != initialControllerRole {
		return false, nil
	}
	if len(states) != 1 || status["phase"] != "Running" || spec["nodeName"] != p.member.Name || !recoveryApplicationContainer(spec, role, image) {
		return false, errBootstrapPassive
	}
	state, _ := states[0].(map[string]any)
	runtime := clusterSSHStorageText(state, "image")
	cid := clusterSSHStorageText(state, "containerID")
	digest, ok := strings.CutPrefix(cid, "containerd://")
	imageID := clusterSSHStorageText(state, "imageID")
	// Containerd can expand the default registry. Keep the exact repository
	// and immutable digest bound when comparing the qualified names.
	qualified := func(v string) string { return strings.TrimPrefix(v, "docker.io/") }
	if !ok || !validClusterSSHPreparationDigest(digest) || !maintenanceArtifactImageMatches(qualified(image), qualified(runtime), qualified(imageID)) ||
		state["name"] != permanentContainerName(role) {
		return false, errBootstrapPassive
	}
	if role == initialControllerRole {
		live := clusterSSHStorageMap(state, "state")
		_, err := time.Parse(time.RFC3339Nano, clusterSSHStorageText(clusterSSHStorageMap(live, "running"), "startedAt"))
		if err != nil || len(live) != 1 || !observing && state["started"] != true || spec["serviceAccountName"] != initialControllerRole ||
			clusterSSHStorageMap(template, "spec")["serviceAccountName"] != initialControllerRole {
			return false, errBootstrapPassive
		}
	}
	if candidate && !maintenancePassiveRole(role, pod, template, nestedMap(nestedMap(rs, "spec"), "template")) {
		return false, errBootstrapPassive
	}
	if !observedApplicationRollout(dep, rs, pod, image, role, p.member.Name, checkLabels) {
		// A stale controller may not claim or renew a lease while the
		// Deployment is rolling. Other roles can wait for reconciliation.
		if role == initialControllerRole {
			return false, errBootstrapPassive
		}
		return false, nil
	}
	if !requireReady {
		return true, nil
	}
	b := clusterAutomaticRecoveryWorkloadBinding{Image: image, ImageID: imageID, ContainerID: cid}
	return selectedRolloutReady(dep, rs, pod, b, role, p.member.Name, runtime), nil
}

// The native observer supplies the original Service UIDs and verifies the
// selectors and ports. The controller has no need for additional Service GETs.
func (p initialControllerPlan) setupRoutes(get initialGet, pods map[string]map[string]any) (bool, error) {
	return p.setupFleetRoutes(get, engineRoles{p.member.Name: pods}, "")
}

// One admitted unavailable peer may remain explicitly out of service in
// the EndpointSlice. Never accept a route to that peer or a missing live one.
func (p initialControllerPlan) setupFleetRoutes(get initialGet, pods engineRoles, unavailable string) (bool, error) {
	routes := setupRoles[:2]
	slicesByRole, err := get.byRole("/apis/discovery.k8s.io/v1/namespaces/borealis/endpointslices", "discovery.k8s.io/v1", "EndpointSlice", "kubernetes.io/service-name", routes)
	if err != nil {
		return false, err
	}
	if !vipScopeUUID(p.apiServiceUID) || !vipScopeUUID(p.webServiceUID) || p.apiServiceUID == p.webServiceUID {
		return false, errBootstrapPassive
	}
	for _, role := range routes {
		obj := slicesByRole[role]
		owners := anySlice(clusterSSHStorageMap(obj, "metadata")["ownerReferences"])
		endpoints := anySlice(obj["endpoints"])
		if len(owners) != 1 || len(pods) == 0 || len(endpoints) > 3 {
			return false, nil
		}
		owner, _ := owners[0].(map[string]any)
		seen := map[string]bool{}
		for _, raw := range endpoints {
			endpoint, _ := raw.(map[string]any)
			node := clusterSSHStorageText(endpoint, "nodeName")
			pod := pods[node][role]
			if pod == nil || seen[node] {
				return false, nil
			}
			seen[node] = true
			ref, conditions := clusterSSHStorageMap(endpoint, "targetRef"), clusterSSHStorageMap(endpoint, "conditions")
			uid := p.apiServiceUID
			if role == "webui-frontend" {
				uid = p.webServiceUID
			}
			ip := clusterSSHStorageText(clusterSSHStorageMap(pod, "status"), "podIP")
			if obj["addressType"] != "IPv4" || ref["apiVersion"] != nil && ref["apiVersion"] != "v1" ||
				owner["name"] != role || owner["uid"] != uid || owner["kind"] != "Service" || owner["apiVersion"] != "v1" || owner["controller"] != true ||
				ref["kind"] != "Pod" || ref["namespace"] != "borealis" || ref["name"] != clusterSSHStorageMap(pod, "metadata")["name"] || ref["uid"] != clusterSSHStorageMap(pod, "metadata")["uid"] ||
				conditions["ready"] != (node != unavailable) || conditions["serving"] != (node != unavailable) || conditions["terminating"] != false ||
				!recoveryApplicationIP(ip) || !clusterSSHStorageStrings(endpoint["addresses"], ip) {
				return false, nil
			}
		}
		if unavailable != "" {
			delete(seen, unavailable)
			if len(seen) != 2 {
				return false, nil
			}
		} else if len(seen) != len(pods) {
			return false, nil
		}
	}
	return true, nil
}
