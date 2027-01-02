package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"
	"time"
)

func TestClusterSSHAdmittedMemberBootPostgres(t *testing.T) {
	t.Run("pair", func(t *testing.T) { exerciseAdmittedMemberBoot(t, false) })
	t.Run("replacement on retired address", func(t *testing.T) { exerciseAdmittedMemberBoot(t, true) })
}

func exerciseAdmittedMemberBoot(t *testing.T, replacement bool) {
	t.Helper()
	f, _, original, _ := preparedAdmissionCompletionFixture(t, replacement, true)
	var retiredID string
	if replacement {
		// The clean replacement keeps its management address, but has a new
		// hostname and storage identity. The removed row must remain retired.
		retiredID = newClusterUUID()
		preparedAdmissionCompletionMemberCleanup(t, f, retiredID)
		f.exec(t, `INSERT INTO engine.cluster_nodes(id,node_name,hostname,management_ip,architecture,os_version,membership_state,application_state,release_tag,release_sha,roles_json,probe_health_json,last_seen_at,created_at,updated_at)
VALUES($1,'retired-node','retired-node',$2,'amd64','Ubuntu 24.04','Removed','drained',$3,$4,'{}','{}',1,1,1)`, retiredID, original.proof.Cohort.Targets[0].Binding.Address, original.baseline.Release, original.baseline.SourceSHA)
	}
	preparedAdmissionCompletionAdvance(t, &f, original)
	ctx, cancel := context.WithTimeout(f.ctx, 55*time.Second)
	defer cancel()
	// The completion and workflow integration tests exercise the native proof.
	// This test starts at its consumption to isolate post-admission handover.
	f.c.runner = &kubernetesClusterStepRunner{namespace: "borealis", controllerHolder: f.c.holder, actionImage: "borealis-engine/api-backend:sha-aaaaaaaaaaaa"}
	proof := preparedAdmissionReservationObservation(t, f, original)
	if err := f.c.finishClusterSSHPreparedAdmission(ctx, f.op, original, proof); err != nil {
		t.Fatal("commit exact admission", err)
	}
	var matchesOriginalDB bool
	if err := f.c.store.db.QueryRowContext(ctx, `SELECT details_json::jsonb->>'postgres_system_identifier'=system_identifier::text
		FROM engine.cluster_operation_events CROSS JOIN pg_catalog.pg_control_system()
		WHERE operation_id=$1 AND event_type='membership_admitted'`, f.op.ID).Scan(&matchesOriginalDB); err != nil || !matchesOriginalDB {
		t.Fatal("original admission must retain the writable PostgreSQL system identity", err)
	}
	op, found, err := f.c.claimOperation(ctx)
	if err != nil || !found || op.CurrentStep != clusterActivateMemberBoot {
		t.Fatal("claim post-admission boot", op.CurrentStep, err)
	}
	if _, err := f.c.store.transitionClusterOperation(ctx, "fixture", op.ID, "cancel"); err == nil {
		t.Fatal("released committed membership before boot reconciliation")
	}
	jobs := map[string]map[string]any{}
	seen := []string{}
	var changedNode bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/namespaces/borealis/pods" {
			uid := strings.TrimPrefix(r.URL.Query().Get("labelSelector"), "batch.kubernetes.io/controller-uid=")
			pod := map[string]any{"kind": "Pod", "apiVersion": "v1", "metadata": map[string]any{"ownerReferences": []any{map[string]any{"uid": uid}}}, "status": map[string]any{"containerStatuses": []any{map[string]any{"name": "action", "state": map[string]any{"terminated": map[string]any{"exitCode": 1, "message": "native voter UID, role or removal state differs; sensitive-fixture-marker"}}}}}}
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "PodList", "apiVersion": "v1", "metadata": map[string]any{}, "items": []any{pod}})
			return
		}
		if r.URL.Path == "/api/v1/namespaces/kube-system" {
			_ = json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]string{"uid": original.proof.Source.KubeSystemUID}})
			return
		}
		for _, target := range original.receipt.Targets {
			joined := target.Prejoin.Receipt
			if r.URL.Path == "/api/v1/nodes/"+joined.Node.Hostname {
				nodeUID := joined.Node.NodeUID
				if changedNode {
					nodeUID = newClusterUUID()
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]any{"name": joined.Node.Hostname, "uid": nodeUID, "annotations": map[string]string{"etcd.k3s.cattle.io/node-name": joined.MemberName}, "labels": map[string]string{"node-role.kubernetes.io/etcd": "true"}}})
				return
			}
		}
		if r.Method == "GET" {
			job := jobs[path.Base(r.URL.Path)]
			if job == nil {
				w.WriteHeader(404)
				_, _ = w.Write([]byte(`{"kind":"Status","code":404}`))
				return
			}
			_ = json.NewEncoder(w).Encode(job)
			return
		}
		if r.Method != "POST" {
			t.Errorf("unexpected %s", r.Method)
			w.WriteHeader(500)
			return
		}
		var obj map[string]any
		if err := json.NewDecoder(r.Body).Decode(&obj); err != nil {
			t.Error(err)
			return
		}
		meta := clusterSSHStorageMap(obj, "metadata")
		name := cleanText(meta["name"])
		if _, ok := jobs[name]; ok {
			t.Error("submitted already-existing boot Job")
		}
		meta["uid"] = newClusterUUID()
		if len(seen) > 0 {
			originalJob := jobs[seen[0]]
			originalPod := nestedMap(nestedMap(nestedMap(originalJob, "spec"), "template"), "spec")
			currentPod := nestedMap(nestedMap(nestedMap(obj, "spec"), "template"), "spec")
			if anySlice(originalPod["containers"])[0].(map[string]any)["image"] != anySlice(currentPod["containers"])[0].(map[string]any)["image"] {
				t.Error("successor changed the admitted action image")
			}
		}
		jobs[name] = obj
		seen = append(seen, name)
		// First target has already executed its action when the controller loses
		// the submission response. Only read the same named Job on the next pass.
		if len(seen) == 1 {
			obj["status"] = map[string]any{"succeeded": 1, "conditions": []any{map[string]any{"type": "Complete", "status": "True"}}}
			w.WriteHeader(503)
			return
		}
		obj["status"] = map[string]any{"failed": 1}
		_ = json.NewEncoder(w).Encode(obj)
	}))
	defer server.Close()
	r := f.c.runner.(*kubernetesClusterStepRunner)
	r.kube = &kubernetesAPIClient{baseURL: server.URL, httpClient: server.Client(), token: "fixture"}
	var originalDecision string
	if err := f.c.store.db.QueryRowContext(ctx, `SELECT details_json FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='membership_admitted'`, op.ID).Scan(&originalDecision); err != nil {
		t.Fatal(err)
	}

	f.exec(t, `UPDATE engine.cluster_operation_events SET details_json=(details_json::jsonb-'member_boot_authorization')::text WHERE operation_id=$1 AND event_type='membership_admitted' RETURNING id`, op.ID)
	if f.c.activateAdmittedMemberBoot(ctx, op) == nil || len(seen) != 0 {
		t.Fatal("identity receipt without original action grant authorized dispatch")
	}
	f.exec(t, `UPDATE engine.cluster_operation_events SET details_json=$2 WHERE operation_id=$1 AND event_type='membership_admitted'`, op.ID, originalDecision)
	if err := f.c.activateAdmittedMemberBoot(ctx, op); err == nil || len(seen) != 1 {
		t.Fatal("lost response", err, seen)
	}
	changedNode = true
	if err := f.c.activateAdmittedMemberBoot(ctx, op); err == nil || len(seen) != 1 {
		t.Fatal("accepted historical job for replaced Node", err)
	}
	var failedCheck, failedUID, effects string
	var elapsed int64
	if err := f.c.store.db.QueryRowContext(ctx, `SELECT details_json::jsonb->>'failed_check',details_json::jsonb->>'job_uid',details_json::jsonb->>'effects',(details_json::jsonb->>'observation_elapsed_ms')::bigint FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='member_boot_unconfirmed' ORDER BY id DESC LIMIT 1`, op.ID).Scan(&failedCheck, &failedUID, &effects, &elapsed); err != nil || failedCheck != "voter_identity_changed" || failedUID != nestedMap(jobs[seen[0]], "metadata")["uid"] || effects != "membership_committed_boot_unconfirmed" || elapsed < 0 {
		t.Fatal("missing durable diagnostic for changed member", failedCheck, failedUID, effects, elapsed, err)
	}
	changedNode = false
	if replacement {
		// The same controller must reconcile the successful Job before
		// settling this single-target operation. Never dispatch to the old ID.
		for i := 0; i < 2; i++ {
			if err := f.c.activateAdmittedMemberBoot(ctx, op); err != nil || len(seen) != 1 {
				t.Fatal("reconcile replacement boot without resubmission", err, seen)
			}
		}
		joined := original.receipt.Targets[0]
		var settled bool
		if err := f.c.store.db.QueryRowContext(ctx, `SELECT
   EXISTS (SELECT FROM engine.cluster_nodes old JOIN engine.cluster_nodes fresh USING (management_ip)
    WHERE old.id=$2 AND old.membership_state='Removed' AND old.application_state='drained'
    AND fresh.id=$3 AND fresh.membership_state='Active' AND fresh.application_state='active')
   AND EXISTS (SELECT FROM engine.cluster_operations o CROSS JOIN engine.cluster_state s
    WHERE o.id=$1 AND o.state='succeeded' AND o.current_step='complete' AND s.id=1
    AND s.active_operation_id IS NULL AND s.active_size=3 AND s.desired_size=3)
   AND NOT EXISTS (SELECT FROM engine.cluster_onboarding_credentials WHERE target_id=$3)
   AND (SELECT count(*)=1 AND bool_and(details_json::jsonb->>'node_id'=$3 AND details_json::jsonb->>'node_uid'=$4)
    FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='member_boot_enabled')`,
			op.ID, retiredID, joined.TargetID, joined.Prejoin.Receipt.Node.NodeUID).Scan(&settled); err != nil || !settled {
			t.Fatal("replacement membership, boot receipt or custody mismatch", err)
		}
		if f.c.activateAdmittedMemberBoot(ctx, op) == nil || len(seen) != 1 {
			t.Fatal("terminal replacement reauthorized boot")
		}
		return
	}
	// A second reconciler records the successful Job while the first receives
	// a 404 after collection. The first must not submit another Job.
	base := r.kube.httpClient.Transport
	reconciled := false
	r.kube.httpClient.Transport = bootstrapRoundTripper(func(request *http.Request) (*http.Response, error) {
		if !reconciled && request.Method == http.MethodGet && path.Base(request.URL.Path) == seen[0] {
			reconciled = true
			if err := f.c.activateAdmittedMemberBoot(ctx, op); err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(`{"kind":"Status","code":404}`)), Header: make(http.Header)}, nil
		}
		return base.RoundTrip(request)
	})
	if err := f.c.activateAdmittedMemberBoot(ctx, op); err != nil || len(seen) != 1 || !reconciled {
		t.Fatal("reconcile lost acknowledgement", err, seen)
	}
	r.kube.httpClient.Transport = base
	var cleared bool
	if err := f.c.store.db.QueryRowContext(ctx, `SELECT error_text IS NULL FROM engine.cluster_operations WHERE id=$1`, op.ID).Scan(&cleared); err != nil || !cleared {
		t.Fatal("recovered member still reported an active failure", err)
	}
	if err := f.c.activateAdmittedMemberBoot(ctx, op); err != nil || len(seen) != 2 {
		t.Fatal("retain failed second target", err, seen)
	}
	var state, step, reason, pointer string
	if err := f.c.store.db.QueryRowContext(ctx, `SELECT o.state,o.current_step,o.error_text,s.active_operation_id FROM engine.cluster_operations o JOIN engine.cluster_state s ON s.active_operation_id=o.id WHERE o.id=$1`, op.ID).Scan(&state, &step, &reason, &pointer); err != nil || state != "running" || step != clusterActivateMemberBoot || !strings.Contains(reason, "voter_identity_exit_1") || strings.Contains(reason, "sensitive-fixture-marker") || pointer != op.ID {
		t.Fatal("failed boot released membership", state, step, reason, err)
	}
	r.controllerHolder = "replaced"
	if f.c.activateAdmittedMemberBoot(ctx, op) == nil {
		t.Fatal("new controller accepted original decision")
	}
	r.controllerHolder = f.c.holder
	originalHolder := f.c.holder
	nextHolder := originalHolder + "-successor"
	f.exec(t, `UPDATE engine.cluster_application_leases SET holder=$1 WHERE name=$2`, nextHolder, clusterControllerLeaseName)
	if f.c.activateAdmittedMemberBoot(ctx, op) == nil {
		t.Fatal("stale original dispatched after lease handover")
	}
	f.c.holder, r.controllerHolder = nextHolder, nextHolder
	// The successor's local image differs. Only the original decision's exact
	// image and target may be used to finish this previously authorized action.
	r.actionImage = "borealis-engine/api-backend:sha-bbbbbbbbbbbb"
	// Kubernetes collects only the failed Job. An idempotent retry sees the
	// same native state; the first member's durable acknowledgement holds.
	delete(jobs, seen[1])
	if err := f.c.activateAdmittedMemberBoot(ctx, op); err != nil || len(seen) != 3 || seen[1] != seen[2] {
		t.Fatal("recover same admitted target only", err, seen)
	}
	jobs[seen[2]]["status"] = map[string]any{"succeeded": 1, "conditions": []any{map[string]any{"type": "Complete", "status": "True"}}}
	f.exec(t, `UPDATE engine.cluster_state SET status='Degraded Database' WHERE id=1`)
	for i := 0; i < 2; i++ {
		if err := f.c.activateAdmittedMemberBoot(ctx, op); err != nil {
			t.Fatal("ack and finish", err)
		}
	}
	var receipts, successes int
	if err := f.c.store.db.QueryRowContext(ctx, `SELECT o.state,o.current_step,COALESCE(s.active_operation_id,''),(SELECT count(*) FROM engine.cluster_operation_events WHERE operation_id=o.id AND event_type='member_boot_enabled'),(SELECT count(*) FROM engine.cluster_operation_events WHERE operation_id=o.id AND event_type='operation_succeeded') FROM engine.cluster_operations o,engine.cluster_state s WHERE s.id=1 AND o.id=$1`, op.ID).Scan(&state, &step, &pointer, &receipts, &successes); err != nil || state != "succeeded" || step != "complete" || pointer != "" || receipts != 2 || successes != 1 {
		t.Fatal("unexpected final state", state, step, receipts, successes, err)
	}
	var currentStatus, activeAdmission string
	if err := f.c.store.db.QueryRowContext(ctx, `SELECT status,config_json::jsonb->>'current_admission_operation_id' FROM engine.cluster_state WHERE id=1`).Scan(&currentStatus, &activeAdmission); err != nil || currentStatus != "Degraded Database" || activeAdmission != op.ID {
		t.Fatal("terminal boot acknowledgement overwrote current health or lost admission reference", currentStatus, activeAdmission, err)
	}
	snapshot, _, err := readClusterAutomaticRecoverySnapshot(ctx, f.c.store.db, nextHolder)
	if err != nil {
		t.Fatal("read successor recovery snapshot", err)
	}
	joined := original.receipt.Targets[0]
	binding, err := readAutomaticRecoveryAdmittedNode(ctx, f.c.store.db, snapshot, joined.TargetID, nextHolder)
	if err != nil || binding.NodeUID != joined.Prejoin.Receipt.Node.NodeUID || binding.KubeSystemUID != original.proof.Source.KubeSystemUID {
		t.Fatal("recovery lost original admitted identity", binding, err)
	}
	// Read the real admission writer's JSON for the foundational Engine and both joined hosts.
	origin := original.proof.Source.Members[0]
	checkMachine := func(id, name, uid, want string) {
		t.Helper()
		got, err := originalRecoveryMachine(ctx, f.c.store.db, clusterAutomaticRecoveryRecord{AdmissionID: op.ID, ClusterID: snapshot.ClusterID, NodeID: id, NodeName: name, NodeUID: uid})
		if err != nil || got != want {
			t.Fatal("original machine proof did not survive paired admission", name, err)
		}
	}
	checkMachine(origin.NodeID, origin.Name, origin.NodeUID, origin.MachineID)
	for _, target := range original.receipt.Targets {
		node := target.Prejoin.Receipt.Node
		checkMachine(target.TargetID, node.Hostname, node.NodeUID, node.MachineID)
	}
	if f.c.activateAdmittedMemberBoot(ctx, op) == nil || len(seen) != 3 {
		t.Fatal("terminal operation reauthorized activation")
	}
}
