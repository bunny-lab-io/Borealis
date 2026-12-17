package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type originalRepairAPIFixture struct {
	crUID, jobUID, podUID, projectedStep, grant string
	submissions, grantWrites                    int
	job                                         map[string]any
	request                                     clusterbootstrap.OriginalEngineRepair
	complete, failed                            bool
}

func (h *originalRepairAPIFixture) serve(t *testing.T, w http.ResponseWriter, req *http.Request, r clusterAutomaticRecoveryRecord, mode string) bool {
	unapplied := mode == "host three unapplied" || mode == "host retry succeeds"
	write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch {
	case req.URL.Path == repairOperationPath(r.OperationID):
		if req.Method == http.MethodPatch {
			var patch map[string]any
			if json.NewDecoder(req.Body).Decode(&patch) != nil {
				t.Error("malformed CR grant")
			}
			m := nestedMap(patch, "metadata")
			if m["uid"] != h.crUID || m["resourceVersion"] != "123" {
				t.Error("unfenced CR write")
			}
			h.grant = cleanText(nestedMap(m, "annotations")[clusterbootstrap.RepairGrantAnnotation])
			if !h.request.ValidChallenge(h.grant, h.jobUID) {
				t.Error("foreign challenge")
			}
			h.grantWrites++
			// The grant was applied but its reply was lost.
			w.WriteHeader(503)
			return true
		}
		write(map[string]any{"kind": "BorealisClusterOperation", "apiVersion": "engine.borealis.io/v1alpha1",
			"metadata": map[string]any{"name": r.OperationID, "namespace": "borealis", "uid": h.crUID, "resourceVersion": "123", "annotations": map[string]string{clusterbootstrap.RepairGrantAnnotation: h.grant}},
			"spec":     map[string]any{"operationID": r.OperationID, "targetNodeID": r.NodeID, "kind": "node_maintenance", "step": h.projectedStep}})
		return true
	case strings.HasPrefix(req.URL.Path, "/apis/batch/v1/namespaces/borealis/jobs"):
		if req.Method == http.MethodPost {
			h.submissions++
			h.jobUID, h.podUID = newClusterUUID(), newClusterUUID()
			if err := json.NewDecoder(req.Body).Decode(&h.job); err != nil {
				t.Error(err)
			}
			m := clusterSSHStorageMap(h.job, "metadata")
			m["uid"], m["resourceVersion"] = h.jobUID, "55"
			container := anySlice(nestedMap(nestedMap(nestedMap(h.job, "spec"), "template"), "spec")["containers"])[0].(map[string]any)
			var err error
			h.request, err = clusterbootstrap.ParseOriginalEngineRepair(clusterStringSlice(container["args"])[4])
			if err != nil {
				t.Error(err)
			}
			h.job["status"] = map[string]any{"active": 1, "startTime": time.Now().UTC()}
			w.WriteHeader(201)
		} else if h.job == nil || !strings.HasSuffix(req.URL.Path, "/"+h.request.Job) {
			w.WriteHeader(404)
			return true
		}
		if mode == "host terminating job" {
			h.job["status"] = map[string]any{"active": 1, "startTime": time.Now().UTC(), "conditions": []any{map[string]any{"type": "FailureTarget", "status": "True"}}}
		}
		if h.complete {
			h.job["status"] = map[string]any{"succeeded": 1, "conditions": []any{map[string]any{"type": "Complete", "status": "True"}}}
		}
		if h.failed && unapplied && !h.request.VerifyOnly {
			h.job["status"] = map[string]any{"succeeded": 1, "conditions": []any{map[string]any{"type": "Complete", "status": "True"}}}
		} else if h.failed {
			h.job["status"] = map[string]any{"failed": 1, "conditions": []any{map[string]any{"type": "Failed", "status": "True"}}}
		}
		write(h.job)
		return true
	case req.URL.Path == "/api/v1/namespaces/borealis/pods":
		outcome := "joined_drained"
		if (unapplied || mode == "host three unconfirmed deliveries") && h.request.VerifyOnly {
			outcome = "joined_needs_drain"
		}
		check := ""
		attemptedFailure := unapplied && h.failed && !h.request.VerifyOnly
		if attemptedFailure {
			outcome = "startup_attempt_unconfirmed"
			check = "startup_file_replace"
		}
		receipt, _ := json.Marshal(clusterbootstrap.OriginalRepairResult{Request: h.request, JobUID: h.jobUID, Startup: outcome, Check: check})
		pod := sshJoinSourcePod(t, h.job, h.podUID, string(receipt))
		if !h.complete && !attemptedFailure {
			pod["status"] = map[string]any{"phase": "Running", "containerStatuses": []any{map[string]any{"name": "action", "restartCount": 0, "state": map[string]any{"running": map[string]any{}}}}}
		}
		if mode == "host foreign pod" {
			clusterSSHStorageMap(pod, "metadata")["ownerReferences"] = []any{}
		}
		write(map[string]any{"kind": "PodList", "apiVersion": "v1", "metadata": map[string]any{}, "items": []any{pod}})
		return true
	}
	return false
}

