package main

import (
	"errors"
	"strings"
	"testing"
)

func TestClusterUpdatePreflightFailureEvent(t *testing.T) {
	f := newAutomaticRecoveryPostgresFixture(t)
	c := f.c.controller
	op := clusterControllerOperation{ID: newClusterUUID(), Kind: "engine_update", CurrentStep: "preflight", Attempt: 1, State: "running"}
	t.Cleanup(func() {
		f.exec(t, "DELETE FROM engine.cluster_operation_events WHERE operation_id=$1", op.ID)
		f.exec(t, "DELETE FROM engine.cluster_operations WHERE id=$1", op.ID)
	})
	f.exec(t, `INSERT INTO engine.cluster_operations(id,kind,state,current_step,requested_by,payload_json,attempt,created_at,updated_at)
 VALUES($1,'engine_update','running','preflight','fixture','{}',1,1,1)`, op.ID)
	f.exec(t, "UPDATE engine.cluster_state SET active_operation_id=$1 WHERE id=1", op.ID)
	cause := errors.New("worktree is not clean")
	if err := c.failOperation(f.ctx, op, cause); err != cause {
		t.Fatalf("settlement: %v", err)
	}
	var message, status, state, application string
	if err := c.store.db.QueryRowContext(f.ctx, `SELECT e.message,s.status,o.state,n.application_state
 FROM engine.cluster_operation_events e JOIN engine.cluster_operations o ON o.id=e.operation_id
 CROSS JOIN engine.cluster_state s CROSS JOIN engine.cluster_nodes n
 WHERE e.operation_id=$1 AND e.event_type='operation_failed' AND s.id=1 AND s.active_operation_id IS NULL AND n.id=$2`, op.ID, f.nodeID).Scan(&message, &status, &state, &application); err != nil {
		t.Fatal(err)
	}
	if state != "failed" || status != "Degraded Quorum" || application != "active" {
		t.Fatalf("unexpected settlement %s %s %s", state, status, application)
	}
	if !strings.Contains(message, "preflight") || strings.Contains(message, "remains drained") {
		t.Fatalf("misleading event: %s", message)
	}
}
