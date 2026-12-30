package main

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"strings"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Revalidate the live Pod, Deployment and selected ReplicaSet. Before the
// startup probe only a passive observation is legal, never a SQL lease.
func (p initialControllerPlan) caller(ctx context.Context, k *kubernetesAPIClient, holder, revision string, passive bool) error {
	_, err := p.callerContainer(ctx, k, holder, revision, passive)
	return err
}

// A controller can restart within one Pod. Reject delayed requests for its
// previous container, even when the same Pod UID and lease holder survive.
func (p initialControllerPlan) callerContainer(ctx context.Context, k *kubernetesAPIClient, holder, revision string, passive bool) (string, error) {
	get := initialKubeReader(ctx, k)
	name := nodeWorkloadDeploymentName(initialControllerRole, p.member.Name)
	if !clusterSSHStorageName(holder) || !vipScopeUUID(p.podUID) || !vipScopeUUID(p.deploymentUID) {
		return "", errBootstrapPassive
	}
	dep, err := get(maintenanceAPIOwnerPrefix + "deployments/" + name)
	d, ok := clusterSSHStorageMetadata(dep, "apps/v1", "Deployment", "borealis")
	if err != nil || !ok || d.Name != name || d.UID != p.deploymentUID {
		return "", errBootstrapPassive
	}
	pod, err := get("/api/v1/namespaces/borealis/pods/" + holder)
	id, ok := clusterSSHStorageMetadata(pod, "v1", "Pod", "borealis")
	if err != nil || !ok || id.Name != holder || id.UID != p.podUID {
		return "", errBootstrapPassive
	}
	if active, err := p.rolePlacement(get, initialControllerRole, revision, dep, pod, false, passive); err != nil || !active {
		return "", errBootstrapPassive
	}
	statuses := anySlice(nestedMap(pod, "status")["containerStatuses"])
	state, _ := statuses[0].(map[string]any)
	return strings.TrimPrefix(clusterSSHStorageText(state, "containerID"), "containerd://"), ctx.Err()
}

