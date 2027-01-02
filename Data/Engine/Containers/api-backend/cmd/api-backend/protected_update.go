package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Internal verification result, never accepted from the request payload.
// Provenance is fixed at bootstrap. The current installed source and the
// approved rolling floor have separate lifetimes.
type privatePredecessor struct {
	Release, SHA, K3s, Ancestor, AncestorSHA, Floor string
}

func (b privatePredecessor) valid() bool {
	return clusterSnapshotReleaseRE.MatchString(b.Release) && clusterControllerSHARegex.MatchString(b.SHA) &&
		b.K3s == clusterbootstrap.K3sPins().Version && validClusterBaselineRelease(b.Ancestor, b.AncestorSHA) &&
		textInSet(clusterReleaseChannel(b.Ancestor), "qualification", "stable") && b.Floor != "" && b.Floor == clusterReleaseBase(b.Ancestor)
}

func privateUpdateSource(ctx context.Context, auth *authService, snapshot map[string]any) (privatePredecessor, error) {
	var b privatePredecessor
	b.Floor = developmentVersionFloor(snapshot)
	if auth == nil {
		return b, errClusterConflict
	}
	store, ok := auth.store.(*postgresOperatorStore)
	if !ok || store == nil || store.db == nil {
		return b, nil
	}
	d, protected := store.db.Driver().(protectedDriver)
	if !protected {
		return b, nil
	}
	g, ok := ctx.Value(protectedRequestGrantKey{}).(expansionGrant)
	if d.runtime == nil || !ok || g.fence.Closed {
		return b, errExpansionHeld
	}
	var err error
	b.Release, b.SHA, b.K3s, err = clusterReleaseState(snapshot)
	if err != nil {
		return b, err
	}
	if _, _, err = clusterLocalDevelopmentCatalog(clusterBaselineExpected(b.Release, b.SHA)); err != nil {
		return b, err
	}
	config := mapStringAny(snapshot["config"])
	b.Ancestor, b.AncestorSHA = cleanText(config["development_ancestor_release"]), cleanText(config["development_ancestor_sha"])
	if b.Floor == "" && b.Ancestor == "" && b.AncestorSHA == "" {
		// A fresh developer installation did not run the old conversion.
		// Resolve the existing immutable catalog ancestor before queueing.
		if err = withClusterGitHubCredential(ctx, auth, func(call context.Context) error {
			b.Ancestor, b.AncestorSHA, err = initialDevelopmentAncestor(call, b.SHA, b.K3s)
			return err
		}); err != nil {
			return b, err
		}
		b.Floor = clusterReleaseBase(b.Ancestor)
	}
	if !b.valid() {
		return b, errClusterConflict
	}
	return b, nil
}

func (b privatePredecessor) pin(ctx context.Context, tx *sql.Tx, cluster string) error {
	if !b.valid() {
		return errClusterConflict
	}
	var current string
	err := tx.QueryRowContext(ctx, `UPDATE engine.cluster_state SET config_json=(config_json::jsonb ||
 jsonb_build_object('development_ancestor_release',$4::text,'development_ancestor_sha',$5::text,
 'development_version_floor',$6::text))::text
 WHERE id=1 AND cluster_id=$1 AND enabled=1 AND active_size=1 AND desired_size=1 AND status='Healthy'
 AND active_operation_id IS NULL AND baseline_release=$2 AND baseline_sha=$3 AND config_json::jsonb->>'k3s_version'=$7
 AND (NOT (config_json::jsonb ?| ARRAY['development_ancestor_release','development_ancestor_sha','development_version_floor'])
 OR (config_json::jsonb->>'development_ancestor_release'=$4 AND config_json::jsonb->>'development_ancestor_sha'=$5
 AND config_json::jsonb->>'development_version_floor'=$6)) RETURNING cluster_id`,
		cluster, b.Release, b.SHA, b.Ancestor, b.AncestorSHA, b.Floor, b.K3s).Scan(&current)
	if err != nil || current != cluster {
		return errors.Join(errClusterConflict, err)
	}
	return nil
}

