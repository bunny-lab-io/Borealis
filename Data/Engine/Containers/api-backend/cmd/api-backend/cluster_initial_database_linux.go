package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Authenticate the exact input once. Compare live operator-owned defaults and
// status separately from Borealis' requested fields.
func (p initialNativePlan) recipe() (map[string]any, error) {
	raw := p.cluster
	if len(raw) == 0 || len(raw) > 1<<20 || fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) != p.clusterDigest {
		return nil, errInitialNative
	}
	doc, err := decodeClusterSSHStorageObject(raw)
	meta := clusterSSHStorageMap(doc, "metadata")
	spec := clusterSSHStorageMap(doc, "spec")
	if err != nil || !clusterNativeObservationExactKeys(doc) || len(doc) != 4 || len(meta) != 3 ||
		doc["kind"] != "Cluster" || doc["apiVersion"] != "postgresql.cnpg.io/v1" || meta["name"] != "borealis-postgres" ||
		meta["namespace"] != "borealis" || clusterSSHStorageMap(meta, "labels")["app.kubernetes.io/part-of"] != "borealis" ||
		!p.initialSpec(spec) {
		return nil, errInitialNative
	}
	return doc, nil
}

func (p initialNativePlan) initialSpec(spec map[string]any) bool {
	// Historical image observations allow digest-only references. CNPG
	// admission needs a version tag bound to the verified index as well.
	if !strings.HasPrefix(p.operand, clusterSSHPostgresRepository+":") || !strings.Contains(p.operand, "@") ||
		!validClusterPostgresImageReferences(p.operand, p.postgresIndex) {
		return false
	}
	pg, storage, affinity := clusterSSHStorageMap(spec, "postgresql"), clusterSSHStorageMap(spec, "storage"), clusterSSHStorageMap(spec, "affinity")
	backup := clusterSSHStorageMap(clusterSSHStorageMap(spec, "backup"), "volumeSnapshot")
	_, bounded := clusterSSHWorkloadResources("postgres", spec["resources"])
	roles, _ := clusterSSHStorageMap(spec, "managed")["roles"].([]any)
	if len(roles) != 1 {
		return false
	}
	role, _ := roles[0].(map[string]any)
	for _, grant := range []string{"superuser", "createdb", "createrole", "replication", "bypassrls"} {
		if x, present := role[grant]; present && x != false {
			return false
		}
	}
	return role["name"] == "borealis" && role["ensure"] == "present" && role["login"] == true && role["inherit"] == true &&
		clusterSSHStorageStrings(role["inRoles"], "pg_read_all_stats") &&
		spec["imageName"] == p.operand && spec["instances"] == json.Number("1") && bounded &&
		spec["failoverDelay"] == json.Number("10") && spec["enableSuperuserAccess"] == false && spec["imageCatalogRef"] == nil &&
		initialGeneratedCredential(spec) && role["passwordSecret"] == nil && (role["disablePassword"] == nil || role["disablePassword"] == false) &&
		storage["storageClass"] == "borealis-longhorn-local" && storage["size"] == "20Gi" &&
		backup["className"] == "borealis-longhorn-snapshot" && backup["snapshotOwnerReference"] == "backup" &&
		clusterSSHStorageMap(affinity, "nodeSelector")["borealis.io/engine-node"] == "true" && affinity["enablePodAntiAffinity"] == true &&
		pg["synchronous"] == nil && clusterSSHStorageMap(pg, "parameters")["synchronous_commit"] == "on"
}