// The trusted host supplies its existing release-bound readers, constrained
// workload executor and RW route. No request can choose these dependencies.
// The manager attaches its kernel peer observer on the local action socket.
func (h protectedFirstBootHost) initialManager(ctx context.Context, media initialHostMedia, native initialNativePlan) (*clusterbootstrap.InitialManager, error) {
	k, db := native.kube, native.rw
	p := h.controller
	if !protectedBuild || k == nil || k.httpClient == nil || db == nil || h.create == nil || h.custody.Workload != nil ||
		h.custody.Clock == nil || p.probes == nil || h.custody.Read == nil || h.custody.Authorize == nil || !h.custody.Intent.valid() ||
		h.custody.Intent.ManifestDigest != p.manifestDigest || !clusterBootstrapDigestPattern.MatchString(h.clusterDigest) ||
		p.workerWindow < 60 || p.workerWindow > 3600 || !vipScopeUUID(p.apiServiceUID) || !vipScopeUUID(p.webServiceUID) || p.apiServiceUID == p.webServiceUID {
		return nil, errBootstrapPassive
	}
	// Reconstruct the exact pre-seal publication on a manager restart. The
	// pending SQL row alone never selects the original images or host.
	if media.intent != h.custody.Intent || native.manifestDigest != p.manifestDigest || native.clusterDigest != h.clusterDigest {
		return nil, errBootstrapPassive
	}
	pins, err := media.pinnedWorkloads(ctx)
	if err != nil || !maps.Equal(pins, p.images) {
		return nil, errors.Join(errBootstrapPassive, err)
	}
	var binding string
	err = h.custody.locked(ctx, false, func(j *clusterbootstrap.InitialJournal, r initialReceipt) error {
		if !r.reached(initialBindController) || j.Check(ctx) != nil {
			return errBootstrapPassive
		}
		a, enabled, err := readInitialAuthority(ctx, db, media.intent.Seed.ClusterID)
		if err != nil || enabled && (!r.reached(initialReady) || a.completed(ctx, k, db) != nil) || !a.matches(r) || a.initialIntent != media.intent ||
			a.Deployment != p.deploymentUID || a.Member != p.member || !maps.Equal(a.Images, pins) ||
			a.APIServiceUID != p.apiServiceUID || a.WebServiceUID != p.webServiceUID || a.ClusterDigest != native.clusterDigest {
			return errors.Join(errBootstrapPassive, err)
		}
		binding = initialDigest(a)
		return j.Check(ctx)
	})
	if err != nil {
		return nil, err
	}
	h.custody.Workload = h.create
	h.controller.images = pins
	return &clusterbootstrap.InitialManager{Node: p.member.Name, Control: func(ctx context.Context, q clusterbootstrap.InitialRequest, who clusterbootstrap.InitialCaller, container string, peer func(context.Context) error) (clusterbootstrap.InitialAnswer, error) {
		a, enabled, err := readInitialAuthority(ctx, db, h.custody.Intent.Seed.ClusterID)
		if err != nil || enabled && q.Action != clusterbootstrap.ObserveInitial || !q.Valid(time.Now()) || q.Binding != binding || binding != initialDigest(a) ||
			q.Node != p.member.Name || a.Deployment != q.Deployment || !validClusterSSHPreparationDigest(container) || peer == nil || peer(ctx) != nil {
			return clusterbootstrap.InitialAnswer{}, errors.Join(errBootstrapPassive, err)
		}
		plan := h.controller
		revision := a.Seed.SourceSHA
		if enabled {
			revision = q.Revision
			if !clusterControllerSHARegex.MatchString(revision) {
				return clusterbootstrap.InitialAnswer{}, errBootstrapPassive
			}
			if _, err := plan.selectInstalled(ctx, k, db, a, q.Node, revision, false); err != nil || plan.deploymentUID != q.Deployment || plan.member != a.Member {
				return clusterbootstrap.InitialAnswer{}, errors.Join(errBootstrapPassive, err)
			}
		} else if q.Revision != "" {
			return clusterbootstrap.InitialAnswer{}, errBootstrapPassive
		}
		plan.podUID, plan.origin, plan.clusterDigest = q.ControllerPod, a.Origin, a.ClusterDigest
		verify := func(call context.Context, initial bool) error {
			if ctx.Err() != nil || !q.Valid(time.Now()) || peer(call) != nil || a.peerJob(call, k, q, who, container, plan.images["api-backend"], initial) != nil {
				return errBootstrapPassive
			}
			active, err := plan.callerContainer(call, k, q.Holder, revision, q.Action == clusterbootstrap.ObserveInitial)
			if err != nil || active != q.Container {
				return errBootstrapPassive
			}
			return peer(call)
		}
		if verify(ctx, true) != nil {
			return clusterbootstrap.InitialAnswer{}, errBootstrapPassive
		}
		if enabled {
			// The host cannot reclaim authority. For the same original
			// controller only, attest current local membership and boot.
			if native.voter == nil || a.completed(ctx, k, db) != nil {
				return clusterbootstrap.InitialAnswer{}, errBootstrapPassive
			}
			var r initialRead
			var id initialIdentity
			var name, boot string
			member, err := native.identity(ctx, a.initialIntent, &r, &id, &name, &boot)
			if err != nil || member != a.Member || name != a.VoterName || r.Bootstrap.KubeSystemUID != a.Namespace || verify(ctx, false) != nil {
				return clusterbootstrap.InitialAnswer{}, errors.Join(errBootstrapPassive, err)
			}
			return clusterbootstrap.InitialAnswer{Caller: who, Challenge: q.Challenge(), Stage: clusterbootstrap.ReadyInitial, VoterBoot: boot, Receipt: a.voterReceipt(q, boot)}, ctx.Err()
		}
		return h.initialExchange(ctx, k, db, plan, a, q, who, func(call context.Context) error { return verify(call, false) })
	}}, nil
}