func (c protectedConnector) enqueueUpdate(ctx context.Context, actor string, m clusterMutation) (map[string]any, error) {
	b, ok := ctx.Value(privatePredecessor{}).(privatePredecessor)
	w := c.writer
	if !ok || !b.valid() || m.Kind != "engine_update" || m.TargetSHA == b.SHA || !clusterSnapshotReleaseRE.MatchString(m.TargetRelease) ||
		cleanText(m.Payload["scope"]) != "all" || cleanText(m.Payload["source_sha"]) != b.SHA || cleanText(m.Payload["source_release"]) != b.Release ||
		cleanText(m.Payload["development_version_floor"]) != b.Floor || validateClusterEngineUpdateIdentity(m.TargetRelease, m.TargetSHA, m.Payload) != nil {
		return nil, errClusterConflict
	}
	ctx, cancel := context.WithTimeout(ctx, clusterControllerLeaseAcquireTimeout)
	defer cancel()
	tx, g, err := w.lockSingle(ctx, c.pool)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = b.pin(ctx, tx, w.origin.Installation); err != nil {
		return nil, err
	}
	// Use the ordinary checks, operation, target, outbox and audit. Preserve
	// the source floor even if the API loses the commit acknowledgement.
	if err = w.runtimeCheck(ctx, tx, g); err != nil {
		return nil, err
	}
	result, err := queueClusterOperation(ctx, tx, actor, m)
	if err != nil {
		return nil, err
	}
	id := cleanText(result["operation_id"])
	var bound bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM engine.cluster_state s JOIN engine.cluster_operations o
 ON o.id=s.active_operation_id WHERE s.cluster_id=$1 AND o.id=$2 AND o.kind='engine_update'
 AND o.state='queued' AND o.target_release=$3 AND o.target_sha=$4 AND clock_timestamp()<$5
 AND s.config_json::jsonb->>'expansion_drain'=$6)`, w.origin.Installation, id, m.TargetRelease, m.TargetSHA, g.until, expansionWire(w.origin)).Scan(&bound); err != nil || !bound {
		return nil, errors.Join(errExpansionHeld, err)
	}
	if live, e := w.currentRuntimeGrant(); e != nil || !live.coversGrant(g, time.Now()) || ctx.Err() != nil {
		return nil, errExpansionHeld
	}
	w.runtime.revoke()
	if err = commitExpansion(tx); err != nil {
		return nil, err
	}
	return result, nil
}

// This control lane may advance exactly one existing singleton operation. It
// cannot service the ordinary controller loop while admission is suspended.
type privateUpdateKey struct{}
type privateUpdate struct {
	access                                                              string // verified Direct mode or the exact retained VIP
	observing                                                           bool
	id, state, step, holder, node, nodeUID, release, sha, name, address string
	attempt                                                             int64
	source                                                              privatePredecessor
	writer                                                              expansionWriter
	startup                                                             *initialControllerStartup
	kube                                                                *kubernetesAPIClient
	owner                                                               operationOwner
	validUntil                                                          time.Time
}

func (u *privateUpdate) matches(op clusterControllerOperation) bool {
	return op.ID == u.id && op.Kind == "engine_update" && op.Attempt == u.attempt && op.TargetRelease == u.release && op.TargetSHA == u.sha &&
		op.CurrentStep == u.step && op.TargetNodeID == "" && cleanText(op.Payload["scope"]) == "all" &&
		cleanText(op.Payload["development_version_floor"]) == u.source.Floor && cleanText(op.Payload["source_sha"]) == u.source.SHA &&
		cleanText(op.Payload["source_release"]) == u.source.Release && cleanText(op.Payload["source_k3s_version"]) == u.source.K3s &&
		u.source.valid() && u.sha != u.source.SHA && clusterSnapshotReleaseRE.MatchString(u.release) &&
		singleUpdateTarget(op.Payload, u.node)
}
func singleUpdateTarget(payload map[string]any, node string) bool {
	ids := anySlice(payload["update_node_ids"])
	return len(ids) == 1 && vipScopeUUID(node) && cleanText(ids[0]) == node
}
func (u *privateUpdate) target(op clusterControllerOperation, nodes []clusterControllerNode) bool {
	return u.matches(op) && len(nodes) == 1 && nodes[0].ID == u.node && nodes[0].Name == u.name && u.name != "" &&
		((nodes[0].ReleaseSHA == u.source.SHA && nodes[0].ReleaseTag == u.source.Release) || (nodes[0].ReleaseSHA == u.sha && nodes[0].ReleaseTag == u.release))
}
func (u *privateUpdate) read(read context.Context) (clusterControllerOperation, error) {
	var payload string
	b := &u.source
	err := u.startup.pendingDB.QueryRowContext(read, `SELECT o.id,o.state,o.current_step,o.attempt,o.target_release,o.target_sha,
 CASE WHEN octet_length(o.payload_json)<=262144 THEN o.payload_json END,
 s.baseline_release,s.baseline_sha,s.config_json::jsonb->>'k3s_version',
 s.config_json::jsonb->>'development_ancestor_release',s.config_json::jsonb->>'development_ancestor_sha',
 s.config_json::jsonb->>'development_version_floor',
 (SELECT id FROM engine.cluster_nodes WHERE membership_state='Active')
 FROM engine.cluster_state s JOIN engine.cluster_operations o ON o.id=s.active_operation_id
 WHERE s.id=1 AND o.kind='engine_update' AND s.cluster_id=$1`, u.writer.origin.Installation).
		Scan(&u.id, &u.state, &u.step, &u.attempt, &u.release, &u.sha, &payload, &b.Release, &b.SHA, &b.K3s, &b.Ancestor, &b.AncestorSHA, &b.Floor, &u.node)
	if err != nil {
		return clusterControllerOperation{}, err
	}
	op := clusterControllerOperation{Kind: "engine_update", ID: u.id, Attempt: u.attempt, State: u.state, CurrentStep: u.step, TargetSHA: u.sha, TargetRelease: u.release, Payload: parseClusterJSON(payload)}
	if !u.matches(op) || u.attempt <= 0 || !vipScopeUUID(u.id) || !textInSet(u.state, "queued", "running") ||
		validateClusterEngineUpdateIdentity(u.release, u.sha, op.Payload) != nil {
		return clusterControllerOperation{}, errExpansionHeld
	}
	return op, nil
}

func (c *clusterController) advanceProtectedUpdate(ctx context.Context, lease *clusterControllerLeaseGuard) (bool, error) {
	r, ok := c.runner.(*kubernetesClusterStepRunner)
	if !ok || r == nil || r.protected == nil || c.startup == nil || c.startup.pendingDB == nil {
		return false, nil
	}
	db := c.startup.pendingDB
	u := &privateUpdate{writer: *r.protected, startup: c.startup, kube: r.kube, holder: c.holder}
	read, stop := context.WithTimeout(ctx, clusterControllerLeaseAcquireTimeout)
	defer stop()
	op, err := u.read(read)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if u.writer.runtime == nil {
		return true, errExpansionHeld
	}
	u.writer.runtime.revoke()
	if err != nil {
		return true, err
	}
	if u.step == "verify_cluster" {
		if err = r.recheckRecoveryPoint(read, op); err != nil {
			return true, err
		}
	}
	if err = u.checkpoint(read, op, false); err != nil {
		return true, err
	}
	scoped := *r
	scoped.db = db
	ctrl := &clusterController{runner: &scoped, store: &postgresOperatorStore{db: db}, holder: c.holder, now: c.now}
	scoped.recordOperationSoak = ctrl.recordOperationSoak
	work := context.WithValue(ctx, privateUpdateKey{}, u)
	op, claimed, err := ctrl.claimOperation(work)
	if err != nil || !claimed {
		return true, errors.Join(errExpansionHeld, err)
	}
	// Reobserve the durable running checkpoint on the next tick. Never
	// dispatch from an uncertain transition into running.
	if u.state == "queued" {
		return true, nil
	}
	return true, ctrl.runOperationStep(work, lease, op)
}

// Reobserve the lease, target and recovery conditions at effect boundaries.
// No event can grant authority. A missing Job after an intent is unresolved
// even after the controller changes or Kubernetes garbage-collects the Job.
func (u *privateUpdate) beforeJob(ctx context.Context, op clusterControllerOperation, job *nativeJobCharge) error {
	if phase, exists := op.Payload["schema_phase"]; exists {
		if phase != "expand" || op.CurrentStep != "expand_schema" {
			return errExpansionHeld
		}
		op.Payload = copyMap(op.Payload)
		delete(op.Payload, "schema_phase")
	}
	return u.verify(ctx, op, false, job, nil)
}
func (u *privateUpdate) checkpoint(ctx context.Context, op clusterControllerOperation, complete bool) error {
	return u.verify(ctx, op, complete, nil, nil)
}
func (u *privateUpdate) verify(parent context.Context, op clusterControllerOperation, complete bool, job *nativeJobCharge, backup *updateBackup) error {
	ctx, cancel := context.WithTimeout(parent, clusterControllerLeaseAcquireTimeout)
	defer cancel()
	w := u.writer
	if u.observing && (complete || job != nil || backup != nil || !(u.maintenanceStep() || u.preDrain())) {
		return errExpansionHeld
	}
	if !u.matches(op) || w.origin.Epoch != 1 || w.origin.Closed || w.observe == nil || u.startup == nil || u.startup.resume == nil || u.kube == nil {
		return errExpansionHeld
	}
	e, err := u.startup.resume(ctx)
	if err != nil || !u.eligible(e, time.Now(), complete) {
		return errors.Join(errExpansionHeld, err)
	}
	if len(e.Enrolled) != 1 || e.Enrolled[0].NodeID != u.node || e.Enrolled[0].Name == "" || e.Enrolled[0].Address == "" || !vipScopeUUID(e.Enrolled[0].UID) {
		return errExpansionHeld
	}
	if u.owner == (operationOwner{}) {
		u.owner = e.CurrentOwner
		u.name = e.Enrolled[0].Name
		u.nodeUID = e.Enrolled[0].UID
		u.address = e.Enrolled[0].Address
	} else if u.nodeUID != e.Enrolled[0].UID || u.name != e.Enrolled[0].Name || u.address != e.Enrolled[0].Address {
		return errExpansionHeld
	}
	if u.owner != e.CurrentOwner {
		return errExpansionHeld
	}
	tx, err := w.lockInstallation(ctx, u.startup.pendingDB, true)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	o, row, err := w.pendingSingleton(ctx, tx, e)
	if err != nil {
		return err
	}
	g, f := o.gate, w.origin
	if err = u.bound(ctx, tx, op); err != nil {
		return err
	}
	if u.observing && u.preDrain() {
		if err := u.activePredecessor(ctx, tx); err != nil {
			return err
		}
	}
	if !u.observing && (u.sourceMaintenance() || !e.KeysVerified || !e.Unlocked) {
		// Only the original drain can explain an absent source API. Never
		// issue a new drain, infer success from absence, or reopen on this proof.
		if err := u.verifyDrain(ctx, tx, op, e, job != nil); err != nil {
			return err
		}
	}
	reconcile := ""
	if !complete && job == nil && u.state == "running" && u.step == "pre_change_snapshot" {
		reconcile = u.id
	}
	if backup != nil && reconcile == "" {
		return errExpansionHeld
	}
	if err = checkExpansionIntents(ctx, tx, f.Installation, reconcile, updateBackupEvent); err != nil {
		return err
	}
	if err = settledExpansionEffects(ctx, tx, f.Installation); err != nil {
		return err
	}
	if !time.Now().Before(g.until) || !time.Now().Before(e.LeaseUntil) || !time.Now().Before(e.ValidUntil) {
		return errExpansionHeld
	}
	if complete {
		jobs, err := readNativeJobs(ctx, tx, w.origin.Installation, op.ID, "")
		if err != nil {
			return err
		}
		if !u.completedRollout(jobs) {
			return errExpansionHeld
		}
	}
	if job != nil {
		if err := u.project(ctx, e, o, false); err != nil {
			return err
		}
		if job.Cluster != f.Installation || job.Node != u.node || job.NodeUID != u.nodeUID || job.Owner != u.owner || job.Phase != u.step {
			return errExpansionHeld
		}
		if err = job.issue(ctx, tx, "private_job_submission", row.now.Unix()); err != nil {
			return err
		}
		return commitExpansion(tx)
	}
	u.validUntil = time.Now().Add(clusterControllerLeaseRenewInterval)
	for _, until := range []time.Time{g.until, e.LeaseUntil, e.ValidUntil} {
		if until.Before(u.validUntil) {
			u.validUntil = until
		}
	}
	if err = u.project(ctx, e, o, complete); err != nil {
		return err
	}
	if backup != nil {
		if g.primary.storage != e.Database.initial.VolumeUID || !e.KeysVerified || !e.Unlocked {
			return errExpansionHeld
		}
		return backup.record(ctx, tx, u, op, e.Database.initial)
	}
	return nil
}

// An empty event stream is not evidence of an upgrade. In addition to
// independent serving observations, require positive native proof of the
// rollout, promotion and post-restore checks for this exact target.
func (u privateUpdate) completedRollout(jobs nativeJobHistory) bool {
	var staged, promoted, verified, released bool
	for _, o := range jobs {
		c := o.Charge
		if !o.terminal() || o.Result != "complete" || !c.permits(u.owner) || c.Node != u.node || c.NodeUID != u.nodeUID {
			return false
		}
		step, ok := strings.CutPrefix(c.Phase, "node:"+u.node+":")
		if !ok || c.Step != c.Phase {
			continue
		}
		switch step {
		case "redeploy_revision":
			staged = c.Action == "RedeployRevision"
		case "promote_candidate":
			promoted = c.Action == "PromoteCandidate"
		case "inspect_role_health":
			verified = c.Action == "InspectHealth"
		case "exit_drain":
			released = c.Action == "ExitApplicationDrain"
		}
	}
	return staged && promoted && verified && released
}

// A predecessor may regain only its restricted unlock listener before
// the first drain submission. An outstanding charge already owns the effect.
func (u privateUpdate) preDrain() bool {
	return u.state == "queued" && u.step == "preflight" || u.state == "running" && textInSet(u.step, "preflight", "pre_change_snapshot", "node:"+u.node+":transfer_roles", "node:"+u.node+":enter_drain")
}

func (u privateUpdate) activePredecessor(ctx context.Context, tx *sql.Tx) error {
	var active bool
	err := tx.QueryRowContext(ctx, `SELECT application_state='active' AND COALESCE(drain_reason,'')='' AND release_tag=$2 AND release_sha=$3
 FROM engine.cluster_nodes WHERE id=$1 AND membership_state='Active'`, u.node, u.source.Release, u.source.SHA).Scan(&active)
	if err != nil || !active {
		return errors.Join(errExpansionHeld, err)
	}
	jobs, err := readNativeJobs(ctx, tx, u.writer.origin.Installation, u.id, "")
	if err != nil {
		return err
	}
	for _, o := range jobs {
		if o.Charge.Phase == "node:"+u.node+":enter_drain" || o.Charge.Action == "EnterApplicationDrain" {
			return errExpansionHeld
		}
	}
	return nil
}

func (u privateUpdate) enteringDrain() bool { return u.step == "node:"+u.node+":enter_drain" }

// Only the selected predecessor can continue before a candidate exists.
// This window ends at promotion, before health checks or exit from drain.
func (u privateUpdate) sourceMaintenance() bool {
	action, ok := strings.CutPrefix(u.step, "node:"+u.node+":")
	return u.state == "running" && (u.step == "expand_schema" || ok && textInSet(action, "wait_endpoint_withdrawal", "fetch_release", "stage_revision_images", "redeploy_revision", "inspect_candidate_health", "minimum_candidate_soak", "promote_candidate"))
}

func (u privateUpdate) verifyDrain(ctx context.Context, tx *sql.Tx, op clusterControllerOperation, e topologyEvidence, issuing bool) error {
	if issuing && (u.enteringDrain() || e.ServingSHA == u.sha) {
		return errExpansionHeld
	}
	jobs, err := readNativeJobs(ctx, tx, u.writer.origin.Installation, op.ID, "")
	if err != nil || !u.drainEvidence(op, e, jobs) {
		return errors.Join(errExpansionHeld, err)
	}
	var match bool
	state, reason := "drained", firstText(cleanText(op.Payload["reason"]), op.Kind)
	if u.enteringDrain() {
		state, reason = "active", ""
	}
	err = tx.QueryRowContext(ctx, `SELECT application_state=$2 AND COALESCE(drain_reason,'')=$3 AND release_tag=$4 AND release_sha=$5
 FROM engine.cluster_nodes WHERE id=$1 AND membership_state='Active' FOR SHARE NOWAIT`, u.node, state, reason, u.source.Release, u.source.SHA).Scan(&match)
	if err != nil || !match {
		return errors.Join(errExpansionHeld, err)
	}
	return nil
}

func (u privateUpdate) drainEvidence(op clusterControllerOperation, e topologyEvidence, jobs nativeJobHistory) bool {
	receipt := nestedMap(op.Payload, snapshotReceiptKey)
	if !u.matches(op) || u.state != "running" || !(u.enteringDrain() || u.sourceMaintenance()) || !e.RecoveryVerified || !pairRecoverySource(e.Database.initial, u.writer.origin, u.node, receipt) ||
		!vipScopeUUID(cleanText(receipt["backup_uid"])) || !sourceJSONEqual(receipt["attempt"], u.attempt) {
		return false
	}
	phase := "node:" + u.node + ":enter_drain"
	digest, err := updateApprovalDigest(op)
	if err != nil {
		return false
	}
	// Promotion replaces its own controller before the original Job can
	// acknowledge completion. The selected target may read that exact charge,
	// never submit it. updateJob also binds the reconstructed request body.
	takeover := e.ServingSHA == u.sha
	if takeover && !u.promotionStep() {
		return false
	}
	matched, promotion := false, false
	for _, o := range jobs {
		c := o.Charge
		if takeover && c.Phase == u.step {
			if promotion || c.Step != u.step || c.Action != "PromoteCandidate" || c.Cluster != u.writer.origin.Installation || c.Node != u.node || c.NodeUID != u.nodeUID || c.Approval != digest || !c.permits(u.owner) || c.Owner.Generation >= u.owner.Generation {
				return false
			}
			promotion = true
		}
		if c.Phase != phase {
			continue
		}
		if matched || c.Step != phase || c.Cluster != u.writer.origin.Installation || c.Node != u.node || c.NodeUID != u.nodeUID || c.Action != "EnterApplicationDrain" || c.Approval != digest || !c.permits(u.owner) {
			return false
		}
		// Only an in-progress drain can read its existing unresolved Job.
		if !(u.enteringDrain() && o.Result == "" || o.terminal() && o.Result == "complete") {
			return false
		}
		matched = true
	}
	return matched && (!takeover || promotion)
}

func (u privateUpdate) promotionStep() bool { return u.step == "node:"+u.node+":promote_candidate" }

func (u *privateUpdate) eligible(e topologyEvidence, now time.Time, complete bool) bool {
	v := projectTopology(e, now)
	s := e.State
	// Missing live keys can only reach a passive candidate check or the
	// separately locked predecessor drain receipt check in verify.
	if (u.preDrain() || !u.observing && u.sourceMaintenance() && !u.promotionStep()) && e.ServingSHA != u.source.SHA {
		return false
	}
	if !e.KeysVerified || !e.Unlocked {
		reconciling := u.state == "running" && (u.enteringDrain() || u.sourceMaintenance())
		if complete || !(u.observing && (u.maintenanceStep() || u.preDrain()) || !u.observing && reconciling) {
			return false
		}
	}
	if v.Phase != topologyTransition || !v.DatabaseReady || !e.Quorum || v.Votes != 1 || e.CurrentOwner != e.ExpectedOwner ||
		e.CurrentOwner.Holder != u.holder || e.CurrentOwner.ID != u.id || e.CurrentOwner.Attempt != u.attempt || !now.Before(e.LeaseUntil) ||
		e.Operation.State != u.state || e.Operation.CurrentStep != u.step || !e.RecoveryVerified || !e.Fenced ||
		!s.Enabled || s.HMRState != "inactive" || s.ActiveSize != 1 || s.DesiredSize != 1 || s.ClusterID != u.writer.origin.Installation ||
		s.BaselineSHA != u.source.SHA || s.BaselineRelease != u.source.Release || e.ProjectionUID != u.writer.origin.Projection ||
		e.Database.ClusterUID != u.writer.origin.Database || e.Database.SystemID != u.writer.origin.System ||
		e.Database.PrimaryNodeID != u.node || !e.ReleaseVerified || e.Failed {
		return false
	}
	target := e.ServingRelease == u.release && e.ServingSHA == u.sha
	if complete {
		if u.observing {
			return false
		}
		return target && u.step == "verify_cluster" && e.WorkloadsReady && e.EdgeReady
	}
	return target || (e.ServingRelease == u.source.Release && e.ServingSHA == u.source.SHA)
}
func privateReleaseFields(s clusterControllerState) map[string]any {
	return map[string]any{"baselineRelease": s.BaselineRelease, "baselineSHA": s.BaselineSHA, "releaseChannel": "development"}
}
func (u *privateUpdate) project(ctx context.Context, e topologyEvidence, o expansionObservation, complete bool) error {
	s := e.State
	spec := nestedMap(o.cluster, "spec")
	id, ok := expansionTarget(o.cluster, u.writer.origin, false)
	if !ok || !clusterNativeObservationExactKeys(map[string]any(o.cluster)) || !sourceJSONEqual(spec["activeSize"], 1) || !sourceJSONEqual(spec["desiredSize"], 1) || spec["releaseChannel"] != "development" {
		return errExpansionHeld
	}
	// No VIP lease exists on a Direct installation. Absence of a lease is
	// never proof of that configuration. Bind both independent observations
	// before dispatch and again before committing the step.
	access := protectedProjectionAccess(s, spec)
	if access == "" || u.access != "" && access != u.access {
		return errExpansionHeld
	}
	u.access = access
	// A prior conditional write may have committed with its reply lost.
	if spec["baselineRelease"] == u.release && spec["baselineSHA"] == u.sha && u.step == "verify_cluster" {
		return nil
	}
	if spec["baselineRelease"] != u.source.Release || spec["baselineSHA"] != u.source.SHA {
		return errExpansionHeld
	}
	if !complete {
		return nil
	}
	s.BaselineRelease, s.BaselineSHA = u.release, u.sha
	patch := map[string]any{"metadata": map[string]any{"uid": id.UID, "resourceVersion": id.Revision}, "spec": privateReleaseFields(s)}
	var after clusterNativeObservationObject
	if err := u.kube.submitProtectedCAS(ctx, u.writer.origin, expansionProjection, patch, &after, &s); err != nil {
		return errors.Join(errExpansionCommit, err)
	}
	next, ok := expansionTarget(after, u.writer.origin, false)
	if !ok || next.Revision == id.Revision || expansionAnnotation(after, expansionClosureKey) != expansionAnnotation(o.cluster, expansionClosureKey) ||
		expansionAnnotation(after, expansionReceiptKey) != expansionAnnotation(o.cluster, expansionReceiptKey) {
		return errExpansionHeld
	}
	// Require a fresh, independent read through the existing verify step.
	return errExpansionCommit
}

func (u *privateUpdate) bound(ctx context.Context, tx *sql.Tx, op clusterControllerOperation) error {
	var bound bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM engine.cluster_state s JOIN engine.cluster_operations o ON o.id=s.active_operation_id
 WHERE s.id=1 AND s.cluster_id=$1 AND o.id=$2 AND o.kind='engine_update' AND o.attempt=$3 AND o.state=$4 AND o.current_step=$5
 AND s.baseline_release=$6 AND s.baseline_sha=$7 AND s.config_json::jsonb->>'development_ancestor_release'=$14
 AND s.config_json::jsonb->>'development_ancestor_sha'=$15 AND s.config_json::jsonb->>'development_version_floor'=$16
 AND s.config_json::jsonb->>'k3s_version'=$17 AND o.target_release=$8 AND o.target_sha=$9
 AND (CASE WHEN o.current_step='pre_change_snapshot' THEN o.payload_json::jsonb - 'verified_recovery_point' = $10::jsonb - 'verified_recovery_point' ELSE o.payload_json::jsonb = $10::jsonb END)
 AND EXISTS(SELECT FROM engine.cluster_operation_events ev WHERE ev.operation_id=o.id AND ev.cluster_id=s.cluster_id AND ev.event_type='operation_queued'
 AND ev.details_json::jsonb - 'action_image' = o.payload_json::jsonb - 'action_image' - 'verified_recovery_point')
 AND NOT EXISTS(SELECT FROM engine.job_scheduler_workers WHERE status='starting') AND o.finished_at IS NULL
 AND EXISTS(SELECT FROM engine.cluster_nodes n WHERE n.membership_state='Active' AND n.id=$11 AND n.node_name=$12 AND n.management_ip=$13))`,
		u.writer.origin.Installation, u.id, u.attempt, u.state, u.step, u.source.Release, u.source.SHA, u.release, u.sha, marshalClusterJSON(op.Payload), u.node, u.name, u.address, u.source.Ancestor, u.source.AncestorSHA, u.source.Floor, u.source.K3s).Scan(&bound)
	if err != nil || !bound {
		return errors.Join(errExpansionHeld, err)
	}
	return nil
}

