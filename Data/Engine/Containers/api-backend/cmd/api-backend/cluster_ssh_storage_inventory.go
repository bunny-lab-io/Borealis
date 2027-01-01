package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
)

// Kubelet can leave completed infrastructure Pods after a node restart.
// Exclude only terminal phases before the API applies the list limit. Pending
// and unknown Pods remain visible and still fail readiness checks.
// Worker ownership and database membership use their own unfiltered evidence.
const clusterSSHInfrastructurePodsSelector = "&fieldSelector=status.phase%21%3DSucceeded%2Cstatus.phase%21%3DFailed%2Cspec.nodeName%3D"

type clusterSSHStorageObservation struct {
	Requirements clusterSSHStorageRequirements
	receipts     map[string][32]byte
	usage        map[string]clusterSSHStorageUsage
}

func clusterSSHStorageListReceipt(object map[string]any, kind, namespace string, limit int) ([]map[string]any, [32]byte, error) {
	items, ok := clusterSSHStorageList(object, kind, namespace, limit)
	if !ok {
		return nil, [32]byte{}, clusterbootstrap.ErrPreparationConfig
	}
	slices.SortFunc(items, func(a, b map[string]any) int {
		return strings.Compare(clusterSSHStorageText(clusterSSHStorageMap(a, "metadata"), "name"), clusterSSHStorageText(clusterSSHStorageMap(b, "metadata"), "name"))
	})
	raw, err := json.Marshal(items)
	if err != nil {
		return nil, [32]byte{}, clusterbootstrap.ErrPreparationConfig
	}
	return items, sha256.Sum256(raw), nil
}

// No raw Kubernetes object or diagnostic survives the collection. Receipts
// bind object contents, with separately sampled Longhorn usage counters.
// List ordering and collection resourceVersion are not individual changes.
func observeClusterSSHStorage(ctx context.Context, source clusterSSHSourceCohort,
	getJSON func(context.Context, string, any) error) (clusterSSHStorageObservation, error) {
	value, rejected := collectClusterSSHStorage(ctx, source, getJSON)
	if rejected != "" {
		return clusterSSHStorageObservation{}, clusterbootstrap.ErrPreparationConfig
	}
	return value, nil
}

// Return only fixed check and reason labels. The private reader can encounter
// Secrets, report bodies, and object names that must never enter an event.
func collectClusterSSHStorage(ctx context.Context, source clusterSSHSourceCohort,
	getJSON func(context.Context, string, any) error) (clusterSSHStorageObservation, string) {
	return collectClusterSSHStorageTrace(ctx, source, getJSON, nil)
}
func collectClusterSSHStorageTrace(ctx context.Context, source clusterSSHSourceCohort,
	getJSON func(context.Context, string, any) error, trace storageTrace) (clusterSSHStorageObservation, string) {
	return collectClusterSSHStorageFor(ctx, source, getJSON, trace, false)
}