func initialNativeStage(p initialReceipt) string {
	switch {
	case p.reached(initialReady):
		return clusterbootstrap.ReadyInitial
	case p.reached(initialClaim):
		return clusterbootstrap.ClaimedInitial
	case p.reached(bootstrapSeal):
		return clusterbootstrap.SealedInitial
	case p.reached(initialBindController):
		return clusterbootstrap.BoundInitial
	}
	return ""
}

func (h protectedFirstBootHost) initialExchange(ctx context.Context, k *kubernetesAPIClient, db *sql.DB, plan initialControllerPlan,
	a initialAuthority, q clusterbootstrap.InitialRequest, who clusterbootstrap.InitialCaller, verify func(context.Context) error) (clusterbootstrap.InitialAnswer, error) {
	answer := clusterbootstrap.InitialAnswer{Caller: who, Challenge: q.Challenge()}
	read := func() error {
		return h.custody.locked(ctx, false, func(j *clusterbootstrap.InitialJournal, p initialReceipt) error {
			if !a.matches(p) || j.Check(ctx) != nil {
				return errBootstrapPassive
			}
			answer.Stage, answer.Receipt = initialNativeStage(p), initialDigest(p)
			return ctx.Err()
		})
	}
	if err := read(); err != nil {
		return clusterbootstrap.InitialAnswer{}, err
	}
	if q.Action == clusterbootstrap.ObserveInitial {
		return answer, ctx.Err()
	}
	claimed := q.Action == clusterbootstrap.CompleteInitial
	if !claimed && answer.Stage != clusterbootstrap.SealedInitial ||
		claimed && answer.Stage != clusterbootstrap.ClaimedInitial && answer.Stage != clusterbootstrap.ReadyInitial {
		return clusterbootstrap.InitialAnswer{}, errBootstrapPassive
	}
	// Re-read seal and holder under the original native journal lock. A
	// racing successor or delayed request cannot operate on the next slot.
	bound := plan.pending(h.custody, k, db, q.Holder, claimed)
	bound.verifyClaim = func(p initialReceipt) bool {
		return a.matches(p) && initialDigest(p) == answer.Receipt
	}
	lease, authorize := bound.PendingLease, bound.Authorize
	bound.PendingLease = func(call context.Context, r initialRead) (time.Time, error) {
		if verify(call) != nil || r.Bootstrap.First.SystemID != a.Origin.System ||
			(r.Bootstrap.Claim == observationPresent) != claimed {
			return time.Time{}, errBootstrapPassive
		}
		return lease(call, r)
	}
	bound.Authorize = func(call context.Context, actor initialActor, r initialRead) error {
		if verify(call) != nil {
			return errBootstrapPassive
		}
		return authorize(call, actor, r)
	}
	err := bound.UnderOwnership(ctx, controller, func(r initialRead) bootstrapAction {
		if r.Owner.Holder != q.Holder || r.Actor != controller || r.ControllerUID != a.Deployment || !initialLeaseEligible(r, claimed, a.Deployment) {
			return bootstrapHold
		}
		step := initialStep(r, h.custody.Clock())
		if claimed && r.SetupInputs.available(r.NodeName) && h.custody.Clock().Before(r.LeaseUntil) {
			answer.AwaitingUnlock = step == initialUnlock && answer.Stage == clusterbootstrap.ClaimedInitial
			answer.Setup = map[string]string{}
			for _, role := range []string{"api-backend", "borealis-operator", "job-scheduler"} {
				b := r.Roles[role]
				if b.Read == observationPresent && b.Owned && vipScopeUUID(b.UID) && (role == "api-backend" || r.Unlocked && r.Keys && r.Setup) {
					answer.Setup[role] = b.UID
				}
			}
		}
		return step
	})
	if err != nil {
		return clusterbootstrap.InitialAnswer{}, err
	}
	if err := read(); err != nil {
		return clusterbootstrap.InitialAnswer{}, err
	}
	return answer, ctx.Err()
}
