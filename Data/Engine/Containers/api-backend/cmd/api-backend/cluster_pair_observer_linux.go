package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Existing operations and previously admitted membership must remain
// observable on cold startup. Do not advertise fresh pair enqueue until
// the approved VIP transition and scoped inspection workers are available.
// selectProof retains its checkpoint reader only for an identified pair.
func (b *coldRuntime) recoveryWriter() (expansionWriter, error) {
	w, err := (protectedExpansionEvidence{gate: b.locked, proof: b.pairProof, witness: b.pairCheckpoint}).writer(b.k, b.a.Origin)
	w.witness = nil
	return w, err
}

// The SQL tenure event supplies the generation. An operation id from the
// caller cannot turn an unrelated lease into admission authority. Historical
// selection recovers the witness only, without activating the old operation.
func (b *coldRuntime) pairProof(ctx context.Context, id string, attempt int64) (expansionProof, error) {
	f := b.a.Origin
	if b.db == nil || !vipScopeUUID(id) || attempt < 1 || id == f.Operation {
		return expansionProof{}, errExpansionHeld
	}
	o, until, err := readTenure(ctx, b.db, f)
	if err != nil || o.Holder != b.holder || !time.Now().Before(until) || o.Generation <= 0 {
		return expansionProof{}, errors.Join(errExpansionHeld, err)
	}
	if o.ID == "" && o.Attempt == 0 {
		var admitted bool
		err = b.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM engine.cluster_state s JOIN engine.cluster_operations o
   ON o.id=s.config_json::jsonb->>'current_admission_operation_id'
   WHERE s.id=1 AND s.cluster_id=$1 AND s.active_operation_id IS NULL AND s.active_size=3 AND s.desired_size=3
   AND o.id=$2 AND o.attempt=$3 AND o.kind='ssh_onboarding' AND o.state='succeeded' AND o.current_step='complete'
   AND o.finished_at IS NOT NULL AND coalesce(o.error_text,'')='')`, f.Installation, id, attempt).Scan(&admitted)
		if err != nil || !admitted {
			return expansionProof{}, errors.Join(errExpansionHeld, err)
		}
		o.ID, o.Attempt = id, attempt
	}
	if o.ID != id || o.Attempt != attempt || ctx.Err() != nil || !time.Now().Before(until) {
		return expansionProof{}, errExpansionHeld
	}
	return expansionProof{operation: o, system: f.System, uid: f.Database}, nil
}

// The generic backup proof binds a receipt to its current backing. Expansion
// additionally needs the sealed singleton's exact database and source volume.
// An onboarding phase name is never evidence that this checkpoint exists.
func (b *coldRuntime) checkRecovery(ctx context.Context, op clusterControllerOperation) error {
	if op.Kind == "ssh_onboarding" {
		a, f := b.a, b.a.Origin
		if b.db == nil || !vipScopeUUID(op.ID) || op.Attempt < 1 {
			return errExpansionHeld
		}
		// Bind the historical request to the original approver, never to
		// the current controller. A successor may verify but cannot reissue.
		var approved clusterSSHPreparationAuthorization
		if json.Unmarshal([]byte(expansionWire(op.Payload["ssh_preparation_authorization"])), &approved) != nil ||
			approved.Version != 2 || len(approved.Targets) != 2 || approved.OperationID != op.ID || approved.Attempt != op.Attempt {
			return errExpansionHeld
		}
		source := clusterSSHSourceCohort{ClusterID: f.Installation, Members: []clusterSSHSourceMember{{NodeID: a.Member.NodeID, NodeUID: a.Member.UID}}}
		confirmation, err := parseClusterSSHPreparationConfirmation([]byte(expansionWire(op.Payload["ssh_preparation_confirmation"])), approved, source)
		if err != nil || !sourceJSONEqual(op.Payload["ssh_preparation_request"], op.Payload["ssh_preparation_confirmation"]) {
			return errExpansionHeld
		}
		backup, err := readPairBackup(ctx, b.db, f.Installation, op.ID, op.Attempt)
		if err != nil || !backup.matches(nestedMap(op.Payload, snapshotReceiptKey), f, a.Storage, confirmation, approved.ControllerHolder) {
			return errors.Join(errExpansionHeld, err)
		}
		return b.checkPairBacking(ctx, op, backup.Request)
	} else if op.Kind == "engine_update" && textInSet(op.CurrentStep, "preflight", "pre_change_snapshot") {
		return nil
	}
	runner := kubernetesClusterStepRunner{kube: b.k, namespace: "borealis", db: b.db}
	return runner.recheckRecoveryPoint(ctx, op)
}

func (b *coldRuntime) checkPairBacking(ctx context.Context, op clusterControllerOperation, request string) error {
	receipt := nestedMap(op.Payload, snapshotReceiptKey)
	if !validClusterSSHPreparationDigest(request) || !sourceJSONEqual(receipt["attempt"], op.Attempt) || op.State != "running" ||
		!(clusterSSHPreparedAuthorityPhase(op.CurrentStep) || op.CurrentStep == clusterActivateMemberBoot) ||
		!pairRecoverySource(b.a.Storage, b.a.Origin, b.a.Member.NodeID, receipt) {
		return errExpansionHeld
	}
	runner := kubernetesClusterStepRunner{kube: b.k, namespace: "borealis", db: b.db}
	name := clusterActionJobName(op.ID, fmt.Sprintf("attempt:%d:snapshot", op.Attempt))
	backup, err := runner.backingObject(ctx, recoveryBackups+name)
	if err != nil || expansionAnnotation(backup, pairSnapshotAnnotation) != request {
		return errors.Join(errExpansionHeld, err)
	}
	_, err = runner.proveRecoveryPoint(ctx, op, backup, nil, nil, receipt)
	return err
}

// checkpointRead already locked the approved operation and verified the
// committed SQL drain on this connection. Require independent backing evidence
// from the same bounded recovery window and the still-closed projection.
func (b *coldRuntime) pairCheckpoint(ctx context.Context, tx *sql.Tx, o expansionObservation) (expansionRead, error) {
	s := b.sampled.Load()
	g, f := o.gate, b.a.Origin
	closed, ok := readExpansionClosure(o.cluster, o.database, f)
	db, bound := expansionTarget(o.database, f, true)
	if tx == nil || s == nil || !s.recovery || s.owner != g.owner || s.primary != g.primary || s.addresses != g.addresses ||
		!time.Now().Before(s.until) || !bound || !ok || closed != f.transition(g.owner.ID, true) || !g.drained ||
		g.owner.Holder != b.holder || !g.votes || !g.lease || !g.sqlCommits || !time.Now().Before(g.until) {
		return expansionRead{}, errExpansionHeld
	}
	var end sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT pg_catalog.pg_current_wal_flush_lsn()::text
 WHERE NOT pg_catalog.pg_is_in_recovery() AND NOT EXISTS(SELECT FROM pg_catalog.pg_stat_replication)
 AND current_setting('synchronous_standby_names')='' AND current_setting('synchronous_commit')='on'`).Scan(&end)
	replay, valid := recoveryDatabaseWAL(end)
	if err != nil || !valid || b.sampled.Load() != s || ctx.Err() != nil || !time.Now().Before(s.until) {
		return expansionRead{}, errors.Join(errExpansionHeld, err)
	}
	return expansionRead{owner: g.owner, uid: db.UID, version: db.Revision, primary: g.primary.member, system: g.primary.system, timeline: g.primary.timeline,
		replay: replay, instances: 1, closed: true, drained: true, backup: true, quorum: true, authority: true, sqlAvailable: true}, nil
}

