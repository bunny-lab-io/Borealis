package main

import (
	"context"
	"errors"
	"maps"
	"slices"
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
	k := native.kube
	p := h.controller
	if !protectedBuild || k == nil || k.httpClient == nil || native.voter == nil || h.create == nil || h.custody.Workload != nil ||
		h.custody.Clock == nil || p.probes == nil || h.custody.Read == nil || h.custody.Authorize == nil || !h.custody.Intent.Valid() ||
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
	if err := native.bindInitializer(ctx, media); err != nil {
		return nil, err
	}
	var a initialAuthority
	var binding string
	err = h.custody.locked(ctx, false, func(j *clusterbootstrap.InitialJournal, r initialReceipt) error {
		if !r.reached(initialBindController) || j.Check(ctx) != nil {
			return errBootstrapPassive
		}
		var observed initialRead
		var id initialIdentity
		var voterName string
		member, err := native.identity(ctx, media.intent, &observed, &id, &voterName, nil)
		if err != nil || member != p.member || observed.Bootstrap.KubeSystemUID != r.Binding.KubeSystemUID {
			return errBootstrapPassive
		}
		bound := r
		bound.Sequence = 1 + slices.Index(initialOrder, initialBindController)
		req := newInitialSQL(initialSQLReadback, media.intent, member, r.Storage)
		a = initialAuthority{initialIntent: media.intent, Member: member, Storage: r.Storage, VoterName: voterName,
			APIServiceUID: p.apiServiceUID, WebServiceUID: p.webServiceUID, Origin: req.origin(r.Binding.ProjectionUID), Deployment: p.deploymentUID,
			WireGuard: r.Identity.WireGuard, Namespace: r.Binding.KubeSystemUID, ClusterDigest: native.clusterDigest, Images: pins, Bound: initialDigest(bound)}
		if !a.matches(r) {
			return errBootstrapPassive
		}
		req.Authority = &a
		reply, err := native.initialize(ctx, req, j.Check)
		if err != nil || reply.Enabled && (!r.reached(initialReady) || reply.Completion != initialDigest(r) || a.completedProjection(ctx, k, reply.Completion) != nil) {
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
		// This branch can only attest local voter identity. The controller
		// verifies the current SQL release and eligibility independently.
		voter := q.Revision != ""
		if voter && q.Action != clusterbootstrap.ObserveInitial || !q.Valid(time.Now()) || q.Binding != binding ||
			q.Node != p.member.Name || a.Deployment != q.Deployment || !validClusterSSHPreparationDigest(container) || peer == nil || peer(ctx) != nil {
			return clusterbootstrap.InitialAnswer{}, errBootstrapPassive
		}
		plan := h.controller
		revision := a.Seed.SourceSHA
		if voter && q.Revision != revision {
			if !clusterControllerSHARegex.MatchString(q.Revision) {
				return clusterbootstrap.InitialAnswer{}, errBootstrapPassive
			}
			var obj clusterNativeObservationObject
			if k.clusterSSHPrivateJSON(ctx, "GET", expansionProjection, nil, &obj) != nil {
				return clusterbootstrap.InitialAnswer{}, errBootstrapPassive
			}
			spec := nestedMap(obj, "spec")
			release := cleanText(spec["baselineRelease"])
			if cleanText(spec["baselineSHA"]) != q.Revision || !validClusterBaselineRelease(release, q.Revision) {
				return clusterbootstrap.InitialAnswer{}, errBootstrapPassive
			}
			images, e := privateRevisionImages(ctx, release, q.Revision)
			if e != nil {
				return clusterbootstrap.InitialAnswer{}, errBootstrapPassive
			}
			revision, plan.images = q.Revision, images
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
		if voter {
			// The host cannot reclaim authority. For the same original
			// controller only, attest current local membership and boot.
			if h.custody.locked(ctx, false, func(j *clusterbootstrap.InitialJournal, r initialReceipt) error {
				if !r.reached(initialReady) || !a.matches(r) || a.completedProjection(ctx, k, initialDigest(r)) != nil {
					return errBootstrapPassive
				}
				return j.Check(ctx)
			}) != nil {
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
		return h.initialExchange(ctx, k, native, plan, a, q, who, func(call context.Context) error { return verify(call, false) })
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

func (h protectedFirstBootHost) initialExchange(ctx context.Context, k *kubernetesAPIClient, native initialNativePlan, plan initialControllerPlan,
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
	bound := plan.pendingPlacement(h.custody, k, q.Holder, claimed, nil)
	bound.verifyClaim = func(p initialReceipt) bool { return a.matches(p) && initialDigest(p) == answer.Receipt }

	owner := native.owner(a.initialIntent, a.Namespace)
	bound.PendingLease = func(call context.Context, r *initialRead) (time.Time, error) {
		if verify(call) != nil || !initialLeaseEligible(*r, claimed, a.Deployment) || r.Bootstrap.First != a.Storage || verifyInitialProjection(call, k, *r, owner) != nil {
			return time.Time{}, errBootstrapPassive
		}
		// No helper Job just to wait for Aegis. The independently running
		// controller checks its own fresh SQL tenure on each restricted launch.
		if claimed && answer.Stage == clusterbootstrap.ClaimedInitial && initialRoleStep(*r) == initialUnlock {
			answer.AwaitingUnlock = true
			answer.Setup = map[string]string{"api-backend": r.Roles["api-backend"].UID}
			return time.Time{}, nil
		}
		req := newInitialSQL(initialSQLTenure, a.initialIntent, a.Member, a.Storage)
		req.Authority, req.Controller = &a, &q
		if claimed && r.WorkerInventory && r.Unlocked && r.Keys && r.Scheduler && r.Hosting && r.Edge {
			req.Window, req.Serving = plan.workerWindow, &r.Serving
		}
		reply, err := native.initialize(call, req, verify)
		if err != nil || reply.Lease <= time.Now().Unix() {
			return time.Time{}, errors.Join(errBootstrapPassive, err)
		}
		if req.Serving != nil && reply.Census {
			r.census = initialDigest([]any{r.NodeName, r.Serving})
		}
		return time.Unix(reply.Lease, 0), nil
	}
	bound.Authorize = func(call context.Context, actor initialActor, r initialRead) error {
		if actor != controller || !r.Exclusive || r.Owner.Holder != q.Holder || !h.custody.Clock().Before(r.LeaseUntil) || verify(call) != nil {
			return errBootstrapPassive
		}
		return h.custody.Authorize(call, actor, r)
	}
	bound.Complete = func(call context.Context, r initialRead, check func(context.Context) error) error {
		if !claimed || r.census == "" || r.census != initialDigest([]any{r.NodeName, r.Serving}) || !initialLeaseEligible(r, true, a.Deployment) || check(call) != nil {
			return errBootstrapPassive
		}
		probes, err := plan.probes(call, a.Member)
		if err != nil || !clusterProbeSetHealthy(probes) || check(call) != nil {
			return errors.Join(errBootstrapPassive, err)
		}
		req := newInitialSQL(initialSQLComplete, a.initialIntent, a.Member, a.Storage)
		req.Authority, req.Controller, req.Ready, req.Lease = &a, &q, r.readyDigest, r.LeaseUntil.Unix()
		req.Window, req.Serving = plan.workerWindow, &r.Serving
		req.Probes = map[string]string{}
		for _, key := range initialMemberProbes {
			req.Probes[key] = cleanText(probes[key])
		}
		if err := a.corroborate(call, k, r.readyDigest, check); err != nil {
			return err
		}
		_, err = native.initialize(call, req, check)
		return err
	}
	err := bound.UnderOwnership(ctx, controller, func(r initialRead) bootstrapAction {
		if r.Owner.Holder != q.Holder || r.Actor != controller || r.ControllerUID != a.Deployment || !initialLeaseEligible(r, claimed, a.Deployment) {
			return bootstrapHold
		}
		step := initialStep(r, h.custody.Clock())
		if claimed && r.SetupInputs.available(r.NodeName) && h.custody.Clock().Before(r.LeaseUntil) {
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