// Execution needs the serving database, bound volumes, CSI custody and VIP.
// The application and add-on resource census belongs to qualification only.
func collectClusterSSHStorageFor(ctx context.Context, source clusterSSHSourceCohort,
	getJSON func(context.Context, string, any) error, trace storageTrace, executing bool) (clusterSSHStorageObservation, string) {
	var reason string
	fail := func(check string) (clusterSSHStorageObservation, string) {
		return clusterSSHStorageObservation{}, check + reason
	}
	if getJSON == nil || ctx.Err() != nil || len(source.Members) < 1 || len(source.Members) > 2 {
		return fail("source members")
	}
	result := clusterSSHStorageObservation{receipts: map[string][32]byte{}, usage: map[string]clusterSSHStorageUsage{}}
	writers, _ := ctx.Value(joiningHeartbeatWritersKey{}).(joiningHeartbeatWriters)
	// Resource sizing and image policy consume the same Deployment in this
	// synchronous observation. Never share it with another call or authority.
	deployments := make(map[string]map[string]any)
	read := func(path string) (map[string]any, error) {
		reason = ""
		if object, ok := deployments[path]; ok {
			return object, ctx.Err()
		}
		var raw json.RawMessage
		err := getJSON(ctx, path, &raw)
		if err == errClusterSSHCNPGConfigAbsent && clusterSSHCNPGOptionalConfigPath(path) && ctx.Err() == nil {
			result.receipts[path] = sha256.Sum256([]byte("CNPG configuration absent: " + path))
			trace.add(path, result.receipts[path], "ConfigMap", nil)
			return nil, nil
		}
		if err != nil || ctx.Err() != nil {
			reason = " read failed"
			return nil, clusterbootstrap.ErrPreparationConfig
		}
		object, digest, err := clusterSSHStorageObject(raw)
		if err != nil {
			reason = " invalid object"
			return nil, err
		}
		digest, usage, err := clusterSSHStorageTelemetryReceipt(path, object, digest, voterWriters{joining: writers, survivors: source.Members})
		if err != nil {
			reason = " invalid telemetry"
			return nil, err
		}
		if usage != nil {
			if previous, seen := result.usage[path]; seen && !usage.consistentWith(previous) {
				reason = " usage changed"
				return nil, clusterbootstrap.ErrPreparationConfig
			}
			result.usage[path] = *usage
		}
		if !executing && strings.Contains(path, "/deployments/") {
			deployments[path] = object
		}
		result.receipts[path] = digest
		trace.add(path, digest, clusterSSHStorageText(object, "kind"), []map[string]any{object})
		return object, nil
	}
	var sharedPV map[string]any
	var sharedReplicas []map[string]any
	var sharedReplicaPath string
	readList := func(path, kind, namespace string, limit int) ([]map[string]any, error) {
		reason = ""
		var raw json.RawMessage
		if err := getJSON(ctx, path, &raw); err != nil || ctx.Err() != nil {
			reason = " read failed"
			return nil, clusterbootstrap.ErrPreparationConfig
		}
		object, err := decodeClusterSSHStorageObject(raw)
		if err != nil {
			reason = " invalid object"
			return nil, err
		}
		items, digest, err := clusterSSHStorageListReceipt(object, kind, namespace, limit)
		if err == nil {
			result.receipts[path] = digest
			trace.add(path, digest, kind, items)
			if path == sharedReplicaPath {
				sharedReplicas = items
			}
		} else {
			reason = " invalid list"
		}
		return items, err
	}
	if !executing {
		applications, err := observeClusterSSHApplicationResources(read)
		if err != nil {
			return fail("application resource limits")
		}
		result.Requirements.Applications = applications
		workers, err := observeClusterSSHSiteWorkerResources(readList, source)
		if err != nil {
			return fail("site worker resources")
		}
		result.Requirements.SiteWorkers = workers
		policy, err := observeClusterSSHWorkerPolicy(read)
		if err != nil {
			return fail("worker policy")
		}
		result.Requirements.WorkerPolicy = policy
	}
	cluster, err := read(clusterSSHStoragePostgresPath)
	if err != nil {
		return fail("PostgreSQL cluster")
	}
	pods, err := readList(clusterSSHStoragePodsPath, "Pod", "borealis", 3)
	if err != nil || len(pods) != len(source.Members) {
		return fail("PostgreSQL pod count")
	}

	pg, rejected := clusterSSHPostgresRuntimeFor(source, cluster, pods)
	if rejected != "" {
		return fail(rejected)
	}
	result.Requirements.PostgresImage = pg.Image
	result.Requirements.PostgresResources = pg.Resources
	owner, pgBytes, pgClass, instances, activeClaims := pg.Owner, pg.Bytes, pg.Class, pg.Instances, pg.Claims
	claims, err := readList(clusterSSHStorageClaimsPath, "PersistentVolumeClaim", "borealis", 16)
	if err != nil || len(claims) < len(pods)+1 {
		return fail("persistent volume claim count")
	}
	seenPV, seenPVUID, seenVolumeUID := map[string]bool{}, map[string]bool{}, map[string]bool{}
	pinnedPostgresNodes := map[string]bool{}
	artifactFound := false
	activeFound := 0
	for _, claim := range claims {
		cs := clusterSSHStorageMap(claim, "spec")
		id, _ := clusterSSHStorageMetadata(claim, "v1", "PersistentVolumeClaim", "borealis")
		pvName := clusterSSHStorageText(cs, "volumeName")
		if !clusterSSHStorageName(pvName) || seenPV[pvName] {
			return fail("persistent volume names")
		}
		seenPV[pvName] = true
		pv, err := read(clusterSSHStoragePVPrefix + pvName)
		if err != nil {
			return fail("persistent volume")
		}
		volume, err := read(clusterSSHStorageVolumePrefix + pvName)
		if err != nil {
			return fail("Longhorn volume")
		}
		value, err := inspectClusterVolumeBinding(claim, pv, volume)
		if err != nil || seenPVUID[value.PVUID] || seenVolumeUID[value.VolumeUID] {
			return fail("bound volume identity")
		}
		seenPVUID[value.PVUID], seenVolumeUID[value.VolumeUID] = true, true
		if _, serving := activeClaims[id.Name]; !serving && retainedReplicaInventory(owner, claim, pv, volume, value) {
			value.Role = "retained"
		} else if value.Robustness == "faulted" {
			return fail("faulted volume without fenced retirement evidence")
		} else if id.Name == clusterSharedArtifactPVCName {
			if !clusterSSHStorageEmptyList(clusterSSHStorageMap(claim, "metadata")["ownerReferences"]) || !clusterSSHStorageStrings(cs["accessModes"], "ReadWriteMany") || value.DataLocality != "disabled" || value.Replicas < int64(len(source.Members)) || value.State != "attached" || !textInSet(value.Robustness, "healthy", "degraded") {
				return fail("shared artifact volume health and placement")
			}
			artifactFound = true
			if len(source.Members) == 2 && !executing {
				sharedPV = pv
				sharedReplicaPath = clusterSSHStorageReplicasPath(pvName)
			}
			value.Role = "artifacts"
			result.Requirements.ArtifactReplicaBytes = value.Bytes
		} else if node, active := activeClaims[id.Name]; active {
			vs, vt := clusterSSHStorageMap(volume, "spec"), clusterSSHStorageMap(volume, "status")
			if !clusterSSHStorageOwner(claim, owner) || value.Bytes != pgBytes || value.StorageClass != pgClass || value.DataLocality != "strict-local" || value.Replicas != 1 ||
				value.State != "attached" || value.Robustness != "healthy" || vs["nodeID"] != node || vt["currentNodeID"] != node {
				return fail("PostgreSQL volume health and placement")
			}
			value.Role, value.Node = "postgres", node
			activeFound++
		}
		affinity := clusterSSHStorageMap(pv, "spec")["nodeAffinity"]
		if value.Role != "retained" && !clusterSSHStorageEmptyMap(affinity) {
			// Only a healthy, owned strict-local PostgreSQL volume has an observed Node.
			if value.Role != "postgres" || !clusterSSHPostgresVolumeAffinity(affinity, value.Node) {
				return fail("PostgreSQL volume affinity")
			}
			pinnedPostgresNodes[value.Node] = true
		}
		result.Requirements.Volumes = append(result.Requirements.Volumes, value)
	}
	if !artifactFound || activeFound != len(activeClaims) || ctx.Err() != nil {
		return fail("serving volume coverage")
	}
	result.Requirements.ReplicaImages, err = observeClusterSSHStorageReplicaImages(readList, result.Requirements.Volumes)
	if err != nil {
		return fail("Longhorn replica images")
	}
	result.Requirements.PostgresInstanceBytes = pgBytes
	result.Requirements.ConfiguredPostgresInstances = instances
	result.Requirements.Policy, err = observeClusterSSHStoragePolicy(read, result.Requirements.Volumes, !executing)
	if err != nil {
		return fail("Longhorn storage policy")
	}
	if !executing {
		result.Requirements.CertManagerImages, err = observeClusterSSHCertManagerImages(read)
		if err != nil {
			return fail("cert-manager images")
		}
		result.Requirements.CertManagerImages, result.Requirements.CertManagerResources, result.Requirements.CertManagerWebhookResources, result.Requirements.CertManagerCainjectorResources, err = observeClusterSSHCertManagerRuntime(read, readList, source, result.Requirements.CertManagerImages)
		if err != nil {
			return fail("cert-manager runtime")
		}
	}
	result.Requirements.LonghornDriverImages, result.Requirements.LonghornDriverResources, err = observeClusterSSHLonghornDriverImages(read, readList, source)
	if err != nil {
		return fail("Longhorn driver")
	}
	result.Requirements.LonghornAttacherImage, result.Requirements.LonghornCSISocketPath, result.Requirements.LonghornAttacherResources, err = observeClusterSSHLonghornAttacherImage(read, readList, source, result.Requirements.LonghornDriverImages)
	if err != nil {
		return fail("Longhorn CSI attacher")
	}
	result.Requirements.LonghornCSIImages, result.Requirements.LonghornProvisionerResources, result.Requirements.LonghornResizerResources, result.Requirements.LonghornSnapshotterResources, err = observeClusterSSHLonghornCSIImages(read, readList, source, result.Requirements.LonghornDriverImages, result.Requirements.LonghornCSISocketPath)
	if err != nil {
		return fail("Longhorn CSI controllers")
	}
	result.Requirements.LonghornPlugin, result.Requirements.LonghornPluginResources, err = observeClusterSSHLonghornPlugin(read, readList, source, result.Requirements.LonghornDriverImages, result.Requirements.LonghornCSISocketPath)
	if err != nil {
		return fail("Longhorn CSI plugin")
	}
	if !executing {
		result.Requirements.LonghornManagerImages, result.Requirements.LonghornManagerResources, err = observeClusterSSHLonghornManagerImages(read, readList, source, result.Requirements.LonghornDriverImages)
		if err != nil {
			return fail("Longhorn manager")
		}
		result.Requirements.LonghornInstanceManagerResources, err = observeClusterSSHInstanceManagers(read, readList, source, result.Requirements.LonghornManagerImages, pinnedPostgresNodes)
		if err != nil {
			return fail("Longhorn instance managers")
		}
		result.Requirements.LonghornUIImage, result.Requirements.LonghornUIResolved, result.Requirements.LonghornUIResources, err = observeClusterSSHLonghornUIImage(read, readList, source)
		if err != nil {
			return fail("Longhorn UI")
		}
		result.Requirements.SystemUpgradeImages, result.Requirements.SystemUpgradeResources, err = observeClusterSSHSystemUpgradeImages(read, readList, source)
		if err != nil {
			return fail("system upgrade controller")
		}
		result.Requirements.CNPGOperatorImage, err = observeClusterSSHCNPGOperatorImage(read, result.Requirements.PostgresImage.Bootstrap)
		if err != nil {
			return fail("CNPG operator image")
		}
		result.Requirements.CNPGOperatorResolved, result.Requirements.CNPGOperatorResources, err = observeClusterSSHCNPGOperatorRuntime(read, readList, source, result.Requirements.CNPGOperatorImage, result.Requirements.PostgresImage.Bootstrap)
		if err != nil {
			return fail("CNPG operator runtime")
		}
		result.Requirements.SnapshotControllerImage, err = observeClusterSSHSnapshotControllerImage(read)
		if err != nil {
			return fail("snapshot controller image")
		}
		result.Requirements.SnapshotControllerResolved, result.Requirements.SnapshotResources, err = observeClusterSSHSnapshotControllerRuntime(read, readList, source, result.Requirements.SnapshotControllerImage)
		if err != nil {
			return fail("snapshot controller runtime")
		}
	}
	result.Requirements.KubeVIP, err = observeClusterSSHKubeVIP(read, readList, source)
	if err != nil {
		return fail("kube-vip runtime")
	}
	// Canonical map order binds every full object receipt without exporting raw
	// objects, names of unrelated resources, revisions or private annotations.
	wire, err := json.Marshal(result.receipts)
	if err != nil || ctx.Err() != nil {
		return fail("inventory receipt")
	}
	digest := sha256.Sum256(wire)
	result.Requirements.observation = hex.EncodeToString(digest[:])
	// Preserve the complete observation above. Only the private comparison
	// between validated replacement reads uses the shared volume's custody.
	if sharedPV != nil && !result.bindSharedStorageInputs(source, sharedPV, sharedReplicas) {
		return fail("shared storage custody")
	}
	return result, ""
}

