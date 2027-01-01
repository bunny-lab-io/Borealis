package main

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// A controller starting with no local journal uses only corroborated
// provenance. No observation is a lease, canary or authority to add peers.
type coldRuntime struct {
	a                initialAuthority
	db               *sql.DB
	k                *kubernetesAPIClient
	holder, revision string
	pins             initialLaunchState
	api              *coldAPIStatus
	sampled          atomic.Pointer[coldPrimary]
	voter            atomic.Pointer[coldVoter]
	controller       initialControllerPlan
	refresh          sync.Mutex
}

// A primary's observed flush position is a lower bound on that same
// primary. It cannot describe a standby, prove a fork or certify a client
// acknowledgement. It expires with the observation and never issues a grant.
type coldPrimary struct {
	recovery bool
	expansionGate
	flush string
}

// A lease can be acquired with incomplete readiness. An absent, expired
// or previous holder cannot issue a runtime grant. Read the latest tenure
// before checking the holder, never search for an older matching event.
func readTenure(ctx context.Context, q clusterAutomaticRecoveryReader, f expansionFence) (operationOwner, time.Time, error) {
	return currentTenure(ctx, q, f, nil, nil)
}

func currentTenure(ctx context.Context, q clusterAutomaticRecoveryReader, f expansionFence, primary *coldPrimary, update *clusterControllerOperation) (operationOwner, time.Time, error) {
	var o operationOwner
	var expires int64
	query := `SELECT l.holder,t.id,l.expires_at,coalesce(s.active_operation_id,''),coalesce(op.attempt,0)
 FROM engine.cluster_state s JOIN engine.cluster_application_leases l ON l.name=$2
 LEFT JOIN engine.cluster_operations op ON op.id=s.active_operation_id
 CROSS JOIN LATERAL (SELECT id,state,created_at,details_json::jsonb AS proof FROM engine.cluster_operation_events
 WHERE cluster_id=s.cluster_id AND event_type='controller_tenure' ORDER BY id DESC LIMIT 1) t
 WHERE s.id=1 AND s.cluster_id=$1 AND t.state='succeeded' AND t.id>0 AND t.created_at>0 AND t.created_at<l.expires_at
 AND l.updated_at>0 AND l.updated_at<l.expires_at AND l.holder<>'' AND t.proof->>'holder'=l.holder
 AND t.proof->>'database'=$3 AND t.proof->>'projection'=$4`
	args := []any{f.Installation, clusterControllerLeaseName, f.Database, f.Projection}
	if update != nil && update.ID != "" {
		query += ` AND op.kind='engine_update' AND op.finished_at IS NULL AND op.state=$5 AND op.current_step=$6
 AND op.target_release=$7 AND op.target_sha=$8`
		args = append(args, update.State, update.CurrentStep, update.TargetRelease, update.TargetSHA)
	} else if primary != nil {
		// Only the locked singleton caller can consume a control sample.
		// Recheck the route and WAL on this connection. Hold the actual
		// lease while consuming its event generation, even across a retry
		// by a controller with the same name.
		query += `
 AND s.active_size=1 AND s.desired_size=1 AND s.enabled=1
 AND host(inet_server_addr())=$5 AND NOT pg_catalog.pg_is_in_recovery()
 AND (SELECT system_identifier::text FROM pg_catalog.pg_control_system())=$6
 AND left(pg_catalog.pg_walfile_name(pg_catalog.pg_current_wal_flush_lsn()),8)=$7
 AND pg_catalog.pg_current_wal_flush_lsn()>=$8::pg_lsn
 AND (s.active_operation_id IS NULL OR
      (op.kind='engine_update' AND NOT EXISTS(SELECT FROM pg_catalog.pg_stat_replication)))
 FOR SHARE OF s,l NOWAIT`
		args = append(args, primary.addresses[0], strconv.FormatUint(f.System, 10), primary.primary.history, primary.flush)
	}
	err := q.QueryRowContext(ctx, query, args...).Scan(&o.Holder, &o.Generation, &expires, &o.ID, &o.Attempt)
	return o, time.Unix(expires, 0), err
}

