package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestInitialLaunchBoundaries(t *testing.T) {
	e := topologyFixture(1, time.Now())
	seed := e.Seed
	target := protectedLaunchTarget{"api-backend-engine-1-a95f4", newClusterUUID(), e.Enrolled[0].Name}
	origin := expansionFence{Installation: seed.ClusterID, Database: newClusterUUID(), Projection: newClusterUUID(), Operation: seed.OperationID, System: 1<<63 + 3, Epoch: 1}
	proof := protectedLaunchProof{Role: "api-backend", Holder: "pending", Revision: seed.SourceSHA, NodeID: seed.OriginalNodeID, PodUID: target.PodUID, DeploymentUID: newClusterUUID(),
		ControllerUID: newClusterUUID(), Origin: origin, Generation: seed.Generation, Until: time.Now().Add(time.Second), Setup: true,
		WireGuard: initialWireGuardBinding{Read: observationPresent, UID: newClusterUUID(), PublicDigest: "sha256:" + strings.Repeat("2", 64)},
		Pending:   &pendingInstallation{seed, e.Enrolled[0], "2026.12.1-rc.13"}}
	ctx := context.WithValue(context.Background(), protectedLaunchTarget{}, target)
	live := proof
	controller := clusterController{holder: "pending", startup: &initialControllerStartup{holder: "pending"}}
	controller.startup.launch = func(context.Context, *clusterController, string, protectedLaunchTarget) (protectedLaunchProof, error) {
		return live, nil
	}
	if p, err := controller.protectedLaunch(ctx, proof.Role); err != nil || p != proof || !p.pendingValid() {
		t.Fatal("valid startup refused", err)
	}
	for _, edit := range []func(*protectedLaunchProof){
		func(p *protectedLaunchProof) { p.PodUID = newClusterUUID() },
		func(p *protectedLaunchProof) { p.Holder = "previous" },
		func(p *protectedLaunchProof) { p.Role = "borealis-operator" },
		func(p *protectedLaunchProof) { p.DeploymentUID = p.PodUID },
		func(p *protectedLaunchProof) { p.Until = time.Now() },
		func(p *protectedLaunchProof) { p.Until = time.Now().Add(time.Hour) },
		func(p *protectedLaunchProof) { p.WireGuard.UID = "" },
		func(p *protectedLaunchProof) { p.Origin.Closed = true },
	} {
		live = proof
		edit(&live)
		if _, err := controller.protectedLaunch(ctx, proof.Role); err == nil {
			t.Fatal("unsafe startup accepted")
		}
	}
	live = proof
	if _, err := controller.protectedLaunch(context.Background(), proof.Role); err == nil {
		t.Fatal("missing workload target")
	}
	// A local request may reuse the launch proof between reports. Each
	// periodic report must still reflect a changed controller outcome.
	live.Until = time.Now().Add(clusterControllerLeaseRenewInterval)
	writer := &expansionWriter{origin: origin, runtime: new(expansionRuntime)}
	read, refresh, ready := setupObserver(live, writer, func(ctx context.Context, role string) (protectedObservation, error) {
		p, err := controller.protectedLaunch(ctx, role)
		o := protectedObservation{Launch: p}
		if err == nil && !p.Setup && !p.Resume {
			src, _ := testLaunchObservation(t)
			o.bind(src.runtime.latest.Load())
			o.Fence, o.Owner.Holder, o.Owner.Generation = p.Origin, p.Holder, p.Generation
			o.Request = protectedObservationRequest{Challenge: newClusterUUID(), Target: target, Role: role, Revision: p.Revision, Installation: origin.Installation, Expires: p.Until.UnixMilli()}
		}
		return o, err
	})
	live.Origin.System++
	if _, err := read(ctx); err != nil {
		t.Fatal("local proof unnecessarily refreshed", err)
	}
	if _, err := refresh(ctx); err == nil {
		t.Fatal("foreign installation accepted")
	}
	live = proof
	if _, err := read(ctx); err != nil {
		t.Fatal(err)
	}
	live.Setup, live.Pending, live.Resume = false, nil, true
	if p, err := read(ctx); err != nil || !p.Resume {
		t.Fatal("enabled member lost restricted unlock", err)
	}
	live = proof
	if _, err := read(ctx); err == nil {
		t.Fatal("re-entered initial setup from restricted recovery")
	}
	live.Setup, live.Pending = false, nil
	if _, err := read(ctx); err == nil {
		t.Fatal("pending setup still active")
	}
	select {
	case <-ready:
	default:
		t.Fatal("verified transition not reported")
	}
	live = proof
	if _, err := read(ctx); err == nil {
		t.Fatal("reactivated restricted setup after handoff")
	}
}

// Admission for an already activated installation depends on the current
// owner and member set, never the survival of the original machine.
func TestInitialRuntimeHandoff(t *testing.T) {
	e := topologyFixture(3, time.Now())
	e.Nodes = e.Nodes[1:]
	e.State.BaselineSHA, e.ServingSHA = strings.Repeat("b", 40), strings.Repeat("b", 40)
	e.CurrentOwner = operationOwner{Holder: "controller-2", Generation: 3}
	w := expansionWriter{runtime: new(expansionRuntime)}
	current := &expansionSample{grant: expansionGrant{owner: e.CurrentOwner}, observed: e.ObservedAt, size: 3}
	w.runtime.latest.Store(current)
	var l initialLaunchState
	if err := l.remember(&w, e); err != nil {
		t.Fatal(err)
	}
	p := l.live.Load()
	if p.sample != current || len(p.members) != 2 || p.members[0] != e.Enrolled[1] || p.members[1] != e.Enrolled[2] || p.revision != e.ServingSHA {
		t.Fatal("wrong active membership")
	}
	e.Enrolled[1].Name = "changed"
	if p.members[0].Name != "engine-2" {
		t.Fatal("shared membership snapshot")
	}
	prior := e
	prior.CurrentOwner.Generation--
	if l.remember(&w, prior) == nil {
		t.Fatal("stale owner")
	}
	w.runtime.revoke()
	if l.remember(&w, e) == nil || l.live.Load().sample == w.runtime.latest.Load() {
		t.Fatal("stale activation survived revocation")
	}
}
