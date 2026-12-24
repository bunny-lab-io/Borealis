package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"borealis/api-backend/internal/clusterremote"
	"borealis/api-backend/internal/engineidentity"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func sshPrejoinWorkerCapacityFixture() clusterSSHPreparedImageCapacity {
	return clusterSSHPreparedImageCapacity{WorkerScratchBytes: 1024, WorkerScratchEntries: 4,
		PostgresWorkerPeakBytes: 512, PostgresWorkerPeakEntries: 2,
		Target: []clusterSSHFilesystemDemand{{Path: "/opt/Borealis", Bytes: 8 << 30, Entries: 10}, {Path: "/var", Bytes: 4096, Entries: 1}}}
}

func sshPrejoinWorkerStorageFixture(t *testing.T) (*sshNetworkTargetsFixture, clusterSSHPrejoinSource, string) {
	t.Helper()
	return sshWorkerPlanFixture(t, false, false)
}
func sshWorkerPlanFixture(t *testing.T, pair, replacement bool) (*sshNetworkTargetsFixture, clusterSSHPrejoinSource, string) {
	f := newSSHNetworkTargetsFixture(t, replacement, "filesystem")
	_, process, _ := existingIdentitySourceFixture(t)
	m := f.a.Source.Members[len(f.a.Source.Members)-1] // Match sshPreparationConfirmationFixture.
	process.NodeName = m.Name
	source := clusterSSHPrejoinSource{Binding: engineidentity.Binding{ClusterID: f.a.Source.ClusterID, SourceID: m.NodeID, SourceUID: m.NodeUID}, Process: process}
	f.a.IdentitySource = &source.Binding
	for i := range f.a.Cohort.Targets {
		f.a.Cohort.Targets[i].Report.CPUCount = 16
		f.a.Cohort.Targets[i].Report.MemoryKiB = 33554432
	}
	proof := clusterSSHParentProof{Version: 1, Cohort: f.a.Cohort, Source: f.a.Source}
	f.a.Queue = clusterSSHQueueSource{ClusterID: f.a.Source.ClusterID, ActiveOperationID: f.a.Cohort.OperationID, Release: f.a.Baseline.Release, SHA: f.a.Baseline.SourceSHA}
	report := newClusterSSHQualificationReport(f.a.Cohort.Attempt)
	for i := 0; i < len(report.Checks)-1; i++ {
		report.Checks[i].State = "passed"
	}
	authorization := sshPreparationAuthorizationFixture(t, proof, f.a.Queue, &report)
	confirmation := sshPreparationConfirmationFixture(t, &authorization, f.a.Source)
	plan, _ := clusterSSHPreparationPlanDigest(authorization)
	var receipts [6]string
	for i := range receipts {
		receipts[i] = strings.Repeat("a", 64)
	}
	snapshot := clusterSSHPreparationApprovalSnapshot{work: clusterSSHPreparationWork{Proof: proof, Authorization: authorization, Baseline: f.a.Baseline}}
	targets := sshPreparationTargetCPUFixture(snapshot)
	projection := sshPreparationApprovalCapacityFixture(t, snapshot)
	receipts[1], _ = clusterSSHPreparationTargetCPUDigest(snapshot, targets)
	receipts[2], _ = projection.digest(plan, targets)
	receipts[4] = projection.ConfigurationSHA256
	readiness := clusterSSHPreparationReadiness(plan, receipts)
	readiness.Version, readiness.Targets, readiness.Capacity, readiness.Packages = 4, targets, &projection, sshPreparationTargetPackagesFixture(targets)
	if pair {
		report = pairPlanFixture(t, authorization, targets, true)
		authorization.QualificationSHA256, _ = clusterSSHPreparationDigest(report)
		confirmation = sshPreparationConfirmationFixture(t, &authorization, proof.Source)
		var err error
		readiness, err = pairReadiness(authorization, report.Installation)
		if err != nil {
			t.Fatal(err)
		}
	}
	digest, _ := clusterSSHPreparationDigest(proof)
	f.a.payload = marshalClusterJSON(map[string]any{"baseline_release": f.a.Baseline.Release, "baseline_sha": f.a.Baseline.SourceSHA, "source_k3s_version": f.a.K3sVersion, "target_count": len(f.a.Cohort.Targets),
		"ssh_inspection": map[string]any{"proof": proof, "sha256": digest, "qualification_required": true}, "ssh_preparation_authorization": authorization, "ssh_qualification": report, "ssh_preparation_confirmation": confirmation, "ssh_preparation_readiness": readiness})
	f.a.PayloadSHA256 = preparationReceiptHash(f.a.payload)
	return f, source, authorization.ConfirmationSHA256
}