// The serialized observation is consumed at the protected SQL boundary.
// Never upgrade a single-instance observation to a replication witness.
func (b *coldRuntime) locked(ctx context.Context, tx *sql.Tx) (expansionGate, error) {
	g := b.sampled.Load()
	if tx == nil || g == nil || !time.Now().Before(g.until) || g.owner.Holder != b.holder {
		return expansionGate{}, errExpansionHeld
	}
	o, exp, err := currentTenure(ctx, tx, b.a.Origin, g, nil)
	if err != nil || o != g.owner || exp.Before(g.until) || !time.Now().Before(g.until) || b.sampled.Load() != g {
		return expansionGate{}, errors.Join(errExpansionHeld, err)
	}
	if err := settledNativePredecessors(ctx, tx, b.a.Origin.Installation, o.ID); err != nil {
		return expansionGate{}, err
	}
	locked := g.expansionGate
	locked.settled = true
	// Only a lease observation. The active private update must independently
	// lock the matching operation, target, generation and outstanding effects.
	locked.owner.ID, locked.owner.Attempt = "", 0
	return locked, nil
}

// A status reply is supplemental to the actual selected, running Pod.
// Authentication alone, a stale Pod address or the role name is insufficient.
func (s *coldAPIStatus) current(a initialAuthority, rev string, now time.Time) *apiPresence {
	if s == nil {
		return nil
	}
	x := s.last.Load()
	if x == nil {
		return nil
	}
	q := x.q
	if q.Role != "api-backend" || q.Installation != a.Seed.ClusterID || q.Revision != rev || !q.Wire.Bound() || q.Wire != a.WireGuard || q.Target.Node != a.Member.Name ||
		q.Expires <= now.UnixMilli() || q.Expires > now.Add(clusterControllerLeaseRenewInterval).UnixMilli() {
		return nil
	}
	return x
}

func (s *coldAPIStatus) matches(pod map[string]any, a initialAuthority, rev string, now time.Time) bool {
	x := s.current(a, rev, now)
	return x != nil && nestedMap(pod, "metadata")["uid"] == x.q.Target.PodUID && nestedMap(pod, "metadata")["name"] == x.q.Target.PodName &&
		nestedMap(pod, "status")["podIP"] == x.address
}

