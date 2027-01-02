package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"io"
	"maps"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	clusterSSHStorageClaimsPath   = "/api/v1/namespaces/borealis/persistentvolumeclaims"
	clusterSSHStoragePodsPath     = "/api/v1/namespaces/borealis/pods?labelSelector=cnpg.io%2Fcluster%3Dborealis-postgres"
	clusterSSHStoragePostgresPath = "/apis/postgresql.cnpg.io/v1/namespaces/borealis/clusters/borealis-postgres"
	clusterSSHStorageVolumePrefix = "/apis/longhorn.io/v1beta2/namespaces/longhorn-system/volumes/"
	clusterSSHStoragePVPrefix     = "/api/v1/persistentvolumes/"
)

var clusterSSHStorageNameRE = regexp.MustCompile(`^[a-z0-9](?:[-a-z0-9]*[a-z0-9])?$`)
var clusterSSHStorageSizeRE = regexp.MustCompile(`^([1-9][0-9]{0,18})(Ki|Mi|Gi|Ti)?$`)
var clusterSSHStorageInstanceRE = regexp.MustCompile(`^borealis-postgres-[1-9][0-9]{0,8}$`)

func clusterSSHStorageName(value string) bool {
	if len(value) < 1 || len(value) > 253 {
		return false
	}
	for _, part := range strings.Split(value, ".") {
		if len(part) > 63 || !clusterSSHStorageNameRE.MatchString(part) {
			return false
		}
	}
	return true
}

// Exact map lookup preserves number types and distinguishes absent/wrong-shaped objects.
func clusterSSHStorageMap(object map[string]any, key string) map[string]any {
	value, _ := object[key].(map[string]any)
	return value
}

func clusterSSHStorageText(m map[string]any, key string) string {
	value, _ := m[key].(string)
	return value
}

// Storage accepts a conservative integer Kubernetes quantity subset. In
// particular, bare bytes are allowed and lowercase m is never interpreted as Mi.
func clusterSSHStorageBytes(value any) (uint64, bool) {
	s, ok := value.(string)
	parts := clusterSSHStorageSizeRE.FindStringSubmatch(s)
	if !ok || parts == nil {
		return 0, false
	}
	n, err := strconv.ParseUint(parts[1], 10, 64)
	factor := map[string]uint64{"": 1, "Ki": 1 << 10, "Mi": 1 << 20, "Gi": 1 << 30, "Ti": 1 << 40}[parts[2]]
	if err != nil || n > math.MaxInt64/factor {
		return 0, false
	}
	return n * factor, true
}

func clusterSSHStorageInteger(value any) (int64, bool) {
	n, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	i, err := strconv.ParseInt(n.String(), 10, 64)
	return i, err == nil && i >= 0 && strconv.FormatInt(i, 10) == n.String()
}

// Raw Kubernetes objects stay private. Decode maps with exact key lookup and
// numbers in one bounded token pass. Reject duplicates, trailing JSON and
// excessive nesting before policy reads any field, then hash canonical bytes.
func clusterSSHStorageObject(raw []byte) (map[string]any, [32]byte, error) {
	object, err := decodeClusterSSHStorageObject(raw)
	if err != nil {
		return nil, [32]byte{}, err
	}
	canonical, err := json.Marshal(object)
	if err != nil {
		return nil, [32]byte{}, clusterbootstrap.ErrPreparationConfig
	}
	return object, sha256.Sum256(canonical), nil
}