func sshPrejoinWorkerStorageWire(t *testing.T, raw []byte, available uint64, packageCopies bool) []byte {
	t.Helper()
	var wire struct {
		Version   int                              `json:"version"`
		MachineID string                           `json:"machine_id"`
		BootID    string                           `json:"boot_id"`
		Evidence  clusterremote.FilesystemEvidence `json:"evidence"`
	}
	if json.Unmarshal(raw, &wire) != nil {
		t.Fatal("invalid filesystem fixture")
	}
	wire.Version = 6
	wire.Evidence = sshPackageStorageEvidence(wire.Evidence)
	if !packageCopies {
		wire.Version = 4
		wire.Evidence.PackageCopies = nil
	}
	wire.Evidence.Filesystems[0].TotalBytes = 120 << 30
	wire.Evidence.Filesystems[0].AvailableBytes = available
	out, _ := json.Marshal(wire)
	return out
}

// Runs the production worker input composition and claimed SSH filesystem
// reader. Only acquisition/native mutation and external SSH are test doubles.
func TestClusterSSHPrejoinWorkerStorageBeforeNative(t *testing.T) {
	for _, mode := range []string{"owned replacement", "replacement payload drift", "replacement database drift", "replacement configuration drift", "replacement shortage", "approved pair", "approved pair revoked", "first target", "second target", "missing capacity", "missing storage", "missing check", "shortage", "smaller capacity", "zero available", "profile drift", "stale native", "wrong cohort", "wrong selected", "CPU drift", "scope cleanup", "expiry", "source drift", "native writes", "source cleanup"} {
		t.Run(mode, func(t *testing.T) {
			pair := strings.HasPrefix(mode, "approved pair")
			replacement := strings.Contains(mode, "replacement")
			f, source, confirmation := sshWorkerPlanFixture(t, pair, replacement)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			diagnostic := &clusterSSHPrejoinDiagnostic{started: time.Now(), operation: f.a.Cohort.OperationID}
			if replacement {
				if len(f.claims) != 1 || len(f.a.Source.Members) != 2 {
					t.Fatal("expected one target and two survivors")
				}
				ctx = context.WithValue(ctx, clusterSSHPrejoinDiagnosticKey{}, diagnostic)
				ctx = context.WithValue(ctx, clusterSSHPrejoinLeaseKey{}, f.claims[0].Lease)
				until := time.Now().Add(time.Minute)
				ctx = clusterbootstrap.WithPreparationDeadline(ctx, func() time.Time { return until })
				ctx = context.WithValue(ctx, clusterSSHPairOwnerKey{}, func(ctx context.Context) error { return ctx.Err() })
			}
			selected := 0
			if mode == "second target" {
				selected = 1
			}
			claim := f.claims[selected]
			expected, err := buildClusterSSHPreparationExpected(f.a.Cohort, f.a.Source, claim.Lease, f.a.Baseline, f.a.K3sVersion, "10.42.0.0/16", "10.43.0.0/16", f.a.payload)
			if err != nil {
				t.Fatal(err)
			}
			if expected.TargetCPU == nil {
				t.Fatal("supported approval CPU binding missing from worker fixture")
			}
			snapshot := sshStorageSnapshotFixture(t, f.a)
			capacity := sshPrejoinWorkerCapacityFixture()
			nativeCalled, acquisitionClosed, storageClosed := false, false, false
			var reads [2]int
			f.filesystemWire = func(i int, raw []byte) []byte {
				reads[i]++
				available := uint64(90 << 30)
				if i == selected {
					switch mode {
					case "smaller capacity":
						available -= 1 << 30
					case "zero available":
						available = 0
					}
				}
				if (mode == "shortage" || mode == "replacement shortage") && i == selected || mode == "native writes" && nativeCalled {
					available = 1
				}
				wire := sshPrejoinWorkerStorageWire(t, raw, available, i == selected)
				if mode == "profile drift" && i == selected {
					return []byte(strings.Replace(string(wire), `"profile_sha256":"`+strings.Repeat("d", 64), `"profile_sha256":"`+strings.Repeat("e", 64), 1))
				}
				return wire
			}
			storage := newClusterSSHPrejoinWorkerStorageCheck(f.a.Baseline, f.claims,
				func(ctx context.Context, consume func(context.Context, clusterSSHNetworkTargetReaders) error) error {
					defer func() { storageClosed = true }()
					err := runClusterSSHNetworkTargets(ctx, f.a.Baseline, f.claims, f.deps, func(ctx context.Context, readers clusterSSHNetworkTargetReaders) error {
						if replacement {
							original := readers.Authority
							n := 0
							readers.Authority = func(ctx context.Context) (clusterSSHPreparationAuthority, error) {
								a, err := original(ctx)
								n++
								if n > 2 {
									switch mode {
									case "replacement payload drift":
										a.payload += " "
									case "replacement database drift":
										a.Queue.databaseSystemID = "other database"
									case "replacement configuration drift":
										a.Queue.stableConfigJSON = "different configuration"
									}
								}
								return a, err
							}
						}
						if mode == "stale native" {
							replayFilesystemFixture(t, ctx, &readers, f.a.Cohort.Targets[0], snapshot.Requirements.Policy, capacity.Target, expected.TargetPackages != nil && len(expected.TargetPackages.Missing) > 0)

						}
						return consume(ctx, readers)
					})
					if mode == "scope cleanup" {
						return errors.New("private cleanup failure")
					}
					if mode == "expiry" {
						cancel()
					}
					return err
				})
			if mode == "missing check" {
				storage = nil
			}
			checks := clusterSSHPreparationChecks{
				Inputs:    func(ctx context.Context) error { return ctx.Err() },
				Authority: func(ctx context.Context) error { return ctx.Err() },
				K3sJoin:   func(context.Context, engineidentity.Binding, clusterSSHJoinMaterialConsumer) error { return nil },
			}
			checks.Storage = newClusterSSHPrejoinWorkerStorageRead(ctx, snapshot, checks.Authority)
			acquire := func(ctx context.Context, consume clusterSSHPrejoinWorkerSourceConsumer) error {
				defer func() { acquisitionClosed = true }()
				switch mode {
				case "approved pair", "approved pair revoked":
					ready, err := clusterSSHPreparationCapacityReadiness(f.a.payload)
					if err != nil || ready == nil || ready.Version != 5 {
						t.Fatal("invalid approval")
					}
					checks.approvedPair = true
					capacity = clusterSSHPreparedImageCapacity{}
				case "missing capacity":
					capacity = clusterSSHPreparedImageCapacity{}
				case "missing storage":
					checks.Storage = nil
				case "wrong cohort":
					f.a.Cohort.Targets[1].Report.BootID = newClusterUUID()
				case "CPU drift":
					cpu := *expected.TargetCPU
					cpu.ObservationSHA256 = strings.Repeat("f", 64)
					expected.TargetCPU = &cpu
				case "wrong selected":
					expected.Target.TargetID = f.claims[1].Lease.TargetID
				}
				err := consume(ctx, &clusterbootstrap.PreparationInputs{}, &clusterbootstrap.PreparationArtifacts{},
					clusterbootstrap.PostgresImageRepository+"@sha256:"+strings.Repeat("a", 64), capacity, expected, checks)
				if mode == "source cleanup" {
					return errors.New("private acquired source cleanup")
				}
				return err
			}
			var escaped clusterSSHPreparationChecks
			native := func(ctx context.Context, _ *clusterbootstrap.PreparationInputs, _ *clusterbootstrap.PreparationArtifacts, _ string,
				e clusterbootstrap.PreparationExpected, supplied clusterSSHPreparationChecks) (clusterbootstrap.PrejoinPreparationReceipt, error) {
				if storageClosed == pair || acquisitionClosed || !reflect.DeepEqual(e, expected) {
					t.Fatal("native mutation preceded joined storage proof or escaped acquisition")
				}
				f.assertClosed(t)
				nativeCalled, escaped = true, supplied
				return sshPrejoinReceiptFixture(expected, source.Binding), nil
			}
			result, err := dispatchClusterSSHPrejoinWorker(ctx, claim, f.a.Baseline, confirmation, source,
				f.deps.authority(claim), acquire, storage, native, func(ctx context.Context) error {
					if mode == "approved pair revoked" || mode == "source drift" && storageClosed {
						return errors.New("approved plan revoked")
					}
					return ctx.Err()
				})
			if replacement && strings.HasSuffix(mode, "drift") {
				rejection := diagnostic.first.Load()
				if rejection == nil || rejection.Check != "filesystem authority changed" || reads[0] != 0 {
					t.Fatal("private authority drift must stop before filesystem access and retain the safe diagnostic")
				}
			}
			if replacement && !strings.HasSuffix(mode, "drift") && reads[0] != 1 {
				t.Fatalf("replacement filesystem reads %v", reads)
			}
			if pair && (storageClosed || reads != [2]int{}) {
				t.Fatalf("approved worker requalified storage: %v", reads)
			}
			success := mode == "owned replacement" || mode == "approved pair" || mode == "smaller capacity" || mode == "first target" || mode == "second target" || mode == "native writes"
			if (err == nil) != success || nativeCalled != (success || mode == "source cleanup") {
				t.Fatalf("incorrect native/storage boundary: error=%v native=%v", err, nativeCalled)
			}
			if !success && (!reflect.DeepEqual(result, clusterSSHPrejoinDispatchResult{}) || err != clusterbootstrap.ErrSessionAuthority) {
				t.Fatal("failed storage scope released completion or private diagnostic")
			}
			if escaped.Storage != nil {
				if _, err := escaped.Storage(context.Background()); err == nil {
					t.Fatal("storage snapshot escaped worker lifetime")
				}
			}
			f.assertClosed(t)
		})
	}
}