// The bootstrap voter receipt applies only to the unchanged single member.
// A different etcd cohort, admission or removal requires its own evidence.
// Never interpret a missing member, vote or backing store as an empty host.
func (b *coldRuntime) singleton(ctx context.Context, get initialGet, e *topologyEvidence) (expansionMember, error) {
	a := b.a
	m := a.Member
	var zero expansionMember
	ns, err := get("/api/v1/namespaces/kube-system")
	id, ok := clusterSSHStorageMetadata(ns, "v1", "Namespace", "")
	if err != nil || !ok || id.Name != "kube-system" || id.UID != a.Namespace {
		return zero, errBootstrapPassive
	}
	nodes, err := get("/api/v1/nodes?limit=4")
	list, valid := clusterSSHTypedListItems(nodes, "v1", "Node", 4)
	if err != nil || !valid || len(list) != 1 {
		return zero, errBootstrapPassive
	}
	node := list[0]
	meta, ok := clusterSSHStorageMetadata(node, "v1", "Node", "")
	annotations := nestedMap(nestedMap(node, "metadata"), "annotations")
	status := nestedMap(node, "status")
	v := b.voter.Load()
	if v == nil || !v.applies(e.CurrentOwner, e.LeaseUntil, time.Now()) || nestedMap(status, "nodeInfo")["bootID"] != v.boot {
		// A native answer from a different boot or tenure is spent. The
		// next tick needs a new observation, not a wait for the old TTL.
		b.voter.CompareAndSwap(v, nil)
		return zero, errBootstrapPassive
	}
	if !ok || meta.Name != m.Name || meta.UID != m.UID || nestedMap(status, "nodeInfo")["machineID"] != m.MachineID ||
		!validSourceConditions(status) || !sourceConditionTrue(status, "Ready") || !sourceConditionTrue(status, "EtcdIsVoter") || !clusterbootstrap.ValidK3sMemberName(a.VoterName, m.Name) ||
		annotations["etcd.k3s.cattle.io/node-name"] != a.VoterName || annotations["etcd.k3s.cattle.io/remove"] != nil ||
		annotations["etcd.k3s.cattle.io/removed-node-name"] != nil {
		return zero, errBootstrapPassive
	}
	if v.until.Before(e.ValidUntil) {
		e.ValidUntil = v.until
	}
	internal := 0
	for _, raw := range anySlice(status["addresses"]) {
		v, _ := raw.(map[string]any)
		if v["type"] == "InternalIP" {
			if v["address"] != m.Address {
				return zero, errBootstrapPassive
			}
			internal++
		}
	}
	if internal != 1 {
		return zero, errBootstrapPassive
	}
	db, err := get(clusterSSHStoragePostgresPath)
	if err != nil {
		return zero, err
	}
	storage, ip, err := (initialNativePlan{kube: b.k}).firstPlacement(ctx, db, m)
	if err != nil || storage != a.Storage || storage.SystemID != a.Origin.System || storage.ClusterUID != a.Origin.Database || !recoveryApplicationIP(ip) {
		return zero, errors.Join(errBootstrapPassive, err)
	}
	primary := cleanText(nestedMap(db, "status")["currentPrimary"])
	projection, err := get(expansionProjection)
	if err != nil {
		return zero, err
	}
	f, ok := readExpansionClosure(projection, db, a.Origin)
	ann, _, bindErr := a.projectionIdentity(projection)
	if !ok || f != a.Origin || bindErr != nil || ann[initialCompletionKey] != initialDigest([]any{a, v.completion}) {
		return zero, errExpansionHeld
	}
	e.Enrolled = []topologyMember{m}
	e.Nodes = []clusterSSHSourceMember{{Name: m.Name, NodeID: m.NodeID, NodeUID: m.UID, Address: m.Address, MachineID: m.MachineID}}
	e.Voters = []clusterbootstrap.K3sEtcdMember{{ID: m.VoterID, Name: a.VoterName, Address: m.Address}}
	e.KubeSystemUID, e.ProjectionUID, e.ProjectedGeneration = a.Namespace, f.Projection, a.Seed.Generation
	e.Projection = observationPresent
	e.Database = databaseAuthority{ClusterUID: f.Database, SystemID: f.System, PrimaryNodeID: m.NodeID, ReadyNodes: []string{m.NodeID}}
	e.DatabaseSystemID = f.System
	e.Quorum, e.Fenced = true, true
	return expansionMember{m.NodeID, primary, ip}, nil
}

func (b *coldRuntime) workloads(ctx context.Context, get initialGet, e *topologyEvidence) error {
	p := initialControllerPlan{member: b.a.Member, apiServiceUID: b.a.APIServiceUID, webServiceUID: b.a.WebServiceUID, images: b.a.Images}
	var err error
	if b.revision != b.a.Seed.SourceSHA || b.a.Release != e.ServingRelease {
		p.images, err = b.pins.images(ctx, e.ServingRelease, b.revision)
		if err != nil {
			return err
		}
	}
	const key = "app.kubernetes.io/name"
	deps, err := get.byRole(maintenanceAPIOwnerPrefix+"deployments", "apps/v1", "Deployment", key, permanentRoles[:])
	if err != nil {
		return err
	}
	pods, err := get.byRole("/api/v1/namespaces/borealis/pods", "v1", "Pod", key, permanentRoles[:])
	if err != nil {
		return err
	}
	// The selected API can prove the current key independently of a
	// temporarily unavailable scheduler. Final readiness still needs every role.
	api := "api-backend"
	if ready, err := p.roleOnTarget(get, api, b.revision, deps[api], pods[api], true); err != nil || !ready {
		return errors.Join(errBootstrapPassive, err)
	}
	e.KeysVerified = b.api.matches(pods[api], b.a, b.revision, time.Now())
	e.Unlocked = e.KeysVerified
	for _, role := range permanentRoles {
		if role == api {
			continue
		}
		ready, err := p.roleOnTarget(get, role, b.revision, deps[role], pods[role], true)
		if !ready || err != nil {
			return errors.Join(errBootstrapPassive, err)
		}
	}
	e.WorkloadsReady = true
	e.EdgeReady, err = p.setupRoutes(get, pods)
	if err != nil || !e.EdgeReady {
		return errors.Join(errBootstrapPassive, err)
	}

	return nil
}

