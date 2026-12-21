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
	for _, mode := range []string{"legacy", "current", "explicit false", "legacy override", "other owner", "missing peer", "changed version", "field pruned", "old instance", "missing instance", "foreign instance"} {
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
				if r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/borealis/pods" && r.URL.Query().Get("labelSelector") == "cnpg.io/cluster=borealis-postgres" {
					var pods []any
					for _, name := range []string{"borealis-postgres-1", "borealis-postgres-2", "borealis-postgres-3"} {
						bootstrap := sshPostgresBootstrapFixture()
						owner := uid
						if len(pods) == 2 {
							switch mode {
							case "missing instance":
								continue
							case "foreign instance":
								owner = newClusterUUID()
							case "old instance":
								bootstrap.Configured = "ghcr.io/cloudnative-pg/cloudnative-pg:1.30.0"
							}
						}
						init := map[string]any{"name": "bootstrap-controller", "image": bootstrap.Configured}
						done := map[string]any{"name": "bootstrap-controller", "image": bootstrap.Configured, "imageID": bootstrap.Resolved, "state": map[string]any{"terminated": map[string]any{"reason": "Completed", "exitCode": 0}}}
						ref := map[string]any{"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster", "name": "borealis-postgres", "controller": true, "uid": owner}
						pods = append(pods, map[string]any{"metadata": map[string]any{"name": name, "ownerReferences": []any{ref}}, "spec": map[string]any{"initContainers": []any{init}}, "status": map[string]any{"initContainerStatuses": []any{done}}})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"items": pods})
					return
				}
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

// Replay the observed 1.30.0 reload failure. Kubernetes reported three Ready
// instances and the desired policy, but neither sender could acknowledge WAL.
func TestFailoverQuorumAdmissionWaitsForEffectiveReload(t *testing.T) {
	cluster := admissionCNPGFixture(newClusterUUID(), requiredCNPGSynchronousPolicy())
	rows := admissionReplicationFixture(true)
	for i := range rows {
		rows[i].Sync.String = "async"
		rows[i].Standbys.String = ""
	}
	r := &kubernetesClusterStepRunner{admissionReplicationRead: func(context.Context) ([]clusterAutomaticRecoveryDatabaseRow, error) { return rows, nil }}
	if err := r.verifyThreeMemberReplication(context.Background(), cluster); err == nil {
		t.Fatal("desired quorum configuration substituted for actual synchronous replication")
	}
	rows = admissionReplicationFixture(true)
	if err := r.verifyThreeMemberReplication(context.Background(), cluster); err != nil {
		t.Fatalf("fresh WAL evidence did not unblock verification: %v", err)
	}
}
