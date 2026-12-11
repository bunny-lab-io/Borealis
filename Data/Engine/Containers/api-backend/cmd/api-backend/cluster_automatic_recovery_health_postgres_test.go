package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestClusterAutomaticRecoveryPostgresNativeNodeAuthority(t *testing.T) {
	for _, mode := range []string{"partial health", "holder before", "holder after", "expiry before", "expiry after", "cluster after", "drain after", "node after", "logical cluster mismatch", "runner mismatch", "target mismatch", "first close after", "last close after", "cancel close after", "first client expiry after", "last client expiry after"} {
		t.Run(mode, func(t *testing.T) {
			f := newAutomaticRecoveryPostgresFixture(t)
			r := f.reserve(t)
			b, namespace, node := automaticRecoveryNativeFixture()
			b.ClusterID, b.NodeID, b.NodeName, b.NodeUID, b.Controller = r.ClusterID, r.NodeID, r.NodeName, r.NodeUID, r.Controller
			b.KubeSystemUID = r.KubeSystemUID
			clusterSSHStorageMap(namespace, "metadata")["uid"] = r.KubeSystemUID
			clusterSSHStorageMap(node, "metadata")["name"], clusterSSHStorageMap(node, "metadata")["uid"] = b.NodeName, b.NodeUID
			var calls atomic.Int32
			changeAuthority := func() {
				var query string
				var args []any
				switch mode {
				case "holder before", "holder after":
					query, args = `UPDATE engine.cluster_application_leases SET holder='replacement' WHERE name=$1`, []any{clusterControllerLeaseName}
				case "expiry before", "expiry after":
					query, args = `UPDATE engine.cluster_application_leases SET expires_at=1 WHERE name=$1`, []any{clusterControllerLeaseName}
				case "cluster after":
					query, args = `UPDATE engine.cluster_state SET cluster_id=$1 WHERE id=1`, []any{newClusterUUID()}
				case "drain after":
					query, args = `UPDATE engine.cluster_nodes SET application_state='drained',drain_reason='operator' WHERE id=$1`, []any{b.NodeID}
				case "node after":
					query, args = `UPDATE engine.cluster_nodes SET node_name='replaced' WHERE id=$1`, []any{b.NodeID}
				}
				if query != "" {
					if _, err := f.c.controller.store.db.ExecContext(f.ctx, query, args...); err != nil {
						t.Error(err)
					}
				}
			}
			if strings.HasSuffix(mode, " before") {
				changeAuthority()
			}
			// Restore the logical row for the fixture's exact-identity cleanup.
			if mode == "cluster after" {
				t.Cleanup(func() { f.exec(t, `UPDATE engine.cluster_state SET cluster_id=$1 WHERE id=1`, r.ClusterID) })
			}
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				call := calls.Add(1)
				if f.c.controller.store.db.Stats().InUse != 0 {
					t.Error("database connection retained during native health GET")
				}
				if request.Method != http.MethodGet {
					t.Error("native observation attempted mutation")
				}
				if call == 4 && strings.HasSuffix(mode, " after") {
					changeAuthority()
				}
				object := namespace
				if request.URL.Path == "/api/v1/nodes/"+b.NodeName {
					object = node
				} else if request.URL.Path != "/api/v1/namespaces/kube-system" {
					t.Error("unexpected native endpoint", request.URL.Path)
				}
				_ = json.NewEncoder(w).Encode(object)
			}))
			defer server.Close()
			client := server.Client()
			expiry := strings.Contains(mode, "client expiry")
			if expiry {
				// The fixed private request and observation both have a five-second
				// ceiling. Only a shorter borrowed client deadline expires first.
				client.Timeout = 500 * time.Millisecond
			}
			var observation context.Context
			var expired atomic.Bool
			state := func() string {
				var raw string
				err := f.c.controller.store.db.QueryRowContext(f.ctx, `SELECT json_build_array(
 (SELECT to_jsonb(c) FROM engine.cluster_state c WHERE id=1),
 (SELECT json_agg(to_jsonb(n) ORDER BY n.id) FROM engine.cluster_nodes n),
 (SELECT json_agg(to_jsonb(o) ORDER BY o.id) FROM engine.cluster_operations o),
 (SELECT json_agg(to_jsonb(e) ORDER BY e.id) FROM engine.cluster_operation_events e),
 (SELECT json_agg(to_jsonb(l) ORDER BY l.name) FROM engine.cluster_application_leases l))::text`).Scan(&raw)
				if err != nil {
					t.Fatal(err)
				}
				return raw
			}
			var beforeState string
			if expiry {
				beforeState = state()
			}
			base := client.Transport
			var active, closes atomic.Int64
			closed, release := make(chan struct{}), make(chan struct{})
			var unblock sync.Once
			defer unblock.Do(func() { close(release) })
			transport := &cohortMembershipTransport{roundTrip: func(request *http.Request) (*http.Response, error) {
				response, err := base.RoundTrip(request)
				if response != nil && response.Body != nil {
					active.Add(1)
					response.Body = &cohortMembershipBody{response.Body, func() error {
						defer active.Add(-1)
						n := closes.Add(1)
						if f.c.controller.store.db.Stats().InUse != 0 {
							t.Error("database connection retained during native health cleanup")
						}
						if mode == "cancel close after" && n == 4 {
							close(closed)
							<-release
						}
						if mode == "first close after" && n == 1 || mode == "last close after" && n == 4 {
							return errors.New("synthetic private native response cleanup failure")
						}
						if mode == "first client expiry after" && n == 1 || mode == "last client expiry after" && n == 4 {
							childDeadline, childOK := request.Context().Deadline()
							outerDeadline, outerOK := observation.Deadline()
							if !childOK || !outerOK || !childDeadline.Before(outerDeadline) || request.Context().Err() != nil {
								t.Error("fixture did not isolate live shorter client request")
							}
							<-request.Context().Done()
							if observation.Err() != nil || f.ctx.Err() != nil {
								t.Error("client expiry consumed enclosing observation lifetime")
							}
							if _, _, err := readClusterAutomaticRecoverySnapshot(observation, f.c.controller.store.db, b.Controller); err != nil {
								t.Error("SQL authority expired with client request", err)
							}
							expired.Store(true)
						}
						return nil
					}}
				}
				return response, err
			}}
			client.Transport = transport
			runner := &kubernetesClusterStepRunner{controllerHolder: r.Controller, kube: &kubernetesAPIClient{baseURL: server.URL, httpClient: client}}
			f.c.controller.runner = runner
			defer func() {
				if active.Load() != 0 || transport.idleCalls.Load() != 0 || client.Transport != transport || runner.kube.httpClient != client {
					t.Error("native health escaped cleanup or changed shared transport")
				}
			}()
			if mode == "logical cluster mismatch" {
				b.ClusterID = newClusterUUID()
			}
			if mode == "runner mismatch" {
				runner.controllerHolder = "other"
			}
			target := clusterControllerNode{ID: r.NodeID, Name: r.NodeName, ApplicationState: "active"}
			if mode == "target mismatch" {
				target.ID = newClusterUUID()
			}
			observer := f.c.nodeHealthObserver(b)
			if expiry {
				observer = f.c.nativeHealthObserver(b, func(ctx context.Context, kube *kubernetesAPIClient) (clusterAutomaticRecoveryHealth, error) {
					observation = ctx
					return readClusterAutomaticRecoveryNodeHealth(ctx, kube.getClusterAutomaticRecoveryJSON, b)
				})
			}
			if mode == "cancel close after" {
				ctx, cancel := context.WithCancel(f.ctx)
				defer cancel()
				type result struct {
					health clusterAutomaticRecoveryHealth
					err    error
				}
				done := make(chan result, 1)
				go func() { health, err := observer(ctx, target); done <- result{health, err} }()
				joined := false
				defer func() {
					cancel()
					unblock.Do(func() { close(release) })
					if !joined {
						select {
						case <-done:
						case <-time.After(5 * time.Second):
							t.Error("native health did not join released cleanup")
						}
					}
				}()
				select {
				case <-closed:
				case got := <-done:
					joined = true
					t.Fatal("native health returned before cleanup gate", got)
				case <-ctx.Done():
					t.Fatal("native health never reached cleanup gate")
				}
				cancel()
				select {
				case got := <-done:
					joined = true
					t.Fatal("native health escaped cancellation before cleanup joined", got)
				case <-time.After(25 * time.Millisecond):
				}
				unblock.Do(func() { close(release) })
				select {
				case got := <-done:
					joined = true
					if got.err == nil || got.health != (clusterAutomaticRecoveryHealth{}) || calls.Load() != 4 || closes.Load() != 4 {
						t.Fatal("cancelled cleanup retained health", got)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("native health did not join cleanup")
				}
				return
			}
			if mode != "partial health" {
				health, err := observer(f.ctx, target)
				if err == nil || health != (clusterAutomaticRecoveryHealth{}) {
					t.Fatal("changed authority retained health", health, err)
				}
				if !strings.HasSuffix(mode, " after") && calls.Load() != 0 {
					t.Fatal("unowned native health reached Kubernetes")
				}
				if expiry {
					if !expired.Load() || calls.Load() != 4 || closes.Load() != 4 {
						t.Fatal("client expiry missed complete native read or joined cleanup")
					}
					// A fresh observation owns fresh accounting on the same borrowed
					// client. The failed observation must neither escape nor poison it.
					health, err := observer(f.ctx, target)
					if err != nil || health != (clusterAutomaticRecoveryHealth{NodeName: b.NodeName, NodeUID: b.NodeUID, Node: true}) ||
						calls.Load() != 8 || closes.Load() != 8 || client.Timeout != 500*time.Millisecond || state() != beforeState {
						t.Fatal("client expiry changed sibling observation, borrowed client or SQL state", health, err)
					}
					f.assertInert(t, r.OperationID)
				}
				return
			}
			seed, err := f.c.Observe(f.ctx, r.OperationID, f.observer(t, true))
			if err != nil || seed.HealthySince == 0 {
				t.Fatal("healthy fixture interval missing", seed, err)
			}
			next, err := f.c.Observe(f.ctx, r.OperationID, observer)
			if err != nil || next.Phase != "recovering" || next.HealthySince != 0 || next.RecoveredAt != 0 ||
				next.RecoveryDeadline != r.RecoveryDeadline || next.NodeUID != r.NodeUID || calls.Load() != 4 {
				t.Fatal("partial native proof advanced automatic recovery", next, err)
			}
			f.assertInert(t, r.OperationID)
		})
	}
}

