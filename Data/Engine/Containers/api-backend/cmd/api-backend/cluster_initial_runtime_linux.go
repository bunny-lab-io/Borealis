package main

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Supplied by the trusted host, under the same verified release as the
// create-only executor. None of these inputs are accepted via HTTP or a flag.
type initialControllerPlan struct {
	verifyRole                   func(string, map[string]any) (initialRole, error)
	probes                       func(context.Context, topologyMember) (map[string]any, error)
	member                       topologyMember
	clusterDigest                string
	origin                       expansionFence
	manifestDigest               string
	deploymentUID, podUID        string
	apiServiceUID, webServiceUID string
	images                       map[string]string
	workerWindow                 int64
	apiWitness                   string
}

// Join the sealed host journal to the controller's own pool, lease holder and
// Kubernetes transport. Only the protected startup path can select this. No
// schema bootstrap, lease issuer, role mutation or recovery loop is added here.
func protectedInitialController(host initialCustody, plan initialControllerPlan, current func(context.Context) bool) (*initialControllerStartup, error) {
	m, seed := plan.member, host.Intent.Seed
	if !host.Intent.Valid() || plan.manifestDigest != host.Intent.ManifestDigest || plan.workerWindow < 60 || plan.workerWindow > 3600 ||
		!vipScopeUUID(plan.apiServiceUID) || !vipScopeUUID(plan.webServiceUID) || plan.apiServiceUID == plan.webServiceUID ||
		host.Path == "" || host.Read == nil || host.Authorize == nil || host.Workload == nil ||
		host.Clock == nil || current == nil || !vipScopeUUID(plan.deploymentUID) || !vipScopeUUID(plan.podUID) ||
		plan.deploymentUID == plan.podUID || !vipScopeUUID(m.UID) || m.MachineID != seed.MachineID ||
		m.NodeID != seed.OriginalNodeID || !clusterSSHStorageName(m.Name) || len(m.Name) > 63 || m.VoterID == 0 || len(validateClusterIP("node", m.Address)) != 0 {
		return nil, errBootstrapPassive
	}
	plan.images = maps.Clone(plan.images)
	for _, role := range permanentRoles {
		if !(clusterbootstrap.InitialWorkload{Role: role}).ValidImage(plan.images[role]) {
			return nil, errBootstrapPassive
		}
	}
	start := &initialControllerStartup{boundary: &host, deploymentUID: plan.deploymentUID, current: current}
	start.pending = func(c *clusterController, claimed bool) (initialBoundary, error) {
		runner, ok := c.runner.(*kubernetesClusterStepRunner)
		if !ok || runner == nil || start.pendingDB == nil || start.pendingDB == runner.db || runner.namespace != "borealis" || runner.kube == nil || runner.kube.httpClient == nil || c.holder == "" ||
			runner.controllerHolder != c.holder || c.store == nil || c.store.db == nil || c.store.db != runner.db {
			return nil, errBootstrapPassive
		}
		return plan.pending(host, runner.kube, start.pendingDB, c.holder, claimed), nil
	}
	return start, nil
}

// Direct and delegated bootstrap use exactly the same protected decision.
// No runtime controller, store or application pool is constructed on the host.
func (plan initialControllerPlan) pending(host initialCustody, kube *kubernetesAPIClient, db *sql.DB, holder string, claimed bool) *initialCustody {
	m, seed := plan.member, host.Intent.Seed
	bound := plan.pendingPlacement(host, kube, holder, claimed, func(ctx context.Context, r *initialRead) error {
		var err error
		if claimed && r.WorkerInventory && r.Unlocked && r.Keys && r.Scheduler && r.Hosting && r.Edge {
			r.Sites, err = readClusterSSHWorkerCensus(ctx, db, plan.workerWindow)
			if err == nil {
				r.Routes, err = readClusterSSHCurrentWorkerRoutes(ctx, db)
			}
			if err != nil {
				return err
			}
		} else {
			r.WorkerInventory = false
		}
		return nil
	})
	bound.PendingLease = func(ctx context.Context, r *initialRead) (time.Time, error) {
		if !initialLeaseEligible(*r, claimed, plan.deploymentUID) {
			return time.Time{}, errBootstrapPassive
		}
		origin, err := initialExpansionOrigin(*r)
		if err != nil || origin != plan.origin {
			return time.Time{}, errBootstrapPassive
		}
		owner := (initialNativePlan{clusterDigest: plan.clusterDigest}).owner(host.Intent, r.Bootstrap.KubeSystemUID)
		if err := verifyInitialClosure(ctx, kube, db, *r, owner); err != nil {
			return time.Time{}, err
		}
		return initialMemberLease(ctx, db, seed, host.Intent.Release, m, holder, r.Bootstrap.First.SystemID, true)
	}
	bound.Authorize = func(ctx context.Context, actor initialActor, r initialRead) error {
		if actor != controller || !r.Exclusive || r.Owner.Holder != holder || ctx.Err() != nil {
			return errBootstrapPassive
		}
		// Native authority rechecks the effect and current preconditions.
		// Never retain a SQL connection across that call.
		if err := host.Authorize(ctx, actor, r); err != nil {
			return err
		}
		_, err := initialMemberLease(ctx, db, host.Intent.Seed, host.Intent.Release, m, holder, r.Bootstrap.First.SystemID, false)
		return err
	}
	bound.Complete = func(ctx context.Context, r initialRead, check func(context.Context) error) error {
		if !claimed || !initialLeaseEligible(r, true, plan.deploymentUID) || check(ctx) != nil {
			return errBootstrapPassive
		}
		if plan.probes == nil {
			return errBootstrapPassive
		}
		probes, err := plan.probes(ctx, m)
		if err != nil || !clusterProbeSetHealthy(probes) || check(ctx) != nil {
			return errors.Join(errBootstrapPassive, err)
		}
		a, enabled, err := readInitialAuthority(ctx, db, host.Intent.Seed.ClusterID)
		if err != nil || enabled || a.Member != m || a.Deployment != plan.deploymentUID || a.Origin != plan.origin || a.initialIntent != host.Intent ||
			a.ClusterDigest != plan.clusterDigest || !maps.Equal(a.Images, plan.images) {
			return errBootstrapPassive
		}
		if err := a.corroborate(ctx, kube, r.readyDigest, check); err != nil {
			return err
		}
		return enableInitialMember(ctx, db, r, host.Intent.Release, m, holder, probes, a)
	}
	return &bound
}

