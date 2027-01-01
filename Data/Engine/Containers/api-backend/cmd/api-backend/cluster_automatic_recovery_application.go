package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"
)

// Identities come from original trusted observations, never discovery of a
// replacement during recovery. This callable adapter grants no runtime action.
// Its current contract requires private IPv4, digest-pinned images, and original
// containerd identities. A restart/replacement cannot silently rebind evidence.
type clusterAutomaticRecoveryApplicationBinding struct {
	Node                            clusterAutomaticRecoveryNodeBinding
	NamespaceUID, ServiceUID        string
	EndpointSlice, EndpointSliceUID string
	PodIP, ServiceIP                string
	Port                            int
	API, Scheduler                  clusterAutomaticRecoveryWorkloadBinding
}

type clusterAutomaticRecoveryWorkloadBinding struct {
	Deployment, DeploymentUID, ReplicaSet, ReplicaSetUID, Pod, PodUID string
	Image, ImageID, ContainerID                                       string
}

func recoveryApplicationIP(value string) bool {
	ip := net.ParseIP(value)
	return ip != nil && ip.To4() != nil && ip.String() == value && ip.IsPrivate()
}

func (b clusterAutomaticRecoveryApplicationBinding) valid() bool {
	if !b.Node.valid() || !clusterSSHStorageName(b.EndpointSlice) || !recoveryApplicationIP(b.PodIP) ||
		!recoveryApplicationIP(b.ServiceIP) || b.PodIP == b.ServiceIP || b.Port < 1 || b.Port > 65535 {
		return false
	}
	uids := []string{b.Node.KubeSystemUID, b.Node.NodeUID, b.NamespaceUID, b.ServiceUID, b.EndpointSliceUID}
	for _, w := range []clusterAutomaticRecoveryWorkloadBinding{b.API, b.Scheduler} {
		for _, name := range []string{w.Deployment, w.ReplicaSet, w.Pod} {
			if !clusterSSHStorageName(name) || strings.Contains(name, "-candidate") {
				return false
			}
		}
		for _, image := range []string{w.Image, w.ImageID} {
			prefix, digest, ok := strings.Cut(image, "@")
			if !ok || prefix == "" || len(prefix) > 255 || strings.ContainsAny(prefix, " \t\r\n") || !clusterBootstrapDigestPattern.MatchString(digest) {
				return false
			}
		}
		if !strings.HasPrefix(w.ContainerID, "containerd://") || !validClusterSSHPreparationDigest(strings.TrimPrefix(w.ContainerID, "containerd://")) {
			return false
		}
		uids = append(uids, w.DeploymentUID, w.ReplicaSetUID, w.PodUID)
	}
	seen := map[string]bool{}
	for _, uid := range uids {
		if !vipScopeUUID(uid) || seen[uid] {
			return false
		}
		seen[uid] = true
	}
	return b.API.Pod != b.Scheduler.Pod && b.API.Deployment != b.Scheduler.Deployment && b.API.ContainerID != b.Scheduler.ContainerID
}

type clusterAutomaticRecoveryApplicationProbe func(context.Context, string, int, string) error

func (c *clusterAutomaticRecoveryCoordinator) applicationHealthObserver(b clusterAutomaticRecoveryApplicationBinding) clusterAutomaticRecoveryObserve {
	return c.applicationHealthObserverWithProbe(b, newRecoveryApplicationProbe())
}

func (c *clusterAutomaticRecoveryCoordinator) applicationHealthObserverWithProbe(b clusterAutomaticRecoveryApplicationBinding, probe clusterAutomaticRecoveryApplicationProbe) clusterAutomaticRecoveryObserve {
	return c.nativeHealthObserver(b.Node, func(ctx context.Context, kube *kubernetesAPIClient) (clusterAutomaticRecoveryHealth, error) {
		// The reader constructs every path from validated original identities.
		get := func(ctx context.Context, path string, out any) error {
			return kube.clusterSSHPrivateJSON(ctx, http.MethodGet, path, nil, out)
		}
		return readClusterAutomaticRecoveryApplication(ctx, get, probe, b)
	})
}

