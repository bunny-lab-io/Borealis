package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestClusterSSHPreparedAdmissionJobCustody(t *testing.T) {
	for _, mode := range []string{"pod succeeds first", "job completes first", "pod replaced", "job replaced", "running exit failed", "pending terminated", "terminated reason changed", "cancel contains", "job transient", "pod transient", "job timeout", "pod timeout", "job disconnected", "job exhausted", "lost authority", "pod replaced after outage", "job forbidden"} {
		t.Run(mode, func(t *testing.T) {
			_, authority, _ := sshMembershipAuthorityFixture(t, false)
			transportFailure := mode == "job timeout" || mode == "pod timeout" || mode == "job disconnected"
			recovery := mode == "job transient" || mode == "pod transient" || transportFailure
			prepared := authority.receipt.Targets[0]
			request := clusterbootstrap.PreparedAdmissionRequest{
				Version: 1, Action: "InspectHealth", StartBefore: time.Now().Add(time.Minute).Unix(),
				Expected: prepared.Prejoin.Expected, Receipt: prepared.Prejoin.Receipt,
			}
			operation := clusterControllerOperation{ID: newClusterUUID(), Kind: "ssh_onboarding"}
			step := clusterControllerStep{Name: "admit:" + prepared.TargetID}
			node := clusterControllerNode{ID: prepared.TargetID, Name: prepared.Prejoin.Receipt.Node.Hostname}
			manifest := clusterActionJobManifest(clusterActionJobName(operation.ID, step.Name), "borealis", node.Name,
				"registry.example/node-manager@sha256:"+strings.Repeat("a", 64),
				[]string{"client", "--verb", clusterbootstrap.PreparedAdmissionVerb, "--prepared-admission", "fixture"}, operation.ID, step.Name)

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			var posts, deletes, reconciles, podReads, outages, checks atomic.Int64
			var diagnostic atomic.Pointer[string]
			ctx = context.WithValue(ctx, clusterSSHPreparationObserverKey{}, func(line string) { diagnostic.CompareAndSwap(nil, &line) })
			originalUID, originalPodUID := newClusterUUID(), newClusterUUID()
			reconcileUID, reconcilePodUID := newClusterUUID(), newClusterUUID()
			var original, reconcile map[string]any
			deleted := false
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.Method {
				case http.MethodPost:
					posts.Add(1)
					var job map[string]any
					if json.NewDecoder(r.Body).Decode(&job) != nil {
						t.Error("invalid Job manifest")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					metadata := clusterSSHStorageMap(job, "metadata")
					if strings.HasPrefix(cleanText(metadata["name"]), "borealis-reconcile-") {
						reconciles.Add(1)
						metadata["uid"], reconcile = reconcileUID, job
						job["status"] = map[string]any{"succeeded": 1, "conditions": []any{map[string]any{"type": "Complete", "status": "True"}}}
					} else {
						metadata["uid"], original = originalUID, job
						if !validClusterSSHSourceJob(job, manifest, originalUID) {
							t.Error("fixture Job differs from submitted manifest", validateClusterActionJobIdentity(job, manifest), nestedMap(job, "spec"), nestedMap(manifest, "spec"))
						}
						if mode == "job completes first" || recovery {
							job["status"] = map[string]any{"succeeded": 1, "conditions": []any{map[string]any{"type": "Complete", "status": "True"}}}
						} else {
							job["status"] = map[string]any{"active": 1}
						}
					}
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(job)
					return
				case http.MethodDelete:
					var options map[string]any
					_ = json.NewDecoder(r.Body).Decode(&options)
					if clusterSSHStorageMap(options, "preconditions")["uid"] != originalUID {
						t.Error("Job deletion lost exact UID precondition")
						w.WriteHeader(http.StatusConflict)
						return
					}
					if mode == "job replaced" {
						w.WriteHeader(http.StatusConflict) // API rejects deletion with the original UID.
						return
					}
					deletes.Add(1)
					deleted = true
					_ = json.NewEncoder(w).Encode(map[string]any{})
					return
				case http.MethodGet:
					if strings.HasPrefix(r.URL.Path, "/apis/batch/v1/") {
						name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
						if original != nil && name == cleanText(nestedMap(original, "metadata")["name"]) {
							if deleted {
								w.WriteHeader(http.StatusNotFound)
								_ = json.NewEncoder(w).Encode(map[string]any{"kind": "Status", "code": 404})
								return
							}
							if podReads.Load() == 1 {
								switch mode {
								case "job transient", "lost authority", "pod replaced after outage", "job exhausted", "job forbidden":
									if outages.Load() == 0 || mode == "job exhausted" || mode == "job forbidden" {
										outages.Add(1)
										if mode == "job forbidden" {
											w.WriteHeader(http.StatusForbidden)
										} else {
											w.WriteHeader(http.StatusServiceUnavailable)
										}
										return
									}
								}
							}
							if mode == "pod succeeds first" && podReads.Load() >= 2 {
								original["status"] = map[string]any{"succeeded": 1, "conditions": []any{map[string]any{"type": "Complete", "status": "True"}}}
							}
							if mode == "job replaced" && podReads.Load() > 0 {
								replacement := sourceActionCopy(t, original)
								clusterSSHStorageMap(replacement, "metadata")["uid"] = newClusterUUID()
								_ = json.NewEncoder(w).Encode(replacement)
								return
							}
							_ = json.NewEncoder(w).Encode(original)
							return
						}
						if reconcile != nil && name == cleanText(nestedMap(reconcile, "metadata")["name"]) {
							_ = json.NewEncoder(w).Encode(reconcile)
							return
						}
					}
					if r.URL.Path == "/api/v1/namespaces/borealis/pods" {
						selector := r.URL.Query().Get("labelSelector")
						switch selector {
						case "batch.kubernetes.io/controller-uid=" + originalUID:
							if deleted {
								_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": "v1", "kind": "PodList", "metadata": map[string]any{}, "items": []any{}})
								return
							}
							if mode == "pod transient" && podReads.Load() == 1 && outages.Load() == 0 {
								outages.Add(1)
								w.WriteHeader(http.StatusGatewayTimeout)
								return
							}
							if mode == "cancel contains" && podReads.Load() > 0 {
								cancel()
								w.WriteHeader(http.StatusServiceUnavailable)
								return
							}
							pod := sshJoinSourcePod(t, original, originalPodUID, "")
							status := clusterSSHStorageMap(pod, "status")
							if podReads.Add(1) == 1 {
								// First observation from the live failure: the action exited cleanly
								// before kubelet reported the Pod terminal.
								status["phase"] = "Running"
								container := anySlice(status["containerStatuses"])[0].(map[string]any)
								terminated := clusterSSHStorageMap(clusterSSHStorageMap(container, "state"), "terminated")
								switch mode {
								case "running exit failed":
									terminated["exitCode"] = 1
								case "pending terminated":
									status["phase"] = "Pending"
								case "terminated reason changed":
									terminated["reason"] = "private-process-message"
								}
							} else if mode == "pod replaced" || mode == "pod replaced after outage" {
								clusterSSHStorageMap(pod, "metadata")["uid"] = newClusterUUID()
							}
							_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": "v1", "kind": "PodList", "metadata": map[string]any{}, "items": []any{pod}})
							return
						case "batch.kubernetes.io/controller-uid=" + reconcileUID:
							_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": "v1", "kind": "PodList", "metadata": map[string]any{}, "items": []any{sshJoinSourcePod(t, reconcile, reconcilePodUID, "")}})
							return
						}
					}
				}
				t.Error("unexpected Kubernetes request", r.Method, r.URL.String())
				w.WriteHeader(http.StatusNotFound)
			}))
			defer server.Close()

			client := server.Client()
			if transportFailure {
				transport := client.Transport
				tracker := &clusterSSHMembershipHTTP{transport: clusterSSHPreparationConfigurationHTTP{bootstrapRoundTripper(func(req *http.Request) (*http.Response, error) {
					if req.Method == http.MethodGet && podReads.Load() == 1 && ((mode != "pod timeout" && strings.Contains(req.URL.Path, "/jobs/")) || (mode == "pod timeout" && req.URL.Query().Get("labelSelector") != "")) && outages.CompareAndSwap(0, 1) {
						if mode == "job disconnected" {
							return nil, syscall.ECONNREFUSED
						}
						return nil, context.DeadlineExceeded
					}
					return transport.RoundTrip(req)
				})}}
				client.Transport = tracker
				defer func() {
					if !tracker.clean() {
						t.Error("status timeout poisoned original authority or leaked a response")
					}
				}()
			}
			kube := &kubernetesAPIClient{baseURL: server.URL, token: "fixture", httpClient: client}
			runner := &kubernetesClusterStepRunner{namespace: "borealis", kube: kube, actionImage: "registry.example/node-manager@sha256:" + strings.Repeat("a", 64), jobPollInterval: time.Millisecond}
			cleanup := *kube
			bound := &clusterSSHPreparedAdmissionRuntime{authority: authority, cleanupKube: &cleanup, check: func(context.Context) error {
				checks.Add(1)
				if mode == "lost authority" {
					return errClusterConflict
				}
				return nil
			}}
			ctx = context.WithValue(ctx, clusterSSHPreparedAdmissionRuntimeKey{}, bound)
			err := runner.runClusterSSHPreparedAdmissionJob(ctx, operation, step, node, manifest, request)
			wantChecks, wantOutages := int64(0), int64(0)
			switch mode {
			case "job transient", "pod transient", "job timeout", "pod timeout", "job disconnected", "lost authority", "pod replaced after outage":
				wantChecks, wantOutages = 1, 1
			case "job exhausted":
				wantChecks, wantOutages = 5, 6
			case "job forbidden":
				wantOutages = 1
			}
			if checks.Load() != wantChecks || outages.Load() != wantOutages {
				t.Fatalf("authority checks=%d outages=%d, want %d/%d", checks.Load(), outages.Load(), wantChecks, wantOutages)
			}
			if mode == "pod succeeds first" || mode == "job completes first" || recovery {
				if err != nil || posts.Load() != 1 || deletes.Load() != 0 || reconciles.Load() != 0 {
					t.Fatal("successful Job custody failed", err, posts.Load(), deletes.Load(), reconciles.Load())
				}
				wantReads := int64(2)
				if mode == "pod succeeds first" {
					wantReads = 3
				}
				if podReads.Load() != wantReads || diagnostic.Load() != nil {
					t.Fatal("Job accepted without both final states or generated a spurious rejection", podReads.Load())
				}
			} else {
				if mode == "job replaced" {
					if err == nil || posts.Load() != 1 || deletes.Load() != 0 || reconciles.Load() != 0 {
						t.Fatal("replacement Job was adopted or removed")
					}
				} else if err == nil || posts.Load() != 2 || deletes.Load() != 1 || reconciles.Load() != 1 {
					t.Fatal("rejected Job not contained and reconciled", err, posts.Load(), deletes.Load(), reconciles.Load())
				}
				check := "admission_action_container_termination"
				switch mode {
				case "job exhausted", "job forbidden", "lost authority":
					check = "admission_job_read"
				case "pod replaced", "pod replaced after outage":
					check = "admission_pod_uid_continuity"
				case "job replaced":
					check = "admission_job_identity"
				case "cancel contains":
					check = "admission_pods_read"
				}
				line := diagnostic.Load()
				if line == nil {
					t.Fatal("missing Job rejection diagnostic")
				}
				if mode == "job exhausted" && !strings.Contains(*line, "read_reason=http_503 reobservations=5") {
					t.Fatal("missing exhaustion evidence", *line)
				}
				if mode == "running exit failed" && !strings.Contains(*line, "action=InspectHealth target="+prepared.TargetID+" exit_code=1") {
					t.Fatal("missing validated action and exit status", *line)
				}
				if !strings.HasPrefix(*line, "check="+check+" job_uid="+originalUID+" elapsed_ms=") || strings.Contains(*line, "private") {
					t.Fatal("wrong Job rejection diagnostic", *line)
				}
			}
		})
	}
}