func TestClusterSSHPrejoinWorkerStorageReopenedScopes(t *testing.T) {
	for _, mode := range []string{"same invocation", "demand drift", "source drift", "new invocation"} {
		t.Run(mode, func(t *testing.T) {
			f, _, _ := sshPrejoinWorkerStorageFixture(t)
			written := [2]bool{}
			selected := 0
			f.filesystemWire = func(i int, raw []byte) []byte {
				available := uint64(90 << 30)
				if written[i] {
					available = 1
				}
				return sshPrejoinWorkerStorageWire(t, raw, available, i == selected)
			}
			within := func(ctx context.Context, consume func(context.Context, clusterSSHNetworkTargetReaders) error) error {
				return runClusterSSHNetworkTargets(ctx, f.a.Baseline, f.claims, f.deps, consume)
			}
			check := newClusterSSHPrejoinWorkerStorageCheck(f.a.Baseline, f.claims, within)
			storage := sshStorageSnapshotFixture(t, f.a)
			checks := clusterSSHPreparationChecks{Authority: func(context.Context) error { return nil },
				Storage: newClusterSSHPrejoinWorkerStorageRead(context.Background(), storage, func(context.Context) error { return nil })}
			var expected []clusterbootstrap.PreparationExpected
			for i, claim := range f.claims {
				selected = i
				e, err := buildClusterSSHPreparationExpected(f.a.Cohort, f.a.Source, claim.Lease, f.a.Baseline, f.a.K3sVersion, "10.42.0.0/16", "10.43.0.0/16", f.a.payload)
				if err != nil || check(context.Background(), f.a.payload, e, sshPrejoinWorkerCapacityFixture(), checks) != nil {
					t.Fatalf("first selected target proof failed: index=%d error=%v", i, err)
				}
				expected = append(expected, e)
				written[i] = true
			}
			opens := f.opens[0].Load() + f.opens[1].Load()
			capacity := sshPrejoinWorkerCapacityFixture()
			switch mode {
			case "demand drift":
				capacity.Target[0].Bytes--
			case "source drift":
				storage.Observation = strings.Repeat("b", 64)
				checks.Storage = newClusterSSHPrejoinWorkerStorageRead(context.Background(), storage, func(context.Context) error { return nil })
			case "new invocation":
				check = newClusterSSHPrejoinWorkerStorageCheck(f.a.Baseline, f.claims, within)
			}
			selected = 0
			err := check(context.Background(), f.a.payload, expected[0], capacity, checks)
			if (err == nil) != (mode == "same invocation") {
				t.Fatalf("reopened scope changed retained demand/authority: %v", err)
			}
			if mode != "new invocation" && f.opens[0].Load()+f.opens[1].Load() != opens {
				t.Fatal("reopened scope charged original demand after own writes")
			}
			f.assertClosed(t)
		})
	}
}

