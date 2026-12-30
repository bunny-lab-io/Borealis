package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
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
		g, r := s.observe()
		if policy {
			// A combined policy request requires the original independently
			// recorded checkpoint on the still-closed projection.
			a := expansionWAL{Primary: s.g.primary.member, Storage: newClusterUUID(), Timeline: 1, History: "00000001", Flush: s.p.flush}
			id, ok := expansionTarget(s.cr, s.origin, false)
			checkpoint := expansionMutation{Target: id, Owner: s.p.operation, From: s.origin, Action: checkpointWAL, Before: "initial", WAL: a}
			if !ok || !s.deliver(t, s.cr, checkpoint.patch(false)) {
				t.Fatal("checkpoint")
			}
			w := expansionWriter{origin: s.origin, proof: s.p}
			s.p = w.acknowledged(a, m.Target.Revision)
			s.g.primary.timeline, g.primary.timeline = 1, 1
			r.wal, r.marker, r.timeline, m.WAL = a, s.p.marker, a.Timeline, a
		}
		s.g.pending = &m
		g.pending = &m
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
			old := expansionAnnotation(s.cr, expansionReceiptKey)
			ann := clusterSSHStorageMap(clusterSSHStorageMap(s.cr, "metadata"), "annotations")
			delete(ann, expansionReceiptKey)
			if _, err := b.submit(ctx, g, o, r, &m); !errors.Is(err, errExpansionHeld) || count != 0 {
				t.Fatal("missing independent WAL receipt")
			}
			ann[expansionReceiptKey] = old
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

func TestProtectedControllerSubmission(t *testing.T) {
	s := newExpansionTrial()
	clusterSSHStorageMap(s.cr, "metadata")["generation"] = json.Number("1")
	sent := 0
	var saved *http.Request
	guard := protectedControlHTTP{origin: s.origin, downstream: bootstrapRoundTripper(func(r *http.Request) (*http.Response, error) {
		sent++
		saved = r.Clone(r.Context())
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}
	kube := kubernetesAPIClient{baseURL: "https://kube.test", httpClient: &http.Client{Transport: guard}}
	ctx := context.Background()
	m, ok := s.plan()
	if !ok {
		t.Fatal("no original close")
	}
	var observed clusterNativeObservationObject
	for _, method := range []string{http.MethodDelete, http.MethodPut, http.MethodPatch, http.MethodPost} {
		if err := kube.clusterSSHPrivateJSON(ctx, method, expansionProjection, m.patch(false), &observed); err == nil || sent != 0 {
			t.Fatal("generic mutation", method)
		}
	}
	forged := m.patch(false)
	forged["spec"] = map[string]any{"activeSize": 3}
	if err := kube.protectedPatch(ctx, s.origin, expansionProjection, forged, &observed); err == nil || sent != 0 {
		t.Fatal("extra fields")
	}
	if err := kube.protectedPatch(ctx, s.origin, expansionProjection, m.patch(false), &observed); err != nil || sent != 1 {
		t.Fatal("original CAS", err, sent)
	}
	saved.Body = io.NopCloser(strings.NewReader(expansionWire(m.patch(false))))
	if _, err := guard.RoundTrip(saved); err == nil || sent != 1 {
		t.Fatal("permit reused")
	}
}

func TestProtectedPairProjection(t *testing.T) {
	for _, mode := range []string{"direct", "retained", "closed", "foreign VIP", "foreign revision", "foreign request", "lost reply"} {
		t.Run(mode, func(t *testing.T) {
			s := newExpansionTrial()
			state := topologyFixture(3, time.Now()).State
			f, owner := s.origin, s.p.operation
			state.ActiveOperation = owner.ID
			state.ClusterID = f.Installation
			state.BaselineRelease = "2026.12.1-rc.13"
			state.Config = map[string]any{"expansion_drain": expansionWire(f.transition(owner.ID, false))}
			old := state
			old.ActiveSize, old.DesiredSize = 1, 1
			old.EdgeVIP, old.ControlPlaneVIP = "", ""
			if mode == "retained" {
				old.EdgeVIP, old.ControlPlaneVIP = state.EdgeVIP, state.ControlPlaneVIP
			}
			spec, _, err := projectClusterResource(old, true)
			if err != nil {
				t.Fatal(err)
			}
			s.cr["spec"] = spec
			id, ok := expansionTarget(s.cr, f, false)
			if !ok {
				t.Fatal("missing projection")
			}
			m := expansionMutation{Target: id, Owner: owner, From: f, Action: "open quorum", Before: "fixture"}
			if !s.deliver(t, s.cr, m.patch(false)) {
				t.Fatal("opening")
			}
			switch mode {
			case "closed":
				clusterSSHStorageMap(clusterSSHStorageMap(s.cr, "metadata"), "annotations")[expansionClosureKey] = expansionWire(f.transition(owner.ID, true))
			case "foreign VIP":
				spec["clusterVIP"] = "10.0.0.23"
			case "foreign revision":
				spec["baselineSHA"] = strings.Repeat("9", 40)
			case "foreign request":
				owner.Attempt++
			}
			count := 0
			guard := protectedControlHTTP{origin: f, downstream: bootstrapRoundTripper(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != expansionProjection {
					t.Fatal("target")
				}
				if r.Method != http.MethodGet {
					var patch map[string]any
					if r.Method != http.MethodPatch || json.NewDecoder(r.Body).Decode(&patch) != nil || len(patch) != 2 ||
						len(nestedMap(patch, "metadata")) != 2 || len(nestedMap(patch, "spec")) != 4 || !s.deliver(t, s.cr, patch) {
						t.Fatal("conditional patch")
					}
					count++
					if mode == "lost reply" {
						return nil, io.EOF
					}
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(expansionWire(s.cr)))}, nil
			})}
			k := kubernetesAPIClient{baseURL: "https://kube.test", httpClient: &http.Client{Transport: guard}}
			call := func() error { return k.resizeProtectedProjection(context.Background(), f, owner, state) }
			err = call()
			if mode == "lost reply" {
				if !errors.Is(err, errExpansionCommit) {
					t.Fatal("missed uncertain outcome", err)
				}
				err = call()
			}
			if mode == "direct" || mode == "retained" || mode == "lost reply" {
				if err != nil || call() != nil || count != 1 || m.outcome(s.cr) != "applied" || nestedMap(s.cr, "spec")["clusterVIP"] != state.EdgeVIP {
					t.Fatal("resize", err, count)
				}
			} else if err == nil || count != 0 {
				t.Fatal("unjustified projection")
			}
		})
	}
}

