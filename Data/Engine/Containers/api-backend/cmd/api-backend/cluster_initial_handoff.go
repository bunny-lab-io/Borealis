package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"errors"
	"time"
)

// One boundary per reconciliation. Disconnected until the protected journal,
// controller claim and conditional writer adapters have been reviewed together.
const (
	initialJournal        bootstrapAction = "persist verified intent"
	initialServer         bootstrapAction = "start embedded server"
	initialBindServer     bootstrapAction = "bind sole local voter"
	initialDependencies   bootstrapAction = "prepare pinned dependencies"
	initialWireGuard      bootstrapAction = "publish initial WireGuard identity"
	initialSchema         bootstrapAction = "submit serialized schema job"
	initialBindStorage    bootstrapAction = "bind database and storage"
	initialController     bootstrapAction = "create final controller"
	initialBindController bootstrapAction = "bind controller deployment"
	initialClaim          bootstrapAction = "claim sealed installation"
	initialSetup          bootstrapAction = "serve restricted setup"
	initialUnlock         bootstrapAction = "await unlock"
	initialRoles          bootstrapAction = "reconcile missing node roles"
	initialReady          bootstrapAction = "verify serving checkpoint"
)

type initialActor uint8

const (
	installer initialActor = iota + 1
	controller
)

type initialRead struct {
	readyDigest, census                     string
	Bootstrap                               bootstrapObservation
	Actor                                   initialActor
	Signal                                  initialSignalProfile
	WireGuard                               initialWireGuardBinding
	Intent, Server, Dependencies, SchemaJob observedResource
	// Verified against the protected installation intent, actual server and
	// local voting identity, dependency inventories and migration receipt.
	ServerVerified, DependenciesReady, SchemaCommitted, SchemaJobOwned bool
	Controller                                                         bootstrapObject
	ControllerUID                                                      string
	ControllerStarted, ControllerReady                                 bool
	Owner                                                              operationOwner
	LeaseUntil                                                         time.Time
	Exclusive, Current, NoConflicts                                    bool
	Setup, Unlocked, Keys, WorkerInventory, Scheduler, Hosting, Edge   bool
	SetupInputs                                                        initialSetupInputs
	NodeName                                                           string
	Sites                                                              []int64
	Routes                                                             []clusterSSHCurrentWorkerRoute
	// Independently Ready endpoints keyed by Pod UID with current claim generation.
	Serving map[string]int64
	// Keyed by the fixed release role, with UID, revision, owner and Node
	// verified by the reader. Missing map entries are unknown, never absent.
	Roles map[string]initialRole
}

// Current native observation only. The host adapter binds verify_initial_signal_profile()
// to the same machine and running K3s server as the voter. A historical installer
// receipt or a Ready Node cannot prove that containerd's policy is still enforced.
type initialSignalProfile struct {
	MachineID, KubeSystemUID, ServerSHA256, Ubuntu, Profile string
}

func (p initialSignalProfile) matches(o bootstrapObservation) bool {
	if p.MachineID == "" || p.MachineID != o.Receipt.Seed.MachineID || p.KubeSystemUID == "" ||
		p.KubeSystemUID != o.KubeSystemUID || p.ServerSHA256 == "" || p.ServerSHA256 != clusterbootstrap.K3sPins().ServerExecutable.SHA256 {
		return false
	}
	switch p.Ubuntu {
	case "24.04":
		return p.Profile == "ubuntu-24.04"
	case "26.04":
		return p.Profile == "c630a70d68d83a36637fa6f307cd064d458086d9a9dc13f5eadf433f73dcafbf" ||
			p.Profile == "13d7355b453c80356176c451d0654fa75b6f2dba2e653af339f1f9a42362acbf"
	default:
		return false
	}
}

type initialRole struct {
	Read         observedResource
	UID          string
	Owned, Ready bool
}

var permanentRoles = clusterbootstrap.PermanentRoles()

