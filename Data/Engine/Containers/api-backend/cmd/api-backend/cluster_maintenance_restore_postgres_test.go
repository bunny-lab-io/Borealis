package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestClusterMaintenanceRestorePostgresRoleWithdrawal(t *testing.T) {
	f := newAutomaticRecoveryPostgresFixture(t)
	c := f.c.controller
	op := clusterControllerOperation{ID: newClusterUUID(), Kind: "node_maintenance", TargetNodeID: f.nodeID, Attempt: 1, State: "running",
		CurrentStep: "node:" + f.nodeID + ":restore_roles", Payload: map[string]any{"action": "exit"}}
	defer func() {
		_, _ = c.store.db.ExecContext(context.Background(), `DELETE FROM engine.cluster_operation_events WHERE operation_id=$1`, op.ID)
		_, _ = c.store.db.ExecContext(context.Background(), `UPDATE engine.cluster_state SET active_operation_id=NULL WHERE active_operation_id=$1`, op.ID)
		_, _ = c.store.db.ExecContext(context.Background(), `DELETE FROM engine.cluster_operations WHERE id=$1`, op.ID)
	}()
	f.exec(t, `UPDATE engine.cluster_nodes SET application_state='drained',drain_reason='operator' WHERE id=$1`, f.nodeID)
	f.exec(t, `INSERT INTO engine.cluster_operations(id,kind,state,current_step,target_node_id,requested_by,payload_json,created_at,updated_at,attempt) VALUES($1,'node_maintenance','running',$2,$3,'admin','{"action":"exit"}',$4,$4,1)`, op.ID, op.CurrentStep, f.nodeID, time.Now().Unix())
	f.exec(t, `UPDATE engine.cluster_state SET active_operation_id=$1 WHERE id=1`, op.ID)
	node := clusterControllerNode{ID: f.nodeID, Name: f.health.NodeName}
	var mu sync.Mutex
	uid := f.health.NodeUID
	rv, patches := 7, 0
	labels := clusterRoleLabels(false)
	labels["borealis.io/application-state"] = "drained"
	receipt := ""
	vipOwner := "admission-test-01"
	loseAck := false
	var leaseVersion int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if c.store.db.Stats().InUse != 0 {
			t.Error("held a SQL connection during native IO")
		}
		switch r.URL.Path {
		case "/api/v1/nodes/" + node.Name:
			if r.Method == http.MethodPatch {
				var patch struct {
					Metadata struct {
						UID, ResourceVersion string
						Labels, Annotations  map[string]string
					}
				}
				if json.NewDecoder(r.Body).Decode(&patch) != nil || patch.Metadata.UID != uid || patch.Metadata.ResourceVersion != strconv.Itoa(rv) {
					http.Error(w, "conditional patch rejected", 409)
					return
				}
				patches++
				rv++
				for key, value := range patch.Metadata.Labels {
					labels[key] = value
				}
				receipt = patch.Metadata.Annotations[maintenanceRoleReceipt]
				if loseAck {
					loseAck = false
					http.Error(w, "lost acknowledgement", 503)
					return
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]any{"name": node.Name, "uid": uid, "resourceVersion": strconv.Itoa(rv),
				"labels": labels, "annotations": map[string]string{maintenanceRoleReceipt: receipt}}})
		case "/apis/coordination.k8s.io/v1/namespaces/kube-system/leases/borealis-cluster-vip":
			leaseVersion++
			writeRoleTransferLease(w, vipOwner, leaseVersion, time.Now().UTC())
		case "/apis/apps/v1/namespaces/borealis/deployments":
			fmt.Fprint(w, `{"items":[{"metadata":{"name":"wireguard-tunnel-admission-test-01","generation":1},"spec":{"replicas":1},"status":{"observedGeneration":1,"availableReplicas":1,"readyReplicas":1,"updatedReplicas":1}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	runner := &kubernetesClusterStepRunner{kube: &kubernetesAPIClient{baseURL: server.URL, httpClient: server.Client()}, db: c.store.db, namespace: "borealis", controllerHolder: c.holder}
	c.runner = runner
	if err := runner.maintenanceRoleLabels(f.ctx, op, node, true); err != nil {
		t.Fatal(err)
	}
	next := "node:" + f.nodeID + ":inspect_role_health"
	if err := c.advanceOperation(f.ctx, op, next); err != nil {
		t.Fatal(err)
	}
	op.CurrentStep = next
	upstream := &kubernetesAPIError{StatusCode: 503, Path: "/fixture", Body: "private upstream response"}
	if err := c.failOperation(f.ctx, op, upstream); err == nil || strings.Contains(err.Error(), upstream.Body) {
		t.Fatal("expected original failure")
	}
	pending := op
	pending.CurrentStep = maintenanceRestoreWithdrawal
	if err := c.advanceOperation(f.ctx, op, "node:"+f.nodeID+":minimum_role_soak"); !errors.Is(err, errClusterConflict) {
		t.Fatalf("stale read advanced a withdrawal: %v", err)
	}
	stale := pending
	stale.Attempt++
	if err := c.withdrawFailedMaintenanceRestore(f.ctx, stale); err == nil {
		t.Fatal("stale generation withdrew role eligibility")
	}
	mu.Lock()
	uid = newClusterUUID()
	mu.Unlock()
	if err := c.withdrawFailedMaintenanceRestore(f.ctx, pending); err == nil {
		t.Fatal("same-name replacement was mutated")
	}
	mu.Lock()
	uid, loseAck = f.health.NodeUID, true
	mu.Unlock()
	owner := c.holder
	replacement := owner + "-replacement"
	f.exec(t, `UPDATE engine.cluster_application_leases SET holder=$1 WHERE name=$2`, replacement, clusterControllerLeaseName)
	if err := c.withdrawFailedMaintenanceRestore(f.ctx, pending); err == nil {
		t.Fatal("former controller changed roles")
	}
	c.holder, runner.controllerHolder = replacement, replacement
	if err := c.withdrawFailedMaintenanceRestore(f.ctx, pending); err == nil {
		t.Fatal("lost native acknowledgement settled the operation")
	}
	var active, step, state, message string
	read := func() {
		t.Helper()
		if err := c.store.db.QueryRowContext(f.ctx, `SELECT coalesce(active_operation_id,''),current_step,o.state,coalesce(error_text,'') FROM engine.cluster_state c,engine.cluster_operations o WHERE c.id=1 AND o.id=$1`, op.ID).Scan(&active, &step, &state, &message); err != nil {
			t.Fatal(err)
		}
	}
	read()
	if active != op.ID || step != maintenanceRestoreWithdrawal || state != "running" || !strings.Contains(message, "HTTP 503") || strings.Contains(message, upstream.Body) {
		t.Fatalf("withdrawal lost its reservation or cause: %s %s %s %q", active, step, state, message)
	}
	var recorded string
	if err := c.store.db.QueryRowContext(f.ctx, `SELECT details_json FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='maintenance_role_withdrawal_pending'`, op.ID).Scan(&recorded); err != nil || !strings.Contains(recorded, "HTTP 503") || strings.Contains(recorded, upstream.Body) {
		t.Fatalf("withdrawal event lost its sanitized failure: %s %v", recorded, err)
	}
	mu.Lock()
	vipOwner = "unrelated-host"
	mu.Unlock()
	blocked, cancel := context.WithTimeout(f.ctx, 80*time.Millisecond)
	err := c.withdrawFailedMaintenanceRestore(blocked, pending)
	cancel()
	if err == nil {
		t.Fatal("unrelated VIP holder settled maintenance")
	}
	read()
	if active != op.ID || step != maintenanceRestoreWithdrawal || state != "running" {
		t.Fatal("removed the reservation without a surviving member holding the VIP")
	}
	mu.Lock()
	vipOwner = "admission-test-01"
	mu.Unlock()
	if err := c.withdrawFailedMaintenanceRestore(f.ctx, pending); err != nil {
		t.Fatal(err)
	}
	read()
	if active != "" || state != "failed" || step != "preflight" {
		t.Fatalf("incorrect settled state: %s %s %s", active, state, step)
	}
	mu.Lock()
	if patches != 2 || !strings.HasSuffix(receipt, "/1/withdrawn") {
		t.Fatalf("lost acknowledgement replayed native effect, count=%d receipt=%s", patches, receipt)
	}
	for key := range clusterRoleLabels(false) {
		if labels[key] != "false" {
			t.Fatalf("failed restore retained %s", key)
		}
	}
	mu.Unlock()
	var app, reason string
	if err := c.store.db.QueryRowContext(f.ctx, `SELECT application_state,drain_reason FROM engine.cluster_nodes WHERE id=$1`, f.nodeID).Scan(&app, &reason); err != nil || app != "drained" || reason != "operator" {
		t.Fatalf("original operator drain lost: %s %s %v", app, reason, err)
	}
	if _, err := c.store.retryClusterOperation(f.ctx, "admission-test", op.ID); err != nil {
		t.Fatal(err)
	}
	var attempt int
	var resume sql.NullString
	if err := c.store.db.QueryRowContext(f.ctx, `SELECT attempt,current_step,payload_json::jsonb->>'retry_resume_step' FROM engine.cluster_operations WHERE id=$1`, op.ID).Scan(&attempt, &step, &resume); err != nil || attempt != 2 || step != "preflight" || resume.Valid {
		t.Fatalf("retry skipped readiness: attempt=%d step=%s resume=%v err=%v", attempt, step, resume, err)
	}
}
