package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"sync/atomic"
	"time"
)

// A short-lived observation of the existing controller lease, not another
// lease issuer. There is no persistent local grant. Replacing the pointer
// invalidates concurrent refreshes, including one delayed across a close.
type expansionRuntime struct {
	latest  atomic.Pointer[expansionSample]
	passive atomic.Pointer[protectedLaunchProof]
}
type expansionSample struct {
	policyStamp             string
	historical              expansionProof // Immutable acknowledged data only. Never an execution grant.
	roster                  map[string]admittedVoter
	grant                   expansionGrant
	observed, until         time.Time
	address, policy, access string
	settlement, pairReady   bool
	continuity              string // Opaque continuity marker for process boundaries, never an authorization.
	size, renewal, expiry   int64
}
type expansionMember struct{ nodeID, member, address string }

func (r *expansionRuntime) revoke() { r.latest.Store(&expansionSample{until: time.Now()}) }

// Context never comes from JSON or from caller headers. It is introduced
// only around the fixed terminal queue, its scheduler leader and table check.
type terminalSettlement struct{}

func settlementContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, terminalSettlement{}, true)
}
func settlementOnly(ctx context.Context) bool                          { return ctx.Value(terminalSettlement{}) == true }
func (w expansionWriter) currentRuntimeGrant() (expansionGrant, error) { return w.observedGrant(false) }
func (w expansionWriter) observedGrant(terminal bool) (expansionGrant, error) {
	if w.runtime == nil {
		return expansionGrant{}, errExpansionHeld
	}
	return w.runtime.latest.Load().verifiedGrant(w.origin, terminal)
}

func (x *expansionSample) verifiedGrant(origin expansionFence, terminal bool) (expansionGrant, error) {
	if x != nil && (terminal || !x.settlement) && x.size > 0 && time.Now().Before(x.until) && !x.grant.fence.Closed &&
		x.grant.fence.Installation == origin.Installation && x.grant.fence.Database == origin.Database &&
		x.grant.fence.System == origin.System && x.grant.fence.Projection == origin.Projection {
		return x.grant, nil
	}
	return expansionGrant{}, errExpansionHeld
}

func (s expansionSample) matches(row expansionSQL) bool {
	g := s.grant
	// A warm cohort is not authority if SQL has moved on to another
	// admission, even when all three Pod addresses remain unchanged.
	return row.idle && row.active == s.size && row.desired == s.size && row.address == s.address && row.policy == s.policy &&
		(s.size != 3 || row.admission != "" && row.admission == g.fence.Operation) &&
		row.receipt == expansionWire(g.fence) && row.updated == s.renewal && row.expires == s.expiry && row.expires >= g.until.Unix() &&
		row.now.Before(g.until) && row.now.Before(s.until)
}

// Followers can briefly lag a normal SQL renewal. Only an uninterrupted
// singleton tenure can cover that interval. Test against the original grant
// deadlines without updating the cached observation or issuing authority.
func (s expansionSample) overlapsRenewal(row expansionSQL) bool {
	const ttl = int64(clusterControllerLeaseTTL / time.Second)
	if s.size != 1 || s.settlement || s.grant.owner.Generation < 1 || s.grant.owner.ID != "" || s.grant.owner.Attempt != 0 ||
		s.renewal <= 0 || s.expiry-s.renewal != ttl || row.updated <= s.renewal ||
		row.updated >= s.expiry || row.updated > row.now.Unix() || row.expires <= s.expiry ||
		row.expires-row.updated != ttl {
		return false
	}
	s.renewal, s.expiry = row.updated, row.expires
	return s.matches(row)
}

