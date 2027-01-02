package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// Start with genuine settled preparation custody, then use the normal controller
// for every admission transition. Only external Kubernetes/native observations
// are doubled; SQL, action manifests, quorum parsing, soak and settlement execute
// their production implementations.
func TestClusterSSHPreparedAdmissionWorkflowPostgres(t *testing.T) {
	for _, mode := range []string{"protected pair", "pair completes", "expired health window", "interrupted storage read", "legacy unreserved apply completes", "second target fails after first activation", "endpoints fail after both activations", "authority drifts after both activations", "final operator config", "final malformed observation", "final asynchronous policy", "final missing standby", "final excluded standby", "final credential expiry"} {
		t.Run(mode, func(t *testing.T) {
			protected := mode == "protected pair"
			finalFailure := strings.HasPrefix(mode, "final ")
			healthExpiry := mode == "expired health window"
			completes := protected || healthExpiry || mode == "interrupted storage read" || mode == "pair completes" || mode == "legacy unreserved apply completes"
			lateFailure := mode == "endpoints fail after both activations" || mode == "authority drifts after both activations"
			var origin *expansionFence
			if protected {
				initial := newExpansionTrial().origin
				initial.Epoch = 1
				origin = &initial
			}
			f, source, targets := newSSHPreparedAuthorityFixture(t, false, origin)
			if protected {
				f.exec(t, `UPDATE engine.cluster_operations SET payload_json=jsonb_set(payload_json::jsonb,'{require_member_boot}','true')::text WHERE id=$1`, f.op.ID)
				refreshPreparedFixture(t, &f)
			}
			f = recoveryTransportSQLExercise(t, f)
			for _, target := range f.targets {
				preparedAdmissionCompletionMemberCleanup(t, f, target.Binding.TargetID)
			}
			original, _, err := f.c.loadClusterSSHPreparedAuthority(f.ctx, f.op)
			if err != nil {
				t.Fatal(err)
			}
			n := newPreparedMembershipNativeForProof(t, source, original, targets, "", clusterbootstrap.MembershipQuorumProofVersion)
			n.before = func(ctx context.Context) error { return recoveryProgressSQLPoolAvailable(ctx, f) }
			n.closeHook = func(ctx context.Context, _ int) error { return recoveryProgressSQLPoolAvailable(ctx, f) }
			base := n.runner.kube.httpClient.Transport
			nodes := sshMembershipNativeFixture(source, targets, "/api/v1/nodes")
			nodesByName, deployments := map[string]map[string]any{}, map[string]map[string]any{}
			for _, item := range anySlice(nodes["items"]) {
				node := item.(map[string]any)
				metadata := clusterSSHStorageMap(node, "metadata")
				name := cleanText(metadata["name"])
				metadata["resourceVersion"] = "1"
				clusterSSHStorageMap(metadata, "labels")["borealis.io/etcd-leader"] = fmt.Sprint(name == source.Source.Members[0].Name)
				nodesByName[name] = node
			}
			for _, target := range original.receipt.Targets {
				name := target.Prejoin.Receipt.Node.Hostname
				deployment, _ := testTunnelDeployment(name)
				// Observe the selected slot after promotion. The renderer can
				// already have requested one replica. Exercise that no-op path
				// as well as the dormant slot that still needs conditional scale.
				if mode != "pair completes" {
					clusterSSHStorageMap(deployment, "spec")["replicas"] = 0
					deployment["status"] = map[string]any{"observedGeneration": 2}
				}
				deployments[name] = deployment
			}
			tunnelPatches := map[string]int{}
			var mu sync.Mutex
			jobs, pods := map[string]map[string]any{}, map[string]map[string]any{}
			deleted := map[string]bool{}
			var actions []string
			var healthReads int
			var operationObject map[string]any
			var activated, failed, reconciled, artifactPatches, cnpgPatches, endpointReads int
			cnpgUID := newClusterUUID()
			var cnpgPolicy any
			if protected {
				cnpgPolicy = requiredCNPGSynchronousPolicy()
				cnpgUID = origin.Database
			}
			var missingStandby, excludedStandby bool
			n.runner.admissionReplicationRead = func(context.Context) ([]clusterAutomaticRecoveryDatabaseRow, error) {
				rows := admissionReplicationFixture(cnpgPolicy != nil)
				if missingStandby {
					rows = rows[:1]
				} else if excludedStandby {
					for i := range rows {
						rows[i].Standbys.String = "ANY 1 (borealis-postgres-2)"
					}
					rows[1].Sync.String = "async"
				}
				return rows, nil
			}
			artifactReplicas := int64(1)
			interrupted := false
			const volume = "pvc-admission-artifacts"
			const operationCollection = "/apis/engine.borealis.io/v1alpha1/namespaces/borealis/borealisclusteroperations"
			const jobCollection = "/apis/batch/v1/namespaces/borealis/jobs"
			const deploymentCollection = "/apis/apps/v1/namespaces/borealis/deployments"
			respond := func(request *http.Request, code int, value any) (*http.Response, error) {
				raw, err := json.Marshal(value)
				if err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(raw)), ContentLength: int64(len(raw)), Request: request}, nil
			}
			n.runner.kube.httpClient.Transport = bootstrapRoundTripper(func(request *http.Request) (response *http.Response, err error) {
				injectedEOF := false
				defer func() {
					if err != nil && !(injectedEOF && err == io.EOF) {
						t.Error("external admission boundary", request.Method, request.URL.Path, err)
					}
				}()
				if err := recoveryProgressSQLPoolAvailable(request.Context(), f); err != nil {
					return nil, err
				}
				mu.Lock()
				defer mu.Unlock()
				path, method := request.URL.Path, request.Method
				var submitted map[string]any
				if request.Body != nil {
					raw, err := io.ReadAll(request.Body)
					closeErr := request.Body.Close()
					if err != nil || closeErr != nil {
						return nil, errors.Join(err, closeErr)
					}
					request.Body = io.NopCloser(bytes.NewReader(raw))
					if err := json.Unmarshal(raw, &submitted); err != nil {
						return nil, err
					}
				}
				switch {
				case path == "/api/v1/nodes" && method == http.MethodGet:
					if request.URL.Query().Get("labelSelector") == "borealis.io/etcd-leader=true" {
						return respond(request, http.StatusOK, map[string]any{"items": []any{nodesByName[source.Source.Members[0].Name]}})
					}
					return respond(request, http.StatusOK, nodes)
				case strings.HasPrefix(path, "/api/v1/nodes/"):
					name := strings.TrimPrefix(path, "/api/v1/nodes/")
					node := nodesByName[name]
					if node == nil {
						return nil, fmt.Errorf("foreign Node %q", name)
					}
					if method == http.MethodPatch {
						metadata := clusterSSHStorageMap(node, "metadata")
						patch := nestedMap(submitted, "metadata")
						if deployments[name] == nil || patch["uid"] != metadata["uid"] || patch["resourceVersion"] != metadata["resourceVersion"] {
							return nil, errors.New("Node mutation lost exact target UID/version")
						}
						for key, value := range nestedMap(patch, "labels") {
							clusterSSHStorageMap(metadata, "labels")[key] = value
						}
						metadata["resourceVersion"] = fmt.Sprint(coerceInt64(metadata["resourceVersion"]) + 1)
					} else if method != http.MethodGet {
						return nil, errors.New("unexpected Node method")
					}
					return respond(request, http.StatusOK, node)
				case path == jobCollection && method == http.MethodPost:
					container := anySlice(nestedMap(nestedMap(nestedMap(submitted, "spec"), "template"), "spec")["containers"])[0].(map[string]any)
					args := clusterStringSlice(container["args"])
					if len(args) != 5 || args[2] != clusterbootstrap.PreparedAdmissionVerb {
						return base.RoundTrip(request)
					}
					command, err := clusterbootstrap.DecodePreparedAdmissionRequest(args[4])
					if err != nil {
						return nil, err
					}
					name := command.Receipt.Node.Hostname
					var exact bool
					for _, target := range original.receipt.Targets {
						exact = exact || reflect.DeepEqual(command.Expected, target.Prejoin.Expected) && reflect.DeepEqual(command.Receipt, target.Prejoin.Receipt)
					}
					if !exact || command.StartBefore <= time.Now().Unix() || nestedMap(nestedMap(nestedMap(submitted, "spec"), "template"), "spec")["nodeName"] != name {
						return nil, errors.New("native action lost exact settled identity or deadline")
					}
					var reserved bool
					proofs := int64(12)
					if protected {
						// Fresh proof before reservation, then after SQL and
						// quorum closure/reopening before native actions.
						proofs += 12
					}
					if err := f.c.store.db.QueryRowContext(request.Context(), `SELECT current_step='apply_membership' AND error_text=$2 FROM engine.cluster_operations WHERE id=$1`, f.op.ID, clusterSSHPreparedAdmissionRunning).Scan(&reserved); err != nil || !reserved || int64(n.posts.Load()) != proofs {
						t.Fatal("application action lacked the original reservation or preceding two complete proof rounds", err)
					}
					actions = append(actions, name+":"+command.Action)
					metadata := clusterSSHStorageMap(submitted, "metadata")
					jobName := cleanText(metadata["name"])
					if jobs[jobName] != nil {
						return nil, errors.New("native action replayed deterministic Job")
					}
					metadata["uid"] = newClusterUUID()
					submitted["status"] = map[string]any{"succeeded": 1, "conditions": []any{map[string]any{"type": "Complete", "status": "True"}}}
					if mode == "second target fails after first activation" && activated == 1 && command.Action == "RedeployRevision" {
						failed++
						submitted["status"] = map[string]any{"failed": 1, "conditions": []any{map[string]any{"type": "Failed", "status": "True"}}}
					}
					labels := clusterSSHStorageMap(clusterSSHStorageMap(nodesByName[name], "metadata"), "labels")
					if command.Action == "ExitApplicationDrain" {
						for _, role := range []string{"control-plane", "edge", "scheduler", "postgres-primary"} {
							if labels["borealis.io/"+role+"-eligible"] != "true" {
								return nil, errors.New("native activation preceded role readiness")
							}
						}
						labels["borealis.io/application-state"] = "active"
						activated++
					} else if command.Action == "EnterApplicationDrain" {
						labels["borealis.io/application-state"] = "drained"
					} else if command.Action == "ReconcilePreparedAdmissionStopped" {
						reconciled++
					}
					jobs[jobName] = submitted
					pod := sshJoinSourcePod(t, submitted, newClusterUUID(), "")
					// A joining Engine can run out of lease time between checks
					// after promotion. Lose only the first target's third read.
					if healthExpiry && command.Action == "InspectHealth" {
						healthReads++
						if healthReads == 3 {
							submitted["status"] = map[string]any{"failed": 1, "conditions": []any{map[string]any{"type": "Failed", "status": "True"}}}
							status := clusterSSHStorageMap(pod, "status")
							status["phase"] = "Failed"
							c := anySlice(status["containerStatuses"])[0].(map[string]any)
							exit := clusterSSHStorageMap(clusterSSHStorageMap(c, "state"), "terminated")
							exit["exitCode"], exit["reason"] = clusterbootstrap.PreparedHealthWindowExit, "Error"
						}
					}
					pods[cleanText(metadata["uid"])] = pod
					return respond(request, http.StatusCreated, submitted)
				case strings.HasPrefix(path, jobCollection+"/"):
					name := strings.TrimPrefix(path, jobCollection+"/")
					job := jobs[name]
					if job == nil {
						return base.RoundTrip(request)
					}
					if method == http.MethodDelete {
						if nestedMap(submitted, "preconditions")["uid"] != nestedMap(job, "metadata")["uid"] || submitted["propagationPolicy"] != "Foreground" {
							return nil, errors.New("failed Job cleanup lost exact UID")
						}
						deleted[name] = true
						delete(pods, cleanText(nestedMap(job, "metadata")["uid"]))
						return respond(request, http.StatusOK, map[string]any{})
					}
					if deleted[name] {
						return respond(request, http.StatusNotFound, map[string]any{"kind": "Status", "code": 404})
					}
					return respond(request, http.StatusOK, job)
				case path == "/api/v1/namespaces/borealis/pods":
					uid := strings.TrimPrefix(request.URL.Query().Get("labelSelector"), "batch.kubernetes.io/controller-uid=")
					for name, job := range jobs {
						if nestedMap(job, "metadata")["uid"] == uid {
							items := []any{}
							if !deleted[name] {
								items = append(items, pods[uid])
							}
							return respond(request, http.StatusOK, map[string]any{"apiVersion": "v1", "kind": "PodList", "metadata": map[string]any{}, "items": items})
						}
					}
					return base.RoundTrip(request)
				case path == "/api/v1/namespaces/kube-system":
					return base.RoundTrip(request)
				case path == operationCollection || strings.HasPrefix(path, operationCollection+"/"+f.op.ID):
					if method == http.MethodPost {
						operationObject = submitted
						metadata := clusterSSHStorageMap(operationObject, "metadata")
						metadata["uid"], metadata["resourceVersion"], metadata["generation"] = newClusterUUID(), "1", 1
						return respond(request, http.StatusCreated, operationObject)
					}
					if operationObject == nil {
						return respond(request, http.StatusNotFound, map[string]any{"kind": "Status", "code": 404})
					}
					if method == http.MethodPatch {
						for key, value := range submitted {
							operationObject[key] = value
						}
					}
					return respond(request, http.StatusOK, operationObject)
				case path == "/apis/postgresql.cnpg.io/v1/namespaces/borealis/clusters/borealis-postgres":
					if method == http.MethodPatch {
						cnpgPatches++
						if cnpgPatches == 1 {
							if !sourceJSONEqual(submitted, map[string]any{"spec": map[string]any{"instances": 3}}) {
								return nil, errors.New("database scaling changed durability before standbys existed")
							}
						} else {
							cnpgPolicy = nestedMap(nestedMap(submitted, "spec"), "postgresql")["synchronous"]
							if !sourceJSONEqual(cnpgPolicy, requiredCNPGSynchronousPolicy()) || nestedMap(submitted, "metadata")["uid"] != cnpgUID {
								return nil, errors.New("database scaling lost required durability or original resource")
							}
						}
					}
					return respond(request, http.StatusOK, admissionCNPGFixture(cnpgUID, cnpgPolicy))
				case path == "/api/v1/namespaces/borealis/persistentvolumeclaims/"+clusterSharedArtifactPVCName:
					return respond(request, http.StatusOK, map[string]any{"spec": map[string]any{"volumeName": volume, "accessModes": []any{"ReadWriteMany"}}, "status": map[string]any{"phase": "Bound"}})
				case path == "/api/v1/persistentvolumes/"+volume:
					return respond(request, http.StatusOK, map[string]any{"spec": map[string]any{"claimRef": map[string]any{"namespace": "borealis", "name": clusterSharedArtifactPVCName}, "accessModes": []any{"ReadWriteMany"}, "csi": map[string]any{"driver": clusterLonghornCSIDriver, "volumeHandle": volume}}})
				case path == "/apis/longhorn.io/v1beta2/namespaces/"+clusterLonghornNamespace+"/volumes/"+volume:
					if method == http.MethodPatch {
						artifactReplicas = coerceInt64(nestedMap(submitted, "spec")["numberOfReplicas"])
						artifactPatches++
					} else if mode == "interrupted storage read" && artifactPatches == 1 && !interrupted {
						interrupted, injectedEOF = true, true
						return nil, io.EOF
					}
					return respond(request, http.StatusOK, map[string]any{"spec": map[string]any{"numberOfReplicas": artifactReplicas, "accessMode": "rwx"}, "status": map[string]any{"robustness": "healthy", "kubernetesStatus": map[string]any{"namespace": "borealis", "pvcName": clusterSharedArtifactPVCName, "pvName": volume}}})
				case path == "/apis/longhorn.io/v1beta2/namespaces/"+clusterLonghornNamespace+"/replicas":
					var replicas []any
					for name := range nodesByName {
						replicas = append(replicas, map[string]any{"spec": map[string]any{"nodeID": name, "healthyAt": "2026-11-12T00:00:00Z", "desireState": "running"}, "status": map[string]any{"currentState": "running"}})
					}
					return respond(request, http.StatusOK, map[string]any{"items": replicas})
				case path == deploymentCollection:
					for name, deployment := range deployments {
						if strings.Contains(request.URL.Query().Get("labelSelector"), "borealis.io/engine-node="+name+",") {
							return respond(request, http.StatusOK, map[string]any{"apiVersion": "apps/v1", "kind": "DeploymentList", "metadata": map[string]any{}, "items": []any{deployment}})
						}
					}
					return nil, errors.New("deployment selection lost exact target")
				case strings.HasPrefix(path, deploymentCollection+"/wireguard-tunnel-"):
					name := strings.TrimPrefix(path, deploymentCollection+"/wireguard-tunnel-")
					deployment := deployments[name]
					if deployment == nil {
						return nil, errors.New("foreign deployment mutation")
					}
					if method == http.MethodPatch {
						tunnelPatches[name]++
						metadata, patch := clusterSSHStorageMap(deployment, "metadata"), nestedMap(submitted, "metadata")
						replicas, ok := nestedMap(submitted, "spec")["replicas"].(float64)
						if !ok || (replicas != 0 && replicas != 1) || patch["uid"] != metadata["uid"] || patch["resourceVersion"] != metadata["resourceVersion"] {
							return nil, errors.New("tunnel scale lost replica or Deployment precondition")
						}
						spec := clusterSSHStorageMap(deployment, "spec")
						if coerceInt64(spec["replicas"]) != int64(replicas) {
							generation := coerceInt64(metadata["generation"]) + 1
							metadata["generation"], metadata["resourceVersion"] = generation, fmt.Sprint(generation+3)
							spec["replicas"] = replicas
							status := map[string]any{"observedGeneration": generation}
							if replicas == 1 {
								for _, key := range []string{"replicas", "updatedReplicas", "readyReplicas", "availableReplicas"} {
									status[key] = 1
								}
							}
							deployment["status"] = status
						}
					}
					return respond(request, http.StatusOK, deployment)
				case path == "/apis/discovery.k8s.io/v1/namespaces/borealis/endpointslices":
					endpointReads++
					if mode == "authority drifts after both activations" {
						f.exec(t, `UPDATE engine.cluster_onboarding_credentials SET ciphertext=ciphertext||'changed' WHERE target_id=$1`, original.receipt.Targets[0].TargetID)
					}
					if mode == "endpoints fail after both activations" {
						return respond(request, http.StatusServiceUnavailable, map[string]any{"kind": "Status", "code": 503})
					}
					return respond(request, http.StatusOK, map[string]any{"items": []any{map[string]any{"endpoints": []any{map[string]any{"conditions": map[string]any{"ready": true}}}}}})
				}
				if method != http.MethodGet {
					return nil, fmt.Errorf("unexpected mutation %s %s", method, path)
				}
				return respond(request, http.StatusServiceUnavailable, map[string]any{"kind": "Status", "code": 503})
			})
			n.runner.soak = 2 * time.Millisecond
			if mode == "interrupted storage read" {
				n.runner.jobPollInterval = time.Millisecond
			}
			n.runner.recordOperationSoak = f.c.recordOperationSoak
			f.c.runner = n.runner
			f.c.maxIdleConnections = 1
			f.c.store.db.SetMaxOpenConns(1)
			if mode == "legacy unreserved apply completes" {
				// Older controllers could stop between the step advance and the run reservation.
				f.exec(t, `UPDATE engine.cluster_operations SET current_step='apply_membership' WHERE id=$1 AND COALESCE(error_text,'')=''`, f.op.ID)
			}
			wantPatches := 2
			if protected {
				// A real reserved operation and signed source. The external
				// CNPG and synchronous sender observations are simulated.
				wantPatches = 0
				n.runner.protected = &expansionWriter{origin: *origin}
				n.runner.db = f.c.store.db
				n.runner.membership = &protectedMembership{origin: *origin, check: func(ctx context.Context) error { return recoveryProgressSQLPoolAvailable(ctx, f) }}
				if err = f.c.runSSHPreparedAdmissionParent(f.ctx, f.op); err != nil || n.posts.Load() != 12 || activated != 0 || cnpgPatches != 0 || len(actions) != 0 {
					t.Fatal("initial reservation touched workload or database", err, n.posts.Load(), activated, cnpgPatches)
				}
				refreshPreparedFixture(t, &f)
				f.exec(t, `UPDATE engine.cluster_state SET config_json=jsonb_set(config_json::jsonb,'{expansion_drain}',to_jsonb($1::text),false)::text WHERE id=1`, expansionWire(origin.transition(f.op.ID, false)))
				n.runner.membership = &protectedMembership{owner: operationOwner{ID: f.op.ID, Attempt: f.op.Attempt, Holder: f.c.holder, Generation: 9}, origin: *origin, check: func(ctx context.Context) error {
					return n.runner.verifyAdmissionDatabase(ctx)
				}}
			}
			for _, expectedStep := range []string{"verify_quorum", "complete"} {
				if expectedStep == "complete" {
					runtime, err := n.runner.runtimeDatabaseState(f.ctx, 1)
					if err != nil || activated != 2 || cnpgPatches != wantPatches {
						t.Fatal("database and workloads before final observation", err)
					}
					f.exec(t, clusterRuntimeDatabaseUpdateSQL, "Healthy", marshalClusterJSON(runtime), time.Now().Unix())
					switch mode {
					case "final operator config":
						f.exec(t, `UPDATE engine.cluster_state SET config_json=jsonb_set(config_json::jsonb,'{future,identifier}','9007199254740992'::jsonb)::text WHERE id=1`)
					case "final malformed observation":
						f.exec(t, `UPDATE engine.cluster_state SET config_json=jsonb_set(config_json::jsonb,'{database_runtime,ready_instances}','"3"'::jsonb)::text WHERE id=1`)
					case "final asynchronous policy":
						cnpgPolicy = nil
					case "final missing standby":
						missingStandby = true
					case "final excluded standby":
						excludedStandby = true
					case "final credential expiry":
						f.exec(t, `UPDATE engine.cluster_onboarding_credentials SET expires_at=0 WHERE target_id=$1`, f.targets[0].Binding.TargetID)
					}
				}
				if protected {
					refreshPreparedFixture(t, &f)
					if err := f.c.runSSHPreparedAdmissionParent(f.ctx, f.op); err != nil {
						t.Fatal("protected controller", expectedStep, err)
					}
					if expectedStep == "complete" {
						expectedStep = clusterActivateMemberBoot
					}
				} else if err := f.c.runOnce(f.ctx); err != nil {
					t.Fatal("normal controller", expectedStep, err)
				}
				var state, step, reason, pointer, payload string
				var attempt int64
				if err := f.c.store.db.QueryRowContext(f.ctx, `SELECT o.state,o.current_step,COALESCE(o.error_text,''),COALESCE(s.active_operation_id,''),o.payload_json,o.attempt FROM engine.cluster_operations o CROSS JOIN engine.cluster_state s WHERE o.id=$1 AND s.id=1`, f.op.ID).Scan(&state, &step, &reason, &pointer, &payload, &attempt); err != nil {
					t.Fatal(err)
				}
				if finalFailure && expectedStep == "complete" {
					var members, credentials int
					err := f.c.store.db.QueryRowContext(f.ctx, `SELECT (SELECT count(*) FROM engine.cluster_nodes WHERE membership_state='Active'),(SELECT count(*) FROM engine.cluster_onboarding_credentials)`).Scan(&members, &credentials)
					if err != nil || state != "running" || step != "verify_quorum" || reason != clusterSSHPreparedAdmissionBlocked || pointer != f.op.ID || payload != original.payload || members != 1 || credentials != 2 || activated != 2 {
						t.Fatal("unsafe final settlement", mode, state, step, members, credentials, err)
					}
					wantPosts := int64(12)
					wantPhase := "original_prepared_authority"
					if mode == "final asynchronous policy" || mode == "final missing standby" || mode == "final excluded standby" {
						wantPosts = 24
						wantPhase = "final_database_replication"
					}
					var message string
					err = f.c.store.db.QueryRowContext(f.ctx, `SELECT message FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='ssh_prepared_admission_blocked' ORDER BY id DESC LIMIT 1`, f.op.ID).Scan(&message)
					if err != nil || int64(n.posts.Load()) != wantPosts || !strings.Contains(message, "phase="+wantPhase+" ") {
						t.Fatal("unexpected rejection boundary", mode, n.posts.Load(), message, err)
					}

					return
				}
				if payload != original.payload || attempt != f.op.Attempt {
					t.Fatal("normal path changed original operation custody")
				}
				if !completes && !finalFailure && expectedStep == "verify_quorum" {
					wantActivated, wantFailed := 1, 1
					if lateFailure {
						wantActivated, wantFailed = 2, 0
					}
					if state != "running" || step != "apply_membership" || reason != clusterSSHPreparedAdmissionBlocked || pointer != f.op.ID || activated != wantActivated || failed != wantFailed || reconciled != wantFailed || len(deleted) != wantFailed {
						t.Fatal("partial activation not durably contained", state, step, reason, activated, failed, reconciled, len(deleted), actions)
					}
					before := maps.Clone(tunnelPatches)
					posts, actionCount, events := n.posts.Load(), len(actions), f.events(t)
					if err := f.c.runOnce(f.ctx); err != nil || n.posts.Load() != posts || len(actions) != actionCount || f.events(t) != events || !maps.Equal(before, tunnelPatches) {
						t.Fatal("blocked controller replayed admission", err)
					}
					break
				}
				if step != expectedStep || reason != "" || expectedStep != "complete" && (state != "running" || pointer != f.op.ID) || expectedStep == "complete" && (state != "succeeded" || pointer != "") {
					t.Fatal("normal controller stopped before expected transition", expectedStep, state, step, reason, actions)
				}
			}
			for _, target := range original.receipt.Targets {
				name := target.Prejoin.Receipt.Node.Hostname
				labels := nestedMap(nestedMap(nodesByName[name], "metadata"), "labels")
				wantApplication, wantRole, wantReplicas := "active", "true", int64(1)
				if !completes {
					wantApplication, wantRole, wantReplicas = "drained", "false", 0
				}
				if completes {
					want := 1
					if mode == "pair completes" {
						want = 0
					}
					if tunnelPatches[name] != want {
						t.Fatal("unexpected tunnel scale count", name, tunnelPatches[name], want)
					}
				}
				if labels["borealis.io/application-state"] != wantApplication || coerceInt64(nestedMap(deployments[name], "spec")["replicas"]) != wantReplicas {
					t.Fatal("pair application/workload state inconsistent", name, labels)
				}
				for _, role := range []string{"control-plane", "edge", "scheduler", "postgres-primary"} {
					if labels["borealis.io/"+role+"-eligible"] != wantRole {
						t.Fatal("pair role state inconsistent", name, labels)
					}
				}
			}
			var expectedActions []string
			for _, target := range original.receipt.Targets {
				expectedActions = append(expectedActions, target.Prejoin.Receipt.Node.Hostname+":RunK3sProbeConformance")
			}
			for index, target := range original.receipt.Targets {
				name := target.Prejoin.Receipt.Node.Hostname
				if mode == "second target fails after first activation" && index == 1 {
					expectedActions = append(expectedActions, name+":RedeployRevision", name+":ReconcilePreparedAdmissionStopped")
					for _, contained := range original.receipt.Targets {
						expectedActions = append(expectedActions, contained.Prejoin.Receipt.Node.Hostname+":EnterApplicationDrain")
					}
					break
				}
				for actionIndex, action := range []string{"RedeployRevision", "InspectCandidateHealth", "InspectCandidateHealth", "PromoteCandidate", "InspectHealth", "InspectHealth", "InspectHealth", "InspectHealth", "ExitApplicationDrain"} {
					if healthExpiry && index == 0 && actionIndex == 6 {
						expectedActions = append(expectedActions, name+":InspectHealth", name+":ReconcilePreparedAdmissionStopped")
					}
					expectedActions = append(expectedActions, name+":"+action)
				}
			}
			if lateFailure {
				for _, target := range original.receipt.Targets {
					expectedActions = append(expectedActions, target.Prejoin.Receipt.Node.Hostname+":EnterApplicationDrain")
				}
			}
			if !reflect.DeepEqual(actions, expectedActions) {
				t.Fatal("production action order lost paired barrier, health/soak or stopped-producer containment", actions, expectedActions)
			}
			var members, joined, credentials, soakStarts, soakElapsed int
			if err := f.c.store.db.QueryRowContext(f.ctx, `SELECT (SELECT count(*) FROM engine.cluster_nodes WHERE membership_state='Active'),(SELECT count(*) FROM engine.cluster_onboarding_targets WHERE operation_id=$1 AND state='joined' AND current_step='complete'),(SELECT count(*) FROM engine.cluster_onboarding_credentials p JOIN engine.cluster_onboarding_targets t ON t.id=p.target_id WHERE t.operation_id=$1),(SELECT count(*) FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='operation_soak_started'),(SELECT count(*) FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='operation_soak_elapsed')`, f.op.ID).Scan(&members, &joined, &credentials, &soakStarts, &soakElapsed); err != nil {
				t.Fatal(err)
			}
			if protected {
				if members != 3 || joined != 2 || credentials != 0 || activated != 2 || soakStarts != 6 || soakElapsed != 6 || cnpgPatches != 0 || n.posts.Load() != 36 || endpointReads != 2 || n.active.Load() != 0 {
					t.Fatal("protected membership custody or soak", members, joined, credentials, activated, soakStarts, soakElapsed, cnpgPatches, n.posts.Load(), endpointReads)
				}
				refreshPreparedFixture(t, &f)
				tx, err := f.c.store.db.BeginTx(f.ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer rollbackQuietly(tx)
				started, history, unknown, err := readPreparedJobs(f.ctx, tx, origin.Installation, n.runner.membership.owner)
				if err != nil || !started || len(history) != len(expectedActions) || unknown != nil {
					t.Fatal("incomplete native execution fence", err, len(history))
				}
				for _, result := range history {
					if result.Result != "complete" || result.JobUID == "" || result.PodUID == "" || !errors.Is(result.Charge.issue(f.ctx, tx, "ssh_pair_native", time.Now().Unix()), errExpansionHeld) {
						t.Fatal("accepted repeated native effect")
					}
				}
				var pending bool
				if err := tx.QueryRowContext(f.ctx, `SELECT status='Pending Quorum' AND active_operation_id=$1 FROM engine.cluster_state WHERE id=1`, f.op.ID).Scan(&pending); err != nil || !pending {
					t.Fatal("premature healthy state", err)
				}
				boot, done, err := f.c.readAdmittedBootAuthority(f.ctx, tx, f.op)
				if err != nil || len(done) != 3 || len(boot.Members) != 3 || boot.OperationID != f.op.ID {
					t.Fatal("missing staged boot authority", err, len(done))
				}
				for _, member := range boot.Members {
					if verified, present := done[member.NodeID]; !present || verified {
						t.Fatal("misattributed member boot confirmation")
					}
				}
				if err = tx.Rollback(); err != nil {
					t.Fatal(err)
				}
				exerciseProtectedBoot(t, f, boot, original)
				return
			}
			if completes {
				// The ordinary next controller pass observes all three active members
				// and the expanded database after the reservation has cleared.
				if err := f.c.runOnce(f.ctx); err != nil {
					t.Fatal("post-admission reconciliation", err)
				}
				var status string
				var active, desired int
				if err := f.c.store.db.QueryRowContext(f.ctx, `SELECT status,active_size,desired_size FROM engine.cluster_state WHERE id=1 AND active_operation_id IS NULL`).Scan(&status, &active, &desired); err != nil || status != "Healthy" || active != 3 || desired != 3 {
					t.Fatal("final cluster", status, active, desired, err)
				}
				wantStops := 0
				if healthExpiry {
					wantStops = 1
				}
				if members != 3 || joined != 2 || credentials != 0 || activated != 2 || failed != 0 || reconciled != wantStops || len(deleted) != wantStops || n.posts.Load() != 24 || endpointReads != 2 || soakStarts != 6 || soakElapsed != 6 {
					t.Fatal("complete operation lacks full admission/soak/custody", members, joined, credentials, activated, failed, reconciled, n.posts.Load(), endpointReads, soakStarts, soakElapsed, actions)
				}
			} else {
				wantSoaks := 3
				if lateFailure {
					wantSoaks = 6
				}
				if members != 1 || joined != 0 || credentials != 2 || soakStarts != wantSoaks || soakElapsed != wantSoaks || n.posts.Load() != 12 {
					t.Fatal("partial operation released custody or claimed completion", members, joined, credentials, soakStarts, soakElapsed, n.posts.Load())
				}
			}
			if (mode == "interrupted storage read" && !interrupted) || artifactPatches != 1 || artifactReplicas != 3 || cnpgPatches != wantPatches || n.active.Load() != 0 || f.c.store.db.Stats().InUse != 0 {
				t.Fatal("admission lost storage scaling or HTTP/SQL cleanup", artifactPatches, artifactReplicas, cnpgPatches, n.active.Load(), f.c.store.db.Stats().InUse)
			}
		})
	}
}
