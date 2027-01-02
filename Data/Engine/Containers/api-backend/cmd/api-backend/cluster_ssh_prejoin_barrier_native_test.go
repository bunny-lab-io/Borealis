package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"borealis/api-backend/internal/engineidentity"
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestClusterSSHPrejoinNativeBarrierPhases(t *testing.T) {
	_, request, frame := sshJoinSourceFixture(t)
	defer clear(frame)
	expected, source := request.Expected, request.Source
	keys := sshIdentitySourceMaterial(t, t.TempDir())
	for _, tc := range []struct {
		name, cursor    string
		phase           clusterSSHInstallPhase
		success, starts bool
	}{
		{"unavailable archives", "install_identity", prepareBeforeJoin, false, false},
		{"pending packages", "install_identity", prepareBeforeJoin, true, false},
		{"unresolved host no space", "prepare_host", prepareBeforeJoin, false, false},
		{"prepared host", "prepare_host", prepareBeforeJoin, true, false},
		{"prepared images", "stage_images", prepareBeforeJoin, true, false},
		{"partial images", "stage_images_intent", prepareBeforeJoin, true, false},
		{"partial images no space", "stage_images_intent", prepareBeforeJoin, false, false},
		{"installed k3s", "install_k3s", prepareBeforeJoin, true, false},
		{"unknown k3s", "install_k3s", prepareBeforeJoin, false, false},
		{"installed k3s no space", "install_k3s", prepareBeforeJoin, false, false},
		{"configured", "configure_k3s", prepareBeforeJoin, true, false},
		{"joined", "configure_k3s", joinDrainedServer, true, true},
		{"lost join acknowledgement", "start_k3s", joinDrainedServer, true, false},
		{"unknown configured proof", "configure_k3s", joinDrainedServer, false, false},
		{"join before configured", "prepare_host", joinDrainedServer, false, false},
		{"finish before membership", "configure_k3s", finishJoinedServer, false, false},
		{"replacement configure", "install_k3s", prepareBeforeJoin, true, false},
		{"replacement start", "configure_k3s", joinDrainedServer, true, true},
		{"replacement lost reply", "configure_k3s", joinDrainedServer, true, true},
		{"replacement source canceled", "start_k3s", finishJoinedServer, false, false},
		{"replacement resumed", "start_k3s", finishJoinedServer, true, false},
		{"finish after membership", "start_k3s", finishJoinedServer, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var actions []string
			opened, closed, cursors := 0, 0, 0
			lost := false
			check := func(context.Context) error {
				if lost {
					return clusterbootstrap.ErrSessionAuthority
				}
				return nil
			}
			connect := func(context.Context) (clusterSSHPrejoinClient, error) {
				if opened != closed {
					t.Fatal("overlapping target executors")
				}
				opened++
				base := &sshPrejoinDispatchTestClient{
					inspect: func(context.Context) (clusterbootstrap.PreparationProgress, error) {
						cursors++
						return clusterbootstrap.PreparationProgress{Step: tc.cursor}, nil
					},
					close: func() error { closed++; return nil },
					run: func(_ context.Context, name string, _ *clusterbootstrap.PreparationInputs, _ clusterbootstrap.PreparationExpected, _ engineidentity.Binding, _ *engineidentity.Material, _ []byte, _ func(context.Context) error) error {
						actions = append(actions, name)
						if name == "host proof" && tc.name == "unresolved host no space" ||

							name == "k3s proof" && tc.name == "unknown k3s" {
							return clusterbootstrap.ErrMutationUnknown
						}
						return nil
					},
				}
				action := func(name string) func(context.Context, bool, *clusterbootstrap.K3sJoinMaterial, func(context.Context) error) error {
					return func(ctx context.Context, proof bool, join *clusterbootstrap.K3sJoinMaterial, current func(context.Context) error) error {
						if join.Verify(ctx, expected, source, current) != nil {
							return clusterbootstrap.ErrSessionAuthority
						}
						if proof {
							name += " proof"
						}
						actions = append(actions, name)
						if tc.name == "unknown configured proof" || tc.name == "replacement lost reply" && name == "start" {
							return clusterbootstrap.ErrMutationUnknown
						}
						return nil
					}
				}
				return &sshStartupTestClient{
					sshConfigurationTestClient: &sshConfigurationTestClient{base, action("configuration")},
					start:                      action("start"), images: action("images"),
					activate: func(ctx context.Context, proof bool, _ engineidentity.Binding, _ *engineidentity.Material, join *clusterbootstrap.K3sJoinMaterial, current func(context.Context) error) error {
						return action("activation")(ctx, proof, join, current)
					},
				}, nil
			}
			var cancel context.CancelFunc
			acquire := func(ctx context.Context, binding engineidentity.Binding, consume clusterSSHJoinMaterialConsumer) error {
				if tc.name == "replacement source canceled" {
					cancel()
					return context.Canceled
				}
				if binding != source {
					t.Fatal("private source changed")
				}
				join, err := clusterbootstrap.ReceiveK3sJoinMaterial(ctx, expected, source, bytes.NewReader(frame), check)
				if err != nil {
					return err
				}
				defer join.Close()
				return consume(ctx, join, check)
			}
			var receipt clusterbootstrap.PrejoinPreparationReceipt
			ctx := context.WithValue(context.Background(), clusterSSHPairManifestKey{}, map[string]string{})
			replacement := strings.HasPrefix(tc.name, "replacement ")
			if replacement {
				ctx, cancel = context.WithCancel(context.Background())
				defer cancel()
				ctx = context.WithValue(ctx, clusterSSHPrejoinDiagnosticKey{}, &clusterSSHPrejoinDiagnostic{started: time.Now()})
			}
			if !replacement && tc.phase == prepareBeforeJoin {
				ctx = context.WithValue(ctx, clusterSSHRecoveryCapacityKey{}, func(_ context.Context, packagesDone, joined bool) error {
					// RC11 Noble hosts have a statd-owned /var/lib/nfs/sm after
					// installation. The fresh package-directory check rejects it.
					if joined || packagesDone != (tc.cursor != "install_identity" && tc.name != "unresolved host no space") {
						t.Fatal("incorrect filesystem scope", tc.cursor, packagesDone, joined)
					}
					actions = append(actions, "capacity")
					if strings.HasSuffix(tc.name, "no space") {
						return clusterbootstrap.ErrPreparationConfig
					}
					return nil
				})
			}
			artifacts := &clusterbootstrap.PreparationArtifacts{}
			postgres := clusterbootstrap.PostgresImageRepository + "@sha256:" + strings.Repeat("a", 64)
			if tc.name == "unavailable archives" {
				ctx = context.WithValue(ctx, clusterSSHSharedArtifactsKey{}, &clusterSSHSharedArtifacts{source: expected.Source, postgres: postgres, artifacts: artifacts})
			}
			err := dispatchClusterSSHPrejoinPhase(ctx, connect, &clusterbootstrap.PreparationInputs{}, artifacts, postgres, expected, source, keys, nil, check, acquire, true, &receipt, tc.phase)
			if (err == nil) != tc.success || opened != closed || cursors != 1 || slices.Contains(actions, "start") != tc.starts {
				t.Fatal("incorrect phase or repeated join", err, actions)
			}
			if replacement {
				want := map[string]string{
					"replacement configure":       "k3s proof,configuration",
					"replacement start":           "configuration proof,start",
					"replacement lost reply":      "configuration proof,start,start proof",
					"replacement source canceled": "",
					"replacement resumed":         "start proof,images,images proof,activation,activation proof",
				}
				if strings.Join(actions, ",") != want[tc.name] {
					t.Fatal("unexpected replacement actions", actions)
				}
				if tc.name == "replacement source canceled" {
					rejection := clusterSSHPrejoinRejectionFor(ctx)
					if rejection == nil || rejection.Check != "start_k3s proof join material" || rejection.Observation != "caller_canceled" {
						t.Fatalf("lost failure location: %+v", rejection)
					}
				}
			} else if tc.phase == prepareBeforeJoin {
				want := map[string]string{
					"unavailable archives":     "capacity,keys proof,host",
					"pending packages":         "capacity,keys proof,host,artifacts,k3s,configuration",
					"unresolved host no space": "host proof,capacity",
					"prepared host":            "host proof,capacity,artifacts,k3s,configuration",
					"prepared images":          "artifacts proof,capacity,k3s,configuration",
					"partial images":           "capacity,artifacts continuation,artifacts proof,k3s,configuration",
					"partial images no space":  "capacity",
					"installed k3s":            "k3s proof,capacity,configuration",
					"unknown k3s":              "k3s proof",
					"installed k3s no space":   "k3s proof,capacity",
					"configured":               "configuration proof,capacity",
				}
				if strings.Join(actions, ",") != want[tc.name] {
					t.Fatal("unexpected recovery order", actions)
				}
			}
			if tc.name == "joined" && slices.Contains(actions, "start proof") {
				t.Fatal("repeated successful journaled start", actions)
			}
			if tc.name == "lost join acknowledgement" && !slices.Equal(actions, []string{"start proof"}) {
				t.Fatal("lost acknowledgement requires actual membership proof", actions)
			}
			if tc.phase == joinDrainedServer && (slices.Contains(actions, "images") || slices.Contains(actions, "activation")) {
				t.Fatal("join waited for application work", actions)
			}
		})
	}
}
