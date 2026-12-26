package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func restoreFixture(service, node, marker string) map[string]any {
	labels := map[string]any{"app.kubernetes.io/part-of": "borealis", "app.kubernetes.io/managed-by": "Engine.sh", "borealis.io/engine-node": node, "borealis.io/service-key": service, "borealis.io/node-workload": "true", "borealis.io/traffic-state": "active", "borealis.io/update-candidate": "false"}
	return map[string]any{
		"metadata": map[string]any{"name": nodeWorkloadDeploymentName(service, node), "labels": labels, "uid": "managed", "resourceVersion": "41", "generation": 3},
		"spec":     map[string]any{"replicas": 1, "template": map[string]any{"metadata": map[string]any{"labels": labels, "annotations": map[string]any{restoreAnnotation: marker}}}},
		"status":   map[string]any{"observedGeneration": 3, "replicas": 1, "availableReplicas": 1, "readyReplicas": 1, "updatedReplicas": 1}}
}

func TestRestoreRefreshServingOnly(t *testing.T) {
	const service = "api-backend"
	const node = "borealis-node-01"
	for _, change := range []string{"idle", "removed", "candidate", "wrong node", "wrong service", "terminating"} {
		obj := restoreFixture(service, node, "")
		meta := obj["metadata"].(map[string]any)
		labels := meta["labels"].(map[string]any)
		switch change {
		case "idle":
			obj["spec"].(map[string]any)["replicas"] = 0
		case "removed":
			labels["borealis.io/traffic-state"] = "withdrawn"
		case "candidate":
			labels["borealis.io/update-candidate"] = "true"
		case "wrong node":
			labels["borealis.io/engine-node"] = "borealis-node-02"
		case "wrong service":
			labels["borealis.io/service-key"] = "webui-frontend"
		case "terminating":
			meta["deletionTimestamp"] = "now"
		}
		if _, _, err := restoreDeployment(obj, service, node); err == nil {
			t.Fatal(change)
		}
	}
	nodes := []clusterControllerNode{}
	members := map[string]any{}
	op := clusterControllerOperation{Kind: restoreRefreshKind, Payload: map[string]any{"members": members, "files_ready": true}}
	for _, name := range []string{node, "borealis-node-02", "borealis-node-03"} {
		id := newClusterUUID()
		members[id] = name
		nodes = append(nodes, clusterControllerNode{ID: id, Name: name, ApplicationState: "active"})
		steps, err := clusterOperationSteps(op, nodes)
		if len(nodes) == 2 {
			if err == nil {
				t.Fatal("transitional membership accepted")
			}
			continue
		}
		if err != nil || len(steps) != 1+4*len(nodes) {
			t.Fatal(steps, err)
		}
	}
	nodes[2].Name = "replacement"
	if _, err := restoreSteps(op, nodes); err == nil {
		t.Fatal("replacement accepted")
	}
}

func TestRestoreRefreshPostgres(t *testing.T) {
	store, ctx, _, _ := clusterAdmissionFixture(t)
	c := &clusterController{store: store, holder: newClusterUUID(), now: time.Now}
	if ok, err := c.acquireLease(ctx); !ok || err != nil {
		t.Fatal(ok, err)
	}
	defer store.db.ExecContext(ctx, "DELETE FROM engine.cluster_application_leases WHERE holder=$1", c.holder)
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	id, err := reserveRestoreRefresh(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := c.claimOperation(ctx); ok || err != nil {
		t.Fatal("claimed before file publication", err)
	}
	if err := store.publishRestoreRefresh(ctx, id); err != nil {
		t.Fatal(err)
	}
	op, ok, err := c.claimOperation(ctx)
	if !ok || err != nil || op.ID != id {
		t.Fatal(op, err)
	}
	nodes, err := c.activeNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	steps, err := restoreSteps(op, nodes)
	if err != nil {
		t.Fatal(err)
	}
	var patches atomic.Int32
	markers := map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const prefix = "/apis/apps/v1/namespaces/borealis/deployments/"
		path := r.URL.Path
		name := strings.TrimPrefix(path, prefix)
		service := strings.TrimSuffix(name, "-"+nodes[0].Name)
		if !strings.HasPrefix(path, prefix) || !textInSet(service, restoreServices()...) || name != nodeWorkloadDeploymentName(service, nodes[0].Name) {
			t.Error("wrong target", path)
			w.WriteHeader(404)
			return
		}
		if r.Method == "PATCH" {
			var patch map[string]any
			if json.NewDecoder(r.Body).Decode(&patch) != nil {
				t.Error("patch decode")
			}
			meta := nestedMap(patch, "metadata")
			annotations := nestedMap(nestedMap(nestedMap(nestedMap(patch, "spec"), "template"), "metadata"), "annotations")
			if meta["uid"] != "managed" || meta["resourceVersion"] != "41" || annotations[restoreAnnotation] != id || markers[name] != "" {
				t.Error("unsafe or duplicate mutation")
			}
			patches.Add(1)
			markers[name] = id
			if service == "wireguard-tunnel" {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
		}
		writeJSON(w, 200, restoreFixture(service, nodes[0].Name, markers[name]))
	}))
	defer server.Close()
	r := &kubernetesClusterStepRunner{db: store.db, kube: &kubernetesAPIClient{baseURL: server.URL, httpClient: server.Client()}, namespace: "borealis"}
	for _, step := range steps[1:] {
		if err := c.advanceOperation(ctx, op, step.Name); err != nil {
			t.Fatal(err)
		}
		op.CurrentStep = step.Name
		r.controllerHolder = "stale"
		if err := r.Run(ctx, op, step, nodes); !errors.Is(err, errClusterControllerLeaseLost) {
			t.Fatal("stale holder", err)
		}
		r.controllerHolder = c.holder
		for i := 0; i < 2; i++ {
			if err := r.Run(ctx, op, step, nodes); err != nil {
				t.Fatal(err)
			}
		}
	}
	if patches.Load() != 4 {
		t.Fatal(patches.Load())
	}
	if err := c.completeOperation(ctx, op, nodes); err != nil {
		t.Fatal(err)
	}
}
