package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

func exercisePoweredOffRepair(t *testing.T, f automaticRecoveryPostgresFixture, r clusterAutomaticRecoveryRecord, c *clusterController, expectedStep string) {
	t.Helper()
	store := c.store
	remove := func(id, confirm string) clusterMutation {
		return clusterMutation{Kind: "node_remove", TargetNodeID: id, Payload: map[string]any{"emergency": true, "fencing_confirmation": confirm, "reason": "fixture power off"}}
	}
	enter := clusterMutation{Kind: "node_maintenance", TargetNodeID: r.NodeID, Payload: map[string]any{"action": "exit"}}
	var peer string
	if err := store.db.QueryRowContext(f.ctx, `SELECT id FROM engine.cluster_nodes WHERE id<>$1 AND membership_state='Active' LIMIT 1`, r.NodeID).Scan(&peer); err != nil {
		t.Fatal(err)
	}
	deny := func(m clusterMutation) {
		t.Helper()
		if _, err := store.createClusterOperation(f.ctx, "fixture", m); !errors.Is(err, errClusterConflict) {
			t.Fatalf("expected closed %s request: %v", m.Kind, err)
		}
	}
	// Simulate a retained failure from before the repair. The replacement
	// admission later reuses this durable row for a different installation.
	old := newClusterUUID()
	f.exec(t, `INSERT INTO engine.cluster_operations(id,kind,state,current_step,target_node_id,requested_by,payload_json,created_at,updated_at)
        VALUES($1,'node_remove','failed','preflight',$2,'fixture',$3,1,1)`, old, r.NodeID, marshalClusterJSON(remove(r.NodeID, "TARGET IS POWERED OFF").Payload))
	const power = "TARGET IS POWERED OFF"
	if expectedStep == originalRepairStep {
		f.exec(t, `INSERT INTO engine.cluster_operation_events(operation_id,cluster_id,event_type,state,message,details_json,created_at) VALUES($1,$2,'operation_queued','queued','fixture','{}',1)`, old, r.ClusterID)
		deny(enter)
	} else {
		if _, err := store.retryClusterOperation(f.ctx, "fixture", old); !errors.Is(err, errClusterConflict) {
			t.Fatal("old removal bypassed new power-off confirmation", err)
		}
	}
	deny(remove(peer, power))
	deny(remove(r.NodeID, ""))
	f.exec(t, `UPDATE engine.cluster_nodes SET membership_state='Removed' WHERE id=$1`, peer)
	deny(remove(r.NodeID, power))
	f.exec(t, `UPDATE engine.cluster_nodes SET membership_state='Active' WHERE id=$1`, peer)
	previous, err := readAutomaticMaintenance(f.ctx, store.db, c.holder, r.OperationID)
	expectedSlot := ""
	if expectedStep == originalRepairStep {
		expectedSlot = r.OperationID
	}
	if err != nil || previous.step != expectedStep || previous.active != expectedSlot {
		t.Fatal("rejected removal lost original authority", err)
	}
	queue := func() string {
		t.Helper()
		m, err := store.createClusterOperation(f.ctx, "fixture", remove(r.NodeID, power))
		if err != nil {
			t.Fatal(err)
		}
		return cleanText(m["operation_id"])
	}
	id := queue()
	if err = c.saveOriginalRepair(f.ctx, previous, previous.host, originalRepairStep, "forbidden", "stale write"); err == nil {
		t.Fatal("stale repair evidence committed")
	}
	deny(remove(r.NodeID, power))
	var count int
	if err = store.db.QueryRowContext(f.ctx, `SELECT count(*) FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type=$2 AND details_json::jsonb->>'removal_operation'=$3 AND details_json::jsonb->'terminal_effect_known'=to_jsonb($4::boolean) AND details_json::jsonb->>'last_completed_step'=$5`, r.OperationID, poweredOffRepairStep, id, textInSet(expectedStep, originalDrainPersisted, originalAPIStorageVerified, survivingEdgeVerified), expectedStep).Scan(&count); err != nil || count != 1 {
		t.Fatal("missing startup outcome evidence", err, count)
	}
	if _, err = store.cancelClusterOperation(f.ctx, "fixture", id); err != nil {
		t.Fatal(err)
	}
	deny(enter)
	deny(remove(peer, power))
	id = queue()
	op, ok, err := c.claimOperation(f.ctx)
	if err != nil || !ok || op.ID != id {
		t.Fatal("claim", err, ok)
	}
	raw, ok := op.Payload[poweredOffRepairKey].(string)
	req, err := clusterbootstrap.ParseOriginalEngineRepair(raw)
	if !ok || err != nil || req != previous.host.Request {
		t.Fatal("lost original host binding", err)
	}
	_ = c.failOperation(f.ctx, op, errors.New("fixture interruption"))
	if _, err = store.retryClusterOperation(f.ctx, "fixture", id); err != nil {
		t.Fatal("retry", err)
	}
	op, ok, err = c.claimOperation(f.ctx)
	if err != nil || !ok || op.ID != id || op.Payload[poweredOffRepairKey] != raw {
		t.Fatal("retry lost original binding", err)
	}
	step := func(name string) {
		op.CurrentStep = "node:" + r.NodeID + ":" + name
		f.exec(t, `UPDATE engine.cluster_operations SET current_step=$2 WHERE id=$1`, id, op.CurrentStep)
	}
	step("delete_member_node")
	node := clusterControllerNode{ID: r.NodeID, Name: r.NodeName}
	for _, mode := range []string{"normal", "other Node", "other Ubuntu", "other cluster", "proxy 404", "absent", "terminating", "stale lease", "lost deletion"} {
		t.Run(mode, func(t *testing.T) {
			deletes := 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, reqHTTP *http.Request) {
				if store.db.Stats().InUse != 0 {
					t.Error("SQL connection held during native operation")
				}
				_, ns, n := automaticRecoveryNativeFixture()
				nm := clusterSSHStorageMap(ns, "metadata")
				nm["uid"] = r.KubeSystemUID
				if mode == "other cluster" {
					nm["uid"] = newClusterUUID()
				}
				switch reqHTTP.URL.Path {
				case "/api/v1/namespaces/kube-system":
					_ = json.NewEncoder(w).Encode(ns)
				case "/api/v1/nodes/" + r.NodeName:
					if reqHTTP.Method == http.MethodDelete {
						deletes++
						var options map[string]any
						if json.NewDecoder(reqHTTP.Body).Decode(&options) != nil || nestedMap(options, "preconditions")["uid"] != r.NodeUID || nestedMap(options, "preconditions")["resourceVersion"] != "84" {
							t.Error("unfenced deletion")
						}
						if mode == "lost deletion" {
							w.WriteHeader(503)
							return
						}
						w.WriteHeader(202)
						_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": "v1", "kind": "Status", "status": "Success"})
						return
					}
					if mode == "absent" || mode == "proxy 404" {
						w.WriteHeader(404)
						if mode == "absent" {
							_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": "v1", "kind": "Status", "status": "Failure", "reason": "NotFound", "code": 404, "details": map[string]any{"kind": "nodes", "name": r.NodeName}})
						}
						return
					}
					meta := clusterSSHStorageMap(n, "metadata")
					meta["uid"], meta["name"], meta["resourceVersion"] = r.NodeUID, r.NodeName, "84"
					if mode == "other Node" {
						meta["uid"] = newClusterUUID()
					}
					if mode == "terminating" {
						meta["deletionTimestamp"] = time.Now().UTC().Format(time.RFC3339)
					}
					machine := "a30b45008a83495b882f8bb05d41335c"
					if mode == "other Ubuntu" {
						machine = "b30b45008a83495b882f8bb05d41335c"
					}
					n["status"] = map[string]any{"nodeInfo": map[string]any{"machineID": machine}}
					_ = json.NewEncoder(w).Encode(n)
				default:
					t.Error("unexpected request")
					w.WriteHeader(500)
				}
			}))
			defer server.Close()
			runner := &kubernetesClusterStepRunner{db: store.db, controllerHolder: c.holder, namespace: "borealis", kube: &kubernetesAPIClient{baseURL: server.URL, httpClient: server.Client()}}
			if mode == "stale lease" {
				runner.controllerHolder = "old-holder"
			}
			err := runner.Run(f.ctx, op, clusterControllerStep{Name: op.CurrentStep, NodeID: node.ID}, []clusterControllerNode{node})
			allow := mode == "normal" || mode == "absent" || mode == "terminating"
			expectDeletes := 0
			if mode == "normal" || mode == "lost deletion" {
				expectDeletes = 1
			}
			if (err == nil) != allow || deletes != expectDeletes {
				t.Fatalf("delete calls=%d err=%v", deletes, err)
			}
			if mode == "absent" || mode == "normal" || mode == "proxy 404" || mode == "terminating" {
				step("verify_member_removed")
				err = runner.checkPoweredOffRepairNode(f.ctx, op, node, false)
				if (err == nil) != (mode == "absent") || (errors.Is(err, errOriginalRepairNodeStillPresent) != (mode == "normal" || mode == "terminating")) {
					t.Fatal("unexpected absence read", err)
				}
				step("delete_member_node")
			}
		})
	}
	nodes, err := c.activeNodes(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	op.CurrentStep = "verify_quorum"
	f.exec(t, `UPDATE engine.cluster_operations SET current_step=$2 WHERE id=$1`, op.ID, op.CurrentStep)
	if err = c.completeOperation(f.ctx, op, nodes); err != nil {
		t.Fatal("settle fixture removal", err)
	}
	f.exec(t, `UPDATE engine.cluster_nodes SET membership_state='Active',application_state='active',drain_reason=NULL WHERE id=$1`, r.NodeID)
	if _, err = store.retryClusterOperation(f.ctx, "fixture", old); !errors.Is(err, errClusterConflict) {
		t.Fatal("stale request reached replacement member", err)
	}

}
