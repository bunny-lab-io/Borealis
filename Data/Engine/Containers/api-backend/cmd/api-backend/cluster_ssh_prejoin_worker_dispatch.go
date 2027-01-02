package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"borealis/api-backend/internal/engineidentity"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// First rejection wins, before outer scopes can collapse or cancel its cause.
// Only call-site labels and a validated operation ID reach the worker log.
type clusterSSHPrejoinDiagnosticKey struct{}
type clusterSSHPrejoinDiagnostic struct {
	once      sync.Once
	operation string
	started   time.Time
	first     atomic.Pointer[clusterSSHPrejoinRejection]
}

type clusterSSHPrejoinLeaseKey struct{}

// Only validated identifiers, constant labels and locally measured durations.
type clusterSSHPrejoinRejection struct {
	Target      string `json:"target_id,omitempty"`
	Attempt     int64  `json:"attempt,omitempty"`
	Generation  int64  `json:"claim_generation,omitempty"`
	Check       string `json:"check"`
	Observation string `json:"observation"`
	ElapsedMS   int64  `json:"elapsed_ms"`
}

func clusterSSHPrejoinRejectionFor(ctx context.Context) *clusterSSHPrejoinRejection {
	if d, ok := ctx.Value(clusterSSHPrejoinDiagnosticKey{}).(*clusterSSHPrejoinDiagnostic); ok {
		return d.first.Load()
	}
	return nil
}

func reportClusterSSHPrejoinCheck(ctx context.Context, check string) {
	if d, ok := ctx.Value(clusterSSHPrejoinDiagnosticKey{}).(*clusterSSHPrejoinDiagnostic); ok {
		d.once.Do(func() {
			lease, _ := ctx.Value(clusterSSHPrejoinLeaseKey{}).(clusterSSHTargetLease)
			observed := "check_rejected"
			switch ctx.Err() {
			case context.Canceled:
				observed = "caller_canceled"
			case context.DeadlineExceeded:
				observed = "deadline_exceeded"
			}
			rejection := &clusterSSHPrejoinRejection{Target: lease.TargetID, Attempt: lease.OperationAttempt, Generation: lease.Generation, Check: check, Observation: observed, ElapsedMS: time.Since(d.started).Milliseconds()}
			d.first.Store(rejection)
			line := fmt.Sprintf("SSH paired preparation rejected operation=%s check=%s target=%s attempt=%d generation=%d elapsed_ms=%d observation=%s status=failed", d.operation, check, rejection.Target, rejection.Attempt, rejection.Generation, rejection.ElapsedMS, observed)
			if emit, ok := ctx.Value(clusterSSHPreparationObserverKey{}).(func(string)); ok {
				emit(line)
			} else {
				log.Print(line)
			}
		})
	}
}

// Production composition for the existing API executor. Every original target
// reaches configuration before consecutive drained starts. The controller
// holds application admission until both native receipts have been verified.
func newClusterSSHNativePrejoinPreparationWorker(store *postgresOperatorStore, aegis *goAegisService,
	scratchParent string, process clusterExistingIdentitySourceProcess, getJSON func(context.Context, string, any) error) *clusterSSHPreparationWorker {
	if getJSON == nil {
		return nil
	}
	return newClusterSSHNativePrejoinPreparationWorkerRead(store, aegis, scratchParent, process,
		func(ctx context.Context, read clusterSSHPreparationAuthorityRead, _ clusterSSHNetworkTargetClaim, _ clusterbootstrap.Expected) (clusterSSHJoinedTargets, error) {
			return readClusterSSHJoinedTargets(ctx, read, getJSON)
		})
}

func newClusterSSHNativePrejoinPreparationWorkerRead(store *postgresOperatorStore, aegis *goAegisService,
	scratchParent string, process clusterExistingIdentitySourceProcess, joined clusterSSHPrejoinJoinedRead) *clusterSSHPreparationWorker {
	client, err := newClusterSSHSourceBrokerClientWithTimeout(clusterSSHReadOnlySnapshotTimeout)
	if err != nil {
		return nil
	}
	return newClusterSSHPrejoinWorkerWithClient(store, aegis, scratchParent, process, joined, client)
}