func (h *originalRepairAPIFixture) exercise(t *testing.T, mu *sync.Mutex, f automaticRecoveryPostgresFixture, r clusterAutomaticRecoveryRecord, runner *kubernetesClusterStepRunner, labels, annotations map[string]any, state func() (string, string), mode string) {
	t.Helper()
	c := f.c.controller
	var err error
	var step, active string
	if err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err != nil {
		t.Fatal("reserve host", err)
	}
	mu.Lock()
	h.projectedStep = originalRepairStep
	mu.Unlock()
	if step, active := state(); step != originalRepairStep || active != "" {
		t.Fatal("pre-grant Job took exclusive host authority", step, active)
	}
	if err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err != nil {
		t.Fatal("submit", err)
	}
	if err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err != nil {
		t.Fatal("bind Job", err)
	}
	lostDelivery := mode == "host crash before publication" || mode == "host three unconfirmed deliveries"
	if mode == "host three preflight failures" || mode == "host three unapplied" || mode == "host retry succeeds" || mode == "host ambiguous readback" || mode == "host readback after k3s restart" || lostDelivery {
		for cycle := 0; cycle < 3; cycle++ {
			if mode != "host three preflight failures" {
				mu.Lock()
				annotations[clusterbootstrap.RepairChallengeAnnotation] = h.request.Challenge(h.jobUID, strings.Repeat("a", 64))
				mu.Unlock()
				if lostDelivery {
					before, err := readAutomaticMaintenance(f.ctx, c.store.db, c.holder, r.OperationID)
					if err != nil {
						t.Fatal(err)
					}
					pending := before.host
					pending.Grant = h.request.Challenge(h.jobUID, strings.Repeat("a", 64))
					pending.Issued++
					if err = c.saveOriginalRepair(f.ctx, before, pending, originalRepairStep, "original_host_grant_reserved", "test interrupted before native write"); err != nil {
						t.Fatal(err)
					}
					f.exec(t, `UPDATE engine.cluster_application_leases SET holder='successor',expires_at=$2 WHERE name=$1`, clusterControllerLeaseName, time.Now().Unix()+60)
					c = &clusterController{store: c.store, holder: "successor", now: time.Now}
					runner.controllerHolder = c.holder
					mu.Lock()
					annotations[clusterbootstrap.RepairChallengeAnnotation] = h.request.Challenge(h.jobUID, strings.Repeat("b", 64))
					mu.Unlock()
					if err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err == nil || h.grantWrites != 0 {
						t.Fatal("replacement nonce obtained grant", err)
					}
				} else if err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err == nil {
					t.Fatal("expected lost grant reply")
				}
			}
			if mode == "host retry succeeds" && cycle == 1 {
				mu.Lock()
				h.complete = true
				mu.Unlock()
				if err := c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err != nil {
					t.Fatal("retry completion", err)
				}
				saved, err := readAutomaticMaintenance(f.ctx, c.store.db, c.holder, r.OperationID)
				if err != nil {
					t.Fatal(err)
				}
				if saved.step != originalDrainPersisted || saved.active != "" || saved.host.Outcome != "joined_drained" ||
					saved.host.Unapplied != 1 || saved.host.ConfirmedHostAttempts != 2 || h.submissions != 3 || h.grantWrites != 2 {
					t.Fatal("expected failed repair, read-only verification, then successful repair", saved.step, saved.host.Outcome, saved.host.Unapplied, saved.host.ConfirmedHostAttempts, h.submissions, h.grantWrites)
				}
				return
			}
			mu.Lock()
			h.failed = true
			mu.Unlock()
			if err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err != nil {
				t.Fatal("terminal failure", err)
			}
			if mode != "host three preflight failures" {
				mu.Lock()
				h.failed = false
				mu.Unlock()
				// Exercise both applied and independently confirmed unapplied readbacks after drift.
				if cycle == 0 && (mode == "host readback after k3s restart" || mode == "host retry succeeds" || mode == "host three unapplied") {
					mu.Lock()
					labels["borealis.io/application-state"] = "active"
					for k, v := range clusterRoleLabels(true) {
						labels[k] = v
					}
					annotations["borealis.io/drain-reason"] = "operator"
					mu.Unlock()
					if err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err == nil || h.submissions != 1 || labels["borealis.io/application-state"] != "active" {
						t.Fatal("changed a foreign drain or submitted a Job", err)
					}
					mu.Lock()
					annotations["borealis.io/drain-reason"] = automaticDrainReason(r.OperationID)
					mu.Unlock()
					if err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err != nil || h.submissions != 1 || !automaticNodeWithdrawn(map[string]any{"labels": labels, "annotations": annotations}, r.OperationID) {
						t.Fatal("did not reassert the same incident drain before readback", err)
					}
					if step, active := state(); step != originalRepairStep || active != r.OperationID || h.grantWrites != 1 {
						t.Fatal("lost uncertain host reservation", step, active)
					}
				}
				if err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err != nil {
					t.Fatal("submit readback", err)
				}
				if !h.request.VerifyOnly {
					t.Fatal("uncertain action repeated")
				}
				if err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err != nil {
					t.Fatal("bind readback", err)
				}
				mu.Lock()
				h.complete = true
				mu.Unlock()
				if err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err != nil {
					t.Fatal("complete readback", err)
				}
				if mode == "host ambiguous readback" || mode == "host readback after k3s restart" || mode == "host crash before publication" {
					wantGrants := 1
					if mode == "host crash before publication" {
						wantGrants = 0
					}
					if step, active := state(); step != originalDrainPersisted || active != "" || h.grantWrites != wantGrants || h.submissions != 2 {
						t.Fatal("lost reply repeated mutation", step, active, h.grantWrites, h.submissions)
					}
					return
				}
			}
			if cycle == 2 {
				break
			}
			mu.Lock()
			h.failed, h.complete = false, false
			h.projectedStep = automaticOriginalReturned
			mu.Unlock()
			for i := 0; i < 2; i++ {
				if err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err != nil {
					t.Fatal("new readiness observation", err)
				}
			}
			mu.Lock()
			h.projectedStep = originalRepairStep
			mu.Unlock()
			for i := 0; i < 2; i++ {
				if err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err != nil {
					t.Fatal("fresh Job", err)
				}
			}
		}
		step, active = state()
		saved, err := readAutomaticMaintenance(f.ctx, c.store.db, c.holder, r.OperationID)
		if err != nil {
			t.Fatal(err)
		}
		if mode == "host three unconfirmed deliveries" {
			var delay int64
			if err = c.store.db.QueryRowContext(f.ctx, `SELECT $1::bigint-floor(extract(epoch FROM clock_timestamp()))::bigint`, saved.host.RetryAfter).Scan(&delay); err != nil {
				t.Fatal(err)
			}
			if step != automaticAwaitOriginal || active != "" || h.grantWrites != 0 || h.submissions != 6 || saved.host.Unapplied != 3 || saved.host.ConfirmedHostAttempts != 0 || delay < 290 || delay > 300 {
				t.Fatal("undelivered grants consumed repair attempts or bypassed backoff", step, active, h.grantWrites, h.submissions, saved.host.ConfirmedHostAttempts, delay)
			}
			for i := 0; i < 3; i++ {
				if err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err != nil {
					t.Fatal(err)
				}
			}
			if step, active = state(); step != automaticOriginalReturned || active != "" || h.submissions != 6 {
				t.Fatal("retry before backoff", step, active, h.submissions)
			}
			// Advance only the incident's persisted retry deadline.
			f.exec(t, `UPDATE engine.cluster_operations SET payload_json=jsonb_set(payload_json::jsonb,'{original_host_repair,retry_after}','1')::text WHERE id=$1`, r.OperationID)
			mu.Lock()
			h.projectedStep = automaticOriginalReturned
			mu.Unlock()
			if err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err != nil {
				t.Fatal(err)
			}
			if step, active = state(); step != originalRepairStep || active != "" {
				t.Fatal("repair did not resume after delay", step, active)
			}
			return
		}
		if mode == "host three unapplied" && (saved.host.ConfirmedHostAttempts != 3 || saved.host.LastCheck != "startup_file_replace") {
			t.Fatal("missing verified host attempts", saved.host.ConfirmedHostAttempts, saved.host.LastCheck)
		}
		if step != originalRepairNeedsOperator || active != "" {
			t.Fatal("unbounded retries", step, active)
		}
		if mode == "host three preflight failures" && (h.submissions != 3 || h.grantWrites != 0) || mode == "host three unapplied" && (h.submissions != 6 || h.grantWrites != 3) {
			t.Fatal(h.submissions, h.grantWrites)
		}
		return
	}
	mu.Lock()
	challenge := h.request.Challenge(h.jobUID, strings.Repeat("a", 64))
	annotations[clusterbootstrap.RepairChallengeAnnotation] = challenge
	mu.Unlock()
	if mode == "host takeover" {
		f.exec(t, `UPDATE engine.cluster_application_leases SET holder='successor',expires_at=$2 WHERE name=$1`, clusterControllerLeaseName, time.Now().Unix()+60)
		if err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err != nil || h.grantWrites != 0 {
			t.Fatal("former controller issued grant")
		}
		c = &clusterController{store: c.store, holder: "successor", now: time.Now}
		runner.controllerHolder = c.holder
	}
	err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID)
	if mode == "host foreign pod" || mode == "host terminating job" {
		if err == nil || h.grantWrites != 0 {
			t.Fatal("granted foreign Pod", err, h.grantWrites)
		}
		return
	}
	if err == nil || h.grant != challenge || h.grantWrites != 1 {
		t.Fatal("unconfirmed host grant", err, h.grantWrites)
	}
	if err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err != nil || h.grantWrites != 1 {
		t.Fatal("duplicate grant after lost response", err, h.grantWrites)
	}
	if strings.HasPrefix(mode, "host power off") {
		if mode != "host power off after grant" {
			mu.Lock()
			h.failed = true
			mu.Unlock()
			if err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err != nil {
				t.Fatal(err)
			}
		}
		if mode == "host power off after failed readbacks" {
			for i := 0; i < 3; i++ {
				mu.Lock()
				h.failed = false
				mu.Unlock()
				for j := 0; j < 2; j++ {
					if err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err != nil {
						t.Fatal(err)
					}
				}
				mu.Lock()
				h.failed = true
				mu.Unlock()
				if err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err != nil {
					t.Fatal(err)
				}
			}
		}
		expectedStep := originalRepairStep
		if mode == "host power off after failed readbacks" {
			expectedStep = originalRepairReadbackRequired
		}
		exercisePoweredOffRepair(t, f, r, c, expectedStep)
		return
	}
	mu.Lock()
	h.complete = true
	mu.Unlock()
	if err = c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err != nil {
		t.Fatal("terminal acknowledgement", err)
	}
	step, active = state()
	if step != originalDrainPersisted || active != "" || h.submissions != 1 || h.grantWrites != 1 {
		t.Fatal(step, active, h.submissions, h.grantWrites)
	}
	return
}
