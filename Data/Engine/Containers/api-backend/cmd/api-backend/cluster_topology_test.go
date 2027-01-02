package main

import (
	"fmt"
	"testing"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

func topologyFixture(n int, now time.Time) topologyEvidence {
	s := testSeed()
	owner := operationOwner{Holder: "controller-1", Generation: 2}
	e := topologyEvidence{Seed: s, SQL: observationPresent, Projection: observationPresent,
		Handoff:       bootstrapDecision{Seed: s, Action: bootstrapController, DatabaseUID: "db", ProjectionUID: "cr", KubeSystemUID: "kube"},
		KubeSystemUID: "kube", ProjectionUID: "cr", ProjectedGeneration: s.Generation, ServingRelease: "fixture", ServingSHA: s.SourceSHA,
		State: clusterControllerState{ClusterID: s.ClusterID, Enabled: true, DesiredSize: int64(n), ActiveSize: int64(n),
			HMRState: "inactive", BaselineRelease: "fixture", BaselineSHA: s.SourceSHA},
		Database:         databaseAuthority{ClusterUID: "db", SystemID: 99, PrimaryNodeID: s.OriginalNodeID, Synchronous: n == 3},
		DatabaseSystemID: 99, ExpectedOwner: owner, CurrentOwner: owner, ObservedAt: now.Add(-time.Second), ValidUntil: now.Add(time.Minute),
		LeaseUntil: now.Add(time.Second), Quorum: true, WorkloadsReady: true, ReleaseVerified: true, EdgeReady: true, Fenced: true, Unlocked: true, KeysVerified: true}
	if n == 3 {
		e.State.ControlPlaneVIP, e.State.EdgeVIP = "10.0.0.8", "10.0.0.8"
	}
	for i := 1; i <= n; i++ {
		m := topologyMember{NodeID: fmt.Sprintf("20000000-0000-4000-8000-%012d", i), Name: fmt.Sprintf("engine-%d", i),
			UID: fmt.Sprintf("uid-%d", i), MachineID: fmt.Sprintf("machine-%d", i), Address: fmt.Sprintf("10.0.0.%d", i), VoterID: 1<<60 + uint64(i)}
		e.Enrolled = append(e.Enrolled, m)
		e.Nodes = append(e.Nodes, clusterSSHSourceMember{NodeID: m.NodeID, NodeUID: m.UID, Name: m.Name, MachineID: m.MachineID, Address: m.Address})
		e.Voters = append(e.Voters, clusterbootstrap.K3sEtcdMember{ID: m.VoterID, Name: m.Name + "-abcdef01", Address: m.Address})
		e.Database.ReadyNodes = append(e.Database.ReadyNodes, m.NodeID)
	}
	return e
}

func TestTopologyAccessIsIndependentOfIdentity(t *testing.T) {
	now := time.Unix(100, 0)
	for _, n := range []int{1, 3} {
		for _, vip := range []string{"", "10.0.0.8"} {
			for _, public := range []bool{false, true} {
				e := topologyFixture(n, now)
				e.State.ControlPlaneVIP, e.State.EdgeVIP, e.PublicTLS = vip, vip, public
				v := projectTopology(e, now)
				ready := n == 1 || vip != ""
				address, challenge := e.Nodes[0].Address, ""
				if vip != "" {
					address = vip
				}
				if public {
					challenge = "tls-alpn-01"
					if vip != "" {
						challenge = "http-01"
					}
				}
				if v.Address != address || v.Challenge != challenge || !v.RequireProjectedKeys || v.Eligible != ready ||
					v.Redundant != (ready && n == 3) || v.Votes != n || (v.Phase == topologySettled) != ready || !v.DatabaseReady {
					t.Fatalf("members=%d vip=%q public=%t: %+v", n, vip, public, v)
				}
				e.KeysVerified = false
				if view := projectTopology(e, now); view.ApplicationReady || view.Eligible || !view.RequireProjectedKeys {
					t.Fatal(view)
				}
			}
		}
	}
}

func TestTopologyDeniesAmbiguousEvidence(t *testing.T) {
	now := time.Unix(100, 0)
	for _, tc := range []struct {
		name   string
		want   topologyPhase
		change func(*topologyEvidence)
	}{
		{"missing projection", topologyDisputed, func(e *topologyEvidence) { e.Projection = observationAbsent }},
		{"denied projection", topologyUnavailable, func(e *topologyEvidence) { e.Projection = observationUnknown }},
		{"denied SQL", topologyUnavailable, func(e *topologyEvidence) { e.SQL = observationUnknown }},
		{"wrong SQL", topologyDisputed, func(e *topologyEvidence) { e.State.ClusterID = "other" }},
		{"stale generation", topologyDisputed, func(e *topologyEvidence) { e.ProjectedGeneration-- }},
		{"wrong kubernetes", topologyDisputed, func(e *topologyEvidence) { e.KubeSystemUID = "other" }},
		{"new database", topologyDisputed, func(e *topologyEvidence) { e.Database.SystemID++ }},
		{"same name new UID", topologyDisputed, func(e *topologyEvidence) { e.Nodes[1].NodeUID = "other" }},
		{"replaced VIP owner", topologySettled, func(e *topologyEvidence) { e.CurrentOwner.Holder = "other" }},
		{"lost fence", topologySettled, func(e *topologyEvidence) { e.Fenced = false }},
		{"different edge", topologyDisputed, func(e *topologyEvidence) { e.State.EdgeVIP = "10.0.0.10" }},
		{"address collision", topologyDisputed, func(e *topologyEvidence) { e.State.ControlPlaneVIP, e.State.EdgeVIP = "10.0.0.1", "10.0.0.1" }},
		{"duplicate voter", topologyDisputed, func(e *topologyEvidence) { e.Voters[2].ID = e.Voters[1].ID }},
		{"duplicate placement", topologyDisputed, func(e *topologyEvidence) { e.Database.ReadyNodes[2] = e.Database.ReadyNodes[0] }},
		{"no permanent two", topologyDisputed, func(e *topologyEvidence) { e.State.DesiredSize = 2 }},
		{"transient two", topologyDegraded, func(e *topologyEvidence) { e.Voters = e.Voters[:2]; e.Nodes = e.Nodes[:2] }},
		{"one survivor", topologyDegraded, func(e *topologyEvidence) { e.Voters = e.Voters[:1]; e.State.ActiveSize = 1 }},
		{"learner", topologyDegraded, func(e *topologyEvidence) { e.Voters[1].Learner = true }},
		{"no quorum", topologyDegraded, func(e *topologyEvidence) { e.Quorum = false }},
		{"async", topologyDegraded, func(e *topologyEvidence) { e.Database.Synchronous = false }},
		{"failed", topologyFailed, func(e *topologyEvidence) { e.Failed = true }},
		{"setup", topologyInitializing, func(e *topologyEvidence) { e.State.Enabled = false }},
		{"locked", topologySettled, func(e *topologyEvidence) { e.Unlocked = false }},
		{"hmr", topologySettled, func(e *topologyEvidence) { e.State.HMRState = "active" }},
		{"expired lease", topologySettled, func(e *topologyEvidence) { e.LeaseUntil = now }},
		{"expired evidence", topologyUnavailable, func(e *topologyEvidence) { e.ValidUntil = now }},
		{"release drift", topologySettled, func(e *topologyEvidence) { e.ServingSHA = "other" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := topologyFixture(3, now)
			tc.change(&e)
			v := projectTopology(e, now)
			if v.Phase != tc.want || v.Reason == "" || v.Eligible || v.CanResume || !v.RequireProjectedKeys {
				t.Fatal(v)
			}
		})
	}
}

func TestTopologyBootstrapAndResume(t *testing.T) {
	now := time.Unix(100, 0)
	e := topologyEvidence{ObservedAt: now, ValidUntil: now.Add(time.Second), SQL: observationAbsent, Projection: observationAbsent}
	if projectTopology(e, now).Phase == topologyFresh {
		t.Fatal("missing objects treated as fresh")
	}
	e.CleanHost = true
	if projectTopology(e, now).Phase == topologyFresh {
		t.Fatal("absence without positive inventory")
	}
	e.Fresh = verifiedFresh(testSeed())
	other := e
	other.Database.ReadyNodes = []string{"survivor"}
	if projectTopology(other, now).Phase == topologyFresh {
		t.Fatal("existing data ignored")
	}
	other = e
	other.joined.Admission = "prior"
	if projectTopology(other, now).Phase == topologyFresh {
		t.Fatal("existing admission ignored")
	}
	other = e
	other.Database.initial.VolumeUID = "prior"
	if projectTopology(other, now).Phase == topologyFresh {
		t.Fatal("existing storage identity ignored")
	}
	if projectTopology(e, now).Phase != topologyFresh {
		t.Fatal("positive clean preflight ignored")
	}
	e.Seed = testSeed()
	e.Handoff = bootstrapDecision{Seed: e.Seed, Action: bootstrapCreateDB}
	if projectTopology(e, now).Phase != topologyInitializing {
		t.Fatal("interrupted initializer restarted")
	}
	e = topologyFixture(1, now)
	e.State.Status = "stale display label"
	e.ObservedAt = e.ObservedAt.Add(time.Millisecond)
	if !projectTopology(e, now).Eligible {
		t.Fatal("incidental metadata was used for authority")
	}
	e.State.DesiredSize = 3
	e.State.ActiveOperation = e.Seed.OperationID
	e.Operation = clusterControllerOperation{ID: e.State.ActiveOperation, Attempt: 2, State: "running"}
	e.ExpectedOwner.ID, e.ExpectedOwner.Attempt = e.Operation.ID, 2
	e.CurrentOwner = e.ExpectedOwner
	e.WorkloadsReady = false
	e.RecoveryVerified = true
	v := projectTopology(e, now)
	if v.Phase != topologyTransition || !v.CanResume || v.Eligible || v.ApplicationReady || v.Redundant {
		t.Fatal(v)
	}
	for _, edit := range []func(*topologyEvidence){
		func(x *topologyEvidence) { x.ExpectedOwner.Generation++ },
		func(x *topologyEvidence) { x.Operation.Attempt-- },
		func(x *topologyEvidence) { x.LeaseUntil = now },
		func(x *topologyEvidence) { x.RecoveryVerified = false },
		func(x *topologyEvidence) { x.Quorum = false },
		func(x *topologyEvidence) { x.Voters = nil },
		func(x *topologyEvidence) { x.Nodes = nil },
		func(x *topologyEvidence) { x.Database.PrimaryNodeID = "foreign" },
	} {
		other := e
		edit(&other)
		if v = projectTopology(other, now); v.Eligible || v.CanResume {
			t.Fatal(v)
		}
	}
}