// Same credential-free probes used by native InspectHealth, with direct /ready
// additionally required: a healthy Service peer cannot mask an unready target.
// No ambient proxy, cookies, redirects, credentials or arbitrary URL capability.
func newRecoveryApplicationProbe() clusterAutomaticRecoveryApplicationProbe {
	client := newRecoveryPodHTTPClient(3 * time.Second)
	return func(ctx context.Context, address string, port int, path string) error {
		return recoveryApplicationHTTP(ctx, client, address, port, path)
	}
}

func newRecoveryPodHTTPClient(timeout time.Duration) *http.Client {
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true, DisableCompression: true,
		DialContext: (&net.Dialer{Timeout: timeout}).DialContext, ResponseHeaderTimeout: timeout}
	return &http.Client{Transport: transport, Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func recoveryApplicationHTTP(ctx context.Context, client *http.Client, address string, port int, path string) error {
	if recoveryApplicationProbeHTTP(ctx, client, address, port, path) != nil {
		return errClusterConflict
	}
	return nil
}

func recoveryApplicationProbeHTTP(ctx context.Context, client *http.Client, address string, port int, path string) (probeErr error) {
	if client == nil || !recoveryApplicationIP(address) || port < 1 || port > 65535 || !textInSet(path, "/startup", "/live", "/ready") {
		return errClusterConflict
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(address, strconv.Itoa(port))+path, nil)
	if err != nil {
		return errClusterConflict
	}
	response, err := client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return context.DeadlineExceeded
		}
		return errClusterConflict
	}
	defer func() {
		// Cleanup belongs to this observation. Neither a failed close nor
		// cancellation while it joins can contribute healthy time.
		closeErr := response.Body.Close()
		if ctx.Err() != nil {
			probeErr = ctx.Err()
		} else if errors.Is(closeErr, context.DeadlineExceeded) {
			probeErr = context.DeadlineExceeded
		} else if closeErr != nil {
			probeErr = errClusterConflict
		}
	}()
	if response.StatusCode != http.StatusOK {
		return recoveryProbeHTTPStatus(response.StatusCode)
	}
	if ctx.Err() != nil {
		return errClusterConflict
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 1025))
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	var result clusterNativeObservationObject
	if err != nil || len(body) > 1024 || json.Unmarshal(body, &result) != nil || len(result) != 2 || result["ok"] != true ||
		result["phase"] != map[string]string{"/startup": "started", "/live": "live", "/ready": "ready"}[path] || ctx.Err() != nil {
		return errClusterConflict
	}
	return nil
}

func recoveryApplicationLabels(labels map[string]any, name, node string) bool {
	return labels["app.kubernetes.io/name"] == name && labels["borealis.io/engine-node"] == node &&
		labels["borealis.io/node-workload"] == "true" && labels["borealis.io/update-candidate"] == "false" && labels["borealis.io/traffic-state"] == "active"
}

func recoveryApplicationSelector(selector, labels map[string]any) bool {
	if len(selector) == 0 {
		return false
	}
	for k, v := range selector {
		if _, ok := v.(string); !ok || v == "" || labels[k] != v {
			return false
		}
	}
	return true
}

func recoveryApplicationWorkload(objects map[string]map[string]any, b clusterAutomaticRecoveryWorkloadBinding, name, node string) bool {
	deployment, rs, pod := objects["deployments/"+b.Deployment], objects["replicasets/"+b.ReplicaSet], objects["pods/"+b.Pod]
	owner, ok := clusterSSHLonghornUIOwner(pod, "ReplicaSet")
	parent, parentOK := clusterSSHLonghornUIOwner(rs, "Deployment")
	if !ok || !parentOK || owner.Name != b.ReplicaSet || owner.UID != b.ReplicaSetUID || parent.Name != b.Deployment || parent.UID != b.DeploymentUID {
		return false
	}
	return recoveryApplicationCurrentRollout(deployment, rs, pod, b, name, node, b.Image)
}