// The host only creates. After sealing it has no dispatch path, including
// when SQL is down. The Deployment must already be durable before sealing.
// A restarting controller can therefore claim with no installer present.
func initialStep(r initialRead, now time.Time) bootstrapAction {
	o := r.Bootstrap
	b := o.Receipt
	s := b.Seed
	if !r.Current || !r.NoConflicts || r.Server == observationUnknown || r.Dependencies == observationUnknown || r.SchemaJob == observationUnknown || o.Claim == observationUnknown || o.SQL == observationUnknown {
		return bootstrapHold
	}
	if r.Actor == installer {
		if o.Sealed || o.Claim != observationAbsent || o.Claimed != (bootstrapDecision{}) ||
			!o.HostLocked || !o.OriginalHostVerified || !o.Origin.valid() {
			return bootstrapHold
		}
		pristine := o.Database == (bootstrapObject{Read: observationAbsent}) && o.Projection == (bootstrapObject{Read: observationAbsent}) &&
			o.SQL == observationAbsent && o.SQLSeed == (installationSeed{}) && o.SQLDatabaseUID == "" && o.First == (firstDatabase{}) &&
			r.Controller == (bootstrapObject{Read: observationAbsent}) && r.ControllerUID == "" && !r.ControllerStarted && r.SchemaJob == observationAbsent && !r.SchemaJobOwned && o.Live == (databaseObservation{}) &&
			!r.SchemaCommitted && b.DatabaseUID == "" && b.ProjectionUID == ""
		if r.Intent == observationAbsent && b == (bootstrapDecision{}) && pristine && r.Server == observationAbsent &&
			o.KubeSystemUID == "" && r.Dependencies == observationAbsent {
			return initialJournal
		}
		if r.Intent != observationPresent || s != o.Origin.Intent {
			return bootstrapHold
		}
		if r.Server == observationPresent && b.DatabaseUID == "" && !r.Signal.matches(o) {
			return bootstrapHold
		}
		if b.KubeSystemUID == "" {
			if !pristine || r.Dependencies != observationAbsent {
				return bootstrapHold
			}
			if r.Server == observationAbsent && o.KubeSystemUID == "" {
				return initialServer
			}
			if r.Server == observationPresent && r.ServerVerified && o.KubeSystemUID != "" {
				return initialBindServer
			}
			return bootstrapHold
		}
		if !r.ServerVerified || r.Server != observationPresent || o.KubeSystemUID != b.KubeSystemUID {
			return bootstrapHold
		}
		if r.Dependencies == observationAbsent && !r.DependenciesReady && pristine {
			return initialDependencies
		}
		if r.Dependencies != observationPresent || !r.DependenciesReady {
			return bootstrapHold
		}
		if b.ProjectionUID == "" && (r.Controller != (bootstrapObject{Read: observationAbsent}) || r.ControllerUID != "") {
			return bootstrapHold
		}
		if !r.WireGuard.bound() {
			if pristine && r.WireGuard.pending() {
				return initialWireGuard
			}
			return bootstrapHold
		}
		if b.DatabaseUID == "" && (r.SchemaJob != observationAbsent || r.SchemaJobOwned || r.SchemaCommitted ||
			(o.Live != (databaseObservation{}) && (o.Database.Read != observationPresent || o.Live.Identity.ClusterUID != o.Database.UID))) {
			return bootstrapHold
		}
		if b.DatabaseUID != "" && o.First == (firstDatabase{}) {
			if r.SchemaJob != observationAbsent || r.SchemaJobOwned || r.SchemaCommitted || o.Live.SchemaVerified ||
				o.Database.Read != observationPresent || o.Database.UID != b.DatabaseUID || !o.Database.InitialFieldsMatch ||
				o.Database.Seed != s || b.ProjectionUID != "" || o.Projection != (bootstrapObject{Read: observationAbsent}) ||
				o.SQL != observationAbsent || o.SQLSeed != (installationSeed{}) || o.SQLDatabaseUID != "" ||
				!o.Live.PositiveVacancy || !o.Live.storageMatches(o.Live.Identity, b) {
				return bootstrapHold
			}
			return initialBindStorage
		}
		if b.DatabaseUID != "" && (!r.SchemaCommitted || !o.Live.SchemaVerified) {
			if !r.SchemaCommitted && !o.Live.SchemaVerified && r.SchemaJob == observationAbsent && !r.SchemaJobOwned &&
				o.SQL == observationAbsent && o.SQLSeed == (installationSeed{}) && o.SQLDatabaseUID == "" &&
				o.Projection == (bootstrapObject{Read: observationAbsent}) && b.ProjectionUID == "" &&
				o.Database == (bootstrapObject{observationPresent, s, b.DatabaseUID, true}) &&
				o.Live.storageMatches(o.First, b) && o.Live.PositiveVacancy {
				return initialSchema
			}
			return bootstrapHold
		}
	} else if r.Actor != controller || !o.Sealed || r.Intent != observationPresent || !r.ServerVerified ||
		r.Server != observationPresent || !r.DependenciesReady || r.Dependencies != observationPresent || !r.SchemaCommitted ||
		!r.WireGuard.bound() || !o.Live.matches(o.First, b) {
		return bootstrapHold
	}
	if r.SchemaJob == observationPresent && !r.SchemaJobOwned {
		return bootstrapHold
	}
	step := nextBootstrapStep(o).Action
	if r.Actor == installer && step != bootstrapSeal {
		return step
	}
	d := r.Controller
	if r.Actor == installer && d == (bootstrapObject{Read: observationAbsent}) && r.ControllerUID == "" {
		return initialController
	}
	if d.Read != observationPresent || d.UID == "" || d.Seed != s {
		return bootstrapHold
	}
	if r.Actor == installer && r.ControllerUID == "" && d.InitialFieldsMatch {
		return initialBindController
	}
	if r.ControllerUID != d.UID || !r.ControllerStarted {
		return bootstrapHold
	}
	if r.Actor == installer {
		if d.InitialFieldsMatch {
			return bootstrapSeal
		}
		return bootstrapHold
	}
	if !r.Exclusive || r.Owner.ID != s.OperationID || r.Owner.Holder == "" || r.Owner.Attempt < 1 ||
		r.Owner.Generation != s.Generation || !now.Before(r.LeaseUntil) {
		return bootstrapHold
	}
	if step == bootstrapAwaitClaim && d.InitialFieldsMatch {
		return initialClaim
	}
	if step != bootstrapController {
		return bootstrapHold
	}
	return initialRoleStep(r)
}

