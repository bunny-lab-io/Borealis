package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestClusterRemovalCompletionPostgresRetainsValidatedCohort(t *testing.T) {
	for _, mode := range []string{"legacy pair", "explicit pair", "null cohort", "empty cohort", "duplicate target", "missing target", "partial pair", "wrong type"} {
		t.Run(mode, func(t *testing.T) {
			store, ctx, _, _ := clusterAdmissionFixture(t)
			store.db.SetMaxOpenConns(1)
			t.Cleanup(seedAdmissionPeer(t, store, ctx, "admission-test-02", "192.168.90.11"))
			t.Cleanup(seedAdmissionPeer(t, store, ctx, "admission-test-03", "192.168.90.12"))
			controller := &clusterController{store: store, holder: "removal-completion-" + newClusterUUID(), now: time.Now}
			nodes, err := controller.activeNodes(ctx)
			if err != nil || len(nodes) != 3 {
				t.Fatal("fixture requires exact original three nodes", err, len(nodes))
			}
			operation, _, fence := removalFenceFixture()
			operation.ID, operation.TargetNodeID, operation.CurrentStep, operation.Attempt = newClusterUUID(), nodes[1].ID, "verify_quorum", 2
			operation.Payload = map[string]any{"action_image": fence.ActionImage, "target_size": 1, "paired_node_id": nodes[2].ID}
			now := time.Now().Unix()
			for _, node := range nodes[1:] {
				fence.OperationID, fence.NodeID, fence.NodeName = operation.ID, node.ID, node.Name
				fence.NodeUID, fence.EtcdMemberName, fence.AcknowledgedAt = newClusterUUID(), node.Name+"-member", now-1
				fence.Retired = true
				fence.JobUID = newClusterUUID()
				setRemovalFenceRecord(operation, fence)
			}
			success := mode == "legacy pair" || mode == "explicit pair"
			switch mode {
			case "explicit pair":
				operation.Payload["removal_node_ids"] = []any{nodes[2].ID, nodes[1].ID}
			case "null cohort":
				operation.Payload["removal_node_ids"] = nil
			case "empty cohort":
				operation.Payload["removal_node_ids"] = []any{}
			case "duplicate target":
				operation.Payload["removal_node_ids"] = []any{nodes[1].ID, nodes[1].ID}
			case "missing target":
				operation.Payload["removal_node_ids"] = []any{nodes[1].ID, newClusterUUID()}
			case "partial pair":
				operation.Payload["removal_node_ids"] = []any{nodes[1].ID}
			case "wrong type":
				operation.Payload["removal_node_ids"] = nodes[1].ID
			}
			payload := marshalClusterJSON(operation.Payload)
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := store.db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_, _ = store.db.ExecContext(cleanup, `DELETE FROM engine.realtime_outbox WHERE payload_json LIKE '%' || $1 || '%'`, operation.ID)
				_, _ = store.db.ExecContext(cleanup, `DELETE FROM engine.cluster_operation_events WHERE operation_id=$1`, operation.ID)
				_, _ = store.db.ExecContext(cleanup, `DELETE FROM engine.cluster_operations WHERE id=$1`, operation.ID)
				_, _ = store.db.ExecContext(cleanup, `DELETE FROM engine.cluster_application_leases WHERE name=$1 AND holder=$2`, clusterControllerLeaseName, controller.holder)
			})
			exec(`UPDATE engine.cluster_state SET active_size=3,desired_size=3,active_operation_id=$1 WHERE id=1`, operation.ID)
			exec(`INSERT INTO engine.cluster_operations(id,kind,state,current_step,target_node_id,requested_by,payload_json,attempt,created_at,updated_at)
 VALUES($1,'node_remove','running','verify_quorum',$2,$3,$4,2,$5,$5)`, operation.ID, operation.TargetNodeID, controller.holder, payload, now)
			exec(`INSERT INTO engine.cluster_application_leases(name,holder,expires_at,updated_at) VALUES($1,$2,$3,$4)
 ON CONFLICT(name) DO UPDATE SET holder=EXCLUDED.holder,expires_at=EXCLUDED.expires_at,updated_at=EXCLUDED.updated_at`, clusterControllerLeaseName, controller.holder, now+60, now)
			// Exercise the existing exact acknowledgement/absence prerequisite
			// before settlement. No connection remains held during native reads.
			observed := map[string]bool{}
			var observedMu sync.Mutex
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				if store.db.Stats().InUse != 0 {
					t.Error("completion retained SQL connection during absence proof")
				}
				for _, node := range nodes[1:] {
					if request.Method == http.MethodGet && request.URL.Path == "/api/v1/nodes/"+node.Name {
						observedMu.Lock()
						observed[node.ID] = true
						observedMu.Unlock()
						http.NotFound(w, request)
						return
					}
				}
				t.Error("final absence proof targeted unrelated member or mutation", request.Method, request.URL.Path)
				http.Error(w, "unexpected request", http.StatusBadRequest)
			}))
			defer server.Close()
			runner := &kubernetesClusterStepRunner{kube: &kubernetesAPIClient{baseURL: server.URL, httpClient: server.Client()}}
			if err := runner.requireRemovalCohortAbsent(ctx, operation, nodes); (err == nil) != success {
				t.Fatal("incorrect native cohort validation", err)
			}
			observedMu.Lock()
			observedCount := len(observed)
			observedMu.Unlock()
			if success && observedCount != 2 {
				t.Fatal("whole original pair was not independently observed")
			}
			if err := controller.completeOperation(ctx, operation, nodes); (err == nil) != success {
				t.Fatal("incorrect completion outcome", err)
			}
			if store.db.Stats().InUse != 0 {
				t.Fatal("completion retained SQL connection")
			}
			for i, node := range nodes {
				var id, membership, application string
				if err := store.db.QueryRowContext(ctx, `SELECT id,membership_state,application_state FROM engine.cluster_nodes WHERE node_name=$1`, node.Name).Scan(&id, &membership, &application); err != nil {
					t.Fatal(err)
				}
				wantMembership, wantApplication := "Active", "active"
				if success && i != 0 {
					wantMembership, wantApplication = "Removed", "drained"
				}
				if id != node.ID || membership != wantMembership || application != wantApplication {
					t.Fatalf("original node %s changed incorrectly: id=%s membership=%s application=%s", node.Name, id, membership, application)
				}
			}
			var active, desired, durableActive, events int
			var activeOperation, state, step, retainedPayload string
			if err := store.db.QueryRowContext(ctx, `SELECT active_size,desired_size,COALESCE(active_operation_id,''),
 (SELECT count(*) FROM engine.cluster_nodes WHERE membership_state='Active') FROM engine.cluster_state WHERE id=1`).Scan(&active, &desired, &activeOperation, &durableActive); err != nil {
				t.Fatal(err)
			}
			if err := store.db.QueryRowContext(ctx, `SELECT state,current_step,payload_json,
 (SELECT count(*) FROM engine.cluster_operation_events WHERE operation_id=$1) FROM engine.cluster_operations WHERE id=$1`, operation.ID).Scan(&state, &step, &retainedPayload, &events); err != nil {
				t.Fatal(err)
			}
			if retainedPayload != payload {
				t.Fatal("completion rewrote original cohort/fence evidence")
			}
			if success {
				if active != 1 || desired != 1 || durableActive != 1 || activeOperation != "" || state != "succeeded" || step != "complete" || events != 1 {
					t.Fatalf("successful removal retained inconsistent membership: %d/%d durable=%d active=%q state=%s step=%s events=%d", active, desired, durableActive, activeOperation, state, step, events)
				}
			} else if active != 3 || desired != 3 || durableActive != 3 || activeOperation != operation.ID || state != "running" || step != "verify_quorum" || events != 0 {
				t.Fatal("invalid cohort changed durable state instead of rolling back")
			}
		})
	}
}

