package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestPairRestartConfiguration(t *testing.T) {
	w := sshPreparationConfigurationFixture(t, false)
	version := clusterbootstrap.K3sPins().Version
	secret, _ := json.Marshal(sshPreparationConfigurationSecret())
	sec, err := clusterbootstrap.ParsePreparationRuntimeSecret(secret, w.Baseline)
	if err != nil {
		t.Fatal(err)
	}
	v := clusterSSHPreparationSnapshot{Observation: sec.ObservationSHA256(), Settings: sec.Settings(), Sources: []clusterbootstrap.SourceNetwork{sshSourceNetworkFixture(w.Proof.Source.Members[0], version)}}
	a := clusterSSHPreparationAuthority{Cohort: w.Proof.Cohort, Source: w.Proof.Source, Baseline: w.Baseline, K3sVersion: version}
	p := &clusterSSHPairInstallation{Inspection: w.Authorization.InspectionSHA256}
	p.RestartDigest, err = pairRestartDigest(w.Baseline, w.Proof, p.Inspection, version, v)
	if err != nil {
		t.Fatal(err)
	}
	p.Configuration, err = clusterSSHPreparationConfigurationReceiptFromSettings(w.Baseline, w.Proof, p.Inspection, version, v.Settings, v.Observation, v.Sources)
	if err != nil || !pairConfigurationMatches(a, v, p) {
		t.Fatal("original", err)
	}
	k := &v.Sources[0].Kubelet
	k.PID++
	k.StartTicks++
	k.ListenerInode++
	if pairConfigurationMatches(a, v, p) {
		t.Fatal("stale generation")
	}
	a.payload = `{"ssh_preparation_readiness":{"version":5},"ssh_pair_reconciliation":1,"ssh_pair_auto":{"attempt":2,"controller":"new","after":1}}`
	if !pairConfigurationMatches(a, v, p) {
		t.Fatal("legitimate restart")
	}
	old := p.RestartDigest
	p.RestartDigest = ""
	if pairConfigurationMatches(a, v, p) {
		t.Fatal("legacy intent upgraded")
	}
	p.RestartDigest = old
	k.ExecutableInode++
	if pairConfigurationMatches(a, v, p) {
		t.Fatal("changed executable")
	}
	k.ExecutableInode--
	p.PostgresImage = "changed"
	if pairConfigurationMatches(a, v, p) {
		t.Fatal("changed image")
	}
	p.PostgresImage = ""
	v.Observation = strings.Repeat("e", 64)
	if pairConfigurationMatches(a, v, p) {
		t.Fatal("changed secret")
	}
}

