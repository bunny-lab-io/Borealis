package main

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

type initialIntent = clusterbootstrap.InitialIntent
type initialIdentity = clusterbootstrap.InitialIdentity
type initialReceipt clusterbootstrap.InitialReceipt

var initialOrder = clusterbootstrap.InitialOrder()

func (p initialReceipt) reached(a bootstrapAction) bool {
	return clusterbootstrap.InitialReceipt(p).Reached(a)
}

func (p initialReceipt) valid(expected initialIntent) bool {
	return clusterbootstrap.InitialReceipt(p).Valid(expected)
}

func (p initialReceipt) observed(r initialRead, id initialIdentity) bool {
	return id.Intent == p.Identity.Intent &&
		(!p.reached(initialBindServer) || (id.NodeUID == p.Identity.NodeUID && id.ClusterCADigest == p.Identity.ClusterCADigest &&
			id.VoterID == p.Identity.VoterID && r.Bootstrap.KubeSystemUID == p.Binding.KubeSystemUID)) &&
		(!p.reached(initialWireGuard) || r.WireGuard.PublicDigest == p.Identity.WireGuard.PublicDigest) &&
		(!p.reached(bootstrapCreateDB) || r.WireGuard == p.Identity.WireGuard) &&
		(!p.reached(bootstrapSeedSQL) || (r.SchemaCommitted && id.MigrationDigest == p.Identity.MigrationDigest)) &&
		(!p.reached(initialBindController) || r.Controller.UID == p.ControllerUID)
}

// Dynamic readers are trusted adapters, not fields supplied by the installer.
// Read supplies the current host, deployment, SQL, storage and lease. Authorize
// revalidates active authority and effect preconditions at the write boundary.
// Resolve must independently prove prior executor quiescence AND final outcome,
// including delayed requests. A bare 404 cannot prove absence.
// Apply is synchronous and must check immediately before the fixed effect.
// It may not detach work or leave a child capable of writing after return.
type initialCustody struct {
	// Present only in the installed pre-seal child. Reconcile the manager's
	// pending dependency slot under the same journal lock as the next action.
	prerequisites func(context.Context, initialReceipt, func(context.Context) error) error
	verifyClaim   func(initialReceipt) bool
	origin        func(context.Context, initialReceipt, bool, func(context.Context) error) error
	Path          string
	Intent        initialIntent
	Clock         func() time.Time
	Read          func(context.Context, initialActor) (initialRead, initialIdentity, error)
	Signal        func(context.Context) (initialSignalProfile, error)
	// Protected pending startup only. Recheck the request against the
	// durable seal and observed identity before acquiring the SQL lease.
	// Completion is recorded before SQL can leave Initializing. On an
	// interrupted transition the controller must re-establish the same
	// authority and live readiness before resuming the conditional update.
	Complete     func(context.Context, initialRead, func(context.Context) error) error
	PendingLease func(context.Context, *initialRead) (time.Time, error)
	Authorize    func(context.Context, initialActor, initialRead) error
	Resolve      func(context.Context, bootstrapAction, initialRead) (observedResource, error)
	Apply        func(context.Context, bootstrapAction, initialRead, func(context.Context) error) error
	Workload     func(context.Context, clusterbootstrap.InitialWorkload, func(context.Context) error) error
}

var errInitialSignalProfile = errors.New("unverified K3s containerd signal policy (#543)")

func (c *initialCustody) locked(ctx context.Context, create bool, fn func(*clusterbootstrap.InitialJournal, initialReceipt) error) error {
	if c == nil || !c.Intent.Valid() {
		return clusterbootstrap.ErrSessionAuthority
	}
	return clusterbootstrap.WithInitialReceipt(ctx, c.Path, create, c.Intent, func(j *clusterbootstrap.InitialJournal, p clusterbootstrap.InitialReceipt) error {
		return fn(j, initialReceipt(p))
	})
}

// The passive controller can check this before SQL lease acquisition. Host
// claim survival is independent of SQL availability. Never grant a lease here.
func (c *initialCustody) controllerOwnership(ctx context.Context, deploymentUID string) (sealed, claimed, completed bool, err error) {
	err = c.locked(ctx, false, func(j *clusterbootstrap.InitialJournal, p initialReceipt) error {
		if !p.reached(bootstrapSeal) {
			return nil
		}
		if deploymentUID != p.ControllerUID || c.verifyClaim != nil && !c.verifyClaim(p) {
			return clusterbootstrap.ErrSessionAuthority
		}
		sealed, claimed, completed = true, p.reached(initialClaim), p.reached(initialReady)
		return j.Check(ctx)
	})
	if err != nil {
		return false, false, false, err
	}
	return
}

