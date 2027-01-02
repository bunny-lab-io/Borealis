package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestExpansionWALForkCoverage(t *testing.T) {
	a := expansionWAL{Primary: "borealis-postgres-1", Storage: newClusterUUID(), Timeline: 1, History: "00000001", Flush: 0xF0}
	r := expansionReplica{timeline: 1, history: a.History, replay: a.Flush, fencedOldPrimary: true}
	if !a.valid() || !a.covers(r) {
		t.Fatal("genesis")
	}
	r.replay = 0x100
	r.history = "00000001@0/F0,00000002@0/F1,00000004"
	r.timeline, r.provenHistory = 4, true
	if !a.covers(r) {
		t.Fatal("covered fork at the boundary")
	}
	for _, bad := range []string{
		"00000004", "00000001@0/EF,00000004", "00000001@0/F0,00000003@0/EF,00000004",
		"00000001@0/101,00000004", "00000001@0/F0,00000002@0/F1,00000002@0/F2,00000004",
		"00000001@0/F0,00000002@0/F1,00000003", "00000001@0/F0,00000004@0/F0",
		"00000001@0/F0,00000004," + strings.Repeat("A", 1024),
	} {
		x := r
		x.history = bad
		if a.covers(x) {
			t.Fatal("accepted incompatible ancestry", bad[:min(64, len(bad))])
		}
	}
	for _, change := range []func(*expansionReplica){
		func(x *expansionReplica) { x.fencedOldPrimary = false }, func(x *expansionReplica) { x.provenHistory = false },
		func(x *expansionReplica) { x.replay = a.Flush - 1 },
	} {
		x := r
		change(&x)
		if a.covers(x) {
			t.Fatal("accepted unsupported promotion")
		}
	}
	a.Timeline, a.History = 2, "00000001@0/EE,00000002"
	if !a.valid() || a.covers(r) {
		t.Fatal("divergent parent with same timeline number")
	}
	r.history = "00000001@0/EE,00000002@0/F2,00000004"
	if !a.covers(r) {
		t.Fatal("matching promoted parent")
	}
}

func TestExpansionWALInvalidation(t *testing.T) {
	s := newExpansionTrial()
	s.g.sql, s.g.drained = s.origin.transition(s.g.owner.ID, true), true
	meta := clusterSSHStorageMap(s.cr, "metadata")
	meta["generation"] = json.Number("1")
	clusterSSHStorageMap(meta, "annotations")[expansionClosureKey] = expansionWire(s.g.sql)
	g, r := s.observe()
	r.checkpoint = true
	r.wal = expansionWAL{Primary: "borealis-postgres-1", Storage: newClusterUUID(), History: "00000001", Timeline: 1, Flush: 0xF0}
	m, ok := g.plan(s.p, s.origin, r, s.cr, s.db, s.now)
	if !ok || m.Action != checkpointWAL || m.Before == "" {
		t.Fatal("checkpoint plan", m)
	}
	s.g.pending = &m
	g.pending = &m
	delayed := g.firstSubmission(s.p, s.origin, r, s.cr, s.db, s.now)
	if delayed == nil {
		t.Fatal("first dispatch")
	}
	meta["resourceVersion"] = "cr-3"
	s.takeover()
	if s.g.invalidate(s.p, s.origin, s.db, s.now) != nil {
		t.Fatal("wrong resource")
	}
	if !s.deliver(t, s.cr, s.g.invalidate(s.p, s.origin, s.cr, s.now)) || s.deliver(t, s.cr, delayed) || m.outcome(s.cr) != "invalidated" || expansionAnnotation(s.cr, expansionClosureKey) != expansionWire(s.g.sql) {
		t.Fatal("invalidation changed closed epoch or allowed a delayed write")
	}
}

