package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
)

// The fresh host launcher alone observes this path. The controller's Service
// reader is scoped to api-backend. Never substitute controller or host SQL.
const (
	initialRWService     = "borealis-postgres-rw"
	initialRWServicePath = "/api/v1/namespaces/borealis/services/" + initialRWService
	initialRWSlicePath   = "/apis/discovery.k8s.io/v1/namespaces/borealis/endpointslices?labelSelector=kubernetes.io%2Fservice-name%3D" + initialRWService
)

const initialAppSecret = "borealis-postgres-app"
const initialAppPath = initialSecretPrefix + initialAppSecret

// CNPG 1.30.3 can leave an unowned namesake untouched. Only the original
// authorized host asks for metadata. Neither the controller nor this client
// receives a copy of the credential from the operator.
type initialAppMetadata struct {
	clusterNativeObservationObject
	missing bool
}

func (*initialAppMetadata) partialMetadataPath() string { return initialAppPath }

func (o *initialAppMetadata) readMissing(path string, body io.Reader) error {
	missing, err := originalResourceMissing(path, initialSecretPrefix, "secrets", "", body)
	o.missing = missing
	return err
}

var errInitialCredentialPending = errors.New("waiting for CNPG application credential reconciliation")

func readInitialAppMetadata(ctx context.Context, k *kubernetesAPIClient) (initialAppMetadata, error) {
	var o initialAppMetadata
	if k.clusterSSHPrivateJSON(ctx, http.MethodGet, initialAppPath, nil, &o) != nil ||
		ctx.Err() != nil || o.missing != (o.clusterNativeObservationObject == nil) || (!o.missing && len(o.clusterNativeObservationObject) != 3) {
		return initialAppMetadata{}, errInitialNative
	}
	return o, nil
}

// A nil Cluster requires positive absence immediately before creation. An
// existing installation, restore or update may not use this fresh-only path.
func observeInitialCredential(ctx context.Context, k *kubernetesAPIClient, cluster map[string]any) (clusterSSHStorageIdentity, error) {
	var none clusterSSHStorageIdentity
	o, err := readInitialAppMetadata(ctx, k)
	if err != nil {
		return none, err
	}
	if cluster == nil {
		if !o.missing {
			return none, errInitialNative
		}
		return none, nil
	}
	obj := o.clusterNativeObservationObject
	owner, ok := clusterSSHStorageMetadata(cluster, "postgresql.cnpg.io/v1", "Cluster", "borealis")
	if !ok || owner.Name != "borealis-postgres" || !initialGeneratedCredential(clusterSSHStorageMap(cluster, "spec")) {
		return none, errInitialNative
	}
	if o.missing {
		return none, errInitialCredentialPending
	}
	id, ok := clusterSSHStorageMetadata(obj, "meta.k8s.io/v1", "PartialObjectMetadata", "borealis")
	labels := clusterSSHStorageMap(clusterSSHStorageMap(obj, "metadata"), "labels")
	if !ok || id.Name != initialAppSecret || id.UID == owner.UID || !clusterSSHStorageOwner(obj, owner) ||
		labels["cnpg.io/cluster"] != owner.Name || labels["cnpg.io/userType"] != "app" ||
		labels["app.kubernetes.io/managed-by"] != "cloudnative-pg" || labels["cnpg.io/reload"] != "true" {
		return none, errInitialNative
	}
	// A rotation can precede the operator's status update. Wait without
	// accepting old status, replacing a Secret or retrying a pending mutation.
	versions := clusterSSHStorageMap(clusterSSHStorageMap(cluster, "status"), "secretsResourceVersion")
	if id.Revision != versions["applicationSecretVersion"] {
		return none, errInitialCredentialPending
	}
	return id, nil
}

func initialGeneratedCredential(spec map[string]any) bool {
	bootstrap := clusterSSHStorageMap(spec, "bootstrap")
	init := clusterSSHStorageMap(bootstrap, "initdb")
	_, supplied := init["secret"]
	return !supplied && len(bootstrap) == 1 && init["database"] == "borealis" && init["owner"] == "borealis"
}

type initialSQLRoute struct {
	service, pod, address string
	credential            clusterSSHStorageIdentity
}