// Both the managed update and pre-join path operate on the original
// singleton. Neither may infer an open write veto from an SQL lease.
func (w expansionWriter) pendingSingleton(ctx context.Context, tx *sql.Tx, e topologyEvidence) (expansionObservation, expansionSQL, error) {
	o, err := w.observe(ctx, tx)
	if err != nil {
		return expansionObservation{}, expansionSQL{}, err
	}
	g := o.gate
	f, ok := readExpansionClosure(o.cluster, o.database, w.origin)
	if !ok || f != w.origin || !g.settled || g.protected || g.pending != nil || g.current != nil || g.owner.Holder != e.CurrentOwner.Holder || g.owner.Generation != e.CurrentOwner.Generation ||
		g.primary.timeline != e.Database.Timeline || !sourceJSONEqual(nestedMap(o.database, "spec")["instances"], 1) {
		return expansionObservation{}, expansionSQL{}, errExpansionHeld
	}
	row, err := readExpansionSQL(ctx, tx, f, g.primary, e.CurrentOwner.Holder)
	if err != nil || row.idle || row.active != 1 || row.desired != 1 || row.receipt != expansionWire(f) || row.policy != "" || row.address == "" || row.address != g.addresses[0] {
		return expansionObservation{}, expansionSQL{}, errors.Join(errExpansionHeld, err)
	}
	return o, row, nil
}

