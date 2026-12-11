package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMaintenanceArtifactPostgresRestore(t *testing.T) {
	f := newAutomaticRecoveryPostgresFixture(t)
	db := f.c.controller.store.db
	holder := f.c.controller.holder
	op := clusterControllerOperation{ID: newClusterUUID(), Attempt: 1, Kind: "node_maintenance", TargetNodeID: f.nodeID, Payload: map[string]any{"action": "exit"}, CurrentStep: "node:" + f.nodeID + ":minimum_ready_soak"}
	t.Cleanup(func() {
		f.exec(t, `UPDATE engine.cluster_state SET active_operation_id=NULL WHERE active_operation_id=$1`, op.ID)
		f.exec(t, `DELETE FROM engine.cluster_operation_events WHERE operation_id=$1`, op.ID)
		f.exec(t, `DELETE FROM engine.cluster_operations WHERE id=$1`, op.ID)
	})
	f.exec(t, `UPDATE engine.cluster_nodes SET application_state='drained',drain_reason='operator' WHERE id=$1`, f.nodeID)
	f.exec(t, `INSERT INTO engine.cluster_operations(id,kind,state,current_step,target_node_id,requested_by,payload_json,created_at,updated_at,attempt)
		VALUES($1,'node_maintenance','running',$2,$3,'operator','{"action":"exit"}',1,1,1)`, op.ID, op.CurrentStep, f.nodeID)
	f.exec(t, `UPDATE engine.cluster_state SET active_operation_id=$1 WHERE id=1`, op.ID)
	authority := func() (clusterRecoveryArtifactAuthority, error) {
		return readRecoveryArtifactAuthority(f.ctx, db, holder, op.ID, op.Attempt, f.nodeID)
	}
	if _, err := authority(); !errors.Is(err, errLegacyArtifactRestore) {
		t.Fatalf("old cohort lost the operator restore procedure: %v", err)
	}
	ref := newMaintenanceArtifactNativeFixture().authority.clusterRecoveryArtifactReference
	encoded, err := json.Marshal(ref)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE engine.cluster_state SET config_json=(config_json::jsonb || jsonb_build_object('recovery_artifact_origin',$1::jsonb,'current_recovery_artifact_admission_id',$2::text))::text WHERE id=1`, string(encoded), f.admissionID)
	if _, err := authority(); err == nil || errors.Is(err, errLegacyArtifactRestore) {
		t.Fatal("missing required admission proof treated as legacy or accepted")
	}
	f.exec(t, `UPDATE engine.cluster_operation_events SET details_json=(details_json::jsonb || jsonb_build_object('recovery_artifact_status','required','recovery_artifact',$1::jsonb))::text WHERE operation_id=$2 AND event_type='membership_admitted'`, string(encoded), f.admissionID)
	a, err := authority()
	if err != nil || a.Node.NodeUID != f.health.NodeUID || a.clusterRecoveryArtifactReference != ref {
		t.Fatalf("original admission not bound: %v", err)
	}
	r, node, client, fault := maintenanceArtifactServers(t, f, a)
	for _, suffix := range []string{"minimum_ready_soak", "minimum_role_soak"} {
		op.CurrentStep = "node:" + node.ID + ":" + suffix
		f.exec(t, `UPDATE engine.cluster_operations SET current_step=$2 WHERE id=$1`, op.ID, op.CurrentStep)
		if err := r.verifyMaintenanceArtifact(f.ctx, op, node, client); err != nil {
			t.Fatalf("%s: %v", suffix, err)
		}
	}
	fault.digest.Store(true)
	if err := r.verifyMaintenanceArtifact(f.ctx, op, node, client); err == nil {
		t.Fatal("wrong stored contents accepted")
	}
	fault.digest.Store(false)
	fault.revoke.Store(true)
	if err := r.verifyMaintenanceArtifact(f.ctx, op, node, client); err == nil {
		t.Fatal("lost ownership during read accepted")
	}
	var count int
	if err := db.QueryRowContext(f.ctx, `SELECT count(*) FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='maintenance_shared_storage_verified'`, op.ID).Scan(&count); err != nil || count != 2 {
		t.Fatalf("expected exactly two verified reads: %d, %v", count, err)
	}
	f.exec(t, `UPDATE engine.cluster_application_leases SET expires_at=$2 WHERE holder=$1`, holder, time.Now().Unix()+60)
	f.exec(t, `UPDATE engine.cluster_state SET config_json=(config_json::jsonb-'current_recovery_artifact_admission_id')::text WHERE id=1`)
	if _, err := authority(); err == nil || errors.Is(err, errLegacyArtifactRestore) {
		t.Fatal("lost marker bypassed the restore check")
	}
}

type artifactFixtureFaults struct {
	digest, revoke, interrupt, unready, wrongMachine, drainChanged atomic.Bool
}

func maintenanceArtifactServers(t *testing.T, f automaticRecoveryPostgresFixture, a clusterRecoveryArtifactAuthority) (*kubernetesClusterStepRunner, clusterControllerNode, *http.Client, *artifactFixtureFaults) {
	t.Helper()
	db, holder := f.c.controller.store.db, f.c.controller.holder
	native := newMaintenanceArtifactNativeFixtureFor(a)
	if a.Step == originalDrainPersisted {
		node := native.objects["/api/v1/nodes/"+a.Node.NodeName]
		meta := clusterSSHStorageMap(node, "metadata")
		labels := map[string]any{"borealis.io/application-state": "drained"}
		for k, v := range clusterRoleLabels(false) {
			labels[k] = v
		}
		meta["labels"], meta["annotations"] = labels, map[string]any{"borealis.io/drain-reason": automaticDrainReason(a.Original.Operation)}
		clusterSSHStorageMap(node, "status")["nodeInfo"] = map[string]any{"machineID": "a30b45008a83495b882f8bb05d41335c"}
	}
	fault := &artifactFixtureFaults{}
	kubeServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		object := native.objects[r.URL.RequestURI()]
		if object == nil {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/api/v1/nodes/"+a.Node.NodeName && (fault.wrongMachine.Load() || fault.drainChanged.Load()) {
			// Change only this response. The next tick can observe the restored node.
			var changed map[string]any
			raw, _ := json.Marshal(object)
			if err := json.Unmarshal(raw, &changed); err != nil {
				t.Error(err)
				return
			}
			if fault.wrongMachine.Load() {
				clusterSSHStorageMap(clusterSSHStorageMap(changed, "status"), "nodeInfo")["machineID"] = "b30b45008a83495b882f8bb05d41335c"
			}
			if fault.drainChanged.Load() {
				clusterSSHStorageMap(clusterSSHStorageMap(changed, "metadata"), "labels")["borealis.io/edge-eligible"] = "true"
			}
			object = changed
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(object)
	}))
	t.Cleanup(kubeServer.Close)
	secret, _, ep := recoveryArtifactFixture(t)
	t.Setenv("BOREALIS_OPERATOR_SECRET", secret)
	meta := nestedMap(native.pod, "metadata")
	ep.local.PodName, ep.local.PodUID, ep.local.NodeName = cleanText(meta["name"]), cleanText(meta["uid"]), a.Node.NodeName
	ep.authority = func(ctx context.Context, q clusterRecoveryArtifactRequest) (clusterRecoveryArtifactAuthority, error) {
		return readRecoveryArtifactAuthority(ctx, db, q.Node.Controller, q.OperationID, q.Attempt, q.Node.NodeID)
	}
	ep.read = func() (string, error) {
		if fault.digest.Load() {
			return strings.Repeat("d", 64), nil
		}
		if fault.revoke.Load() {
			_, err := db.ExecContext(f.ctx, `UPDATE engine.cluster_application_leases SET expires_at=0 WHERE holder=$1`, holder)
			if err != nil {
				return "", err
			}
		}
		if fault.interrupt.Load() {
			// Simulate another operation taking and releasing the slot during the read.
			if _, err := db.ExecContext(f.ctx, `UPDATE engine.cluster_state SET active_operation_id=$1 WHERE id=1`, newClusterUUID()); err != nil {
				return "", err
			}
			if _, err := db.ExecContext(f.ctx, `UPDATE engine.cluster_state SET active_operation_id=NULL WHERE id=1`); err != nil {
				return "", err
			}
		}
		return a.ManifestSHA256, nil
	}
	mux := http.NewServeMux()
	mux.Handle(clusterRecoveryArtifactPath, ep)
	mux.HandleFunc("/startup", apiStartupHandler())
	mux.HandleFunc("/live", apiLivenessHandler())
	mux.HandleFunc("/ready", func(w http.ResponseWriter, req *http.Request) {
		if fault.unready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		apiReadinessHandler(&authService{store: &postgresOperatorStore{db: db}})(w, req)
	})
	pod := httptest.NewServer(mux)
	t.Cleanup(pod.Close)
	client := newRecoveryPodHTTPClient(5 * time.Second)
	client.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, pod.Listener.Addr().String())
	}
	r := &kubernetesClusterStepRunner{controllerHolder: holder, db: db, namespace: "borealis", kube: &kubernetesAPIClient{baseURL: kubeServer.URL, httpClient: kubeServer.Client()}}
	node := clusterControllerNode{ID: f.nodeID, Name: a.Node.NodeName}
	return r, node, client, fault
}

func exerciseReturningAPIStorage(t *testing.T, f automaticRecoveryPostgresFixture, r clusterAutomaticRecoveryRecord, runner *kubernetesClusterStepRunner) {
	t.Helper()
	c := f.c.controller
	db := c.store.db
	runner.db = db
	if err := c.reconcileAutomaticNodeIsolation(f.ctx, runner, r.OperationID); err == nil {
		t.Fatal("automatic return accepted a legacy admission without a storage reference")
	}
	ref := newMaintenanceArtifactNativeFixture().authority.clusterRecoveryArtifactReference
	f.exec(t, `UPDATE engine.cluster_state SET config_json=(config_json::jsonb || jsonb_build_object('recovery_artifact_origin',$1::jsonb,'current_recovery_artifact_admission_id',$2::text))::text WHERE id=1`, marshalClusterJSON(ref), f.admissionID)
	f.exec(t, `UPDATE engine.cluster_operation_events SET details_json=(details_json::jsonb || jsonb_build_object('recovery_artifact_status','required','recovery_artifact',$1::jsonb))::text WHERE operation_id=$2 AND event_type='membership_admitted'`, marshalClusterJSON(ref), f.admissionID)
	a, err := readRecoveryArtifactAuthority(f.ctx, db, c.holder, r.OperationID, r.Attempt, r.NodeID)
	if err != nil || a.Original.Operation != r.OperationID {
		t.Fatal("return authority", err)
	}
	probe, node, client, fault := maintenanceArtifactServers(t, f, a)
	op := clusterControllerOperation{ID: r.OperationID, Attempt: r.Attempt, Kind: "node_maintenance", TargetNodeID: r.NodeID, CurrentStep: originalDrainPersisted}
	for _, fail := range []*atomic.Bool{&fault.wrongMachine, &fault.drainChanged} {
		fail.Store(true)
		if err := c.reconcileAutomaticNodeIsolation(f.ctx, probe, r.OperationID); err == nil {
			t.Fatal("changed machine or native drain accepted")
		}
		fail.Store(false)
	}
	var waits int
	if err := db.QueryRowContext(f.ctx, `SELECT count(DISTINCT details_json::jsonb->>'check') FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='automatic_isolation_wait' AND details_json::jsonb->>'step'=$2 AND details_json::jsonb->>'check' IN ($3,$4,$5)`, r.OperationID, originalDrainPersisted, "original shared-storage admission is missing or no longer current: "+errClusterConflict.Error(), "returning Ubuntu installation differs from the original Engine", "original Engine placement or drain changed after startup repair and requires inspection").Scan(&waits); err != nil || waits != 3 {
		t.Fatal("missing distinct recovery diagnostics", waits, err)
	}
	for _, fail := range []*atomic.Bool{&fault.unready, &fault.digest, &fault.interrupt} {
		fail.Store(true)
		if err := probe.verifyMaintenanceArtifact(f.ctx, op, node, client); err == nil {
			t.Fatal("invalid or interrupted return counted as healthy")
		}
		fail.Store(false)
	}
	if err := probe.verifyMaintenanceArtifact(f.ctx, op, node, client); err != nil {
		t.Fatal(err)
	}
	if err := c.reconcileAutomaticNodeIsolation(f.ctx, probe, r.OperationID); err != nil {
		t.Fatal("repeat tick", err)
	}
	var count int
	if err := db.QueryRowContext(f.ctx, `SELECT count(*) FROM engine.cluster_operation_events e
 JOIN engine.cluster_operations o ON o.id=e.operation_id AND o.state='waiting' AND o.current_step=e.event_type AND o.error_text IS NULL
 JOIN engine.cluster_nodes n ON n.id=o.target_node_id AND n.application_state='drained' AND n.drain_reason=$3
 WHERE e.operation_id=$1 AND e.event_type=$2 AND e.details_json::jsonb->>'node_uid'=$4 AND e.details_json::jsonb->>'volume_uid'=$5`, op.ID, originalAPIStorageVerified, automaticDrainReason(op.ID), r.NodeUID, ref.PVUID).Scan(&count); err != nil || count != 1 {
		t.Fatal("expected one fenced return observation", count, err)
	}
}