// Deployment counters can count the old Ready Pod and a different updated Pod
// during a surge. Recovery needs one observed replica and a completed rollout.
func recoverySingleReplica(status map[string]any) bool {
	replicas, ok := clusterSSHStorageInteger(status["replicas"])
	if !ok || replicas != 1 {
		return false
	}
	for _, key := range []string{"unavailableReplicas", "terminatingReplicas"} {
		if value, exists := status[key]; exists {
			count, valid := clusterSSHStorageInteger(value)
			if !valid || count != 0 {
				return false
			}
		}
	}
	return true
}

// Selection precedes readiness. A process may need to authenticate to the
// claimed controller before its first Ready probe, never while an old or
// unobserved ReplicaSet can still be executing.
func selectedApplicationRollout(deployment, rs, pod map[string]any, image, name, node string) bool {
	return observedApplicationRollout(deployment, rs, pod, image, name, node, recoveryApplicationLabels)
}
func observedApplicationRollout(deployment, rs, pod map[string]any, image, name, node string, checkLabels func(map[string]any, string, string) bool) bool {
	for _, object := range []map[string]any{deployment, rs, pod} {
		if !checkLabels(clusterSSHStorageMap(clusterSSHStorageMap(object, "metadata"), "labels"), name, node) {
			return false
		}
	}
	for _, object := range []map[string]any{deployment, rs} {
		spec, status := clusterSSHStorageMap(object, "spec"), clusterSSHStorageMap(object, "status")
		generation, genOK := clusterSSHStorageInteger(clusterSSHStorageMap(object, "metadata")["generation"])
		observed, observedOK := clusterSSHStorageInteger(status["observedGeneration"])
		replicas, replicasOK := clusterSSHStorageInteger(spec["replicas"])
		if value, exists := status["terminatingReplicas"]; exists {
			if n, valid := clusterSSHStorageInteger(value); !valid || n != 0 {
				return false
			}
		}
		active, activeOK := clusterSSHStorageInteger(status["replicas"])
		if !genOK || generation < 1 || !observedOK || generation != observed || !replicasOK || replicas != 1 || !activeOK || active != 1 {
			return false
		}
		template := clusterSSHStorageMap(spec, "template")
		labels := clusterSSHStorageMap(clusterSSHStorageMap(template, "metadata"), "labels")
		if !checkLabels(labels, name, node) || !recoveryApplicationSelector(clusterSSHStorageMap(clusterSSHStorageMap(spec, "selector"), "matchLabels"), labels) ||
			!recoveryApplicationSelector(clusterSSHStorageMap(clusterSSHStorageMap(spec, "selector"), "matchLabels"), clusterSSHStorageMap(clusterSSHStorageMap(pod, "metadata"), "labels")) ||
			!recoveryApplicationContainer(clusterSSHStorageMap(template, "spec"), name, image) {
			return false
		}
	}
	updated, ok := clusterSSHStorageInteger(clusterSSHStorageMap(deployment, "status")["updatedReplicas"])
	return ok && updated == 1
}

func recoveryApplicationCurrentRollout(deployment, rs, pod map[string]any, b clusterAutomaticRecoveryWorkloadBinding, name, node, runtimeImage string) bool {
	return selectedApplicationRollout(deployment, rs, pod, b.Image, name, node) &&
		selectedRolloutReady(deployment, rs, pod, b, name, node, runtimeImage)
}