const updateBackupEvent = "private_update_backup"

type updateBackup struct {
	pairBackup
	source firstDatabase
	submit bool
}

// Reserve once under the same installation lock, lease and checkpoint as
// native effects. A new holder may bind a result, never repeat the POST.
func (b *updateBackup) record(ctx context.Context, tx *sql.Tx, u *privateUpdate, op clusterControllerOperation, d firstDatabase) error {
	f := u.writer.origin
	if d.ClusterUID != f.Database || d.SystemID != f.System || d.NodeID != u.node || !vipScopeUUID(d.ClaimUID) || !vipScopeUUID(d.PVUID) || !vipScopeUUID(d.VolumeUID) || d.VolumeHandle != "pvc-"+d.ClaimUID || op.Payload[snapshotReceiptKey] != nil {
		return errExpansionHeld
	}
	prior, err := readBackupEvents(ctx, tx, f.Installation, op.ID, op.Attempt, updateBackupEvent)
	if err != nil || prior.Generation > u.owner.Generation {
		return errors.Join(errExpansionHeld, err)
	}
	first := prior.Request == ""
	holder := u.owner.Holder
	if first {
		prior.Generation, prior.Attempt = u.owner.Generation, u.attempt
	} else {
		holder, err = backupSubmissionHolder(ctx, tx, f, u.owner, updateBackupEvent)
		if err != nil {
			return err
		}
	}
	approval, err := updateApprovalDigest(op)
	if err != nil {
		return err
	}
	request := sha256HexText(expansionWire([]any{f, d, op.ID, op.Attempt, approval, u.nodeUID, prior.Generation, holder}))
	if !first && request != prior.Request {
		return errExpansionHeld
	}
	state := "pending"
	if b.UID == "" {
		prior.Request = request
		b.source, b.pairBackup, b.submit = d, prior, first
		if !first {
			return nil
		}
	} else {
		if first || !vipScopeUUID(b.UID) || b.Request != request || b.source != d || prior.UID != "" || b.Generation != prior.Generation {
			return errExpansionHeld
		}
		state = "observed"
	}
	if err := insertClusterEvent(ctx, tx, op.ID, "", f.Installation, updateBackupEvent, state, "Managed update recovery point "+state+".", map[string]any{"request": request, "attempt": op.Attempt, "generation": prior.Generation, "backup_uid": b.UID}, time.Now().Unix()); err != nil {
		return err
	}
	if !time.Now().Before(u.validUntil) {
		return errExpansionHeld
	}
	return commitExpansion(tx)
}

func (u *privateUpdate) snapshot(ctx context.Context, r *kubernetesClusterStepRunner, op clusterControllerOperation) error {
	var b updateBackup
	if err := u.verify(ctx, op, false, nil, &b); err != nil {
		return err
	}
	if !time.Now().Before(u.validUntil) || ctx.Err() != nil {
		return errExpansionHeld
	}
	name := clusterActionJobName(op.ID, fmt.Sprintf("attempt:%d:snapshot", op.Attempt))
	pin := func(uid string) error {
		if !vipScopeUUID(uid) {
			return errExpansionHeld
		}
		b.UID = uid
		return u.verify(ctx, op, false, nil, &b)
	}
	receipt, err := r.protectedSnapshot(ctx, op, name, b.Request, b.UID, b.submit, pin)
	if err != nil || receipt["backup_uid"] != b.UID || !pairRecoverySource(b.source, u.writer.origin, u.node, receipt) {
		return errors.Join(errExpansionHeld, err)
	}
	op.Payload[snapshotReceiptKey] = receipt
	return nil
}
