package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

type clusterGitHubCredentialCheckKey struct{}

const clusterGitHubSettings = "Access Management → Credentials → GitHub API Token"
const clusterGitHubCredentialTimeout = 20 * time.Second

func clusterSSHReleaseContext(ctx context.Context, operators operatorStore, aegis authSecretService, paired bool) context.Context {
	ctx = clusterContextWithGitHubToken(ctx, operators, aegis)
	if paired {
		ctx = context.WithValue(ctx, clusterGitHubCredentialCheckKey{}, true)
	}
	return ctx
}

func clusterGitHubCredentialRequired(ctx context.Context) bool {
	required, _ := ctx.Value(clusterGitHubCredentialCheckKey{}).(bool)
	return required
}

// The returned context belongs only to an original-Engine GitHub read. Never
// pass it to the operation store, a worker, an SSH target or a later request.
func clusterCredentialCheckContext(ctx context.Context, auth *authService) (context.Context, error) {
	store, ok := auth.store.(githubTokenManagementStore)
	if !ok || auth.aegis == nil {
		return nil, fmt.Errorf("%w: GitHub credential storage is unavailable on the original Engine", errClusterUnavailable)
	}
	status, err := auth.aegis.status(ctx)
	configured, configuredKnown := status["configured"].(bool)
	locked, lockedKnown := status["locked"].(bool)
	if err != nil || !configuredKnown || !lockedKnown {
		return nil, fmt.Errorf("%w: could not verify the original Engine's Aegis status", errClusterUnavailable)
	}
	if !configured || locked {
		return nil, fmt.Errorf("%w: configure and unlock Aegis on the original Engine in %s", errClusterConflict, clusterGitHubSettings)
	}
	record, err := store.loadGithubToken(ctx, auth.aegis)
	if errors.Is(err, errAegisLocked) {
		return nil, fmt.Errorf("%w: unlock Aegis on the original Engine in %s", errClusterConflict, clusterGitHubSettings)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: the original Engine could not read its GitHub credential", errClusterUnavailable)
	}
	token := strings.TrimSpace(record.Token)
	if record.ResetRequired || token == "" {
		return nil, fmt.Errorf("%w: configure a GitHub API token on the original Engine in %s", errClusterConflict, clusterGitHubSettings)
	}
	ctx = context.WithValue(ctx, clusterGitHubTokenContextKey{}, token)
	return context.WithValue(ctx, clusterGitHubCredentialCheckKey{}, true), nil
}

// Classify only status and numeric headers. A remote response body or URL may
// contain sensitive data and must never appear in an approval response.
func checkClusterGitHubResponse(response *http.Response, asset bool) error {
	h := response.Header
	remaining, parseErr := strconv.Atoi(h.Get("X-RateLimit-Remaining"))
	switch {
	case response.StatusCode == http.StatusUnauthorized:
		return fmt.Errorf("%w: GitHub rejected the token. Replace it in %s", errClusterConflict, clusterGitHubSettings)
	case response.StatusCode >= 500:
		return fmt.Errorf("%w: GitHub is unavailable. Retry verification when service returns", errClusterUnavailable)
	case response.StatusCode == http.StatusTooManyRequests || (response.StatusCode == http.StatusForbidden && h.Get("Retry-After") != "") || (parseErr == nil && remaining == 0):
		retry := "Retry after the rate limit resets"
		if reset, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil && reset > 0 {
			retry = "Retry after " + time.Unix(reset, 0).UTC().Format(time.RFC3339)
		}
		return fmt.Errorf("%w: GitHub API quota is exhausted. %s", errClusterConflict, retry)
	case response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusNotFound:
		return fmt.Errorf("%w: GitHub denied access to the selected release or source. Check repository access in %s", errClusterConflict, clusterGitHubSettings)
	case response.StatusCode != http.StatusOK && !(asset && response.StatusCode == http.StatusFound && validClusterAssetRedirect(h.Get("Location"))):
		return fmt.Errorf("%w: GitHub did not confirm access to the selected release or source", errClusterUnavailable)
	}
	// Use the same authenticated quota criterion as the Credentials screen.
	limit, ok := githubRateLimitValue(h.Get("X-RateLimit-Limit")).(int)
	if !ok || limit < 5000 || parseErr != nil || remaining < 1 || remaining > limit {
		return fmt.Errorf("%w: GitHub did not confirm authenticated quota for the selected release. Check %s", errClusterConflict, clusterGitHubSettings)
	}
	return nil
}