func selectedRolloutReady(deployment, rs, pod map[string]any, b clusterAutomaticRecoveryWorkloadBinding, name, node, runtimeImage string) bool {
	for _, object := range []map[string]any{deployment, rs} {
		status := clusterSSHStorageMap(object, "status")
		ready, ok := clusterSSHStorageInteger(status["readyReplicas"])
		if !ok || ready != 1 || !recoverySingleReplica(status) {
			return false
		}
	}
	available, ok := clusterSSHStorageInteger(clusterSSHStorageMap(deployment, "status")["availableReplicas"])
	if !ok || available != 1 {
		return false
	}
	spec, status := clusterSSHStorageMap(pod, "spec"), clusterSSHStorageMap(pod, "status")
	if spec["nodeName"] != node || !recoveryApplicationContainer(spec, name, b.Image) || status["phase"] != "Running" || !validSourceConditions(status) || !sourceConditionTrue(status, "Ready") {
		return false
	}
	states, ok := status["containerStatuses"].([]any)
	if !ok || len(states) != 1 {
		return false
	}
	runtime, ok := states[0].(map[string]any)
	state := clusterSSHStorageMap(runtime, "state")
	_, startedErr := time.Parse(time.RFC3339Nano, clusterSSHStorageText(clusterSSHStorageMap(state, "running"), "startedAt"))
	return ok && runtime["name"] == permanentContainerName(name) && runtime["image"] == runtimeImage && runtime["imageID"] == b.ImageID && runtime["containerID"] == b.ContainerID &&
		runtime["ready"] == true && runtime["started"] == true && len(state) == 1 && startedErr == nil
}

func permanentContainerName(role string) string {
	if role == "borealis-cluster-controller" {
		return "controller"
	}
	return role
}

func recoveryApplicationContainer(spec map[string]any, name, image string) bool {
	containers, ok := spec["containers"].([]any)
	host := name == "traefik-edge" || name == "wireguard-tunnel"
	if !ok || len(containers) != 1 || !clusterSSHStorageEmptyList(spec["initContainers"]) || !clusterSSHStorageEmptyList(spec["ephemeralContainers"]) ||
		(host || spec["hostNetwork"] != nil) && spec["hostNetwork"] != host {
		return false
	}
	container, ok := containers[0].(map[string]any)
	return ok && container["name"] == permanentContainerName(name) && container["image"] == image
}

func readClusterAutomaticRecoveryApplication(ctx context.Context, get func(context.Context, string, any) error, probe clusterAutomaticRecoveryApplicationProbe, b clusterAutomaticRecoveryApplicationBinding) (clusterAutomaticRecoveryHealth, error) {
	fail := func() (clusterAutomaticRecoveryHealth, error) {
		return clusterAutomaticRecoveryHealth{}, errClusterConflict
	}
	if !b.valid() || get == nil || probe == nil || ctx.Err() != nil {
		return fail()
	}
	read := func() (map[string]map[string]any, error) {
		if health, err := readClusterAutomaticRecoveryNodeHealth(ctx, get, b.Node); err != nil || !health.Node {
			return nil, errClusterConflict
		}
		objects := map[string]map[string]any{}
		type objectRef struct{ key, path, version, kind, name, uid, namespace string }
		items := []objectRef{
			{"namespace", "/api/v1/namespaces/borealis", "v1", "Namespace", "borealis", b.NamespaceUID, ""},
			{"service", "/api/v1/namespaces/borealis/services/api-backend", "v1", "Service", "api-backend", b.ServiceUID, "borealis"},
			{"slice", "/apis/discovery.k8s.io/v1/namespaces/borealis/endpointslices/" + b.EndpointSlice, "discovery.k8s.io/v1", "EndpointSlice", b.EndpointSlice, b.EndpointSliceUID, "borealis"},
		}
		for _, w := range []clusterAutomaticRecoveryWorkloadBinding{b.API, b.Scheduler} {
			items = append(items, objectRef{"deployments/" + w.Deployment, "/apis/apps/v1/namespaces/borealis/deployments/" + w.Deployment, "apps/v1", "Deployment", w.Deployment, w.DeploymentUID, "borealis"},
				objectRef{"replicasets/" + w.ReplicaSet, "/apis/apps/v1/namespaces/borealis/replicasets/" + w.ReplicaSet, "apps/v1", "ReplicaSet", w.ReplicaSet, w.ReplicaSetUID, "borealis"},
				objectRef{"pods/" + w.Pod, "/api/v1/namespaces/borealis/pods/" + w.Pod, "v1", "Pod", w.Pod, w.PodUID, "borealis"})
		}
		for _, item := range items {
			var object clusterNativeObservationObject
			if get(ctx, item.path, &object) != nil || ctx.Err() != nil || !recoveryApplicationExactFields(object) {
				return nil, errClusterConflict
			}
			id, ok := clusterSSHStorageMetadata(object, item.version, item.kind, item.namespace)
			if !ok || id.Name != item.name || id.UID != item.uid {
				return nil, errClusterConflict
			}
			objects[item.key] = object
		}
		if !recoveryApplicationWorkload(objects, b.API, "api-backend", b.Node.NodeName) || !recoveryApplicationWorkload(objects, b.Scheduler, "job-scheduler", b.Node.NodeName) || !recoveryApplicationEndpoint(objects, b) {
			return nil, errClusterConflict
		}
		return objects, nil
	}
	before, err := read()
	if err != nil {
		return fail()
	}
	for _, path := range []string{"/startup", "/live", "/ready"} {
		if probe(ctx, b.PodIP, b.Port, path) != nil || ctx.Err() != nil {
			return fail()
		}
	}
	if probe(ctx, b.ServiceIP, b.Port, "/ready") != nil || ctx.Err() != nil {
		return fail()
	}
	after, err := read()
	if err != nil || !reflect.DeepEqual(before, after) || ctx.Err() != nil {
		return fail()
	}
	return clusterAutomaticRecoveryHealth{NodeName: b.Node.NodeName, NodeUID: b.Node.NodeUID, Node: true, Application: true}, nil
}