// A successful refresh can overlap an in-flight transaction. Preserve only
// its original deadline and only while all material evidence is continuous.
// No overlap, holder change or revocation can be bridged by a later sample.
func (s expansionSample) continues(old *expansionSample, now time.Time) bool {
	return old != nil && s.historical == old.historical && s.policyStamp == old.policyStamp && maps.Equal(s.roster, old.roster) && s.settlement == old.settlement && old.grant.scope != nil && now.Before(old.until) &&
		!s.observed.Before(old.observed) && s.grant.owner == old.grant.owner &&
		s.grant.fence == old.grant.fence && s.grant.lineup == old.grant.lineup &&
		s.size == old.size && s.access == old.access && s.address == old.address && s.policy == old.policy &&
		s.renewal >= old.renewal && s.renewal < old.expiry && s.expiry >= old.expiry
}

func (g expansionGrant) coversGrant(previous expansionGrant, now time.Time) bool {
	return g.scope != nil && g.scope == previous.scope && now.Before(g.until) && now.Before(previous.until) &&
		g.owner == previous.owner && g.fence == previous.fence && g.lineup == previous.lineup
}

// Caller holds the shared installation lock on this READ COMMITTED transaction.
// Use only SQL and the current in-process controller observation before and
// after work. The SQL receipt and lease rows stay locked until settlement.
func (w expansionWriter) runtimeCheck(ctx context.Context, tx *sql.Tx, grant expansionGrant) error {
	return w.runtimeCheckOptions(ctx, tx, grant, sql.TxOptions{})
}

func (w expansionWriter) runtimeCheckOptions(ctx context.Context, tx *sql.Tx, grant expansionGrant, opts sql.TxOptions) error {
	if w.runtime == nil {
		return errExpansionHeld
	}
	s := w.runtime.latest.Load()
	if s == nil || !s.grant.coversGrant(grant, time.Now()) {
		return errExpansionHeld
	}
	row, err := readExpansionSQLOptions(ctx, tx, w.origin, grant.lineup.primary, grant.owner.Holder, opts)
	matched := err == nil && s.matches(row)
	if err == nil && !matched && s.overlapsRenewal(row) {
		// The holder name can be reused after expiry. Require the latest
		// tenure event on this same transaction, including its generation.
		var owner operationOwner
		var expires time.Time
		owner, expires, err = readTenure(ctx, tx, w.origin)
		matched = err == nil && owner == grant.owner && expires.Unix() == row.expires
	}
	if !matched {
		// A restored SQL value cannot revive an observation already disproved.
		if err == nil || errors.Is(err, sql.ErrNoRows) {
			w.runtime.latest.CompareAndSwap(s, &expansionSample{until: time.Now()})
		}
		return errors.Join(errExpansionHeld, err)
	}
	if live, e := w.observedGrant(settlementOnly(ctx)); e != nil || !row.now.Before(grant.until) || !live.coversGrant(grant, time.Now()) {
		return errExpansionHeld
	}
	return nil
}

// A successor must see the original operation and both exact, applied request
// stamps. A completed SQL operation or an open veto alone is insufficient.
func (w expansionWriter) appliedExpansion(o expansionObservation) bool {
	for action, obj := range map[string]map[string]any{"open quorum": o.cluster, "protect replicas": o.database} {
		var m expansionMutation
		raw := expansionAnnotation(obj, expansionReceiptKey)
		if len(raw) > 4096 || json.Unmarshal([]byte(raw), &m) != nil || m.Action != action || !m.boundTo(w.origin) ||
			m.Owner.ID != w.proof.operation.ID || m.Owner.Attempt != w.proof.operation.Attempt || m.Owner.Attempt < 1 ||
			m.Owner.Holder == "" || m.Owner.Generation < 1 || m.Before == "" || m.outcome(obj) != "applied" {
			return false
		}
	}
	return true
}

// Short, bounded SQL reads of active work. A terminal work item can still
// carry an unresolved dispatch. Its status alone cannot release the drain.
// External and native receipts remain required in gate.settled.
var errOutstandingReceipts = errors.Join(errExpansionHeld, errors.New("existing worker receipts pending"))

