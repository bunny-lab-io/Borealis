package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"borealis/api-backend/internal/clusterremote"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"slices"
	"sync"
)

type clusterSSHPrejoinWorkerStorageCheck func(context.Context, string, clusterbootstrap.PreparationExpected, clusterSSHPreparedImageCapacity, clusterSSHPreparationChecks) error

// Lend only copied storage from the already verified source acquisition. The
// worker brackets consumption with its existing full Inputs proof; this accessor
// retains that scope's authority and lifetime without another inventory/Job.
func newClusterSSHPrejoinWorkerStorageRead(parent context.Context, value clusterSSHStorageSnapshot, check func(context.Context) error) func(context.Context) (clusterSSHStorageSnapshot, error) {
	raw, encodeErr := json.Marshal(value)
	collector := value.Requirements.observation
	return func(ctx context.Context) (clusterSSHStorageSnapshot, error) {
		var owned clusterSSHStorageSnapshot
		if encodeErr != nil || check == nil || parent.Err() != nil || ctx.Err() != nil || check(ctx) != nil || json.Unmarshal(raw, &owned) != nil {
			return owned, clusterbootstrap.ErrPreparationConfig
		}
		owned.Requirements.observation = collector
		if parent.Err() != nil || ctx.Err() != nil || check(ctx) != nil {
			return clusterSSHStorageSnapshot{}, clusterbootstrap.ErrPreparationConfig
		}
		return owned, nil
	}
}

func validClusterSSHPrejoinWorkerCapacity(value clusterSSHPreparedImageCapacity) bool {
	if value.WorkerScratchBytes == 0 || value.WorkerScratchEntries == 0 || value.PostgresWorkerPeakBytes == 0 || value.PostgresWorkerPeakEntries == 0 || len(value.Target) == 0 {
		return false
	}
	_, ok := clusterSSHStorageDemandPaths(clusterSSHStoragePolicy{DefaultPath: value.Target[0].Path}, value.Target)
	return ok
}