func (p initialReceipt) attach(r *initialRead) error {
	o := &r.Bootstrap
	// The journal alone owns these fields. Reject another attempted source.
	if r.Intent != observationUnknown || r.ControllerUID != "" || o.Claim != observationUnknown || o.Sealed ||
		o.Claimed != (bootstrapDecision{}) || o.Receipt != (bootstrapDecision{}) || o.First != (firstDatabase{}) {
		return clusterbootstrap.ErrMutationJournal
	}
	o.HostLocked = r.Actor == installer
	r.Intent, o.Claim = observationAbsent, observationAbsent
	if p.Sequence == 0 {
		return nil
	}
	if o.Origin != (freshInstallProof{}) && (!o.Origin.Valid() || o.Origin.Intent != p.Origin.Intent) {
		return clusterbootstrap.ErrMutationJournal
	}
	r.Intent, r.ControllerUID = observationPresent, p.ControllerUID
	o.Origin = p.Origin
	o.Origin.Locked = o.HostLocked
	o.Receipt, o.First, o.Sealed = p.Binding, p.Storage, p.reached(bootstrapSeal)
	if p.reached(initialClaim) {
		o.Claim, o.Claimed = observationPresent, p.Binding
	}
	return nil
}

func (p initialReceipt) next(a bootstrapAction, r initialRead, id initialIdentity) initialReceipt {
	p.Sequence++
	o := r.Bootstrap
	switch a {
	case initialJournal:
		p.Version = 1
		p.Origin = o.Origin
		p.Origin.Locked = false
		p.Binding.Seed = o.Origin.Intent
		p.Identity.Intent = id.Intent
	case initialBindServer:
		p.Binding.KubeSystemUID = o.KubeSystemUID
		p.Identity.NodeUID, p.Identity.VoterID, p.Identity.ClusterCADigest = id.NodeUID, id.VoterID, id.ClusterCADigest
	case initialWireGuard, bootstrapCreateDB:
		p.Identity.WireGuard = r.WireGuard
	case bootstrapRecordDB:
		p.Binding.DatabaseUID = o.Database.UID
	case initialBindStorage:
		p.Storage = o.Live.Identity
	case bootstrapSeedSQL:
		p.Identity.MigrationDigest = id.MigrationDigest
	case bootstrapRecordCR:
		p.Binding.ProjectionUID = o.Projection.UID
	case initialBindController:
		p.ControllerUID = r.Controller.UID
	}
	return p
}

