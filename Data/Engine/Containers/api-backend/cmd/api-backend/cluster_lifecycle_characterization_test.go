package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Compare the key guard itself with the deployed dispatch predicate. Keep
// evidence of the no-VIP gap without requiring it to remain in a future build.
func TestClusterRestoreIdentityAcrossEdgeModes(t *testing.T) {
	root := t.TempDir()
	t.Setenv("BOREALIS_WIREGUARD_KEY_ROOT", root)
	t.Setenv("BOREALIS_ENGINE_NODE_NAME", "engine-1")
	files := map[string]engineBackupFile{}
	for _, part := range []string{"private", "public"} {
		content := []byte("fixture-" + part)
		if err := os.WriteFile(filepath.Join(root, "server_"+part+".key"), content, 0600); err != nil {
			t.Fatal(err)
		}
		files["wireguard_server_"+part+"_key"] = engineBackupFile{ContentB64: base64.StdEncoding.EncodeToString(content)}
	}
	for _, vip := range []string{"", "10.0.0.21"} {
		t.Setenv("BOREALIS_CLUSTER_EDGE_VIP", vip)
		if err := verifyProjectedWireGuardKeys(files, engineBackupFileSpecMap()); err != nil {
			t.Fatal(err)
		}
		if staged, err := stageInitialRestore(files); err != nil || len(staged) > 0 {
			cleanupEngineBackupStagedFiles(staged)
			t.Fatal("replacement staged a projected key", err)
		}
		for _, name := range []string{"wireguard_server_private_key", "wireguard_server_public_key"} {
			previous := files[name]
			files[name] = engineBackupFile{ContentB64: base64.StdEncoding.EncodeToString([]byte("different"))}
			if verifyProjectedWireGuardKeys(files, engineBackupFileSpecMap()) == nil {
				t.Fatal("identity mismatch accepted by projection guard")
			}
			if staged, err := stageInitialRestore(files); err == nil || len(staged) > 0 {
				cleanupEngineBackupStagedFiles(staged)
				t.Fatal("replacement accepted mismatched projected key")
			}
			staged, err := stageEngineBackupFiles(files)
			cleanupEngineBackupStagedFiles(staged)
			if (vip != "" || clusterWireGuardEnabled()) && (err == nil || len(staged) != 0) {
				t.Fatal("mismatched projected keys reached staging")
			}
			t.Logf("vip_present=%t projected=%t mismatch_rejected=%t staged=%d", vip != "", clusterWireGuardEnabled(), err != nil, len(staged))
			files[name] = previous
		}
	}
}

// CNPG 1.30 maps spec.backupOwnerReference=cluster to the Cluster.
// The parent schedule label is independent of that owner reference.
// All traffic, including the historical selector control, terminates in this fake.
func TestClusterDailyBackupOwnershipReplay(t *testing.T) {
	const schedule = "borealis-postgres-daily"
	const cluster = "borealis-postgres"
	const path = "/apis/postgresql.cnpg.io/v1/namespaces/borealis/backups"
	for _, owner := range []string{"Cluster", "ScheduledBackup"} {
		t.Run(owner, func(t *testing.T) {
			ownerName := cluster
			if owner == "ScheduledBackup" {
				ownerName = schedule
			}
			var items []map[string]any
			for i := 15; i >= 1; i-- {
				items = append(items, map[string]any{
					"metadata": map[string]any{
						"name": fmt.Sprintf("daily-%02d", i), "namespace": "borealis", "uid": newClusterUUID(), "resourceVersion": fmt.Sprint(i),
						"labels":            map[string]string{"cnpg.io/scheduled-backup": schedule, "cnpg.io/cluster": cluster},
						"creationTimestamp": fmt.Sprintf("2026-12-%02dT02:15:00Z", i),
						"ownerReferences":   []map[string]any{{"apiVersion": "postgresql.cnpg.io/v1", "kind": owner, "name": ownerName, "uid": "owner-uid"}},
					},
					"spec":   map[string]any{"method": "volumeSnapshot", "cluster": map[string]string{"name": cluster}},
					"status": map[string]any{"phase": "completed"},
				})
			}
			for _, extra := range []string{"manual", "pre-change", "unsettled"} {
				meta := map[string]any{"name": extra, "creationTimestamp": "2026-11-01T00:00:00Z"}
				phase := "completed"
				if extra == "unsettled" {
					meta["ownerReferences"] = items[0]["metadata"].(map[string]any)["ownerReferences"]
					phase = "running"
				}
				items = append(items, map[string]any{"metadata": meta, "status": map[string]any{"phase": phase}})
			}
			var mu sync.Mutex
			var selected []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == "GET" && r.URL.Path == path:
					_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
				case r.Method == "DELETE" && strings.HasPrefix(r.URL.Path, path+"/"):
					mu.Lock()
					selected = append(selected, strings.TrimPrefix(r.URL.Path, path+"/"))
					mu.Unlock()
					_, _ = w.Write([]byte("{}"))
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(400)
				}
			}))
			defer server.Close()
			r := kubernetesClusterStepRunner{namespace: "borealis", kube: &kubernetesAPIClient{baseURL: server.URL, httpClient: server.Client()}}
			if err := r.pruneDailyCNPGBackups(context.Background(), 14); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			t.Logf("owner=%s completed=15 retention=14 requested=%v", owner, selected)
			if len(selected) > 1 || (len(selected) == 1 && selected[0] != "daily-01") {
				t.Fatalf("unsafe selection %v", selected)
			}
			if owner == "ScheduledBackup" && len(selected) != 1 {
				t.Fatal("positive selector control missed oldest eligible row")
			}
		})
	}
}