func TestClusterSSHPrejoinWorkerStorageSourceOwnership(t *testing.T) {
	a := sshPrejoinCompletionAuthorityFixture(t, false)
	original := sshStorageSnapshotFixture(t, a)
	owned := original.Requirements.Volumes[0]
	ctx, cancel := context.WithCancel(context.Background())
	read := newClusterSSHPrejoinWorkerStorageRead(ctx, original, func(context.Context) error { return nil })
	original.Requirements.Volumes[0].Claim = "changed original"
	first, err := read(ctx)
	if err != nil || !reflect.DeepEqual(first.Requirements.Volumes[0], owned) {
		t.Fatal("retained storage aliases original snapshot")
	}
	first.Requirements.Volumes = slices.Clone(first.Requirements.Volumes)
	first.Requirements.Volumes[0].Claim = "changed consumer"
	second, err := read(ctx)
	if err != nil || !reflect.DeepEqual(second.Requirements.Volumes[0], owned) {
		t.Fatal("borrowed storage aliases later reads")
	}
	cancel()
	if _, err := read(context.Background()); err == nil {
		t.Fatal("source storage outlived acquisition")
	}
}

func TestConfiguredTargetRetainsCapacityWithoutFreshPackagePaths(t *testing.T) {
	initial := []clusterSSHFilesystemDemand{{Path: "/etc", Bytes: 80, Entries: 2}, {Path: "/usr", Bytes: 250, Entries: 20}, {Path: "/var", Bytes: 100, Entries: 2}, {Path: "/var/lib/rancher/k3s", Bytes: 700, Entries: 5}, {Path: "/opt/Borealis", Bytes: 100, Entries: 2}}
	// K3s binaries, systemd units and join configuration still have their own path checks.
	for _, path := range []string{"/usr/local/bin", "/etc/systemd/system", "/etc/rancher/k3s"} {
		initial = append(initial, clusterSSHFilesystemDemand{Path: path, Bytes: 42, Entries: 2})
	}
	saved := slices.Clone(initial)
	remaining, err := clusterSSHConfiguredTargetDemand(initial)
	if err != nil || !slices.Equal(initial, saved) {
		t.Fatal(err)
	}
	want := []clusterSSHFilesystemDemand{
		{Path: "/etc/rancher/k3s", Bytes: 42, Entries: 2},
		{Path: "/etc/systemd/system", Bytes: 42, Entries: 2},
		{Path: "/opt/Borealis", Bytes: 100, Entries: 2},
		{Path: "/usr/local/bin", Bytes: 42, Entries: 2},
		{Path: "/var/lib/rancher/k3s", Bytes: 1130 + clusterSSHPreparationTransientBytes, Entries: 29 + clusterSSHPreparationTransientEntries}}
	if !slices.Equal(remaining, want) {
		t.Fatal("unexpected configured target capacity", remaining)
	}
	initial[0].Bytes = clusterSSHCapacityLimit
	if _, err := clusterSSHConfiguredTargetDemand(initial); err == nil {
		t.Fatal("capacity overflow accepted")
	}
}