// Fixed GET-only transport uses existing controller TLS/token and existing
// PVC/PV/Pod/CNPG/Longhorn reads plus GET-only provisioning policy permissions.
func (c *kubernetesAPIClient) getClusterSSHStorageJSON(ctx context.Context, path string, out any) error {
	valid := path == clusterSSHInstancePolicyPath || path == clusterSSHInstanceBindingPath || clusterSSHInstanceNamedPathValid(path) || clusterSSHInstancePodsPathValid(path) || path == clusterSSHWorkerSecretPath || clusterSSHSiteWorkerPodsPathValid(path) || clusterSSHApplicationDeploymentPathValid(path) || clusterSSHCertManagerPodsPathValid(path) || clusterSSHCertManagerReplicaSetPathValid(path) || clusterSSHSnapshotPodsPathValid(path) || clusterSSHSnapshotReplicaSetPathValid(path) || clusterSSHCNPGPodsPathValid(path) || clusterSSHCNPGReplicaSetPathValid(path) || clusterSSHSystemUpgradePodsPathValid(path) || clusterSSHSystemUpgradeReplicaSetPathValid(path) || path == clusterSSHLonghornPluginPath || clusterSSHLonghornPluginPodsPathValid(path) || clusterSSHLonghornCSIPathValid(path) || path == clusterSSHLonghornAttacherPath || clusterSSHLonghornAttacherPodsPathValid(path) || clusterSSHLonghornAttacherReplicaSetPathValid(path) || clusterSSHLonghornDriverPodsPathValid(path) || clusterSSHLonghornDriverReplicaSetPathValid(path) || clusterSSHLonghornUIPodsPathValid(path) || clusterSSHLonghornUIReplicaSetPathValid(path) || slices.ContainsFunc(clusterSSHCertManagerDeployments, func(name string) bool { return path == clusterSSHCertManagerDeploymentPrefix+name }) || clusterSSHStorageReplicasPathValid(path) || clusterSSHLonghornManagerPodsPathValid(path) || clusterSSHKubeVIPPodsPathValid(path) || path == clusterSSHKubeVIPPath || path == clusterSSHCNPGOperatorPath || clusterSSHCNPGOptionalConfigPath(path) || path == clusterSSHSnapshotControllerPath || path == clusterSSHSystemUpgradePath || path == clusterSSHSystemUpgradeConfigPath || path == clusterSSHLonghornUIPath || path == clusterSSHLonghornManagerPath || path == clusterSSHLonghornDriverPath || path == clusterSSHStorageClaimsPath || path == clusterSSHStoragePodsPath || path == clusterSSHStoragePostgresPath || path == "/api/v1/namespaces/kube-system" || path == "/api/v1/nodes"
	for _, prefix := range []string{clusterSSHStoragePVPrefix, clusterSSHStorageVolumePrefix, clusterSSHStorageClassPrefix} {
		if strings.HasPrefix(path, prefix) {
			valid = clusterSSHStorageName(strings.TrimPrefix(path, prefix))
			break
		}
	}
	if strings.HasPrefix(path, clusterSSHStorageSettingPrefix) {
		valid = path == clusterSSHInstanceCPUPath || slices.Contains(clusterSSHStoragePolicySettings, strings.TrimPrefix(path, clusterSSHStorageSettingPrefix)) || slices.Contains(clusterSSHLonghornImageSettings, strings.TrimPrefix(path, clusterSSHStorageSettingPrefix))
	}
	if !valid {
		return clusterbootstrap.ErrPreparationConfig
	}
	return c.clusterSSHPrivateJSON(ctx, http.MethodGet, path, nil, out)
}