// One checker belongs to one cohort dispatch. Each target's exact acquired
// demand is checked before its first prepare call. Later configured/startup
// scopes must retain that same demand and source, but do not charge installation
// again after our own writes. A restarted dispatch gets no retained exemption:
// its full original demand remains conservative, never recovery authority.
func newClusterSSHPrejoinWorkerStorageCheck(baseline clusterbootstrap.Expected, claims []clusterSSHNetworkTargetClaim,
	within func(context.Context, func(context.Context, clusterSSHNetworkTargetReaders) error) error) clusterSSHPrejoinWorkerStorageCheck {
	claims = slices.Clone(claims)
	var mu sync.Mutex
	retained := map[string]string{}
	failed := false
	return func(ctx context.Context, payload string, expected clusterbootstrap.PreparationExpected, capacity clusterSSHPreparedImageCapacity, checks clusterSSHPreparationChecks) (result error) {
		mu.Lock()
		defer mu.Unlock()
		defer func() { failed = failed || result != nil }()
		fail := clusterbootstrap.ErrPreparationConfig
		if failed || ctx.Err() != nil || len(payload) == 0 || len(payload) > 256<<10 || !json.Valid([]byte(payload)) || within == nil || checks.Storage == nil || checks.Authority == nil || expected.Validate() != nil || expected.Source != baseline || (!checks.approvedPair && !validClusterSSHPrejoinWorkerCapacity(capacity)) {
			return fail
		}
		index := slices.IndexFunc(claims, func(c clusterSSHNetworkTargetClaim) bool { return c.Lease.TargetID == expected.Target.TargetID })
		if index < 0 || expected.Target.Generation != claims[index].Lease.Generation || expected.Target.HolderID != claims[index].Lease.Holder || checks.Authority(ctx) != nil {
			return fail
		}
		storage, err := checks.Storage(ctx)
		if err != nil {
			return fail
		}
		recovering := pairRecoveryOffset(payload) > 0
		if checks.approvedPair {
			if !recovering || !checks.joinedTarget || !checks.packagesDone || checks.recoveryDisk == nil {
				return fail
			}
			disk, err := checks.recoveryDisk(ctx)
			if err != nil || checks.Authority(ctx) != nil {
				return fail
			}
			// No disk has been registered yet. Nothing here grants permission
			// to initialize a disk or overwrite any existing contents.
			if disk == nil {
				return nil
			}
			if disk.Path != storage.Requirements.Policy.DefaultPath {
				return fail
			}
			return verifyPairRegisteredFilesystem(ctx, within, baseline, claims, index, payload, expected, disk, checks.Authority)
		}
		if checks.packagesDone {
			if !recovering {
				return fail
			}
			capacity.Target, err = clusterSSHConfiguredTargetDemand(capacity.Target)
			if err != nil {
				return fail
			}
		}
		paths, ok := clusterSSHStorageDemandPaths(storage.Requirements.Policy, capacity.Target)
		if !ok {
			return fail
		}
		// The worker supplies its already-fenced private payload. Claimed
		// filesystem readers intentionally retain only its public digest; do not
		// reconstruct approved target CPU from that payload-free projection.
		payloadDigest := sha256.Sum256([]byte(payload))
		payloadSHA256 := hex.EncodeToString(payloadDigest[:])
		raw, err := json.Marshal(struct {
			PayloadSHA256 string
			Expected      clusterbootstrap.PreparationExpected
			Capacity      clusterSSHPreparedImageCapacity
			Storage       clusterSSHStorageSnapshot
		}{payloadSHA256, expected, capacity, storage})
		if err != nil || storage.Requirements.observation != "" {
			return fail
		}
		if old, exists := retained[expected.Target.TargetID]; exists && !checks.joinedTarget {
			if old != string(raw) || ctx.Err() != nil || checks.Authority(ctx) != nil {
				return fail
			}
			return nil
		}
		var disk *clusterSSHRecoveryDisk
		if checks.joinedTarget {
			if !recovering || !checks.packagesDone || checks.recoveryDisk == nil {
				return fail
			}
			disk, err = checks.recoveryDisk(ctx)
			if err != nil || checks.Authority(ctx) != nil {
				return fail
			}
		}
		called := false
		err = within(ctx, func(ctx context.Context, readers clusterSSHNetworkTargetReaders) error {
			if called || readers.Authority == nil || readers.Refresh == nil || checks.Authority(ctx) != nil {
				return fail
			}
			called = true
			a, err := readers.Authority(ctx)
			if err != nil || a.PayloadSHA256 != payloadSHA256 || validateClusterSSHNetworkClaims(a, baseline, claims) != nil || !validClusterSSHStorageSnapshot(storage, a.Source) {
				return fail
			}
			selected, err := buildClusterSSHPreparationExpected(a.Cohort, a.Source, claims[index].Lease, baseline, a.K3sVersion, expected.PodCIDR, expected.ServiceCIDR, payload)
			if err != nil || !reflect.DeepEqual(selected, expected) {
				return fail
			}
			selection := make([]clusterSSHTargetFilesystemSelection, len(claims))
			for i, claim := range claims {
				selection[i] = clusterSSHTargetFilesystemSelection{TargetID: claim.Lease.TargetID, Paths: slices.Clone(paths), RequirePersistent: true,
					RequirePackageCopies: i == index && !checks.packagesDone && expected.TargetPackages != nil && len(expected.TargetPackages.Missing) > 0}
				if i == index && disk != nil {
					selection[i].RecoveryDiskPath = storage.Requirements.Policy.DefaultPath
				}
				if recovering && i != index {
					selection[i].Paths = []string{storage.Requirements.Policy.DefaultPath}
				}
			}
			proved := false
			if readClusterSSHTargetFilesystemEvidence(ctx, readers, selection, false, func(ctx context.Context, targets []clusterSSHTargetFilesystemEvidence) error {
				if proved || len(targets) != len(claims) || checks.Authority(ctx) != nil {
					return fail
				}
				for i, target := range targets {
					if target.TargetID != claims[i].Lease.TargetID {
						return fail
					}
				}
				// The other target may already contain our prepared prefix. Its
				// identity remains observed, but its original demand is not charged
				// a second time while preparing this selected target.
				var budgets []clusterSSHStorageBudget
				var err error
				if checks.packagesDone {
					budgets, err = calculateClusterSSHStorageForDisk(storage.Requirements, targets[index].Storage, capacity.Target, disk)
				} else {
					budgets, err = calculateClusterSSHPreparationStorageCapacity(storage.Requirements, targets[index].Storage, capacity.Target, expected.TargetPackages)
				}
				if err != nil || len(budgets) == 0 {
					return fail
				}
				for _, budget := range budgets {
					if !budget.Fits {
						return fail
					}
				}
				proved = true
				return checks.Authority(ctx)
			}) != nil || !proved || readers.Refresh(ctx) != nil || checks.Authority(ctx) != nil {
				return fail
			}
			return nil
		})
		if err != nil || !called || ctx.Err() != nil || checks.Authority(ctx) != nil {
			return fail
		}
		retained[expected.Target.TargetID] = string(raw)
		return nil
	}
}