type removalCompletionFixture struct {
	c         *clusterController
	ctx       context.Context
	operation clusterControllerOperation
	nodes     []clusterControllerNode
	now       int64
}

func newRemovalCompletionFixture(t *testing.T) removalCompletionFixture {
	t.Helper()
	store, ctx, _, _ := clusterAdmissionFixture(t)
	store.db.SetMaxOpenConns(1)
	t.Cleanup(seedAdmissionPeer(t, store, ctx, "admission-test-02", "192.168.90.11"))
	t.Cleanup(seedAdmissionPeer(t, store, ctx, "admission-test-03", "192.168.90.12"))
	c := &clusterController{store: store, holder: "removal-settlement-" + newClusterUUID(), now: time.Now}
	nodes, err := c.activeNodes(ctx)
	if err != nil || len(nodes) != 3 {
		t.Fatal("fixture requires exact original three nodes", err, len(nodes))
	}
	operation, _, fence := removalFenceFixture()
	operation.ID, operation.TargetNodeID, operation.CurrentStep, operation.Attempt = newClusterUUID(), nodes[1].ID, "verify_quorum", 2
	operation.Payload = map[string]any{"action_image": fence.ActionImage, "target_size": 1, "paired_node_id": nodes[2].ID, "removal_node_ids": []any{nodes[1].ID, nodes[2].ID}}
	now := time.Now().Unix()
	for _, node := range nodes[1:] {
		fence.OperationID, fence.NodeID, fence.NodeName = operation.ID, node.ID, node.Name
		fence.NodeUID, fence.EtcdMemberName, fence.AcknowledgedAt = newClusterUUID(), node.Name+"-member", now-1
		fence.Retired = true
		fence.JobUID = newClusterUUID()
		setRemovalFenceRecord(operation, fence)
	}
	f := removalCompletionFixture{c: c, ctx: ctx, operation: operation, nodes: nodes, now: now}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = store.db.ExecContext(cleanup, `DELETE FROM engine.realtime_outbox WHERE payload_json LIKE '%' || $1 || '%'`, operation.ID)
		_, _ = store.db.ExecContext(cleanup, `DELETE FROM engine.cluster_operation_events WHERE operation_id=$1`, operation.ID)
		_, _ = store.db.ExecContext(cleanup, `DELETE FROM engine.cluster_operations WHERE id=$1`, operation.ID)
		_, _ = store.db.ExecContext(cleanup, `DELETE FROM engine.cluster_application_leases WHERE name=$1 AND holder=$2`, clusterControllerLeaseName, c.holder)
	})
	f.exec(t, `UPDATE engine.cluster_state SET active_size=3,desired_size=3,active_operation_id=$1 WHERE id=1`, operation.ID)
	f.exec(t, `INSERT INTO engine.cluster_operations(id,kind,state,current_step,target_node_id,requested_by,payload_json,attempt,created_at,updated_at)
 VALUES($1,'node_remove','running','verify_quorum',$2,$3,$4,2,$5,$5)`, operation.ID, operation.TargetNodeID, c.holder, marshalClusterJSON(operation.Payload), now)
	f.exec(t, `INSERT INTO engine.cluster_application_leases(name,holder,expires_at,updated_at) VALUES($1,$2,$3,$4)
 ON CONFLICT(name) DO UPDATE SET holder=EXCLUDED.holder,expires_at=EXCLUDED.expires_at,updated_at=EXCLUDED.updated_at`, clusterControllerLeaseName, c.holder, now+60, now)
	// Every drift occurs after independently reading both original names as
	// absent. Retained acknowledgements belong to attempt 1; retry is attempt 2.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if store.db.Stats().InUse != 0 {
			t.Error("SQL retained during native absence proof")
		}
		if request.Method != http.MethodGet || (request.URL.Path != "/api/v1/nodes/"+nodes[1].Name && request.URL.Path != "/api/v1/nodes/"+nodes[2].Name) {
			t.Error("unrelated native absence read", request.Method, request.URL.Path)
		}
		http.NotFound(w, request)
	}))
	runner := &kubernetesClusterStepRunner{kube: &kubernetesAPIClient{baseURL: server.URL, httpClient: server.Client()}}
	err = runner.requireRemovalCohortAbsent(ctx, operation, nodes)
	server.Close()
	if err != nil {
		t.Fatal("original native absence proof", err)
	}
	return f
}

