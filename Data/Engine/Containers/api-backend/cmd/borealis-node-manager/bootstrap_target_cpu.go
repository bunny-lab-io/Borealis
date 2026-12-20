package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
)

// Fresh publication must bind the approved sizing to the actual target.
// Later actions validate the bound plan, including its K3s argument digest.
// A journal inspection must be possible even when discovery is unavailable.
func verifyBootstrapTargetCPU(ctx context.Context, expected clusterbootstrap.PreparationExpected, action string,
	read func(context.Context, string, func(context.Context) error) (clusterbootstrap.PreparationTargetCPU, error)) error {
	if ctx.Err() != nil || expected.Validate() != nil {
		return errBootstrapSource
	}
	if action != "stage_source" {
		return nil
	}
	if expected.TargetCPU == nil || read == nil {
		return errBootstrapSource
	}
	actual, err := read(ctx, expected.K3sVersion, func(ctx context.Context) error { return ctx.Err() })
	if err != nil || ctx.Err() != nil || actual != *expected.TargetCPU || actual.Validate(expected.K3sVersion) != nil {
		return errBootstrapSource
	}
	return nil
}