func (p initialNativePlan) observeDatabase(ctx context.Context, owner string, recipe map[string]any, m topologyMember, intent initialIntent, r *initialRead) error {
	obj, err := p.named(ctx, clusterSSHStoragePostgresPath)
	if err != nil {
		return err
	}
	o := &r.Bootstrap
	if obj == nil {
		if (o.Database != (bootstrapObject{}) && o.Database != (bootstrapObject{Read: observationAbsent})) || o.Live != (databaseObservation{}) {
			return errInitialNative
		}
		o.Database = bootstrapObject{Read: observationAbsent}
		return nil
	}
	id, ok := clusterSSHStorageMetadata(obj, "postgresql.cnpg.io/v1", "Cluster", "borealis")
	meta, spec, status := clusterSSHStorageMap(obj, "metadata"), clusterSSHStorageMap(obj, "spec"), clusterSSHStorageMap(obj, "status")
	want, _ := clusterSSHWorkloadResources("postgres", clusterSSHStorageMap(recipe, "spec")["resources"])
	actual, bounded := clusterSSHWorkloadResources("postgres", spec["resources"])
	expected := bootstrapObject{observationPresent, intent.Seed, id.UID, true}
	if !ok || id.Name != "borealis-postgres" || clusterSSHStorageMap(meta, "annotations")[initialOwnerAnnotation] != owner ||
		!clusterSSHStorageEmptyList(meta["ownerReferences"]) || !bounded || actual != want || !p.initialSpec(spec) ||
		(o.Database != (bootstrapObject{}) && o.Database != (bootstrapObject{Read: observationAbsent}) && o.Database != expected) || !r.WireGuard.Bound() {
		return errInitialNative
	}
	o.Database = expected
	// Record the exact create effect even while initdb or CSI is still pending.
	// Never satisfy storage custody or advance schema on a bare Cluster read.
	if status["readyInstances"] != json.Number("1") || status["currentPrimary"] == nil {
		o.Live = databaseObservation{}
		return nil
	}
	storage, ip, err := p.firstPlacement(ctx, obj, m)
	if err != nil {
		return err
	}
	if ip == "" {
		return errors.Join(errInitialNative, clusterbootstrap.FirstDatabasePlacement)
	}
	// After seal only the current controller can request a tenure check.
	// Bind its one helper to this independently selected live primary. Do
	// not report SQL, schema or role verification until that read returns.
	if r.Actor == controller {
		r.primaryIP = ip
		o.Live = databaseObservation{Identity: storage, BoundClaimUID: storage.ClaimUID, PVHandle: storage.VolumeHandle, AttachedNodeID: storage.NodeID, SolePrimary: true, Retain: true, StrictLocal: true, Ready: true}
		return ctx.Err()
	}
	q := newInitialSQL(initialSQLInspect, intent, m, storage)
	q.Primary = ip
	fixed := intent.SchemaDigest == clusterbootstrap.InitialSchemaDigest()
	if !fixed && r.SchemaCommitted && o.Live.SchemaVerified {
		q.Action = initialSQLMember
	}
	reply, err := p.initialize(ctx, q, func(ctx context.Context) error { return ctx.Err() })
	if errors.Is(err, errInitialCredentialPending) {
		// The operator may publish the Secret version after the primary
		// becomes Ready. A later reconciliation will reread both objects.
		o.Live = databaseObservation{}
		return nil
	}
	if err != nil {
		return err
	}
	// The authoritative schema runner supplies independent migration and
	// vacancy evidence. A missing schema never establishes vacancy.
	previous := o.Live
	if fixed {
		if reply.Schema != observationPresent && reply.Schema != observationAbsent ||
			reply.Member != observationAbsent && reply.Member != observationPresent ||
			reply.Schema == observationAbsent && (r.SchemaCommitted || previous.SchemaVerified || reply.Member != observationAbsent || reply.Migration != "") ||
			reply.Schema == observationPresent && reply.Migration != q.migrationDigest() {
			return errInitialNative
		}
		r.SchemaCommitted = reply.Schema == observationPresent
		previous.SchemaVerified = r.SchemaCommitted
		previous.Exclusive = true
		previous.PositiveVacancy = reply.Member == observationAbsent
	}
	if (previous.Identity != (firstDatabase{}) && previous.Identity != storage) ||
		(previous.RWSystemID != 0 && previous.RWSystemID != storage.SystemID) ||
		(previous.AttachedNodeID != "" && previous.AttachedNodeID != m.NodeID) ||
		(previous.BoundClaimUID != "" && previous.BoundClaimUID != storage.ClaimUID) ||
		(previous.PVHandle != "" && previous.PVHandle != storage.VolumeHandle) {
		return errInitialNative
	}
	o.Live = databaseObservation{Identity: storage, RWSystemID: storage.SystemID, BoundClaimUID: storage.ClaimUID,
		PVHandle: storage.VolumeHandle, AttachedNodeID: storage.NodeID, SolePrimary: true, Retain: true, StrictLocal: true,
		Ready: true, RoleVerified: true, Exclusive: previous.Exclusive, SchemaVerified: previous.SchemaVerified, PositiveVacancy: previous.PositiveVacancy}
	if fixed || r.SchemaCommitted && previous.SchemaVerified {
		observed := reply.Member
		if (o.SQL == observationPresent && (observed != observationPresent || o.SQLSeed != intent.Seed || o.SQLDatabaseUID != id.UID)) ||
			(o.SQL != observationPresent && (o.SQLSeed != (installationSeed{}) || o.SQLDatabaseUID != "")) {
			return errInitialNative
		}
		o.SQL = observed
		if observed == observationPresent {
			o.SQLSeed, o.SQLDatabaseUID = intent.Seed, id.UID
			o.Live.PositiveVacancy = false
		}
	}
	return ctx.Err()
}

