package main

import (
	"context"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Only the native host supplies the command implementation. Its trusted
// caller binds the release and the current authorized operation. The
// controller can select a role but cannot submit a manifest or command.
func initialWorkloadExecutor(resolve func(context.Context, clusterbootstrap.InitialWorkload) (clusterbootstrap.InitialRecipe, error),
	observe func(context.Context, clusterbootstrap.InitialRecipe) (bool, bool, error)) clusterbootstrap.InitialWorkloadExecutor {
	return clusterbootstrap.InitialWorkloadExecutor{Resolve: resolve, Observe: observe, Command: runPreparedAdmissionInput}
}
