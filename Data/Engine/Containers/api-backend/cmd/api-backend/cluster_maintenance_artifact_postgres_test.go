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
	digest, revoke, interrupt, unready, wrongMachine, drainChanged, returnedActive atomic.Bool
	agentFingerprint                                                               string
	wrongAgentKey                                                                  atomic.Bool
	cordoned                                                                       atomic.Bool
	pressure                                                                       atomic.Pointer[string]
}

func maintenanceArtifactServers(t *testing.T, f automaticRecoveryPostgresFixture, a clusterRecoveryArtifactAuthority) (*kubernetesClusterStepRunner, clusterControllerNode, *http.Client, *artifactFixtureFaults) {
	t.Helper()
	db, holder := f.c.controller.store.db, f.c.controller.holder
	native := newMaintenanceArtifactNativeFixtureFor(a)
	if a.Step == originalDrainPersisted || a.Step == survivingEdgeVerified {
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
		if r.URL.Path == "/api/v1/nodes/"+a.Node.NodeName && (fault.wrongMachine.Load() || fault.drainChanged.Load() || fault.returnedActive.Load() || fault.cordoned.Load() || fault.pressure.Load() != nil) {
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
			if fault.returnedActive.Load() {
				clusterSSHStorageMap(clusterSSHStorageMap(changed, "metadata"), "labels")["borealis.io/application-state"] = "active"
			}
			if fault.drainChanged.Load() {
				clusterSSHStorageMap(clusterSSHStorageMap(changed, "metadata"), "labels")["borealis.io/edge-eligible"] = "true"
			}
			if fault.cordoned.Load() {
				clusterSSHStorageMap(changed, "spec")["unschedulable"] = true
			}
			if pressure := fault.pressure.Load(); pressure != nil {
				status := clusterSSHStorageMap(changed, "status")
				status["conditions"] = append(anySlice(status["conditions"]), map[string]any{"type": *pressure, "status": "True"})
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
	fingerprint, sign := recoveryTestAgent(t)
	fault.agentFingerprint = fingerprint
	_, signOther := recoveryTestAgent(t)
	ep.agent = func(ctx context.Context, q clusterRecoveryArtifactRequest) (*recoveryAgentProof, error) {
		current, err := selectRecoveryAgent(ctx, db, q.Agent.GUID)
		if err != nil || current == nil || *current != *q.Agent {
			return nil, errClusterConflict
		}
		challenge, err := clusterSSHPreparationDigest(q)
		if err != nil {
			return nil, err
		}
		if fault.wrongAgentKey.Load() {
			return signOther(challenge), nil
		}
		return sign(challenge), nil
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
	var count int
	if err := db.QueryRowContext(f.ctx, `SELECT count(*) FROM engine.cluster_operation_events e
 JOIN engine.cluster_operations o ON o.id=e.operation_id AND o.state='waiting' AND o.current_step=e.event_type AND o.error_text IS NULL
 JOIN engine.cluster_nodes n ON n.id=o.target_node_id AND n.application_state='drained' AND n.drain_reason=$3
 WHERE e.operation_id=$1 AND e.event_type=$2 AND e.details_json::jsonb->>'node_uid'=$4 AND e.details_json::jsonb->>'volume_uid'=$5`, op.ID, originalAPIStorageVerified, automaticDrainReason(op.ID), r.NodeUID, ref.PVUID).Scan(&count); err != nil || count != 1 {
		t.Fatal("expected one fenced return observation", count, err)
	}
}

func exerciseReturningAgentAfterOffline(t *testing.T, f automaticRecoveryPostgresFixture, incident clusterAutomaticRecoveryRecord, owner, mode string) {
	t.Helper()
	c := f.c.controller
	db := c.store.db
	a, err := readRecoveryArtifactAuthority(f.ctx, db, c.holder, incident.OperationID, incident.Attempt, incident.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	probe, node, client, fault := maintenanceArtifactServers(t, f, a)
	op := clusterControllerOperation{ID: incident.OperationID, Attempt: incident.Attempt, Kind: "node_maintenance", TargetNodeID: node.ID, CurrentStep: survivingEdgeVerified}
	fault.digest.Store(true)
	if err := probe.verifyMaintenanceArtifact(f.ctx, op, node, client); err == nil {
		t.Fatal("offline roster hid incorrect shared-storage contents")
	}
	fault.digest.Store(false)
	fault.cordoned.Store(true)
	if err := probe.verifyMaintenanceArtifact(f.ctx, op, node, client); err == nil || !strings.Contains(err.Error(), "cordoned") {
		t.Fatalf("a cordoned Engine must wait for normal placement: %v", err)
	}
	fault.cordoned.Store(false)
	for _, pressure := range []string{"MemoryPressure", "DiskPressure", "PIDPressure"} {
		fault.pressure.Store(&pressure)
		if err := probe.verifyMaintenanceArtifact(f.ctx, op, node, client); err == nil || !strings.Contains(err.Error(), pressure) {
			t.Fatalf("a returning Engine reported %s: %v", pressure, err)
		}
	}
	fault.pressure.Store(nil)
	for range 2 {
		if err := probe.verifyMaintenanceArtifact(f.ctx, op, node, client); err != nil {
			t.Fatal(err)
		}
	}
	var deferred int
	if err := db.QueryRowContext(f.ctx, `SELECT count(*) FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type=$2 AND details_json::jsonb->>'volume_uid'=$3 AND details_json::jsonb->>'pod_uid' IS NOT NULL`, op.ID, recoveryAgentsOfflineEvent, a.PVUID).Scan(&deferred); err != nil || deferred != 1 {
		t.Fatal("all-offline deferral must retain one verified storage read", deferred, err)
	}
	// A new installation has no device, site assignment or route to probe.
	// Complete the same return path before creating any Agent fixture.
	var guid string
	if mode == "host no enrollments" {
		var devices int
		if err := db.QueryRowContext(f.ctx, `SELECT count(*) FROM engine.devices`).Scan(&devices); err != nil || devices != 0 {
			t.Fatal("expected empty enrollment inventory", devices, err)
		}
	} else {
		guid = strings.ToUpper(newClusterUUID())
		var site int64
		if err := db.QueryRowContext(f.ctx, `INSERT INTO engine.sites(name) VALUES($1) RETURNING id`, guid).Scan(&site); err != nil {
			t.Fatal(err)
		}
		worker := schedulerK3sSiteWorkerGUID(site)
		t.Cleanup(func() {
			f.exec(t, `DELETE FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1`, worker)
			f.exec(t, `DELETE FROM engine.device_sites WHERE device_hostname=$1`, guid)
			f.exec(t, `DELETE FROM engine.devices WHERE guid=$1`, guid)
			f.exec(t, `DELETE FROM engine.sites WHERE id=$1`, site)
		})
		f.exec(t, `INSERT INTO engine.devices(guid,hostname,status,last_seen,ssl_key_fingerprint) VALUES($1,$1,'active',$2,$3)`, guid, time.Now().Unix(), fault.agentFingerprint)
		f.exec(t, `INSERT INTO engine.device_sites(device_hostname,site_id) VALUES($1,$2)`, guid, site)
		if err := probe.verifyMaintenanceArtifact(f.ctx, op, node, client); err == nil {
			t.Fatal("online Agent without a worker treated as offline")
		}
		t.Setenv("BOREALIS_DEPLOYMENT_PROFILE_RANK", "1")
		snapshot := schedulerAdmissionSnapshot(site)
		pod := siteWorkerPodNameForSite(site)
		snapshot["name"], snapshot["node_name"] = pod, "admission-test-03"
		placement := schedulerWorkerPlacement(snapshot)
		placement["route_generation"] = 1
		f.exec(t, `INSERT INTO engine.job_scheduler_worker_routes(worker_guid,site_id,container_name,route_name,route_path_prefix,route_file_path,upstream_scheme,upstream_host,upstream_port,status,generation,metadata_json,created_at,updated_at) VALUES($1,$2,$3,$3,$5,'','http','10.43.11.11',58432,'active',1,$4,1,1)`, worker, site, pod, marshalClusterJSON(map[string]any{schedulerWorkerPlacementKey: placement}), schedulerDefaultRouteRoot+"/"+worker)
		fault.wrongAgentKey.Store(true)
		if err := probe.verifyMaintenanceArtifact(f.ctx, op, node, client); err == nil {
			t.Fatal("accepted signature from an unrelated device")
		}
		fault.wrongAgentKey.Store(false)
		for range 2 {
			if err := probe.verifyMaintenanceArtifact(f.ctx, op, node, client); err != nil {
				t.Fatal(err)
			}
		}
		var events int
		if err := db.QueryRowContext(f.ctx, `SELECT count(*) FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type=$2 AND details_json::jsonb->>'device_guid'=$3 AND details_json::jsonb->>'worker_guid'=$4`, op.ID, recoveryAgentPathEvent, guid, worker).Scan(&events); err != nil || events != 1 {
			t.Fatalf("confirmed return evidence: count=%d err=%v", events, err)
		}
		// The incident and device remain the same while a replacement worker
		// receives a new route generation. The old proof cannot qualify that path.
		placement["route_generation"] = 2
		f.exec(t, `UPDATE engine.job_scheduler_worker_routes SET generation=2,metadata_json=$2 WHERE worker_guid=$1`, worker, marshalClusterJSON(map[string]any{schedulerWorkerPlacementKey: placement}))
		fault.wrongAgentKey.Store(true)
		if err := probe.verifyMaintenanceArtifact(f.ctx, op, node, client); err == nil {
			t.Fatal("prior worker proof hid an invalid signature after reassignment")
		}
		fault.wrongAgentKey.Store(false)
		if err := probe.verifyMaintenanceArtifact(f.ctx, op, node, client); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRowContext(f.ctx, `SELECT count(*) FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type=$2 AND details_json::jsonb->>'route_generation'='2'`, op.ID, recoveryAgentPathEvent).Scan(&events); err != nil || events != 1 {
			t.Fatal("replacement worker proof missing", events, err)
		}
		var state string
		if err := db.QueryRowContext(f.ctx, `SELECT application_state FROM engine.cluster_nodes WHERE id=$1`, node.ID).Scan(&state); err != nil || state != "drained" {
			t.Fatalf("agent check changed placement: state=%q err=%v", state, err)
		}
		if mode == "host surviving edge" {
			return
		}
		// No enrolled device is reachable when this member finishes recovery.
		f.exec(t, `UPDATE engine.devices SET last_seen=0 WHERE guid=$1`, guid)
		if err := probe.verifyMaintenanceArtifact(f.ctx, op, node, client); err != nil {
			t.Fatal(err)
		}
	}
	// The controller observes infrastructure every two seconds, even between
	// five-second return probes. One failed replica observation breaks the soak.
	c.returnSoak.observe(incident.OperationID, owner, newClusterUUID(), incident.Attempt, c.now())
	c.lastSharedArtifactError = "Longhorn volume degraded"
	if err := c.reconcileAutomaticNodeIsolation(f.ctx, probe, incident.OperationID); err == nil || !strings.Contains(err.Error(), "healthy replicas") {
		t.Fatalf("intervening storage failure was skipped during return: %v", err)
	}
	c.lastSharedArtifactError = ""
	c.returnSoak = automaticReturnSoak{}
	exerciseAutomaticExit(t, f, incident, owner)
	c.now = time.Now
	child, ok, err := c.claimOperation(f.ctx)
	if err != nil || !ok || child.Payload["supersedes_automatic_incident"] != incident.OperationID {
		t.Fatal("restore handoff", ok, err)
	}
	if err := c.completeOperation(f.ctx, child, nil); err != nil {
		t.Fatal(err)
	}
	op.CurrentStep = originalDeferredAgentCheck
	readState := func() string {
		t.Helper()
		var step string
		if err := db.QueryRowContext(f.ctx, `SELECT current_step FROM engine.cluster_operations WHERE id=$1`, op.ID).Scan(&step); err != nil {
			t.Fatal(err)
		}
		return step
	}
	if step := readState(); step != originalDeferredAgentCheck {
		t.Fatal("missing deferred check", step)
	}
	fault.returnedActive.Store(true)
	if err := probe.verifyMaintenanceArtifact(f.ctx, op, node, client); err != nil || readState() != originalDeferredAgentCheck {
		t.Fatal("offline device changed completed restore", err)
	}
	if mode == "host no enrollments" {
		return
	}
	f.exec(t, `UPDATE engine.devices SET last_seen=floor(extract(epoch from clock_timestamp()))::bigint WHERE guid=$1`, guid)
	fault.wrongAgentKey.Store(true)
	if err := probe.verifyMaintenanceArtifact(f.ctx, op, node, client); err == nil || readState() != originalDeferredAgentCheck {
		t.Fatal("invalid reconnect proof consumed deferred check", err)
	}
	fault.wrongAgentKey.Store(false)
	if err := probe.verifyMaintenanceArtifact(f.ctx, op, node, client); err != nil || readState() != "automatic_recovery_completed" {
		t.Fatal("valid reconnect failed to complete original incident", err)
	}
	if err := probe.verifyMaintenanceArtifact(f.ctx, op, node, client); err == nil {
		t.Fatal("completed deferred check retained authority")
	}
}