func (p initialNativePlan) firstStorage(ctx context.Context, obj map[string]any, m topologyMember) (firstDatabase, error) {
	storage, _, err := p.firstPlacement(ctx, obj, m)
	return storage, err
}

// Bind the current address to the very Pod whose owner, readiness, image,
// placement and claim we verified. A second GET by reusable Pod name could
// instead supply a replacement's address. The address is ephemeral and is
// never part of the durable storage receipt.
func (p initialNativePlan) firstPlacement(ctx context.Context, obj map[string]any, m topologyMember) (firstDatabase, string, error) {
	fail := func(check clusterbootstrap.FirstHostCheck) (firstDatabase, string, error) {
		return firstDatabase{}, "", errors.Join(errInitialNative, check)
	}
	status := clusterSSHStorageMap(obj, "status")
	primary := clusterSSHStorageText(status, "currentPrimary")
	system := clusterSSHStorageText(status, "systemID")
	number, err := strconv.ParseUint(system, 10, 64)
	if err != nil || number == 0 || strconv.FormatUint(number, 10) != system || !clusterSSHStorageInstanceRE.MatchString(primary) ||
		status["targetPrimary"] != primary || status["instances"] != json.Number("1") {
		return fail(clusterbootstrap.FirstPrimaryStatus)
	}
	read := func(path string) map[string]any {
		var obj clusterNativeObservationObject
		if p.kube.clusterSSHPrivateJSON(ctx, http.MethodGet, path, nil, &obj) != nil {
			return nil
		}
		return obj
	}
	// Preserve uncertain and deleting Pods. Phase alone does not prove the
	// retained CNPG bootstrap Job or all its init containers have exited.
	pods, ok := clusterSSHStorageList(read(clusterSSHStoragePodsPath), "Pod", "borealis", 128)
	if !ok {
		return fail(clusterbootstrap.FirstDatabasePlacement)
	}
	pods = slices.DeleteFunc(pods, initialCompletedPod)
	runtime, why := clusterSSHPostgresRuntimeFor(clusterSSHSourceCohort{Members: []clusterSSHSourceMember{{Name: m.Name}}}, obj, pods)
	if why == postgresImageFailure {
		return fail(clusterbootstrap.FirstDatabaseImage)
	}
	if why != "" || runtime.Claims[primary] != m.Name || runtime.Instances != 1 {
		return fail(clusterbootstrap.FirstDatabasePlacement)
	}
	ip := clusterSSHStorageText(clusterSSHStorageMap(pods[0], "status"), "podIP")
	d, err := verifiedLocalPlacement(ctx, read, runtime, m, primary, number)
	if err != nil {
		return fail(clusterbootstrap.FirstDatabaseStorage)
	}
	return d, ip, nil
}