// No package transaction is eligible after the prepared host prefix. Preserve the
// byte and inode allowance conservatively on the persistent K3s destination,
// including the existing transient reserve. Kubelet pod mounts elsewhere under
// /var and dpkg-owned service directories no longer describe future writes.
func clusterSSHConfiguredTargetDemand(initial []clusterSSHFilesystemDemand) ([]clusterSSHFilesystemDemand, error) {
	remaining := slices.Clone(initial)
	for i := range remaining {
		switch remaining[i].Path {
		case "/etc", "/usr", "/var":
			remaining[i].Path = "/var/lib/rancher/k3s"
		}
	}
	return mergeClusterSSHFilesystemDemands(remaining, []clusterSSHFilesystemDemand{{
		Path: "/var/lib/rancher/k3s", Bytes: clusterSSHPreparationTransientBytes, Entries: clusterSSHPreparationTransientEntries,
	}})
}

// Only a registered disk needs a remote identity proof. Its available space
// is expected to change and its sibling's filesystem is unrelated.
func verifyPairRegisteredFilesystem(ctx context.Context, within func(context.Context, func(context.Context, clusterSSHNetworkTargetReaders) error) error, baseline clusterbootstrap.Expected, claims []clusterSSHNetworkTargetClaim, index int, payload string, expected clusterbootstrap.PreparationExpected, disk *clusterSSHRecoveryDisk, owner func(context.Context) error) error {
	fail := clusterbootstrap.ErrPreparationConfig
	digest := sha256.Sum256([]byte(payload))
	proved := false
	err := within(ctx, func(ctx context.Context, r clusterSSHNetworkTargetReaders) error {
		if proved || r.within == nil || r.Filesystem == nil || r.Authority == nil || r.Refresh == nil {
			return fail
		}
		return r.within(ctx, func(ctx context.Context) error {
			a, err := r.Authority(ctx)
			if err != nil || a.PayloadSHA256 != hex.EncodeToString(digest[:]) || validateClusterSSHNetworkClaims(a, baseline, claims) != nil || index >= len(a.Cohort.Targets) {
				return fail
			}
			current := func() error {
				if ctx.Err() != nil || owner(ctx) != nil || r.Refresh(ctx) != nil {
					return fail
				}
				return nil
			}
			if current() != nil {
				return fail
			}
			selected := clusterSSHTargetFilesystemSelection{TargetID: expected.Target.TargetID, Paths: []string{disk.Path}, RecoveryDiskPath: disk.Path, RequirePersistent: true}
			e, err := readClusterSSHSelectedFilesystem(ctx, r, a.Cohort.Targets[index], selected, current)
			if err != nil || !matchesPairRegisteredFilesystem(e, disk) {
				return fail
			}
			proved = true
			return nil
		})
	})
	if err != nil || !proved || ctx.Err() != nil || owner(ctx) != nil {
		return fail
	}
	return nil
}

func matchesPairRegisteredFilesystem(e clusterremote.FilesystemEvidence, d *clusterSSHRecoveryDisk) bool {
	if d == nil || !clusterUUIDRE.MatchString(d.UUID) || e.RecoveryDiskUUID != d.UUID || len(e.Paths) != 1 || len(e.Filesystems) != 1 {
		return false
	}
	p, fs := e.Paths[0], e.Filesystems[0]
	return p.Path == d.Path && p.Ancestor == d.Path && p.Filesystem == d.Filesystem && fs.ID == d.Filesystem && fs.TotalBytes == d.Maximum && d.Reserved < d.Maximum
}