// The holder is always read from SQL. Before renewal an expired route may
// reach only the lease statement, never the dispatch or write boundaries.
func (b *coldRuntime) observe(parent context.Context, leaseOnly bool) (topologyEvidence, []expansionMember, error) {
	now := time.Now()
	ctx, done := context.WithDeadline(parent, now.Add(clusterControllerLeaseAcquireTimeout))
	defer done()
	fail := func(err error) (topologyEvidence, []expansionMember, error) {
		return topologyEvidence{}, nil, errors.Join(errBootstrapPassive, err)
	}
	a, f := b.a, b.a.Origin
	e := topologyEvidence{Seed: a.Seed, ObservedAt: now, ValidUntil: now.Add(clusterControllerLeaseRenewInterval),
		Handoff: bootstrapDecision{Seed: a.Seed, DatabaseUID: f.Database, ProjectionUID: f.Projection, KubeSystemUID: a.Namespace, Action: bootstrapController}}
	s := &e.State
	var address, history, raw, flush, completion string
	var timeline uint64
	var op clusterControllerOperation
	var storageNode string
	err := b.db.QueryRowContext(ctx, `WITH wal AS MATERIALIZED (SELECT pg_catalog.pg_current_wal_flush_lsn() AS point)
 SELECT s.cluster_id,s.enabled=1,s.status,s.active_size,s.desired_size,coalesce(s.control_plane_vip,''),coalesce(s.edge_vip,''),
 s.baseline_release,s.baseline_sha,s.hmr_state,coalesce(s.active_operation_id,''),n.id,
 coalesce(o.kind,''),coalesce(o.state,''),coalesce(o.current_step,''),coalesce(o.attempt,0),coalesce(o.target_release,''),coalesce(o.target_sha,''),
 CASE WHEN o.id IS NULL THEN '{}' WHEN octet_length(o.payload_json)<=262144 THEN o.payload_json END,
 host(inet_server_addr()),left(pg_catalog.pg_walfile_name(wal.point),8),wal.point::text,s.config_json::jsonb->>'initial_completion'
 FROM wal CROSS JOIN engine.cluster_state s JOIN engine.cluster_nodes n ON n.membership_state='Active'
 LEFT JOIN engine.cluster_operations o ON o.id=s.active_operation_id
 WHERE s.id=1 AND s.enabled=1 AND s.cluster_id=$1 AND s.hmr_state='inactive' AND s.active_size=1 AND s.desired_size=1
 AND (SELECT count(*) FROM engine.cluster_nodes WHERE membership_state='Active')=1
 AND n.id=$2 AND n.node_name=$3 AND n.management_ip=$4
 AND s.config_json::jsonb->>'initial_origin'=$5 AND s.config_json::jsonb->>'expansion_drain'=$6
 AND s.config_json::jsonb->>'k3s_version'=$7 AND s.config_json::jsonb ? 'initial_completion'
 AND ((s.active_operation_id IS NULL AND s.status='Healthy' AND n.application_state='active'
 AND coalesce(n.drain_reason,'')='' AND n.release_tag=s.baseline_release AND n.release_sha=s.baseline_sha)
 OR (o.kind='engine_update' AND o.finished_at IS NULL))
 AND NOT pg_is_in_recovery() AND current_setting('synchronous_commit')='on'
 AND current_setting('synchronous_standby_names')='' AND current_setting('transaction_read_only')='off'
 AND (SELECT system_identifier::text FROM pg_catalog.pg_control_system())=$8
 AND current_database()='borealis' AND current_user='borealis'`, f.Installation, a.Member.NodeID, a.Member.Name, a.Member.Address, expansionWire(a), expansionWire(f), clusterbootstrap.K3sPins().Version, strconv.FormatUint(f.System, 10)).Scan(
		&s.ClusterID, &s.Enabled, &s.Status, &s.ActiveSize, &s.DesiredSize, &s.ControlPlaneVIP, &s.EdgeVIP, &s.BaselineRelease, &s.BaselineSHA, &s.HMRState, &s.ActiveOperation, &storageNode,
		&op.Kind, &op.State, &op.CurrentStep, &op.Attempt, &op.TargetRelease, &op.TargetSHA, &raw, &address, &history, &flush, &completion)
	if err != nil {
		return fail(err)
	}
	_, validFlush := recoveryDatabaseWAL(sql.NullString{String: flush, Valid: true})
	timeline, err = strconv.ParseUint(history, 16, 32)
	// A fresh initdb timeline has no parent. A recovered timeline needs the
	// independently verified ancestry and acknowledged witness, never a guess.
	if err != nil || !validFlush || timeline != 1 || storageNode != a.Member.NodeID || !clusterControllerSHARegex.MatchString(b.revision) {
		return fail(errExpansionHeld)
	}
	e.SQL = observationPresent
	// SQL independently matched the immutable initial_origin above.
	e.SourceVoter = clusterbootstrap.K3sEtcdMember{ID: a.Member.VoterID, Name: a.VoterName, Address: a.Member.Address}
	op.ID = s.ActiveOperation
	op.Payload = parseClusterJSON(raw)
	e.Operation = op
	e.ServingRelease, e.ServingSHA = s.BaselineRelease, b.revision
	if op.ID != "" {
		if !textInSet(op.State, "queued", "running") || op.Attempt <= 0 || !vipScopeUUID(op.ID) {
			return fail(errExpansionHeld)
		}
		if b.revision == op.TargetSHA {
			e.ServingRelease = op.TargetRelease
		} else if b.revision != s.BaselineSHA {
			return fail(errExpansionHeld)
		}
	} else if s.BaselineSHA != b.revision {
		return fail(errExpansionHeld)
	}
	if !validClusterBaselineRelease(e.ServingRelease, b.revision) {
		return fail(errExpansionHeld)
	}
	// Activation already corroborated the sealed, immutable origin. Confirm
	// current backing, actual node and UID-bound veto on every control sample.
	if err := b.refreshVoter(ctx, &e, completion, b.db, clusterbootstrap.ObserveVoters); err != nil {
		return fail(err)
	}
	get := initialKubeReader(ctx, b.k)
	m, err := b.singleton(ctx, get, &e)
	if err != nil || m.address != address {
		return fail(err)
	}
	e.Database.Timeline = timeline
	e.ExpectedOwner = e.CurrentOwner
	// An expired predecessor can still identify the pending operation. A
	// successor can reach only conditional lease acquisition. The operative
	// resume path separately requires its own holder and fresh generation.
	if e.CurrentOwner.Holder != b.holder && e.LeaseUntil.After(time.Now()) {
		return fail(errExpansionHeld)
	}
	// The calling controller also checks its own selected rollout and
	// pinned runtime digest. Initial and later revisions stay separate.
	e.ReleaseVerified = e.ServingRelease == a.Release && b.revision == a.Seed.SourceSHA
	if !e.ReleaseVerified {
		if _, err = b.pins.images(ctx, e.ServingRelease, b.revision); err != nil {
			return fail(err)
		}
		e.ReleaseVerified = true
	}
	// With no operation to recover, the lease CAS depends on the verified
	// controller, current membership, storage, primary, veto and tenure.
	// Do not scan the application fleet twice per tick. This partial view
	// has no serving proof and must never publish a transaction sample.
	if leaseOnly && op.ID == "" {
		if ctx.Err() != nil || !time.Now().Before(e.ValidUntil) {
			return fail(ctx.Err())
		}
		return e, []expansionMember{m}, nil
	}
	if err = b.workloads(ctx, get, &e); err != nil {
		// Renewal stays possible on a held application. Missing role evidence
		// never grants serving authority or proves completed maintenance.
		e.WorkloadsReady, e.EdgeReady = false, false
	}
	if op.ID != "" {
		e.RecoveryVerified = textInSet(op.CurrentStep, "preflight", "pre_change_snapshot")
		if !e.RecoveryVerified {
			runner := kubernetesClusterStepRunner{kube: b.k, namespace: "borealis", db: b.db}
			e.RecoveryVerified = runner.recheckRecoveryPoint(ctx, op) == nil
		}
	}
	if ctx.Err() != nil || !time.Now().Before(e.ValidUntil) {
		return fail(ctx.Err())
	}
	if e.CurrentOwner.Holder == b.holder && time.Now().Before(e.LeaseUntil) {
		g := expansionGate{quorum: f, sql: f, actor: controller, owner: e.CurrentOwner, until: e.ValidUntil, votes: e.Quorum, lease: true, sqlCommits: true}

		if e.LeaseUntil.Before(g.until) {
			g.until = e.LeaseUntil
		}
		g.primary = expansionPrimary{member: m.member, storage: a.Storage.VolumeUID, history: history, system: f.System, timeline: timeline}
		g.replicas[0] = expansionReplica{member: m.member, storage: a.Storage.VolumeUID, history: history, system: f.System, timeline: timeline, fencedOldPrimary: e.Fenced}
		g.addresses[0] = address
		b.sampled.Store(&coldPrimary{expansionGate: g, flush: flush})
	}
	return e, []expansionMember{m}, nil
}