func newClusterSSHPrejoinWorkerWithClient(store *postgresOperatorStore, aegis *goAegisService, scratchParent string,
	process clusterExistingIdentitySourceProcess, joined clusterSSHPrejoinJoinedRead, client *clusterSSHSourceBrokerClient) *clusterSSHPreparationWorker {
	if store == nil || store.db == nil || aegis == nil || joined == nil {
		return nil
	}
	dispatch := func(ctx context.Context, claims []clusterSSHNetworkTargetClaim, baseline clusterbootstrap.Expected, confirmation string,
		binding engineidentity.Binding, current func(context.Context) error) ([]clusterSSHPrejoinDispatchResult, error) {
		if len(claims) == 0 {
			return nil, clusterbootstrap.ErrSessionAuthority
		}
		var admitted sync.Once
		var directory string
		var allocationErr error
		var nativeEntered atomic.Bool
		beforeAllocation := func(ctx context.Context) (string, error) {
			admitted.Do(func() {
				allocationErr = store.openSSHPreparationAllocation(ctx, claims)
				if allocationErr == nil {
					directory, allocationErr = os.MkdirTemp(scratchParent, "claimed-"+claims[0].Lease.OperationID+"-")
				}
			})
			return directory, allocationErr
		}
		source := clusterSSHPrejoinSource{Binding: binding, Process: process}
		if !clusterSSHPrejoinLocalProcessMatches(source) {
			return nil, clusterbootstrap.ErrSessionAuthority
		}
		storage := newClusterSSHPrejoinWorkerStorageCheck(baseline, claims, func(ctx context.Context, consume func(context.Context, clusterSSHNetworkTargetReaders) error) error {
			return withClusterSSHNetworkTargets(ctx, store, aegis, baseline, claims, consume)
		})
		scope := func(ctx context.Context, index int, consume func(context.Context, clusterbootstrap.PreparationExpected, clusterSSHPrejoinNativeTarget) error) error {
			claim := claims[index]
			ctx = context.WithValue(ctx, clusterSSHPrejoinLeaseKey{}, claim.Lease)
			acquire := func(ctx context.Context, consume clusterSSHPrejoinWorkerSourceConsumer) error {
				return withClusterSSHPreparationSourceFor(ctx, scratchParent, store, aegis, claim.Lease, baseline, claim.Sealed, true, consume, beforeAllocation, client, current)
			}
			return store.observeSSHPreparationStages(ctx, claim.Lease, func(ctx context.Context) error {
				return withClusterSSHPrejoinWorkerInputs(ctx, claim, baseline, confirmation, source,
					newClusterSSHPreparationAuthorityRead(store, aegis, claim.Lease, baseline, claim.Sealed), acquire, storage,
					func(ctx context.Context, inputs *clusterbootstrap.PreparationInputs, artifacts *clusterbootstrap.PreparationArtifacts,
						postgres string, expected clusterbootstrap.PreparationExpected, checks clusterSSHPreparationChecks) error {
						return withClusterSSHPrejoinNativeScope(ctx, store, aegis, source, claim, baseline, inputs, artifacts, postgres, expected,
							checks.Authority, checks.K3sJoin, true, func(ctx context.Context, target clusterSSHPrejoinNativeTarget) error {
								run := target.run
								target.run = func(ctx context.Context, phase clusterSSHInstallPhase, receipt *clusterbootstrap.PrejoinPreparationReceipt) error {
									nativeEntered.Store(true)
									return run(ctx, phase, receipt)
								}
								return consume(ctx, expected, target)
							})
					}, current)
			})
		}
		if len(claims) == 2 {
			ctx = context.WithValue(ctx, clusterSSHSharedArtifactsKey{}, &clusterSSHSharedArtifacts{})
		}
		result, err := dispatchClusterSSHPrejoinCohort(ctx, claims, baseline, binding, scope, current)
		if directory != "" {
			if cleanupErr := os.RemoveAll(directory); cleanupErr != nil {
				return nil, clusterbootstrap.ErrPreparationConfig
			}
			if err != nil && !nativeEntered.Load() {
				// This synchronous dispatch has joined its scopes and released
				// the exact private directory, even when the caller timed out.
				final, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
				defer cancel()
				if releaseErr := store.recordSSHPreparationReadOnlyReturn(final, claims[0].Lease); releaseErr != nil {
					return nil, releaseErr
				}
			}
		}
		return result, err
	}
	return &clusterSSHPreparationWorker{store: store, aegis: aegis, cohort: dispatch, joined: joined, interval: 5 * time.Second}
}

type clusterSSHPrejoinWorkerSourceConsumer = func(context.Context, *clusterbootstrap.PreparationInputs, *clusterbootstrap.PreparationArtifacts,
	string, clusterSSHPreparedImageCapacity, clusterbootstrap.PreparationExpected, clusterSSHPreparationChecks) error

type clusterSSHPrejoinWorkerNativeDispatch func(context.Context, *clusterbootstrap.PreparationInputs, *clusterbootstrap.PreparationArtifacts,
	string, clusterbootstrap.PreparationExpected, clusterSSHPreparationChecks) (clusterbootstrap.PrejoinPreparationReceipt, error)

