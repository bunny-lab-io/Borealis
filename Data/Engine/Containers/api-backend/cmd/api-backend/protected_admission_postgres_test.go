package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// The v2 authorization must be minted after the seed is present. Never
// manufacture a replacement digest or adjust an already approved payload.
func seedProtectedPairOrigin(t *testing.T, f sshPreparationAuthorityFixture, origin *expansionFence) {
	t.Helper()
	if err := f.c.store.db.QueryRowContext(f.ctx, `SELECT cluster_id,system_identifier::text
 FROM engine.cluster_state CROSS JOIN pg_catalog.pg_control_system() WHERE id=1`).Scan(&origin.Installation, &origin.System); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE engine.cluster_state SET config_json=jsonb_set(config_json::jsonb,'{expansion_drain}',to_jsonb($1::text))::text
 WHERE id=1 AND NOT(config_json::jsonb ? 'expansion_drain')`, expansionWire(*origin))
}

// Real PostgreSQL locks and approval, synthetic controller evidence and
// conditional HTTP targets. Recreate the controller for every tick. Only
// the close is allowed until the independent WAL subtest authorizes the
// checkpoint and combined policy request. Lose all three responses.
func exerciseProtectedPairAdmission(t *testing.T) {
	s := newExpansionTrial()
	s.origin.Epoch = 1
	f, _, prepared, _ := preparedAdmissionWithOrigin(t, false, &s.origin, true)
	schedulerOwnershipFixture(t)
	db, ctx := f.c.store.db, f.ctx
	if prepared.authorization.Version != 2 {
		t.Fatal("legacy fixture")
	}
	observer, err := sql.Open("postgres", os.Getenv("BOREALIS_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	var expiry int64
	if err := db.QueryRowContext(ctx, `SELECT expires_at,timeline_id FROM engine.cluster_application_leases
 CROSS JOIN pg_catalog.pg_control_checkpoint() WHERE name=$1 AND holder=$2`, clusterControllerLeaseName, f.c.holder).Scan(&expiry, &s.p.timeline); err != nil {
		t.Fatal(err)
	}
	s.p.system = s.origin.System
	s.p.operation = operationOwner{ID: f.op.ID, Holder: f.c.holder, Attempt: f.op.Attempt, Generation: max(prepared.receipt.Targets[0].Generation, prepared.receipt.Targets[1].Generation)}
	s.g.owner, s.g.until = s.p.operation, time.Unix(expiry, 0)
	s.g.primary = expansionPrimary{"borealis-postgres-1", newClusterUUID(), fmt.Sprintf("%08X", s.p.timeline), s.origin.System, s.p.timeline}
	clusterSSHStorageMap(s.db, "metadata")["generation"] = json.Number("1")
	s.db["status"] = map[string]any{"currentPrimary": s.g.primary.member, "targetPrimary": s.g.primary.member, "instances": 1, "readyInstances": 1, "systemID": fmt.Sprint(s.origin.System)}
	s.g.replicas[0] = expansionReplica{member: s.g.primary.member, storage: s.g.primary.storage, fencedOldPrimary: true}
	if err := db.QueryRowContext(ctx, "SELECT host(inet_server_addr())").Scan(&s.g.addresses[0]); err != nil {
		t.Fatal(err)
	}
	allowWAL := false
	meta := clusterSSHStorageMap(s.cr, "metadata")
	meta["generation"] = json.Number("1")
	clusterSSHStorageMap(meta, "annotations")[expansionClosureKey] = expansionWire(s.origin)
	closed := s.origin.transition(f.op.ID, true)
	var sent int
	kube := &kubernetesAPIClient{baseURL: "https://kube.test", httpClient: &http.Client{Transport: bootstrapRoundTripper(func(req *http.Request) (*http.Response, error) {
		obj := map[string]map[string]any{clusterSSHStoragePostgresPath: s.db, expansionProjection: s.cr}[req.URL.Path]
		if obj == nil {
			t.Fatal("unknown target", req.URL.Path)
		}
		if req.Method == http.MethodGet {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(expansionWire(obj)))}, nil
		}
		var patch map[string]any
		want := expansionProjection
		if sent == 2 {
			want = clusterSSHStoragePostgresPath
		}
		if req.Method != http.MethodPatch || req.URL.Path != want || sent > 2 || !allowWAL && sent != 0 || json.NewDecoder(req.Body).Decode(&patch) != nil {
			t.Fatal("unexpected mutation")
		}
		// The send must follow the committed reservation on a different
		// connection and release all operation locks before network I/O.
		var intent string
		if err := observer.QueryRowContext(ctx, `SELECT details_json::jsonb->>'intent' FROM engine.cluster_operation_events
 WHERE operation_id=$1 AND event_type='expansion_mutation' AND state='pending' ORDER BY id DESC LIMIT 1`, f.op.ID).Scan(&intent); err != nil ||
			intent != expansionAnnotation(patch, expansionReceiptKey) || db.Stats().InUse != 0 || !s.deliver(t, obj, patch) || expansionAnnotation(s.cr, expansionClosureKey) != expansionWire(closed) {
			t.Fatal("uncommitted or mismatched close", err)
		}
		sent++
		return nil, io.ErrUnexpectedEOF
	})}}
	checkpoint := pairCheckpoint(s)
	adapter := func() *clusterController {
		t.Helper()
		evidence := protectedExpansionEvidence{
			gate: func(context.Context, *sql.Tx) (expansionGate, error) { return s.g, nil },
			proof: func(_ context.Context, id string, attempt int64) (expansionProof, error) {
				if id != f.op.ID || attempt != f.op.Attempt {
					t.Fatal("selected wrong active operation")
				}
				return s.p, nil
			},
			witness: func(ctx context.Context, tx *sql.Tx, o expansionObservation) (expansionRead, error) {
				if !allowWAL {
					t.Fatal("requested unapproved policy change")
				}
				var end sql.NullString
				if err := tx.QueryRowContext(ctx, "SELECT pg_current_wal_flush_lsn()::text").Scan(&end); err != nil {
					t.Fatal(err)
				}
				_, r := s.observe()
				r.replay, _ = recoveryDatabaseWAL(end)
				r.primary, r.marker = s.g.primary.member, ""
				return r, nil
			},
		}
		w, err := evidence.writer(kube, s.origin)
		if err != nil {
			t.Fatal(err)
		}
		c := clusterController{holder: f.c.holder, store: f.c.store, startup: &initialControllerStartup{pendingDB: db, resume: func(context.Context) (topologyEvidence, error) { return checkpoint, nil }}, runner: &kubernetesClusterStepRunner{kube: kube, protected: &w}}
		if w.proof != (expansionProof{}) || w.selectProof == nil {
			t.Fatal("recovered authority before observing operation")
		}
		return &c
	}
	if _, err := adapter().advanceProtectedPair(ctx); err == nil || sent != 0 {
		t.Fatal("unreserved admission")
	}
	if err := f.c.reserveClusterSSHPreparedAdmissionRun(ctx, f.op, prepared, preparedAdmissionReservationObservation(t, f, prepared)); err != nil {
		t.Fatal(err)
	}
	checkpoint.Unlocked = false
	if _, err := adapter().advanceProtectedPair(ctx); !errors.Is(err, errExpansionHeld) || sent != 0 {
		t.Fatal("locked checkpoint", err)
	}
	var reserved bool
	if err := observer.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM engine.cluster_operation_events
         WHERE operation_id=$1 AND event_type='expansion_mutation')`, f.op.ID).Scan(&reserved); err != nil || reserved {
		t.Fatal("reserved while locked", err)
	}
	checkpoint.Unlocked = true
	prior, err := observer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer prior.Rollback()
	var held bool
	if err := prior.QueryRowContext(ctx, expansionShared, s.origin.Installation).Scan(&held); err != nil || !held {
		t.Fatal(err)
	}
	if _, err := adapter().advanceProtectedPair(ctx); !errors.Is(err, errExpansionHeld) || sent != 0 {
		t.Fatal("ignored open transaction", err)
	}
	if err := prior.Rollback(); err != nil {
		t.Fatal(err)
	}
	if step, err := adapter().advanceProtectedPair(ctx); !step || !errors.Is(err, errExpansionCommit) || sent != 1 {
		t.Fatal("missing lost response", step, err, sent)
	}
	checkpoint.RecoveryVerified = false
	if _, err := adapter().advanceProtectedPair(ctx); !errors.Is(err, errExpansionHeld) || sent != 1 {
		t.Fatal("lost recovery evidence", err)
	}
	checkpoint.RecoveryVerified = true
	// The previous controller applied the close but never saw the reply.
	// Inspect that one effect under the new independently observed claim.
	old := adapter()
	before := f.c.holder
	f.c.holder = "borealis-controller-02-" + newClusterUUID()
	f.exec(t, `UPDATE engine.cluster_application_leases SET holder=$2 WHERE name=$1 AND holder=$3`, clusterControllerLeaseName, f.c.holder, before)
	s.p.operation.Holder = f.c.holder
	s.g.owner = s.p.operation
	checkpoint = pairCheckpoint(s)
	if _, err := adapter().advanceProtectedPair(ctx); !errors.Is(err, errExpansionHeld) || sent != 1 {
		t.Fatal("same generation assumed custody", err)
	}
	s.p.operation.Generation++
	s.g.owner = s.p.operation
	checkpoint = pairCheckpoint(s)
	checkpoint.Fenced = false
	if _, err := adapter().advanceProtectedPair(ctx); !errors.Is(err, errExpansionHeld) || sent != 1 {
		t.Fatal("unfenced successor", err)
	}
	checkpoint.Fenced = true
	var priorMapping string
	for _, expected := range []string{"applied", "continued", "drain and record SQL", "observe"} {
		if step, err := adapter().advanceProtectedPair(ctx); !step || err != nil {
			t.Fatal("restart", expected, step, err)
		}
		var unchanged bool
		if err := db.QueryRowContext(ctx, `SELECT payload_json,(payload_json::jsonb-'ssh_pair_auto')=($2::jsonb-'ssh_pair_auto')
        FROM engine.cluster_operations WHERE id=$1`, f.op.ID, prepared.payload).Scan(&priorMapping, &unchanged); err != nil || !unchanged {
			t.Fatal("signed content changed", err)
		}
		if (expected == "applied") != (preparedExecutor(priorMapping) == before) {
			t.Fatal("holder transfer preceded outstanding request reconciliation", expected)
		}
	}
	var audit int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='ssh_pair_continued'
     AND details_json::jsonb->>'holder'=$2 AND details_json::jsonb->>'previous_holder'=$3 AND (details_json::jsonb->>'generation')::bigint=$4`, f.op.ID, f.c.holder, before, s.p.operation.Generation).Scan(&audit); err != nil || audit != 1 {
		t.Fatal("no unique successor receipt", err, audit)
	}
	if _, err := old.advanceProtectedPair(ctx); err == nil || sent != 1 {
		t.Fatal("stale predecessor resumed after mapping")
	}

	var events, receipt string
	if err := observer.QueryRowContext(ctx, `SELECT config_json::jsonb->>'expansion_drain',
 (SELECT string_agg(state,',' ORDER BY id) FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='expansion_mutation')
 FROM engine.cluster_state WHERE id=1 AND active_operation_id=$1`, f.op.ID).Scan(&receipt, &events); err != nil || receipt != expansionWire(closed) || events != "pending,applied" || sent != 1 {
		t.Fatal("unreconciled admission", err, events, sent)
	}
	t.Run("recorded_reclose", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer rollbackQuietly(tx)
		intent := expansionMutation{Target: clusterSSHStorageIdentity{"borealis", s.origin.Projection, "example-12"}, From: s.origin, Owner: s.p.operation, Action: "reclose quorum", Before: sha256HexText("original")}
		recorded := func(value expansionFence) bool {
			return recordedExpansionCycle(ctx, tx, s.origin, s.p.operation.ID, value)
		}
		later := intent.closure()
		open := s.origin.transition(intent.Owner.ID, false).transition(intent.Owner.ID, false)
		add := func(state string, m expansionMutation) {
			if err := insertClusterEvent(ctx, tx, m.Owner.ID, "", s.origin.Installation, "expansion_mutation", state, "isolated",
				map[string]any{"intent": expansionWire(m), "attempt": m.Owner.Attempt, "generation": m.Owner.Generation, "target": m.Target.UID}, time.Now().Unix()); err != nil {
				t.Fatal(err)
			}
		}
		if recorded(later) {
			t.Fatal("unexplained epoch")
		}
		previous := intent
		previous.Owner.Attempt++
		add("applied", previous)
		add("pending", intent)
		if recorded(later) || recorded(open) {
			t.Fatal("pending or wrong attempt")
		}
		add("applied", intent)
		if !recorded(later) || !recorded(open) || recorded(open.transition(intent.Owner.ID, true)) {
			t.Fatal("evidence failed to bind exact subsequent cycle")
		}
		if _, err = tx.ExecContext(ctx, `UPDATE engine.cluster_state SET config_json=jsonb_set(config_json::jsonb,'{expansion_drain}',to_jsonb($1::text),false)::text WHERE id=1`, expansionWire(open)); err != nil {
			t.Fatal(err)
		}
		if _, err := readClusterSSHExpansionSource(ctx, tx, s.origin, s.p.operation.ID); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("durable_drained_wal", func(t *testing.T) {
		var end sql.NullString
		if err := observer.QueryRowContext(ctx, "SELECT pg_current_wal_flush_lsn()::text").Scan(&end); err != nil {
			t.Fatal(err)
		}
		lower, ok := recoveryDatabaseWAL(end)
		if !ok {
			t.Fatal("invalid independent position")
		}
		s.g.drained, allowWAL = true, true
		early, err := observer.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer rollbackQuietly(early)
		var visible int
		if err := early.QueryRowContext(ctx, "SELECT count(*) FROM engine.cluster_operation_events WHERE operation_id=$1", f.op.ID).Scan(&visible); err != nil || visible < 1 {
			t.Fatal("snapshot", err)
		}
		// Every tick recreates the controller with no retained WAL evidence.
		// Policy is forbidden until checkpoint readback and SQL settlement.
		for i, action := range []string{checkpointWAL, "protect replicas"} {
			if _, err := adapter().advanceProtectedPair(ctx); !errors.Is(err, errExpansionCommit) || sent != i+2 {
				t.Fatal(action, "lost reply", sent, err)
			}
			if _, err := adapter().advanceProtectedPair(ctx); err != nil || sent != i+2 {
				t.Fatal(action, "readback", sent, err)
			}
			if action == checkpointWAL {
				original := s.g.primary.storage
				s.g.primary.storage = newClusterUUID()
				s.g.replicas[0].storage = s.g.primary.storage
				if _, err := adapter().advanceProtectedPair(ctx); !errors.Is(err, errExpansionHeld) || sent != 2 {
					t.Fatal("policy despite primary replacement", err)
				}
				s.g.primary.storage, s.g.replicas[0].storage = original, original
				ann := clusterSSHStorageMap(clusterSSHStorageMap(s.cr, "metadata"), "annotations")
				receipt := expansionAnnotation(s.cr, expansionReceiptKey)
				var m expansionMutation
				if json.Unmarshal([]byte(receipt), &m) != nil {
					t.Fatal("invalid checkpoint")
				}
				m.WAL.Flush--
				ann[expansionReceiptKey] = expansionWire(m)
				if _, err := adapter().advanceProtectedPair(ctx); !errors.Is(err, errExpansionHeld) || sent != 2 {
					t.Fatal("policy despite SQL disagreement", err)
				}
				ann[expansionReceiptKey] = receipt
			}
		}
		if s.effects[checkpointWAL] != 1 || s.effects["protect replicas"] != 1 {
			t.Fatal(s.effects)
		}
		w := expansionWriter{origin: s.origin, proof: expansionProof{operation: s.g.owner, system: s.origin.System, uid: s.origin.Database}}
		o := expansionObservation{cluster: s.cr, database: s.db, gate: s.g}
		w.readPolicyWAL(o)
		m, ok := w.walReceipt(o.cluster, checkpointWAL)
		if !ok || m.WAL.Flush < lower || m.WAL.Flush != w.proof.flush || w.proof.marker == "" || w.proof.marker == s.p.marker {
			t.Fatal("WAL recovery used stale selection or divergent stamp")
		}
		tx, err := observer.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer rollbackQuietly(tx)
		r := &o.gate.replicas[0]
		r.system, r.timeline, r.replay, r.acknowledged, r.history = s.origin.System, m.WAL.Timeline, m.WAL.Flush, w.proof.marker, m.WAL.History
		if !w.verifyWAL(ctx, tx, o, true) {
			t.Fatal("applied WAL readback")
		}
		// A later open uses the projection's effect slot. Preserve the
		// original applied SQL checkpoint as well as the CNPG policy receipt.
		if _, err := tx.ExecContext(ctx, "SAVEPOINT checkpoint_loss"); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_operation_events SET state='invalidated'
 WHERE operation_id=$1 AND event_type='expansion_mutation' AND state='applied' AND details_json::jsonb->>'intent'=$2`, m.Owner.ID, expansionWire(m)); err != nil {
			t.Fatal(err)
		}
		if w.verifyWAL(ctx, tx, o, true) {
			t.Fatal("policy alone replaced the original checkpoint")
		}
		if _, err := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT checkpoint_loss"); err != nil || !w.verifyWAL(ctx, tx, o, true) {
			t.Fatal("missing restored checkpoint", err)
		}
		// Simulate the absence of the independent SQL outcome on a restored
		// database via a snapshot from before the policy acknowledgement.
		if w.verifyWAL(ctx, early, o, true) {
			t.Fatal("accepted missing SQL settlement")
		}
		w.proof.flush--
		if w.verifyWAL(ctx, tx, o, true) {
			t.Fatal("accepted weakened horizon")
		}
		t.Logf("independent flush=%X, after drain witness=%X; exact checkpoint and policy both recovered under lost replies", lower, m.WAL.Flush)
	})
}

