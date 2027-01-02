package main

import (
	"context"
	"errors"
	"slices"
	"sync"

	"borealis/api-backend/internal/clusterbootstrap"
	"borealis/api-backend/internal/engineidentity"
)

type clusterSSHPrejoinTargetScope func(context.Context, int, func(context.Context, clusterbootstrap.PreparationExpected, clusterSSHPrejoinNativeTarget) error) error

// A sibling error stops new exchanges. It must not tear down another
// target's in-flight journal transaction. Parent cancellation, authority
// checks and native deadlines still apply throughout that transaction.
type clusterSSHPeerStopKey struct{}

func clusterSSHPeerStopped(ctx context.Context) bool {
	stop, _ := ctx.Value(clusterSSHPeerStopKey{}).(<-chan struct{})
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

type clusterSSHInstallPhase int

const (
	installAllSteps clusterSSHInstallPhase = iota
	prepareBeforeJoin
	joinDrainedServer
	finishJoinedServer
)

// Hold each target's verified installation inputs once. The native journal
// verifies the configured prefix before starting a server and actual membership
// before returning from that join. Do no archive acquisition or image activation
// between the two membership changes.
func dispatchClusterSSHPrejoinCohort(ctx context.Context, claims []clusterSSHNetworkTargetClaim, baseline clusterbootstrap.Expected,
	source engineidentity.Binding, scope clusterSSHPrejoinTargetScope, current func(context.Context) error) ([]clusterSSHPrejoinDispatchResult, error) {
	fail := clusterbootstrap.ErrSessionAuthority
	if ctx.Err() != nil || len(claims) < 1 || len(claims) > 2 || baseline.Validate() != nil || scope == nil || current == nil {
		return nil, fail
	}
	for i, claim := range claims {
		if !validClusterSSHPreparationLease(claim.Lease) || i > 0 && claim.Lease.TargetID == claims[0].Lease.TargetID {
			return nil, fail
		}
	}
	targets := make([]clusterSSHPrejoinNativeTarget, len(claims))
	targetContexts := make([]context.Context, len(claims))
	results := make([]clusterSSHPrejoinDispatchResult, len(claims))
	var open func(context.Context, int) error
	open = func(ctx context.Context, i int) error {
		if i == len(targets) {
			peerStop, signalFailure := context.WithCancel(ctx)
			defer signalFailure()
			run := func(parent context.Context, i int, phase clusterSSHInstallPhase) error {
				if parent.Err() != nil || current(parent) != nil {
					return fail
				}
				phaseCtx, cancel := context.WithCancel(targetContexts[i])
				defer cancel()
				if phase == prepareBeforeJoin {
					phaseCtx = context.WithValue(phaseCtx, clusterSSHPeerStopKey{}, peerStop.Done())
				}
				stop := context.AfterFunc(parent, cancel)
				defer stop()
				target := targets[i]
				var receipt clusterbootstrap.PrejoinPreparationReceipt
				if err := target.current(phaseCtx); err != nil {
					return err
				}
				if err := target.run(phaseCtx, phase, &receipt); err != nil {
					return err
				}
				if err := parent.Err(); err != nil {
					return err
				}
				if phase == finishJoinedServer {
					if receipt.Validate(results[i].Expected, source) != nil {
						return fail
					}
					results[i].Receipt = receipt
				}
				return nil
			}
			// Only independent, application-drained host preparation overlaps.
			// The two owned scopes have separate journals and scratch; immutable
			// archive streaming retains its existing exclusive producer lock.
			var workers sync.WaitGroup
			errs := make([]error, len(targets))
			for i := range targets {
				workers.Go(func() {
					errs[i] = run(ctx, i, prepareBeforeJoin)
					if errs[i] != nil {
						signalFailure()
					}
				})
			}
			workers.Wait()
			if err := errors.Join(errs...); err != nil {
				return err
			}
			for _, phase := range []clusterSSHInstallPhase{joinDrainedServer, finishJoinedServer} {
				for i := range targets {
					if err := run(ctx, i, phase); err != nil {
						return err
					}
				}
			}
			return current(ctx)
		}
		called, completed := false, false
		err := scope(ctx, i, func(ctx context.Context, expected clusterbootstrap.PreparationExpected, target clusterSSHPrejoinNativeTarget) error {
			lease := claims[i].Lease
			if called || target.run == nil || target.current == nil || expected.Validate() != nil || expected.Source != baseline ||
				expected.Target.OperationID != lease.OperationID || expected.Target.TargetID != lease.TargetID || expected.Target.Generation != lease.Generation ||
				expected.Target.HolderID != lease.Holder || expected.Target.OperationAttempt != lease.OperationAttempt || current(ctx) != nil {
				return fail
			}
			called = true
			expected.PeerAddresses = slices.Clone(expected.PeerAddresses)
			results[i].Expected = expected
			targets[i] = target
			targetContexts[i] = ctx
			err := open(ctx, i+1)
			completed = err == nil
			return err
		})
		if err != nil {
			return err
		}
		if !completed || ctx.Err() != nil {
			return fail
		}
		return nil
	}
	if err := open(ctx, 0); err != nil {
		return nil, err
	}
	return results, nil
}
