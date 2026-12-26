package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestClusterSSHRecoveryDiskCapacity(t *testing.T) {
	f := newSSHStorageFixture(t, false)
	req := sshStorageSnapshotFixture(t, f.a).Requirements
	const uuid = "61b520e7-5253-44d9-802c-8e70c71434ae"
	for _, mode := range []string{"matching", "foreign disk", "changed filesystem", "reserved bytes", "low space", "replica", "backing image", "wrong node", "missing schedule"} {
		t.Run(mode, func(t *testing.T) {
			e := sshCapacityEvidence()
			path := req.Policy.DefaultPath
			e.Paths[1].Ancestor = path
			e.RecoveryDiskUUID = uuid
			approved := clusterSSHTargetStorageCapacity{TargetID: "target", StoragePath: path, Fits: true, Budgets: []clusterSSHStorageBudget{{Filesystem: "root", Fits: true}}}
			n := sshStorageObject("longhorn.io/v1beta2", "Node", "longhorn-system", "engine-02")
			d := map[string]any{"path": path + "/", "diskType": "filesystem", "allowScheduling": true, "evictionRequested": false, "storageReserved": json.Number("0")}
			s := map[string]any{"diskPath": path + "/", "diskName": "disk", "diskType": "filesystem", "diskUUID": uuid, "conditions": []any{map[string]any{"type": "Ready", "status": "True"}, map[string]any{"type": "Schedulable", "status": "True"}}, "storageMaximum": json.Number("128849018880"), "storageAvailable": json.Number("96636764160"), "storageScheduled": json.Number("0"), "scheduledReplica": map[string]any{}, "scheduledBackingImage": map[string]any{}}
			n["spec"] = map[string]any{"allowScheduling": true, "evictionRequested": false, "disks": map[string]any{"disk": d}}
			n["status"] = map[string]any{"diskStatus": map[string]any{"disk": s}}
			node := "engine-02"
			switch mode {
			case "foreign disk":
				e.RecoveryDiskUUID = "481fecb4-2714-4c91-a86c-0a715dac3102"
			case "changed filesystem":
				approved.Budgets[0].Filesystem = "other"
			case "reserved bytes":
				d["storageReserved"] = json.Number("128849018879")
			case "low space":
				s["storageAvailable"] = json.Number("100")
			case "replica":
				s["scheduledReplica"] = map[string]any{"r": 1}
			case "backing image":
				s["scheduledBackingImage"] = map[string]any{"b": 1}
			case "missing schedule":
				delete(s, "storageScheduled")
			case "wrong node":
				node = "engine-03"
			}
			disk, err := clusterSSHRegisteredDisk(n, node, uuid, "target", clusterSSHStorageText(clusterSSHStorageMap(n, "metadata"), "uid"), path, approved)
			fits := false
			if err == nil {
				budgets, err := calculateClusterSSHStorageForDisk(req, e, []clusterSSHFilesystemDemand{{Path: "/opt/Borealis", Bytes: 8 << 30}}, disk)
				fits = err == nil && len(budgets) == 1 && budgets[0].Fits
			}
			if fits != (mode == "matching") {
				t.Fatalf("unexpected fit %t, inventory error %v", fits, err)
			}
		})
	}
}

func TestClusterSSHDelayedJoinJobCreate(t *testing.T) {
	calls := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != "POST" || r.URL.Path != "/apis/batch/v1/namespaces/borealis/jobs" {
			t.Error("unexpected request")
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(6500 * time.Millisecond):
		}
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"metadata":{"name":"fixture"}}`))
	}))
	defer srv.Close()
	c := kubernetesAPIClient{baseURL: srv.URL, httpClient: srv.Client()}
	var job map[string]any
	if err := c.createClusterSSHJoinSourceJob(context.Background(), map[string]any{}, &job); err != nil || nestedMap(job, "metadata")["name"] != "fixture" {
		t.Fatal("lost delayed create acknowledgement", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if c.createClusterSSHJoinSourceJob(ctx, map[string]any{}, &job) == nil || calls != 1 {
		t.Fatal("cancellation or single POST lost")
	}
}