// Reuse the native identity only for one uninterrupted controller tenure
// and operation. The live Node UID, boot, kube-system and closure epoch
// are rechecked by singleton. An expired lease can reach acquisition only.
type coldVoter struct {
	acquisition             bool
	completion, release     string
	step, target, targetSHA string
	owner                   operationOwner
	boot                    string
	until                   time.Time
}

func (v coldVoter) applies(o operationOwner, exp, now time.Time) bool {
	return v.owner == o && v.acquisition == !now.Before(exp) && vipScopeUUID(v.boot) && !exp.IsZero() && now.Before(v.until)
}

// Only the selected node's candidate window permits a staged manager
// manifest. After promotion the active manifest must corroborate the build.
func stagedVoterTarget(op clusterControllerOperation, node string) bool {
	step, ok := strings.CutPrefix(op.CurrentStep, "node:"+node+":")
	return ok && op.ID != "" && op.Kind == "engine_update" && op.State == "running" &&
		textInSet(step, "redeploy_revision", "inspect_candidate_health", "minimum_candidate_soak", "promote_candidate")
}

// Serialize refreshes from renewal and admission. A sample taken without a
// current lease only supplies evidence for the conditional acquisition. A
// successful acquisition changes the generation and requires a new sample.
func (b *coldRuntime) refreshVoter(ctx context.Context, e *topologyEvidence, completion string, reader clusterAutomaticRecoveryReader, observe func(context.Context, clusterbootstrap.VoterRequest) (clusterbootstrap.VoterObservation, error)) error {
	b.refresh.Lock()
	defer b.refresh.Unlock()
	a, p := b.a, b.controller
	if reader == nil || b.k == nil || observe == nil || p.member != a.Member || p.deploymentUID != a.Deployment || !clusterControllerSHARegex.MatchString(b.revision) {
		return errBootstrapPassive
	}
	op := &e.Operation
	owner, exp, err := currentTenure(ctx, reader, a.Origin, nil, op)
	now := time.Now()
	if err != nil || owner.ID != e.Operation.ID || owner.Attempt != e.Operation.Attempt || owner.Holder != b.holder && now.Before(exp) {
		b.voter.Store(nil)
		return errors.Join(errBootstrapPassive, err)
	}
	if now.Before(exp) && exp.Before(e.ValidUntil) {
		e.ValidUntil = exp
	}
	if v := b.voter.Load(); v != nil && !v.acquisition && v.completion == completion && v.release == e.ServingRelease &&
		v.step == op.CurrentStep && v.target == op.TargetRelease && v.targetSHA == op.TargetSHA && v.applies(owner, exp, now) && v.until.Sub(now) > clusterControllerLeaseRenewInterval {
		e.CurrentOwner, e.LeaseUntil = owner, exp
		return ctx.Err()
	}
	b.voter.Store(nil)
	ctx, cancel := context.WithTimeout(ctx, clusterControllerLeaseRenewInterval)
	defer cancel()
	deadline, _ := ctx.Deadline()
	container, rs, err := p.callerIdentity(ctx, b.k, b.holder, b.revision, true)
	if err != nil {
		return err
	}
	q := clusterbootstrap.VoterRequest{
		InitialRequest: clusterbootstrap.InitialRequest{Revision: b.revision, Action: clusterbootstrap.ObserveInitial, Nonce: newClusterUUID(), Binding: initialDigest(a.initialIntent), Node: p.member.Name, Deployment: p.deploymentUID, Container: container, ControllerPod: p.podUID, Holder: b.holder, Expires: deadline.UnixMilli()},
		Installation:   a.Seed.ClusterID, Namespace: a.Namespace, NodeUID: p.member.UID, ReplicaSet: rs, Completion: completion, Release: e.ServingRelease, Address: p.member.Address,
		Operation: owner.ID, Owner: owner.Holder, Attempt: owner.Attempt, Generation: owner.Generation, LeaseUntil: exp.UnixMilli(), Acquisition: !now.Before(exp),
	}
	if stagedVoterTarget(*op, a.Member.NodeID) {
		if b.db == nil {
			return errBootstrapPassive
		}
		u := privateUpdate{writer: expansionWriter{origin: a.Origin}, startup: &initialControllerStartup{pendingDB: b.db}}
		if _, err := u.read(ctx); err != nil || u.node != a.Member.NodeID || !u.matches(*op) || u.state != op.State ||
			u.source.SHA != e.State.BaselineSHA || u.source.Release != e.State.BaselineRelease {
			return errors.Join(errBootstrapPassive, err)
		}
		q.TargetRelease, q.TargetSHA = u.release, u.sha
	}
	if !q.Valid(time.Now()) {
		return errBootstrapPassive
	}
	ans, err := observe(ctx, q)
	r := ans.Roster
	if err != nil || !vipScopeUUID(ans.Boot) || !r.Voting || r.LocalID != a.Member.VoterID || len(r.Members) != 1 ||
		r.Members[0] != (clusterbootstrap.K3sEtcdMember{ID: a.Member.VoterID, Name: a.VoterName, Address: p.member.Address}) {
		return errors.Join(errBootstrapPassive, err)
	}
	// A delayed reply cannot cross a takeover, renewal from expiry or change
	// of operation. An ordinary same-tenure renewal never extends the sample.
	current, lease, err := currentTenure(ctx, reader, a.Origin, nil, op)
	if err != nil || ctx.Err() != nil || owner != current || lease.Before(exp) || q.Acquisition && !lease.Equal(exp) || !q.Valid(time.Now()) {
		return errors.Join(errBootstrapPassive, err)
	}
	until := now.Add(clusterControllerLeaseTTL)
	if q.Acquisition {
		until = deadline
	}
	b.voter.Store(&coldVoter{acquisition: q.Acquisition, completion: completion, release: e.ServingRelease, step: op.CurrentStep, target: op.TargetRelease, targetSHA: op.TargetSHA, owner: owner, boot: ans.Boot, until: until})
	e.CurrentOwner, e.LeaseUntil = current, lease
	return nil
}