// Private composition seam keeps the actual immutable acquisition and native
// transport fixed above. A receipt escapes only after source/artifact/identity
// cleanup and all current-authority callbacks have joined successfully.
func dispatchClusterSSHPrejoinWorker(parent context.Context, claim clusterSSHNetworkTargetClaim, baseline clusterbootstrap.Expected,
	confirmation string, source clusterSSHPrejoinSource, authority clusterSSHPreparationAuthorityRead,
	acquire func(context.Context, clusterSSHPrejoinWorkerSourceConsumer) error, storage clusterSSHPrejoinWorkerStorageCheck, native clusterSSHPrejoinWorkerNativeDispatch,
	current func(context.Context) error) (result clusterSSHPrejoinDispatchResult, resultErr error) {
	if native == nil {
		return result, clusterbootstrap.ErrSessionAuthority
	}
	err := withClusterSSHPrejoinWorkerInputs(parent, claim, baseline, confirmation, source, authority, acquire, storage,
		func(ctx context.Context, inputs *clusterbootstrap.PreparationInputs, artifacts *clusterbootstrap.PreparationArtifacts,
			postgres string, expected clusterbootstrap.PreparationExpected, checks clusterSSHPreparationChecks) error {
			owned := expected
			owned.PeerAddresses = slices.Clone(expected.PeerAddresses)
			receipt, err := native(ctx, inputs, artifacts, postgres, expected, checks)
			if err != nil || receipt.Validate(owned, source.Binding) != nil {
				return clusterbootstrap.ErrSessionAuthority
			}
			result = clusterSSHPrejoinDispatchResult{Expected: owned, Receipt: receipt}
			return nil
		}, current)
	if err != nil {
		return clusterSSHPrejoinDispatchResult{}, err
	}
	return result, nil
}

type clusterSSHPrejoinWorkerInputConsumer func(context.Context, *clusterbootstrap.PreparationInputs, *clusterbootstrap.PreparationArtifacts,
	string, clusterbootstrap.PreparationExpected, clusterSSHPreparationChecks) error

