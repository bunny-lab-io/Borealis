package main

import (
	"testing"
	"time"
)

const (
	trialInstallation = "11111111-1111-4111-8111-111111111111"
	trialOperation    = "22222222-2222-4222-8222-222222222222"
	trialDB           = "33333333-3333-4333-8333-333333333333"
	trialCR           = "44444444-4444-4444-8444-444444444444"
)

func trialOrigin(p expansionProof) expansionFence {
	return expansionFence{Installation: trialInstallation, Projection: trialCR, Database: p.uid, System: p.system, Epoch: 6, Operation: "55555555-5555-4555-8555-555555555555"}
}

func TestExpansionInterlockRestarts(t *testing.T) {
	now := time.Unix(100, 0)
	owner := operationOwner{trialOperation, "controller", 1, 9}
	p := expansionProof{owner, trialDB, "15", 1<<63 + 3, 11, 1<<60 + 1, "ack-19"}
	old := trialOrigin(p)
	closed, open := old.transition(p.operation.ID, true), old.transition(p.operation.ID, false)
	g := expansionGate{actor: controller, quorum: old, sql: old, owner: owner, until: now.Add(time.Minute), votes: true, lease: true, sqlCommits: true, settled: true}
	permits := func(g expansionGate, f expansionFence) bool {
		return g.permits(p, old, expansionGrant{owner: g.owner, fence: f, until: g.until, lineup: g.lineup()}, now)
	}
	check := func(g expansionGate, want string) {
		t.Helper()
		if step := g.next(p, old, now); step != want {
			t.Fatalf("got %s want %s", step, want)
		}
		if permits(g, closed) || (permits(g, old) && want != "close quorum") || (permits(g, open) && want != "complete") {
			t.Fatal("admitted while closed")
		}
	}
	check(g, "close quorum")
	g.quorum = closed
	check(g, "drain and record SQL")
	g.sql = closed
	g.drained = true
	check(g, "observe")
	// CNPG has accepted the change, SQL lease renewal can no longer commit.
	g.sqlCommits = false
	g.lease = false
	check(g, "observe")
	// A stale SQL failover cannot reopen quorum or grant admission.
	g.sql = old
	check(g, "observe")
	g.sql = closed
	g.sqlCommits = true
	check(g, "observe")
	g.owner.Holder = "new"
	g.owner.Generation++
	g.lease = true
	g.until = now
	check(g, "observe")
	g.until = now.Add(time.Minute)
	check(g, "observe") // successful lease renewal cannot adopt the previous owner’s plan
	p.operation = g.owner
	g.protected = true
	g.primary = expansionPrimary{"A", "a", "history-11", p.system, p.timeline}
	for i := range g.replicas {
		g.replicas[i] = expansionReplica{string(rune(65 + i)), string(rune(97 + i)), p.system, p.timeline, p.flush, p.marker, "history-11", true, false}
	}
	check(g, "observe")
	g.canary = g.lineup()
	check(g, "prepare SQL for reopen")
	g.sql = open // SQL commit acknowledgement lost, restart here
	check(g, "open quorum")
	for _, edit := range []func(*expansionGate){
		func(x *expansionGate) { x.sql.Epoch++ }, func(x *expansionGate) { x.quorum.Operation = "other" },
		func(x *expansionGate) { x.sql.Projection = "new" }, func(x *expansionGate) { x.sql.Closed = true },
		func(x *expansionGate) { x.replicas[2] = x.replicas[1] }, func(x *expansionGate) { x.replicas[2].replay-- }, func(x *expansionGate) { x.replicas[1].acknowledged = "missing" },
		func(x *expansionGate) { x.replicas[1].system++ }, func(x *expansionGate) { x.replicas[0].timeline++ },
		func(x *expansionGate) { x.replicas[1].fencedOldPrimary = false },
	} {
		bad := g
		edit(&bad)
		check(bad, "hold")
	}
	g.replicas[1].timeline++
	g.replicas[1].provenHistory = true
	check(g, "hold")
	g.replicas[1].timeline--
	g.replicas[1].provenHistory = false
	check(g, "open quorum")
	g.quorum = open // CAS reply lost
	check(g, "complete")
	if permits(g, open) {
		t.Fatal("open gate issued authority")
	}
	g.current = &expansionGrant{owner: g.owner, fence: open, until: g.until, lineup: g.lineup()}
	if !permits(g, open) || permits(g, old) {
		t.Fatal("grant mismatch")
	}
	g.votes = false
	check(g, "observe")
}
