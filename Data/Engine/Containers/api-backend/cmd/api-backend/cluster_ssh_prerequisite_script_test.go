package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"borealis/api-backend/internal/clusterbootstrap"
)

func TestJoiningPrerequisiteRequiresAuthenticatedExactReleaseAsset(t *testing.T) {
	const supported = "#!/bin/bash\ncase $1 in\n    --joining-host-prerequisites)\n      exit 0 ;;\nesac\n"
	for _, mode := range []string{"valid", "missing credential", "missing gate", "mutable", "moved tag", "other channel", "development", "duplicate script", "wrong digest", "old script", "asset cleanup failed"} {
		t.Run(mode, func(t *testing.T) {
			f := newBootstrapReleaseFixture(t)
			body := supported
			if mode == "old script" {
				body = strings.ReplaceAll(body, "--joining-host-prerequisites", "--old-option")
			}
			asset := f.release.Assets[0]
			asset.Name = clusterbootstrap.JoiningPrerequisiteAsset
			asset.Size, asset.Digest = int64(len(body)), bootstrapDigest(body)
			asset.BrowserDownloadURL = clusterbootstrap.AssetURL(f.expected, asset.Name)
			f.manifestReply = body
			ctx := context.WithValue(bootstrapContext(), clusterGitHubCredentialCheckKey{}, true)
			switch mode {
			case "missing credential":
				ctx = context.WithValue(ctx, clusterGitHubTokenContextKey{}, "")
			case "missing gate":
				ctx = bootstrapContext()
			case "mutable":
				no := false
				f.release.Immutable = &no
			case "moved tag":
				f.sha = strings.Repeat("c", 40)
			case "other channel":
				no := false
				f.release.Prerelease = &no
			case "development":
				f.expected.Development = "local"
			case "wrong digest":
				asset.Digest = bootstrapDigest("different")
			case "asset cleanup failed":
				previous := http.DefaultClient
				t.Cleanup(func() { http.DefaultClient = previous })
				http.DefaultClient = &http.Client{Transport: bootstrapRoundTripper(func(r *http.Request) (*http.Response, error) {
					res, err := http.DefaultTransport.RoundTrip(r)
					if err == nil && strings.HasSuffix(r.URL.Path, "/assets/1") {
						original := res.Body
						res.Body = bootstrapRedirectCleanupBody{original, func() error {
							_ = original.Close()
							return errors.New(bootstrapTestToken)
						}}
					}
					return res, err
				})}
			}
			f.release.Assets = []clusterBootstrapAsset{asset}
			if mode == "duplicate script" {
				f.release.Assets = append(f.release.Assets, asset)
			}
			script, err := fetchClusterJoiningPrerequisiteScript(ctx, f.expected)
			contents, _, valid := script.Contents()
			if mode == "valid" {
				if err != nil || !valid || contents != body {
					t.Fatalf("verified original asset unavailable: %v", err)
				}
			} else if err == nil || valid || strings.Contains(err.Error(), bootstrapTestToken) {
				t.Fatal("unverified artifact accepted or sensitive diagnostics exposed")
			}
		})
	}
}
