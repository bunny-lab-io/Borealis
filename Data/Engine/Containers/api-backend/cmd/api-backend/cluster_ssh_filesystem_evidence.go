package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"borealis/api-backend/internal/clusterremote"
	"bytes"
	"context"
	"reflect"
	"slices"
	"time"
)

// Explicit path choices for every original target in cohort order. Neither
// historical /opt figures nor an assumed Longhorn default choose these paths.
type clusterSSHTargetFilesystemSelection struct {
	RecoveryDiskPath     string
	TargetID             string
	Paths                []string
	RequirePersistent    bool
	RequirePackageCopies bool
}

type clusterSSHTargetFilesystemEvidence struct {
	TargetID string
	Storage  clusterremote.FilesystemEvidence
}

// This read-only scope observes physical filesystem availability; it neither
// reserves space nor proves Longhorn scheduling/replica/workload capacity.
func withClusterSSHTargetFilesystemEvidence(parent context.Context, readers clusterSSHNetworkTargetReaders,
	selection []clusterSSHTargetFilesystemSelection,
	consume func(context.Context, []clusterSSHTargetFilesystemEvidence) error) error {
	if readers.within == nil || readers.Authority == nil || readers.Refresh == nil || readers.Filesystem == nil || consume == nil || parent.Err() != nil {
		return clusterbootstrap.ErrPreparationConfig
	}
	selection = slices.Clone(selection)
	for i := range selection {
		selection[i].Paths = slices.Clone(selection[i].Paths)
	}
	return readers.within(parent, func(ctx context.Context) error {
		frozen, err := readers.Authority(ctx)
		if err != nil || validateClusterSSHInspectionCohort(frozen.Cohort, frozen.Source) != nil || len(selection) != len(frozen.Cohort.Targets) {
			return clusterbootstrap.ErrPreparationConfig
		}
		// Pinned pair execution checks the physical filesystem once at this
		// allocation boundary. Independent custody continues through SSH.
		_, pairOwned := ctx.Value(clusterSSHPairOwnerKey{}).(func(context.Context) error)
		pair := pairOwned && len(selection) == 2
		frozen, err = frozen.cloneForEvidence()
		if err != nil {
			return err
		}
		for i, item := range frozen.Cohort.Targets {
			request := clusterremote.FilesystemRequest{RecoveryDiskPath: selection[i].RecoveryDiskPath, OSVersion: item.Report.OSVersion, MachineID: item.Report.MachineID, BootID: item.Report.BootID, Paths: selection[i].Paths, RequirePersistent: selection[i].RequirePersistent, RequirePackageCopies: selection[i].RequirePackageCopies}
			if selection[i].TargetID != item.Binding.TargetID || request.Validate() != nil {
				return clusterbootstrap.ErrPreparationConfig
			}
		}
		current := func() error {
			if readers.Refresh(ctx) != nil {
				return clusterbootstrap.ErrPreparationConfig
			}
			if pair {
				return ctx.Err()
			}
			a, err := readers.Authority(ctx)
			a.Cohort.ObservedAt = 0
			if err != nil || ctx.Err() != nil {
				reportClusterSSHPrejoinCheck(ctx, "filesystem authority unavailable")
				return clusterbootstrap.ErrPreparationConfig
			}
			if !reflect.DeepEqual(a, frozen) {
				reportClusterSSHPrejoinCheck(ctx, "filesystem authority changed")
				return clusterbootstrap.ErrPreparationConfig
			}
			return nil
		}
		// This scope qualifies capacity once. Extra reads cannot reserve
		// space. Native operations own allocation, confinement and errors.
		values := make([]clusterSSHTargetFilesystemEvidence, 0, len(selection))
		for i, item := range frozen.Cohort.Targets {
			if current() != nil {
				return clusterbootstrap.ErrPreparationConfig
			}
			storage, err := readClusterSSHSelectedFilesystem(ctx, readers, item, selection[i], current)
			if err != nil {
				return clusterbootstrap.ErrPreparationConfig
			}
			values = append(values, clusterSSHTargetFilesystemEvidence{TargetID: item.Binding.TargetID, Storage: storage})
		}
		if consume(ctx, values) != nil {
			return clusterbootstrap.ErrPreparationConfig
		}
		return current()
	})
}

func mergeClusterSSHFilesystemAvailability(first, next []clusterSSHTargetFilesystemEvidence) bool {
	if len(first) != len(next) {
		return false
	}
	for i := range first {
		left, right := first[i].Storage.Clone(), next[i].Storage.Clone()
		if first[i].TargetID != next[i].TargetID || len(left.Filesystems) != len(right.Filesystems) {
			return false
		}
		for j := range left.Filesystems {
			left.Filesystems[j].AvailableBytes = min(left.Filesystems[j].AvailableBytes, right.Filesystems[j].AvailableBytes)
			right.Filesystems[j].AvailableBytes = left.Filesystems[j].AvailableBytes
			left.Filesystems[j].AvailableInodes = min(left.Filesystems[j].AvailableInodes, right.Filesystems[j].AvailableInodes)
			right.Filesystems[j].AvailableInodes = left.Filesystems[j].AvailableInodes
		}
		if !reflect.DeepEqual(left, right) {
			return false
		}
		first[i].Storage = left
	}
	return true
}

func readClusterSSHSelectedFilesystem(ctx context.Context, readers clusterSSHNetworkTargetReaders, item clusterSSHInspectedTarget, selected clusterSSHTargetFilesystemSelection, current func() error) (clusterremote.FilesystemEvidence, error) {
	request := clusterremote.FilesystemRequest{RecoveryDiskPath: selected.RecoveryDiskPath, OSVersion: item.Report.OSVersion, MachineID: item.Report.MachineID, BootID: item.Report.BootID, Paths: slices.Clone(selected.Paths), RequirePersistent: selected.RequirePersistent, RequirePackageCopies: selected.RequirePackageCopies}
	if selected.TargetID != item.Binding.TargetID || request.Validate() != nil {
		return clusterremote.FilesystemEvidence{}, clusterbootstrap.ErrPreparationConfig
	}
	input := item
	input.Key.PublicKey = bytes.Clone(item.Key.PublicKey)
	input.Report.Nodes = slices.Clone(item.Report.Nodes)
	started := time.Now()
	observation, err := readers.Filesystem(ctx, input, request)
	if err != nil || current() != nil {
		return clusterremote.FilesystemEvidence{}, clusterbootstrap.ErrPreparationConfig
	}
	// Independent request copy prevents a reader from rewriting the
	// selected path set before its returned proof is checked.
	request.Paths = slices.Clone(selected.Paths)
	storage, err := observation.Evidence(started, clusterremote.Target{Address: item.Binding.Address, Port: item.Binding.Port}, item.Key, request)
	if err != nil {
		return clusterremote.FilesystemEvidence{}, clusterbootstrap.ErrPreparationConfig
	}
	return storage, nil
}