func (c *initialCustody) UnderOwnership(ctx context.Context, actor initialActor, decide func(initialRead) bootstrapAction) error {
	if c == nil || c.Read == nil || c.Authorize == nil || c.Clock == nil || decide == nil || (actor != installer && actor != controller) {
		return clusterbootstrap.ErrSessionAuthority
	}
	return c.locked(ctx, actor == installer, func(j *clusterbootstrap.InitialJournal, p initialReceipt) error {
		sealed := p.reached(bootstrapSeal)
		if (actor == installer && sealed) || (actor == controller && (!sealed || c.verifyClaim != nil && !c.verifyClaim(p))) {
			return clusterbootstrap.ErrSessionAuthority
		}
		if p.reached(initialReady) && c.Complete == nil {
			return nil
		}
		if c.prerequisites != nil {
			if actor != installer || sealed || !p.reached(initialDependencies) {
				return clusterbootstrap.ErrSessionAuthority
			}
			if err := c.prerequisites(ctx, p, j.Check); err != nil {
				return err
			}
		}
		r, id, err := c.Read(ctx, actor)
		if err != nil {
			return err
		}
		r.Actor = actor
		if id.Intent != c.Intent || (p.Sequence != 0 && !p.observed(r, id)) {
			return clusterbootstrap.ErrSessionAuthority
		}
		if err := p.attach(&r); err != nil {
			return err
		}
		if actor == installer && r.Server == observationPresent && r.ServerVerified && p.Binding.DatabaseUID == "" {
			if c.Signal == nil {
				return errInitialSignalProfile
			}
			r.Signal, err = c.Signal(ctx)
			if err != nil || !r.Signal.matches(r.Bootstrap) {
				return errInitialSignalProfile
			}
		}
		if actor == controller && c.PendingLease != nil {
			if err := j.Check(ctx); err != nil {
				return err
			}
			r.LeaseUntil, err = c.PendingLease(ctx, &r)
			if err != nil {
				return err
			}
			if r.LeaseUntil.IsZero() {
				// Another holder or a passive setup observation. No decision,
				// dispatch or journal advance without an actual pending lease.
				return j.Check(ctx)
			}
		}
		step := decide(r)
		if step == bootstrapHold || step == initialUnlock {
			return nil
		}
		check := func(request context.Context) error {
			if ctx.Err() != nil || j.Check(request) != nil || c.Authorize(ctx, actor, r) != nil ||
				ctx.Err() != nil || j.Check(request) != nil || initialStep(r, c.Clock()) != step {
				return clusterbootstrap.ErrSessionAuthority
			}
			return nil
		}
		if err := check(ctx); err != nil {
			return err
		}
		replay := false
		if pending := clusterbootstrap.InitialReceipt(p).PendingExternal(); pending != bootstrapHold {
			if c.Resolve == nil {
				return clusterbootstrap.ErrMutationUnknown
			}
			outcome, err := c.Resolve(ctx, pending, r)
			replay = step == pending
			if err != nil || replay && outcome != observationAbsent || !replay && outcome != observationPresent {
				return errors.Join(clusterbootstrap.ErrMutationUnknown, err)
			}
		}
		roleEffect := step == initialSetup || step == initialRoles
		if roleEffect {
			b := p.Binding
			req := clusterbootstrap.InitialWorkload{
				Cluster: b.Seed.ClusterID, Operation: r.Owner.ID, Attempt: r.Owner.Attempt, Holder: r.Owner.Holder,
				Generation: r.Owner.Generation, NodeID: b.Seed.OriginalNodeID, Node: r.NodeName,
				KubeSystemUID: b.KubeSystemUID, DatabaseUID: b.DatabaseUID, ProjectionUID: b.ProjectionUID,
				ControllerUID: p.ControllerUID, Revision: b.Seed.SourceSHA, ReleaseDigest: c.Intent.ManifestDigest,
				Role: nextInitialRole(r, step),
			}
			if actor != controller || !p.reached(initialClaim) || c.Workload == nil || req.Validate() != nil || check(ctx) != nil {
				return clusterbootstrap.ErrSessionAuthority
			}
			return c.Workload(ctx, req, check)
		}
		if p.reached(initialReady) {
			if actor != controller || step != initialReady || c.Complete == nil {
				return clusterbootstrap.ErrSessionAuthority
			}
			r.readyDigest = initialDigest(p)
			return c.Complete(ctx, r, check)
		}
		if !replay {
			if initialOrder[p.Sequence] != step {
				return clusterbootstrap.ErrMutationUnknown
			}
			next := p.next(step, r, id)
			if !next.valid(c.Intent) {
				return clusterbootstrap.ErrMutationJournal
			}
			raw, err := json.Marshal(next)
			if err != nil {
				return clusterbootstrap.ErrMutationJournal
			}
			if (step == initialBindController || step == bootstrapSeal) && c.origin != nil {
				// Re-observe the exact previously published receipt before
				// irrevocable seal. A missing origin is never written here.
				at := next
				if step == bootstrapSeal {
					at = p
				}
				if err := c.origin(ctx, at, step == bootstrapSeal, check); err != nil {
					return err
				}
			}
			if err := j.Advance(ctx, raw, check); err != nil {
				return err
			}
			p = next
		}
		if step == initialReady && c.Complete != nil {
			if actor != controller {
				return clusterbootstrap.ErrSessionAuthority
			}
			r.readyDigest = initialDigest(p)
			return c.Complete(ctx, r, check)
		}
		if !step.External() {
			return nil
		}
		if c.Apply == nil || check(ctx) != nil {
			return clusterbootstrap.ErrSessionAuthority
		}
		if step == initialDependencies || step == bootstrapCreateDB {
			// Resolve and journal publication may have taken time. Recheck only
			// at the actual host effect, including a retry after process loss.
			authorize := check
			check = func(request context.Context) error {
				if ctx.Err() != nil || j.Check(request) != nil {
					return clusterbootstrap.ErrSessionAuthority
				}
				if c.Signal == nil {
					return errInitialSignalProfile
				}
				current, err := c.Signal(request)
				if err != nil || current != r.Signal {
					return errInitialSignalProfile
				}
				return authorize(request)
			}
		}
		if err := c.Apply(ctx, step, r, check); err != nil {
			return errors.Join(clusterbootstrap.ErrMutationUnknown, err)
		}
		return nil
	})
}
