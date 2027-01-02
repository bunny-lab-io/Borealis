package main

import (
	"context"
	"fmt"
	"net/netip"
	"strconv"
	"sync/atomic"
	"time"
)

// A lease may be needed to recover under a closed veto. Match the permanent
// database identity, not an open epoch, a completed operation or a grant.
type controllerLeaseRoute struct {
	origin      expansionFence
	address     string
	timeline    uint64
	until       time.Time
	predecessor operationOwner
	expires     int64
	canary      *renewalCanary
	joining     *joiningVoters
}

func controllerRoute(e topologyEvidence, members []expansionMember, origin expansionFence, now time.Time) (controllerLeaseRoute, bool) {
	v := projectTopology(e, now)
	if e.Seed.ClusterID != origin.Installation || e.Database.ClusterUID != origin.Database ||
		e.Database.SystemID != origin.System || e.ProjectionUID != origin.Projection || !e.State.Enabled ||
		!e.Fenced || !e.Quorum || e.State.HMRState != "inactive" || !v.DatabaseReady ||
		(v.Phase != topologySettled && v.Phase != topologyDegraded && v.Phase != topologyTransition) {
		return controllerLeaseRoute{}, false
	}
	if e.CurrentOwner.Generation <= 0 || e.CurrentOwner.Holder == "" || e.LeaseUntil.IsZero() || e.CurrentOwner != e.ExpectedOwner {
		return controllerLeaseRoute{}, false
	}
	target := controllerLeaseRoute{joining: e.joining, canary: e.renewal, origin: origin, timeline: e.Database.Timeline, until: e.ValidUntil, predecessor: e.CurrentOwner, expires: e.LeaseUntil.Unix()}
	// A renewal proof cannot be used as an acquisition proof after expiry.
	if e.ObservedAt.Before(e.LeaseUntil) && e.LeaseUntil.Before(target.until) {
		target.until = e.LeaseUntil
	}
	for _, m := range members {
		if m.nodeID == e.Database.PrimaryNodeID {
			if target.address != "" || !clusterSSHStorageInstanceRE.MatchString(m.member) || m.address == "" {
				return controllerLeaseRoute{}, false
			}
			target.address = m.address
		}
	}
	ip, err := netip.ParseAddr(target.address)
	return target, err == nil && ip.IsGlobalUnicast() && target.valid(now)
}

func (t controllerLeaseRoute) valid(now time.Time) bool {
	return t.address != "" && t.timeline > 0 && t.timeline <= 1<<32-1 &&
		now.Before(t.until) && t.origin.System != 0 && vipScopeUUID(t.origin.Installation) &&
		vipScopeUUID(t.origin.Projection) && vipScopeUUID(t.origin.Database) && t.origin.Projection != t.origin.Database
}

