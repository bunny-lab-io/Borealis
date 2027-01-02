package main

import (
	"context"
	"slices"
	"sync/atomic"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Authorize one running process against the exact active Deployment. The
// target has to be able to obtain its initial reply before its first Ready
// probe. A Pending Pod, old ReplicaSet or waiting container cannot do so.
func (p initialControllerPlan) launchPlacement(get initialGet, role, revision string, target protectedLaunchTarget) (string, error) {
	if target.Node != p.member.Name || !clusterSSHStorageName(target.PodName) || !vipScopeUUID(target.PodUID) {
		return "", errBootstrapPassive
	}
	name := nodeWorkloadDeploymentName(role, target.Node)
	dep, err := get(maintenanceAPIOwnerPrefix + "deployments/" + name)
	did, ok := clusterSSHStorageMetadata(dep, "apps/v1", "Deployment", "borealis")
	if err != nil || !ok || did.Name != name {
		return "", errBootstrapPassive
	}
	pod, err := get("/api/v1/namespaces/borealis/pods/" + target.PodName)
	pid, ok := clusterSSHStorageMetadata(pod, "v1", "Pod", "borealis")
	if err != nil || !ok || pid.Name != target.PodName || pid.UID != target.PodUID {
		return "", errBootstrapPassive
	}
	if !liveInitialProcess(pod) {
		return "", errBootstrapPassive
	}
	if current, err := p.roleOnTarget(get, role, revision, dep, pod, false); err != nil || !current {
		return "", errBootstrapPassive
	}
	return did.UID, nil
}

func liveInitialProcess(pod map[string]any) bool {
	status := clusterSSHStorageMap(pod, "status")
	states := anySlice(status["containerStatuses"])
	if len(states) != 1 || status["phase"] != "Running" {
		return false
	}
	container, _ := states[0].(map[string]any)
	live := clusterSSHStorageMap(container, "state")
	if _, err := time.Parse(time.RFC3339Nano, clusterSSHStorageText(clusterSSHStorageMap(live, "running"), "startedAt")); err != nil || len(live) != 1 {
		return false
	}
	return true
}

type initialLaunchState struct {
	completed atomic.Pointer[initialWireGuardBinding]
	pins      atomic.Pointer[privateImagePins]
	receipt   atomic.Pointer[initialReceipt]
	live      atomic.Pointer[initialLaunchPlacement]
}

type initialLaunchPlacement struct {
	sample   *expansionSample
	members  []topologyMember
	revision string
	release  string
}

func (h protectedFirstBootHost) rememberReady(ctx context.Context) error {
	var verified initialReceipt
	err := h.custody.locked(ctx, false, func(j *clusterbootstrap.InitialJournal, receipt initialReceipt) error {
		if !receipt.reached(initialReady) || !h.custody.verifyClaim(receipt) || receipt.ControllerUID != h.controller.deploymentUID || j.Check(ctx) != nil {
			return errBootstrapPassive
		}
		verified = receipt
		return nil
	})
	if err == nil {
		h.launchState.receipt.Store(&verified)
	}
	return err
}

func (e topologyEvidence) currentLaunchMembers() []topologyMember {
	return slices.DeleteFunc(slices.Clone(e.Enrolled), func(m topologyMember) bool {
		return !slices.ContainsFunc(e.Nodes, func(n clusterSSHSourceMember) bool {
			return n.NodeID == m.NodeID && n.NodeUID == m.UID && n.Name == m.Name && n.MachineID == m.MachineID && n.Address == m.Address
		})
	})
}

func launchMember(members []topologyMember, node string) topologyMember {
	for _, m := range members {
		if m.Name == node {
			return m
		}
	}
	return topologyMember{}
}

// Reuse exactly the runtime read that successfully refreshed the SQL guard.
// Keep only observed current members. A merely enrolled former or unavailable
// member cannot inherit a serving process from a matching node name.
func (l *initialLaunchState) remember(w *expansionWriter, e topologyEvidence) error {
	current := w.runtime.latest.Load()
	if current == nil || current.size == 0 || current.grant.owner != e.CurrentOwner || !e.ObservedAt.Equal(current.observed) || !clusterControllerSHARegex.MatchString(e.ServingSHA) {
		return errBootstrapPassive
	}
	members := e.currentLaunchMembers()
	if len(members) == 0 {
		return errBootstrapPassive
	}
	l.live.Store(&initialLaunchPlacement{current, members, e.ServingSHA, e.ServingRelease})
	return nil
}

func (h protectedFirstBootHost) launch(ctx context.Context, c *clusterController, role string, target protectedLaunchTarget) (protectedLaunchProof, error) {
	var none protectedLaunchProof
	runner, ok := c.runner.(*kubernetesClusterStepRunner)
	if !ok || runner == nil || runner.controllerHolder != c.holder || runner.namespace != "borealis" || runner.kube == nil ||
		runner.kube.httpClient == nil || runner.protected == nil || runner.protected.origin != h.controller.origin || c.startup.pendingDB == nil || h.launchState == nil {
		return none, errBootstrapPassive
	}
	p := h.controller
	proof := protectedLaunchProof{Role: role, Holder: c.holder, ControllerUID: p.deploymentUID, Revision: h.custody.Intent.Seed.SourceSHA, PodUID: target.PodUID, Origin: p.origin}
	var expected string
	var err error
	if bound := h.launchState.completed.Load(); bound != nil {
		proof.WireGuard = *bound
	} else if ready := h.launchState.receipt.Load(); ready != nil {
		proof.WireGuard = ready.Identity.WireGuard
	} else {
		err = h.custody.locked(ctx, false, func(j *clusterbootstrap.InitialJournal, receipt initialReceipt) error {
			if !receipt.reached(initialClaim) || !h.custody.verifyClaim(receipt) || receipt.ControllerUID != p.deploymentUID || j.Check(ctx) != nil {
				return errBootstrapPassive
			}
			proof.WireGuard = receipt.Identity.WireGuard
			// The durable Ready slot precedes the SQL enable commit. Keep
			// restricted probes reachable across interruption in that gap.
			// initialMemberLease below requires enabled=0 on the verified
			// pending member. Once SQL enables, only runtime may launch.
			r, id, err := h.custody.Read(ctx, controller)
			r.Actor = controller
			binding := r.Roles[role]
			m := p.member
			if err != nil || !receipt.observed(r, id) || receipt.attach(&r) != nil || !initialLeaseEligible(r, true, p.deploymentUID) ||
				r.NodeName != m.Name || id.NodeUID != m.UID || id.VoterID != m.VoterID || !r.SetupInputs.available(r.NodeName) ||
				binding.Read != observationPresent || !binding.Owned || !vipScopeUUID(binding.UID) || r.Owner.Holder != c.holder ||
				role != "api-backend" && (!r.Unlocked || !r.Keys) || h.custody.Authorize(ctx, controller, r) != nil {
				return errBootstrapPassive
			}
			exp, err := initialMemberLease(ctx, c.startup.pendingDB, receipt.Binding.Seed, h.custody.Intent.Release, m, c.holder, receipt.Storage.SystemID, false)
			if err != nil || !h.custody.Clock().Before(exp) {
				return errBootstrapPassive
			}
			if role == "api-backend" {
				proof.Pending = &pendingInstallation{receipt.Binding.Seed, m, h.custody.Intent.Release}
			}
			expected = binding.UID
			proof.Setup, proof.Generation, proof.Until = true, r.Owner.Generation, exp
			return j.Check(ctx)
		})
		if err != nil {
			return none, err
		}
	}
	if !proof.Setup {
		w := runner.protected
		grant, err := w.observedGrant(true)
		if err != nil {
			return h.maintenanceLaunch(ctx, c, runner, proof, target)
		}
		if grant.owner.Holder != c.holder {
			return none, errBootstrapPassive
		}
		live := h.launchState.live.Load()
		if live == nil || live.sample != w.runtime.latest.Load() || live.sample.grant != grant {
			return none, errBootstrapPassive
		}
		p.member = launchMember(live.members, target.Node)
		if live.revision != proof.Revision {
			p.images, err = h.launchState.images(ctx, live.release, live.revision)
			if err != nil {
				return none, err
			}
		}
		proof.Generation, proof.Until, proof.Revision = grant.owner.Generation, grant.until, live.revision
	}
	proof.NodeID = p.member.NodeID
	proof.DeploymentUID, err = p.launchPlacement(initialKubeReader(ctx, runner.kube), role, proof.Revision, target)
	if err != nil || proof.Setup && expected != proof.DeploymentUID || ctx.Err() != nil {
		return none, errBootstrapPassive
	}
	if until := h.custody.Clock().Add(clusterControllerLeaseRenewInterval); until.Before(proof.Until) {
		proof.Until = until
	}
	return proof, nil
}
