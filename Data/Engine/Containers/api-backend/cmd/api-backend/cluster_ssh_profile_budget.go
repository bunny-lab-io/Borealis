package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"slices"
	"strconv"
)

// Fresh values prevent callers from mutating the qualified contract. Production
// renderer parity tests own evidence for these declared requests/caps.
func clusterSSHSmallBusinessApplications() []clusterSSHApplicationResource {
	return []clusterSSHApplicationResource{
		{"api-backend", 75, 2000, 192 << 20, 1024 << 20},
		{"borealis-cluster-controller", 50, 1500, 64 << 20, 256 << 20},
		{"borealis-operator", 25, 250, 48 << 20, 160 << 20},
		{"job-scheduler", 50, 1500, 128 << 20, 512 << 20},
		{"remote-desktop-guacd", 25, 1000, 64 << 20, 512 << 20},
		{"traefik-edge", 25, 1500, 96 << 20, 512 << 20},
		{"webui-frontend", 50, 1000, 128 << 20, 512 << 20},
		{"wireguard-tunnel", 25, 1000, 48 << 20, 256 << 20},
	}
}

func clusterSSHSmallBusinessPostgres() clusterSSHApplicationResource {
	// Existing CNPG source projection names the container, not the standalone StatefulSet.
	return clusterSSHApplicationResource{"postgres", 100, 2000, 256 << 20, 6144 << 20}
}

// Requests and the two fixed controller envelopes come from the production
// manifests. Profile-managed limits must also match the effective private
// settings; this projection never substitutes for observed source resources.
func clusterSSHProfileApplications(configuration *clusterbootstrap.PreparationConfiguration) ([]clusterSSHApplicationResource, clusterSSHApplicationResource, error) {
	limits, err := configuration.ProfileApplicationLimits()
	if err != nil {
		return nil, clusterSSHApplicationResource{}, clusterbootstrap.ErrPreparationConfig
	}
	return clusterSSHProfileApplicationsFromLimits(limits)
}

// Waiting and claimed paths project the same validated inherited limits onto
// the existing renderer-backed requests and fixed controller envelopes.
func clusterSSHProfileApplicationsFromLimits(limits []clusterbootstrap.PreparationApplicationLimit) ([]clusterSSHApplicationResource, clusterSSHApplicationResource, error) {
	if len(limits) != 7 {
		return nil, clusterSSHApplicationResource{}, clusterbootstrap.ErrPreparationConfig
	}
	applications := clusterSSHSmallBusinessApplications()
	postgres := clusterSSHSmallBusinessPostgres()
	for _, limit := range limits {
		if limit.Name == "postgres" {
			postgres.CPULimitMilli, postgres.MemoryLimitBytes = limit.CPULimitMilli, limit.MemoryLimitBytes
			continue
		}
		for i := range applications {
			if applications[i].Name == limit.Name {
				applications[i].CPULimitMilli, applications[i].MemoryLimitBytes = limit.CPULimitMilli, limit.MemoryLimitBytes
			}
		}
	}
	return applications, postgres, nil
}

// Add profile compatibility to every source read inside the existing native
// sizing scope. Keep all observed demand, receipts, source/release identity,
// controller authority and before/after rechecks; replace no mandatory check.
func withClusterSSHTargetProfileSizing(ctx context.Context, readers clusterSSHNetworkTargetReaders,
	source clusterSSHPreparationSnapshotRead, consume func(context.Context, []clusterSSHTargetHostEvidence) error) error {
	return withClusterSSHTargetApplicationSizing(ctx, readers, func(ctx context.Context) (clusterSSHPreparationSnapshot, error) {
		if source == nil {
			return clusterSSHPreparationSnapshot{}, clusterbootstrap.ErrPreparationConfig
		}
		value, err := source(ctx)
		if err != nil {
			reportClusterSSHPrejoinCheck(ctx, "profile source read")
			return clusterSSHPreparationSnapshot{}, clusterbootstrap.ErrPreparationConfig
		}
		configuration, err := clusterbootstrap.NewPreparationConfiguration(value.Expected, value.Settings)
		if err != nil {
			reportClusterSSHPrejoinCheck(ctx, "profile configuration")
			return clusterSSHPreparationSnapshot{}, clusterbootstrap.ErrPreparationConfig
		}
		applications, postgres, err := clusterSSHProfileApplications(configuration)
		if err != nil || !slices.Equal(value.Storage.Requirements.Applications, applications) || value.Storage.Requirements.PostgresResources != postgres {
			reportClusterSSHPrejoinCheck(ctx, "profile application and database limits")
			return clusterSSHPreparationSnapshot{}, clusterbootstrap.ErrPreparationConfig
		}
		planned, err := configuration.ProfileWorkerLimits()
		observed, valid := value.Storage.Requirements.WorkerPolicy.resources()
		pids, pidsErr := strconv.ParseUint(value.Storage.Requirements.WorkerPolicy.Limits.PIDs, 10, 64)
		if err != nil || !valid || pidsErr != nil || planned.CPULimitMilli != observed.CPULimitMilli || planned.MemoryLimitBytes != observed.MemoryLimitBytes || planned.PIDs != pids {
			reportClusterSSHPrejoinCheck(ctx, "profile worker limits")
			return clusterSSHPreparationSnapshot{}, clusterbootstrap.ErrPreparationConfig
		}
		return value, nil
	}, consume)
}