// No SQL lease mutation until the protected host observation agrees with
// the sealed installation. Lease ownership itself is established in SQL.
func initialLeaseEligible(r initialRead, claimed bool, deploymentUID string) bool {
	o := r.Bootstrap
	if r.Actor != controller || !r.Current || !r.NoConflicts || !r.Exclusive || !r.ServerVerified || !r.DependenciesReady ||
		r.Server != observationPresent || r.Dependencies != observationPresent || r.SchemaJob == observationUnknown ||
		r.SchemaJob == observationPresent && !r.SchemaJobOwned || !r.SchemaCommitted || !r.WireGuard.Bound() || !r.ControllerStarted || r.Controller.Read != observationPresent ||
		r.ControllerUID != deploymentUID || r.Controller.UID != deploymentUID || r.Controller.Seed != o.Receipt.Seed ||
		!r.Controller.InitialFieldsMatch || !o.Sealed || !o.Live.matches(o.First, o.Receipt) ||
		r.Owner.Attempt < 1 || r.Owner.ID != o.Receipt.Seed.OperationID || r.Owner.Generation != o.Receipt.Seed.Generation {
		return false
	}
	step := nextBootstrapStep(o).Action
	return claimed && step == bootstrapController || !claimed && step == bootstrapAwaitClaim
}

func (plan initialControllerPlan) pendingPlacement(host initialCustody, kube *kubernetesAPIClient, holder string, claimed bool, census func(context.Context, *initialRead) error) initialCustody {
	m, seed := plan.member, host.Intent.Seed
	// Copy per tick. A previous claim observation never overwrites the
	// journal, and reconcile checks it again inside the exclusive lock.
	bound := host
	bound.Read = func(ctx context.Context, actor initialActor) (initialRead, initialIdentity, error) {
		if actor != controller {
			return initialRead{}, initialIdentity{}, errBootstrapPassive
		}
		r, id, err := host.Read(ctx, actor)
		if err != nil || id.NodeUID != m.UID || id.VoterID != m.VoterID || r.NodeName != m.Name ||
			r.Controller.UID != plan.deploymentUID || !r.Controller.InitialFieldsMatch ||
			!r.Bootstrap.Database.InitialFieldsMatch || !r.Bootstrap.Projection.InitialFieldsMatch ||
			r.Owner.Holder != "" && r.Owner.Holder != holder || r.Owner.ID != seed.OperationID || r.Owner.Generation != seed.Generation {
			return initialRead{}, initialIdentity{}, errors.Join(errBootstrapPassive, err)
		}
		if err = plan.placement(ctx, kube, &r, seed.SourceSHA, claimed); err != nil {
			return initialRead{}, initialIdentity{}, err
		}
		r.Sites, r.Routes, r.census = nil, nil, ""
		if plan.probes == nil && census == nil && claimed {
			if err := plan.postSealSetup(ctx, initialKubeReader(ctx, kube), &r); err != nil {
				return initialRead{}, initialIdentity{}, err
			}
		}
		if census != nil {
			if err := census(ctx, &r); err != nil {
				return initialRead{}, initialIdentity{}, err
			}
		}
		r.Owner.Holder, r.LeaseUntil = holder, time.Time{}
		return r, id, nil
	}
	return bound
}