// The prepared addresses constrain the local supervisor query. They do not
// assert the current voters. Every answer must match the inspected voter IDs,
// names and addresses as well as the independently read live Nodes. Joining
// targets do not become SQL members until membership_admitted has committed.
func (b *coldRuntime) preparedVoters(ctx context.Context, e *topologyEvidence, payload string) ([]clusterSSHSourceMember, error) {
	a, op := b.a, e.Operation
	q, err := readClusterSSHExpansionSource(ctx, b.db, a.Origin, op.ID)
	if err != nil {
		return nil, err
	}
	auth, err := parseClusterSSHPreparedAuthority(payload, clusterBaselineExpected(e.State.BaselineRelease, e.State.BaselineSHA), q, op, preparedExecutor(payload))
	if err != nil || auth.authorization.Version != 2 || len(auth.proof.Source.Members) != 1 || len(auth.receipt.Targets) != 2 ||
		auth.proof.Source.KubeSystemUID != a.Namespace || auth.version != clusterbootstrap.K3sPins().Version || op.Payload["require_member_boot"] != true {
		return nil, errors.Join(errBootstrapPassive, err)
	}
	nodes, _, err := readClusterSSHPreparedMembershipNodesForPhase(ctx, func(ctx context.Context, path string, out any) error {
		return b.k.clusterSSHPrivateJSON(ctx, http.MethodGet, path, nil, out)
	}, auth, op.CurrentStep)
	if err != nil {
		return nil, err
	}
	expected := map[string]uint64{a.VoterName: a.Member.VoterID}
	for _, t := range auth.receipt.Targets {
		if t.Prejoin == nil {
			return nil, errBootstrapPassive
		}
		r := t.Prejoin.Receipt
		expected[r.MemberName] = r.MemberID
	}
	if len(expected) != 3 || len(nodes) != 3 {
		return nil, errBootstrapPassive
	}
	placements := make([]clusterSSHSourceMember, 0, 3)
	for _, v := range nodes {
		n := v.Node
		m := clusterSSHSourceMember{Name: n.Hostname, NodeUID: n.NodeUID, Address: n.Address, MachineID: n.MachineID, BootID: n.BootID}
		id := expected[v.MemberName]
		if id == 0 || !n.Ready {
			return nil, errBootstrapPassive
		}
		delete(expected, v.MemberName)
		if v.MemberName == a.VoterName {
			m.NodeID = a.Member.NodeID
			if m.Name != a.Member.Name || m.NodeUID != a.Member.UID || m.Address != a.Member.Address || m.MachineID != a.Member.MachineID {
				return nil, errBootstrapPassive
			}
		}
		e.Voters = append(e.Voters, clusterbootstrap.K3sEtcdMember{Name: v.MemberName, Address: n.Address, ID: id})
		placements = append(placements, m)
	}
	slices.SortFunc(e.Voters, func(i, j clusterbootstrap.K3sEtcdMember) int { return strings.Compare(i.Address, j.Address) })
	return placements, ctx.Err()
}

