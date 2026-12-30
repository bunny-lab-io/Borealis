package main

import (
	"context"
	"strings"
	"testing"

	"borealis/api-backend/internal/clusterbootstrap"
)

func TestProtectedRolloutCompletion(t *testing.T) {
	u := privateUpdate{node: newClusterUUID(), nodeUID: newClusterUUID(), owner: operationOwner{ID: newClusterUUID(), Attempt: 1, Holder: "successor", Generation: 2}}
	prev := u.owner
	prev.Holder, prev.Generation = "earlier", 1
	jobs := nativeJobHistory{}
	if u.completedRollout(jobs) {
		t.Fatal("absence is not completion")
	}
	for step, action := range map[string]string{"redeploy_revision": "RedeployRevision", "promote_candidate": "PromoteCandidate", "inspect_role_health": "InspectHealth", "exit_drain": "ExitApplicationDrain"} {
		phase := "node:" + u.node + ":" + step
		jobs[step] = nativeJobObservation{JobUID: newClusterUUID(), PodUID: newClusterUUID(), Result: "complete", Charge: nativeJobCharge{Phase: phase, Step: phase, Action: action, Node: u.node, NodeUID: u.nodeUID, Owner: prev}}
	}
	if !u.completedRollout(jobs) {
		t.Fatal("verified predecessor receipts unavailable")
	}
	for k, o := range jobs {
		delete(jobs, k)
		if u.completedRollout(jobs) {
			t.Fatal("missing", k)
		}
		changed := o
		changed.Charge.NodeUID = newClusterUUID()
		jobs[k] = changed
		if u.completedRollout(jobs) {
			t.Fatal("foreign node", k)
		}
		changed = o
		changed.Result = ""
		jobs[k] = changed
		if u.completedRollout(jobs) {
			t.Fatal("unsettled", k)
		}
		jobs[k] = o
	}
}

func testPrivateSource() privatePredecessor {
	return privatePredecessor{Release: "dev-" + strings.Repeat("b", 64), SHA: strings.Repeat("b", 40), K3s: clusterbootstrap.K3sPins().Version, Ancestor: "2026.12.1-rc.13", AncestorSHA: strings.Repeat("d", 40), Floor: "2026.12.1"}
}
func TestProtectedSingletonUpdate(t *testing.T) {
	b := testPrivateSource()
	for _, bad := range []func(*privatePredecessor){
		func(x *privatePredecessor) { x.Floor = "2026.12.2" }, func(x *privatePredecessor) { x.Ancestor = x.Release }, func(x *privatePredecessor) { x.K3s = "latest" }, func(x *privatePredecessor) { x.AncestorSHA = "" }} {
		x := b
		bad(&x)
		if x.valid() {
			t.Fatalf("invalid source allowed %#v", x)
		}
	}
	tr := newExpansionTrial()
	fixture := runtimeFixtureFor(tr, 1, 1)
	e := fixture.e
	u := privateUpdate{source: b, release: "dev-" + strings.Repeat("c", 64), sha: strings.Repeat("c", 40), id: tr.p.operation.ID, holder: e.CurrentOwner.Holder, node: e.Enrolled[0].NodeID, name: e.Enrolled[0].Name, step: "verify_cluster", state: "running", attempt: 1, writer: expansionWriter{origin: tr.origin}}
	e.CurrentOwner.ID = u.id
	e.CurrentOwner.Attempt = u.attempt
	e.ExpectedOwner = e.CurrentOwner
	e.State.BaselineSHA, e.State.BaselineRelease = b.SHA, b.Release
	e.ServingSHA, e.ServingRelease = b.SHA, b.Release
	e.RecoveryVerified = true
	e.State.ActiveOperation = u.id
	op := clusterControllerOperation{ID: u.id, Kind: "engine_update", State: "running", CurrentStep: u.step, Attempt: 1, TargetRelease: u.release, TargetSHA: u.sha, Payload: map[string]any{"source_release": b.Release, "source_sha": b.SHA, "development_version_floor": b.Floor, "source_k3s_version": b.K3s, "scope": "all", "update_node_ids": []any{u.node}, "compatibility": map[string]any{"database_migration": "expand-contract"}}}
	e.Operation = op
	nodes := []clusterControllerNode{{ID: u.node, Name: e.Enrolled[0].Name, ReleaseTag: b.Release, ReleaseSHA: b.SHA}}
	if !u.target(op, nodes) || !u.eligible(e, tr.now, false) || u.eligible(e, tr.now, true) {
		t.Fatal("unverified target", u.matches(op), projectTopology(e, tr.now))
	}
	steps, err := clusterOperationSteps(op, nodes)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, step := range steps {
		got[step.Name]++
	}
	for _, step := range []string{"preflight", "pre_change_snapshot", "expand_schema", "node:" + u.node + ":inspect_health", "node:" + u.node + ":minimum_ready_soak", "verify_cluster"} {
		if got[step] != 1 {
			t.Fatal(step)
		}
	}
	if got["finalize_schema"] != 0 {
		t.Fatal("premature finalization")
	}
	e.ServingRelease, e.ServingSHA = u.release, u.sha
	if !u.eligible(e, tr.now, true) {
		t.Fatal("did not recognize target")
	}
	for _, change := range []func(*topologyEvidence){
		func(x *topologyEvidence) { x.CurrentOwner.Generation++ }, func(x *topologyEvidence) { x.EdgeReady = false }, func(x *topologyEvidence) { x.WorkloadsReady = false }, func(x *topologyEvidence) { x.RecoveryVerified = false }, func(x *topologyEvidence) { x.Database.SystemID++ }, func(x *topologyEvidence) { x.Fenced = false }, func(x *topologyEvidence) { x.LeaseUntil = tr.now }} {
		bad := e
		change(&bad)
		if u.eligible(bad, tr.now, true) {
			t.Fatal("unsafe completion")
		}
	}
	if !coerceClusterBool(completedEngineReleaseConfig(map[string]any{}, op)["qualification_schema_finalize_pending"]) {
		t.Fatal("lost deferred contract")
	}
	spec := clusterSSHStorageMap(fixture.o.cluster, "spec")
	spec["accessMode"] = "Direct"
	spec["releaseChannel"] = "development"
	spec["baselineRelease"] = u.release
	spec["baselineSHA"] = u.sha
	if err = u.project(context.Background(), e, fixture.o, true); err != nil {
		t.Fatal("lost acknowledgement", err)
	}
	spec["baselineSHA"] = b.SHA
	if err = u.project(context.Background(), e, fixture.o, true); err == nil {
		t.Fatal("mixed release")
	}
	op.Payload["update_node_ids"] = []string{newClusterUUID()}
	if u.matches(op) {
		t.Fatal("changed target")
	}
}
