package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"net/http"
	"reflect"
	"testing"
	"time"
)

func TestClusterSSHPreparedAdmissionProof(t *testing.T) {
	for _, mode := range []string{"pair", "replacement", "consumer copy", "foreign etcd cluster", "listener-only producer", "native read failure", "Node drift", "member drift", "authority drift", "Job replay", "Pod replay", "shorter parent"} {
		t.Run(mode, func(t *testing.T) {
			a, authority, targets := sshMembershipAuthorityFixture(t, mode == "replacement")
			authority.payload, authority.baseline, authority.queue.ClusterID = `{"settled":"admission"}`, a.Baseline, a.Source.ClusterID
			op := clusterControllerOperation{ID: a.Lease.OperationID, Kind: "ssh_onboarding", State: "running", CurrentStep: clusterSSHPreparationOperationStep, Attempt: a.Lease.OperationAttempt}
			n := newPreparedMembershipNativeForProof(t, a, authority, targets, mode, clusterbootstrap.MembershipQuorumProofVersion)
			read := func(ctx context.Context) (clusterSSHPreparedAuthority, int64, error) {
				current := authority
				if mode == "authority drift" && n.phase.Load() != 0 {
					current.payload += "changed"
				}
				if n.phase.Load() == 0 {
					return current, 100, ctx.Err()
				}
				return current, 290, ctx.Err()
			}
			parent := context.Background()
			if mode == "shorter parent" {
				var cancel context.CancelFunc
				parent, cancel = context.WithTimeout(parent, 5*time.Second)
				defer cancel()
			}
			started := time.Now()
			consumed := false
			final, err := withClusterSSHPreparedMembershipScopeForProof(parent, op, a.Lease.ControllerHolder, n.runner, read, clusterbootstrap.MembershipQuorumProofVersion,
				func(ctx context.Context, got clusterSSHPreparedCohortMembershipObservation, checks clusterSSHPreparedMembershipChecks) error {
					consumed = true
					deadline, ok := ctx.Deadline()
					if end, bounded := parent.Deadline(); bounded {
						if !ok || !deadline.Equal(end) {
							t.Fatal("admission proof extended or replaced shorter caller deadline")
						}
					} else if !ok || deadline.Before(started.Add(300*time.Second)) || time.Until(deadline) > 300*time.Second {
						t.Fatal("admission proof lost its 300-second aggregate limit")
					}
					if got.Prepared.ObservedAt != 100 || len(got.Views) != 3 || n.posts.Load() != 6 || checks.Authority(ctx) != nil {
						t.Fatal("missing original custody")
					}
					for _, view := range got.Views {
						if view.Observation.Quorum == nil || view.Observation.Quorum.ClusterID != 100 || view.Observation.Quorum.MemberID != view.Observation.Membership.LocalID {
							t.Fatal("missing exact responder")
						}
					}
					if mode == "consumer copy" {
						got.Views[0].Observation.Quorum.ClusterID++
					}
					n.phase.Store(1)
					return nil
				})
			if mode == "pair" || mode == "replacement" || mode == "consumer copy" || mode == "shorter parent" {
				if err != nil || !consumed || n.posts.Load() != 12 || final.ObservedAt != 290 {
					t.Fatal("complete bounded proof", err)
				}
			} else if err == nil || !reflect.DeepEqual(final, clusterSSHPreparedObservation{}) {
				t.Fatal("incomplete admission proof accepted")
			}
			if (mode == "foreign etcd cluster" || mode == "listener-only producer") && consumed {
				t.Fatal("weak proof reached consumer")
			}
			if n.active.Load() != 0 {
				t.Fatal("HTTP cleanup escaped")
			}
		})
	}
}

func TestClusterSSHPreparedAdmissionMembershipRoundDeadline(t *testing.T) {
	// Each collection uses this reader before any native I/O, including the
	// mandatory complete collection after the consumer returns.
	a, _, _ := sshMembershipAuthorityFixture(t, false)
	op := clusterControllerOperation{ID: a.Lease.OperationID, Kind: "ssh_onboarding", State: "running", CurrentStep: clusterSSHPreparationOperationStep, Attempt: a.Lease.OperationAttempt}
	runner := &kubernetesClusterStepRunner{controllerHolder: a.Lease.ControllerHolder, kube: &kubernetesAPIClient{httpClient: &http.Client{}}}
	for _, parentLimit := range []time.Duration{300 * time.Second, 5 * time.Second} {
		t.Run(parentLimit.String(), func(t *testing.T) {
			parent, stop := context.WithTimeout(context.Background(), parentLimit)
			defer stop()
			entered := false
			started := time.Now()
			read := func(ctx context.Context) (clusterSSHPreparedAuthority, int64, error) {
				entered = true
				end, ok := ctx.Deadline()
				p, _ := parent.Deadline()
				if !ok || end.After(p) || time.Until(end) > 60*time.Second ||
					parentLimit < 60*time.Second && !end.Equal(p) || parentLimit > 60*time.Second && end.Before(started.Add(60*time.Second)) {
					t.Fatal("membership round lost its own limit or caller deadline")
				}
				return clusterSSHPreparedAuthority{}, 0, errClusterConflict
			}
			result, err := readClusterSSHPreparedCohortMembershipWithJobs(parent, op, a.Lease.ControllerHolder, runner, read, [3]map[string]bool{{}, {}, {}}, clusterbootstrap.MembershipQuorumProofVersion)
			if !entered || err != errClusterConflict || len(result.Views) != 0 {
				t.Fatal("unexpected evidence after rejected authority")
			}
		})
	}
}
