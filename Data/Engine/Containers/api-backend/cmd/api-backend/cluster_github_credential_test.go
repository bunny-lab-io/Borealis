package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type clusterCredentialTestStore struct {
	*clusterTestStore
	githubTokenManagementStore
}

func setClusterTestCredential(auth *authService, store *clusterTestStore) *fakeOperatorStore {
	tokens := &fakeOperatorStore{githubTokenRecord: githubTokenRecord{Token: bootstrapTestToken}}
	auth.store = &clusterCredentialTestStore{store, tokens}
	auth.aegis = &authLoginTestAegis{unlockedCipher: "fixture"}
	return tokens
}

func TestClusterEnableGitHubCredential(t *testing.T) {
	t.Setenv("BOREALIS_DEPLOYMENT_PROFILE", "Enterprise Clustered")
	t.Setenv("BOREALIS_DEPLOYMENT_PROFILE_RANK", "2")
	t.Setenv("BOREALIS_DEPLOYMENT_HOST_VCPU", "16")
	t.Setenv("BOREALIS_DEPLOYMENT_HOST_MEMORY_MIB", "44690")
	t.Setenv("BOREALIS_K3S_PROBE_CONFORMANCE", "passed")
	t.Setenv("BOREALIS_K3S_VERSION", "v1.36.3+k3s1")
	t.Setenv("BOREALIS_ENGINE_NODE_NAME", "engine-1")
	t.Setenv("BOREALIS_ENGINE_MANAGEMENT_IP", "10.20.30.12")
	sha := strings.Repeat("a", 40)
	tag := "2026.12.1-rc.8"
	t.Setenv("BOREALIS_ENGINE_RELEASE_VERSION", tag)
	t.Setenv("BOREALIS_ENGINE_SOURCE_SHA", sha)
	for _, tc := range []struct {
		name      string
		status    int
		message   string
		wantReads int
	}{
		{"accepted", 202, "", 3}, {"missing", 409, "configure a GitHub API token", 0},
		{"locked", 409, "unlock Aegis", 0}, {"reset", 409, "configure a GitHub API token", 0},
		{"revoked", 409, "GitHub rejected the token", 1}, {"denied release", 409, "denied access", 1},
		{"service down", 503, "GitHub is unavailable", 1}, {"anonymous", 409, "authenticated quota", 1},
		{"exhausted", 409, "2030-01-01T00:00:00Z", 1}, {"denied asset", 409, "denied access", 3},
		{"asset quota exhausted", 409, "quota is exhausted", 3}, {"wrong tag sha", 409, "does not match", 2},
		{"unsafe redirect", 503, "did not confirm", 3}, {"approved redirect", 202, "", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &clusterTestStore{profile: operatorProfile{Username: "operator", Role: "Admin"}}
			auth, token := clusterTestAuth(t, store)
			tokens := setClusterTestCredential(auth, store)
			switch tc.name {
			case "missing":
				tokens.githubTokenRecord.Token = ""
			case "locked":
				auth.aegis = &authLoginTestAegis{}
			case "reset":
				tokens.githubTokenRecord.ResetRequired = true
			}
			reads := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reads++
				if r.Header.Get("Authorization") != "Bearer "+bootstrapTestToken {
					t.Error("authenticated GitHub read required")
				}
				w.Header().Set("X-RateLimit-Limit", "5000")
				w.Header().Set("X-RateLimit-Remaining", "4999")
				if tc.name == "anonymous" {
					w.Header().Set("X-RateLimit-Limit", "60")
					w.Header().Set("X-RateLimit-Remaining", "59")
				}
				if tc.name == "exhausted" || (reads == 3 && tc.name == "asset quota exhausted") {
					w.Header().Set("X-RateLimit-Remaining", "0")
					w.Header().Set("X-RateLimit-Reset", "1893456000")
				}
				switch {
				case tc.name == "revoked":
					http.Error(w, bootstrapTestToken, 401)
				case tc.name == "service down":
					http.Error(w, bootstrapTestToken, 503)
				case tc.name == "denied release":
					http.Error(w, bootstrapTestToken, 404)
				case strings.HasSuffix(r.URL.Path, "/releases/tags/"+tag):
					expected := clusterBaselineExpected(tag, sha)
					asset := clusterBootstrapAsset{ID: 1, Name: clusterbootstrap.ManifestName, State: "uploaded", Size: 2, Digest: bootstrapDigest("{}"), URL: clusterPackagedAssetAPIURL(1), BrowserDownloadURL: clusterbootstrap.AssetURL(expected, clusterbootstrap.ManifestName)}
					json.NewEncoder(w).Encode(map[string]any{"tag_name": tag, "draft": false, "prerelease": true, "immutable": true, "published_at": "2026-12-09T00:00:00Z", "assets": []clusterBootstrapAsset{asset}})
				case strings.HasSuffix(r.URL.Path, "/git/ref/tags/"+tag):
					refSHA := sha
					if tc.name == "wrong tag sha" {
						refSHA = strings.Repeat("b", 40)
					}
					json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"type": "commit", "sha": refSHA}})
				case strings.HasSuffix(r.URL.Path, "/releases/assets/1"):
					switch tc.name {
					case "denied asset":
						http.Error(w, bootstrapTestToken, 403)
					case "unsafe redirect":
						http.Redirect(w, r, "https://untrusted.invalid/"+bootstrapTestToken, 302)
					case "approved redirect":
						http.Redirect(w, r, "https://release-assets.githubusercontent.com/github-production-release-asset/123?sig=fixture", 302)
					default:
						w.Write([]byte("{}"))
					}
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			t.Setenv("BOREALIS_GITHUB_API_BASE_URL", server.URL)
			mux := http.NewServeMux()
			registerServerClusterRoutes(mux, auth)
			recorder := httptest.NewRecorder()
			mux.ServeHTTP(recorder, clusterTestRequest(t, http.MethodPost, "/api/server/cluster/enable", `{"cluster_vip":"10.20.30.10"}`, token))
			queued := store.mutation.Kind == "cluster_enable"
			if recorder.Code != tc.status || !strings.Contains(recorder.Body.String(), tc.message) || (recorder.Code == 202) != queued || reads != tc.wantReads {
				t.Fatalf("status %d reads %d queued %t response %s", recorder.Code, reads, queued, recorder.Body.String())
			}
			if strings.Contains(recorder.Body.String(), bootstrapTestToken) || strings.Contains(marshalClusterJSON(store.mutation.Payload), bootstrapTestToken) {
				t.Fatal("GitHub credential escaped approval boundary")
			}
			if tc.name == "accepted" {
				tokens.githubTokenRecord.Token = ""
				if err := verifyClusterGitHubCredential(context.Background(), auth, tag, sha); err == nil || reads != tc.wantReads {
					t.Fatal("conversion approval reused after credential removal")
				}
			}
		})
	}
}