func TestClusterSSHPreparedAdmissionPairContainmentAfterCancellation(t *testing.T) {
	for _, mode := range []string{"exact pair", "replaced node", "node fence rejected"} {
		t.Run(mode, func(t *testing.T) {
			a, authority, uids := sshMembershipAuthorityFixture(t, false)
			native := sshMembershipNativeFixture(a, uids, "/api/v1/nodes")
			nodesByName := map[string]map[string]any{}
			for _, item := range anySlice(native["items"]) {
				node := item.(map[string]any)
				metadata := clusterSSHStorageMap(node, "metadata")
				metadata["resourceVersion"] = "fixture-version"
				if mode == "replaced node" && cleanText(metadata["name"]) == "engine-02" {
					metadata["uid"] = newClusterUUID()
				}
				nodesByName[cleanText(metadata["name"])] = node
			}
			jobs := map[string]map[string]any{}
			deploymentUIDs := map[string]string{}
			var nodePatches, workloadPatches, actions atomic.Int64
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/nodes/"):
					_ = json.NewEncoder(w).Encode(nodesByName[strings.TrimPrefix(r.URL.Path, "/api/v1/nodes/")])
					return
				case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/api/v1/nodes/"):
					if mode == "replaced node" && r.URL.Path == "/api/v1/nodes/engine-02" {
						t.Error("old operation patched replacement Node")
					}
					var patch map[string]any
					_ = json.NewDecoder(r.Body).Decode(&patch)
					metadata := clusterSSHStorageMap(patch, "metadata")
					labels := clusterStringMap(metadata["labels"])
					name := strings.TrimPrefix(r.URL.Path, "/api/v1/nodes/")
					if metadata["uid"] != uids[authority.receipt.Targets[nodeOrdinal(authority, name)].TargetID] || metadata["resourceVersion"] != "fixture-version" ||
						labels["borealis.io/application-state"] != "drained" || labels["borealis.io/control-plane-eligible"] != "false" ||
						labels["borealis.io/edge-eligible"] != "false" || labels["borealis.io/scheduler-eligible"] != "false" || labels["borealis.io/postgres-primary-eligible"] != "false" {
						t.Error("pair containment lost exact Node fence", patch)
					}
					nodePatches.Add(1)
					if mode == "node fence rejected" && name == "engine-02" {
						w.WriteHeader(http.StatusConflict)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{})
					return
				case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/apis/apps/v1/namespaces/borealis/deployments"):
					selector := r.URL.Query().Get("labelSelector")
					nodeName := "engine-02"
					if strings.Contains(selector, "engine-03") {
						nodeName = "engine-03"
					}
					if mode != "exact pair" && nodeName == "engine-02" {
						t.Error("old operation discovered workload without receipt-bound Node fence")
					}
					name, uid := "wireguard-tunnel-"+nodeName, newClusterUUID()
					deploymentUIDs[name] = uid
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{
						"name": name, "namespace": "borealis", "uid": uid, "resourceVersion": "deployment-version", "labels": map[string]any{
							"app.kubernetes.io/name": "wireguard-tunnel", "borealis.io/engine-node": nodeName, "borealis.io/node-workload": "true",
						}}}}})
					return
				case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/apis/apps/v1/namespaces/borealis/deployments/"):
					var patch map[string]any
					_ = json.NewDecoder(r.Body).Decode(&patch)
					name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
					metadata := nestedMap(patch, "metadata")
					if metadata["uid"] != deploymentUIDs[name] || metadata["resourceVersion"] != "deployment-version" || coerceInt64(nestedMap(patch, "spec")["replicas"]) != 0 {
						t.Error("containment did not stop target workload")
					}
					workloadPatches.Add(1)
					_ = json.NewEncoder(w).Encode(map[string]any{})
					return
				case r.Method == http.MethodPost && r.URL.Path == "/apis/batch/v1/namespaces/borealis/jobs":
					var job map[string]any
					_ = json.NewDecoder(r.Body).Decode(&job)
					container := anySlice(nestedMap(nestedMap(nestedMap(job, "spec"), "template"), "spec")["containers"])[0].(map[string]any)
					args := clusterStringSlice(container["args"])
					request, err := clusterbootstrap.DecodePreparedAdmissionRequest(args[len(args)-1])
					if err != nil || request.Action != "EnterApplicationDrain" {
						t.Error("containment used wrong native action", err, request.Action)
					}
					metadata := clusterSSHStorageMap(job, "metadata")
					metadata["uid"] = newClusterUUID()
					job["status"] = map[string]any{"succeeded": 1, "conditions": []any{map[string]any{"type": "Complete", "status": "True"}}}
					jobs[cleanText(metadata["name"])] = job
					actions.Add(1)
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(job)
					return
				case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/apis/batch/v1/namespaces/borealis/jobs/"):
					_ = json.NewEncoder(w).Encode(jobs[r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]])
					return
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/borealis/pods":
					uid := strings.TrimPrefix(r.URL.Query().Get("labelSelector"), "batch.kubernetes.io/controller-uid=")
					for _, job := range jobs {
						if cleanText(nestedMap(job, "metadata")["uid"]) == uid {
							_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": "v1", "kind": "PodList", "metadata": map[string]any{}, "items": []any{sshJoinSourcePod(t, job, newClusterUUID(), "")}})
							return
						}
					}
				}
				t.Error("unexpected containment request", r.Method, r.URL.String())
				w.WriteHeader(http.StatusNotFound)
			}))
			defer server.Close()
			kube := &kubernetesAPIClient{baseURL: server.URL, token: "fixture", httpClient: server.Client()}
			runner := &kubernetesClusterStepRunner{namespace: "borealis", kube: kube, actionImage: "registry.example/node-manager@sha256:" + strings.Repeat("a", 64), jobPollInterval: time.Millisecond}
			operation := clusterControllerOperation{ID: newClusterUUID(), Kind: "ssh_onboarding", Attempt: 1}
			nodes := make([]clusterControllerNode, 0, len(authority.receipt.Targets))
			for _, target := range authority.receipt.Targets {
				nodes = append(nodes, clusterControllerNode{ID: target.TargetID, Name: target.Prejoin.Receipt.Node.Hostname})
			}
			ctx, cancel := context.WithCancel(context.WithValue(context.Background(), clusterSSHPreparedAdmissionRuntimeKey{}, &clusterSSHPreparedAdmissionRuntime{operation: operation, authority: authority, cleanupKube: kube}))
			cancel()
			if err := runner.containClusterSSHPreparedAdmissionTargets(ctx, operation, nodes); (err != nil) != (mode != "exact pair") {
				t.Fatal("cancelled pair containment", err)
			}
			wantNodes, wantWorkloads := int64(2), int64(2)
			if mode == "replaced node" {
				wantNodes = 1
			}
			if mode != "exact pair" {
				wantWorkloads = 1
			}
			if nodePatches.Load() != wantNodes || workloadPatches.Load() != wantWorkloads || actions.Load() != 2 {
				t.Fatal("incomplete pair containment", nodePatches.Load(), workloadPatches.Load(), actions.Load())
			}
		})
	}
}