func (f removalCompletionFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.c.store.db.ExecContext(f.ctx, query, args...); err != nil {
		t.Fatal(err)
	}
}

// Compare all durable contents, including timestamps and outbox/events, after
// intentional drift. Rejection must preserve the new owner/state exactly.
func (f removalCompletionFixture) snapshot(t *testing.T) string {
	t.Helper()
	var snapshot string
	err := f.c.store.db.QueryRowContext(f.ctx, `SELECT jsonb_build_object(
 'cluster',(SELECT to_jsonb(s) FROM engine.cluster_state s WHERE id=1),
 'operation',(SELECT to_jsonb(o) FROM engine.cluster_operations o WHERE id=$1),
 'nodes',(SELECT jsonb_agg(to_jsonb(n) ORDER BY n.id) FROM engine.cluster_nodes n),
 'events',(SELECT jsonb_agg(to_jsonb(e) ORDER BY e.id) FROM engine.cluster_operation_events e WHERE operation_id=$1),
 'outbox',(SELECT jsonb_agg(to_jsonb(b) ORDER BY b.id) FROM engine.realtime_outbox b WHERE payload_json LIKE '%' || $1 || '%'))::text`, f.operation.ID).Scan(&snapshot)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func (f removalCompletionFixture) requireUnchanged(t *testing.T, before string) {
	t.Helper()
	if f.c.store.db.Stats().InUse != 0 {
		t.Fatal("settlement retained SQL connection")
	}
	if after := f.snapshot(t); after != before {
		t.Fatalf("rejected settlement changed durable contents\nbefore: %s\nafter: %s", before, after)
	}
}

func TestClusterRemovalCompletionPostgresRejectsDrift(t *testing.T) {
	for _, mode := range []string{"attempt", "state", "kind", "step", "target", "release", "sha", "payload", "fence", "cohort", "active pointer", "missing operation", "target name", "target removed", "survivor name", "survivor missing", "survivor replacement", "extra active", "active count", "target size"} {
		t.Run(mode, func(t *testing.T) {
			f := newRemovalCompletionFixture(t)
			switch mode {
			case "attempt":
				f.exec(t, `UPDATE engine.cluster_operations SET attempt=attempt+1 WHERE id=$1`, f.operation.ID)
			case "state":
				f.exec(t, `UPDATE engine.cluster_operations SET state='failed' WHERE id=$1`, f.operation.ID)
			case "kind":
				f.exec(t, `UPDATE engine.cluster_operations SET kind='node_maintenance' WHERE id=$1`, f.operation.ID)
			case "step":
				f.exec(t, `UPDATE engine.cluster_operations SET current_step='preflight' WHERE id=$1`, f.operation.ID)
			case "target":
				f.exec(t, `UPDATE engine.cluster_operations SET target_node_id=$2 WHERE id=$1`, f.operation.ID, f.nodes[0].ID)
			case "release":
				f.exec(t, `UPDATE engine.cluster_operations SET target_release='changed' WHERE id=$1`, f.operation.ID)
			case "sha":
				f.exec(t, `UPDATE engine.cluster_operations SET target_sha='changed' WHERE id=$1`, f.operation.ID)
			case "payload":
				f.exec(t, `UPDATE engine.cluster_operations SET payload_json=(payload_json::jsonb || '{"reason":"changed"}')::text WHERE id=$1`, f.operation.ID)
			case "fence":
				f.exec(t, `UPDATE engine.cluster_operations SET payload_json=(payload_json::jsonb - 'removal_fences')::text WHERE id=$1`, f.operation.ID)
			case "cohort":
				f.exec(t, `UPDATE engine.cluster_operations SET payload_json=(payload_json::jsonb - 'removal_node_ids')::text WHERE id=$1`, f.operation.ID)
			case "active pointer":
				f.exec(t, `UPDATE engine.cluster_state SET active_operation_id=$1 WHERE id=1`, newClusterUUID())
			case "missing operation":
				f.exec(t, `DELETE FROM engine.cluster_operations WHERE id=$1`, f.operation.ID)
			case "target name":
				f.exec(t, `UPDATE engine.cluster_nodes SET node_name=node_name || '-changed' WHERE id=$1`, f.nodes[1].ID)
			case "target removed":
				f.exec(t, `UPDATE engine.cluster_nodes SET membership_state='Removed' WHERE id=$1`, f.nodes[1].ID)
			case "survivor name":
				f.exec(t, `UPDATE engine.cluster_nodes SET node_name=node_name || '-changed' WHERE id=$1`, f.nodes[0].ID)
			case "survivor missing":
				f.exec(t, `DELETE FROM engine.cluster_nodes WHERE id=$1`, f.nodes[0].ID)
			case "survivor replacement":
				f.exec(t, `DELETE FROM engine.cluster_nodes WHERE id=$1`, f.nodes[0].ID)
				t.Cleanup(seedAdmissionPeer(t, f.c.store, f.ctx, f.nodes[0].Name, "192.168.90.10"))
			case "extra active":
				t.Cleanup(seedAdmissionPeer(t, f.c.store, f.ctx, "admission-test-04", "192.168.90.13"))
			case "active count":
				f.exec(t, `UPDATE engine.cluster_state SET active_size=2 WHERE id=1`)
			case "target size":
				// Even equal caller/durable payloads cannot change the arithmetic
				// bound when the operation reserved its original cohort.
				f.operation.Payload["target_size"] = 2
				f.exec(t, `UPDATE engine.cluster_operations SET payload_json=$2 WHERE id=$1`, f.operation.ID, marshalClusterJSON(f.operation.Payload))
			}
			before := f.snapshot(t)
			if err := f.c.completeOperation(f.ctx, f.operation, f.nodes); err == nil {
				t.Fatal("stale removal settlement accepted")
			}
			f.requireUnchanged(t, before)
		})
	}
}

func TestClusterRemovalCompletionPostgresAllowsObservationChanges(t *testing.T) {
	for _, mode := range []string{"mutable health", "emergency"} {
		t.Run(mode, func(t *testing.T) {
			f := newRemovalCompletionFixture(t)
			if mode == "emergency" {
				f.operation.Payload["emergency"] = true
				f.operation.Payload["fencing_confirmation"] = "TARGET IS POWERED OFF"
				f.operation.Payload["target_size"] = 2
				f.operation.Payload["removal_node_ids"] = []any{f.nodes[1].ID}
				delete(f.operation.Payload, "paired_node_id")
				f.exec(t, `UPDATE engine.cluster_operations SET payload_json=$2 WHERE id=$1`, f.operation.ID, marshalClusterJSON(f.operation.Payload))
			} else {
				f.exec(t, `UPDATE engine.cluster_nodes SET roles_json='{"scheduler_leader":true}',probe_health_json='{"readiness":"unknown"}',application_state='drained' WHERE membership_state='Active'`)
			}
			if err := f.c.completeOperation(f.ctx, f.operation, f.nodes); err != nil {
				t.Fatal(err)
			}
			if f.c.store.db.Stats().InUse != 0 {
				t.Fatal("settlement retained SQL connection")
			}
			var active, desired, removed, events int
			var status, state, step string
			err := f.c.store.db.QueryRowContext(f.ctx, `SELECT s.active_size,s.desired_size,s.status,o.state,o.current_step,
 (SELECT count(*) FROM engine.cluster_nodes WHERE membership_state='Removed'),
 (SELECT count(*) FROM engine.cluster_operation_events WHERE operation_id=$1)
 FROM engine.cluster_state s JOIN engine.cluster_operations o ON o.id=$1 WHERE s.id=1 AND s.active_operation_id IS NULL`, f.operation.ID).Scan(&active, &desired, &status, &state, &step, &removed, &events)
			wantActive, wantDesired, wantRemoved, wantStatus := 1, 1, 2, "Healthy"
			if mode == "emergency" {
				wantActive, wantDesired, wantRemoved, wantStatus = 2, 3, 1, "Degraded Quorum"
			}
			if err != nil || active != wantActive || desired != wantDesired || removed != wantRemoved || status != wantStatus || state != "succeeded" || step != "complete" || events != 1 {
				t.Fatal("incorrect settled membership", active, desired, removed, status, state, step, events, err)
			}
		})
	}
}

func TestClusterRemovalCompletionPostgresLockWaitFence(t *testing.T) {
	for _, mode := range []string{"cluster expiry", "operation expiry", "member expiry", "member cancellation", "before commit expiry"} {
		t.Run(mode, func(t *testing.T) {
			f := newRemovalCompletionFixture(t)
			before := f.snapshot(t)
			var clock atomic.Int64
			clock.Store(f.now)
			f.c.now = func() time.Time { return time.Unix(clock.Load(), 0) }
			if mode == "before commit expiry" {
				calls := 0
				f.c.now = func() time.Time {
					calls++
					// Initial lease check, write timestamp, pre-write check,
					// then expiry at the final guard after all settlement SQL.
					if calls == 4 {
						return time.Unix(f.now+61, 0)
					}
					return time.Unix(f.now, 0)
				}
				if err := f.c.completeOperation(f.ctx, f.operation, f.nodes); !errors.Is(err, errClusterControllerLeaseLost) || calls != 4 {
					t.Fatal("late lease loss did not roll back settlement", calls, err)
				}
				f.requireUnchanged(t, before)
				return
			}
			f.c.store.db.SetMaxOpenConns(3)
			blocker, err := f.c.store.db.BeginTx(f.ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer blocker.Rollback()
			lockQuery, watch := `SELECT id FROM engine.cluster_nodes WHERE id=$1 FOR UPDATE`, "%SELECT id,node_name FROM engine.cluster_nodes%"
			var args []any = []any{f.nodes[2].ID}
			if mode == "cluster expiry" {
				lockQuery, watch, args = `SELECT id FROM engine.cluster_state WHERE id=1 FOR UPDATE`, "%SELECT status,active_size,desired_size,config_json FROM engine.cluster_state%", nil
			} else if mode == "operation expiry" {
				lockQuery, watch, args = `SELECT id FROM engine.cluster_operations WHERE id=$1 FOR UPDATE`, "%SELECT o.id FROM engine.cluster_operations%", []any{f.operation.ID}
			}
			if _, err := blocker.ExecContext(f.ctx, lockQuery, args...); err != nil {
				t.Fatal(err)
			}
			workerCtx, cancel := context.WithCancel(f.ctx)
			done := make(chan error, 1)
			go func() { done <- f.c.completeOperation(workerCtx, f.operation, f.nodes) }()
			joined := false
			defer func() {
				cancel()
				_ = blocker.Rollback()
				if !joined {
					<-done
				}
			}()
			waitCtx, stopWait := context.WithTimeout(f.ctx, time.Second)
			defer stopWait()
			for {
				var waiting bool
				if err := f.c.store.db.QueryRowContext(waitCtx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid() AND wait_event_type='Lock' AND query LIKE $1)`, watch).Scan(&waiting); err != nil {
					t.Fatal("settlement did not reach expected PostgreSQL lock wait", err)
				}
				if waiting {
					break
				}
			}
			if mode == "member cancellation" {
				cancel()
			} else {
				clock.Store(f.now + 61)
			}
			if err := blocker.Rollback(); err != nil {
				t.Fatal(err)
			}
			err = <-done
			joined = true
			if mode == "member cancellation" {
				if err == nil || workerCtx.Err() == nil {
					t.Fatal("cancelled lock waiter settled removal", err)
				}
			} else if !errors.Is(err, errClusterControllerLeaseLost) {
				t.Fatal("expired lock waiter settled removal", err)
			}
			f.requireUnchanged(t, before)
		})
	}
}

func TestClusterRemovalCompletionPostgresReleasesOnlyFencedAdmission(t *testing.T) {
	for _, mode := range []string{"both", "different UID", "different voter", "live lease", "uncertain work", "failed admission"} {
		t.Run(mode, func(t *testing.T) {
			f := newRemovalCompletionFixture(t)
			op := newClusterUUID()
			t.Cleanup(func() {
				f.exec(t, "DELETE FROM engine.cluster_operation_events WHERE operation_id=$1", op)
				f.exec(t, "DELETE FROM engine.cluster_operations WHERE id=$1", op)
			})
			f.exec(t, `INSERT INTO engine.cluster_operations(id,kind,state,current_step,requested_by,payload_json,attempt,created_at,updated_at)
 VALUES($1,'ssh_onboarding','succeeded','complete','fixture','{}',1,$2,$2)`, op, f.now-10)
			var members []clusterSSHAdmittedMember
			var clusterID string
			if err := f.c.store.db.QueryRowContext(f.ctx, "SELECT cluster_id FROM engine.cluster_state WHERE id=1").Scan(&clusterID); err != nil {
				t.Fatal(err)
			}
			for i, n := range f.nodes[1:] {
				fence, ok, err := removalFenceRecord(f.operation, n)
				if err != nil || !ok {
					t.Fatal("missing fence", err)
				}
				m := clusterSSHAdmittedMember{NodeID: n.ID, NodeName: n.Name, NodeUID: fence.NodeUID, TargetID: newClusterUUID(), MemberName: fence.EtcdMemberName}
				if i == 1 {
					switch mode {
					case "different UID":
						m.NodeUID = newClusterUUID()
					case "different voter":
						m.MemberName = n.Name + "-12345678"
					}
				}
				members = append(members, m)
				f.exec(t, `INSERT INTO engine.cluster_onboarding_targets(id,operation_id,cluster_id,ordinal,management_ip,ssh_port,host_key_algorithm,host_key_fingerprint,host_key_base64,state,current_step,credential_state,created_at,updated_at)
 SELECT $1,$2,$3,$4,management_ip,22,'ssh-ed25519',$5,'fixture','joined','complete','required',$6,$6 FROM engine.cluster_nodes WHERE id=$7`, m.TargetID, op, clusterID, i+1, newClusterUUID(), f.now-10, n.ID)
			}
			f.exec(t, `INSERT INTO engine.cluster_operation_events(operation_id,cluster_id,event_type,state,message,details_json,created_at)
 VALUES($1,$2,'membership_admitted','running','fixture',$3,$4)`, op, clusterID, marshalClusterJSON(map[string]any{"admitted_members": clusterSSHAdmittedMembers{Version: 1, OperationID: op, ClusterID: clusterID, Attempt: 1, Members: members}}), f.now-10)
			switch mode {
			case "live lease":
				f.exec(t, "UPDATE engine.cluster_onboarding_targets SET lease_holder='holder',lease_expires_at=$1 WHERE id=$2", f.now+60, members[1].TargetID)
			case "uncertain work":
				f.exec(t, "UPDATE engine.cluster_onboarding_targets SET state='recovery_required' WHERE id=$1", members[1].TargetID)
			case "failed admission":
				f.exec(t, "UPDATE engine.cluster_operations SET state='failed' WHERE id=$1", op)
			}
			if err := f.c.completeOperation(f.ctx, f.operation, f.nodes); err != nil {
				t.Fatal(err)
			}
			for i, m := range members {
				want := "completed"
				if mode == "failed admission" || (i == 1 && mode != "both") {
					want = "joined"
				}
				if mode == "uncertain work" && i == 1 {
					want = "recovery_required"
				}
				var got string
				var conflicts int
				err := f.c.store.db.QueryRowContext(f.ctx, `SELECT t.state,
 (SELECT count(*) FROM engine.cluster_onboarding_targets x WHERE x.state NOT IN ('completed','failed','cancelled')
 AND (x.management_ip=t.management_ip OR x.host_key_fingerprint=t.host_key_fingerprint))
 FROM engine.cluster_onboarding_targets t WHERE t.id=$1`, m.TargetID).Scan(&got, &conflicts)
				if err != nil || got != want || (conflicts == 0) != (want == "completed") {
					t.Errorf("target %d got %q want %q conflicts=%d: %v", i, got, want, conflicts, err)
				}
			}
		})
	}
}

func TestClusterRemovalCompletionPostgresExternalReservation(t *testing.T) {
	t.Run("retired replica custody survives controller replacement", testRetiredReplicaCustody)
	for _, mode := range []string{"matched", "other cohort", "other target", "live lease", "unconfirmed", "retry", "no receipt", "stale receipt", "first attempt"} {
		t.Run(mode, func(t *testing.T) {
			f := newRemovalCompletionFixture(t)
			tx, err := f.c.store.db.BeginTx(f.ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			exec := func(q string, args ...any) {
				if _, err := tx.ExecContext(f.ctx, q, args...); err != nil {
					t.Fatal(err)
				}
			}
			var cluster string
			if err := tx.QueryRowContext(f.ctx, "SELECT cluster_id FROM engine.cluster_state WHERE id=1").Scan(&cluster); err != nil {
				t.Fatal(err)
			}
			a := newClusterUUID()
			target := f.nodes[2]
			op := f.operation
			op.TargetNodeID = target.ID
			op.Payload = map[string]any{"emergency": true, "fencing_confirmation": "TARGET IS POWERED OFF", "target_size": 2}
			receipt := clusterSSHAdmittedMembers{Version: 1, OperationID: a, ClusterID: cluster, KubeSystemUID: newClusterUUID(), Controller: "controller", PayloadSHA256: strings.Repeat("a", 64), Attempt: 1}
			for i, n := range f.nodes {
				m := clusterSSHAdmittedMember{NodeID: n.ID, NodeName: n.Name, NodeUID: newClusterUUID()}
				if i > 0 {
					m.TargetID = newClusterUUID()
					m.MemberName = n.Name + "-12345678"
				}
				receipt.Members = append(receipt.Members, m)
			}
			if !receipt.valid() {
				t.Fatal("invalid fixture")
			}
			exec(`INSERT INTO engine.cluster_operations(id,kind,state,current_step,requested_by,payload_json,attempt,created_at,updated_at) VALUES($1,'ssh_onboarding','succeeded','complete','fixture','{}',1,$2,$2)`, a, f.now-5)
			exec(`INSERT INTO engine.cluster_operation_events(operation_id,cluster_id,event_type,state,message,details_json,created_at) VALUES($1,$2,'membership_admitted','running','fixture',$3,$4)`, a, cluster, marshalClusterJSON(map[string]any{"admitted_members": receipt}), f.now-5)
			id := receipt.Members[2].TargetID
			if mode == "other target" {
				id = newClusterUUID()
			}
			exec(`INSERT INTO engine.cluster_onboarding_targets(id,operation_id,cluster_id,ordinal,management_ip,ssh_port,host_key_algorithm,host_key_fingerprint,host_key_base64,state,current_step,credential_state,created_at,updated_at)
 SELECT $1,$2,$3,2,management_ip,22,'ssh-ed25519',$4,'fixture','joined','complete','required',$5,$5 FROM engine.cluster_nodes WHERE id=$6`, id, a, cluster, newClusterUUID(), f.now-5, target.ID)
			if mode == "other cohort" {
				a = newClusterUUID()
			}
			exec(`UPDATE engine.cluster_state SET config_json=$1 WHERE id=1`, marshalClusterJSON(map[string]any{"current_admission_operation_id": a}))
			if mode == "retry" || mode == "no receipt" || mode == "stale receipt" || mode == "first attempt" {
				op.Attempt = 2
				if mode != "no receipt" {
					op.Payload["removed_admission_id"] = a
				}
				if mode == "first attempt" {
					op.Attempt = 1
				}
				if mode != "stale receipt" {
					exec(`UPDATE engine.cluster_state SET config_json='{}' WHERE id=1`)
				} else {
					exec(`UPDATE engine.cluster_state SET config_json=$1 WHERE id=1`, marshalClusterJSON(map[string]any{"current_admission_operation_id": newClusterUUID()}))
				}
				incident := newClusterUUID()
				op.Payload["supersedes_automatic_incident"] = incident
				exec(`INSERT INTO engine.cluster_operations(id,kind,state,current_step,target_node_id,requested_by,payload_json,attempt,created_at,updated_at) VALUES($1,'node_maintenance','waiting',$2,$3,'fixture',$4,1,$5,$5)`, incident, automaticAwaitOriginal, target.ID, marshalClusterJSON(map[string]any{"automatic_recovery": map[string]any{"cluster_id": cluster, "admission_operation_id": a}}), f.now-4)
				exec(`INSERT INTO engine.cluster_operation_events(operation_id,cluster_id,event_type,state,message,details_json,created_at) VALUES($1,$2,$3,'waiting','fixture','{"host_action_dispatched":false}',$4)`, incident, cluster, automaticAwaitOriginal, f.now-4)
				if err := settleSupersededAutomaticIncident(f.ctx, tx, op, target.ID, f.now); err != nil {
					t.Fatal(err)
				}
				var ended bool
				if err := tx.QueryRowContext(f.ctx, "SELECT state='succeeded' AND current_step='operator_recovery_completed' FROM engine.cluster_operations WHERE id=$1", incident).Scan(&ended); err != nil || ended != (mode == "retry") {
					t.Fatalf("maintenance completion %v: %v", ended, err)
				}
			}
			exec(`UPDATE engine.cluster_nodes SET membership_state='Removed' WHERE id=$1`, target.ID)
			if mode == "live lease" {
				exec(`UPDATE engine.cluster_onboarding_targets SET lease_holder='other',lease_expires_at=$1 WHERE id=$2`, f.now+90, id)
			}
			if mode == "unconfirmed" {
				delete(op.Payload, "fencing_confirmation")
			}
			err = completeFencedSSHTarget(f.ctx, tx, op, target, f.now)
			if (err != nil) != (mode == "unconfirmed") {
				t.Fatalf("unexpected result %v", err)
			}
			var state string
			if err = tx.QueryRowContext(f.ctx, "SELECT state FROM engine.cluster_onboarding_targets WHERE id=$1", id).Scan(&state); err != nil || (state == "completed") != (mode == "matched" || mode == "retry") {
				t.Fatalf("state %s: %v", state, err)
			}
		})
	}
}

func testRetiredReplicaCustody(t *testing.T) {
	f := newRemovalCompletionFixture(t)
	db, ctx := f.c.store.db, f.ctx
	r := &kubernetesClusterStepRunner{db: db, controllerHolder: f.c.holder, namespace: "borealis"}
	op := f.operation
	op.CurrentStep = "scale_postgres_membership"
	op.Payload = map[string]any{"emergency": true, "target_size": 2, "fencing_confirmation": "TARGET IS POWERED OFF"}
	v := releaseTestData(t).v
	if err := db.QueryRowContext(ctx, `SELECT system_identifier::text FROM pg_catalog.pg_control_system()`).Scan(&v.SystemID); err != nil {
		t.Fatal(err)
	}
	v.Removal, v.NodeID, v.Node, v.Attempt = op.ID, op.TargetNodeID, f.nodes[1].Name, op.Attempt
	f.exec(t, `UPDATE engine.cluster_operations SET current_step=$2,payload_json=$3 WHERE id=$1`, op.ID, op.CurrentStep, marshalClusterJSON(op.Payload))
	if err := r.rememberReplicaCustody(ctx, op, v); err != nil {
		t.Fatal(err)
	}
	if err := r.rememberReplicaCustody(ctx, op, v); err != nil {
		t.Fatal(err)
	}
	drift := v
	drift.Volume.PVUID = newClusterUUID()
	if err := r.rememberReplicaCustody(ctx, op, drift); err == nil {
		t.Fatal("changed PV identity accepted")
	}
	next := clusterControllerOperation{ID: newClusterUUID(), Kind: "membership_admit", State: "running", CurrentStep: "apply_membership", Attempt: 1, Payload: map[string]any{}}
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM engine.cluster_operations WHERE id=$1`, next.ID)
	})
	f.exec(t, `UPDATE engine.cluster_operations SET current_step='complete',state='succeeded' WHERE id=$1`, op.ID)
	f.exec(t, `INSERT INTO engine.cluster_operation_events(operation_id,event_type,state,message,details_json,created_at) VALUES($1,'operation_succeeded','succeeded','done','{}',$2)`, op.ID, f.now)
	f.exec(t, `INSERT INTO engine.cluster_operations(id,kind,state,current_step,requested_by,payload_json,attempt,created_at,updated_at) VALUES($1,'membership_admit','running','apply_membership',$2,'{}',1,$3,$3)`, next.ID, r.controllerHolder, f.now)
	f.exec(t, `UPDATE engine.cluster_nodes SET membership_state='Removed',application_state='drained' WHERE id=$1`, v.NodeID)
	f.exec(t, `UPDATE engine.cluster_state SET active_operation_id=$1,active_size=2 WHERE id=1`, next.ID)
	if _, _, err := r.retiredCustody(ctx, next); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("missing member-removal proof", err)
	}
	f.exec(t, `INSERT INTO engine.cluster_operation_events(operation_id,event_type,state,message,details_json,created_at) VALUES($1,'operation_step_passed','running','verified',$2,$3)`, op.ID, marshalClusterJSON(map[string]any{"step": "node:" + v.NodeID + ":verify_member_removed"}), f.now)
	got, pending, err := r.retiredCustody(ctx, next)
	if err != nil || pending || got != v {
		t.Fatal("could not recover exact custody", err)
	}
	if err := r.recordReleaseIntent(ctx, next, v, "borealis-postgres-2", "42"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("standalone database must reject release", err)
	}
}
