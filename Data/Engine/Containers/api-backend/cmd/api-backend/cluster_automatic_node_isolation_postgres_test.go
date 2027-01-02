package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAutomaticNodeIsolationPostgresFencesAndAcknowledgement(t *testing.T) {
	for _, mode := range []string{"normal", "lost response", "same-name replacement", "different drain", "peer unavailable", "lease takeover", "operator recovery", "replaced after reserve", "missing after lost response", "proxy 404", "redirect", "malformed receipt", "manual recovery", "original returns", "wrong Ubuntu machine", "original roles drift", "host receipt", "host storage trial", "host replacement after startup", "host replacement after storage", "host surviving edge", "host automatic exit", "host no enrollments", "host takeover", "host foreign pod", "host ambiguous readback", "host readback after k3s restart", "host three preflight failures", "host retry succeeds", "host three unapplied", "host crash before publication", "host three unconfirmed deliveries", "host terminating job", "host power off after grant", "host power off during readback", "host power off after failed readbacks"} {
		t.Run(mode, func(t *testing.T) {
			f := newAutomaticRecoveryPostgresFixture(t)
			r := f.reserve(t)
			c := f.c.controller
			s, _, err := readClusterAutomaticRecoverySnapshot(f.ctx, c.store.db, c.holder)
			if err != nil {
				t.Fatal(err)
			}
			members, err := readAutomaticRecoveryAdmittedNodes(f.ctx, c.store.db, s, c.holder)
			if err != nil {
				t.Fatal(err)
			}
			f.exec(t, `UPDATE engine.cluster_nodes SET application_state='drained',drain_reason=$2 WHERE id=$1`, r.NodeID, automaticDrainReason(r.OperationID))
			f.exec(t, `UPDATE engine.cluster_operations SET current_step=$2 WHERE id=$1`, r.OperationID, automaticDispatchWithdrawn)
			f.exec(t, `INSERT INTO engine.cluster_operation_events(operation_id,cluster_id,event_type,state,message,details_json,created_at)
				VALUES($1,$2,$3,'waiting','test',json_build_object('admission_id',$4::text,'host_action_dispatched',false)::text,1)`, r.OperationID, r.ClusterID, automaticDispatchWithdrawn, r.AdmissionID)
			const machine = "a30b45008a83495b882f8bb05d41335c"
			hostTest := strings.HasPrefix(mode, "host ")
			returns := hostTest || mode == "original returns" || mode == "wrong Ubuntu machine" || mode == "original roles drift"
			if returns {
				admissionProof := map[string]any{"targets": []any{map[string]any{"target_id": r.NodeID, "prejoin": map[string]any{"receipt": map[string]any{"node": map[string]any{"hostname": r.NodeName, "node_uid": r.NodeUID, "machine_id": machine}}}}}}
				f.exec(t, `UPDATE engine.cluster_operations SET payload_json=jsonb_set(payload_json::jsonb,'{ssh_preparation}',$2::jsonb)::text WHERE id=$1`, f.admissionID, marshalClusterJSON(admissionProof))
				f.exec(t, `UPDATE engine.cluster_operation_events e SET details_json=jsonb_set(e.details_json::jsonb,'{admitted_members,payload_sha256}',
                    to_jsonb(encode(sha256(convert_to(o.payload_json,'UTF8')),'hex')))::text FROM engine.cluster_operations o WHERE e.operation_id=o.id AND o.id=$1 AND e.event_type='membership_admitted'`, f.admissionID)
			}
			var mu sync.Mutex
			returned := false
			labels := map[string]any{"borealis.io/application-state": "active"}
			annotations := map[string]any{}
			uid, version := r.NodeUID, "123"
			patches, redirected := 0, 0
			host := originalRepairAPIFixture{crUID: newClusterUUID(), projectedStep: automaticOriginalReturned}
			missing := false
			if mode == "different drain" {
				annotations["borealis.io/drain-reason"] = "operator"
			}
			if mode == "same-name replacement" {
				uid = newClusterUUID()
			}
			edgeOwner := activeRoleTransferOwners(s.Nodes, map[string]bool{r.NodeID: true})[0]
			edgeReady, edgeRead := false, false
			edgePath := maintenanceAPIOwnerPrefix + "deployments/" + nodeWorkloadDeploymentName("wireguard-tunnel", edgeOwner)
			edgeUID, pgUID := newClusterUUID(), newClusterUUID()
			standbys := 2
			denied, badEdge := "", ""
			var edgeVersion int64
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if c.store.db.Stats().InUse != 0 {
					t.Error("SQL connection held during Kubernetes request")
				}
				if (mode == "host surviving edge" || mode == "host automatic exit" || mode == "host no enrollments") && req.Method == http.MethodGet {
					role, roleNode := "wireguard-tunnel", edgeOwner
					matchPath := edgePath
					for _, app := range []string{"traefik-edge", "wireguard-tunnel", "job-scheduler"} {
						p := maintenanceAPIOwnerPrefix + "deployments/" + nodeWorkloadDeploymentName(app, r.NodeName)
						if req.URL.Path == p {
							role, roleNode, matchPath = app, r.NodeName, p
						}
					}
					if req.URL.Path == denied {
						http.Error(w, "sensitive rejected object", http.StatusForbidden)
						return
					}
					switch req.URL.Path {
					case clusterSSHStoragePostgresPath:
						_ = json.NewEncoder(w).Encode(admissionCNPGFixture(pgUID, requiredCNPGSynchronousPolicy()))
						return
					case "/apis/coordination.k8s.io/v1/namespaces/kube-system/leases/borealis-cluster-vip":
						edgeVersion++
						writeRoleTransferLease(w, edgeOwner, edgeVersion, time.Now().UTC())
						return
					case matchPath:
						switch badEdge {
						case "redirect":
							http.Redirect(w, req, "/redirect", http.StatusTemporaryRedirect)
							return
						case "duplicate":
							_, _ = w.Write([]byte(`{"kind":"Deployment","kind":"Deployment"}`))
							return
						}
						edgeRead = true
						ready := 0
						if edgeReady {
							ready = 1
						}
						pin := roleNode
						if badEdge == "wrong returning scheduler" && role == "job-scheduler" {
							pin = edgeOwner
						}
						status := map[string]any{"replicas": 1, "observedGeneration": 1, "readyReplicas": ready, "availableReplicas": ready, "updatedReplicas": 1}
						if roleNode == r.NodeName && role == "job-scheduler" {
							switch badEdge {
							case "old pod still ready":
								status["replicas"] = 2
							case "old pod terminating":
								status["terminatingReplicas"] = 1
							case "rollout total unavailable":
								delete(status, "replicas")
							}
						}
						labels := map[string]any{"borealis.io/engine-node": roleNode, "app.kubernetes.io/name": role, "borealis.io/node-workload": "true", "borealis.io/update-candidate": "false", "borealis.io/traffic-state": "active"}
						pinTerm := map[string]any{"matchExpressions": []any{map[string]any{"key": "kubernetes.io/hostname", "operator": "In", "values": []string{pin}}}}
						affinity := map[string]any{"nodeAffinity": map[string]any{"requiredDuringSchedulingIgnoredDuringExecution": map[string]any{"nodeSelectorTerms": []any{pinTerm}}}}
						_ = json.NewEncoder(w).Encode(map[string]any{
							"apiVersion": "apps/v1", "kind": "Deployment",
							"metadata": map[string]any{"name": nodeWorkloadDeploymentName(role, roleNode), "namespace": "borealis", "uid": edgeUID, "resourceVersion": "17", "generation": 1, "labels": labels},
							"spec":     map[string]any{"replicas": 1, "template": map[string]any{"spec": map[string]any{"affinity": affinity}}},
							"status":   status,
						})
						return
					}
				}
				if hostTest && host.serve(t, w, req, r, mode) {
					return
				}
				if req.URL.Path == "/redirect" {
					redirected++
					w.WriteHeader(500)
					return
				}
				_, ns, n := automaticRecoveryNativeFixture()
				clusterSSHStorageMap(ns, "metadata")["uid"] = r.KubeSystemUID
				if req.URL.Path == "/api/v1/namespaces/kube-system" && req.Method == http.MethodGet {
					_ = json.NewEncoder(w).Encode(ns)
					return
				}
				for _, b := range members {
					if req.URL.Path != "/api/v1/nodes/"+b.NodeName {
						continue
					}
					meta := clusterSSHStorageMap(n, "metadata")
					meta["name"], meta["uid"] = b.NodeName, b.NodeUID
					ready := "True"
					if b.NodeID == r.NodeID {
						ready = "Unknown"
						if returned {
							ready = "True"
						}
						if missing {
							w.WriteHeader(404)
							if mode != "proxy 404" {
								_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": "v1", "kind": "Status", "reason": "NotFound", "status": "Failure", "code": 404, "details": map[string]any{"name": b.NodeName, "kind": "nodes"}})
							}
							return
						}
						if req.Method == http.MethodPatch {
							patches++
							if mode == "redirect" {
								http.Redirect(w, req, "/redirect", 307)
								return
							}
							var patch map[string]any
							if err := json.NewDecoder(req.Body).Decode(&patch); err != nil {
								t.Error(err)
								w.WriteHeader(400)
								return
							}
							m := nestedMap(patch, "metadata")
							if req.Header.Get("Content-Type") != "application/merge-patch+json" || m["uid"] != uid || m["resourceVersion"] != version {
								t.Error("patch lacked native preconditions")
								w.WriteHeader(409)
								return
							}
							for k, v := range nestedMap(m, "labels") {
								labels[k] = v
							}
							for k, v := range nestedMap(m, "annotations") {
								annotations[k] = v
							}
							version = "124"
							if mode == "malformed receipt" {
								_, _ = w.Write([]byte("{}{}"))
								return
							}
							if mode == "lost response" || mode == "missing after lost response" {
								w.WriteHeader(503)
								return
							}
						}
						meta["uid"], meta["resourceVersion"], meta["labels"], meta["annotations"] = uid, version, labels, annotations
					} else if mode == "peer unavailable" {
						ready = "False"
					}
					n["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": ready}}}
					if b.NodeID == r.NodeID && returned {
						value := machine
						if mode == "wrong Ubuntu machine" {
							value = "b30b45008a83495b882f8bb05d41335c"
						}
						n["status"].(map[string]any)["nodeInfo"] = map[string]any{"machineID": value, "bootID": "a-new-boot"}
					}
					_ = json.NewEncoder(w).Encode(n)
					return
				}
				http.NotFound(w, req)
			}))
			defer server.Close()
			runner := &kubernetesClusterStepRunner{namespace: "borealis", actionImage: "registry.example/borealis@sha256:" + strings.Repeat("a", 64), controllerHolder: c.holder, kube: &kubernetesAPIClient{baseURL: server.URL, httpClient: server.Client()}}
			runner.admissionReplicationRead = func(context.Context) ([]clusterAutomaticRecoveryDatabaseRow, error) {
				return admissionReplicationFixture(true)[:standbys], nil
			}

			if mode == "operator recovery" {
				f.exec(t, `UPDATE engine.cluster_state SET active_operation_id=$1 WHERE id=1`, newClusterUUID())
			}
			err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID)
			state := func() (step, active string) {
				t.Helper()
				if err := c.store.db.QueryRowContext(f.ctx, `SELECT o.current_step,coalesce(c.active_operation_id,'') FROM engine.cluster_state c,engine.cluster_operations o WHERE c.id=1 AND o.id=$1`, r.OperationID).Scan(&step, &active); err != nil {
					t.Fatal(err)
				}
				return
			}
			switch mode {
			case "same-name replacement":
				if err != nil {
					t.Fatal(err)
				}
				step, active := state()
				if step != automaticOriginalMissing || active != "" || patches != 0 {
					t.Fatal(step, active, patches)
				}
				return
			case "different drain", "peer unavailable", "operator recovery":
				if err == nil {
					t.Fatal("unsafe target acquired authority")
				}
				step, _ := state()
				if step != automaticDispatchWithdrawn || patches != 0 {
					t.Fatal(step, patches)
				}
				return
			}
			step, active := state()
			if err != nil || active != r.OperationID || step != automaticWithdrawingNode || patches != 0 {
				t.Fatal("reserve", err, active, step, patches)
			}
			if op, claimed, err := c.claimOperation(f.ctx); err != nil || claimed {
				t.Fatal("generic runner claimed automatic repair", op, claimed, err)
			}
			if mode == "lease takeover" {
				f.exec(t, `UPDATE engine.cluster_application_leases SET holder='new-controller',expires_at=$2 WHERE name=$1`, clusterControllerLeaseName, time.Now().Unix()+60)
				if err := c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err != nil || patches != 0 {
					t.Fatal("former controller wrote to Node", err, patches)
				}
				c = &clusterController{store: c.store, holder: "new-controller", now: time.Now}
				runner.controllerHolder = c.holder
			}
			mu.Lock()
			if mode == "replaced after reserve" {
				uid = newClusterUUID()
			}
			missing = mode == "proxy 404"
			mu.Unlock()
			err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID)
			if mode == "replaced after reserve" {
				step, active = state()
				if err != nil || step != automaticOriginalMissing || active != "" || patches != 0 {
					t.Fatal(err, step, active, patches)
				}
				return
			}
			if mode == "redirect" || mode == "proxy 404" {
				if mode == "redirect" {
					if err := c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err == nil {
						t.Fatal("unexpected redirect success")
					}
					var count int
					if err := c.store.db.QueryRowContext(f.ctx, `SELECT count(*) FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='automatic_isolation_wait' AND details_json::jsonb->>'classification'='redirect_rejected' AND details_json::jsonb->>'native_write_may_have_occurred'='true'`, r.OperationID).Scan(&count); err != nil || count != 1 {
						t.Fatal("missing or repeated redirect diagnosis", err, count)
					}
				}
				step, active = state()
				if err == nil || step != automaticWithdrawingNode || active != r.OperationID || redirected != 0 {
					t.Fatal(err, step, active, redirected)
				}
				return
			}
			if mode == "lost response" || mode == "malformed receipt" || mode == "missing after lost response" {
				if err == nil {
					t.Fatal("lost response reported as confirmed")
				}
				step, active = state()
				if step != automaticWithdrawingNode || active != r.OperationID {
					t.Fatal("unconfirmed write released its reservation")
				}
				mu.Lock()
				missing = mode == "missing after lost response"
				mu.Unlock()
				err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID)
				if missing {
					step, active = state()
					if err != nil || step != automaticOriginalMissing || active != "" || patches != 1 {
						t.Fatal(err, step, active, patches)
					}
					return
				}
			}
			step, active = state()
			if err != nil || step != automaticAwaitOriginal || active != "" || patches != 1 || labels["borealis.io/application-state"] != "drained" || annotations["borealis.io/drain-reason"] != automaticDrainReason(r.OperationID) {
				t.Fatal("native withdrawal", err, step, active, patches, labels, annotations)
			}
			if returns {
				mu.Lock()
				returned = true
				if mode == "original roles drift" {
					labels["borealis.io/edge-eligible"] = "true"
					delete(annotations, "borealis.io/drain-reason")
				}
				mu.Unlock()
				err := c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID)
				step, active := state()
				switch mode {
				case "wrong Ubuntu machine":
					if err == nil || step != automaticAwaitOriginal || active != "" || patches != 1 {
						t.Fatal("accepted other OS installation", err, step, active, patches)
					}
				case "original roles drift":
					if err != nil || step != automaticWithdrawingNode || active != r.OperationID {
						t.Fatal("did not reserve renewed withdrawal", err, step, active)
					}
					if err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err != nil || patches != 2 {
						t.Fatal("did not restore original drain", err, patches)
					}
				default:
					if err != nil || step != automaticOriginalReturned || active != "" || patches != 1 {
						t.Fatal("original return", err, step, active, patches)
					}
					if hostTest {
						host.exercise(t, &mu, f, r, runner, labels, annotations, state, mode)
						switch mode {
						case "host replacement after startup":
							exercisePoweredOffRepair(t, f, r, c, originalDrainPersisted)
							return
						case "host replacement after storage":
							exerciseReturningAPIStorage(t, f, r, runner)
							exercisePoweredOffRepair(t, f, r, c, originalAPIStorageVerified)
							return
						case "host surviving edge", "host automatic exit", "host no enrollments":
							exerciseReturningAPIStorage(t, f, r, runner)
							for _, path := range []string{edgePath, "/apis/coordination.k8s.io/v1/namespaces/kube-system/leases/borealis-cluster-vip"} {
								mu.Lock()
								denied = path
								mu.Unlock()
								if err := c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err == nil || strings.Contains(err.Error(), "sensitive rejected object") {
									t.Fatalf("rejected read was accepted or disclosed: %v", err)
								}
							}
							var denials int
							if err := c.store.db.QueryRowContext(f.ctx, `SELECT count(DISTINCT details_json::jsonb->>'check') FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='automatic_isolation_wait' AND details_json::jsonb->>'classification'='access_rejected' AND details_json::jsonb->>'http_status'='403'`, r.OperationID).Scan(&denials); err != nil || denials != 2 {
								t.Fatal(denials, err)
							}
							mu.Lock()
							denied = ""
							mu.Unlock()
							if err := c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err == nil {
								t.Fatal("accepted unavailable surviving listener")
							}
							if step, active := state(); step != originalAPIStorageVerified || active != "" {
								t.Fatal(step, active)
							}
							mu.Lock()
							observed := edgeRead
							edgeReady = true
							mu.Unlock()
							if !observed {
								t.Fatal("did not observe WireGuard readiness")
							}
							for _, fault := range []string{"redirect", "duplicate", "wrong returning scheduler", "old pod still ready", "old pod terminating", "rollout total unavailable"} {
								mu.Lock()
								badEdge = fault
								mu.Unlock()
								if err := c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err == nil {
									t.Fatal("accepted invalid WireGuard response", fault)
								}
								if step, _ := state(); step != originalAPIStorageVerified {
									t.Fatal(step)
								}
							}
							mu.Lock()
							badEdge = ""
							followed := redirected
							mu.Unlock()
							if followed != 0 {
								t.Fatal("followed WireGuard redirect")
							}
							standbys = 1
							if err := c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err == nil {
								t.Fatal("accepted a returning Engine while a database standby was missing")
							}
							if step, active := state(); step != originalAPIStorageVerified || active != "" {
								t.Fatal("incomplete replication advanced the incident", step, active)
							}
							standbys = 2
							f.exec(t, `UPDATE engine.cluster_operation_events SET details_json=jsonb_set(details_json::jsonb,'{postgres_system_identifier}',to_jsonb('changed-writer'::text))::text WHERE operation_id=$1 AND event_type='membership_admitted'`, r.AdmissionID)
							if err := c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err == nil {
								t.Fatal("accepted a different PostgreSQL database")
							}
							if step, active := state(); step != originalAPIStorageVerified || active != "" {
								t.Fatal("changed writer advanced the incident", step, active)
							}
							f.exec(t, `UPDATE engine.cluster_operation_events SET details_json=jsonb_set(details_json::jsonb,'{postgres_system_identifier}',to_jsonb((SELECT system_identifier::text FROM pg_catalog.pg_control_system())))::text WHERE operation_id=$1 AND event_type='membership_admitted'`, r.AdmissionID)
							if err := c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err != nil {
								t.Fatal(err)
							}
							var count int
							if err := c.store.db.QueryRowContext(f.ctx, `SELECT count(*) FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type=$2 AND details_json::jsonb->>'vip_owner'=$3 AND details_json::jsonb->>'original_database_writer_verified'='true' AND details_json::jsonb->>'streaming_standbys_verified'='2' AND (details_json::jsonb->>'elapsed_ms')::bigint>0`, r.OperationID, survivingEdgeVerified, edgeOwner).Scan(&count); err != nil || count != 1 {
								t.Fatal(count, err)
							}
							exerciseReturningAgentAfterOffline(t, f, r, edgeOwner, mode)
							if mode == "host surviving edge" {
								exercisePoweredOffRepair(t, f, r, c, survivingEdgeVerified)
							}
							return
						case "host storage trial":
							exerciseReturningAPIStorage(t, f, r, runner)
						default:
							return
						}
						break
					}
					mu.Lock()
					returned = false
					mu.Unlock()
					if err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err != nil {
						t.Fatal(err)
					}
					if step, _ := state(); step != automaticAwaitOriginal {
						t.Fatal("return remained ready after a flap", step)
					}
				}
			}
			if mode == "manual recovery" || mode == "host storage trial" {
				queued, err := c.store.createClusterOperation(f.ctx, "admission-test", clusterMutation{Kind: "node_maintenance", TargetNodeID: r.NodeID, Payload: map[string]any{"action": "exit"}})
				if err != nil {
					t.Fatal(err)
				}
				op, ok, err := c.claimOperation(f.ctx)
				if err != nil || !ok || op.ID != queued["operation_id"] || op.Payload["supersedes_automatic_incident"] != r.OperationID {
					t.Fatal("manual recovery receipt missing", err, ok)
				}
				// The exit_drain step already succeeded before the health soak.
				f.exec(t, `UPDATE engine.cluster_nodes SET application_state='active',drain_reason=NULL WHERE id=$1`, r.NodeID)
				if err = c.completeOperation(f.ctx, op, nil); err != nil {
					t.Fatal(err)
				}
				pending, err := automaticRecoveryPending(f.ctx, c.store.db)
				if err != nil || pending {
					t.Fatal("completed exit still fences later outages", err, pending)
				}
			}
			for key := range clusterRoleLabels(false) {
				if labels[key] != "false" {
					t.Fatal("role still eligible", key)
				}
			}
		})
	}
}