func TestPairAutomaticPostgres(t *testing.T) {
	for _, success := range []int{1, 2, 5, 0} {
		t.Run(fmt.Sprintf("success-at-%d", success), func(t *testing.T) { exercisePairRecoveries(t, success) })
	}
}
func exercisePairRecoveries(t *testing.T, success int) {
	f, c, _, _ := approvedPairFixture(t, true)
	s := f.c.store
	var node string
	if err := s.db.QueryRowContext(f.ctx, "select node_name from engine.cluster_nodes where membership_state='Active'").Scan(&node); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BOREALIS_ENGINE_NODE_NAME", node)
	w, err := s.claimFencedSSHPreparation(f.ctx, f.op, f.c.holder, newClusterUUID())
	if err != nil {
		t.Fatal(err)
	}
	if err = s.openSSHPreparationAllocation(f.ctx, w.Claims); err != nil {
		t.Fatal(err)
	}
	initial := w.Claims[0].Lease.Generation
	for n := 1; n <= 6; n++ {
		f.exec(t, "update engine.cluster_onboarding_targets set lease_expires_at=1 where operation_id=$1", f.op.ID)
		f.c.holder = newClusterUUID()
		f.exec(t, "update engine.cluster_application_leases set holder=$1 where name=$2", f.c.holder, clusterControllerLeaseName)
		op, ok, e := f.c.claimOperation(f.ctx)
		if e != nil || !ok {
			t.Fatal("poll", n, e)
		}
		if e = f.c.settleInterruptedSSHInventory(f.ctx, op); e != nil {
			t.Fatal("requeue", n, e)
		}
		var payload, reason string
		if e = s.db.QueryRowContext(f.ctx, "select payload_json,coalesce(error_text,'') from engine.cluster_operations where id=$1", op.ID).Scan(&payload, &reason); e != nil {
			t.Fatal(e)
		}
		if n == 6 {
			if !strings.Contains(reason, "5 attempts") || pairRecoveryOffset(payload) != 5 {
				t.Fatal("no escalation", reason)
			}
			if e = f.c.settleInterruptedSSHInventory(f.ctx, op); e != nil {
				t.Fatal(e)
			}
			break
		}
		if reason != "" || pairRecoveryOffset(payload) != int64(n) {
			t.Fatal("counter", n, reason)
		}
		if _, err = s.claimFencedSSHPreparation(f.ctx, op, f.c.holder, newClusterUUID()); err == nil {
			t.Fatal("backoff bypass")
		}
		// Advance only the fixture's retry clock. The original grant never changes.
		f.exec(t, `update engine.cluster_operations set payload_json=jsonb_set(payload_json::jsonb,'{ssh_pair_auto,after}',to_jsonb(floor(extract(epoch from clock_timestamp()))::bigint-1))::text where id=$1`, op.ID)
		if err = s.openSSHPreparationAllocation(f.ctx, w.Claims); err == nil {
			t.Fatal("old owner")
		}
		pending, e := s.pendingClusterSSHPreparation(f.ctx, node)
		if e != nil || pending.Operation.ID != op.ID {
			t.Fatal("pending", n, e)
		}
		type result struct {
			w   clusterSSHPreparationWork
			err error
		}
		done := make(chan result, 2)
		for range 2 {
			go func() {
				v, e := s.claimFencedSSHPreparation(f.ctx, op, pending.Controller, newClusterUUID())
				done <- result{v, e}
			}()
		}
		wins := 0
		for range 2 {
			v := <-done
			if v.err == nil {
				wins++
				w = v.w
			}
		}
		if wins != 1 || w.Claims[0].Lease.Generation != initial+int64(n) {
			t.Fatal("exclusive generation", n, wins)
		}
		if _, e := pairExecutionDeadline(w.Payload, c, time.Hour, time.Unix(c.ConfirmedAt+3600, 0)); e == nil {
			t.Fatal("extended confirmation")
		}
		for _, claim := range w.Claims {
			if _, err := s.loadClusterSSHPreparationAuthority(f.ctx, claim.Lease, w.Baseline, claim.Sealed); err != nil {
				t.Fatal("authority", n, err)
			}
		}
		if n == success {
			assertPairRecoveryCompletion(t, f, w)
			return
		}
		if err = s.openSSHPreparationAllocation(f.ctx, w.Claims); err != nil {
			t.Fatal("allocation", n, err)
		}
	}
}

func TestPairAutomaticPostgresBeforeClaim(t *testing.T) {
	f, _, _, _ := approvedPairFixture(t, true)
	s := f.c.store
	var node string
	if e := s.db.QueryRowContext(f.ctx, "select node_name from engine.cluster_nodes where membership_state='Active'").Scan(&node); e != nil {
		t.Fatal(e)
	}
	t.Setenv("BOREALIS_ENGINE_NODE_NAME", node)
	old := f.c.holder
	f.c.holder = newClusterUUID()
	f.exec(t, "update engine.cluster_application_leases set holder=$1 where name=$2", f.c.holder, clusterControllerLeaseName)
	op, ok, e := f.c.claimOperation(f.ctx)
	if !ok || e != nil {
		t.Fatal("queued poll", e)
	}
	if e = f.c.settleInterruptedSSHInventory(f.ctx, op); e != nil {
		t.Fatal(e)
	}
	if _, e = s.claimFencedSSHPreparation(f.ctx, op, old, newClusterUUID()); e == nil {
		t.Fatal("stale controller")
	}
	w, e := s.claimFencedSSHPreparation(f.ctx, op, f.c.holder, newClusterUUID())
	if e != nil || pairRecoveryOffset(w.Payload) != 0 {
		t.Fatal("initial handoff", e)
	}
	if e = s.openSSHPreparationAllocation(f.ctx, w.Claims); e != nil {
		t.Fatal(e)
	}
}