// Approved emergency removal converges to two configured instances. Existing
// three-instance plans still require the exact two healthy source Pods.
func validSourceDatabaseSize(members int, instances int64) bool {
	return members == 1 && instances == 1 || members == 2 && (instances == 2 || instances == 3)
}

// A retired replica consumes capacity. It provides no availability, backup,
// free space or authority to reuse the old disk, even on the same hostname.
func retainedReplicaInventory(owner clusterSSHStorageIdentity, claim, pv, volume map[string]any, v clusterSSHStorageVolume) bool {
	meta := clusterSSHStorageMap(claim, "metadata")
	labels, ann := clusterSSHStorageMap(meta, "labels"), clusterSSHStorageMap(meta, "annotations")
	parts := strings.Split(clusterSSHStorageText(ann, removalClaimReceipt), "/")
	ps := clusterSSHStorageMap(pv, "spec")
	vs, vt := clusterSSHStorageMap(volume, "spec"), clusterSSHStorageMap(volume, "status")
	return len(parts) == 4 && vipScopeUUID(parts[0]) && parts[1] == owner.UID && vipScopeUUID(parts[2]) && parts[3] == v.ClaimUID &&
		removableInstance(v.Claim) && v.PV == "pvc-"+v.ClaimUID && v.StorageClass == "borealis-longhorn-local" && v.DataLocality == "strict-local" && v.Replicas == 1 && v.State == "detached" &&
		clusterSSHStorageEmptyList(meta["ownerReferences"]) && ann["cnpg.io/pvcStatus"] == "detached" && labels["cnpg.io/cluster"] == owner.Name && labels["cnpg.io/instanceName"] == v.Claim && labels["cnpg.io/pvcRole"] == "PG_DATA" && labels["cnpg.io/instanceRole"] == "replica" &&
		ps["persistentVolumeReclaimPolicy"] == "Retain" && vs["nodeID"] == "" && vt["currentNodeID"] == "" && clusterSSHStorageEmptyText(vt["pendingNodeID"])
}