// Keep the actual SQL receipt and run both member boot actions. Only the
// external observations are synthetic. Exercise acknowledgement loss at
// both the first Job creation and the final projection CAS.
func exerciseProtectedBoot(t *testing.T, f sshPreparationAuthorityFixture, boot clusterMemberBootPlan, admitted clusterSSHPreparedAuthority) {
	t.Helper()
	r := f.c.runner.(*kubernetesClusterStepRunner)
	k := *r.kube
	m := r.membership
	owner, origin := m.owner, m.origin
	e := topologyFixture(3, time.Now())
	e.LeaseUntil = e.ValidUntil
	e.Seed.ClusterID, e.Seed.OperationID = origin.Installation, origin.Operation
	e.Handoff.DatabaseUID, e.Handoff.ProjectionUID = origin.Database, origin.Projection
	e.ProjectionUID = origin.Projection
	e.KubeSystemUID, e.Handoff.KubeSystemUID = boot.KubeSystemUID, boot.KubeSystemUID
	e.State.ActiveOperation, e.State.ClusterID, e.State.Status = owner.ID, origin.Installation, "Pending Quorum"
	e.State.BaselineRelease, e.ServingRelease = "2026.12.1-rc.13", "2026.12.1-rc.13"
	e.State.Config = map[string]any{"expansion_drain": expansionWire(origin.transition(owner.ID, false))}
	e.Operation, e.CurrentOwner, e.ExpectedOwner = f.op, owner, owner
	e.Database.ClusterUID, e.Database.SystemID, e.DatabaseSystemID = origin.Database, origin.System, origin.System
	e.RecoveryVerified = true
	for i, x := range boot.Members {
		e.Enrolled[i].NodeID, e.Enrolled[i].Name, e.Enrolled[i].UID = x.NodeID, x.NodeName, x.NodeUID
		e.Nodes[i].NodeID, e.Nodes[i].Name, e.Nodes[i].NodeUID = x.NodeID, x.NodeName, x.NodeUID
		e.Database.ReadyNodes[i] = x.NodeID
		e.Voters[i].Name = x.NodeName + "-abcdef01"
		if x.TargetID == "" {
			e.Seed.OriginalNodeID, e.Seed.MachineID, e.Database.PrimaryNodeID = x.NodeID, e.Enrolled[i].MachineID, x.NodeID
		}
	}
	e.Handoff.Seed = e.Seed
	s := newExpansionTrial()
	s.origin = origin
	old := e.State
	old.ActiveSize, old.DesiredSize = 1, 1
	old.EdgeVIP, old.ControlPlaneVIP = "", ""
	spec, _, err := projectClusterResource(old, true)
	if err != nil {
		t.Fatal(err)
	}
	s.cr["spec"] = spec
	before, ok := expansionTarget(s.cr, origin, false)
	open := expansionMutation{Target: before, Owner: owner, From: origin, Action: "open quorum", Before: "test"}
	if !ok || !s.deliver(t, s.cr, open.patch(false)) {
		t.Fatal("missing open receipt")
	}
	jobs := map[string]map[string]any{}
	patched, hideJob := false, false
	transport := bootstrapRoundTripper(func(req *http.Request) (*http.Response, error) {
		reply := func(code int, obj any) (*http.Response, error) {
			return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(expansionWire(obj)))}, nil
		}
		path := req.URL.Path
		if path == expansionProjection {
			if req.Method == "GET" {
				return reply(200, s.cr)
			}
			var patch map[string]any
			if req.Method != "PATCH" || patched || len(jobs) != 2 || json.NewDecoder(req.Body).Decode(&patch) != nil || !s.deliver(t, s.cr, patch) {
				t.Fatal("invalid protected projection write")
			}
			patched = true
			return nil, io.ErrUnexpectedEOF
		}
		if path == "/api/v1/namespaces/kube-system" {
			return reply(200, map[string]any{"metadata": map[string]any{"uid": boot.KubeSystemUID}})
		}
		for _, x := range boot.Members {
			if x.TargetID != "" && path == "/api/v1/nodes/"+x.NodeName {
				return reply(200, map[string]any{"metadata": map[string]any{"name": x.NodeName, "uid": x.NodeUID, "annotations": map[string]any{"etcd.k3s.cattle.io/node-name": x.MemberName}, "labels": map[string]any{"node-role.kubernetes.io/etcd": "true"}}})
			}
		}
		if path == "/api/v1/namespaces/borealis/pods" && req.Method == "GET" {
			for _, job := range jobs {
				if req.URL.Query().Get("labelSelector") == "batch.kubernetes.io/controller-uid="+cleanText(nestedMap(job, "metadata")["uid"]) && !hideJob {
					return reply(200, map[string]any{"apiVersion": "v1", "kind": "PodList", "metadata": map[string]any{}, "items": []any{sshJoinSourcePod(t, job, newClusterUUID(), "")}})
				}
			}
			t.Fatal("unexpected Pod lookup")
		}
		const base = "/apis/batch/v1/namespaces/borealis/jobs"
		if req.Method == "GET" && strings.HasPrefix(path, base+"/") {
			if job := jobs[strings.TrimPrefix(path, base+"/")]; job != nil && !hideJob {
				return reply(200, job)
			}
			return reply(404, map[string]any{"kind": "Status", "code": 404})
		}
		var job map[string]any
		if req.Method != "POST" || path != base || json.NewDecoder(req.Body).Decode(&job) != nil {
			t.Fatal("unexpected boot request", req.Method, path)
		}
		meta := clusterSSHStorageMap(job, "metadata")
		name := cleanText(meta["name"])
		if name == "" || jobs[name] != nil {
			t.Fatal("duplicate boot")
		}
		meta["uid"] = newClusterUUID()
		job["status"] = map[string]any{"succeeded": 1, "conditions": []any{map[string]any{"type": "Complete", "status": "True"}}}
		jobs[name] = job
		if len(jobs) == 1 {
			return nil, io.ErrUnexpectedEOF
		}
		return reply(201, job)
	})
	k.httpClient = &http.Client{Transport: protectedControlHTTP{origin: origin, downstream: transport}}
	original := *r
	r.kube = &k
	m.check = original.verifyAdmissionDatabase
	b := protectedPair{kube: &k, w: *r.protected, resume: func(context.Context) (topologyEvidence, error) { return e, nil }}
	b.w.proof.operation = owner
	m.project = b.projectAdmitted
	run := func() error { return f.c.activateAdmittedMemberBoot(f.ctx, f.op) }
	if run() == nil || len(jobs) != 1 {
		t.Fatal("missing uncertain boot")
	}
	hideJob = true
	if err = run(); !errors.Is(err, errExpansionHeld) || len(jobs) != 1 {
		t.Fatal("replayed unknown boot Job", err)
	}
	hideJob = false
	m.owner.Generation--
	if err = run(); !errors.Is(err, errExpansionHeld) || len(jobs) != 1 {
		t.Fatal("stale generation resumed boot", err)
	}
	m.owner = owner
	// The Job and its action Pod are observed, but the independent check
	// ahead of the membership commit is interrupted. Lose the entire Job
	// inventory, then continue under a fresh generation from the receipt.
	check := m.check
	m.check = func(context.Context) error { return errExpansionHeld }
	if err = run(); !errors.Is(err, errExpansionHeld) || len(jobs) != 1 {
		t.Fatal("lost boot completion", err)
	}
	m.check = check
	hideJob = true
	if err = run(); err != nil || len(jobs) != 1 {
		t.Fatal("missing terminal boot evidence", err)
	}
	hideJob = false
	if err = run(); err != nil || len(jobs) != 2 {
		t.Fatal("second boot", err)
	}
	e.WorkloadsReady = false
	if err = run(); !errors.Is(err, errExpansionHeld) || patched {
		t.Fatal("unready projection", err)
	}
	e.WorkloadsReady = true
	if err = run(); !errors.Is(err, errExpansionCommit) || !patched {
		t.Fatal("lost projection acknowledgement", err, projectTopology(e, time.Now()).Reason)
	}
	if err = run(); err != nil || len(jobs) != 2 {
		t.Fatal("projection reconciliation", err)
	}
	var complete bool
	if err := f.c.store.db.QueryRowContext(f.ctx, `SELECT s.status='Healthy' AND s.active_operation_id IS NULL AND o.state='succeeded' AND o.current_step='complete'
 AND s.config_json::jsonb->>'current_admission_operation_id'=o.id
 AND (SELECT count(*) FROM engine.cluster_operation_events WHERE operation_id=o.id AND event_type='member_boot_enabled')=2
 FROM engine.cluster_state s, engine.cluster_operations o WHERE s.id=1 AND o.id=$1`, f.op.ID).Scan(&complete); err != nil || !complete {
		t.Fatal("premature or missing settlement", err)
	}
	e.State.ActiveOperation = ""
	e.State.Config["current_admission_operation_id"] = owner.ID
	evidence := protectedExpansionEvidence{gate: func(context.Context, *sql.Tx) (expansionGate, error) { return expansionGate{}, errExpansionHeld }, witness: func(context.Context, *sql.Tx, expansionObservation) (expansionRead, error) {
		return expansionRead{}, errExpansionHeld
	},
		proof: func(context.Context, string, int64) (expansionProof, error) {
			p := s.p
			p.operation, p.system = owner, origin.System
			return p, nil
		}}
	w, err := evidence.writer(&k, origin)
	if err != nil {
		t.Fatal(err)
	}
	// Use actual admitted identities from the original preparation. Neither
	// later SQL success nor a claim under a fresh holder can substitute them.
	for i, x := range boot.Members {
		member := &e.Enrolled[i]
		if x.TargetID == "" {
			source := admitted.proof.Source.Members[0]
			member.Address, member.MachineID = source.Address, source.MachineID
			e.SourceVoter = e.Voters[i]
			e.SourceVoter.Address = source.Address
		} else {
			for _, target := range admitted.receipt.Targets {
				if target.TargetID == x.TargetID {
					native := target.Prejoin.Receipt
					member.Address, member.MachineID, member.VoterID = native.Node.Address, native.Node.MachineID, native.MemberID
					e.Voters[i].Name = native.MemberName
				}
			}
		}
		e.Voters[i].Address, e.Voters[i].ID = member.Address, member.VoterID
	}
	recovered, err := w.recoveredPair(f.ctx, f.c.store.db, e)
	if err != nil || recovered.proof.operation != owner || recovered.runtime != w.runtime {
		t.Fatal("settled receipt selection", err)
	}
	for _, alter := range []func(*topologyEvidence){
		func(x *topologyEvidence) { x.Enrolled[0].UID = newClusterUUID() },
		func(x *topologyEvidence) { x.Enrolled[0].VoterID++; x.Voters[0].ID++ },
		func(x *topologyEvidence) { x.Voters[0].Name = x.Enrolled[0].Name + "-ff00aa11" },
		func(x *topologyEvidence) { x.Enrolled[1].MachineID += "0" },
		func(x *topologyEvidence) { x.Enrolled[2].VoterID++; x.Voters[2].ID++ },
		func(x *topologyEvidence) { x.KubeSystemUID = newClusterUUID() },
	} {
		other := e
		other.Enrolled = slices.Clone(e.Enrolled)
		other.Voters = slices.Clone(e.Voters)
		alter(&other)
		if _, err = w.recoveredPair(f.ctx, f.c.store.db, other); err == nil {
			t.Fatal("unadmitted replacement retained membership proof")
		}
	}
	e.State.Config["current_admission_operation_id"] = newClusterUUID()
	if _, err = w.recoveredPair(f.ctx, f.c.store.db, e); err == nil {
		t.Fatal("foreign completion selected")
	}
}
