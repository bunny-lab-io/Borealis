package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestManagedFailoverQuorumUpgrade(t *testing.T) {
	for _, mode := range []string{"legacy", "current", "explicit false", "legacy override", "other owner", "missing peer", "changed version", "field pruned"} {
		t.Run(mode, func(t *testing.T) {
			uid := newClusterUUID()
			policy := map[string]any{"method": "any", "number": 1, "dataDurability": "required"}
			cluster := admissionCNPGFixture(uid, policy)
			meta := clusterSSHStorageMap(cluster, "metadata")
			meta["labels"] = map[string]any{"app.kubernetes.io/part-of": "borealis"}
			clusterSSHStorageMap(clusterSSHStorageMap(cluster, "spec"), "postgresql")["parameters"] = map[string]any{"synchronous_commit": "on"}
			clusterSSHStorageMap(cluster, "status")["targetPrimary"] = "borealis-postgres-1"
			switch mode {
			case "current":
				policy["failoverQuorum"] = true
			case "explicit false":
				policy["failoverQuorum"] = false
			case "legacy override":
				meta["annotations"] = map[string]any{"alpha.cnpg.io/failoverQuorum": "false"}
			case "other owner":
				delete(meta, "labels")
			}
			var patches atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != clusterSSHStoragePostgresPath {
					http.NotFound(w, r)
					return
				}
				switch r.Method {
				case http.MethodPatch:
					patches.Add(1)
					var body map[string]any
					if json.NewDecoder(r.Body).Decode(&body) != nil || !sourceJSONEqual(body, map[string]any{"metadata": map[string]any{"uid": uid, "resourceVersion": "42"}, "spec": map[string]any{"postgresql": map[string]any{"synchronous": map[string]any{"failoverQuorum": true}}}}) {
						t.Error("unfenced or excessive policy mutation")
						w.WriteHeader(400)
						return
					}
					if mode == "changed version" {
						w.WriteHeader(409)
						return
					}
					if mode != "field pruned" {
						policy["failoverQuorum"] = true
					}
				case http.MethodGet:
				default:
					t.Error("unexpected request")
					w.WriteHeader(400)
					return
				}
				_ = json.NewEncoder(w).Encode(cluster)
			}))
			defer server.Close()
			r := &kubernetesClusterStepRunner{kube: &kubernetesAPIClient{baseURL: server.URL, token: "test", httpClient: server.Client()}, namespace: "borealis"}
			r.admissionReplicationRead = func(context.Context) ([]clusterAutomaticRecoveryDatabaseRow, error) {
				rows := admissionReplicationFixture(true)
				if mode == "missing peer" {
					return rows[:1], nil
				}
				return rows, nil
			}
			err := r.upgradeFailoverQuorum(context.Background())
			ok := mode == "legacy" || mode == "current"
			if (err == nil) != ok {
				t.Fatalf("upgrade: %v", err)
			}
			if ok && r.upgradeFailoverQuorum(context.Background()) != nil {
				t.Fatal("failed to recognize prior upgrade")
			}
			want := int32(0)
			if mode == "legacy" || mode == "field pruned" || mode == "changed version" {
				want = 1
			}
			if patches.Load() != want {
				t.Fatalf("patches %d want %d", patches.Load(), want)
			}
		})
	}
}