func TestClusterAutomaticIsolationPostgresOriginalMajority(t *testing.T) {
	for _, mode := range []string{"isolated", "enter maintenance", "late operator action", "late return", "new admission", "uncertain old checkpoint", "unknown", "recovered", "second unavailable", "flapping peer", "replaced suspect", "replaced peer", "lease changed", "operator intervened", "operator drain", "legacy admission"} {
		t.Run(mode, func(t *testing.T) {
			f := newAutomaticRecoveryPostgresFixture(t)
			c := f.c.controller
			previous := ""
			if mode == "new admission" || mode == "uncertain old checkpoint" {
				previous = f.reserve(t).OperationID
				newID := newClusterUUID()
				f.exec(t, `INSERT INTO engine.cluster_operations(id,kind,state,current_step,requested_by,payload_json,attempt,created_at,updated_at)
					SELECT $2,kind,state,current_step,requested_by,payload_json,attempt,created_at,updated_at FROM engine.cluster_operations WHERE id=$1`, f.admissionID, newID)
				f.exec(t, `INSERT INTO engine.cluster_operation_events(operation_id,cluster_id,event_type,state,message,details_json,created_at)
					SELECT $2,cluster_id,event_type,state,message,jsonb_set(details_json::jsonb,'{admitted_members,operation_id}',to_jsonb($2::text))::text,created_at
					FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='membership_admitted'`, f.admissionID, newID)
				f.exec(t, `UPDATE engine.cluster_state SET config_json=jsonb_set(config_json::jsonb,'{current_admission_operation_id}',to_jsonb($1::text))::text WHERE id=1`, newID)
				t.Cleanup(func() {
					f.exec(t, `DELETE FROM engine.cluster_operation_events WHERE operation_id=$1`, newID)
					f.exec(t, `DELETE FROM engine.cluster_operations WHERE id=$1`, newID)
				})
				if mode == "uncertain old checkpoint" {
					f.exec(t, `UPDATE engine.cluster_operations SET current_step='withdraw_failed_restore_roles' WHERE id=$1`, previous)
				}
			}
			s, _, err := readClusterAutomaticRecoverySnapshot(f.ctx, c.store.db, c.holder)
			if err != nil {
				t.Fatal(err)
			}
			members, err := readAutomaticRecoveryAdmittedNodes(f.ctx, c.store.db, s, c.holder)
			if err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				call := calls.Add(1)
				if mode == "late operator action" && call == 16 {
					if _, err := c.store.db.ExecContext(f.ctx, `UPDATE engine.cluster_state SET active_operation_id=$1 WHERE id=1`, newClusterUUID()); err != nil {
						t.Error(err)
					}
				}
				if r.Method != http.MethodGet || c.store.db.Stats().InUse != 0 {
					t.Error("outage detection held SQL or attempted a mutation")
				}
				_, namespace, node := automaticRecoveryNativeFixture()
				if r.URL.Path == "/api/v1/namespaces/kube-system" {
					clusterSSHStorageMap(namespace, "metadata")["uid"] = members[0].KubeSystemUID
					if call == 8 {
						switch mode {
						case "lease changed":
							_, err := c.store.db.ExecContext(f.ctx, `UPDATE engine.cluster_application_leases SET holder='successor' WHERE name=$1`, clusterControllerLeaseName)
							if err != nil {
								t.Error(err)
							}
						case "operator intervened":
							_, err := c.store.db.ExecContext(f.ctx, `UPDATE engine.cluster_state SET active_operation_id=NULL WHERE id=1`)
							if err != nil {
								t.Error(err)
							}
						}
					}
					_ = json.NewEncoder(w).Encode(namespace)
					return
				}
				for _, b := range members {
					if r.URL.Path != "/api/v1/nodes/"+b.NodeName {
						continue
					}
					uid, ready := b.NodeUID, "True"
					if b.NodeID == f.nodeID {
						ready = "False"
						switch mode {
						case "unknown":
							ready = "Unknown"
						case "late return":
							if call > 8 {
								ready = "True"
							}
						case "recovered":
							ready = "True"
						case "replaced suspect":
							uid = newClusterUUID()
						}
					} else {
						switch mode {
						case "second unavailable":
							ready = "Unknown"
						case "flapping peer":
							if call > 4 {
								ready = "False"
							}
						case "replaced peer":
							uid = newClusterUUID()
						}
					}
					meta := clusterSSHStorageMap(node, "metadata")
					meta["name"], meta["uid"] = b.NodeName, uid
					node["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": ready}}}
					_ = json.NewEncoder(w).Encode(node)
					return
				}
				http.NotFound(w, r)
			}))
			defer server.Close()
			runner := &kubernetesClusterStepRunner{controllerHolder: c.holder, kube: &kubernetesAPIClient{baseURL: server.URL, httpClient: server.Client()}}
			switch mode {
			case "operator drain":
				f.exec(t, `UPDATE engine.cluster_nodes SET application_state='drained',drain_reason='operator' WHERE id=$1`, f.nodeID)
			case "legacy admission":
				f.exec(t, `UPDATE engine.cluster_state SET config_json='{}' WHERE id=1`)
			}
			if mode == "enter maintenance" || mode == "late operator action" || mode == "late return" {
				err = c.reconcileAutomaticIsolation(f.ctx, runner, f.nodeID)
				if (err == nil) != (mode == "enter maintenance") {
					t.Fatalf("maintenance entry: %v", err)
				}
				var id, step, app, reason string
				if err := c.store.db.QueryRowContext(f.ctx, `SELECT o.id,o.current_step,n.application_state,COALESCE(n.drain_reason,'')
					FROM engine.cluster_operations o JOIN engine.cluster_nodes n ON n.id=o.target_node_id
					WHERE o.kind='node_maintenance' AND o.target_node_id=$1`, f.nodeID).Scan(&id, &step, &app, &reason); err != nil {
					t.Fatal(err)
				}
				if mode != "enter maintenance" {
					if mode == "late return" {
						if err := c.reconcileAutomaticIsolation(f.ctx, runner, ""); err != nil {
							t.Fatal(err)
						}
						pending, err := automaticRecoveryPending(f.ctx, c.store.db)
						if err != nil || pending {
							t.Fatal("healthy original still blocks next outage", err, pending)
						}
					}
					if step != clusterAutomaticRecoveryStep || app != "active" || reason != "" {
						t.Fatalf("stale maintenance entry: %s %s %s", step, app, reason)
					}
					return
				}
				if step != automaticDispatchWithdrawn || app != "drained" || reason != automaticDrainReason(id) {
					t.Fatal(step, app, reason)
				}
				if err := c.reconcileAutomaticIsolation(f.ctx, runner, f.nodeID); err != nil || calls.Load() != 16 {
					t.Fatalf("repeated effects: %v (%d requests)", err, calls.Load())
				}
				if _, err := c.store.cancelClusterOperation(f.ctx, "admission-test", id); err == nil {
					t.Fatal("generic cancellation released an automatic drain")
				}
				return
			}
			err = c.recordAutomaticIsolation(f.ctx, runner, f.nodeID)
			if mode == "uncertain old checkpoint" {
				if err != nil || calls.Load() != 0 {
					t.Fatalf("uncertain checkpoint failed to fence detection: %v, calls=%d", err, calls.Load())
				}
				return
			}
			want := mode == "isolated" || mode == "unknown" || mode == "new admission"
			if (err == nil) != want {
				t.Fatalf("isolation result = %v", err)
			}
			wantCount := 0
			if want {
				wantCount = 1
			}
			var count int
			if err := c.store.db.QueryRowContext(f.ctx, `SELECT count(*) FROM engine.cluster_operation_events WHERE cluster_id=$1 AND event_type='automatic_recovery_observation_started' AND operation_id<>$2`, s.ClusterID, previous).Scan(&count); err != nil || count != wantCount {
				t.Fatalf("incident count %d: %v", count, err)
			}
			if !want {
				return
			}
			var operation, uid, raw string
			if err := c.store.db.QueryRowContext(f.ctx, `SELECT operation_id,details_json::jsonb->>'node_uid',details_json::jsonb->>'ready_peer_ids'
				FROM engine.cluster_operation_events WHERE cluster_id=$1 AND event_type='automatic_recovery_observation_started' AND operation_id<>$2`, s.ClusterID, previous).Scan(&operation, &uid, &raw); err != nil {
				t.Fatal(err)
			}
			var peers []string
			if json.Unmarshal([]byte(raw), &peers) != nil || len(peers) != 2 || peers[0] == peers[1] || uid != f.health.NodeUID {
				t.Fatalf("wrong identities in outage receipt: %s %s", uid, raw)
			}
			for _, id := range peers {
				if id == f.nodeID || clusterNodeByID(s.Nodes, id).Name == "" {
					t.Fatal("unexpected witness", id)
				}
			}
			f.assertInert(t, operation)
			if err := c.recordAutomaticIsolation(f.ctx, runner, f.nodeID); err != nil || calls.Load() != 8 {
				t.Fatalf("duplicate outage observation: %v (%d calls)", err, calls.Load())
			}
		})
	}
}