func recoveryApplicationEndpoint(objects map[string]map[string]any, b clusterAutomaticRecoveryApplicationBinding) bool {
	pod, service, slice := objects["pods/"+b.API.Pod], objects["service"], objects["slice"]
	if clusterSSHStorageMap(pod, "status")["podIP"] != b.PodIP || clusterSSHStorageMap(service, "spec")["clusterIP"] != b.ServiceIP ||
		!recoveryApplicationSelector(clusterSSHStorageMap(clusterSSHStorageMap(service, "spec"), "selector"), clusterSSHStorageMap(clusterSSHStorageMap(pod, "metadata"), "labels")) ||
		clusterSSHStorageMap(clusterSSHStorageMap(slice, "metadata"), "labels")["kubernetes.io/service-name"] != "api-backend" || slice["addressType"] != "IPv4" {
		return false
	}
	refs, ok := clusterSSHStorageMap(slice, "metadata")["ownerReferences"].([]any)
	if !ok || len(refs) != 1 {
		return false
	}
	owner, ok := refs[0].(map[string]any)
	if !ok || owner["apiVersion"] != "v1" || owner["kind"] != "Service" || owner["name"] != "api-backend" || owner["uid"] != b.ServiceUID || owner["controller"] != true {
		return false
	}
	for _, ports := range []any{clusterSSHStorageMap(service, "spec")["ports"], slice["ports"]} {
		values, ok := ports.([]any)
		if !ok || len(values) != 1 {
			return false
		}
		port, ok := values[0].(map[string]any)
		n, integer := clusterSSHStorageInteger(port["port"])
		if !ok || !integer || n != int64(b.Port) || port["protocol"] != "TCP" {
			return false
		}
	}
	servicePort := clusterSSHStorageMap(service, "spec")["ports"].([]any)[0].(map[string]any)
	slicePort := slice["ports"].([]any)[0].(map[string]any)
	if servicePort["name"] != "http" || servicePort["targetPort"] != "http" || slicePort["name"] != "http" {
		return false
	}
	container := clusterSSHStorageMap(pod, "spec")["containers"].([]any)[0].(map[string]any)
	ports, ok := container["ports"].([]any)
	if !ok {
		return false
	}
	httpPorts := 0
	for _, raw := range ports {
		port, ok := raw.(map[string]any)
		if !ok {
			return false
		}
		if port["name"] == "http" {
			n, valid := clusterSSHStorageInteger(port["containerPort"])
			if !valid || n != int64(b.Port) || port["protocol"] != "TCP" {
				return false
			}
			httpPorts++
		}
	}
	if httpPorts != 1 {
		return false
	}
	endpoints, ok := slice["endpoints"].([]any)
	if !ok || len(endpoints) == 0 || len(endpoints) > 100 {
		return false
	}
	found := 0
	for _, value := range endpoints {
		endpoint, ok := value.(map[string]any)
		if !ok {
			return false
		}
		target := clusterSSHStorageMap(endpoint, "targetRef")
		if endpoint["nodeName"] != b.Node.NodeName && target["uid"] != b.API.PodUID {
			continue
		}
		conditions := clusterSSHStorageMap(endpoint, "conditions")
		if endpoint["nodeName"] != b.Node.NodeName || target["kind"] != "Pod" || target["namespace"] != "borealis" || target["name"] != b.API.Pod || target["uid"] != b.API.PodUID ||
			conditions["ready"] != true || conditions["serving"] != true || conditions["terminating"] != false || !clusterSSHStorageStrings(endpoint["addresses"], b.PodIP) {
			return false
		}
		found++
	}
	return found == 1
}

