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
	native := newMaintenanceArtifactNativeFixtureFor(a)
	kubeServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		object := native.objects[r.URL.RequestURI()]
		if object == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(object)
	}))
	defer kubeServer.Close()
	secret, _, ep := recoveryArtifactFixture(t)
	t.Setenv("BOREALIS_OPERATOR_SECRET", secret)
	meta := nestedMap(native.pod, "metadata")
	ep.local.PodName, ep.local.PodUID, ep.local.NodeName = cleanText(meta["name"]), cleanText(meta["uid"]), a.Node.NodeName
	ep.authority = func(ctx context.Context, q clusterRecoveryArtifactRequest) (clusterRecoveryArtifactAuthority, error) {
		return readRecoveryArtifactAuthority(ctx, db, q.Node.Controller, q.OperationID, q.Attempt, q.Node.NodeID)
	}
	var badDigest atomic.Bool
	var revoke atomic.Bool
	ep.read = func() (string, error) {
		if badDigest.Load() {
			return strings.Repeat("0", 64), nil
		}
		if revoke.Load() {
			_, err := db.ExecContext(f.ctx, `UPDATE engine.cluster_application_leases SET expires_at=0 WHERE holder=$1`, holder)
			if err != nil {
				return "", err
			}
		}
		return ref.ManifestSHA256, nil
	}
	pod := httptest.NewServer(ep)
	defer pod.Close()
	client := newRecoveryPodHTTPClient(5 * time.Second)
	client.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, pod.Listener.Addr().String())
	}
	r := &kubernetesClusterStepRunner{controllerHolder: holder, db: db, namespace: "borealis", kube: &kubernetesAPIClient{baseURL: kubeServer.URL, httpClient: kubeServer.Client()}}
	node := clusterControllerNode{ID: f.nodeID, Name: a.Node.NodeName}
	for _, suffix := range []string{"minimum_ready_soak", "minimum_role_soak"} {
		op.CurrentStep = "node:" + node.ID + ":" + suffix
		f.exec(t, `UPDATE engine.cluster_operations SET current_step=$2 WHERE id=$1`, op.ID, op.CurrentStep)
		if err := r.verifyMaintenanceArtifact(f.ctx, op, node, client); err != nil {
			t.Fatalf("%s: %v", suffix, err)
		}
	}
	badDigest.Store(true)
	if err := r.verifyMaintenanceArtifact(f.ctx, op, node, client); err == nil {
		t.Fatal("wrong stored contents accepted")
	}
	badDigest.Store(false)
	revoke.Store(true)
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
