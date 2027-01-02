//go:build borealis_c2

package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestInitialPostSealSetupState(t *testing.T) {
	for _, tc := range []struct {
		wire            string
		unlocked, known bool
	}{
		{`{"phase":"aegis_setup_required","configured":false,"locked":false}`, false, true},
		{`{"phase":"aegis_unlock_required","configured":true,"locked":true}`, false, true},
		{`{"phase":"admin_setup_required","configured":true,"locked":false}`, true, true},
		{`{"phase":"login_required","configured":true,"locked":false}`, true, true},
		{`{"phase":"login_required","configured":true,"locked":true}`, false, false},
		{`{"phase":"login_required","configured":true}`, false, false},
		{`{"phase":"login_required","configured":true,"locked":false,"locked":false}`, false, false},
		{`{"phase":"aegis_unlock_required","configured":true,"locked":false}`, false, false},
		{`{"phase":"unknown","configured":true,"locked":false}`, false, false},
		{strings.Repeat("x", 1025), false, false},
	} {
		if unlocked, known := observedSetupState([]byte(tc.wire)); unlocked != tc.unlocked || known != tc.known {
			t.Fatalf("setup result %t/%t for %q", unlocked, known, tc.wire)
		}
	}
}

func TestInitialPostSealWitnessIdentity(t *testing.T) {
	now := time.Now()
	var a initialAuthority
	a.Member.Name = "node-one"
	a.Seed = testSeed()
	a.WireGuard = initialWireGuardFixture()
	target := protectedLaunchTarget{"api-backend-one", newClusterUUID(), a.Member.Name}
	const address = "10.42.0.11"
	pod := map[string]any{"metadata": map[string]any{"name": target.PodName, "uid": target.PodUID}, "status": map[string]any{"podIP": address}}
	q := protectedObservationRequest{Role: "api-backend", KeyReported: true, Revision: a.Seed.SourceSHA, Installation: a.Seed.ClusterID, Target: target, Expires: now.Add(time.Second).UnixMilli()}
	api := coldAPIStatus{node: a.Member.Name}
	api.record(q, address)
	if !api.lockedSetup(pod, a, now) || api.matches(pod, a, q.Revision, now) || api.lockedSetup(pod, a, now.Add(time.Second)) {
		t.Fatal("locked report escaped target or validity")
	}
	q.Expires++
	q.Wire = a.WireGuard
	api.record(q, address)
	x := api.current(a, q.Revision, now)
	if x == nil || api.lockedSetup(pod, a, now) || !api.matches(pod, a, q.Revision, now) || api.current(a, q.Revision, now.Add(2*time.Second)) != nil {
		t.Fatal("stale or unbound unlock")
	}
	w := setupWitness(x.q.Target, x.address, x.q.Wire)
	other := target
	other.PodUID = newClusterUUID()
	if w == "" || w == setupWitness(other, address, x.q.Wire) || w == setupWitness(target, "10.42.0.12", x.q.Wire) || setupWitness(target, address, initialWireGuardBinding{}) != "" {
		t.Fatal("identity substitution")
	}
	pod["metadata"].(map[string]any)["uid"] = other.PodUID
	if api.matches(pod, a, q.Revision, now) {
		t.Fatal("replaced pod")
	}
	q.Expires++
	q.Wire = initialWireGuardBinding{}
	api.record(q, address)
	if api.current(a, q.Revision, now) != nil || api.lockedSetup(pod, a, now) {
		t.Fatal("replacement inherited locked or active status")
	}
}

// Two real authenticated controller test processes, with the first DNS
// lookup held unavailable until the Pod can be selected. The old process
// still has one ordinary singleton response before restricted recovery.
func TestInitialProcessAwaitsController(t *testing.T) {
	_, p := testLaunchObservation(t)
	t.Setenv("BOREALIS_OPERATOR_SECRET", strings.Repeat("isolated", 8))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, closeChild := startObservationChild(t, ctx, p, "normal")
	defer closeChild()
	successor, closeSuccessor := startObservationChild(t, ctx, p, "resume")
	defer closeSuccessor()
	actual := c.peers
	n := 0
	c.peers = func(ctx context.Context) ([]string, error) {
		n++
		if n == 1 {
			return nil, errBootstrapPassive
		}
		if n == 2 {
			return actual(ctx)
		}
		return successor.peers(ctx)
	}
	got, err := c.startupLaunch(ctx, p.Role)
	if err != nil || n != 3 || !got.Resume || got.PodUID != p.PodUID || got.Holder != p.Holder {
		t.Fatal("startup did not recover", err, n)
	}
	blocked, stop := context.WithCancel(ctx)
	c.peers = func(context.Context) ([]string, error) { stop(); return nil, errBootstrapPassive }
	if _, err = c.startupLaunch(blocked, p.Role); !errors.Is(err, context.Canceled) {
		t.Fatal("startup ignored cancellation", err)
	}
}

// A role can start as its create exchange completes. Its UID is published
// during the next exchange. Waiting across that boundary must not extend
// any challenge or authorize a role without a verified response.
func TestInitialProcessWaitsForPlacementReadback(t *testing.T) {
	t.Setenv("BOREALIS_OPERATOR_SECRET", strings.Repeat("isolated", 8))
	c, err := newClusterSSHSourceBrokerClientFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var after bool
		c.peers = func(ctx context.Context) ([]string, error) {
			until, ok := ctx.Deadline()
			if !ok || time.Until(until) > clusterControllerLeaseRenewInterval/2 {
				t.Fatal("stale challenge budget")
			}
			after = after || time.Since(start) > clusterControllerLeaseRenewalGrace
			return nil, errBootstrapPassive
		}
		got, err := c.startupLaunch(t.Context(), "job-scheduler")
		if !after || !errors.Is(err, context.DeadlineExceeded) || got.PodUID != "" || time.Since(start) > 2*clusterControllerLeaseRenewalGrace {
			t.Fatal("unconfirmed placement must stay passive through two bounded exchanges", time.Since(start), err)
		}
	})
}
