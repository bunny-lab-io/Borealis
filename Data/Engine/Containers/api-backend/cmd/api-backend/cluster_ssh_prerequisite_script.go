package main

import (
	"context"
	"errors"

	"borealis/api-backend/internal/clusterbootstrap"
)

func fetchClusterJoiningPrerequisiteScript(ctx context.Context, expected clusterbootstrap.Expected) (*clusterbootstrap.JoiningPrerequisiteScript, error) {
	if token, _ := ctx.Value(clusterGitHubTokenContextKey{}).(string); token == "" || !clusterGitHubCredentialRequired(ctx) {
		return nil, errClusterSSHCredentials
	}
	if expected.Development != "" {
		return nil, errors.New("joining prerequisite action requires the original Engine's published release")
	}
	const name = clusterbootstrap.JoiningPrerequisiteAsset
	assets, err := resolveClusterPackagedAssets(ctx, expected, map[string]int64{name: clusterbootstrap.MaxJoiningPrerequisiteBytes})
	if err != nil {
		return nil, err
	}
	asset := assets[name]
	response, err := openClusterAssetFirstHop(ctx, asset.URL)
	if err != nil {
		return nil, clusterGitHubAccessError(err)
	}
	if err := checkClusterGitHubResponse(response, true); err != nil {
		_ = response.Body.Close()
		return nil, err
	}
	response, err = finishClusterPackagedAssetDownload(ctx, response, asset)
	if err != nil {
		return nil, err
	}
	script, readErr := clusterbootstrap.ReadJoiningPrerequisiteScript(response.Body, expected, asset.Size, asset.Digest)
	closeErr := response.Body.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil || ctx.Err() != nil {
		return nil, errors.New("joining prerequisite asset acquisition did not complete")
	}
	return script, nil
}
