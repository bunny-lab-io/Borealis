package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"
)

func pairCheckpoint(s *expansionTrial) topologyEvidence {
	e := topologyFixture(1, time.Now())
	e.Seed.ClusterID, e.Seed.OperationID = s.origin.Installation, s.origin.Operation
	e.Handoff.Seed, e.State.ClusterID = e.Seed, s.origin.Installation
	e.Handoff.DatabaseUID, e.Database.ClusterUID = s.origin.Database, s.origin.Database
	e.Handoff.ProjectionUID, e.ProjectionUID = s.origin.Projection, s.origin.Projection
	e.Database.SystemID, e.DatabaseSystemID, e.Database.Timeline = s.origin.System, s.origin.System, s.p.timeline
	e.CurrentOwner, e.ExpectedOwner = s.p.operation, s.p.operation
	e.State.ActiveOperation = s.p.operation.ID
	e.Operation = clusterControllerOperation{ID: s.p.operation.ID, Attempt: s.p.operation.Attempt, Kind: "ssh_onboarding", State: "running", CurrentStep: "apply_membership"}
	e.LeaseUntil, e.RecoveryVerified = s.g.until, true
	return e
}

func TestProtectedPairTransport(t *testing.T) {
	for _, policy := range []bool{false, true} {
		s := newExpansionTrial()
		s.now = time.Now()
		s.g.until = s.now.Add(time.Minute)
		s.g.primary = expansionPrimary{member: "borealis-postgres-1", storage: "pv-1", history: "fixture", system: s.p.system, timeline: s.p.timeline}
		obj, path := s.cr, expansionProjection
		if policy {
			s.g.sql = s.origin.transition(s.g.owner.ID, true)
			s.g.drained = true
			clusterSSHStorageMap(clusterSSHStorageMap(s.cr, "metadata"), "annotations")[expansionClosureKey] = expansionWire(s.g.sql)
			obj, path = s.db, clusterSSHStoragePostgresPath
		}
		clusterSSHStorageMap(obj, "metadata")["generation"] = json.Number("1")
		m, ok := s.plan()
		if !ok || m.Before == "" {
			t.Fatal("missing plan", policy, m.Action)
		}
		s.g.pending = &m
		g, r := s.observe()
		o := expansionObservation{gate: g, cluster: s.cr, database: s.db}
		count := 0
		kube := &kubernetesAPIClient{baseURL: "https://kube.test", httpClient: &http.Client{Transport: bootstrapRoundTripper(func(req *http.Request) (*http.Response, error) {
			var patch map[string]any
			if req.Method != http.MethodPatch || req.URL.Path != path || req.Header.Get("Content-Type") != "application/merge-patch+json" ||
				json.NewDecoder(req.Body).Decode(&patch) != nil || !s.deliver(t, obj, patch) {
				t.Fatal("unsafe conditional submission")
			}
			count++
			return nil, io.ErrUnexpectedEOF
		})}}
		b := protectedPair{w: expansionWriter{origin: s.origin, proof: s.p, runtime: new(expansionRuntime)}, kube: kube}
		ctx := context.Background()
		if _, err := b.submit(ctx, g, o, r, &m); !errors.Is(err, errExpansionHeld) || count != 0 {
			t.Fatal("no resume observer")
		}
		e := pairCheckpoint(s)
		b.resume = func(context.Context) (topologyEvidence, error) { return e, nil }
		for reason, change := range map[string]func(){
			"locked":                    func() { e.Unlocked = false },
			"no verified keys":          func() { e.KeysVerified = false },
			"unknown recovery":          func() { e.RecoveryVerified = false },
			"unproved release":          func() { e.ReleaseVerified = false },
			"old attempt":               func() { e.Operation.Attempt++ },
			"renewed by another holder": func() { e.CurrentOwner.Holder = "changed"; e.ExpectedOwner = e.CurrentOwner },
			"observed timeline changed": func() { e.Database.Timeline++ },
			"wrong step":                func() { e.Operation.CurrentStep = "verify_quorum" },
			"expired observation":       func() { e.ValidUntil = time.Now() },
		} {
			change()
			if reason == "locked" {
				members := []expansionMember{{nodeID: e.Database.PrimaryNodeID, member: g.primary.member, address: "10.22.0.1"}}
				if _, ok := controllerRoute(e, members, s.origin, time.Now()); !ok {
					t.Fatal("locked lease route must remain observable")
				}
			}
			if _, err := b.submit(ctx, g, o, r, &m); !errors.Is(err, errExpansionHeld) || count != 0 {
				t.Fatal("sent despite", reason, err)
			}
			e = pairCheckpoint(s)
		}
		expired := g
		expired.until = time.Now().Add(-time.Second)
		if _, err := b.submit(ctx, expired, o, r, &m); !errors.Is(err, errExpansionHeld) || count != 0 {
			t.Fatal("expired owner submitted")
		}
		if policy {
			unverified := r
			unverified.backup = false
			if _, err := b.submit(ctx, g, o, unverified, &m); !errors.Is(err, errExpansionHeld) || count != 0 {
				t.Fatal("missing recovery evidence")
			}
		}
		if state, err := b.submit(ctx, g, o, r, &m); state != "observe" || !errors.Is(err, errExpansionCommit) || count != 1 || m.outcome(obj) != "applied" {
			t.Fatalf("lost response %s %v count %d", state, err, count)
		}
		// Lost reply does not create permission to issue a second send.
		for _, attempt := range []*expansionMutation{nil, &m} {
			if _, err := b.submit(ctx, g, o, r, attempt); !errors.Is(err, errExpansionHeld) || count != 1 {
				t.Fatal("blind repeat")
			}
		}
		other := s.db
		if policy {
			other = s.cr
		}
		if m.outcome(other) != "unresolved" {
			t.Fatal("wrong target reconciled")
		}
	}
}

func TestProtectedPairRejectsLegacyEntry(t *testing.T) {
	ctx := context.Background()
	c := clusterController{runner: &kubernetesClusterStepRunner{protected: &expansionWriter{}}}
	if handled, err := c.advanceProtectedPair(ctx); !handled || err == nil {
		t.Fatal("missing dedicated pool")
	}
	r := c.runner.(*kubernetesClusterStepRunner)
	if r.expandCNPGForAdmission(ctx, false, nil) != errExpansionHeld || r.admitPendingMembers(ctx, clusterControllerOperation{}, nil) != errExpansionHeld {
		t.Fatal("legacy path available")
	}
	if err := runClusterController(ctx, gatewayConfig{protected: r.protected}); err != errBootstrapPassive {
		t.Fatal("missing bootstrap proof")
	}
}