// Check both ends of the Service binding. The helper separately checks
// inet_server_addr(), role, database, system identity and RW authority in SQL.
// Unrelated resourceVersion or EndpointSlice repartitioning is immaterial.
func (l initialSQLLauncher) route(ctx context.Context, storage firstDatabase, m topologyMember) (initialSQLRoute, error) {
	var none initialSQLRoute
	if !protectedBuild || l.kube == nil || !vipScopeUUID(storage.ClusterUID) || storage.NodeID != m.NodeID || storage.SystemID == 0 ||
		!clusterSSHStorageName(m.Name) || ctx.Err() != nil {
		return none, errInitialNative
	}
	get := initialKubeReader(ctx, l.kube)
	cluster, err := get(clusterSSHStoragePostgresPath)
	owner, ok := clusterSSHStorageMetadata(cluster, "postgresql.cnpg.io/v1", "Cluster", "borealis")
	status := clusterSSHStorageMap(cluster, "status")
	primary := clusterSSHStorageText(status, "currentPrimary")
	if err != nil || !ok || owner.UID != storage.ClusterUID || owner.Name != "borealis-postgres" ||
		!clusterSSHStorageInstanceRE.MatchString(primary) || status["targetPrimary"] != primary ||
		status["systemID"] != strconv.FormatUint(storage.SystemID, 10) || status["instances"] != json.Number("1") ||
		status["readyInstances"] != json.Number("1") || clusterSSHStorageMap(cluster, "spec")["instances"] != json.Number("1") {
		return none, errInitialNative
	}
	credential, err := observeInitialCredential(ctx, l.kube, cluster)
	if err != nil {
		return none, err
	}
	service, err := get(initialRWServicePath)
	svc, ok := clusterSSHStorageMetadata(service, "v1", "Service", "borealis")
	spec := clusterSSHStorageMap(service, "spec")
	selector := clusterSSHStorageMap(spec, "selector")
	if err != nil || !ok || svc.Name != initialRWService || !clusterSSHStorageOwner(service, owner) ||
		spec["type"] != "ClusterIP" || !recoveryApplicationIP(clusterSSHStorageText(spec, "clusterIP")) || spec["externalName"] != nil ||
		(spec["publishNotReadyAddresses"] != nil && spec["publishNotReadyAddresses"] != false) ||
		len(selector) != 2 || selector["cnpg.io/cluster"] != owner.Name || selector["cnpg.io/instanceRole"] != "primary" {
		return none, errInitialNative
	}
	list, err := get(initialRWSlicePath)
	slices, ok := clusterSSHTypedListItems(list, "discovery.k8s.io/v1", "EndpointSlice", 1)
	if err != nil || !ok || len(slices) != 1 {
		return none, errInitialNative
	}
	slice := slices[0]
	meta := clusterSSHStorageMap(slice, "metadata")
	refs, endpoints := anySlice(meta["ownerReferences"]), anySlice(slice["endpoints"])
	if _, ok := clusterSSHStorageMetadata(slice, "discovery.k8s.io/v1", "EndpointSlice", "borealis"); !ok || slice["addressType"] != "IPv4" ||
		clusterSSHStorageMap(meta, "labels")["kubernetes.io/service-name"] != svc.Name || len(refs) != 1 || len(endpoints) != 1 {
		return none, errInitialNative
	}
	ref, _ := refs[0].(map[string]any)
	if ref["apiVersion"] != "v1" || ref["kind"] != "Service" || ref["uid"] != svc.UID || ref["name"] != svc.Name || ref["controller"] != true {
		return none, errInitialNative
	}
	for i, source := range []map[string]any{spec, slice} {
		ports := anySlice(source["ports"])
		if len(ports) != 1 {
			return none, errInitialNative
		}
		port, _ := ports[0].(map[string]any)
		if port["name"] != "postgres" || port["protocol"] != "TCP" || port["port"] != json.Number("5432") || (i == 0 && port["targetPort"] != json.Number("5432")) {
			return none, errInitialNative
		}
	}
	endpoint, _ := endpoints[0].(map[string]any)
	target, conditions := clusterSSHStorageMap(endpoint, "targetRef"), clusterSSHStorageMap(endpoint, "conditions")
	if endpoint["nodeName"] != m.Name || target["kind"] != "Pod" || target["namespace"] != "borealis" || target["name"] != primary ||
		conditions["ready"] != true || conditions["serving"] != true || conditions["terminating"] != false {
		return none, errInitialNative
	}
	pod, err := get("/api/v1/namespaces/borealis/pods/" + primary)
	id, ok := clusterSSHStorageMetadata(pod, "v1", "Pod", "borealis")
	state, ps := clusterSSHStorageMap(pod, "status"), clusterSSHStorageMap(pod, "spec")
	ip := clusterSSHStorageText(state, "podIP")
	if err != nil || !ok || id.Name != primary || id.UID != target["uid"] || !clusterSSHStorageOwner(pod, owner) ||
		!recoveryApplicationSelector(selector, clusterSSHStorageMap(clusterSSHStorageMap(pod, "metadata"), "labels")) ||
		ps["nodeName"] != m.Name || (ps["hostNetwork"] != nil && ps["hostNetwork"] != false) ||
		state["phase"] != "Running" || !validSourceConditions(state) || !sourceConditionTrue(state, "Ready") ||
		!recoveryApplicationIP(ip) || ip == spec["clusterIP"] || !clusterSSHStorageStrings(endpoint["addresses"], ip) {
		return none, errInitialNative
	}
	return initialSQLRoute{service: svc.UID, pod: id.UID, address: ip, credential: credential}, ctx.Err()
}