// Every bounded lease request dials a new socket. A prior successful probe on
// a different connection cannot authorize this mutation. Check the endpoint
// and lock the matching installation in the very statement writing the lease.
func (t controllerLeaseRoute) acquire(ctx context.Context, executor leaseExecutor, holder string) (bool, error) {
	if executor == nil || holder == "" || !t.valid(time.Now()) || ctx.Err() != nil {
		return false, errBootstrapPassive
	}
	// Lock and retain the displaced tuple in this statement on both PG17
	// and PG19. An unseen concurrent first insert cannot be classified as
	// renewal or takeover. Leave its row untouched and reobserve next time.
	args := []any{clusterControllerLeaseName, holder, int64(clusterControllerLeaseTTL / time.Second),
		t.origin.Installation, t.origin.Projection, t.origin.Database,
		strconv.FormatUint(t.origin.System, 10), fmt.Sprintf("%08X", t.timeline), t.address, t.until, "borealis", "borealis",
		t.predecessor.Generation, t.predecessor.Holder, t.expires, t.predecessor.ID, t.predecessor.Attempt}
	confirm := ""
	p := t.canary
	if p != nil {
		base, valid := t.origin.cycle(p.fence.Operation, p.drain)
		if !valid || p.fence != base.transition(p.fence.Operation, true) || (p.owner.ID != "" && p.owner.ID != p.fence.Operation) || p.drain == base || p.record == nil || p.owner != t.predecessor || p.owner.Holder != holder || p.owner.Generation <= 0 || !p.fence.Closed || p.policy == "" || p.stamp == "" ||
			!time.Now().Before(p.until) || p.until.Unix() != t.expires || p.lineup.primary.timeline != t.timeline || p.lineup.primary.system != t.origin.System || p.addresses[0] != t.address {
			return false, errBootstrapPassive
		}
		confirm = ` AND current_setting('fsync')='on' AND current_setting('synchronous_standby_names')=$18
 AND s.config_json::jsonb->>'expansion_drain'=$19 AND p.holder=$2 AND p.expires_at>extract(epoch FROM clock_timestamp()) `
		args = append(args, p.policy, expansionWire(p.drain))
	}
	if j := t.joining; j != nil {
		if p != nil || t.predecessor.ID == "" || !validClusterSSHPreparationDigest(j.payloadSHA) || len(j.nodes) < 1 || len(j.nodes) > 3 {
			return false, errBootstrapPassive
		}
		// A live voter observation cannot be consumed after settlement or
		// a changed approval, even in the same operation and lease generation.
		confirm = ` AND s.active_size=1 AND s.desired_size=1 AND s.config_json::jsonb->>'expansion_drain'=$18
 AND current_setting('synchronous_standby_names')='' AND EXISTS (
 SELECT FROM engine.cluster_operations o WHERE o.id=$16 AND o.kind='ssh_onboarding' AND o.state='running'
 AND o.attempt=$17 AND o.current_step='prepare_ssh_targets' AND o.finished_at IS NULL AND coalesce(o.error_text,'')=''
 AND encode(sha256(convert_to(o.payload_json,'UTF8')),'hex')=$19 FOR SHARE NOWAIT)`
		args = append(args, expansionWire(t.origin), j.payloadSHA)
		if len(j.nodes) > 1 {
			// Before the allocation barrier neither inspected host may join.
			// The worker remains independently fenced. This receipt never
			// supplies a claim, credentials, or authority to replay its work.
			confirm += ` AND (SELECT count(*) FROM engine.cluster_onboarding_targets WHERE operation_id=$16)=2
 AND (SELECT count(*)=2 AND count(DISTINCT t.lease_holder)=1 FROM engine.cluster_onboarding_targets t
 JOIN engine.cluster_operations o ON o.id=t.operation_id
 JOIN LATERAL jsonb_array_elements(o.payload_json::jsonb #> '{ssh_preparation_authorization,targets}') approved
 ON approved->>'target_id'=t.id
 WHERE t.operation_id=$16 AND t.cluster_id=$4 AND t.operation_attempt=$17 AND t.state='running'
 AND t.current_step='stage_source' AND t.lease_holder<>'' AND t.lease_generation=(approved->>'qualification_generation')::bigint+1+$20
 AND (SELECT count(*)=1 AND max(a.id)=$23 FROM engine.cluster_operation_events a WHERE a.operation_id=$16 AND a.event_type=$21 AND a.state='running'
 AND a.details_json::jsonb->>'attempt'=$17::bigint::text AND a.details_json::jsonb->>'payload_sha256'=$19
 AND a.details_json::jsonb->>'worker_sha256'=encode(sha256(convert_to(t.lease_holder,'UTF8')),'hex'))
 AND NOT EXISTS(SELECT FROM engine.cluster_operation_events r WHERE r.operation_id=$16 AND r.event_type=$22
 AND r.details_json::jsonb->>'worker_sha256'=encode(sha256(convert_to(t.lease_holder,'UTF8')),'hex')))`
			args = append(args, j.offset, sshPreparationAllocated, sshPreparationReturned, j.allocation)
		}
	}
	result, err := executor.ExecContext(ctx, `WITH prior AS MATERIALIZED (
 SELECT name,holder,expires_at FROM engine.cluster_application_leases WHERE name=$1 FOR UPDATE NOWAIT
 ), acquired AS (INSERT INTO engine.cluster_application_leases(name,holder,expires_at,updated_at)
 SELECT COALESCE(p.name,$1),$2,stamp+$3::bigint,stamp FROM engine.cluster_state s
 LEFT JOIN prior p ON true
 CROSS JOIN (SELECT floor(extract(epoch FROM clock_timestamp()))::bigint AS stamp) n
 WHERE s.id=1 AND s.enabled=1 AND s.cluster_id=$4 AND s.hmr_state='inactive'
 AND (s.config_json::jsonb->>'expansion_drain')::jsonb->>'Installation'=$4
 AND (s.config_json::jsonb->>'expansion_drain')::jsonb->>'System'=$7
 AND (s.config_json::jsonb->>'expansion_drain')::jsonb->>'Projection'=$5
 AND (s.config_json::jsonb->>'expansion_drain')::jsonb->>'Database'=$6
 AND NOT pg_catalog.pg_is_in_recovery() AND current_setting('transaction_read_only')='off'
 AND current_setting('synchronous_commit')='on' AND pg_has_role(current_user,'pg_read_all_stats','MEMBER')
 AND (SELECT system_identifier::text FROM pg_catalog.pg_control_system())=$7
 AND left(pg_catalog.pg_walfile_name(pg_catalog.pg_current_wal_flush_lsn()),8)=$8
 AND host(inet_server_addr())=$9 AND clock_timestamp()<$10
 AND current_database()=$11 AND current_user=$12
 AND (($13::bigint=0 AND p.name IS NULL AND NOT EXISTS (SELECT FROM engine.cluster_operation_events WHERE cluster_id=$4 AND event_type='controller_tenure')) OR (p.holder=$14 AND p.expires_at=$15 AND coalesce(s.active_operation_id,'')=$16
 AND coalesce((SELECT attempt FROM engine.cluster_operations WHERE id=s.active_operation_id),0)=$17
 AND (SELECT id FROM engine.cluster_operation_events WHERE cluster_id=$4 AND event_type='controller_tenure' ORDER BY id DESC LIMIT 1)=$13))
 `+confirm+` FOR SHARE OF s NOWAIT
 ON CONFLICT(name) DO UPDATE SET holder=EXCLUDED.holder,
 (updated_at,expires_at)=(SELECT stamp,stamp+$3::bigint FROM
 (SELECT floor(extract(epoch FROM clock_timestamp()))::bigint AS stamp WHERE EXCLUDED.name=$1 OFFSET 0) t)
 WHERE EXISTS (SELECT FROM prior) AND engine.cluster_application_leases.updated_at<=EXCLUDED.updated_at
 AND (engine.cluster_application_leases.holder=EXCLUDED.holder
 OR engine.cluster_application_leases.expires_at < EXCLUDED.updated_at) AND clock_timestamp()<$10
 RETURNING holder,updated_at
 ), receipt AS (
 INSERT INTO engine.cluster_operation_events(cluster_id,event_type,state,message,details_json,created_at)
 SELECT $4,'controller_tenure','succeeded','Acquired the protected SQL controller lease.',
 jsonb_build_object('holder',holder,'database',$6::text,'projection',$5::text)::text,updated_at FROM acquired a
 WHERE NOT EXISTS (SELECT FROM prior p WHERE p.holder=a.holder AND p.expires_at>a.updated_at)
 )
 SELECT 1 FROM acquired`, args...)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	ok := err == nil && rows == 1 && ctx.Err() == nil && time.Now().Before(t.until)
	if ok && p != nil && time.Now().Before(p.until) {
		// Discard a delayed response if the observer invalidated or replaced
		// this proof during the lease statement. Never chain old records.
		p.record.CompareAndSwap(p.before, &renewalCanary{renewalProof: p.renewalProof, drain: p.drain,
			acknowledged: time.Now(), until: p.until, earlier: p.earlier})
	}
	return ok, err
}

