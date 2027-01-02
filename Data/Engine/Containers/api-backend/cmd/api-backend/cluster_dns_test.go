package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestClusterDNSReplicaFloor(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		replicas, status          int
		paused, different, reject bool
	}{
		{"singleton", 1, 200, false, false, false}, {"two", 2, 200, false, false, false}, {"larger", 4, 200, false, false, false},
		{"paused", 1, 200, true, false, true}, {"disabled", 0, 200, false, false, true}, {"foreign", 1, 200, false, true, true}, {"concurrent edit", 1, 409, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uid := newClusterUUID()
			count, patches := tc.replicas, 0
			label := "kube-dns"
			if tc.different {
				label = "other"
			}
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path != clusterDNSDeployment {
					t.Errorf("unexpected path %s", req.URL.Path)
					http.NotFound(w, req)
					return
				}
				if req.Method == http.MethodGet {
					labels := map[string]string{"k8s-app": label}
					_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]string{"name": "coredns", "namespace": "kube-system", "uid": uid, "resourceVersion": "31"},
						"spec": map[string]any{"replicas": count, "paused": tc.paused, "template": map[string]any{"metadata": map[string]any{"labels": labels}}, "selector": map[string]any{"matchLabels": labels}}})
					return
				}
				var got map[string]any
				want := map[string]any{"metadata": map[string]any{"uid": uid, "resourceVersion": "31"}, "spec": map[string]any{"replicas": float64(2)}}
				if req.Method != http.MethodPatch || req.Header.Get("Content-Type") != "application/merge-patch+json" || json.NewDecoder(req.Body).Decode(&got) != nil || !reflect.DeepEqual(got, want) {
					t.Error("unexpected DNS update", got)
				}
				patches++
				w.WriteHeader(tc.status)
				if tc.status == 200 {
					count = 2
				}
			}))
			defer server.Close()
			runner := &kubernetesClusterStepRunner{kube: &kubernetesAPIClient{baseURL: server.URL, httpClient: server.Client()}}
			err := runner.ensureClusterDNSReplicas(context.Background())
			if (err != nil) != tc.reject {
				t.Fatalf("unexpected error %v", err)
			}
			if err == nil {
				if err := runner.ensureClusterDNSReplicas(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			wantPatches := 0
			if tc.name == "singleton" || tc.name == "concurrent edit" {
				wantPatches = 1
			}
			if patches != wantPatches {
				t.Fatalf("patched %d times, want %d", patches, wantPatches)
			}
		})
	}
}