func withClusterSSHPrejoinWorkerInputs(parent context.Context, claim clusterSSHNetworkTargetClaim, baseline clusterbootstrap.Expected,
	confirmation string, source clusterSSHPrejoinSource, authority clusterSSHPreparationAuthorityRead,
	acquire func(context.Context, clusterSSHPrejoinWorkerSourceConsumer) error, storage clusterSSHPrejoinWorkerStorageCheck, consume clusterSSHPrejoinWorkerInputConsumer,
	current func(context.Context) error) (resultErr error) {
	fail := clusterbootstrap.ErrSessionAuthority
	if parent.Err() != nil || !validClusterSSHPreparationLease(claim.Lease) || baseline.Validate() != nil ||
		!validClusterSSHPreparationDigest(confirmation) || !source.validIdentity() || authority == nil || acquire == nil || storage == nil || consume == nil || current == nil {
		return fail
	}
	ctx, cancel := context.WithCancel(parent)
	lifetime := &clusterSSHNetworkReaderLifetime{ctx: ctx, cancel: cancel}
	defer func() {
		if lifetime.close() != nil {
			resultErr = fail
		}
	}()
	read := func(ctx context.Context) (clusterSSHPreparationAuthority, error) {
		value, err := authority(ctx)
		if err != nil || !source.valid(value) || value.Lease != claim.Lease || value.Baseline != baseline {
			return clusterSSHPreparationAuthority{}, fail
		}
		proof, _, err := parseClusterSSHPreparationInspection([]byte(value.payload), claim.Lease, baseline)
		if err != nil {
			return clusterSSHPreparationAuthority{}, fail
		}
		authorized, _, err := parseClusterSSHPreparationAuthorization(value.payload, proof, value.Queue)
		var raw json.RawMessage
		if err != nil || authorized.ConfirmationSHA256 != confirmation ||
			clusterBootstrapObject([]byte(value.payload), map[string]any{"ssh_preparation_confirmation": &raw}) != nil {
			return clusterSSHPreparationAuthority{}, fail
		}
		confirmed, err := parseClusterSSHPreparationConfirmation(raw, authorized, value.Source)
		if err != nil || confirmed.IdentitySource != source.Binding {
			return clusterSSHPreparationAuthority{}, fail
		}
		return value, nil
	}
	check := func(caller context.Context) error { return lifetime.run(caller, current) }
	if check(ctx) != nil {
		return fail
	}
	var called atomic.Bool
	err := acquire(ctx, func(ctx context.Context, inputs *clusterbootstrap.PreparationInputs, artifacts *clusterbootstrap.PreparationArtifacts,
		postgres string, capacity clusterSSHPreparedImageCapacity, expected clusterbootstrap.PreparationExpected, checks clusterSSHPreparationChecks) error {
		if !called.CompareAndSwap(false, true) || inputs == nil || artifacts == nil || checks.Inputs == nil || checks.Authority == nil || checks.K3sJoin == nil || checks.Storage == nil || (!checks.approvedPair && !validClusterSSHPrejoinWorkerCapacity(capacity)) ||
			expected.Validate() != nil || !clusterbootstrap.ValidPostgresImageReference(postgres) || check(ctx) != nil {
			reportClusterSSHPrejoinCheck(ctx, "bound input contract")
			cancel()
			return fail
		}
		value, err := read(ctx)
		if err != nil {
			cancel()
			return fail
		}
		if _, err := clusterSSHPrejoinDispatchKey(value, source, claim, baseline, expected); err != nil {
			reportClusterSSHPrejoinCheck(ctx, "dispatch key")
			cancel()
			return fail
		}
		expected.PeerAddresses = slices.Clone(expected.PeerAddresses)
		// Bind borrowed capabilities to this source lifetime. Each domain
		// owns its own checks. Only the operation heartbeat renews claims.
		bind := func(label string, observe func(context.Context) error) func(context.Context) error {
			return func(caller context.Context) error {
				err := lifetime.run(caller, observe)
				if err != nil {
					reportClusterSSHPrejoinCheck(ctx, label)
				}
				return err
			}
		}
		checks.Authority = bind("native execution deadline", checks.Authority)
		checks.Inputs = bind("approved installation inputs", checks.Inputs)
		readStorage := checks.Storage
		checks.Storage = func(caller context.Context) (value clusterSSHStorageSnapshot, err error) {
			err = lifetime.run(caller, func(ctx context.Context) error {
				value, err = readStorage(ctx)
				return err
			})
			return
		}
		joined := checks.K3sJoin
		checks.K3sJoin = func(caller context.Context, binding engineidentity.Binding, consume clusterSSHJoinMaterialConsumer) error {
			return lifetime.run(caller, func(ctx context.Context) error {
				if binding != source.Binding || consume == nil {
					return fail
				}
				return joined(ctx, binding, func(ctx context.Context, m *clusterbootstrap.K3sJoinMaterial, check func(context.Context) error) error {
					if check == nil {
						return fail
					}
					return consume(ctx, m, bind("join custody", check))
				})
			})
		}
		capacity.Target = slices.Clone(capacity.Target)
		// Finish the read-only storage scope, including terminal observations and
		// joined cleanup, before any native preparation mutation.
		if checks.Inputs(ctx) != nil {
			reportClusterSSHPrejoinCheck(ctx, "input snapshot before target storage")
			return fail
		}
		checkCapacity := func(caller context.Context, packagesDone, joined bool) error {
			if checks.approvedPair && !joined {
				return check(caller)
			}
			selected := checks
			selected.packagesDone = packagesDone
			selected.joinedTarget = joined
			if storage(caller, value.payload, expected, capacity, selected) != nil {
				scope := "package and installation paths"
				if packagesDone {
					scope = "remaining installation paths"
				}
				if joined {
					scope = "joined storage and remaining installation paths"
					if checks.approvedPair {
						reportClusterSSHPrejoinCheck(caller, "registered Longhorn disk ownership")
						return fail
					}
				}
				reportClusterSSHPrejoinCheck(caller, "target filesystem capacity for "+scope)
				return fail
			}
			return check(caller)
		}
		if pairRecoveryOffset(value.payload) > 0 {
			ctx = context.WithValue(ctx, clusterSSHRecoveryCapacityKey{}, checkCapacity)
		} else if checkCapacity(ctx, false, false) != nil {
			return fail
		}
		if err := check(ctx); err != nil {
			reportClusterSSHPrejoinCheck(ctx, "ownership after storage qualification")
			return fail
		}
		nativeExpected := expected
		nativeExpected.PeerAddresses = slices.Clone(expected.PeerAddresses)
		if consume(ctx, inputs, artifacts, postgres, nativeExpected, checks) != nil || check(ctx) != nil || ctx.Err() != nil {
			reportClusterSSHPrejoinCheck(ctx, "native target handoff")
			cancel()
			return fail
		}
		return nil
	})
	if err != nil || !called.Load() || check(ctx) != nil || ctx.Err() != nil {
		return fail
	}
	return nil
}