func TestExpansionWALCustody(t *testing.T) {
	s := newExpansionTrial()
	m := expansionMutation{Target: clusterSSHStorageIdentity{"borealis-postgres", trialDB, "db-15"}, Owner: s.g.owner, From: s.origin, Action: "protect replicas", Before: "committed",
		WAL: expansionWAL{Primary: "borealis-postgres-1", Storage: newClusterUUID(), Timeline: 1, History: "00000001", Flush: 0xF0}}
	if !s.deliver(t, s.db, m.patch(false)) {
		t.Fatal("fixture")
	}
	o := expansionObservation{database: s.db}
	w := expansionWriter{origin: s.origin, proof: s.p}
	s.takeover()
	w.proof.operation = s.g.owner
	w.readPolicyWAL(o)
	if w.proof.flush != 0xF0 || w.proof.marker == s.p.marker || w.proof.operation.Holder == m.Owner.Holder {
		t.Fatal("stale owner or unbound witness")
	}
	r := expansionReplica{timeline: 1, history: m.WAL.History, replay: m.WAL.Flush, system: s.origin.System, acknowledged: w.proof.marker, fencedOldPrimary: true}
	o.gate.replicas[0] = r
	o.gate.primary = expansionPrimary{m.WAL.Primary, m.WAL.Storage, m.WAL.History, m.From.System, 1}
	o.gate.replicas[0].member, o.gate.replicas[0].storage = m.WAL.Primary, m.WAL.Storage
	if !w.verifyWAL(context.Background(), nil, o, false) {
		t.Fatal("current matching witness")
	}
	ann := clusterSSHStorageMap(clusterSSHStorageMap(s.db, "metadata"), "annotations")
	for i, change := range []func(*expansionMutation){
		func(x *expansionMutation) { x.Owner.Attempt++ }, func(x *expansionMutation) { x.Owner.ID = newClusterUUID() },
		func(x *expansionMutation) { x.From.Epoch++ }, func(x *expansionMutation) { x.From.System++ },
		func(x *expansionMutation) { x.From.Installation = newClusterUUID() }, func(x *expansionMutation) { x.From.Projection = newClusterUUID() },
		func(x *expansionMutation) { x.WAL.Flush-- }, func(x *expansionMutation) { x.WAL.Storage = newClusterUUID() },
		func(x *expansionMutation) { x.WAL.Primary = "borealis-postgres-3" }, func(x *expansionMutation) { x.WAL = expansionWAL{} },
	} {
		n := m
		change(&n)
		ann[expansionReceiptKey] = expansionWire(n)
		if w.verifyWAL(context.Background(), nil, o, false) {
			t.Fatal("replaced stamp accepted", i)
		}
	}
	ann[expansionReceiptKey] = expansionWire(m)
	o.gate.replicas[0].acknowledged = "after-the-fact"
	if w.verifyWAL(context.Background(), nil, o, false) {
		t.Fatal("substituted acknowledgement accepted")
	}
}

// A legitimate status update can consume the reserved version before
// dispatch. The exact owner must not need to expire its own healthy lease
// to disambiguate this case. Losing the fence reply is safe by readback.
func TestExpansionWALOwnerReconcilesDrift(t *testing.T) {
	for _, policy := range []bool{false, true} {
		s := newExpansionTrial()
		s.g.quorum = s.origin.transition(s.g.owner.ID, true)
		s.g.sql, s.g.drained = s.g.quorum, true
		clusterSSHStorageMap(clusterSSHStorageMap(s.cr, "metadata"), "annotations")[expansionClosureKey] = expansionWire(s.g.quorum)
		target := s.cr
		if policy {
			target = s.db
		}
		meta := clusterSSHStorageMap(target, "metadata")
		meta["generation"] = json.Number("1")
		g, r := s.observe()
		r.checkpoint = !policy
		r.wal = expansionWAL{Primary: "borealis-postgres-1", Storage: newClusterUUID(), History: "00000001", Timeline: 1, Flush: 0xF0}
		m, ok := g.plan(s.p, s.origin, r, s.cr, s.db, s.now)
		if !ok || m.Before == "" || policy != (m.Action == "protect replicas") {
			t.Fatal("plan", m.Action)
		}
		g.pending = &m
		delayed := g.firstSubmission(s.p, s.origin, r, s.cr, s.db, s.now)
		if delayed == nil || g.invalidate(s.p, s.origin, target, s.now) != nil {
			t.Fatal("current reservation must remain exclusive")
		}
		meta["resourceVersion"] = "drift"
		if g.firstSubmission(s.p, s.origin, r, s.cr, s.db, s.now) != nil || m.outcome(target) != "unresolved" {
			t.Fatal("drift misclassified")
		}
		other, proof := g, s.p
		other.owner.Holder = "other"
		proof.operation = other.owner
		if other.invalidate(proof, s.origin, target, s.now) != nil || g.invalidate(s.p, s.origin, target, g.until) != nil {
			t.Fatal("wrong or expired issuer")
		}
		original := meta["generation"]
		meta["generation"] = json.Number("2")
		if g.invalidate(s.p, s.origin, target, s.now) != nil {
			t.Fatal("owned state changed")
		}
		meta["generation"] = original
		fence := g.invalidate(s.p, s.origin, target, s.now)
		if fence == nil {
			t.Fatal("current owner stranded after unrelated status change")
		}
		meta["resourceVersion"] = "more-drift"
		if s.deliver(t, target, fence) || m.outcome(target) != "unresolved" {
			t.Fatal("stale fence applied")
		}
		if !s.deliver(t, target, g.invalidate(s.p, s.origin, target, s.now)) || s.deliver(t, target, delayed) || m.outcome(target) != "invalidated" || g.invalidate(s.p, s.origin, target, s.now) != nil {
			t.Fatal("incomplete fence or duplicate request")
		}
		if expansionAnnotation(s.cr, expansionClosureKey) != expansionWire(s.g.sql) || !sourceJSONEqual(nestedMap(s.db, "spec")["instances"], 1) {
			t.Fatal("fence changed policy or closure")
		}
	}
}
