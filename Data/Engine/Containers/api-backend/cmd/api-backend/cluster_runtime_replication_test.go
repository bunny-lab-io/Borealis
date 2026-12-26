package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClusterRuntimeReplication(t *testing.T) {
	b, objects, rows := automaticRecoveryDatabaseFixture()
	cluster := objects[clusterSSHStoragePostgresPath]
	status := nestedMap(cluster, "status")
	members := map[string]any{}
	for _, m := range b.Members {
		members[m.Pod] = map[string]any{"ip": m.PodIP}
	}
	status["instancesReportedState"] = members
	check := func(t *testing.T, rows []clusterAutomaticRecoveryDatabaseRow, full, durable bool) {
		t.Helper()
		state := clusterDatabaseRuntimeState(cluster, 3)
		observeRuntimeReplication(state, status, rows)
		if state["fully_ready"] != full || state["durability_quorum"] != durable || (clusterRuntimeDatabaseStatus("Healthy", state) == "Healthy") != full {
			t.Fatalf("unexpected status %+v", state)
		}
	}
	check(t, rows, true, true)
	check(t, nil, false, false)
	check(t, rows[:1], false, true)
	check(t, append(rows, rows[0]), false, true)
	for name, change := range map[string]func(*clusterAutomaticRecoveryDatabaseRow){
		"forked timeline":        func(r *clusterAutomaticRecoveryDatabaseRow) { r.State.String = "startup"; r.Sync.String = "potential" },
		"sender address changed": func(r *clusterAutomaticRecoveryDatabaseRow) { r.Client.String = rows[0].Client.String },
		"duplicate sender":       func(r *clusterAutomaticRecoveryDatabaseRow) { *r = rows[0] },
		"missing flush":          func(r *clusterAutomaticRecoveryDatabaseRow) { r.Flush.Valid = false },
	} {
		t.Run(name, func(t *testing.T) {
			bad := rows[1]
			change(&bad)
			check(t, []clusterAutomaticRecoveryDatabaseRow{rows[0], bad}, false, true)
		})
	}
	for i := range rows {
		rows[i].Sync.String = "async"
	}
	check(t, rows, false, false)
}

func TestClusterRuntimeReplicationStartsAfterAdmission(t *testing.T) {
	_, objects, _ := automaticRecoveryDatabaseFixture()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != clusterSSHStoragePostgresPath {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(objects[clusterSSHStoragePostgresPath])
	}))
	defer server.Close()
	// The same three-instance CNPG object appears on both sides of admission.
	// No sender rows are available to the runtime observer in this fixture.
	c := &recoveryDatabaseConnector{mode: "healthy"}
	db := sql.OpenDB(c)
	defer db.Close()
	runner := &kubernetesClusterStepRunner{db: db, namespace: "borealis", kube: &kubernetesAPIClient{baseURL: server.URL, token: "test", httpClient: server.Client()}}
	before, err := runner.runtimeDatabaseState(context.Background(), 1)
	if err != nil || before["fully_ready"] != true || db.Stats().OpenConnections != 0 {
		t.Fatal("premature runtime probe", before, err)
	}
	after, err := runner.runtimeDatabaseState(context.Background(), 3)
	if err != nil || !c.rowsClosed.Load() || clusterRuntimeDatabaseStatus("Healthy", after) != "Degraded Database" {
		t.Fatal("missing sender evidence after admission", after, err)
	}
}
