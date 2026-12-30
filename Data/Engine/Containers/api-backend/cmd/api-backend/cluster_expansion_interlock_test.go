package main

import (
	"testing"
	"time"
)

// Experiment only. Quorum owns closure. The SQL row is a subordinate drain
// receipt and admission interlock, never an alternative writer lease.
type fenceFixture struct {
	epoch          uint64
	operation, uid string
	closed         bool
}

type failoverFixture struct {
	member, storage                 string
	system, timeline, replay        uint64
	acknowledged                    string
	fencedOldPrimary, provenHistory bool
}

func (r failoverFixture) covers(p expansionProof) bool {
	return p.system != 0 && p.timeline != 0 && p.flush != 0 && p.marker != "" &&
		r.system == p.system && r.replay >= p.flush && r.acknowledged == p.marker &&
		r.fencedOldPrimary && (r.timeline == p.timeline || (r.timeline > p.timeline && r.provenHistory))
}

type gateFixture struct {
	quorum, sql                                          fenceFixture
	owner                                                operationOwner
	until                                                time.Time
	votes, lease, sqlCommits, drained, protected, canary bool
	replicas                                             [3]failoverFixture
}

func (g gateFixture) permits(grant fenceFixture) bool {
	return g.votes && g.sqlCommits && !grant.closed && grant.uid != "" && grant.epoch != 0 &&
		g.quorum == grant && g.sql == grant
}

// The single next conditional action after a fresh read. An observation is
// never authority to change either store. Returns no submit action on timeout.
func (g gateFixture) next(p expansionProof, from fenceFixture, now time.Time) string {
	if !g.votes || !g.sqlCommits || !g.lease || !now.Before(g.until) || g.owner.Holder == "" ||
		g.owner.ID != p.operation.ID || g.owner.Generation != p.operation.Generation ||
		g.owner.Attempt != p.operation.Attempt || from.uid == "" || from.closed || from.epoch == 0 || from.epoch+2 < from.epoch ||
		p.uid == "" || p.operation.ID == "" {
		return "observe"
	}
	closed := fenceFixture{from.epoch + 1, p.operation.ID, from.uid, true}
	next := fenceFixture{from.epoch + 2, p.operation.ID, from.uid, false}
	switch {
	case g.quorum == next && g.sql == next:
		return "complete"
	case g.quorum == from && g.sql == from:
		return "close quorum"
	case g.quorum != closed:
		return "hold"
	case g.sql == from:
		return "drain and record SQL"
	case g.sql != closed && g.sql != next:
		return "hold"
	}
	if !g.drained || !g.protected || !g.canary {
		return "observe"
	}
	members, volumes := map[string]bool{}, map[string]bool{}
	for _, replica := range g.replicas {
		if replica.member == "" || replica.storage == "" || members[replica.member] || volumes[replica.storage] {
			return "hold"
		}
		members[replica.member], volumes[replica.storage] = true, true
		if !replica.covers(p) {
			return "hold"
		}
	}
	if g.sql == closed {
		return "prepare SQL for reopen"
	}
	return "open quorum"
}

func TestExpansionInterlockRestarts(t *testing.T) {
	now := time.Unix(100, 0)
	owner := operationOwner{"op", "controller", 1, 9}
	p := expansionProof{owner, "cnpg", "15", 1<<63 + 3, 11, 1<<60 + 1, "ack-19"}
	old := fenceFixture{6, "previous", "projection", false}
	closed := fenceFixture{7, "op", "projection", true}
	open := fenceFixture{8, "op", "projection", false}
	g := gateFixture{quorum: old, sql: old, owner: owner, until: now.Add(time.Minute), votes: true, lease: true, sqlCommits: true}
	check := func(g gateFixture, want string) {
		t.Helper()
		if step := g.next(p, old, now); step != want {
			t.Fatalf("got %s want %s", step, want)
		}
		if g.permits(closed) || (g.permits(old) && want != "close quorum") || (g.permits(open) && want != "complete") {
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
	g.lease = true
	g.until = now
	check(g, "observe")
	g.until = now.Add(time.Minute)
	g.protected = true
	for i := range g.replicas {
		g.replicas[i] = failoverFixture{string(rune(65 + i)), string(rune(97 + i)), p.system, p.timeline, p.flush, p.marker, true, false}
	}
	check(g, "observe")
	g.canary = true
	check(g, "prepare SQL for reopen")
	g.sql = open // SQL commit acknowledgement lost, restart here
	check(g, "open quorum")
	for _, edit := range []func(*gateFixture){
		func(x *gateFixture) { x.sql.epoch++ }, func(x *gateFixture) { x.quorum.operation = "other" },
		func(x *gateFixture) { x.sql.uid = "new" }, func(x *gateFixture) { x.sql.closed = true },
		func(x *gateFixture) { x.replicas[2] = x.replicas[1] }, func(x *gateFixture) { x.replicas[2].replay-- }, func(x *gateFixture) { x.replicas[1].acknowledged = "missing" },
		func(x *gateFixture) { x.replicas[1].system++ }, func(x *gateFixture) { x.replicas[0].timeline++ },
		func(x *gateFixture) { x.replicas[1].fencedOldPrimary = false },
	} {
		bad := g
		edit(&bad)
		check(bad, "hold")
	}
	g.replicas[1].timeline++
	g.replicas[1].provenHistory = true
	check(g, "open quorum")
	g.quorum = open // CAS reply lost
	check(g, "complete")
	if !g.permits(open) || g.permits(old) {
		t.Fatal("grant mismatch")
	}
	g.votes = false
	check(g, "observe")
}