func settledExpansionEffects(ctx context.Context, tx *sql.Tx, installation string) error {
	var settled, charged, dispatching bool
	err := tx.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT FROM engine.job_scheduler_workers WHERE claimed_count<>0), NOT EXISTS(SELECT FROM engine.cluster_onboarding_targets WHERE cluster_id=$1 AND
 (lease_holder<>'' OR lease_expires_at<>0 OR state='recovery_required'))
 AND COALESCE(bool_and(COALESCE(e.value->>'state','') IN ('prepared','dispatching','acknowledged')),true),
 COALESCE(bool_or(e.value->>'state'='dispatching'),false)
 FROM engine.job_scheduler_work_items w
 CROSS JOIN LATERAL jsonb_each(COALESCE(w.payload_json::jsonb->'executions','{}'::jsonb)) e`, installation).Scan(&charged, &settled, &dispatching)
	if err != nil || !settled {
		return errors.Join(errExpansionHeld, err)
	}
	// Retired and lost routes retain the same charges as current ones.
	rows, err := tx.QueryContext(ctx, `SELECT metadata_json FROM engine.job_scheduler_worker_routes ORDER BY worker_guid FOR SHARE NOWAIT`)
	if err != nil {
		return errors.Join(errExpansionHeld, err)
	}
	defer rows.Close()
	missing := false
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return errors.Join(errExpansionHeld, err)
		}
		if !schedulerAdmissionEmpty(raw) {
			fields, err := schedulerAdmissionMetadata(raw)
			if err != nil || !validWorkerChargeLedger(fields[schedulerWorkerAdmissionKey]) {
				return errExpansionHeld
			}
			missing = true
		}
	}
	if rows.Err() != nil {
		return rows.Err()
	}
	// A dispatch may lose its reply after the Worker charged an effect.
	// Only the exact terminal receipt can settle that execution. Never grant
	// new work or declare a drain while any dispatch remains unresolved.
	if missing && (!dispatching || charged) {
		return errOutstandingReceipts
	}
	if charged || dispatching {
		return errExpansionHeld
	}
	return nil
}

// Check every previous operation, including abandoned attempts. Only a later
// terminal observation of the identical target-specific intent settles it.
// The admission runner holds the exclusive installation lock when appending
// these events. It must still be able to reconcile a pending request.
func settledExpansionIntents(ctx context.Context, tx *sql.Tx, installation string) error {
	return checkExpansionIntents(ctx, tx, installation, "", "")
}

// Only the exact pending backup step can reconcile its own request. All
// other callers require the observed UID and committed recovery receipt.
func checkExpansionIntents(ctx context.Context, tx *sql.Tx, installation, reconciling, event string) error {
	var settled bool
	err := tx.QueryRowContext(ctx, `SELECT NOT EXISTS (
 SELECT FROM engine.cluster_operation_events p
 WHERE p.cluster_id=$1 AND p.event_type='expansion_mutation'
 AND (p.state NOT IN ('pending','applied','invalidated') OR (p.state='pending' AND NOT EXISTS (
   SELECT FROM engine.cluster_operation_events r
   WHERE r.operation_id=p.operation_id AND r.id>p.id AND r.cluster_id=p.cluster_id
   AND r.event_type=p.event_type AND r.state IN ('applied','invalidated')
   AND r.details_json::jsonb->>'intent'=NULLIF(p.details_json::jsonb->>'intent','')))))
 AND NOT EXISTS (
 SELECT FROM engine.cluster_operation_events p
 WHERE p.cluster_id=$1 AND p.event_type IN ('ssh_pair_backup','private_update_backup')
 AND (p.operation_id IS DISTINCT FROM NULLIF($2,'') OR p.event_type<>$3)
 AND p.state='pending' AND NOT EXISTS (
   SELECT FROM engine.cluster_operation_events r JOIN engine.cluster_operations o ON o.id=r.operation_id
   WHERE r.operation_id=p.operation_id AND r.id>p.id AND r.cluster_id=p.cluster_id
   AND r.event_type=p.event_type AND r.state='observed'
   AND r.details_json::jsonb->>'request'=NULLIF(p.details_json::jsonb->>'request','')
   AND o.payload_json::jsonb#>>'{verified_recovery_point,backup_uid}'=NULLIF(r.details_json::jsonb->>'backup_uid','')))`, installation, reconciling, event).Scan(&settled)
	if err != nil || !settled {
		return errors.Join(errExpansionHeld, err)
	}
	return nil
}

// Reconstruct only from durable effects under the existing operation ID and
// attempt. Settled membership, fresh authority and replication remain separate.
func (w expansionWriter) completedExpansion(ctx context.Context, tx *sql.Tx) error {
	var confirmed bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM engine.cluster_operations o
 JOIN engine.cluster_operation_events e ON e.operation_id=o.id
 WHERE o.id=$1 AND o.attempt=$2 AND o.kind='ssh_onboarding' AND o.state='succeeded' AND o.current_step='complete'
 AND o.finished_at IS NOT NULL AND COALESCE(o.error_text,'')='' AND e.cluster_id=$3
 AND e.event_type='operation_succeeded' AND e.state='succeeded' AND e.details_json::jsonb->>'step'=$4
 AND e.details_json::jsonb->>'attempt'=o.attempt::text)`, w.proof.operation.ID, w.proof.operation.Attempt, w.origin.Installation, clusterActivateMemberBoot).Scan(&confirmed)
	if err != nil || !confirmed {
		return errors.Join(errExpansionHeld, err)
	}
	return nil
}

// Called by the controller observation boundary, never an ordinary writer.
// Read the two targets and named publication once, then verify current policy,
// SQL receipt and ownership on the actual database. Any failed observation
// revokes the previous sample. A new observation can resume without a retry
// of either mutation or the original administrative operation.
func (w expansionWriter) refreshRuntime(ctx context.Context, db *sql.DB, e topologyEvidence, members []expansionMember) error {
	if w.runtime == nil {
		return errExpansionHeld
	}
	previous := w.runtime.latest.Load()
	defer func() { w.runtime.latest.CompareAndSwap(previous, &expansionSample{until: time.Now()}) }()
	if previous != nil && (e.ObservedAt.Before(previous.observed) || (previous.size == 0 && !e.ObservedAt.After(previous.until))) {
		return errExpansionHeld
	}
	ctx, cancel := context.WithTimeout(ctx, clusterControllerLeaseAcquireTimeout)
	defer cancel()
	var roster map[string]admittedVoter
	if w.selectProof != nil && e.State.DesiredSize == 3 {
		roster = pairRoster(e)
		if len(roster) != 3 {
			return errExpansionHeld
		}
		// Reuse only the acknowledged history across consecutive
		// observations of the same completed pair. Current authority,
		// publication and runtime placement are observed on every pass.
		id, _ := e.State.Config["current_admission_operation_id"].(string)
		if previous != nil && previous.size == 3 && maps.Equal(roster, previous.roster) && id != "" && previous.historical.operation.ID == id && time.Now().Before(previous.until) {
			w.proof = previous.historical
		} else {
			selected, err := w.recoveredPair(ctx, db, e)
			if err != nil {
				return err
			}
			w.proof = selected.proof
		}
	}
	tx, err := w.begin(ctx, db, false)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	o, err := w.observe(ctx, tx)
	if err != nil {
		return errors.Join(errExpansionHeld, err)
	}
	row, err := readExpansionSQL(ctx, tx, w.origin, o.gate.primary, e.CurrentOwner.Holder)
	if err != nil {
		return err
	}
	g := o.gate
	if !g.settled || g.pending != nil || g.current != nil {
		return errExpansionHeld
	}
	if err := settledExpansionIntents(ctx, tx, w.origin.Installation); err != nil {
		return err
	}
	senders, err := readExpansionSenders(ctx, tx)
	if err != nil {
		return err
	}
	var stamp string
	if e.State.DesiredSize == 3 {
		w.readPolicyWAL(o)
		stamp = expansionAnnotation(o.database, expansionReceiptKey)
	}
	sample, ok := w.runtimeSample(e, members, o, row, senders)
	if !ok {
		return errExpansionHeld
	}
	// Only the transfer boundary needs the historical dispatch census. New
	// work can remain in flight under the same independently verified owner.
	sample.historical, sample.policyStamp = w.proof, stamp
	sample.roster = roster
	// Inspection requires the shared VIP verified by runtimeSample.
	// A Direct singleton can serve while it waits for VIP configuration.
	sample.pairReady = sample.size == 1 && e.State.EdgeVIP != "" && w.selectProof != nil && w.witness != nil
	continuous := sample.continues(previous, row.now)
	// Only uninterrupted grant continuity permits reuse of the historical
	// SQL readback. Always recheck the current lineage and replica evidence.
	if sample.size == 3 && !w.verifyWAL(ctx, tx, o, !continuous) {
		return errExpansionHeld
	}
	if continuous {
		sample.grant.scope = previous.grant.scope
		sample.continuity = previous.continuity
	} else {
		id, err := newUUID()
		if err != nil {
			return errExpansionHeld
		}
		sample.continuity = id
		// During a takeover an old Worker may still owe an exact terminal
		// receipt. Permit only its existing settlement protocol on a fully
		// verified open database. Never clear charges based on a lease expiry.
		if err := settledExpansionEffects(ctx, tx, w.origin.Installation); err != nil {
			if err != errOutstandingReceipts {
				return err
			}
			sample.settlement = true
			sample.pairReady = false
			if sample.continues(previous, row.now) {
				sample.grant.scope = previous.grant.scope
				sample.continuity = previous.continuity
			}
		}
		if e.State.DesiredSize == 3 {
			if !recordedExpansionCycle(ctx, tx, w.origin, w.proof.operation.ID, sample.grant.fence) {
				return errExpansionHeld
			}
			if err := w.completedExpansion(ctx, tx); err != nil {
				return err
			}
		}
	}
	if tx.Rollback() != nil || ctx.Err() != nil || !time.Now().Before(sample.until) ||
		(continuous && !time.Now().Before(previous.until)) ||
		!w.runtime.latest.CompareAndSwap(previous, &sample) {
		return errExpansionHeld
	}
	return nil
}

func (e topologyEvidence) runtimeAccess(cluster map[string]any) string {
	spec := nestedMap(cluster, "spec")
	if !sourceJSONEqual(spec["activeSize"], e.State.DesiredSize) || !sourceJSONEqual(spec["desiredSize"], e.State.DesiredSize) ||
		spec["baselineSHA"] != e.ServingSHA || spec["baselineRelease"] != e.ServingRelease {
		return ""
	}
	return protectedProjectionAccess(e.State, spec)
}

// Match the exact Ready placements and server addresses independently of
// Kubernetes Ready counts. Unavailable members retain their assigned identity
// but cannot count as available senders or satisfy an acknowledgement.
func (w expansionWriter) runtimeSample(e topologyEvidence, members []expansionMember, o expansionObservation, row expansionSQL, senders []expansionSender) (expansionSample, bool) {
	none := expansionSample{}
	g := o.gate
	f, valid := readExpansionClosure(o.cluster, o.database, w.origin)
	size := e.State.DesiredSize
	if !valid || f.Closed || w.origin.Closed || w.origin.Epoch == 0 || w.origin.Epoch+2 <= w.origin.Epoch ||
		!projectTopology(e, row.now).RuntimeCandidate || e.Seed.ClusterID != f.Installation || e.Seed.OperationID != w.origin.Operation ||
		e.ProjectionUID != f.Projection || e.Database.ClusterUID != f.Database || e.Database.SystemID != f.System ||
		g.actor != controller || !g.votes || !g.lease || !g.sqlCommits || !g.settled || g.pending != nil || g.current != nil ||
		g.owner != e.CurrentOwner || !row.now.Before(g.until) || row.updated <= 0 || row.updated > row.now.Unix() || row.expires != e.LeaseUntil.Unix() ||
		g.primary.system != f.System || g.primary.history == "" || g.primary.timeline == 0 || g.primary.timeline != e.Database.Timeline || g.primary.storage == "" ||
		len(members) != int(size) {
		return none, false
	}
	until := e.ObservedAt.Add(clusterControllerLeaseRenewInterval)
	for _, end := range []time.Time{e.ValidUntil, e.LeaseUntil, g.until} {
		if end.Before(until) {
			until = end
		}
	}
	sample := expansionSample{grant: expansionGrant{owner: e.CurrentOwner, fence: f, until: until, lineup: g.lineup(), scope: new(byte)}, observed: e.ObservedAt, until: until, renewal: row.updated, expiry: row.expires, size: size, address: row.address, policy: row.policy}
	if !sample.matches(row) {
		return none, false
	}
	sample.access = e.runtimeAccess(o.cluster)
	if sample.access == "" {
		return none, false
	}
	enrolled, ready := map[string]bool{}, map[string]bool{}
	for _, m := range e.Enrolled {
		enrolled[m.NodeID] = true
	}
	for _, id := range e.Database.ReadyNodes {
		ready[id] = true
	}
	var unavailable string
	send, assigned := map[string]string{}, map[string]string{}
	storage, addresses := map[string]bool{}, map[string]bool{}
	for i, m := range members {
		r := g.replicas[i]
		_, duplicate := assigned[m.member]
		if !enrolled[m.nodeID] || !clusterSSHStorageInstanceRE.MatchString(m.member) || r.member != m.member ||
			duplicate || r.storage == "" || storage[r.storage] || addresses[m.address] {
			return none, false
		}
		delete(enrolled, m.nodeID)
		assigned[r.member], storage[r.storage], addresses[m.address] = m.address, true, true
		if !ready[m.nodeID] {
			unavailable = m.member
			continue
		}
		if m.address == "" || r.system != f.System || r.timeline != g.primary.timeline ||
			r.history != g.primary.history || !r.fencedOldPrimary || (size == 3 && !r.covers(w.proof)) {
			return none, false
		}
		if m.nodeID == e.Database.PrimaryNodeID {
			if m.member != g.primary.member || r.storage != g.primary.storage || m.address != row.address {
				return none, false
			}
		} else {
			send[r.member] = m.address
		}
	}
	if size == 1 {
		status, spec := nestedMap(o.database, "status"), nestedMap(o.database, "spec")
		_, configured := nestedMap(spec, "postgresql")["synchronous"]
		if f != w.origin || len(senders) != 0 || row.policy != "" || configured || !sourceJSONEqual(spec["instances"], 1) ||
			!sourceJSONEqual(status["readyInstances"], 1) || status["currentPrimary"] != g.primary.member || status["targetPrimary"] != g.primary.member ||
			g.replicas[1] != (expansionReplica{}) || g.replicas[2] != (expansionReplica{}) {
			return none, false
		}
		return sample, true
	}
	if base, ok := w.origin.cycle(w.proof.operation.ID, f); !ok || f != base.transition(w.proof.operation.ID, false) || w.proof.uid != f.Database || w.proof.operation.ID == w.origin.Operation ||
		!g.protected || g.canary != g.lineup() || !w.appliedExpansion(o) {
		return none, false
	}
	// The cold sample and the locked SQL/publication read are separate.
	// Matching each other at the second read cannot transfer a synchronous
	// renewal across a change of policy, placement or protection.
	proof := e.renewal
	if proof == nil || proof.drain != f || proof.owner != g.owner || proof.lineup != g.canary ||
		proof.fence != g.canaryFence || proof.addresses != g.addresses || proof.policy != row.policy ||
		proof.unavailable != unavailable || proof.stamp != expansionAnnotation(o.database, expansionReceiptKey) {
		return none, false
	}
	point := proof.earlier
	if point.flush < w.proof.flush || point.acknowledged.IsZero() || !point.acknowledged.Before(e.ObservedAt) ||
		!row.now.Before(point.until) || point.until.Before(until) {
		return none, false
	}
	eligible, ok := publishedExpansionStandbys(o.database, o.publication, f, g.primary.member, len(ready))
	if !ok || eligible[unavailable] || !synchronousExpansion(row.policy, g.primary.member, eligible, assigned, send, senders, w.proof.flush, point.flush) {
		return none, false
	}
	return sample, true
}

type expansionSender struct {
	name, address, state, sync   string
	sent, written, flush, replay sql.NullString
}

// These are sender-side observations of one receiver. A successful flush
// proves durable receipt, while replay can legitimately trail the flush.
// Neither proves timeline ancestry or replaces the independent marker.
func (s expansionSender) coverage(witness uint64) (durable bool, applied uint64) {
	sent, sOK := recoveryDatabaseWAL(s.sent)
	written, wOK := recoveryDatabaseWAL(s.written)
	flush, fOK := recoveryDatabaseWAL(s.flush)
	if witness == 0 || !sOK || !wOK || !fOK || sent < written || written < flush || flush < witness {
		return false, 0
	}
	replay, ok := recoveryDatabaseWAL(s.replay)
	if !ok || replay > flush {
		return true, 0
	}
	return true, replay
}

func readExpansionSenders(ctx context.Context, tx *sql.Tx) ([]expansionSender, error) {
	rows, err := tx.QueryContext(ctx, `SELECT application_name,host(client_addr),state,sync_state,
 sent_lsn::text,write_lsn::text,flush_lsn::text,replay_lsn::text
 FROM pg_catalog.pg_stat_replication LIMIT 3`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []expansionSender
	for rows.Next() {
		var r expansionSender
		if err := rows.Scan(&r.name, &r.address, &r.state, &r.sync, &r.sent, &r.written, &r.flush, &r.replay); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Every ready sender must cover the expansion witness. For ordinary
// runtime also require at least one of those senders to retain replay
// through the selected synchronous renewal at the final locked read.
func synchronousExpansion(policy, primary string, eligible map[string]bool, assigned, ready map[string]string, senders []expansionSender, witness, canary uint64) bool {
	if len(policy) > 512 || len(ready) < 1 || len(senders) < len(ready) || len(senders) > 2 || witness == 0 {
		return false
	}
	parts := recoveryDatabaseStandbys.FindStringSubmatch(policy)
	if parts == nil {
		return false
	}
	effective := map[string]bool{}
	for _, raw := range strings.Split(parts[1], ",") {
		name := strings.Trim(raw, " \t")
		if len(name) >= 2 && name[0] == '"' && name[len(name)-1] == '"' {
			name = name[1 : len(name)-1]
		}
		_, known := assigned[name]
		if name != primary && (!known || !eligible[name]) || effective[name] {
			return false
		}
		effective[name] = true
	}
	// CNPG 1.30.3 failoverQuorumStatusOf removes the current primary from
	// the effective configuration. Never count its name as a standby.
	delete(effective, primary)
	if len(effective) != len(eligible) {
		return false
	}
	seen := map[string]bool{}
	valid := 0
	var replay uint64
	for _, s := range senders {
		if s.address == "" || assigned[s.name] != s.address || s.name == primary || seen[s.name] {
			return false
		}
		seen[s.name] = true
		// A returning sender can be catching up alongside the verified
		// synchronous one. Its existence alone neither adds nor removes a vote.
		if ready[s.name] == "" && textInSet(s.state, "catchup", "streaming") && s.sync == "async" {
			continue
		}
		durable, replayed := s.coverage(witness)
		if !effective[s.name] || ready[s.name] != s.address ||
			s.state != "streaming" || s.sync != "quorum" || !durable || replayed < witness {
			return false
		}
		replay = max(replay, replayed)
		valid++
	}
	return valid == len(ready) && replay >= canary
}