// Role observation alone can defer privileged work. Never dispatch from
// this result without initialStep's independent ownership checks.
func initialRoleStep(r initialRead) bootstrapAction {
	d := r.Controller
	if len(r.Roles) != len(permanentRoles) {
		return bootstrapHold
	}
	missing, ready := false, true
	seen := map[string]bool{d.UID: true}
	for _, role := range permanentRoles {
		v := r.Roles[role]
		if v == (initialRole{Read: observationAbsent}) {
			missing = true
			continue
		}
		if v.Read != observationPresent || !v.Owned || v.UID == "" || seen[v.UID] {
			return bootstrapHold
		}
		seen[v.UID] = true
		ready = ready && v.Ready
	}
	// Missing setup roles must recover even while waiting for the unlock
	// they serve. An unavailable existing role belongs to its Deployment.
	if !r.SetupInputs.available(r.NodeName) {
		return bootstrapHold
	}
	if nextInitialRole(r, initialSetup) != "" {
		return initialSetup
	}
	for _, role := range setupRoles {
		if !r.Roles[role].Ready {
			return bootstrapHold
		}
	}
	if !r.Setup {
		return bootstrapHold
	}
	if !r.Unlocked {
		return initialUnlock
	}
	if !r.Keys || r.SetupInputs.Labels["borealis.io/scheduler-eligible"] != "true" {
		return bootstrapHold
	}
	if missing {
		return initialRoles
	}
	if !ready || !r.ControllerReady || !r.servingSites() || !r.Scheduler || !r.Hosting || !r.Edge {
		return bootstrapHold
	}
	return initialReady
}

// Reuse the validated SQL demand and route census. Counts alone can
// conceal an orphan Site, a stale generation or the same Worker twice.
func (r initialRead) servingSites() bool {
	// The credential-isolated helper compares the full SQL inventory. Only
	// the commitment to the same observed serving set leaves its container.
	if r.census != "" {
		return r.WorkerInventory && r.NodeName != "" && r.Serving != nil && r.census == initialDigest([]any{r.NodeName, r.Serving})
	}

	if !r.WorkerInventory || r.NodeName == "" || !clusterSSHWorkerCensusValid(r.Sites) || r.Routes == nil || r.Serving == nil ||
		len(r.Sites) != len(r.Routes) || len(r.Serving) != len(r.Sites) {
		return false
	}
	needed := map[int64]bool{}
	for _, site := range r.Sites {
		needed[site] = true
	}
	pods, workers := map[string]bool{}, map[string]bool{}
	for _, route := range r.Routes {
		if !needed[route.SiteID] || route.Node != r.NodeName || route.Worker == "" || workers[route.Worker] ||
			route.PodUID == "" || pods[route.PodUID] || route.Generation <= 0 || r.Serving[route.PodUID] != route.Generation {
			return false
		}
		delete(needed, route.SiteID)
		pods[route.PodUID], workers[route.Worker] = true, true
	}
	return len(needed) == 0
}

// Execute one decision inside the adapter's exclusive boundary. There is no
// blind retry on conflict or transport error. The next call reads effects.
// The adapter must fence each effect, including a delayed submission, with
// the same seed, seal/claim, lease and observed object preconditions.
type initialBoundary interface {
	UnderOwnership(context.Context, initialActor, func(initialRead) bootstrapAction) error
}

func reconcileInitial(ctx context.Context, actor initialActor, owner initialBoundary, clock func() time.Time) error {
	if actor != installer && actor != controller {
		return errors.New("invalid initialization actor")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return owner.UnderOwnership(ctx, actor, func(r initialRead) bootstrapAction {
		if ctx.Err() != nil || r.Actor != actor {
			return bootstrapHold
		}
		return initialStep(r, clock())
	})
}