func clusterGitHubAccessError(err error) error {
	if errors.Is(err, errClusterConflict) || errors.Is(err, errClusterUnavailable) {
		return err
	}
	return fmt.Errorf("%w: could not verify GitHub access to the selected release or source. Check GitHub availability and retry", errClusterUnavailable)
}

func writeClusterGitHubCredentialError(w http.ResponseWriter, err error) {
	status := http.StatusConflict
	if errors.Is(err, errClusterUnavailable) {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, map[string]any{"error": "cluster_github_credential_blocked", "message": err.Error()})
}

func verifyClusterGitHubCredential(ctx context.Context, auth *authService, release, sha string) error {
	return withClusterGitHubCredential(ctx, auth, func(credentialCtx context.Context) error {
		return verifyClusterGitHubSource(credentialCtx, release, sha)
	})
}

func withClusterGitHubCredential(ctx context.Context, auth *authService, verify func(context.Context) error) error {
	credentialCtx, err := clusterCredentialCheckContext(ctx, auth)
	if err != nil {
		return err
	}
	if err := verify(credentialCtx); err != nil {
		return err
	}
	// A local edit, reset or lock during the remote read invalidates its result.
	current, err := clusterCredentialCheckContext(ctx, auth)
	if err != nil {
		return err
	}
	if current.Value(clusterGitHubTokenContextKey{}) != credentialCtx.Value(clusterGitHubTokenContextKey{}) {
		return fmt.Errorf("%w: the GitHub API token changed during verification. Review the current credential and retry", errClusterConflict)
	}
	return nil
}

func verifyClusterConversionCredential(ctx context.Context, auth *authService, mutation clusterMutation) error {
	release, sha := cleanText(mutation.Payload["baseline_release"]), cleanText(mutation.Payload["baseline_sha"])
	if os.Getenv("BOREALIS_DEVELOPMENT_CATALOG_ENABLED") != "true" || !clusterDevelopmentReleaseRE.MatchString(release) {
		return verifyClusterGitHubCredential(ctx, auth, release, sha)
	}
	return withClusterGitHubCredential(ctx, auth, func(credentialCtx context.Context) error {
		tag, ancestor, err := initialDevelopmentAncestor(credentialCtx, sha, cleanText(mutation.Payload["k3s_version"]))
		if err != nil {
			if errors.Is(err, errClusterConflict) || errors.Is(err, errClusterUnavailable) {
				return err
			}
			return fmt.Errorf("%w: could not verify the installed development source's compatible immutable release ancestor", errClusterConflict)
		}
		mutation.Payload["development_ancestor_release"] = tag
		mutation.Payload["development_ancestor_sha"] = ancestor
		return nil
	})
}

func verifyClusterGitHubSource(ctx context.Context, release, sha string) error {
	if !validClusterBaselineRelease(release, sha) {
		return fmt.Errorf("%w: the selected Engine release identity is invalid", errClusterConflict)
	}
	if clusterReleaseChannel(release) == "development" {
		// Local artifacts have no GitHub release. Keep their existing provenance
		// checks and verify the credential's repository release access separately.
		var releases []json.RawMessage
		endpoint := fmt.Sprintf("%s/repos/%s/releases?per_page=1", clusterGitHubAPIBase(), clusterGitHubRepo())
		if err := clusterGitHubJSON(ctx, endpoint, &releases); err != nil {
			return clusterGitHubAccessError(err)
		}
		if releases == nil {
			return fmt.Errorf("%w: GitHub did not return its release catalog", errClusterUnavailable)
		}
		return nil
	}
	expected := clusterBaselineExpected(release, sha)
	published, tagSHA, err := fetchClusterPackagedRelease(ctx, expected)
	if err != nil {
		return clusterGitHubAccessError(err)
	}
	if err := validateClusterPackagedRelease(expected, published, tagSHA); err != nil {
		return fmt.Errorf("%w: GitHub publication does not match the installed immutable release", errClusterConflict)
	}
	assets, err := selectClusterPackagedAssets(expected, published, map[string]int64{clusterbootstrap.ManifestName: clusterbootstrap.MaxManifestBytes})
	if err != nil {
		return fmt.Errorf("%w: the selected release lacks a verified node bootstrap manifest", errClusterConflict)
	}
	// The authenticated first hop establishes access. There is no need to
	// follow a signed CDN URL or download any release artifact here.
	response, err := openClusterAssetFirstHop(ctx, assets[clusterbootstrap.ManifestName].URL)
	if err != nil {
		return clusterGitHubAccessError(err)
	}
	defer response.Body.Close()
	return checkClusterGitHubResponse(response, true)
}