// The expansion source is the original writable singleton. Its initialized
// storage and timeline must survive the combined request. A promoted timeline
// needs an independently observed history and old-writer exclusion. This
// provider cannot infer either from a larger timeline or a CNPG role label.
func (b *coldRuntime) observePair(ctx context.Context, e *topologyEvidence, peers []clusterSSHSourceMember, address, policy string, point uint64, sample *coldPrimary) ([]expansionMember, error) {
	a, f := b.a, b.a.Origin
	get := initialKubeReader(ctx, b.k)
	v := b.voter.Load()
	if v == nil || v.joining != nil || len(peers) != 3 || !slices.Equal(v.roster, e.Voters) || !v.applies(e.CurrentOwner, e.LeaseUntil, time.Now()) {
		return nil, errBootstrapPassive
	}
	var source, local clusterSSHSourceMember
	for _, n := range peers {
		if n.NodeID == b.controller.member.NodeID {
			local = n
		}
		if n.NodeID == a.Member.NodeID {
			source = n
		}
	}
	if local.BootID != v.boot || v.joined != e.joined {
		b.voter.CompareAndSwap(v, nil)
		return nil, errBootstrapPassive
	}
	if v.until.Before(e.ValidUntil) {
		e.ValidUntil = v.until
	}
	ns, err := get("/api/v1/namespaces/kube-system")
	id, ok := clusterSSHStorageMetadata(ns, "v1", "Namespace", "")
	if err != nil || !ok || id.Name != "kube-system" || id.UID != a.Namespace {
		return nil, errors.Join(errBootstrapPassive, err)
	}
	db, err := get(clusterSSHStoragePostgresPath)
	if err != nil {
		return nil, err
	}
	cr, err := get(expansionProjection)
	if err != nil {
		return nil, err
	}
	closure, ok := readExpansionClosure(cr, db, f)
	ann, _, err := a.projectionIdentity(cr)
	pair := e.Operation.ID
	if pair == "" {
		pair = sample.admission
	}
	base, cycle := f.cycle(pair, closure)
	if err != nil || !ok || !cycle || ann[initialCompletionKey] != initialDigest([]any{a, v.completion}) {
		return nil, errExpansionHeld
	}
	sample.quorum = closure
	sample.drained = sample.sql == base.transition(pair, true) || sample.sql == base.transition(pair, false)
	if sample.admission != "" && (closure != base.transition(pair, false) || sample.sql != closure) {
		return nil, errExpansionHeld
	}
	status := nestedMap(db, "status")
	primary := cleanText(status["currentPrimary"])
	if !clusterSSHStorageInstanceRE.MatchString(primary) || status["targetPrimary"] != primary || status["systemID"] != strconv.FormatUint(f.System, 10) {
		return nil, errExpansionHeld
	}
	if sample.admission == "" {
		// The other two prepared K3s voters are still pending SQL admission.
		e.Enrolled = []topologyMember{a.Member}
		e.Nodes = []clusterSSHSourceMember{source}
		e.Voters = []clusterbootstrap.K3sEtcdMember{e.SourceVoter}
	}
	e.KubeSystemUID, e.ProjectionUID, e.ProjectedGeneration = a.Namespace, f.Projection, a.Seed.Generation
	e.Projection = observationPresent
	e.Database = databaseAuthority{ClusterUID: f.Database, SystemID: f.System, PrimaryNodeID: a.Member.NodeID, ReadyNodes: []string{a.Member.NodeID}}
	e.DatabaseSystemID = f.System
	e.Quorum = true
	sample.primary = expansionPrimary{member: primary, storage: a.Storage.VolumeUID, system: f.System, timeline: 1, history: "00000001"}
	sample.addresses[0] = address
	sample.replicas[0] = expansionReplica{member: primary, storage: a.Storage.VolumeUID, system: f.System, timeline: 1, history: "00000001", replay: point, fencedOldPrimary: true}
	if sourceJSONEqual(nestedMap(db, "spec")["instances"], 1) {
		d, ip, err := (initialNativePlan{kube: b.k}).firstPlacement(ctx, db, a.Member)
		if err != nil || d != a.Storage || ip != address || !recoveryApplicationIP(ip) || policy != "" || base != f || (!closure.Closed && closure != f) {
			return nil, errors.Join(errExpansionHeld, err)
		}
		e.Fenced = true
		return []expansionMember{{a.Member.NodeID, primary, address}}, nil
	}
	if !sample.drained || !managedFailoverQuorum(db) || !sourceJSONEqual(status["instances"], 3) {
		return nil, errExpansionHeld
	}
	members, err := b.expandedPlacements(ctx, get, db, peers, sample)
	if err != nil {
		return nil, err
	}
	e.Fenced = true
	if e.CurrentOwner.Holder == b.holder && time.Now().Before(e.LeaseUntil) {
		if err := b.observeDurability(ctx, e, cr, db, sample, policy, point, base); err != nil {
			b.discardRenewal()
			// Unfinished policy publication or a lost policy reply must
			// remain observable. Never infer a completed expansion.
			sample.protected = false
		}
	}
	if sample.admission != "" && sample.protected {
		e.Database.Synchronous = true
		for _, member := range members[1:] {
			if member.member != sample.unavailable {
				e.Database.ReadyNodes = append(e.Database.ReadyNodes, member.nodeID)
			}
		}
	}
	return members, ctx.Err()
}

