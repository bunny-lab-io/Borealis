package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"log"
	"math"
	"net/http"
	"slices"
	"time"
)

// This wire projection carries no lease or transferable qualification grant.
// The opaque receipt binds the complete Kubernetes observations held only by
// the controller; workers still independently check authority and reread.
type clusterSSHStorageSnapshot struct {
	Requirements clusterSSHStorageRequirements `json:"requirements"`
	Observation  string                        `json:"observation_sha256"`
}

func (r *kubernetesClusterStepRunner) readSSHStoragePreparationSnapshot(ctx context.Context, authority clusterSSHPreparationAuthorityRead, census clusterSSHWorkerCensusRead) (clusterSSHPreparationSnapshot, error) {
	return r.readSSHStoragePreparationSnapshotFor(ctx, authority, false, clusterSSHSourceSnapshotTimeout, census, nil)
}

func (r *kubernetesClusterStepRunner) readSSHStoragePreparationSnapshotFor(ctx context.Context, authority clusterSSHPreparationAuthorityRead, joining bool, budget time.Duration, census clusterSSHWorkerCensusRead, blocked func(string)) (clusterSSHPreparationSnapshot, error) {
	if census == nil || authority == nil || r == nil || r.kube == nil || r.kube.httpClient == nil || r.namespace != "borealis" {
		return clusterSSHPreparationSnapshot{}, clusterbootstrap.ErrPreparationConfig
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	// Join every private response Close, including named-target absence reads.
	// Borrow the existing transport; this scope owns only its copies and tracker.
	transport := r.kube.httpClient.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	cleanup := &clusterSSHMembershipHTTP{transport: clusterSSHPreparationConfigurationHTTP{transport}}
	client, kube, runner := *r.kube.httpClient, *r.kube, *r
	client.Transport = cleanup
	kube.httpClient, runner.kube = &client, &kube
	r = &runner
	originalAuthority := authority
	authority = func(ctx context.Context) (clusterSSHPreparationAuthority, error) {
		if cleanup.failed.Load() || ctx.Err() != nil {
			return clusterSSHPreparationAuthority{}, clusterbootstrap.ErrPreparationConfig
		}
		value, err := originalAuthority(ctx)
		if err != nil || cleanup.failed.Load() || ctx.Err() != nil {
			return clusterSSHPreparationAuthority{}, clusterbootstrap.ErrPreparationConfig
		}
		return value, nil
	}
	initial, err := authority(ctx)
	if err != nil {
		return clusterSSHPreparationSnapshot{}, clusterbootstrap.ErrPreparationConfig
	}
	_, approvedPair := pairReport(initial.payload)
	if len(initial.Cohort.Targets) == 2 && (initial.Lease.isNetworkQualification() || joining && approvedPair == nil) {
		// Meter the private transport copy, inside both cleanup guards.
		calls := &pairSourceRequests{RoundTripper: transport}
		cleanup.transport = clusterSSHPreparationConfigurationHTTP{calls}
		started := time.Now()
		value, err := r.pairSourceSnapshot(ctx, initial, authority, census, joining)
		elapsed := time.Since(started)
		calls.mu.Lock()
		log.Printf("pair source acquisition operation=%s target=%s attempt=%d generation=%d joining=%t gets=%d lists=%d watches=%d pages=%d distinct_reads=%d posts=%d other=%d headers_us=%d elapsed_us=%d", initial.Lease.OperationID, initial.Lease.TargetID, initial.Lease.OperationAttempt, initial.Lease.Generation, joining, calls.gets, calls.lists, calls.watches, calls.pages, len(calls.reads), calls.posts, calls.other, calls.headers.Microseconds(), elapsed.Microseconds())
		calls.mu.Unlock()
		if err != nil || !cleanup.clean() {
			if err != nil && blocked != nil {
				blocked(err.Error())
			}
			return clusterSSHPreparationSnapshot{}, clusterbootstrap.ErrPreparationConfig
		}
		return value, nil
	}
	censusGate := make(chan struct{}, 1)
	var sites []int64
	var policy clusterSSHWorkerPolicy
	var capacityCheck func(context.Context, clusterSSHPreparationAuthority) error
	var capacityAuthority string
	// Once storage inspection selects scheduler policy, bind
	// census to every existing authority boundary, including the joined final
	// storage inventory. Never retain a DB connection across another read.
	scopedAuthority := func(ctx context.Context) (clusterSSHPreparationAuthority, error) {
		current, err := authority(ctx)
		if err != nil {
			return clusterSSHPreparationAuthority{}, clusterbootstrap.ErrPreparationConfig
		}
		select {
		case censusGate <- struct{}{}:
			defer func() { <-censusGate }()
		case <-ctx.Done():
			return clusterSSHPreparationAuthority{}, clusterbootstrap.ErrPreparationConfig
		}
		if policy.OnlineWindow != 0 {
			wanted, err := census(ctx, policy.OnlineWindow)
			if err != nil || ctx.Err() != nil || !clusterSSHWorkerCensusValid(wanted) || (sites != nil && !slices.Equal(sites, wanted)) {
				return clusterSSHPreparationAuthority{}, clusterbootstrap.ErrPreparationConfig
			}
			if sites == nil {
				sites = slices.Clone(wanted)
			}
		}
		return current, nil
	}
	getStorage := r.kube.getClusterSSHStorageJSON
	getPreparation := r.kube.getClusterSSHPreparationJSON
	if joining {
		// One projection owns monotonic target UID observations across initial,
		// configuration and final storage reads; independent wrappers would lose
		// evidence of replacement between those phases.
		projected := newClusterSSHJoiningProjection(scopedAuthority, func(ctx context.Context, path string, out any) error {
			if path == clusterSSHRuntimeSecretPath {
				return r.kube.getClusterSSHPreparationJSON(ctx, path, out)
			}
			return r.kube.getClusterSSHStorageJSON(ctx, path, out)
		})
		getStorage, getPreparation = projected, projected
	}
	var value clusterSSHPreparationSnapshot
	started := time.Now()
	var finalTiming *clusterSSHFinalInventoryTiming
	if joining {
		finalTiming = &clusterSSHFinalInventoryTiming{}
	}
	reject := func(phase string) (clusterSSHPreparationSnapshot, error) {
		phase += finalTiming.summary(started)
		log.Printf("SSH preparation storage snapshot rejected at %s after %s", phase, time.Since(started).Round(time.Millisecond))
		if blocked != nil {
			blocked(phase)
		}
		return clusterSSHPreparationSnapshot{}, clusterbootstrap.ErrPreparationConfig
	}
	stage := "initial storage inventories"
	if initial.replacementInspection() {
		stage = "replacement storage inventory"
	}
	// Only fixed labels from the synchronous Job reader enter the operation journal.
	runner.sourceObservationRejected = func(boundary string) {
		stage = "source network observation: " + boundary
	}
	err = withClusterSSHSourceStorageFor(ctx, budget, scopedAuthority, getStorage, finalTiming, func(ctx context.Context, storage clusterSSHStorageRequirements, checks clusterSSHPreparationChecks) error {
		select {
		case censusGate <- struct{}{}:
			policy = storage.WorkerPolicy
			<-censusGate
		case <-ctx.Done():
			return clusterbootstrap.ErrPreparationConfig
		}
		// Preserve original authority checks around source Jobs/configuration.
		boundAuthority := func(ctx context.Context) (clusterSSHPreparationAuthority, error) {
			if checks.Authority(ctx) != nil {
				return clusterSSHPreparationAuthority{}, clusterbootstrap.ErrPreparationConfig
			}
			current, err := authority(ctx)
			if err != nil || checks.Authority(ctx) != nil {
				return clusterSSHPreparationAuthority{}, clusterbootstrap.ErrPreparationConfig
			}
			return current, nil
		}
		stage = "source network and configuration"
		var err error
		value, err = newClusterSSHPreparationSnapshotRead(boundAuthority, getPreparation, r.newSSHSourceNetworkRead(boundAuthority))(ctx)
		if err != nil {
			return clusterbootstrap.ErrPreparationConfig
		}
		stage = "network and storage placement"
		if !storage.KubeVIP.matchesNetworks(value.Sources) || !storage.csiSocketMatchesNetworks(value.Sources) || checks.Authority(ctx) != nil {
			return clusterbootstrap.ErrPreparationConfig
		}
		observation := storage.observation
		storage.observation = ""
		storage.Applications = slices.Clone(storage.Applications)
		storage.SiteWorkers = slices.Clone(storage.SiteWorkers)
		storage.Volumes = slices.Clone(storage.Volumes)
		storage.ReplicaImages = slices.Clone(storage.ReplicaImages)
		storage.LonghornPlugin = slices.Clone(storage.LonghornPlugin)
		storage.Policy.Classes = slices.Clone(storage.Policy.Classes)
		value.Storage = clusterSSHStorageSnapshot{Requirements: storage, Observation: observation}
		select {
		case censusGate <- struct{}{}:
			value.DesiredWorkerSites = slices.Clone(sites)
			<-censusGate
		case <-ctx.Done():
			return clusterbootstrap.ErrPreparationConfig
		}
		stage = "worker budget"
		if _, _, ok := clusterSSHDesiredWorkerWorkloadBudget(value); !ok {
			return clusterbootstrap.ErrPreparationConfig
		}
		// Bracket the existing final full inventory with named-target policy
		// reads. Authority heartbeats must not multiply these private GETs.
		capacityCheck = func(ctx context.Context, current clusterSSHPreparationAuthority) error {
			stable := current
			stable.Cohort.ObservedAt = 0
			authorityDigest, err := clusterSSHPreparationDigest(stable)
			if err != nil || capacityAuthority != "" && capacityAuthority != authorityDigest {
				return clusterbootstrap.ErrPreparationConfig
			}
			digest, targets, err := recheckClusterSSHPreparationCapacity(ctx, current, value, joining, r.kube.getClusterSSHStorageJSON)
			if err != nil || !cleanup.clean() || !clusterSSHPreparationCapacityTransition(value.CapacityTargets, targets, joining) {
				return clusterbootstrap.ErrPreparationConfig
			}
			capacityAuthority = authorityDigest
			value.CapacitySHA256, value.CapacityTargets = digest, slices.Clone(targets)
			return nil
		}
		stage = "target capacity"
		current, err := boundAuthority(ctx)
		if err != nil || capacityCheck(ctx, current) != nil || checks.Authority(ctx) != nil {
			return clusterbootstrap.ErrPreparationConfig
		}
		stage = "final storage inventory"
		if initial.replacementInspection() {
			stage = "final source membership"
		}
		return nil
	})
	if err != nil || ctx.Err() != nil || !cleanup.clean() {
		return reject(stage)
	}
	before, err := scopedAuthority(ctx)
	if err != nil || capacityCheck == nil || capacityCheck(ctx, before) != nil {
		return reject("final target capacity")
	}
	after, err := scopedAuthority(ctx)
	after.Cohort.ObservedAt = 0
	afterDigest, digestErr := clusterSSHPreparationDigest(after)
	if err != nil || digestErr != nil || afterDigest != capacityAuthority || ctx.Err() != nil || !cleanup.clean() {
		return reject("final authority comparison")
	}
	if elapsed := time.Since(started); joining && elapsed >= clusterSSHSourceSnapshotTimeout {
		log.Printf("SSH joining storage snapshot completed in %s%s", elapsed.Round(time.Millisecond), finalTiming.summary(started))
	}
	return value, nil
}

// Validate only independently supplied source identity and bounded public
// fields. Actual Kubernetes binding remains controller-owned; a well-shaped
// digest alone cannot create provenance, prove free space or select a target.
func validClusterSSHStorageSnapshot(value clusterSSHStorageSnapshot, source clusterSSHSourceCohort) bool {
	r := value.Requirements
	if _, ok := r.WorkerPolicy.resources(); !ok {
		return false
	}
	if _, _, ok := clusterSSHNodeWorkloadBudget(r); !ok || !clusterSSHSiteWorkersMatchSource(r.SiteWorkers, source) {
		return false
	}
	if !clusterSSHCNPGOperatorImageValid(r.CNPGOperatorImage, r.PostgresImage.Bootstrap) || !(clusterSSHSourceExternalImage{Configured: r.CNPGOperatorImage, Resolved: r.CNPGOperatorResolved}).valid(clusterSSHCNPGRepository) || !r.SystemUpgradeImages.valid() || !clusterSSHSnapshotControllerImageValid(r.SnapshotControllerImage) || !(clusterSSHSourceExternalImage{Configured: r.SnapshotControllerImage, Resolved: r.SnapshotControllerResolved}).valid(clusterSSHSnapshotControllerRepository) || !r.CertManagerImages.valid() || !r.LonghornManagerImages.valid() || !(clusterSSHSourceExternalImage{Configured: r.LonghornUIImage, Resolved: r.LonghornUIResolved}).valid("docker.io/longhornio/longhorn-ui") || r.LonghornManagerImages.Manager != r.LonghornDriverImages.Manager {
		return false
	}
	return r.Policy.validSizing() && validClusterSSHServingStorage(value, source)
}

func validClusterSSHServingStorage(value clusterSSHStorageSnapshot, source clusterSSHSourceCohort) bool {
	r := value.Requirements
	socket, socketOK := clusterSSHLonghornCSISocketPath(r.LonghornCSISocketPath)
	if !socketOK || socket != r.LonghornCSISocketPath {
		return false
	}
	validBytes := func(n uint64) bool { return n > 0 && n <= math.MaxInt64 }
	if !clusterSSHLonghornPluginValid(r.LonghornPlugin, source, r.LonghornDriverImages) || !r.KubeVIP.valid(source) || !clusterSSHSourceObservationRE.MatchString(value.Observation) || r.observation != "" ||
		!validBytes(r.ArtifactReplicaBytes) || !validBytes(r.PostgresInstanceBytes) || !r.PostgresImage.valid() || !r.LonghornCSIImages.valid(r.LonghornDriverImages) || !r.LonghornDriverImages.valid() || !r.LonghornAttacherImage.valid(clusterSSHLonghornAttacherRepository) || r.LonghornAttacherImage.Configured != r.LonghornDriverImages.Attacher || len(source.Members) < 1 || len(source.Members) > 2 ||
		len(r.Volumes) < len(source.Members)+1 || len(r.Volumes) > 16 {
		return false
	}
	if !validSourceDatabaseSize(len(source.Members), r.ConfiguredPostgresInstances) {
		return false
	}
	nodes := map[string]bool{}
	for _, member := range source.Members {
		if nodes[member.Name] || !clusterSSHStorageName(member.Name) {
			return false
		}
		nodes[member.Name] = true
	}
	seenPV, seenClaimUID, seenPVUID, seenVolumeUID := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	occupied := map[string]bool{}
	artifact, pg := 0, 0
	pgClass := ""
	previous := ""
	for _, v := range r.Volumes {
		if !v.engineImagesValid() || !clusterSSHStorageName(v.Claim) || v.Claim <= previous || !clusterSSHStorageName(v.PV) || !clusterSSHStorageName(v.StorageClass) ||
			!validBytes(v.Bytes) || (v.Replicas != 1 && v.Replicas != 3) || !textInSet(v.DataLocality, "disabled", "strict-local") ||
			(v.DataLocality == "strict-local" && v.Replicas != 1) || !textInSet(v.State, "attached", "detached") || (!textInSet(v.Robustness, "healthy", "degraded", "unknown") && !(v.Role == "retained" && v.Robustness == "faulted")) {
			return false
		}
		for _, id := range []string{v.ClaimUID, v.PVUID, v.VolumeUID} {
			if !clusterUUIDRE.MatchString(id) || id == "00000000-0000-0000-0000-000000000000" {
				return false
			}
		}
		if seenPV[v.PV] || seenClaimUID[v.ClaimUID] || seenPVUID[v.PVUID] || seenVolumeUID[v.VolumeUID] {
			return false
		}
		previous = v.Claim
		seenPV[v.PV], seenClaimUID[v.ClaimUID], seenPVUID[v.PVUID], seenVolumeUID[v.VolumeUID] = true, true, true, true
		switch v.Role {
		case "artifacts":
			if v.Claim != clusterSharedArtifactPVCName || v.Bytes != r.ArtifactReplicaBytes || v.Node != "" || v.DataLocality != "disabled" || v.Replicas < int64(len(nodes)) || v.State != "attached" || !textInSet(v.Robustness, "healthy", "degraded") {
				return false
			}
			artifact++
		case "postgres":
			if !clusterSSHStorageInstanceRE.MatchString(v.Claim) || v.Bytes != r.PostgresInstanceBytes || !nodes[v.Node] || occupied[v.Node] || v.DataLocality != "strict-local" || v.Replicas != 1 || v.State != "attached" || v.Robustness != "healthy" {
				return false
			}
			if pgClass != "" && pgClass != v.StorageClass {
				return false
			}
			pgClass = v.StorageClass
			occupied[v.Node] = true
			pg++
		case "retained":
			if !removableInstance(v.Claim) || v.Node != "" || v.PV != "pvc-"+v.ClaimUID || v.StorageClass != "borealis-longhorn-local" || v.State != "detached" || v.DataLocality != "strict-local" || v.Replicas != 1 {
				return false
			}
		case "other":
			if v.Claim == clusterSharedArtifactPVCName || v.Node != "" {
				return false
			}
		default:
			return false
		}
	}
	return artifact == 1 && pg == len(nodes) && r.Policy.validPlacement(r.Volumes) && clusterSSHStorageReplicaImagesValid(r.ReplicaImages, r.Volumes)
}