func nodeOrdinal(authority clusterSSHPreparedAuthority, name string) int {
	for index, target := range authority.receipt.Targets {
		if target.Prejoin != nil && target.Prejoin.Receipt.Node.Hostname == name {
			return index
		}
	}
	return -1
}

func TestAdmissionJobReadScope(t *testing.T) {
	const path = "/api/v1/namespaces/borealis/pods?labelSelector=original"
	for _, tc := range []struct {
		method, uri string
		cause       error
		safe        bool
	}{
		{"GET", path, syscall.ECONNRESET, true},
		{"GET", path, context.DeadlineExceeded, true},
		{"GET", path + "-other", context.DeadlineExceeded, false},
		{"POST", path, context.DeadlineExceeded, false},
		{"DELETE", path, syscall.ECONNREFUSED, false},
		{"GET", path, errors.New("connection refused"), false},
	} {
		req := httptest.NewRequest(tc.method, tc.uri, nil)
		req = req.WithContext(context.WithValue(req.Context(), admissionJobReadKey{}, path))
		tracker := &clusterSSHMembershipHTTP{transport: bootstrapRoundTripper(func(*http.Request) (*http.Response, error) { return nil, tc.cause })}
		if _, err := tracker.RoundTrip(req); err == nil || tracker.clean() != tc.safe {
			t.Fatalf("%s %s: unexpected custody after %v", tc.method, tc.uri, tc.cause)
		}
	}
}