func (b *coldRuntime) expandedPlacements(ctx context.Context, get initialGet, db map[string]any, peers []clusterSSHSourceMember, sample *coldPrimary) ([]expansionMember, error) {
	a, f := b.a, b.a.Origin
	read := func(path string) map[string]any {
		obj, err := get(path)
		if err != nil {
			return nil
		}
		return obj
	}
	pods, ok := clusterSSHStorageList(read(clusterSSHStoragePodsPath), "Pod", "borealis", 128)
	if !ok {
		return nil, errExpansionHeld
	}
	pods = slices.DeleteFunc(pods, initialCompletedPod)
	runtime, why := observePostgresPlacements(clusterSSHSourceCohort{Members: peers}, db, pods, true, sample.admission != "" && sample.pairStep == "")
	if why != "" || runtime.Owner.UID != f.Database || runtime.Claims[sample.primary.member] != a.Member.Name {
		return nil, errExpansionHeld
	}
	// Sort by role once to keep the primary at slot zero. A new IP, PVC,
	// placement or Pod must be observed independently on each refresh.
	slices.SortFunc(pods, func(x, y map[string]any) int {
		return strings.Compare(clusterSSHStorageText(nestedMap(x, "metadata"), "name"), clusterSSHStorageText(nestedMap(y, "metadata"), "name"))
	})
	members := make([]expansionMember, 3)
	next := 1
	seen := map[string]bool{}
	for _, pod := range pods {
		name := clusterSSHStorageText(nestedMap(pod, "metadata"), "name")
		ip := clusterSSHStorageText(nestedMap(pod, "status"), "podIP")
		var m topologyMember
		for _, peer := range peers {
			if peer.Name == runtime.Claims[name] {
				m.Name, m.NodeID = peer.Name, peer.NodeID
			}
		}
		d, err := verifiedLocalPlacement(ctx, read, runtime, m, name, f.System)
		if err != nil || !recoveryApplicationIP(ip) {
			return nil, errors.Join(errExpansionHeld, err)
		}
		for _, key := range []string{runtime.PodUIDs[name], d.ClaimUID, d.PVUID, d.VolumeUID, ip} {
			if key == "" || seen[key] {
				return nil, errExpansionHeld
			}
			seen[key] = true
		}
		slot := 0
		if name == sample.primary.member {
			if d != a.Storage || ip != sample.addresses[0] {
				return nil, errExpansionHeld
			}
		} else {
			slot = next
			next++
			if slot >= 3 {
				return nil, errExpansionHeld
			}
			sample.addresses[slot] = ip
			sample.replicas[slot] = expansionReplica{member: name, storage: d.VolumeUID}
		}
		members[slot] = expansionMember{m.NodeID, name, ip}
	}
	if next != 3 || members[0].nodeID != a.Member.NodeID {
		return nil, errExpansionHeld
	}
	sample.unavailable = runtime.unavailable
	return members, ctx.Err()
}

