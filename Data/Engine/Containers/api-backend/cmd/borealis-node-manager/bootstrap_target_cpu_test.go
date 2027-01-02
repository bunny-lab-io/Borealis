package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"strings"
	"testing"
)

func TestBootstrapTargetCPUBeforeMutation(t *testing.T) {
	for _, mode := range []string{"fresh", "missing fresh proof", "legacy recovery", "CPU drift", "plan drift", "reader failure", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			expected := bootstrapHostFilesFixture()
			plan, _ := clusterbootstrap.PreparationTargetCPUPlanDigest(expected.K3sVersion)
			expected.TargetCPU = &clusterbootstrap.PreparationTargetCPU{Version: 1, PlanSHA256: plan, OnlineCPUs: "0-15", AllocatableMilli: 16000, MemoryKiB: 33554432, ObservationSHA256: strings.Repeat("d", 64)}
			action := "stage_source"
			if mode == "missing fresh proof" || mode == "legacy recovery" {
				expected.TargetCPU = nil
			}
			if mode == "legacy recovery" {
				action = "reconcile_source"
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "cancelled" {
				cancel()
			}
			reads := 0
			err := verifyBootstrapTargetCPU(ctx, expected, action, func(ctx context.Context, version string, check func(context.Context) error) (clusterbootstrap.PreparationTargetCPU, error) {
				reads++
				if version != expected.K3sVersion || check(ctx) != nil {
					t.Fatal("native read changed contract")
				}
				out := *expected.TargetCPU
				switch mode {
				case "CPU drift":
					out.ObservationSHA256 = strings.Repeat("e", 64)
				case "plan drift":
					out.PlanSHA256 = strings.Repeat("e", 64)
				case "reader failure":
					return clusterbootstrap.PreparationTargetCPU{}, clusterbootstrap.ErrPreparationConfig
				}
				return out, nil
			})
			if (err == nil) != (mode == "fresh" || mode == "legacy recovery") {
				t.Fatal("unsafe first effect admitted", err)
			}
			if (mode == "missing fresh proof" || mode == "legacy recovery" || mode == "cancelled") && reads != 0 {
				t.Fatal("invalid/legacy binding entered native read")
			}
		})
	}
}

func TestBootstrapTargetCPUApprovedContinuation(t *testing.T) {
	expected := bootstrapHostFilesFixture()
	plan, err := clusterbootstrap.PreparationTargetCPUPlanDigest(expected.K3sVersion)
	if err != nil {
		t.Fatal(err)
	}
	expected.TargetCPU = &clusterbootstrap.PreparationTargetCPU{Version: 1, PlanSHA256: plan, OnlineCPUs: "0-15", AllocatableMilli: 16000, MemoryKiB: 33554432, ObservationSHA256: strings.Repeat("d", 64)}
	reads := 0
	read := func(context.Context, string, func(context.Context) error) (clusterbootstrap.PreparationTargetCPU, error) {
		reads++
		if reads > 1 {
			return clusterbootstrap.PreparationTargetCPU{}, clusterbootstrap.ErrPreparationConfig
		}
		return *expected.TargetCPU, nil
	}
	for _, action := range []string{"stage_source", "reconcile_source", "prepare_prejoin_host", "inspect_preparation_progress", "continue_prejoin_artifacts", "reconcile_prejoin_k3s_configuration", "start_prejoin_k3s", "inspect_preparation_progress"} {
		if err := verifyBootstrapTargetCPU(context.Background(), expected, action, read); err != nil {
			t.Fatalf("%s repeated initial qualification or rejected approved plan: %v", action, err)
		}
	}
	if reads != 1 {
		t.Fatalf("observed CPU %d times", reads)
	}
	expected.TargetCPU.PlanSHA256 = strings.Repeat("e", 64)
	if err := verifyBootstrapTargetCPU(context.Background(), expected, "inspect_preparation_progress", read); err == nil || reads != 1 {
		t.Fatal("accepted altered plan or rediscovered hardware")
	}
}