// Lists bind the validated, ordered items. Hashing their envelope first would
// calculate an unused digest that includes the collection resourceVersion.
func decodeClusterSSHStorageObject(raw []byte) (map[string]any, error) {
	fail := func() (map[string]any, error) {
		return nil, clusterbootstrap.ErrPreparationConfig
	}
	if len(raw) == 0 || len(raw) > 2<<20 || !utf8.Valid(raw) {
		return fail()
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	value, err := clusterSSHPrivateJSONValue(d, 0)
	object, ok := value.(map[string]any)
	if err != nil || !ok || object == nil {
		return fail()
	}
	if _, err := d.Token(); err != io.EOF {
		return fail()
	}
	return object, nil
}

// Shared private JSON value decoder for Kubernetes receipts and stored-authority
// comparison. Callers own size/UTF-8 bounds and trailing-input validation; public
// request field contracts remain separate.
func clusterSSHPrivateJSONValue(d *json.Decoder, depth int) (any, error) {
	if depth > 32 {
		return nil, clusterbootstrap.ErrPreparationConfig
	}
	token, err := d.Token()
	if err != nil {
		return nil, clusterbootstrap.ErrPreparationConfig
	}
	delim, container := token.(json.Delim)
	if !container {
		return token, nil
	}
	switch delim {
	case '{':
		object := map[string]any{}
		for d.More() {
			token, err := d.Token()
			name, ok := token.(string)
			if err != nil || !ok {
				return nil, clusterbootstrap.ErrPreparationConfig
			}
			if _, exists := object[name]; exists {
				return nil, clusterbootstrap.ErrPreparationConfig
			}
			value, err := clusterSSHPrivateJSONValue(d, depth+1)
			if err != nil {
				return nil, err
			}
			object[name] = value
		}
		if end, err := d.Token(); err != nil || end != json.Delim('}') {
			return nil, clusterbootstrap.ErrPreparationConfig
		}
		return object, nil
	case '[':
		values := []any{}
		for d.More() {
			value, err := clusterSSHPrivateJSONValue(d, depth+1)
			if err != nil {
				return nil, err
			}
			values = append(values, value)
		}
		if end, err := d.Token(); err != nil || end != json.Delim(']') {
			return nil, clusterbootstrap.ErrPreparationConfig
		}
		return values, nil
	default:
		return nil, clusterbootstrap.ErrPreparationConfig
	}
}

type clusterSSHStorageIdentity struct{ Name, UID, Revision string }

func clusterSSHStorageMetadata(object map[string]any, version, kind, namespace string) (clusterSSHStorageIdentity, bool) {
	return checkedKubeMetadata(object, version, kind, namespace, clusterSSHStorageName)
}

func checkedKubeMetadata(object map[string]any, version, kind, namespace string, validName func(string) bool) (clusterSSHStorageIdentity, bool) {
	m := clusterSSHStorageMap(object, "metadata")
	id := clusterSSHStorageIdentity{clusterSSHStorageText(m, "name"), clusterSSHStorageText(m, "uid"), clusterSSHStorageText(m, "resourceVersion")}
	if clusterSSHStorageText(object, "apiVersion") != version || clusterSSHStorageText(object, "kind") != kind ||
		clusterSSHStorageText(m, "namespace") != namespace || !validName(id.Name) || !clusterUUIDRE.MatchString(id.UID) ||
		id.UID == "00000000-0000-0000-0000-000000000000" || len(id.Revision) < 1 || len(id.Revision) > 128 || m["deletionTimestamp"] != nil {
		return id, false
	}
	if ns, exists := m["namespace"]; exists && ns != namespace {
		return id, false
	}
	for _, c := range id.Revision {
		if c < 33 || c > 126 {
			return id, false
		}
	}
	return id, true
}

func clusterSSHStorageList(object map[string]any, kind, namespace string, limit int) ([]map[string]any, bool) {
	version := "v1"
	if kind == "Replica" {
		version = "longhorn.io/v1beta2"
	}
	items, ok := clusterSSHTypedListItems(object, version, kind, limit)
	if !ok {
		return nil, false
	}
	names, uids := map[string]bool{}, map[string]bool{}
	for _, x := range items {
		id, valid := clusterSSHStorageMetadata(x, version, kind, namespace)
		if !valid || names[id.Name] || uids[id.UID] {
			return nil, false
		}
		names[id.Name], uids[id.UID] = true, true
	}
	return items, true
}

// Core Kubernetes lists can carry type information only on the envelope. Fill
// omitted item fields on a private copy after validating the complete list.
// A supplied field must agree, and custom resource items retain explicit types.
func clusterSSHTypedListItems(object map[string]any, version, kind string, limit int) ([]map[string]any, bool) {
	items, ok := object["items"].([]any)
	meta := clusterSSHStorageMap(object, "metadata")
	if !ok || len(items) > limit || clusterSSHStorageText(object, "apiVersion") != version || clusterSSHStorageText(object, "kind") != kind+"List" || meta == nil ||
		!clusterNativeObservationFieldNames(object, "apiVersion", "kind", "items", "metadata") || !clusterNativeObservationFieldNames(meta, "continue", "remainingItemCount") {
		return nil, false
	}
	if value, exists := meta["continue"]; exists && value != "" {
		return nil, false
	}
	if value, exists := meta["remainingItemCount"]; exists {
		n, ok := clusterSSHStorageInteger(value)
		if !ok || n != 0 {
			return nil, false
		}
	}
	result := make([]map[string]any, 0, len(items))
	for _, item := range items {
		x, ok := item.(map[string]any)
		if !ok {
			return nil, false
		}
		x, ok = clusterSSHListItemType(x, version, kind)
		if !ok {
			return nil, false
		}
		result = append(result, x)
	}
	return result, true
}

// Call only after checking the containing list's group, version and kind.
func clusterSSHListItemType(x map[string]any, version, kind string) (map[string]any, bool) {
	if x == nil || !clusterNativeObservationFieldNames(x, "apiVersion", "kind") {
		return nil, false
	}
	itemVersion, hasVersion := x["apiVersion"]
	itemKind, hasKind := x["kind"]
	if (hasVersion && itemVersion != version) || (hasKind && itemKind != kind) {
		return nil, false
	}
	if !hasVersion || !hasKind {
		// The typed built-in list endpoints omit TypeMeta on individual
		// entries. Never infer the type of a custom resource.
		native := version == "v1" || version == "apps/v1" && kind == "Deployment" ||
			version == "batch/v1" && kind == "Job" || version == "storage.k8s.io/v1" && kind == "VolumeAttachment" ||
			version == "discovery.k8s.io/v1" && kind == "EndpointSlice"
		if !native {
			return nil, false
		}
		x = maps.Clone(x)
		x["apiVersion"], x["kind"] = version, kind
	}
	return x, true
}

func clusterSSHStorageStrings(value any, wanted ...string) bool {
	items, ok := value.([]any)
	if !ok || len(items) != len(wanted) {
		return false
	}
	for i, item := range items {
		if item != wanted[i] {
			return false
		}
	}
	return true
}

func clusterSSHStorageEmptyList(value any) bool {
	items, ok := value.([]any)
	return value == nil || (ok && len(items) == 0)
}

func clusterSSHStorageEmptyMap(value any) bool {
	object, ok := value.(map[string]any)
	return value == nil || (ok && len(object) == 0)
}

func clusterSSHStorageEmptyText(value any) bool {
	return value == nil || value == ""
}

func clusterSSHStorageOwner(object map[string]any, owner clusterSSHStorageIdentity) bool {
	refs, ok := clusterSSHStorageMap(object, "metadata")["ownerReferences"].([]any)
	if !ok || len(refs) != 1 {
		return false
	}
	r, ok := refs[0].(map[string]any)
	return ok && r["apiVersion"] == "postgresql.cnpg.io/v1" && r["kind"] == "Cluster" && r["name"] == owner.Name && r["uid"] == owner.UID && r["controller"] == true
}

// All fields are public scalar observations, not a storage reservation or
// provisioning grant. Other claims remain occupied inventory, never free space.
type clusterSSHStorageVolume struct {
	Claim              string `json:"claim"`
	ClaimUID           string `json:"claim_uid"`
	PV                 string `json:"pv"`
	PVUID              string `json:"pv_uid"`
	VolumeUID          string `json:"volume_uid"`
	EngineImage        string `json:"engine_image"`
	CurrentEngineImage string `json:"current_engine_image"`
	StorageClass       string `json:"storage_class"`
	Role               string `json:"role"`
	Node               string `json:"node"`
	Bytes              uint64 `json:"bytes"`
	Replicas           int64  `json:"replicas"`
	DataLocality       string `json:"data_locality"`
	State              string `json:"state"`
	Robustness         string `json:"robustness"`
}

// These are Longhorn's desired/current engine references, not container imageIDs.
// Longhorn initializes CurrentImage even while detached; unequal references
// indicate an unfinished upgrade. Neither field proves a running engine or the
// absence of retained old engine/replica files.
func (v clusterSSHStorageVolume) engineImagesValid() bool {
	return clusterSSHLonghornImageValid(v.EngineImage, "longhorn-engine") && v.CurrentEngineImage == v.EngineImage
}

type clusterSSHStorageRequirements struct {
	LonghornInstanceManagerResources clusterSSHInstanceManagerResources     `json:"longhorn_instance_manager_resources"`
	LonghornPluginResources          clusterSSHLonghornPluginResources      `json:"longhorn_plugin_resources"`
	LonghornSnapshotterResources     clusterSSHLonghornSnapshotterResources `json:"longhorn_snapshotter_resources"`
	LonghornResizerResources         clusterSSHLonghornResizerResources     `json:"longhorn_resizer_resources"`
	LonghornProvisionerResources     clusterSSHLonghornProvisionerResources `json:"longhorn_provisioner_resources"`
	LonghornAttacherResources        clusterSSHLonghornAttacherResources    `json:"longhorn_attacher_resources"`
	LonghornDriverResources          clusterSSHLonghornDriverResources      `json:"longhorn_driver_resources"`
	LonghornUIResources              clusterSSHLonghornUIResources          `json:"longhorn_ui_resources"`
	LonghornManagerResources         clusterSSHLonghornManagerResources     `json:"longhorn_manager_resources"`
	WorkerPolicy                     clusterSSHWorkerPolicy                 `json:"worker_policy"`
	SiteWorkers                      []clusterSSHSiteWorkerResource         `json:"site_workers"`
	PostgresResources                clusterSSHApplicationResource          `json:"postgres_resources"`
	Applications                     []clusterSSHApplicationResource        `json:"applications"`
	LonghornPlugin                   []clusterSSHLonghornPluginMember       `json:"longhorn_plugin"`
	LonghornCSISocketPath            string                                 `json:"longhorn_csi_socket_path"`
	LonghornCSIImages                clusterSSHLonghornCSIImages            `json:"longhorn_csi_images"`
	ReplicaImages                    []clusterSSHStorageReplicaImage        `json:"replica_images"`
	KubeVIP                          clusterSSHKubeVIPConfiguration         `json:"kube_vip"`
	CertManagerWebhookResources      clusterSSHCertManagerResources         `json:"cert_manager_webhook_resources"`
	CertManagerCainjectorResources   clusterSSHCertManagerResources         `json:"cert_manager_cainjector_resources"`
	CertManagerResources             clusterSSHCertManagerResources         `json:"cert_manager_resources"`
	SnapshotResources                clusterSSHSnapshotResources            `json:"snapshot_resources"`
	SystemUpgradeResources           clusterSSHSystemUpgradeResources       `json:"system_upgrade_resources"`
	CNPGOperatorResources            clusterSSHCNPGOperatorResources        `json:"cnpg_operator_resources"`
	CNPGOperatorResolved             string                                 `json:"cnpg_operator_resolved"`
	CNPGOperatorImage                string                                 `json:"cnpg_operator_image"`
	SnapshotControllerImage          string                                 `json:"snapshot_controller_image"`
	SnapshotControllerResolved       string                                 `json:"snapshot_controller_resolved"`
	SystemUpgradeImages              clusterSSHSystemUpgradeImages          `json:"system_upgrade_images"`
	LonghornAttacherImage            clusterSSHSourceExternalImage          `json:"longhorn_attacher_image"`
	LonghornUIResolved               string                                 `json:"longhorn_ui_resolved"`
	LonghornUIImage                  string                                 `json:"longhorn_ui_image"`
	LonghornManagerImages            clusterSSHLonghornManagerImages        `json:"longhorn_manager_images"`
	LonghornDriverImages             clusterSSHLonghornDriverImages         `json:"longhorn_driver_images"`
	CertManagerImages                clusterSSHCertManagerImages            `json:"cert_manager_images"`
	ArtifactReplicaBytes             uint64                                 `json:"artifact_replica_bytes"`
	PostgresInstanceBytes            uint64                                 `json:"postgres_instance_bytes"`
	ConfiguredPostgresInstances      int64                                  `json:"configured_postgres_instances"`
	PostgresImage                    clusterSSHPostgresImage                `json:"postgres_image"`
	Volumes                          []clusterSSHStorageVolume              `json:"volumes"`
	Policy                           clusterSSHStoragePolicy                `json:"policy"`
	observation                      string                                 // Private provenance from the complete source object set; never imported.
}

// Longhorn can bind a strict-local PV to its already observed primary or replica node.
func clusterSSHPostgresVolumeAffinity(raw any, node string) bool {
	if !clusterSSHStorageName(node) {
		return false
	}
	wire, err := json.Marshal(raw)
	want := `{"required":{"nodeSelectorTerms":[{"matchExpressions":[{"key":"kubernetes.io/hostname","operator":"In","values":[` + strconv.Quote(node) + `]}]}]}}`
	return err == nil && string(wire) == want
}

func clusterSSHStorageBoundVolume(claim, pv, volume map[string]any) (clusterSSHStorageVolume, error) {
	v, err := inspectClusterVolumeBinding(claim, pv, volume)
	if err == nil && !textInSet(v.Robustness, "healthy", "degraded", "unknown") {
		return clusterSSHStorageVolume{}, clusterbootstrap.ErrPreparationConfig
	}
	return v, err
}

// Binding remains independently verifiable for an offline retained disk.
// Admission still rejects faulted volumes.
func inspectClusterVolumeBinding(claim, pv, volume map[string]any) (clusterSSHStorageVolume, error) {
	fail := func() (clusterSSHStorageVolume, error) {
		return clusterSSHStorageVolume{}, clusterbootstrap.ErrPreparationConfig
	}
	c, cOK := clusterSSHStorageMetadata(claim, "v1", "PersistentVolumeClaim", "borealis")
	p, pOK := clusterSSHStorageMetadata(pv, "v1", "PersistentVolume", "")
	v, vOK := clusterSSHStorageMetadata(volume, "longhorn.io/v1beta2", "Volume", "longhorn-system")
	cs, ps, vs := clusterSSHStorageMap(claim, "spec"), clusterSSHStorageMap(pv, "spec"), clusterSSHStorageMap(volume, "spec")
	ct, pt, vt := clusterSSHStorageMap(claim, "status"), clusterSSHStorageMap(pv, "status"), clusterSSHStorageMap(volume, "status")
	ref, csi, ks := clusterSSHStorageMap(ps, "claimRef"), clusterSSHStorageMap(ps, "csi"), clusterSSHStorageMap(vt, "kubernetesStatus")
	class := clusterSSHStorageText(cs, "storageClassName")
	if !cOK || !pOK || !vOK || cs["volumeName"] != p.Name || p.Name != v.Name || !clusterSSHStorageName(class) || ps["storageClassName"] != class ||
		ct["phase"] != "Bound" || pt["phase"] != "Bound" || cs["volumeMode"] != "Filesystem" || ps["volumeMode"] != "Filesystem" ||
		ref["apiVersion"] != "v1" || ref["kind"] != "PersistentVolumeClaim" || ref["namespace"] != "borealis" || ref["name"] != c.Name || ref["uid"] != c.UID ||
		csi["driver"] != clusterLonghornCSIDriver || csi["volumeHandle"] != p.Name || csi["fsType"] != "ext4" ||
		ks["namespace"] != "borealis" || ks["pvcName"] != c.Name || ks["pvName"] != p.Name || ks["pvStatus"] != "Bound" ||
		!clusterSSHStorageEmptyList(ct["conditions"]) || !clusterSSHStorageEmptyText(cs["volumeAttributesClassName"]) || !clusterSSHStorageEmptyText(ps["volumeAttributesClassName"]) ||
		vs["frontend"] != "blockdev" || vs["dataEngine"] != "v1" || vs["encrypted"] != false || vs["migratable"] != false ||
		!clusterSSHStorageEmptyList(vs["diskSelector"]) || !clusterSSHStorageEmptyList(vs["nodeSelector"]) {
		return fail()
	}
	if x, exists := csi["readOnly"]; exists && x != false {
		return fail()
	}
	requested, ok := clusterSSHStorageBytes(clusterSSHStorageMap(clusterSSHStorageMap(cs, "resources"), "requests")["storage"])
	capacity, capOK := clusterSSHStorageBytes(clusterSSHStorageMap(ct, "capacity")["storage"])
	pvBytes, pvOK := clusterSSHStorageBytes(clusterSSHStorageMap(ps, "capacity")["storage"])
	volumeBytes, volOK := clusterSSHStorageBytes(vs["size"])
	replicas, repOK := clusterSSHStorageInteger(vs["numberOfReplicas"])
	if !ok || !capOK || !pvOK || !volOK || clusterSSHStorageText(vs, "size") != strconv.FormatUint(volumeBytes, 10) || requested != capacity || capacity != pvBytes || pvBytes != volumeBytes ||
		!repOK || (replicas != 1 && replicas != 3) {
		return fail()
	}
	mode, locality := clusterSSHStorageText(vs, "accessMode"), clusterSSHStorageText(vs, "dataLocality")
	access := "ReadWriteOnce"
	if mode == "rwx" {
		access = "ReadWriteMany"
	} else if mode != "rwo" {
		return fail()
	}
	if !clusterSSHStorageStrings(cs["accessModes"], access) || !clusterSSHStorageStrings(ps["accessModes"], access) ||
		(locality != "disabled" && locality != "strict-local") || (locality == "strict-local" && (replicas != 1 || mode != "rwo")) {
		return fail()
	}
	state, robustness := clusterSSHStorageText(vt, "state"), clusterSSHStorageText(vt, "robustness")
	if !textInSet(state, "attached", "detached") || !textInSet(robustness, "healthy", "degraded", "unknown", "faulted") {
		return fail()
	}
	result := clusterSSHStorageVolume{Claim: c.Name, ClaimUID: c.UID, PV: p.Name, PVUID: p.UID, VolumeUID: v.UID, StorageClass: class, Role: "other", Bytes: capacity, Replicas: replicas, DataLocality: locality, State: state, Robustness: robustness,
		EngineImage: clusterSSHStorageText(vs, "image"), CurrentEngineImage: clusterSSHStorageText(vt, "currentImage")}
	if !result.engineImagesValid() {
		return fail()
	}
	return result, nil
}