// Derive coverage from physical sender positions, never from the number of
// replicas or from a role label. Streaming from the unchanged original primary
// on its genesis timeline is the only supported source here.
func (s *coldPrimary) bindReplay(w expansionWriter, o expansionObservation, policy string, senders []expansionSender) bool {
	m, ok := w.walReceipt(o.database, "protect replicas")
	if !ok || m.WAL.History != "00000001" || m.WAL.Timeline != 1 || m.WAL.Primary != s.primary.member || m.WAL.Storage != s.primary.storage ||
		s.primary.timeline != 1 || s.primary.history != m.WAL.History || s.primary.system != w.origin.System || s.replicas[0].replay < m.WAL.Flush {
		return false
	}
	if s.unavailable == "" {
		if !alignedExpansionSenders(s.expansionGate, expansionSQL{address: s.addresses[0], policy: policy}, senders, m.WAL.Flush) {
			return false
		}
	} else {
		eligible, ok := publishedExpansionStandbys(o.database, o.publication, w.origin, s.primary.member, 2)
		if !ok || eligible[s.unavailable] || s.admission != m.Owner.ID || s.admittedAttempt != m.Owner.Attempt || s.pairStep != "" {
			return false
		}
		assigned, ready := map[string]string{}, map[string]string{}
		for i := 1; i < len(s.replicas); i++ {
			name := s.replicas[i].member
			assigned[name] = s.addresses[i]
			if name != s.unavailable {
				ready[name] = s.addresses[i]
			}
		}
		if len(assigned) != 2 || len(ready) != 1 || !synchronousExpansion(policy, s.primary.member, eligible, assigned, ready, senders, m.WAL.Flush, 0) {
			return false
		}
	}
	p := w.acknowledged(m.WAL, m.Target.Revision)
	s.replicas[0].acknowledged = p.marker
	for i := 1; i < len(s.replicas); i++ {
		r := &s.replicas[i]
		if r.member == s.unavailable {
			*r = expansionReplica{member: r.member, storage: r.storage}
			continue
		}
		var replay uint64
		for _, sender := range senders {
			if sender.name == r.member && sender.address == s.addresses[i] {
				replay, _ = recoveryDatabaseWAL(sender.replay)
			}
		}
		if replay < m.WAL.Flush {
			return false
		}
		r.timeline, r.history, r.system = s.primary.timeline, s.primary.history, s.primary.system
		r.replay, r.acknowledged, r.fencedOldPrimary = replay, p.marker, true
	}
	return true
}

func (b *coldRuntime) discardRenewal() {
	// A new identity invalidates even an in-flight first acknowledgement
	// whose expected predecessor was nil.
	b.canary.Store(&renewalCanary{})
}

