package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Exercise the real controller entry, target and credential locking,
// PostgreSQL approval, lost POST response, restart and live backing reader.
// Only the external kube objects and native voter evidence are fixtures.
func checkProtectedPairPreparation(t *testing.T) {
	t.Run("successor cannot restart the worker window", func(t *testing.T) { checkPreparedBackup(t, false, true, pairReadinessWindow) })
	t.Run("successor after lost submit and readback", func(t *testing.T) { checkPreparedBackup(t, true, true, 0) })
	t.Run("successor after UID recorded", func(t *testing.T) { checkPreparedBackup(t, false, true, 0) })
	t.Run("lost submission acknowledgement", func(t *testing.T) { checkPreparedBackup(t, true, false, 0) })
	t.Run("lost initial readback", func(t *testing.T) { checkPreparedBackup(t, false, false, 0) })
}

func checkPreparedBackup(t *testing.T, lost, successor bool, age time.Duration) {
	s := newExpansionTrial()
	s.origin.Epoch = 1
	f, snap, _, proof := newSSHPreparationApprovalFixture(t, false, &s.origin)
	f.op.Payload["require_member_boot"] = true
	f.op.Payload["ssh_source_staging_required"] = false
	schedulerOwnershipFixture(t)
	db, ctx := f.c.store.db, f.ctx
	_, objects, point, _ := recoveryFixtureFor(t, f.op.ID)
	name := clusterActionJobName(f.op.ID, "attempt:1:snapshot")
	pg := objects[clusterSSHStoragePostgresPath]
	clusterSSHStorageMap(pg, "metadata")["uid"] = s.origin.Database
	src := "borealis-postgres-1"
	claim := objects[clusterSSHStorageClaimsPath+"/"+src]
	anySlice(clusterSSHStorageMap(claim, "metadata")["ownerReferences"])[0].(map[string]any)["uid"] = s.origin.Database
	volume := clusterSSHStorageMap(claim, "spec")["volumeName"].(string)
	member := snap.work.Proof.Source.Members[0]
	node := member.NodeID
	d := firstDatabase{NodeID: node, ClusterUID: s.origin.Database, SystemID: s.origin.System, VolumeHandle: volume, ClaimUID: clusterSSHStorageMap(claim, "metadata")["uid"].(string), PVUID: clusterSSHStorageMap(objects[clusterSSHStoragePVPrefix+volume], "metadata")["uid"].(string), VolumeUID: clusterSSHStorageMap(objects[clusterSSHStorageVolumePrefix+volume], "metadata")["uid"].(string)}
	// Seal the same source storage projection before requesting the v2 plan.
	f.exec(t, `UPDATE engine.cluster_state SET config_json=jsonb_set(config_json::jsonb,'{initial_origin}',to_jsonb($1::text))::text WHERE id=1`,
		expansionWire(initialAuthority{Origin: s.origin, Storage: d}))
	f = requestedPairPrejoin(t, f, snap, proof)
	if age > 0 {
		// A valid original request older than the automatic worker window but
		// still inside the normal approval window. No wall clock sleep.
		at := time.Now().Add(-age).Unix()
		f.exec(t, `UPDATE engine.cluster_operations SET payload_json=jsonb_set(payload_json::jsonb,'{ssh_qualification,observed_at}',to_jsonb($2::bigint))::text WHERE id=$1`, f.op.ID, at)
		orig, _, err := f.c.loadClusterSSHPreparationApproval(ctx, f.op)
		if err != nil {
			t.Fatal("aged qualification", err)
		}
		plan, err := clusterSSHPreparationPlanDigest(orig.work.Authorization)
		if err != nil {
			t.Fatal(err)
		}
		f.exec(t, `UPDATE engine.cluster_operations SET payload_json=jsonb_set(jsonb_set(payload_json::jsonb,'{ssh_preparation_request,confirmed_at}',to_jsonb($2::bigint)),'{ssh_preparation_request,plan_sha256}',to_jsonb($3::text))::text WHERE id=$1`, f.op.ID, at, plan)
		refreshPreparedFixture(t, &f)
	}
	// The actual lease and tenure row must agree. Do not use the worker
	// inspection generation or a timestamp as controller ownership.
	f.exec(t, `INSERT INTO engine.cluster_operation_events(cluster_id,event_type,state,message,details_json,created_at)
 VALUES($1,'controller_tenure','succeeded','fixture',$2,$3)`, s.origin.Installation,
		expansionWire(map[string]any{"holder": f.c.holder, "projection": s.origin.Projection, "database": s.origin.Database}), time.Now().Unix())
	var err error
	s.p.operation, s.g.until, err = readTenure(ctx, db, s.origin)
	if err != nil {
		t.Fatal("tenure", err)
	}
	if err = db.QueryRowContext(ctx, "SELECT host(inet_server_addr()),timeline_id FROM pg_catalog.pg_control_checkpoint()").Scan(&s.g.addresses[0], &s.p.timeline); err != nil {
		t.Fatal(err)
	}
	s.p.system, s.p.uid = s.origin.System, s.origin.Database
	s.g.owner = s.p.operation
	s.g.primary = expansionPrimary{src, d.VolumeUID, fmt.Sprintf("%08X", s.p.timeline), d.SystemID, s.p.timeline}
	s.g.replicas[0] = expansionReplica{member: src, storage: d.VolumeUID, fencedOldPrimary: true}
	clusterSSHStorageMap(pg, "metadata")["generation"] = json.Number("1")
	clusterSSHStorageMap(pg, "metadata")["resourceVersion"] = "121"
	pg["spec"] = s.db["spec"]
	for key, val := range map[string]any{"currentPrimary": src, "targetPrimary": src, "instances": 1, "readyInstances": 1, "systemID": fmt.Sprint(s.origin.System)} {
		clusterSSHStorageMap(pg, "status")[key] = val
	}
	clusterSSHStorageMap(s.cr, "metadata")["generation"] = json.Number("1")
	clusterSSHStorageMap(clusterSSHStorageMap(s.cr, "metadata"), "annotations")[expansionClosureKey] = expansionWire(s.origin)
	e := pairCheckpoint(s)
	e.Operation = f.op
	e.Seed.OriginalNodeID = node
	e.Seed.MachineID = member.MachineID
	e.Handoff.Seed = e.Seed
	e.Nodes[0].NodeID, e.Enrolled[0].NodeID, e.Database.PrimaryNodeID, e.Database.ReadyNodes[0] = node, node, node, node
	e.KubeSystemUID, e.Handoff.KubeSystemUID = snap.work.Proof.Source.KubeSystemUID, snap.work.Proof.Source.KubeSystemUID
	e.Nodes[0] = member
	e.Enrolled[0] = topologyMember{NodeID: node, UID: member.NodeUID, MachineID: member.MachineID, Name: member.Name, Address: member.Address, VoterID: e.Voters[0].ID}
	e.Voters[0].Address, e.Voters[0].Name = member.Address, member.Name+"-abcdef01"
	e.State.Status = "Healthy"
	e.State.EdgeVIP, e.State.ControlPlaneVIP = snap.work.Source.EdgeVIP, snap.work.Source.ControlVIP
	e.State.BaselineSHA, e.State.BaselineRelease = snap.work.Source.SHA, snap.work.Source.Release
	e.ServingSHA, e.ServingRelease = e.State.BaselineSHA, e.State.BaselineRelease
	e.Database.initial = d
	e.RecoveryVerified = false
	obj := objects[recoveryBackups+name]
	metadata := clusterSSHStorageMap(obj, "metadata")
	uid := metadata["uid"]
	calls := 0
	phase := "pending"
	k := &kubernetesAPIClient{baseURL: "https://kube.test", httpClient: &http.Client{Transport: bootstrapRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost {
			var wire map[string]any
			if req.URL.Path != strings.TrimSuffix(recoveryBackups, "/") || calls != 0 || json.NewDecoder(req.Body).Decode(&wire) != nil || clusterSSHStorageMap(wire, "metadata")["name"] != name || db.Stats().InUse != 0 {
				t.Fatal("duplicate or invalid submission")
			}
			calls++
			var intent string
			if db.QueryRowContext(ctx, `SELECT details_json::jsonb->>'request' FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='ssh_pair_backup' AND state='pending'`, f.op.ID).Scan(&intent) != nil || intent == "" || intent != clusterSSHStorageMap(clusterSSHStorageMap(wire, "metadata"), "annotations")[pairSnapshotAnnotation] {
				t.Fatal("missing prior intent")
			}
			if _, err := f.c.store.transitionClusterOperation(ctx, "operator", f.op.ID, "cancel"); !errors.Is(err, errClusterConflict) {
				t.Fatal("cancellation released a pending backup submission", err)
			}
			metadata["annotations"] = map[string]any{pairSnapshotAnnotation: intent}
			if lost {
				return nil, io.ErrUnexpectedEOF
			}
			return &http.Response{StatusCode: http.StatusCreated, Body: io.NopCloser(strings.NewReader(expansionWire(obj)))}, nil
		}
		if req.Method != http.MethodGet {
			t.Fatal("unexpected request", req.Method)
		}
		data := objects[req.URL.RequestURI()]
		if req.URL.Path == expansionProjection {
			data = s.cr
		}
		if req.URL.Path == recoveryBackups+name {
			if (!lost || successor) && phase == "pending" {
				return nil, io.ErrUnexpectedEOF
			}
			clusterSSHStorageMap(obj, "status")["phase"] = phase
		}
		status := http.StatusOK
		if data == nil {
			status = http.StatusNotFound
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(expansionWire(data)))}, nil
	})}}
	// Every tick discards process-local observations and rebuilds the controller.
	tick := func() error {
		evidence := protectedExpansionEvidence{
			proof: func(context.Context, string, int64) (expansionProof, error) { return s.p, nil },
			gate:  func(context.Context, *sql.Tx) (expansionGate, error) { return s.g, nil },
			witness: func(context.Context, *sql.Tx, expansionObservation) (expansionRead, error) {
				t.Fatal("premature WAL witness")
				return expansionRead{}, errExpansionHeld
			}}
		w, err := evidence.writer(k, s.origin)
		if err != nil {
			t.Fatal(err)
		}
		ctrl := clusterController{holder: f.c.holder, store: f.c.store, now: time.Now, startup: &initialControllerStartup{pendingDB: db, resume: func(context.Context) (topologyEvidence, error) { return e, nil }}, runner: &kubernetesClusterStepRunner{kube: k, namespace: "borealis", controllerHolder: f.c.holder, protected: &w}}
		handled, err := ctrl.advanceProtectedPair(ctx)
		if !handled {
			t.Fatal("escaped private lane")
		}
		return err
	}
	before := expansionWire(f.op.Payload["ssh_preparation_request"])
	if successor && lost {
		// An unexpected mapping must never become active by adding readiness.
		for _, key := range []string{"SSH_PAIR_AUTO", "ssh_pair_resume", "ssh_pair_reconciliation"} {
			f.exec(t, `UPDATE engine.cluster_operations SET payload_json=jsonb_set(payload_json::jsonb,ARRAY[$2::text],'{}'::jsonb)::text WHERE id=$1`, f.op.ID, key)
			_ = tick()
			if calls != 0 {
				t.Fatal("submitted with an existing mapping", key)
			}
			f.exec(t, `UPDATE engine.cluster_operations SET payload_json=(payload_json::jsonb-$2::text)::text WHERE id=$1`, f.op.ID, key)
		}
	}
	e.CurrentOwner.Generation++
	if err = tick(); err == nil || calls != 0 {
		t.Fatal("stale controller")
	}
	e.CurrentOwner = s.p.operation
	e.Nodes[0].BootID = newClusterUUID()
	if err = tick(); err == nil || calls != 0 {
		t.Fatal("changed source boot")
	}
	e.Nodes[0] = member
	want := errBackingPending
	if !lost || successor {
		want = errExpansionCommit
	}
	if err = tick(); !errors.Is(err, want) || calls != 1 {
		t.Fatal("await backup", err, calls, projectTopology(e, time.Now()))
	}
	if _, err = f.c.store.transitionClusterOperation(ctx, "operator", f.op.ID, "cancel"); !errors.Is(err, errClusterConflict) {
		t.Fatal("cancellation released an unverified backup", err)
	}
	settled := func() error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		return settledExpansionIntents(ctx, tx, s.origin.Installation)
	}
	if err = settled(); !errors.Is(err, errExpansionHeld) {
		t.Fatal("pending backup admitted unrelated work", err)
	}
	original := f.c.holder
	gen := s.p.operation.Generation
	if successor {
		f.c.holder = "recovered-controller"
		f.exec(t, `UPDATE engine.cluster_application_leases SET holder=$1 WHERE name=$2`, f.c.holder, clusterControllerLeaseName)
	}
	f.exec(t, `INSERT INTO engine.cluster_operation_events(cluster_id,event_type,state,message,details_json,created_at)
 SELECT cluster_id,event_type,state,message,jsonb_set(details_json::jsonb,'{holder}',to_jsonb($2::text))::text,created_at FROM engine.cluster_operation_events WHERE id=$1`, gen, f.c.holder)
	if err = tick(); err == nil || calls != 1 {
		t.Fatal("expired generation")
	}
	s.p.operation, s.g.until, err = readTenure(ctx, db, s.origin)
	if err != nil {
		t.Fatal(err)
	}
	e.ExpectedOwner, e.CurrentOwner, s.g.owner = s.p.operation, s.p.operation, s.p.operation
	phase = "completed"
	if successor {
		spoof := func(h string) {
			f.exec(t, `UPDATE engine.cluster_operation_events SET details_json=jsonb_set(details_json::jsonb,'{holder}',to_jsonb($1::text))::text WHERE id=$2`, h, gen)
		}
		spoof("different-signer")
		_ = tick() // A blocked proposal may record the hold and return nil.
		refreshPreparedFixture(t, &f)
		if f.op.State != "waiting" || f.op.Payload[snapshotReceiptKey] != nil || calls != 1 || !errors.Is(settled(), errExpansionHeld) {
			t.Fatal("unbound submitting tenure")
		}
		spoof(original)
		// If both acknowledgements were lost there is no known UID yet.
		// Pin only the original object before trying a same-name replacement.
		if lost {
			phase = "started"
			if err = tick(); !errors.Is(err, errBackingPending) || calls != 1 {
				t.Fatal("recover unobserved submission", err)
			}
			phase = "completed"
		}
	}
	metadata["uid"] = newClusterUUID()
	if err = tick(); err == nil {
		t.Fatal("replaced backup")
	}
	metadata["uid"] = uid
	key := recoveryLonghorn + "snapshots/" + point
	prior := objects[key]
	delete(objects, key)
	if err = tick(); err == nil {
		t.Fatal("missing backing")
	}
	objects[key] = prior
	// A valid observed UID cannot settle a different pending request.
	var pending string
	if err = db.QueryRowContext(ctx, `SELECT details_json FROM engine.cluster_operation_events
 WHERE operation_id=$1 AND event_type='ssh_pair_backup' AND state='pending'`, f.op.ID).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	replacePending := func(raw string) {
		f.exec(t, `UPDATE engine.cluster_operation_events SET details_json=$1 WHERE operation_id=$2 AND event_type='ssh_pair_backup' AND state='pending'`, raw, f.op.ID)
	}
	other := parseClusterJSON(pending)
	other["request"] = sha256HexText("other pair")
	replacePending(expansionWire(other))
	if err = tick(); !errors.Is(err, errExpansionHeld) || calls != 1 {
		t.Fatal("approved mixed backup history", err, calls)
	}
	replacePending(pending)
	refreshPreparedFixture(t, &f)
	if f.op.State != "waiting" || f.op.Payload[snapshotReceiptKey] != nil {
		t.Fatal("premature release")
	}
	if age > 0 {
		err = tick()
		refreshPreparedFixture(t, &f)
		if !errors.Is(err, errClusterConflict) || f.op.State != "waiting" || f.op.Payload[snapshotReceiptKey] != nil || calls != 1 || !errors.Is(settled(), errExpansionHeld) {
			t.Fatal("published expired worker mapping", err, f.op.State)
		}
		return
	}
	if err = tick(); err != nil {
		t.Fatal("recovery", err)
	}
	refreshPreparedFixture(t, &f)
	receipt := clusterSSHStorageMap(f.op.Payload, snapshotReceiptKey)
	if calls != 1 || f.op.CurrentStep != clusterSSHPreparationOperationStep || !pairAwaitingTargets(f.op) || before != expansionWire(f.op.Payload["ssh_preparation_request"]) || !pairRecoverySource(d, s.origin, node, receipt) || receipt["backup_uid"] != uid {
		t.Fatal("missing exact atomic recovery point", calls, f.op.State)
	}
	if err = settled(); err != nil {
		t.Fatal("verified backup blocked admission", err)
	}
	// Discard the controller and reconstruct recovery from the actual
	// authorization, historical submission and live Backup before claiming.
	cold := coldRuntime{db: db, k: k, a: initialAuthority{Origin: s.origin, Storage: d, Member: e.Enrolled[0]}}
	if err = cold.checkRecovery(ctx, f.op); err != nil {
		t.Fatal("cold recovery of selected backup", err)
	}
	annotations := clusterSSHStorageMap(metadata, "annotations")
	request := annotations[pairSnapshotAnnotation]
	annotations[pairSnapshotAnnotation] = other["request"]
	if err = cold.checkRecovery(ctx, f.op); err == nil {
		t.Fatal("accepted substituted live request")
	}
	annotations[pairSnapshotAnnotation] = request
	stale := f.op
	stale.Attempt++
	if err = cold.checkRecovery(ctx, stale); err == nil {
		t.Fatal("accepted a prior pair attempt")
	}
	replacePending(expansionWire(other))
	if err = cold.checkRecovery(ctx, f.op); err == nil {
		t.Fatal("accepted mixed history after restart")
	}
	if _, err = f.c.store.claimFencedSSHPreparation(ctx, f.op, f.c.holder, newClusterUUID()); err == nil {
		t.Fatal("claimed targets with mixed backup history")
	}
	replacePending(pending)
	// Removing the receipt cannot downgrade the signed source to the
	// ordinary claim path, even though the reservation itself is intact.
	var raw string
	if err = db.QueryRowContext(ctx, `SELECT payload_json FROM engine.cluster_operations WHERE id=$1`, f.op.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE engine.cluster_operations SET payload_json=(payload_json::jsonb-'verified_recovery_point')::text WHERE id=$1`, f.op.ID)
	if _, err = f.c.store.claimFencedSSHPreparation(ctx, f.op, f.c.holder, newClusterUUID()); err == nil {
		t.Fatal("missing recovery point downgraded the claim")
	}
	f.exec(t, `UPDATE engine.cluster_operations SET payload_json=$2 WHERE id=$1`, f.op.ID, raw)
	if successor {
		var count int
		if err = db.QueryRowContext(ctx, `SELECT count(*) FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='ssh_pair_continued' AND details_json::jsonb->>'previous_holder'=$2 AND details_json::jsonb->>'holder'=$3 AND (details_json::jsonb->>'generation')::bigint=$4`, f.op.ID, original, f.c.holder, s.p.operation.Generation).Scan(&count); err != nil || count != 1 {
			t.Fatal("continuation", count, err)
		}
		mapping, ok := automaticPair(raw)
		if !ok || mapping.Controller != f.c.holder || mapping.Attempt != 0 {
			t.Fatal("missing successor binding")
		}
		if _, err = f.c.store.claimFencedSSHPreparation(ctx, f.op, original, newClusterUUID()); err == nil {
			t.Fatal("expired holder retained access")
		}
	}
	work, err := f.c.store.claimFencedSSHPreparation(ctx, f.op, f.c.holder, newClusterUUID())
	if err != nil {
		t.Fatal("prepared claim", err)
	}
	if lost && !successor {
		checkJoiningVoters(t, f, s.origin, e, work)
	}
}

// Follow an actual queued (or committed, response-lost) reservation. Only
// the inspection transition may run. Nothing here reports hosts as joined.
func checkQueuedPairInspection(t *testing.T, ctx context.Context, db *sql.DB, s *expansionTrial, source clusterSSHQueueSource, id, address string) {
	t.Helper()
	o := s.origin
	if _, err := db.ExecContext(ctx, `INSERT INTO engine.cluster_operation_events(cluster_id,event_type,state,message,details_json,created_at)
 VALUES($1,'controller_tenure','succeeded','fixture',$2,$3)`, o.Installation,
		expansionWire(map[string]any{"holder": s.g.owner.Holder, "projection": o.Projection, "database": o.Database}), time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	var err error
	s.p.operation, s.g.until, err = readTenure(ctx, db, o)
	if err != nil {
		t.Fatal(err)
	}
	s.g.owner = s.p.operation
	s.g.addresses[0] = address
	s.g.primary = expansionPrimary{"borealis-postgres-1", newClusterUUID(), fmt.Sprintf("%08X", s.p.timeline), o.System, s.p.timeline}
	e := pairCheckpoint(s)
	e.State.Status, e.State.EdgeVIP, e.State.ControlPlaneVIP = source.Status, source.EdgeVIP, source.ControlVIP
	e.ServingSHA, e.State.BaselineSHA, e.ServingRelease, e.State.BaselineRelease = source.SHA, source.SHA, source.Release, source.Release
	e.Database.initial = firstDatabase{NodeID: e.Database.PrimaryNodeID, ClusterUID: o.Database, SystemID: o.System, VolumeUID: s.g.primary.storage}
	e.RecoveryVerified = false
	w := expansionWriter{origin: o, proof: s.p, runtime: new(expansionRuntime),
		witness: func(context.Context, *sql.Tx, expansionObservation) (expansionRead, error) {
			t.Fatal("WAL before inspection")
			return expansionRead{}, errExpansionHeld
		},
		observe: func(context.Context, *sql.Tx) (expansionObservation, error) {
			return expansionObservation{gate: s.g, database: s.db, cluster: s.cr}, nil
		}}
	c := clusterController{holder: s.g.owner.Holder, now: time.Now, startup: &initialControllerStartup{pendingDB: db, resume: func(context.Context) (topologyEvidence, error) { return e, nil }},
		runner: &kubernetesClusterStepRunner{kube: &kubernetesAPIClient{}, actionImage: "registry.example/borealis@sha256:" + strings.Repeat("a", 64), namespace: "borealis", controllerHolder: s.g.owner.Holder, protected: &w}}
	for _, step := range []string{"preflight", "preflight", clusterSSHInspectionOperationStep} {
		if err := db.QueryRowContext(ctx, "SELECT state,current_step FROM engine.cluster_operations WHERE id=$1", id).Scan(&e.Operation.State, &e.Operation.CurrentStep); err != nil || e.Operation.CurrentStep != step {
			t.Fatal("unexpected phase", err, e.Operation.State, e.Operation.CurrentStep)
		}
		if ok, err := c.advanceProtectedPair(ctx); !ok || err != nil {
			t.Fatal("inspection", step, err)
		}
	}
	var starts int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='ssh_inspection_started'", id).Scan(&starts); err != nil || starts != 1 {
		t.Fatal("inspection started", starts, err)
	}
}