// The short controller lease can close while the local manager reads the
// database Pods. Only that explicit, contained read may get a fresh window.
func TestPreparedHealthWindowRecovery(t *testing.T) {
	for _, mode := range []string{"running", "failed", "fifth", "exhausted", "lost authority", "expired credentials", "cleanup failed", "generic failure", "mutation", "lost reply", "pending", "signal", "wrong reason", "completed"} {
		t.Run(mode, func(t *testing.T) {
			_, authority, _ := sshMembershipAuthorityFixture(t, false)
			target := authority.receipt.Targets[0]
			node := clusterControllerNode{ID: target.TargetID, Name: target.Prejoin.Receipt.Node.Hostname}
			op := clusterControllerOperation{ID: target.Prejoin.Expected.Target.OperationID, Kind: "ssh_onboarding", Attempt: 1}
			step := clusterControllerStep{Name: "admit:" + node.ID + ":role_health", NodeID: node.ID}
			verb := "InspectHealth"
			if mode == "mutation" {
				verb = "PromoteCandidate"
			}
			var submissions, deletions, proofs, windows atomic.Int32
			var mu sync.Mutex
			var job map[string]any
			var name, uid, podUID string
			var deleted, cleanup bool
			seen := map[string]bool{}
			pass := int32(2)
			if mode == "fifth" {
				pass = 5
			}
			if mode == "exhausted" {
				pass = 6
			}
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				send := func(v any) { _ = json.NewEncoder(w).Encode(v) }
				switch r.Method {
				case "POST":
					job = nil
					if json.NewDecoder(r.Body).Decode(&job) != nil {
						t.Error("manifest")
						w.WriteHeader(400)
						return
					}
					meta := clusterSSHStorageMap(job, "metadata")
					name = cleanText(meta["name"])
					if seen[name] {
						t.Error("duplicate Job name")
					}
					seen[name] = true
					uid, podUID = newClusterUUID(), newClusterUUID()
					meta["uid"] = uid
					cleanup = strings.HasPrefix(name, "borealis-reconcile-")
					if cleanup {
						if !deleted || deletions.Load() != submissions.Load() {
							t.Error("unfenced cleanup")
						}
						if mode == "cleanup failed" {
							w.WriteHeader(409)
							return
						}
					} else {
						n := submissions.Add(1)
						if n != proofs.Load()+1 || n != windows.Load() {
							t.Error("missing stop proof or fresh window")
						}
						if mode == "lost reply" {
							w.WriteHeader(503)
							return
						}
					}
					deleted = false
					job["status"] = map[string]any{"active": 1}
					if cleanup || submissions.Load() == pass {
						job["status"] = map[string]any{"succeeded": 1, "conditions": []any{map[string]any{"type": "Complete", "status": "True"}}}
					} else if mode == "failed" {
						job["status"] = map[string]any{"failed": 1, "conditions": []any{map[string]any{"type": "Failed", "status": "True"}}}
					}
					w.WriteHeader(http.StatusCreated)
					send(job)
				case "DELETE":
					var opt map[string]any
					if json.NewDecoder(r.Body).Decode(&opt) != nil || clusterSSHStorageMap(opt, "preconditions")["uid"] != uid || cleanup || deleted || !strings.HasSuffix(r.URL.Path, "/"+name) {
						t.Error("unsafe cleanup")
					}
					deleted = true
					deletions.Add(1)
					send(map[string]any{})
				case "GET":
					if strings.HasSuffix(r.URL.Path, "/jobs/"+name) {
						if deleted {
							w.WriteHeader(404)
							send(map[string]any{"kind": "Status", "code": 404})
							return
						}
						send(job)
						return
					}
					if !strings.HasSuffix(r.URL.Path, "/pods") || r.URL.Query().Get("labelSelector") != "batch.kubernetes.io/controller-uid="+uid {
						t.Error("unexpected observation")
						w.WriteHeader(400)
						return
					}
					items := []any{}
					if !deleted {
						pod := sshJoinSourcePod(t, job, podUID, "")
						if cleanup {
							proofs.Add(1)
						} else if submissions.Load() < pass {
							status := clusterSSHStorageMap(pod, "status")
							status["phase"] = "Running"
							if mode == "failed" {
								status["phase"] = "Failed"
							}
							c := anySlice(status["containerStatuses"])[0].(map[string]any)
							exit := clusterSSHStorageMap(clusterSSHStorageMap(c, "state"), "terminated")
							exit["exitCode"], exit["reason"] = 75, "Error"
							switch mode {
							case "pending":
								status["phase"] = "Pending"
							case "signal":
								exit["signal"] = 15
							case "wrong reason":
								exit["reason"] = "OOMKilled"
							case "completed":
								status["phase"] = "Succeeded"
							}
							if mode == "generic failure" {
								exit["exitCode"] = 1
							}
						}
						items = append(items, pod)
					}
					send(map[string]any{"apiVersion": "v1", "kind": "PodList", "metadata": map[string]any{}, "items": items})
				default:
					t.Error("unexpected request")
					w.WriteHeader(400)
				}
			}))
			defer server.Close()
			kube := &kubernetesAPIClient{baseURL: server.URL, token: "fixture", httpClient: server.Client()}
			separate := *kube
			runner := &kubernetesClusterStepRunner{namespace: "borealis", kube: kube, jobPollInterval: time.Millisecond, actionImage: "registry.example/node-manager@sha256:" + strings.Repeat("a", 64)}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			bound := &clusterSSHPreparedAdmissionRuntime{operation: op, authority: authority, cleanupKube: &separate, check: func(context.Context) error {
				if mode == "lost authority" && proofs.Load() > 0 {
					return errClusterConflict
				}
				return nil
			}, startBefore: func(context.Context) (int64, error) {
				if mode == "expired credentials" && proofs.Load() > 0 {
					return time.Now().Unix() - 1, nil
				}
				return time.Now().Unix() + int64(12+windows.Add(1)), nil
			}}
			ctx = context.WithValue(ctx, clusterSSHPreparedAdmissionRuntimeKey{}, bound)
			err := runner.nodeActionJob(ctx, op, step, node, verb)
			ok := mode == "running" || mode == "failed" || mode == "fifth"
			want := int32(1)
			if ok {
				want = pass
			} else if mode == "exhausted" {
				want = 5
			}
			if (err == nil) != ok || submissions.Load() != want || ctx.Err() != nil {
				t.Fatalf("result=%v, health jobs=%d want %d, deleted=%d stop proofs=%d", err, submissions.Load(), want, deletions.Load(), proofs.Load())
			}
		})
	}
}