// Shared by capacity qualification and archive selection. The caller validates
// complete typed lists. Revisions are required for native reads but are not
// identities of an approved artifact.
type clusterSSHPostgresRuntime struct {
	unavailable     string // Settled runtime only. Never a Ready replica or an expansion witness.
	Owner           clusterSSHStorageIdentity
	Image           clusterSSHPostgresImage
	Resources       clusterSSHApplicationResource
	Bytes           uint64
	Class           string
	Instances       int64
	Claims, PodUIDs map[string]string
}

func clusterSSHPostgresRuntimeFor(source clusterSSHSourceCohort, cluster map[string]any, pods []map[string]any) (clusterSSHPostgresRuntime, string) {
	return observePostgresPlacements(source, cluster, pods, false, false)
}

// Three active placements are only admissible in the protected post-scale
// observer. The existing SSH source still requires one or two members.
func observePostgresPlacements(source clusterSSHSourceCohort, cluster map[string]any, pods []map[string]any, expanded, admitted bool) (clusterSSHPostgresRuntime, string) {
	fail := func(reason string) (clusterSSHPostgresRuntime, string) { return clusterSSHPostgresRuntime{}, reason }
	if len(pods) != len(source.Members) || (expanded && len(pods) != 3) || (!expanded && (len(pods) < 1 || len(pods) > 2)) {
		return fail("PostgreSQL pod count")
	}
	pg := clusterSSHPostgresRuntime{PodUIDs: map[string]string{}}
	owner, ok := clusterSSHStorageMetadata(cluster, "postgresql.cnpg.io/v1", "Cluster", "borealis")
	spec, status := clusterSSHStorageMap(cluster, "spec"), clusterSSHStorageMap(cluster, "status")
	storage := clusterSSHStorageMap(spec, "storage")
	pgBytes, sizeOK := clusterSSHStorageBytes(storage["size"])
	pgClass := clusterSSHStorageText(storage, "storageClass")
	instances, instancesOK := clusterSSHStorageInteger(spec["instances"])
	ready, readyOK := clusterSSHStorageInteger(status["readyInstances"])
	// Keep all three assignments, even during a loss of readiness. Only the
	// fully admitted pair may continue with one known, unready standby.
	degraded := expanded && admitted && ready == 2
	if !ok || owner.Name != "borealis-postgres" || !sizeOK || !clusterSSHStorageName(pgClass) || !instancesOK || (expanded && instances != 3) || (!expanded && !validSourceDatabaseSize(len(source.Members), instances)) || !readyOK || !degraded && ready != int64(len(source.Members)) ||
		!clusterSSHStorageEmptyMap(spec["walStorage"]) || !clusterSSHStorageEmptyList(spec["tablespaces"]) || !clusterSSHStorageEmptyMap(spec["ephemeralVolumeSource"]) || !clusterSSHStorageEmptyMap(storage["pvcTemplate"]) {
		return fail("PostgreSQL cluster sizing and readiness")
	}
	for key, value := range storage {
		switch key {
		case "size", "storageClass", "pvcTemplate":
		case "resizeInUseVolumes":
			if _, ok := value.(bool); !ok {
				return fail("PostgreSQL storage options")
			}
		default:
			return fail("PostgreSQL storage options")
		}
	}
	memberNodes := map[string]bool{}
	for _, member := range source.Members {
		if memberNodes[member.Name] || !clusterSSHStorageName(member.Name) {
			return fail("source member uniqueness")
		}
		memberNodes[member.Name] = true
	}
	activeClaims, occupiedNodes := map[string]string{}, map[string]bool{}
	primaryFound := false
	for _, pod := range pods {
		id, _ := clusterSSHStorageMetadata(pod, "v1", "Pod", "borealis")
		ps, pt := clusterSSHStorageMap(pod, "spec"), clusterSSHStorageMap(pod, "status")
		node := clusterSSHStorageText(ps, "nodeName")
		if !clusterSSHStorageInstanceRE.MatchString(id.Name) || !clusterSSHStorageOwner(pod, owner) || !memberNodes[node] || occupiedNodes[node] || pt["phase"] != "Running" ||
			clusterSSHStorageMap(clusterSSHStorageMap(pod, "metadata"), "labels")["cnpg.io/cluster"] != "borealis-postgres" {
			return fail("PostgreSQL pod ownership and placement")
		}
		conditions, ok := pt["conditions"].([]any)
		readyConditions := 0
		if !ok {
			return fail("PostgreSQL pod readiness")
		}
		for _, value := range conditions {
			c, ok := value.(map[string]any)
			if !ok {
				return fail("PostgreSQL pod readiness")
			}
			if c["type"] == "Ready" {
				if c["status"] != "True" {
					if !degraded || pg.unavailable != "" || status["currentPrimary"] == id.Name ||
						c["status"] != "False" && c["status"] != "Unknown" {
						return fail("PostgreSQL pod readiness")
					}
					pg.unavailable = id.Name
				}
				readyConditions++
			}
		}
		if readyConditions != 1 {
			return fail("PostgreSQL pod readiness")
		}
		image, ok := observeClusterSSHPostgresImage(spec, pod, degraded && id.Name == pg.unavailable)
		if !ok || (pg.Image != (clusterSSHPostgresImage{}) && pg.Image != image) {
			return fail("PostgreSQL image identity")
		}
		resources, resourcesOK := observeClusterSSHPostgresResources(spec, pod)
		if !resourcesOK || (pg.Resources != (clusterSSHApplicationResource{}) && pg.Resources != resources) {
			return fail("PostgreSQL resources")
		}
		pg.Resources = resources
		pg.Image = image
		volumes, ok := ps["volumes"].([]any)
		claimCount := 0
		if !ok || len(volumes) > 32 {
			return fail("PostgreSQL pod volumes")
		}
		for _, value := range volumes {
			v, ok := value.(map[string]any)
			if !ok {
				return fail("PostgreSQL pod volumes")
			}
			if _, exists := v["ephemeral"]; exists {
				return fail("PostgreSQL pod volumes")
			}
			if claim, exists := v["persistentVolumeClaim"]; exists {
				c, ok := claim.(map[string]any)
				if !ok || c["claimName"] != id.Name {
					return fail("PostgreSQL writable claim")
				}
				if ro, exists := c["readOnly"]; exists && ro != false {
					return fail("PostgreSQL writable claim")
				}
				claimCount++
			}
		}
		if claimCount != 1 {
			return fail("PostgreSQL writable claim count")
		}
		activeClaims[id.Name] = node
		pg.PodUIDs[id.Name] = id.UID
		occupiedNodes[node] = true
		primaryFound = primaryFound || status["currentPrimary"] == id.Name
	}
	if degraded && pg.unavailable == "" {
		return fail("PostgreSQL pod readiness")
	}
	if !primaryFound {
		return fail("PostgreSQL primary")
	}

	pg.Owner, pg.Bytes, pg.Class, pg.Instances, pg.Claims = owner, pgBytes, pgClass, instances, activeClaims
	return pg, ""
}