func verifiedLocalPlacement(ctx context.Context, read func(string) map[string]any, runtime clusterSSHPostgresRuntime, m topologyMember, member string, number uint64) (firstDatabase, error) {
	fail := func() (firstDatabase, error) { return firstDatabase{}, errInitialNative }
	if runtime.Claims[member] != m.Name || !clusterSSHStorageInstanceRE.MatchString(member) || m.Name == "" || number == 0 {
		return fail()
	}
	claim := read(clusterSSHStorageClaimsPath + "/" + member)
	cs := clusterSSHStorageMap(claim, "spec")
	name := clusterSSHStorageText(cs, "volumeName")
	if !clusterSSHStorageName(name) || !clusterSSHStorageOwner(claim, runtime.Owner) ||
		cs["dataSource"] != nil || cs["dataSourceRef"] != nil {
		return fail()
	}
	pv := read(clusterSSHStoragePVPrefix + name)
	ps := clusterSSHStorageMap(pv, "spec")
	if ps["persistentVolumeReclaimPolicy"] != "Retain" || !clusterSSHPostgresVolumeAffinity(ps["nodeAffinity"], m.Name) {
		return fail()
	}
	volume := read(clusterSSHStorageVolumePrefix + name)
	v, err := inspectClusterVolumeBinding(claim, pv, volume)
	if err != nil || v.Claim != member || v.PV != name || v.Bytes != runtime.Bytes || v.StorageClass != runtime.Class ||
		v.DataLocality != "strict-local" || v.Replicas != 1 || v.State != "attached" || v.Robustness != "healthy" ||
		clusterSSHStorageMap(volume, "spec")["nodeID"] != m.Name || clusterSSHStorageMap(volume, "status")["currentNodeID"] != m.Name || ctx.Err() != nil {
		return fail()
	}
	return firstDatabase{ClusterUID: runtime.Owner.UID, NodeID: m.NodeID, ClaimUID: v.ClaimUID, PVUID: v.PVUID, VolumeHandle: v.PV, VolumeUID: v.VolumeUID, SystemID: number}, nil
}

func newInitialSQL(action string, intent initialIntent, m topologyMember, d firstDatabase) initialSQLRequest {
	return initialSQLRequest{Action: action, Intent: intent, Development: initialDevelopmentIdentity(intent), Member: m, Storage: d, Nonce: newClusterUUID(), Attempt: 1, Expires: time.Now().Add(25 * time.Second).Unix()}
}

func (p initialNativePlan) initialize(ctx context.Context, q initialSQLRequest, check func(context.Context) error) (initialSQLReply, error) {
	if p.initializer == nil || check == nil || check(ctx) != nil || ctx.Err() != nil {
		return initialSQLReply{}, errInitialNative
	}
	if until, ok := ctx.Deadline(); ok {
		q.Expires = min(q.Expires, until.Unix())
	}
	if q.Controller != nil {
		q.Expires = min(q.Expires, q.Controller.Expires/1000)
	}
	if q.Lease != 0 {
		q.Expires = min(q.Expires, q.Lease)
	}
	return p.initializer(ctx, q, check)
}

func (p initialNativePlan) seed(ctx context.Context, m topologyMember, intent initialIntent, r initialRead, check func(context.Context) error) error {
	q := newInitialSQL(initialSQLSeed, intent, m, r.Bootstrap.First)
	q.Before, q.OS = &r.Bootstrap, p.osVersion
	_, err := p.initialize(ctx, q, check)
	return err
}

func (p initialNativePlan) installInitialSchema(ctx context.Context, m topologyMember, intent initialIntent, r initialRead, check func(context.Context) error) error {
	q := newInitialSQL(initialSQLSchema, intent, m, r.Bootstrap.First)
	q.Before = &r.Bootstrap
	reply, err := p.initialize(ctx, q, check)
	if err != nil {
		return err
	}
	if reply.Schema != observationPresent || reply.Migration != q.migrationDigest() || reply.Member != observationAbsent {
		return clusterbootstrap.ErrMutationUnknown
	}
	return nil
}