func TestClusterPairReleaseRequiresTokenBeforeNetwork(t *testing.T) {
	called := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.Write([]byte(`{}`))
	}))
	defer server.Close()
	t.Setenv("BOREALIS_GITHUB_API_BASE_URL", server.URL)
	ctx := clusterSSHReleaseContext(context.Background(), &fakeOperatorStore{}, &authLoginTestAegis{}, true)
	if err := clusterGitHubJSON(ctx, server.URL+"/repos/example/engine/releases", &map[string]any{}); err == nil {
		t.Fatal("anonymous pair publication read allowed")
	}
	if response, err := openClusterAssetFirstHop(ctx, clusterPackagedAssetAPIURL(1)); err == nil {
		response.Body.Close()
		t.Fatal("anonymous pair asset read allowed")
	}
	if called {
		t.Fatal("unauthenticated pair release request left the Engine")
	}
}

func TestClusterGitHubCredentialReplacedDuringVerification(t *testing.T) {
	testStore := &clusterTestStore{}
	auth, _ := clusterTestAuth(t, testStore)
	tokens := setClusterTestCredential(auth, testStore)
	err := withClusterGitHubCredential(context.Background(), auth, func(context.Context) error {
		tokens.githubTokenRecord.Token = "replaced-test-token"
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "changed during verification") || strings.Contains(err.Error(), tokens.githubTokenRecord.Token) {
		t.Fatal("accepted or disclosed a credential replaced during verification")
	}
}
