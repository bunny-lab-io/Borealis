package main

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"testing"

	"borealis/api-backend/internal/clusterremote"
)

// This pinned transport exposes only inspection. It cannot dispatch another
// prerequisite command, even if the production worker takes the wrong branch.
type rebootedSSHJoiningHost struct {
	host       clusterremote.HostFacts
	privileged clusterremote.PrivilegedFacts
}

func (h rebootedSSHJoiningHost) Inspect(context.Context) (clusterremote.HostFacts, error) {
	return h.host, nil
}
func (h rebootedSSHJoiningHost) InspectPrivileged(context.Context, []byte) (clusterremote.PrivilegedFacts, error) {
	return h.privileged, nil
}
func (h rebootedSSHJoiningHost) InspectJoiningPrerequisiteResidue(context.Context, []byte) (bool, error) {
	return true, nil
}
func (h rebootedSSHJoiningHost) Close() error { return nil }

func TestClusterSSHPrerequisitesPostgresDurableDispatch(t *testing.T) {
	const release = "2026.12.1-rc.8"
	sha := strings.Repeat("a", 40)
	for _, mode := range []string{"success", "populated sibling", "sibling lifecycle residue", "changed identity", "changed release", "pre-dispatch credential failure", "interrupted", "stop after reboot", "failure diagnostics", "stop during command", "known failed sibling", "confirmed exit"} {
		t.Run(mode, func(t *testing.T) {
			f := newSSHParentFixture(t)
			source, err := f.c.store.loadClusterSSHSourceCohort(f.ctx, f.op.ID, f.c.holder, 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("BOREALIS_ENGINE_NODE_NAME", source.Members[0].Name)
			f.op.Payload = map[string]any{"baseline_release": release, "baseline_sha": sha, "joining_host_prerequisites": true, "inspection_only": false, "target_count": 2}
			f.exec(t, `UPDATE engine.cluster_operations SET payload_json=$2 WHERE id=$1`, f.op.ID, marshalClusterJSON(f.op.Payload))
			f.exec(t, `UPDATE engine.cluster_state SET baseline_release=$1,baseline_sha=$2`, release, sha)
			f.reports[0].PrerequisiteClean, f.reports[1].PrerequisiteClean = true, mode != "sibling lifecycle residue"
			if mode == "populated sibling" {
				f.reports[1].NoExistingInstallation = false
			}
			f.complete(t, 0)
			f.complete(t, 1)
			if err := f.c.runSSHInspectionParent(f.ctx, f.op, f.observe); err != nil {
				t.Fatal(err)
			}
			if mode == "populated sibling" || mode == "sibling lifecycle residue" {
				f.assertState(t, "failed", clusterSSHInspectionOperationStep, false)
				if pending, err := f.c.store.pendingClusterSSHInspections(f.ctx); err != nil || len(pending) != 0 {
					t.Fatal("target dispatched despite populated sibling", err)
				}
				return
			}
			readOp := func() {
				f.op.Payload = parseClusterJSON(f.assertState(t, "running", clusterSSHInspectionOperationStep, true))
			}
			readOp()
			if f.op.Payload["prerequisite_phase"] != "running" {
				t.Fatal("prerequisite phase not entered")
			}
			s := f.c.store
			claim := func(index int) clusterSSHTargetLease {
				t.Helper()
				lease, err := s.claimClusterSSHTarget(f.ctx, f.op.ID, f.targets[index].Binding.TargetID, newClusterUUID())
				if err != nil || lease.Step != "prerequisites" {
					t.Fatalf("prerequisite claim: %v", err)
				}
				return lease
			}
			t.Setenv("BOREALIS_ENGINE_NODE_NAME", "foreign-node")
			if pending, err := s.pendingClusterSSHInspections(f.ctx); err != nil || len(pending) != 0 {
				t.Fatalf("foreign source claimed %v: %v", pending, err)
			}
			t.Setenv("BOREALIS_ENGINE_NODE_NAME", source.Members[0].Name)
			if pending, err := s.pendingClusterSSHInspections(f.ctx); err != nil || len(pending) != 2 {
				t.Fatalf("clean pair unavailable: %v %v", pending, err)
			}
			first := claim(0)
			before := f.events(t)
			r := f.reports[0]
			if mode == "changed identity" {
				r.BootID = newClusterUUID()
			}
			if mode == "changed release" {
				f.exec(t, `UPDATE engine.cluster_state SET baseline_sha=$1`, strings.Repeat("c", 40))
			}
			if mode == "pre-dispatch credential failure" {
				if err := s.settleSSHPrerequisite(f.ctx, first, false, errSSHPrerequisiteSource); err != nil {
					t.Fatal(err)
				}
				if err := f.c.runSSHInspectionParent(f.ctx, f.op, f.observe); err != nil {
					t.Fatal(err)
				}
				f.assertState(t, "failed", clusterSSHInspectionOperationStep, false)
				return
			}
			err = s.beginSSHPrerequisite(f.ctx, first, f.targets[0].Sealed, r, release, sha)
			if mode == "changed identity" || mode == "changed release" {
				if err == nil || f.events(t) != before {
					t.Fatal("unverified host or release dispatched")
				}
				return
			}
			if err != nil {
				t.Fatal("dispatch", err)
			}
			if err := s.beginSSHPrerequisite(f.ctx, first, f.targets[0].Sealed, r, release, sha); err == nil {
				t.Fatal("duplicate dispatch")
			}
			if err := s.renewClusterSSHTargetEnvelope(f.ctx, first, f.targets[0].Sealed.generation, f.targets[0].Sealed.ciphertext); err != nil {
				t.Fatal("fenced renew", err)
			}
			if err := s.renewClusterSSHTarget(f.ctx, first); err == nil {
				t.Fatal("missing envelope accepted")
			}
			if mode == "interrupted" || mode == "stop after reboot" {
				f.exec(t, `UPDATE engine.cluster_onboarding_targets SET lease_expires_at=0 WHERE id=$1`, first.TargetID)
				if err := f.c.runSSHInspectionParent(f.ctx, f.op, f.observe); err != nil {
					t.Fatal(err)
				}
				if err := s.settleSSHPrerequisite(f.ctx, first, true, nil); !errors.Is(err, errClusterConflict) {
					t.Fatal("late completion gained authority", err)
				}
				if mode == "stop after reboot" {
					if _, err := s.claimClusterSSHTarget(f.ctx, f.op.ID, first.TargetID, newClusterUUID()); err == nil {
						t.Fatal("unrequested unknown-outcome observation was claimable")
					}
					if _, err := s.cancelClusterOperation(f.ctx, "operator", f.op.ID); err != nil {
						t.Fatal("stop after missing receipt", err)
					}
					recheck, err := s.claimClusterSSHTarget(f.ctx, f.op.ID, first.TargetID, newClusterUUID())
					if err != nil || recheck.Step != "prerequisite_unknown" {
						t.Fatal("proof-only read unavailable", err)
					}
					sealed := f.targets[0].Sealed
					if err := s.beginSSHPrerequisite(f.ctx, recheck, sealed, r, release, sha); err == nil {
						t.Fatal("proof-only read allowed redispatch")
					}
					if err := s.confirmSSHPrerequisiteReboot(f.ctx, recheck, sealed, r); err == nil {
						t.Fatal("original boot authorized release")
					}
					rebooted := r
					rebooted.BootID = newClusterUUID()
					wrong := rebooted
					wrong.MachineID = strings.Repeat("e", 32)
					if err := s.confirmSSHPrerequisiteReboot(f.ctx, recheck, sealed, wrong); err == nil {
						t.Fatal("replacement authorized release")
					}
					wrongToken := sealed
					wrongToken.ciphertext += "changed"
					if err := s.confirmSSHPrerequisiteReboot(f.ctx, recheck, wrongToken, rebooted); err == nil {
						t.Fatal("changed credential authorized release")
					}
					host, privileged := sshWorkerFacts()
					host.Hostname, privileged.MachineID, privileged.BootID = r.Hostname, rebooted.MachineID, rebooted.BootID
					network := netip.MustParsePrefix(r.ConnectedPrefix)
					address := netip.PrefixFrom(netip.MustParseAddr(sealed.binding.Address), network.Bits())
					privileged.Addresses = []clusterremote.IPv4Address{{Interface: "eth0", Prefix: address, Up: true, Permanent: true}}
					privileged.Routes = []clusterremote.IPv4Route{{Interface: "eth0", Destination: network, Scope: "link", Protocol: "kernel"}}
					worker := newClusterSSHInspectionWorker(s, f.aegis)
					worker.connect = func(_ context.Context, target clusterremote.Target, key clusterremote.HostKey, _ *clusterremote.Credential) (clusterSSHInspectionClient, error) {
						if target.Address != sealed.binding.Address || target.Port != sealed.binding.Port || key.Fingerprint != sealed.binding.Fingerprint {
							t.Fatal("reboot check lost the approved transport binding")
						}
						return rebootedSSHJoiningHost{host, privileged}, nil
					}
					if err := worker.inspect(f.ctx, recheck); err != nil {
						t.Fatal("new boot of original host did not settle unknown command", err)
					}
					if err := f.c.runSSHInspectionParent(f.ctx, f.op, f.observe); err != nil {
						t.Fatal(err)
					}
					f.assertState(t, "cancelled", clusterSSHInspectionOperationStep, false)
					if err := s.settleSSHPrerequisite(f.ctx, first, true, nil); err == nil {
						t.Fatal("released dispatch accepted late success")
					}
					return
				}
			} else if mode == "failure diagnostics" {
				cause := fmt.Errorf("SECRET SSH STDERR: %w", context.DeadlineExceeded)
				if err := s.settleSSHPrerequisite(f.ctx, first, true, cause); err != nil {
					t.Fatal(err)
				}
				if err := f.c.runSSHInspectionParent(f.ctx, f.op, f.observe); err != nil {
					t.Fatal(err)
				}
				var msg string
				if err := s.db.QueryRowContext(f.ctx, `SELECT message FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='ssh_prerequisite_unknown'`, f.op.ID).Scan(&msg); err != nil || !strings.Contains(msg, "deadline exceeded") || strings.Contains(msg, "SECRET") {
					t.Fatal("durable redaction/class", err, msg)
				}
			} else if mode == "stop during command" {
				result, err := s.cancelClusterOperation(f.ctx, "operator", f.op.ID)
				if err != nil || result["stop_requested"] != true {
					t.Fatal("stop", result, err)
				}
				if _, err := s.claimClusterSSHTarget(f.ctx, f.op.ID, f.targets[1].Binding.TargetID, newClusterUUID()); err == nil {
					t.Fatal("sibling claimed after stop")
				}
				if err := s.settleSSHPrerequisite(f.ctx, first, true, nil); err != nil {
					t.Fatal(err)
				}
				if err := f.c.runSSHInspectionParent(f.ctx, f.op, f.observe); err != nil {
					t.Fatal(err)
				}
				f.assertState(t, "cancelled", clusterSSHInspectionOperationStep, false)
				return
			} else {
				if err := s.settleSSHPrerequisite(f.ctx, first, true, nil); err != nil {
					t.Fatal("first outcome", err)
				}
				second := claim(1)
				if mode == "known failed sibling" {
					if err := s.settleSSHPrerequisite(f.ctx, second, false, errSSHPrerequisiteDispatch); err != nil {
						t.Fatal(err)
					}
					if err := f.c.runSSHInspectionParent(f.ctx, f.op, f.observe); err != nil {
						t.Fatal(err)
					}
					f.assertState(t, "failed", clusterSSHInspectionOperationStep, false)
					return
				}
				if err := s.beginSSHPrerequisite(f.ctx, second, f.targets[1].Sealed, f.reports[1], release, sha); err != nil {
					t.Fatal(err)
				}
				if mode == "confirmed exit" {
					const message = "joining prerequisite script exited with status 100. The command and cleanup finished. Installed packages may remain."
					if err := s.recordSSHPrerequisiteOutcome(f.ctx, second, "prerequisite_started", "prerequisite_exit_failed", "queued", message); err != nil {
						t.Fatal(err)
					}
					if err := f.c.runSSHInspectionParent(f.ctx, f.op, f.observe); err != nil {
						t.Fatal(err)
					}
					f.assertState(t, "failed", clusterSSHInspectionOperationStep, false)
					var retained string
					if err := s.db.QueryRowContext(f.ctx, `SELECT message FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='ssh_prerequisite_exit_failed'`, f.op.ID).Scan(&retained); err != nil || retained != message {
						t.Fatal("lost exit evidence", err)
					}
					return
				}
				if err := s.settleSSHPrerequisite(f.ctx, second, true, nil); err != nil {
					t.Fatal(err)
				}
				if err := f.c.runSSHInspectionParent(f.ctx, f.op, f.observe); err != nil {
					t.Fatal(err)
				}
				readOp()
				if f.op.Payload["prerequisite_phase"] != "completed" {
					t.Fatal("missing completed phase")
				}
				f.reports[0].PrerequisiteClean, f.reports[1].PrerequisiteClean = false, false
				f.complete(t, 0)
				f.complete(t, 1)
				if err := f.c.runSSHInspectionParent(f.ctx, f.op, f.observe); err != nil {
					t.Fatal(err)
				}
				f.assertState(t, "waiting", clusterSSHQualificationStep, true)
				return
			}
			readOp()
			if pending, err := s.pendingClusterSSHInspections(f.ctx); err != nil || len(pending) != 0 {
				t.Fatal("unknown effect can replay", pending, err)
			}
			if progress, err := s.clusterSSHInspectionProgress(f.ctx, f.op.ID); err != nil || progress.Targets[0].Step != "prerequisite_unknown" {
				t.Fatal("missing unknown outcome", err)
			}
		})
	}
}