func TestPairRegisteredDiskUsesIdentity(t *testing.T) {
	d := &clusterSSHRecoveryDisk{UUID: newClusterUUID(), Path: "/var/lib/longhorn", Filesystem: "aaaaaaaaaaaaaaaa", Maximum: 1 << 30}
	e := clusterremote.FilesystemEvidence{RecoveryDiskUUID: d.UUID, Paths: []clusterremote.FilesystemPath{{Path: d.Path, Ancestor: d.Path, Filesystem: d.Filesystem}}, Filesystems: []clusterremote.FilesystemCapacity{{ID: d.Filesystem, TotalBytes: d.Maximum, AvailableBytes: 1}}}
	if !matchesPairRegisteredFilesystem(e, d) {
		t.Fatal("availability fluctuation invalidated disk")
	}
	e.RecoveryDiskUUID = newClusterUUID()
	if matchesPairRegisteredFilesystem(e, d) {
		t.Fatal("substituted disk")
	}
	e.RecoveryDiskUUID = d.UUID
	e.Paths[0].Ancestor = "/"
	if matchesPairRegisteredFilesystem(e, d) {
		t.Fatal("missing mount")
	}
	e.Paths[0].Ancestor = d.Path
	e.Filesystems[0].ID = "bbbbbbbbbbbbbbbb"
	if matchesPairRegisteredFilesystem(e, d) {
		t.Fatal("substituted filesystem")
	}
}