func (b *coldRuntime) observeDurability(ctx context.Context, e *topologyEvidence, cr, db map[string]any, s *coldPrimary, policy string, point uint64, base expansionFence) error {
	f, owner := b.a.Origin, e.CurrentOwner
	history := owner
	if history.ID == "" {
		history.ID, history.Attempt = s.admission, s.admittedAttempt
	}
	w := expansionWriter{origin: f, proof: expansionProof{operation: history, uid: f.Database, system: f.System}}
	o := expansionObservation{cluster: cr, database: db}
	w.readPolicyWAL(o)
	if w.proof.flush == 0 {
		return errExpansionHeld
	}
	quorum, err := initialKubeReader(ctx, b.k)(expansionPublicationPath)
	o.publication = quorum
	if err != nil || s.unavailable == "" && !expansionPublication(db, quorum, f, s.primary.member, s.replicas) {
		return errExpansionHeld
	}
	tx, err := b.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	row, err := readExpansionSQLOptions(ctx, tx, f, s.primary, owner.Holder, sql.TxOptions{ReadOnly: true})
	if err != nil || row.policy != policy || row.receipt != expansionWire(s.sql) || row.address != s.addresses[0] || row.expires != e.LeaseUntil.Unix() {
		return errExpansionHeld
	}
	senders, err := readExpansionSenders(ctx, tx)
	if err != nil || !s.bindReplay(w, o, policy, senders) {
		return errExpansionHeld
	}
	o.gate = s.expansionGate
	if !w.verifyWAL(ctx, tx, o, true) {
		return errExpansionHeld
	}
	s.protected = true
	proof := renewalProof{unavailable: s.unavailable, owner: owner, lineup: s.lineup(), addresses: s.addresses, fence: base.transition(history.ID, true), policy: policy, stamp: expansionAnnotation(db, expansionReceiptKey)}
	e.renewal = &renewalCanary{renewalProof: proof, drain: s.sql, until: e.LeaseUntil, record: &b.canary}
	s.bindRenewal(e, cr, point)
	return ctx.Err()
}

// A saved horizon may still be ahead of replay. Only a positive readback
// can support a passive restart before the application fleet becomes Ready.
func (s *coldPrimary) bindRenewal(e *topologyEvidence, cr map[string]any, point uint64) {
	proof := e.renewal
	if until := proof.replayedUntil(e.ObservedAt, point, s.replicas); !until.IsZero() {
		if until.Before(e.ValidUntil) {
			e.ValidUntil = until
		}
		s.canary, s.canaryFence = proof.lineup, proof.fence
		proof.probeReady = s.admission != "" && s.pairStep == "" && e.runtimeAccess(cr) != ""
	}
}