func recoveryApplicationExactFields(value any) bool {
	return recoveryObjectFields(value, false, "root")
}

func recoveryDatabaseExactFields(value any) bool {
	return recoveryObjectFields(value, true, "root")
}

// Validate each object once. A core/v1 Node's daemon endpoint uses the
// literal JSON field "Port". Keep that spelling local to its schema, even
// when a built-in NodeList omits TypeMeta on individual items.
func recoveryObjectFields(value any, database bool, scope string) bool {
	if native, ok := value.(clusterNativeObservationObject); ok {
		value = map[string]any(native)
	}
	if scope == "kubeletEndpoint" {
		endpoint, ok := value.(map[string]any)
		port, valid := clusterSSHStorageInteger(endpoint["Port"])
		return ok && len(endpoint) == 1 && valid && port > 0 && port <= 65535
	}
	switch object := value.(type) {
	case map[string]any:
		if !clusterNativeObservationFieldNames(object, "apiVersion", "kind", "metadata", "name", "uid", "namespace", "resourceVersion", "deletionTimestamp", "generation", "labels", "spec", "status", "ownerReferences", "controller", "selector", "matchLabels", "template", "replicas", "observedGeneration", "readyReplicas", "availableReplicas", "updatedReplicas", "unavailableReplicas", "terminatingReplicas", "containers", "initContainers", "ephemeralContainers", "hostNetwork", "image", "imageID", "containerID", "nodeName", "phase", "conditions", "type", "ready", "started", "state", "running", "startedAt", "containerStatuses", "podIP", "clusterIP", "ports", "port", "targetPort", "containerPort", "protocol", "addressType", "endpoints", "targetRef", "addresses", "serving", "terminating") ||
			database && !clusterNativeObservationFieldNames(object, "items", "continue", "remainingItemCount", "instances", "readyInstances", "currentPrimary", "targetPrimary", "imageName", "postgresql", "parameters", "synchronous", "method", "number", "dataDurability", "failoverQuorum", "synchronous_commit", "initContainerStatuses", "restartPolicy", "terminated", "exitCode", "reason", "podIPs", "ip") {
			return false
		}
		if scope == "root" && object["apiVersion"] == "v1" && (object["kind"] == "Node" || object["kind"] == "NodeList") {
			scope = object["kind"].(string)
		}
		for key, child := range object {
			next := ""
			switch {
			case scope == "NodeList" && key == "items":
				next = "items"
			case scope == "Node" && key == "status",
				scope == "status" && key == "daemonEndpoints",
				scope == "daemonEndpoints" && key == "kubeletEndpoint":
				next = key
			}
			if !recoveryObjectFields(child, database, next) {
				return false
			}
		}
	case []any:
		for _, child := range object {
			next := ""
			if scope == "items" {
				item, _ := child.(map[string]any)
				if _, ok := clusterSSHListItemType(item, "v1", "Node"); !ok {
					return false
				}
				next = "Node"
			}
			if !recoveryObjectFields(child, database, next) {
				return false
			}
		}
	}
	return true
}
