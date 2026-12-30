package main

import (
	"context"
	"fmt"
	"net/netip"
	"strconv"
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
	target := controllerLeaseRoute{origin: origin, timeline: e.Database.Timeline, until: e.ValidUntil, predecessor: e.CurrentOwner, expires: e.LeaseUntil.Unix()}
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
 FOR SHARE OF s NOWAIT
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
 SELECT 1 FROM acquired`,
		clusterControllerLeaseName, holder, int64(clusterControllerLeaseTTL/time.Second),
		t.origin.Installation, t.origin.Projection, t.origin.Database,
		strconv.FormatUint(t.origin.System, 10), fmt.Sprintf("%08X", t.timeline), t.address, t.until, "borealis", "borealis",
		t.predecessor.Generation, t.predecessor.Holder, t.expires, t.predecessor.ID, t.predecessor.Attempt)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows == 1 && ctx.Err() == nil && time.Now().Before(t.until), err
}
