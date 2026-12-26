package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestMaintenanceKeepsHealthyPostgresPrimaryAwayFromTarget(t *testing.T) {
	for _, test := range []struct {
		name, initial            string
		election, unsynchronized bool
		wantPatches              int
		wantFailure              bool
	}{
		{name: "healthy third member", initial: "pg-3"},
		{name: "affected primary", initial: "pg-1", wantPatches: 1},
		{name: "native election invalidates stale transfer", initial: "pg-1", election: true, wantPatches: 1},
		{name: "unhealthy off-target incumbent", initial: "pg-3", unsynchronized: true, wantFailure: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			nodes := []clusterControllerNode{{Name: "node-1", ApplicationState: "active"}, {Name: "node-2", ApplicationState: "active"}, {Name: "node-3", ApplicationState: "active"}}
			primary, version, patches := test.initial, 10, 0
			probes := []string{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch {
				case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/clusters/borealis-postgres"):
					_ = json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]string{"resourceVersion": strconv.Itoa(version)}, "spec": map[string]int{"instances": 3}, "status": map[string]any{
						"currentPrimary": primary, "targetPrimary": primary, "phase": "Cluster in healthy state", "readyInstances": 3}})
				case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/pods/pg-"):
					fmt.Fprintf(w, `{"spec":{"nodeName":"node-%s"}}`, req.URL.Path[len(req.URL.Path)-1:])
				case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/pods"):
					if req.URL.Query().Get("fieldSelector") != "spec.nodeName=node-2" {
						t.Errorf("invalid placement query: %s", req.URL)
					}
					fmt.Fprint(w, `{"items":[{"metadata":{"name":"pg-2"},"status":{"conditions":[{"type":"Ready","status":"True"}]}}]}`)
				case req.Method == http.MethodPatch && strings.HasSuffix(req.URL.Path, "/clusters/borealis-postgres/status"):
					patches++
					var payload map[string]any
					if err := json.NewDecoder(req.Body).Decode(&payload); err != nil || cleanText(nestedMap(payload, "metadata")["resourceVersion"]) != strconv.Itoa(version) ||
						cleanText(nestedMap(payload, "status")["targetPrimary"]) != "pg-2" || primary != "pg-1" {
						t.Error("unguarded or unnecessary switchover", payload)
					}
					version++
					if test.election {
						primary = "pg-3"
						http.Error(w, "stale version", http.StatusConflict)
						return
					}
					primary = "pg-2"
					fmt.Fprint(w, "{}")
				default:
					t.Errorf("unexpected native request: %s %s", req.Method, req.URL)
					http.NotFound(w, req)
				}
			}))
			defer server.Close()
			r := &kubernetesClusterStepRunner{kube: &kubernetesAPIClient{baseURL: server.URL, httpClient: server.Client()}, namespace: "borealis", jobPollInterval: time.Millisecond,
				postgresReplicationProbe: func(_ context.Context, target string, expected int64) (bool, error) {
					probes = append(probes, fmt.Sprintf("%s:%d", target, expected))
					return !test.unsynchronized, nil
				}}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			if test.unsynchronized {
				cancel()
				ctx, cancel = context.WithTimeout(context.Background(), 80*time.Millisecond)
			}
			defer cancel()
			err := r.maintainPostgresPrimaryAwayFrom(ctx, "node-1", "node-2", nodes)
			if (err != nil) != test.wantFailure || patches != test.wantPatches || len(probes) == 0 || probes[len(probes)-1] != ":2" {
				t.Fatalf("patches=%d probes=%v err=%v", patches, probes, err)
			}
			if test.wantPatches != 0 && probes[0] != "pg-2:0" {
				t.Fatal("scheduled transfer lacked candidate synchronization proof", probes)
			}
		})
	}
}