// Use the existing synchronous renewal as the recovery canary. The receipt
// stays process-local, never grants execution, and is unusable until another
// observation sees that renewal, the same policy and placements, and replay
// through a flush point sampled *after* acknowledgement. Restart loses only
// this transient proof. The next renewal supplies a new canary.
type renewalProof struct {
	unavailable   string // a changed Ready set needs a new synchronous renewal
	owner         operationOwner
	lineup        expansionLineup
	addresses     [3]string
	fence         expansionFence
	policy, stamp string
}

type renewalCanary struct {
	renewalProof
	drain        expansionFence
	acknowledged time.Time
	until        time.Time
	post         atomic.Uint64
	record       *atomic.Pointer[renewalCanary]
	before       *renewalCanary // acquisition only, never published
	earlier      renewalHorizon
	probeReady   bool // current observation only, never copied into the next renewal
}

// Retain at most one previous post-commit observation for the same settled
// open epoch. A standby can be durably synchronous while replay trails the
// newest renewal. Never move the earlier ACK or extend its original deadline.
type renewalHorizon struct {
	acknowledged, until time.Time
	flush               uint64
}

func (p *renewalCanary) replayedUntil(now time.Time, flush uint64, replicas [3]expansionReplica) time.Time {
	a := p.record.Load()
	p.before, p.earlier, p.probeReady = a, renewalHorizon{}, false
	if a == nil || a.renewalProof != p.renewalProof || a.drain != p.drain || a.acknowledged.IsZero() ||
		!a.acknowledged.Before(now) || !now.Before(a.until) || !a.until.Before(p.until) || flush == 0 || !p.fence.Closed {
		return time.Time{}
	}
	a.post.CompareAndSwap(0, flush)
	point := renewalHorizon{a.acknowledged, a.until, a.post.Load()}
	if flush < point.flush {
		return time.Time{}
	}
	var replay uint64
	for _, r := range replicas {
		if r.member != p.lineup.primary.member && r.member != p.unavailable && r.replay > replay {
			replay = r.replay
		}
	}
	if p.owner.ID == "" && !p.drain.Closed {
		if replay < point.flush && now.Before(a.earlier.until) {
			point = a.earlier
		}
		p.earlier = point
	}
	if replay < point.flush || flush < point.flush {
		return time.Time{}
	}
	return point.until
}