func TestPairAutomaticPostgresSafety(t *testing.T) {
	for _, scenario := range []string{"expired", "changed key", "canceled", "readiness timeout", "handoff during backoff"} {
		t.Run(scenario, func(t *testing.T) {
			f, _, _, _ := approvedPairFixture(t, true)
			s := f.c.store
			w, e := s.claimFencedSSHPreparation(f.ctx, f.op, f.c.holder, newClusterUUID())
			if e != nil {
				t.Fatal(e)
			}
			if e = s.openSSHPreparationAllocation(f.ctx, w.Claims); e != nil {
				t.Fatal(e)
			}
			f.exec(t, "update engine.cluster_onboarding_targets set lease_expires_at=1 where operation_id=$1", f.op.ID)
			if e = f.c.reconcileSSHPreparationInterruption(f.ctx, f.op); e != nil {
				t.Fatal(e)
			}
			if _, selected, e := f.c.claimOperation(f.ctx); e != nil || selected {
				t.Fatal("poll consumed waiting claim", e)
			}
			switch scenario {
			case "expired":
				f.exec(t, `UPDATE engine.cluster_onboarding_credentials SET expires_at=1 WHERE target_id IN(SELECT id FROM engine.cluster_onboarding_targets WHERE operation_id=$1)`, f.op.ID)
				if e = s.cleanupClusterSSHCredentials(f.ctx); e != nil {
					t.Fatal(e)
				}
			case "changed key":
				f.exec(t, "update engine.cluster_onboarding_targets set host_key_fingerprint='foreign' where id=$1", w.Claims[0].Lease.TargetID)
			case "canceled":
				f.exec(t, "update engine.cluster_operations set error_text=$2 where id=$1", f.op.ID, clusterSSHPairStopReason)
			case "readiness timeout":
				f.exec(t, `update engine.cluster_operations set payload_json=jsonb_set(payload_json::jsonb,'{ssh_pair_auto,after}','1')::text where id=$1`, f.op.ID)
			case "handoff during backoff":
				var node string
				if e = s.db.QueryRowContext(f.ctx, "select node_name from engine.cluster_nodes where membership_state='Active'").Scan(&node); e != nil {
					t.Fatal(e)
				}
				t.Setenv("BOREALIS_ENGINE_NODE_NAME", node)
				f.c.holder = newClusterUUID()
				f.exec(t, "update engine.cluster_application_leases set holder=$1 where name=$2", f.c.holder, clusterControllerLeaseName)
			}
			if e = f.c.reconcileSSHPreparationInterruption(f.ctx, f.op); e != nil {
				t.Fatal(e)
			}
			var reason, payload string
			if e = s.db.QueryRowContext(f.ctx, "select coalesce(error_text,''),payload_json from engine.cluster_operations where id=$1", f.op.ID).Scan(&reason, &payload); e != nil {
				t.Fatal(e)
			}
			a, ok := automaticPair(payload)
			if !ok || a.Attempt != 1 || a.Controller != f.c.holder {
				t.Fatal("lost incident")
			}
			if scenario != "changed key" && scenario != "handoff during backoff" && reason == "" {
				t.Fatal("missing blocker")
			}
			f.exec(t, `update engine.cluster_operations set payload_json=jsonb_set(payload_json::jsonb,'{ssh_pair_auto,after}',to_jsonb(floor(extract(epoch from clock_timestamp()))::bigint-1))::text where id=$1`, f.op.ID)
			_, e = s.claimFencedSSHPreparation(f.ctx, f.op, f.c.holder, newClusterUUID())
			if (scenario == "handoff during backoff") != (e == nil) {
				t.Fatal("unexpected authority", e)
			}
		})
	}
}

func TestPairRecoveryFilesystemAuthority(t *testing.T) {
	f := newSSHNetworkTargetsFixture(t, false, "filesystem")
	for i := range f.claims {
		f.claims[i].Lease.ControllerHolder = "elected"
	}
	read := newClusterSSHNetworkTargetAuthority(f.a.Baseline, f.claims, f.deps)
	if _, e := read(context.Background(), false); e == nil {
		t.Fatal("unbound holder")
	}
	f.a.payload = `{"ssh_preparation_readiness":{"version":5},"ssh_pair_reconciliation":1,"ssh_pair_auto":{"attempt":2,"controller":"elected","after":1}}`
	a, e := read(context.Background(), false)
	if e != nil || a.payload != "" || validateClusterSSHNetworkClaims(a, f.a.Baseline, f.claims) != nil {
		t.Fatal("lost successor in filesystem projection", e)
	}
}
