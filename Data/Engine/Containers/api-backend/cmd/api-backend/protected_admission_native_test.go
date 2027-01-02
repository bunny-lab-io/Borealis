package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// In the original authenticated singleton SQL fixture, use a real native
// command, commit, disconnect, and replace the controller. Only external
// Kubernetes/host observations are synthetic. A history lookup never invokes
// the irreversible action, including the interval before a lost POST reply.
func exerciseNativeUpdateReceipt(t *testing.T, ctx context.Context, db *sql.DB, seed installationSeed, m topologyMember, f expansionFence, holder string) {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	sched := goSchedulerManager{store: &postgresOperatorStore{db: db}}
	must(sched.ensureTables(ctx))
	s := newExpansionTrial()
	s.origin = f
	s.now = time.Now()
	s.g.until = s.now.Add(time.Minute)
	s.p.system = f.System
	var addr string
	must(db.QueryRowContext(ctx, `SELECT host(inet_server_addr()),timeline_id FROM pg_control_checkpoint()`).Scan(&addr, &s.p.timeline))
	x := runtimeFixtureFor(s, 1, 1)
	b := testPrivateSource()
	id := newClusterUUID()
	image := "private.invalid/action@sha256:" + strings.Repeat("d", 64)
	op := clusterControllerOperation{Kind: "engine_update", ID: id, Attempt: 1, State: "running", CurrentStep: "expand_schema", TargetRelease: "dev-" + strings.Repeat("c", 64), TargetSHA: strings.Repeat("c", 40),
		Payload: map[string]any{"scope": "all", "update_node_ids": []any{m.NodeID}, "action_image": image, "source_sha": b.SHA, "source_release": b.Release, "development_version_floor": b.Floor, "source_k3s_version": b.K3s}}
	tx, err := db.BeginTx(ctx, nil)
	must(err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `UPDATE engine.cluster_state SET baseline_release=$1,baseline_sha=$2 WHERE cluster_id=$3`, b.Release, b.SHA, seed.ClusterID)
	must(err)
	must(b.pin(ctx, tx, seed.ClusterID))
	_, err = tx.ExecContext(ctx, `INSERT INTO engine.cluster_operations(id,kind,state,current_step,target_release,target_sha,requested_by,payload_json,created_at,updated_at) VALUES($1,'engine_update','running','pre_change_snapshot',$2,$3,'isolated',$4,1,1)`, op.ID, op.TargetRelease, op.TargetSHA, marshalClusterJSON(op.Payload))
	must(err)
	must(insertClusterEvent(ctx, tx, id, "", f.Installation, "operation_queued", "queued", "isolated", op.Payload, 1))
	_, err = tx.ExecContext(ctx, `UPDATE engine.cluster_state SET active_operation_id=$1 WHERE cluster_id=$2`, id, seed.ClusterID)
	must(err)
	must(tx.Commit())
	defer func() {
		for _, q := range []string{`DELETE FROM engine.cluster_operation_events WHERE operation_id=$1`, `UPDATE engine.cluster_state SET active_operation_id=NULL WHERE active_operation_id=$1`, `DELETE FROM engine.cluster_operations WHERE id=$1`} {
			if _, err := db.ExecContext(ctx, q, id); err != nil {
				t.Error(err)
			}
		}
	}()
	e := x.e
	m.UID = newClusterUUID()
	e.Enrolled[0] = m
	e.Nodes[0].NodeID, e.Nodes[0].NodeUID = m.NodeID, m.UID
	e.Seed, e.Handoff.Seed = seed, seed
	e.Database.PrimaryNodeID, e.Database.ReadyNodes[0], e.Database.Timeline = m.NodeID, m.NodeID, s.p.timeline
	e.State.BaselineRelease, e.State.BaselineSHA, e.State.ActiveOperation = b.Release, b.SHA, id
	e.ServingRelease, e.ServingSHA, e.RecoveryVerified, e.Operation = b.Release, b.SHA, true, op
	e.CurrentOwner = operationOwner{ID: id, Attempt: 1, Holder: holder, Generation: 9}
	e.ExpectedOwner = e.CurrentOwner
	x.o.gate.owner = e.CurrentOwner
	x.o.gate.addresses[0] = addr
	meta := clusterSSHStorageMap(x.o.cluster, "metadata")
	meta["uid"] = f.Projection
	clusterSSHStorageMap(meta, "annotations")[expansionClosureKey] = expansionWire(f)
	clusterSSHStorageMap(x.o.database, "metadata")["uid"] = f.Database
	x.o.cluster["spec"] = map[string]any{"activeSize": 1, "desiredSize": 1, "accessMode": "Direct", "baselineRelease": b.Release, "baselineSHA": b.SHA, "releaseChannel": "development"}
	var job map[string]any
	hidden, posts, queries := false, 0, 0
	k := &kubernetesAPIClient{baseURL: "https://kube.test", httpClient: &http.Client{Transport: bootstrapRoundTripper(func(req *http.Request) (*http.Response, error) {
		reply := func(code int, x any) (*http.Response, error) {
			return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(expansionWire(x)))}, nil
		}
		queries++
		if req.Method == "POST" {
			posts++
			if posts != 1 || json.NewDecoder(req.Body).Decode(&job) != nil {
				t.Fatal("native replay")
			}
			clusterSSHStorageMap(job, "metadata")["uid"] = newClusterUUID()
			job["status"] = map[string]any{"succeeded": 1, "conditions": []any{map[string]any{"type": "Complete", "status": "True"}}}
			return nil, io.ErrUnexpectedEOF
		}
		if req.Method != "GET" {
			t.Fatal(req.Method)
		}
		if hidden || job == nil {
			return reply(404, map[string]any{"kind": "Status", "code": 404})
		}
		if strings.HasSuffix(req.URL.Path, "/pods") {
			return reply(200, map[string]any{"apiVersion": "v1", "kind": "PodList", "metadata": map[string]any{}, "items": []any{sshJoinSourcePod(t, job, newClusterUUID(), "")}})
		}
		return reply(200, job)
	})}}
	invoke := func() error {
		w := expansionWriter{origin: f, observe: func(context.Context, *sql.Tx) (expansionObservation, error) { return x.o, nil }}
		u := privateUpdate{source: b, writer: w, attempt: 1, id: id, step: op.CurrentStep, state: op.State, sha: op.TargetSHA, release: op.TargetRelease, holder: e.CurrentOwner.Holder, node: m.NodeID, kube: k, startup: &initialControllerStartup{pendingDB: db, resume: func(context.Context) (topologyEvidence, error) { return e, nil }}}
		if err := u.checkpoint(ctx, op, false); err != nil {
			return err
		}
		runner := kubernetesClusterStepRunner{db: db, namespace: "borealis", controllerHolder: u.holder, kube: k, protected: &w}
		phase := op
		phase.Payload = copyMap(op.Payload)
		verb := "PromoteCandidate"
		if op.CurrentStep == "expand_schema" {
			verb = "RunSchemaPhase"
			phase.Payload["schema_phase"] = "expand"
		}
		return runner.nodeActionJobOnce(context.WithValue(ctx, privateUpdateKey{}, &u), phase, clusterControllerStep{Name: op.CurrentStep, NodeID: m.NodeID}, clusterControllerNode{ID: m.NodeID, Name: m.Name}, verb)
	}
	e.Database.initial = exercisePrivateBackup(t, ctx, db, op, b, f, e, x.o)
	bindTenure := func(record bool) {
		tx, err := db.BeginTx(ctx, nil)
		must(err)
		defer tx.Rollback()
		if record {
			must(insertClusterEvent(ctx, tx, op.ID, "", f.Installation, "controller_tenure", "succeeded", "fixture", map[string]any{"holder": e.CurrentOwner.Holder, "database": f.Database, "projection": f.Projection}, time.Now().Unix()))
		}
		owner, _, err := readTenure(ctx, tx, f)
		must(err)
		must(tx.Commit())
		e.CurrentOwner, e.ExpectedOwner, x.o.gate.owner = owner, owner, owner
	}
	bindTenure(false)
	// Exercise the real SQL receipt parser and the release boundary before
	// using the committed drain in the interrupted schema action below.
	t.Run("drained source", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		exec := func(query string, args ...any) {
			t.Helper()
			if _, err := tx.ExecContext(ctx, query, args...); err != nil {
				t.Fatal(err)
			}
		}
		op := op
		op.Payload = copyMap(op.Payload)
		e := e
		e.KeysVerified, e.Unlocked, e.WorkloadsReady, e.EdgeReady = false, false, false, false
		d := e.Database.initial
		receipt := nestedMap(op.Payload, snapshotReceiptKey)
		op.Payload[snapshotReceiptKey] = receipt
		u := privateUpdate{writer: expansionWriter{origin: f}, source: b, attempt: op.Attempt, id: id, holder: holder, node: m.NodeID, nodeUID: m.UID, state: "running", owner: e.CurrentOwner, sha: op.TargetSHA, release: op.TargetRelease}
		node := "node:" + m.NodeID + ":"
		check := func(step string, issuing, expected bool) {
			t.Helper()
			op.CurrentStep, u.step = step, step
			e.Operation = op
			ok := u.eligible(e, s.now, false) && u.verifyDrain(ctx, tx, op, e, issuing) == nil
			if ok != expected || u.eligible(e, s.now, true) {
				t.Fatalf("%s issuing=%t accepted=%t", step, issuing, ok)
			}
		}
		phase := node + "enter_drain"
		exec("UPDATE engine.cluster_nodes SET release_tag=$2,release_sha=$3,application_state='active',drain_reason=NULL WHERE id=$1", m.NodeID, b.Release, b.SHA)
		check(phase, false, false)
		e.KeysVerified, e.Unlocked = true, true
		check(node+"fetch_release", false, false)
		e.KeysVerified, e.Unlocked = false, false
		digest, err := updateApprovalDigest(op)
		if err != nil {
			t.Fatal(err)
		}
		o := nativeJobObservation{Charge: nativeJobCharge{Cluster: f.Installation, Phase: phase, Step: phase, Node: m.NodeID, NodeUID: m.UID, Owner: e.CurrentOwner, Job: clusterActionJobName(id, "attempt:1:"+phase), Action: "EnterApplicationDrain", Request: strings.Repeat("a", 64), Submission: newClusterUUID(), Approval: digest}}
		if err := o.event(ctx, tx, "private_job_submission", o.Charge.Owner, 1); err != nil {
			t.Fatal(err)
		}
		check(phase, true, false)
		check(phase, false, true)
		check(node+"fetch_release", false, false)
		o.JobUID, o.PodUID, o.Result = newClusterUUID(), newClusterUUID(), "complete"
		if err := o.event(ctx, tx, "native_job_outcome", u.owner, 2); err != nil {
			t.Fatal(err)
		}
		check(phase, false, true)
		check(node+"fetch_release", false, false)
		exec("UPDATE engine.cluster_nodes SET application_state='drained',drain_reason='engine_update' WHERE id=$1", m.NodeID)
		for _, step := range []string{"wait_endpoint_withdrawal", "fetch_release", "stage_revision_images", "redeploy_revision", "inspect_candidate_health", "minimum_candidate_soak", "promote_candidate"} {
			check(node+step, true, true)
		}
		check("expand_schema", true, true)
		check(node+"inspect_health", false, false)
		check("verify_cluster", false, false)
		e.ServingSHA, e.ServingRelease = u.sha, u.release
		check("expand_schema", true, false)
		e.ServingSHA, e.ServingRelease = b.SHA, b.Release
		receipt["claim_uid"] = newClusterUUID()
		check("expand_schema", true, false)
		receipt["claim_uid"] = d.ClaimUID
		exec("UPDATE engine.cluster_nodes SET drain_reason='different' WHERE id=$1", m.NodeID)
		check("expand_schema", true, false)
		exec("UPDATE engine.cluster_nodes SET drain_reason='engine_update' WHERE id=$1", m.NodeID)
		u.nodeUID = newClusterUUID()
		check(node+"redeploy_revision", true, false)
		exec("UPDATE engine.cluster_operations SET payload_json=$2 WHERE id=$1", id, marshalClusterJSON(op.Payload))
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	})

	// An interrupted pre-dispatch check leaves no issuance or network call.
	e.Fenced = false
	if invoke() == nil || queries != 0 {
		t.Fatal("unfenced dispatch")
	}
	e.Fenced = true
	if err := invoke(); err == nil || posts != 1 {
		t.Fatal("expected lost POST", err, posts)
	}
	hidden = true
	if err := invoke(); !errors.Is(err, errExpansionHeld) || posts != 1 {
		t.Fatal("replayed uncertain update", err)
	}
	// An incremented attempt cannot adopt an earlier charge or replay a
	// completed effect, even though the deterministic Job name would be new.
	checkAttempt := func() {
		tx, err := db.BeginTx(ctx, nil)
		must(err)
		defer tx.Rollback()
		jobs, err := readNativeJobs(ctx, tx, f.Installation, id, "")
		must(err)
		if len(jobs) != 2 {
			t.Fatal("issuance missing")
		}
		_, err = tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET attempt=2 WHERE id=$1`, id)
		must(err)
		for _, prior := range jobs {
			next := prior.Charge
			next.Owner = e.CurrentOwner
			next.Owner.Attempt = 2
			next.Job = clusterActionJobName(id, "attempt:2:"+next.Step)
			next.Submission = newClusterUUID()
			if !errors.Is(next.issue(ctx, tx, "private_job_submission", time.Now().Unix()), errExpansionHeld) {
				t.Fatal("attempt change replayed effect")
			}
		}
		must(tx.Rollback())
	}
	checkAttempt()

	hidden = false
	successor := newClusterUUID()
	setHolder := func(previous, next string) {
		res, err := db.ExecContext(ctx, `UPDATE engine.cluster_application_leases SET holder=$2 WHERE name=$1 AND holder=$3`, clusterControllerLeaseName, next, previous)
		must(err)
		if n, _ := res.RowsAffected(); n != 1 {
			t.Fatal("lease transfer")
		}
		e.CurrentOwner.Holder = next
		e.ExpectedOwner = e.CurrentOwner
		x.o.gate.owner = e.CurrentOwner
	}
	setHolder(holder, successor)
	defer setHolder(successor, holder)
	if err := invoke(); !errors.Is(err, errExpansionHeld) || posts != 1 {
		t.Fatal("same-generation continuation", err)
	}
	bindTenure(true)
	must(invoke())
	// No terminal step advancement yet. Drop all Job and Pod history.
	hidden = true
	before := queries
	must(invoke())
	if posts != 1 || queries != before {
		t.Fatal("receipt not reused")
	}
	var n int
	must(db.QueryRowContext(ctx, `SELECT count(*) FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='native_job_outcome'
 AND details_json::jsonb->>'holder'=$2 AND details_json::jsonb#>>'{native,Charge,Owner,Holder}'=$3`, id, successor, holder).Scan(&n))
	if n != 1 {
		t.Fatal("missing unique, attributed native terminal observation")
	}
	checkAttempt()
	// The very next operation tested here replaces the controller.
	// Restart the target with empty process state and only durable evidence.
	op.CurrentStep = "node:" + m.NodeID + ":promote_candidate"
	e.Operation = op
	_, err = db.ExecContext(ctx, `UPDATE engine.cluster_operations SET current_step=$2 WHERE id=$1`, id, op.CurrentStep)
	must(err)
	posts, job, hidden = 0, nil, false
	e.ServingSHA, e.ServingRelease = op.TargetSHA, op.TargetRelease
	e.KeysVerified, e.Unlocked = false, false
	if invoke() == nil || posts != 0 {
		t.Fatal("target issued an uncharged promotion")
	}
	e.ServingSHA, e.ServingRelease = b.SHA, b.Release
	if invoke() == nil || posts != 1 {
		t.Fatal("expected lost promotion acknowledgement", posts)
	}
	oldOwner := e.CurrentOwner
	e.ServingSHA, e.ServingRelease = op.TargetSHA, op.TargetRelease
	if invoke() == nil {
		t.Fatal("accepted old generation")
	}
	bindTenure(true)
	stale := privateUpdate{owner: oldOwner, writer: expansionWriter{origin: f}, step: op.CurrentStep}
	staleTx, err := db.BeginTx(ctx, nil)
	must(err)
	charges, err := readNativeJobs(ctx, staleTx, f.Installation, op.ID, "")
	must(err)
	must(staleTx.Rollback())
	old := charges[cleanText(nestedMap(job, "metadata")["name"])]
	old.JobUID = cleanText(nestedMap(job, "metadata")["uid"])
	if !old.Charge.valid() || !vipScopeUUID(old.JobUID) || old.persist(context.WithValue(ctx, privateUpdateKey{}, &stale), db, oldOwner) == nil {
		t.Fatal("stale native receipt")
	}
	hidden = true
	if invoke() == nil || posts != 1 {
		t.Fatal("missing promotion replayed")
	}
	hidden = false
	must(invoke())
	hidden, before = true, queries
	must(invoke())
	if queries != before || posts != 1 {
		t.Fatal("settled promotion repeated")
	}
	// Reconstruct the settled operation after the original controller and Job
	// have gone. Distort this isolated transaction only, never the live journal.
	tx, err = db.BeginTx(ctx, nil)
	must(err)
	defer tx.Rollback()

	must(settledNativePredecessors(ctx, tx, f.Installation, id))
	if settledNativePredecessors(ctx, tx, f.Installation, "") == nil {
		t.Fatal("forgot unowned running operation")
	}
	_, err = tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET state='succeeded',current_step='complete',finished_at=2 WHERE id=$1`, id)
	must(err)
	must(settledNativePredecessors(ctx, tx, f.Installation, ""))
	for name, q := range map[string]string{
		"unconfirmed submission": `DELETE FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='native_job_outcome'`,
		"orphan outcome":         `DELETE FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='private_job_submission'`,
		"missing operation":      `DELETE FROM engine.cluster_operations WHERE id=$1`,
		"malformed":              `UPDATE engine.cluster_operation_events SET details_json='{' WHERE operation_id=$1 AND event_type='native_job_outcome'`,
		"missing body":           `UPDATE engine.cluster_operation_events SET details_json='{}' WHERE operation_id=$1 AND event_type='native_job_outcome'`,
		"other target":           `UPDATE engine.cluster_operation_events SET details_json=jsonb_set(details_json::jsonb,'{node_id}',to_jsonb(operation_id))::text WHERE operation_id=$1 AND event_type='native_job_outcome'`,
		"other request":          `UPDATE engine.cluster_operation_events SET details_json=jsonb_set(details_json::jsonb,'{native,Charge,Request}',to_jsonb(repeat('f',64)))::text WHERE operation_id=$1 AND event_type='native_job_outcome'`,
		"failed":                 `UPDATE engine.cluster_operation_events SET details_json=jsonb_set(details_json::jsonb,'{native,Result}','"failed"')::text WHERE operation_id=$1 AND event_type='native_job_outcome'`,
		"expired generation":     `UPDATE engine.cluster_operation_events SET details_json=jsonb_set(details_json::jsonb,'{generation}','0')::text WHERE operation_id=$1 AND event_type='native_job_outcome'`,
	} {
		_, err = tx.ExecContext(ctx, "SAVEPOINT predecessor")
		must(err)
		_, err = tx.ExecContext(ctx, q, id)
		must(err)
		if !errors.Is(settledNativePredecessors(ctx, tx, f.Installation, ""), errExpansionHeld) {
			t.Fatal("accepted predecessor", name)
		}
		_, err = tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT predecessor")
		must(err)
	}
}

func TestProtectedNativeHealthWindow(t *testing.T) {
	base := "admit:" + newClusterUUID() + ":active_health"
	id := newClusterUUID()
	a := nativeJobCharge{Cluster: newClusterUUID(), StartBefore: 1, Node: newClusterUUID(), NodeUID: newClusterUUID(), Step: base, Job: clusterActionJobName(id, "attempt:1:"+base), Action: "InspectHealth", Approval: strings.Repeat("b", 64), Owner: operationOwner{ID: id, Attempt: 1, Holder: "owner", Generation: 1}}
	jobs := nativeJobHistory{a.Job: {Charge: a, Result: "health_window"}}
	if jobs.settled() {
		t.Fatal("health window had no followup")
	}
	b := a
	b.Step += ":observation:2"
	b.Job = clusterActionJobName(id, "attempt:1:"+b.Step)
	b.Owner.Holder = "successor"
	b.Owner.Generation++
	jobs[b.Job] = nativeJobObservation{Charge: b, Result: "complete"}
	if !jobs.settled() {
		t.Fatal("confirmed bounded health window")
	}
	b.NodeUID = newClusterUUID()
	jobs[b.Job] = nativeJobObservation{Charge: b, Result: "complete"}
	if jobs.settled() {
		t.Fatal("unrelated health window")
	}

}

func TestProtectedNativeJobOutcome(t *testing.T) {
	a := nativeJobCharge{Cluster: newClusterUUID(), Phase: "inspect_candidate_health", Action: "InspectCandidateHealth",
		Node: newClusterUUID(), NodeUID: newClusterUUID(), Approval: strings.Repeat("b", 64),
		Owner: operationOwner{ID: newClusterUUID(), Attempt: 1, Holder: "owner", Generation: 9}}
	manifest := clusterActionJobManifest("health", "borealis", "member", "private.invalid/manager@sha256:"+strings.Repeat("a", 64), []string{"client", "--verb", a.Action}, a.Owner.ID, a.Phase)
	clusterSSHStorageMap(manifest, "spec")["backoffLimit"] = 1
	nativeJobDefaults(manifest)
	if err := a.bind(manifest, nativeJobObservation{}); err != nil {
		t.Fatal(err)
	}
	job := sourceActionCopy(t, manifest)
	uid := newClusterUUID()
	clusterSSHStorageMap(job, "metadata")["uid"] = uid
	pods := []map[string]any{sshJoinSourcePod(t, job, newClusterUUID(), ""), sshJoinSourcePod(t, job, newClusterUUID(), "")}
	retry, good := pods[0], pods[1]
	status := clusterSSHStorageMap(retry, "status")
	status["phase"] = "Failed"
	c := anySlice(status["containerStatuses"])[0].(map[string]any)
	term := clusterSSHStorageMap(clusterSSHStorageMap(c, "state"), "terminated")
	term["reason"], term["exitCode"] = "Error", json.Number("128")
	job["status"] = map[string]any{"succeeded": 1, "failed": 1, "conditions": []any{map[string]any{"type": "Complete", "status": "True"}}}
	prove := func(used ...map[string]any) nativeJobObservation {
		o := nativeJobObservation{Charge: a, JobUID: uid}
		if o.podResults(job, manifest, used) != nil {
			return nativeJobObservation{}
		}
		return o
	}
	if got := prove(good, retry); got.Result != "complete" || got.RetryPodUID != nestedMap(retry, "metadata")["uid"] || got.PodUID != nestedMap(good, "metadata")["uid"] {
		t.Fatal("health retry not bound")
	}
	if prove(good).Result != "" || prove(good, good).Result != "" {
		t.Fatal("missing or duplicate Pod")
	}
	term["exitCode"] = json.Number("1")
	if prove(good, retry).Result != "" {
		t.Fatal("foreign retry")
	}
	job["status"] = map[string]any{"failed": 1, "conditions": []any{map[string]any{"type": "Failed", "status": "True"}}}
	if got := prove(retry); got.Result != "failed" || got.result() == nil {
		t.Fatal("failed action not distinguished")
	}
	if prove(good).Result != "" {
		t.Fatal("contradictory terminal evidence accepted")
	}
	clusterSSHStorageMap(clusterSSHStorageMap(job, "metadata"), "annotations")["borealis.io/native-submission"] = newClusterUUID()
	if prove(retry).Result != "" {
		t.Fatal("foreign submission")
	}
}

// Real operation, receipt, tenure and checkpoint SQL. Only the API server,
// current workload observations and CSI backing are supplied by fixtures.
func exercisePrivateBackup(t *testing.T, ctx context.Context, db *sql.DB, op clusterControllerOperation, b privatePredecessor, f expansionFence, e topologyEvidence, o expansionObservation) firstDatabase {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	op.CurrentStep = "pre_change_snapshot"
	e.Operation = op
	member := e.Enrolled[0]
	name := clusterActionJobName(op.ID, "attempt:1:snapshot")
	_, objects, _, engine := recoveryFixtureFor(t, op.ID)
	uid := func(path string) string { return cleanText(nestedMap(objects[path], "metadata")["uid"]) }
	// The recovery fixture uses its own random Cluster UID; correlate all of
	// its references with the singleton initialized by this SQL test.
	previous := uid(clusterSSHStoragePostgresPath)
	if !vipScopeUUID(previous) {
		t.Fatal("missing cluster fixture")
	}
	must(json.Unmarshal([]byte(strings.ReplaceAll(expansionWire(objects), previous, f.Database)), &objects))
	volume := strings.TrimSuffix(engine, "-e-0")
	d := firstDatabase{ClusterUID: f.Database, SystemID: f.System, NodeID: member.NodeID, VolumeUID: uid(clusterSSHStorageVolumePrefix + volume), PVUID: uid(clusterSSHStoragePVPrefix + volume), VolumeHandle: volume, ClaimUID: strings.TrimPrefix(volume, "pvc-")}
	e.Database.initial = d
	o.gate.primary.storage = d.VolumeUID
	tenure := func() {
		tx, err := db.BeginTx(ctx, nil)
		must(err)
		defer tx.Rollback()
		must(insertClusterEvent(ctx, tx, op.ID, "", f.Installation, "controller_tenure", "succeeded", "fixture", map[string]any{"holder": e.CurrentOwner.Holder, "database": f.Database, "projection": f.Projection}, time.Now().Unix()))
		owner, _, err := readTenure(ctx, tx, f)
		must(err)
		e.CurrentOwner, e.ExpectedOwner, o.gate.owner = owner, owner, owner
		must(tx.Commit())
	}
	_, err := db.ExecContext(ctx, "UPDATE engine.cluster_nodes SET release_tag=$2,release_sha=$3,application_state='active',drain_reason=NULL WHERE id=$1", member.NodeID, b.Release, b.SHA)
	must(err)
	tenure()
	posts := 0
	hidden, denied := true, true
	meta := clusterSSHStorageMap(objects[recoveryBackups+name], "metadata")
	original := meta["uid"]
	k := &kubernetesAPIClient{baseURL: "https://kube.test", httpClient: &http.Client{Transport: bootstrapRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.Method == "POST" {
			posts++
			if posts != 1 || req.URL.Path != strings.TrimSuffix(recoveryBackups, "/") {
				t.Fatal("duplicate or wrong POST")
			}
			var submitted map[string]any
			must(json.NewDecoder(req.Body).Decode(&submitted))
			meta["annotations"] = nestedMap(nestedMap(submitted, "metadata"), "annotations")
			return nil, io.ErrUnexpectedEOF
		}
		if req.Method != "GET" {
			t.Fatal(req.Method)
		}
		x := objects[req.URL.RequestURI()]
		code := 200
		if hidden || x == nil {
			code = 404
		} else if denied && strings.HasPrefix(req.URL.Path, recoveryContents) {
			code = 403
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(expansionWire(x)))}, nil
	})}}
	w := expansionWriter{origin: f, observe: func(context.Context, *sql.Tx) (expansionObservation, error) { return o, nil }}
	r := kubernetesClusterStepRunner{db: db, controllerHolder: e.CurrentOwner.Holder, namespace: "borealis", kube: k, protected: &w}
	c := clusterController{holder: r.controllerHolder, store: &postgresOperatorStore{db: db}, now: time.Now}
	var u privateUpdate
	run := func() error {
		u = privateUpdate{source: b, writer: w, attempt: op.Attempt, id: op.ID, step: op.CurrentStep, state: op.State, sha: op.TargetSHA, release: op.TargetRelease, holder: r.controllerHolder, node: member.NodeID, kube: k, startup: &initialControllerStartup{pendingDB: db, resume: func(context.Context) (topologyEvidence, error) { return e, nil }}}
		return r.Run(context.WithValue(ctx, privateUpdateKey{}, &u), op, clusterControllerStep{Name: op.CurrentStep}, nil)
	}
	settled := func() bool {
		tx, err := db.BeginTx(ctx, nil)
		must(err)
		defer tx.Rollback()
		return settledExpansionIntents(ctx, tx, f.Installation) == nil
	}
	if err := run(); err == nil || posts != 1 || settled() {
		t.Fatal("lost acknowledgement treated as settled", err, posts)
	}
	// Restart after the backup submission lost its acknowledgement. Only
	// the active source API may regain restricted admission, even while
	// the original Backup is missing. No write or second POST is allowed.
	observer := u
	observer.observing = true
	e.KeysVerified, e.Unlocked = false, false
	must(observer.checkpoint(ctx, op, false))
	if observer.verify(ctx, op, false, nil, &updateBackup{}) == nil || observer.verify(ctx, op, true, nil, nil) == nil {
		t.Fatal("passive update mutation")
	}
	_, p := testLaunchObservation(t)
	p.Origin, p.Generation, p.Holder, p.Revision, p.NodeID, p.Resume, p.Until = f, e.CurrentOwner.Generation, e.CurrentOwner.Holder, b.SHA, member.NodeID, true, observer.validUntil
	p.Maintenance = &maintenanceProof{Operation: op.ID, Predecessor: b.Release, SourceSHA: b.SHA, Target: op.TargetRelease, Attempt: op.Attempt, PreDrainTargetSHA: op.TargetSHA}
	target := protectedLaunchTarget{PodName: "borealis-api-test", PodUID: p.PodUID, Node: member.Name}
	if !p.matches("api-backend", target, time.Now()) {
		t.Fatal("missing restricted predecessor proof", member.Name)
	}
	check := func() error {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		must(err)
		defer tx.Rollback()
		return p.checkResume(ctx, tx)
	}
	// This fixture normally completes only the membership transaction.
	// Model the separately committed host receipt, never an SQL role bypass.
	var installed bool
	must(db.QueryRowContext(ctx, "SELECT current_user='borealis' AND current_database()='borealis'").Scan(&installed))
	_, err = db.ExecContext(ctx, `UPDATE engine.cluster_state SET config_json=jsonb_set(config_json::jsonb,'{initial_completion}',to_jsonb($1::text))::text WHERE id=1 AND NOT (config_json::jsonb ? 'initial_completion')`, initialDigest(f))
	must(err)
	checkRole := func() {
		t.Helper()
		if err := check(); (err == nil) != installed {
			t.Fatal("restricted predecessor SQL", installed, err)
		}
	}
	t.Logf("predecessor checks with installed database role = %v", installed)
	checkRole()
	p.Maintenance.PreDrainTargetSHA = strings.Repeat("d", 40)
	if check() == nil {
		t.Fatal("wrong target")
	}
	p.Maintenance.PreDrainTargetSHA = op.TargetSHA
	_, err = db.ExecContext(ctx, "UPDATE engine.cluster_nodes SET application_state='drained' WHERE id=$1", member.NodeID)
	must(err)
	if check() == nil || observer.checkpoint(ctx, op, false) == nil {
		t.Fatal("drained predecessor restarted")
	}
	_, err = db.ExecContext(ctx, "UPDATE engine.cluster_nodes SET application_state='active' WHERE id=$1", member.NodeID)
	must(err)
	checkRole()
	e.KeysVerified, e.Unlocked = true, true
	tenure()
	if check() == nil {
		t.Fatal("stale restart tenure")
	}
	if err := run(); err == nil || posts != 1 || settled() {
		t.Fatal("missing Backup was replayed", err, posts)
	}
	hidden = false
	if run() == nil || settled() {
		t.Fatal("unreadable backing accepted")
	}
	seen, err := readBackupEvents(ctx, db, f.Installation, op.ID, op.Attempt, updateBackupEvent)
	must(err)
	if seen.UID != original || seen.Generation >= e.CurrentOwner.Generation {
		t.Fatal("original ownership not retained")
	}
	denied = false
	meta["uid"] = newClusterUUID()
	if run() == nil || settled() {
		t.Fatal("replacement accepted")
	}
	meta["uid"] = original
	must(run())
	must(u.checkpoint(ctx, op, false))
	if settled() || posts != 1 || nestedMap(op.Payload, snapshotReceiptKey)["backup_uid"] != original {
		t.Fatal("uncommitted receipt or repeated POST")
	}
	advance := func() error {
		return c.advanceOperation(context.WithValue(ctx, privateUpdateKey{}, &u), op, "expand_schema")
	}
	deadline := u.validUntil
	u.validUntil = time.Now()
	if !errors.Is(advance(), errClusterControllerLeaseLost) {
		t.Fatal("expired observation")
	}
	u.validUntil = deadline
	tenure()
	if !errors.Is(advance(), errClusterControllerLeaseLost) {
		t.Fatal("same holder, new tenure")
	}
	delete(op.Payload, snapshotReceiptKey)
	must(run())
	must(u.checkpoint(ctx, op, false))
	must(advance())
	if !settled() || posts != 1 {
		t.Fatal("verified recovery not attached")
	}
	return d
}