func TestProtectedPairSourceBinding(t *testing.T) {
	now := time.Now()
	e := topologyFixture(3, now)
	e.KubeSystemUID = newClusterUUID()
	if pairRoster(e) != nil {
		t.Fatal("unbound source")
	}
	e.SourceVoter = e.Voters[0]
	initial := pairRoster(e)
	if len(initial) != 3 || !initial[e.Seed.OriginalNodeID].Source {
		t.Fatal("missing source")
	}
	e.Voters[0].ID++
	e.Enrolled[0].VoterID++
	if pairRoster(e) != nil {
		t.Fatal("source voter reissued")
	}
	e.Voters[0] = e.SourceVoter
	e.Enrolled[0].VoterID = e.SourceVoter.ID
	e.Voters[0].Name = e.Enrolled[0].Name + "-0000aaaa"
	if pairRoster(e) != nil {
		t.Fatal("source etcd name changed")
	}
	// Preserve the founding provenance. A distinct, verified retained source
	// can anchor a later pair without the founding machine or its journal.
	next := topologyFixture(4, now)
	e.Enrolled, e.Voters = next.Enrolled[1:], next.Voters[1:]
	e.SourceVoter = e.Voters[0]
	if pairRoster(e) != nil {
		t.Fatal("survivor without retirement evidence")
	}
	e.Retirement = &founderRetirement{Seed: e.Seed, Previous: next.Enrolled[0], Survivor: e.Enrolled[0], OperationID: newClusterUUID(), Settled: true, PermanentlyFenced: true}
	if roster := pairRoster(e); len(roster) != 3 || !roster[e.Enrolled[0].NodeID].Source {
		t.Fatal("retained source refused")
	}
	e.Retirement.PermanentlyFenced = false
	if pairRoster(e) != nil {
		t.Fatal("uncertain retirement")
	}
}