// Restore the admitted roster from the original approval and committed Node
// IDs. Present Node objects and a fresh native voter challenge must agree.
// A previous successful admission can never supply the current SQL tenure.
func (b *coldRuntime) admittedVoters(ctx context.Context, e *topologyEvidence, s *coldPrimary) ([]clusterSSHSourceMember, error) {
	var payload, details string
	var members []byte
	a := b.a
	err := b.db.QueryRowContext(ctx, `SELECT o.attempt,o.payload_json,
 (SELECT CASE WHEN octet_length(r.details_json)<=16384 THEN r.details_json END FROM engine.cluster_operation_events r
 WHERE r.operation_id=o.id AND r.cluster_id=t.cluster_id AND r.event_type='membership_admitted'),
 (SELECT jsonb_object_agg(n.id,jsonb_build_array(n.node_name,n.management_ip)) FROM engine.cluster_nodes n
 WHERE n.membership_state='Active' AND n.application_state='active' AND coalesce(n.drain_reason,'')=''
 AND n.release_tag=t.baseline_release AND n.release_sha=t.baseline_sha)
 FROM engine.cluster_state t JOIN engine.cluster_operations o ON o.id=$2
 WHERE t.id=1 AND t.cluster_id=$1 AND t.enabled=1 AND t.active_size=3 AND t.desired_size=3
 AND o.kind='ssh_onboarding' AND octet_length(o.payload_json)<=262144 AND o.payload_json::jsonb->'require_member_boot'='true'::jsonb
 AND coalesce(o.error_text,'')='' AND
 ((t.active_operation_id=o.id AND o.current_step='activate_member_boot' AND o.state='running' AND o.finished_at IS NULL) OR
 (t.active_operation_id IS NULL AND t.config_json::jsonb->>'current_admission_operation_id'=o.id
 AND o.state='succeeded' AND o.current_step='complete' AND o.finished_at IS NOT NULL))`, a.Origin.Installation, s.admission).Scan(&s.admittedAttempt, &payload, &details, &members)
	var enrolled map[string][]string
	if err != nil || json.Unmarshal(members, &enrolled) != nil || len(enrolled) != 3 || e.Operation.ID != "" && e.Operation.Attempt != s.admittedAttempt {
		return nil, errors.Join(errBootstrapPassive, err)
	}
	receipt, inspection, prepared, ok := admissionEvidence(a.Origin, a.Namespace, s.admission, s.admittedAttempt, payload, details)
	if !ok {
		return nil, errExpansionHeld
	}
	nodes, err := initialKubeReader(ctx, b.k)("/api/v1/nodes?limit=4")
	live, ok := clusterSSHTypedListItems(nodes, "v1", "Node", 4)
	if err != nil || !ok || len(live) != 3 {
		return nil, errors.Join(errBootstrapPassive, err)
	}
	var peers []clusterSSHSourceMember
	for _, r := range receipt.Members {
		n := enrolled[r.NodeID]
		if len(n) != 2 || n[0] != r.NodeName {
			return nil, errExpansionHeld
		}
		m := a.Member
		vote := e.SourceVoter
		if r.TargetID == "" {
			x := inspection.Source.Members[0]
			if x.NodeID != m.NodeID || x.NodeUID != m.UID || x.Name != m.Name || x.Address != m.Address || x.MachineID != m.MachineID {
				return nil, errExpansionHeld
			}
		} else {
			m = topologyMember{}
			for _, t := range prepared.Targets {
				if t.TargetID == r.TargetID && t.Prejoin != nil {
					x := t.Prejoin.Receipt
					if r.NodeID == b.controller.member.NodeID {
						j, err := x.VoterPreparation(t.Prejoin.Expected)
						if err != nil || t.Prejoin.Expected.KubeSystemUID != a.Namespace || j.Admission != s.admission || j.Attempt != s.admittedAttempt || e.Operation.ID != "" ||
							t.Prejoin.Expected.Source.Release != e.ServingRelease || t.Prejoin.Expected.Source.SourceSHA != e.ServingSHA {
							return nil, errExpansionHeld
						}
						e.joined = j
					}
					m = topologyMember{NodeID: r.NodeID, UID: x.Node.NodeUID, Name: x.Node.Hostname, Address: x.Node.Address, MachineID: x.Node.MachineID, VoterID: x.MemberID}
					vote = clusterbootstrap.K3sEtcdMember{ID: m.VoterID, Name: x.MemberName, Address: m.Address}
				}
			}
			if vote.Name != r.MemberName {
				return nil, errExpansionHeld
			}
		}
		if r.NodeID != m.NodeID || m.Address != n[1] || m.UID != r.NodeUID || m.Name != r.NodeName {
			return nil, errExpansionHeld
		}
		for _, obj := range live {
			id, ok := clusterSSHStorageMetadata(obj, "v1", "Node", "")
			if !ok || id.UID != m.UID || id.Name != m.Name {
				continue
			}
			boot, ok := voterNodeIdentity(obj, m, vote.Name)
			if !ok || boot == "" && (s.pairStep != "" || m.NodeID == b.controller.member.NodeID) || nestedMap(nestedMap(obj, "status"), "nodeInfo")["kubeletVersion"] != clusterbootstrap.K3sPins().Version {
				return nil, errExpansionHeld
			}
			peer := clusterSSHSourceMember{NodeID: m.NodeID, Name: m.Name, NodeUID: m.UID, MachineID: m.MachineID, Address: m.Address, BootID: boot}
			peers = append(peers, peer)
			if boot != "" {
				e.Nodes = append(e.Nodes, peer)
			}
			e.Enrolled = append(e.Enrolled, m)
			e.Voters = append(e.Voters, vote)
			break
		}
	}
	e.KubeSystemUID = a.Namespace
	if len(e.Nodes) < 2 || len(pairRoster(*e)) != 3 {
		return nil, errExpansionHeld
	}
	slices.SortFunc(e.Voters, func(i, j clusterbootstrap.K3sEtcdMember) int { return strings.Compare(i.Address, j.Address) })
	return peers, ctx.Err()
}
