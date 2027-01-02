package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWorkerInventorySnapshotUsesAssignedSiteAndPod(t *testing.T) {
	t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "true")
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := newAgentJWTSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	auth := &authService{workerInventorySigner: signer}
	for _, mode := range []string{"current", "replaced site", "redirect"} {
		t.Run(mode, func(t *testing.T) {
			pod := newClusterUUID()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/agents" || r.Header.Get(internalTokenHeader) != "" {
					t.Error("unexpected inventory destination or credential")
					w.WriteHeader(403)
					return
				}
				fields := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
				if len(fields) != 3 {
					t.Error("missing inventory token")
					return
				}
				signature, err := base64.RawURLEncoding.DecodeString(fields[2])
				if err != nil || !ed25519.Verify(public, []byte(fields[0]+"."+fields[1]), signature) {
					t.Error("inventory signature")
					return
				}
				raw, err := base64.RawURLEncoding.DecodeString(fields[1])
				var claims map[string]any
				if err != nil || json.Unmarshal(raw, &claims) != nil || claims["aud"] != "borealis-worker-inventory" || claims["sub"] != "worker-1" || claims["site_id"] != float64(1) || claims["pod_uid"] != pod || coerceInt64(claims["exp"])-coerceInt64(claims["iat"]) != 10 {
					t.Error("inventory scope")
					return
				}
				if mode == "redirect" {
					http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
					return
				}
				site := 1
				if mode == "replaced site" {
					site = 2
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"worker_guid": "worker-1", "site_id": site, "agents": map[string]any{"a": map[string]any{"hostname": "fixture", "service_mode": "system"}}})
			}))
			defer server.Close()
			route := routeForTestWorker(t, server.URL)
			route.podUID = pod
			snapshot := fetchWorkerAgentSocketSnapshot(context.Background(), auth, route)
			if _, ok := snapshot.Hostnames["fixture"]; ok != (mode == "current") {
				t.Fatal("snapshot did not match current route")
			}
		})
	}
}
