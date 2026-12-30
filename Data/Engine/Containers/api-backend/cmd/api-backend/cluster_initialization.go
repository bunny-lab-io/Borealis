package main

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Disconnected from startup. Inputs are obtained under the same host lock.
// A missing row, empty namespace, or an unreachable predecessor database
// cannot produce the positive host and storage inventories required here.
type freshInstallProof struct {
	Intent                                                         installationSeed
	MachineID, VerifiedSHA                                         string
	Locked, SupportedHost, VerifiedMedia, CapacityReserved         bool
	NewStorage, NoPredecessor, NoExternalCustody, NoExistingServer bool
}

func (p freshInstallProof) valid() bool {
	return p.Intent.valid() && p.MachineID == p.Intent.MachineID && p.VerifiedSHA == p.Intent.SourceSHA &&
		p.Locked && p.SupportedHost && p.VerifiedMedia && p.CapacityReserved &&
		p.NewStorage && p.NoPredecessor && p.NoExternalCustody && p.NoExistingServer
}

// Stable identity across initialization, import verification and restart.
// SQL system identifiers are unsigned decimal values, never JSON floats.
type firstDatabase struct {
	ClusterUID, NodeID, ClaimUID, PVUID, VolumeHandle, VolumeUID string
	SystemID                                                     uint64
}
type databaseObservation struct {
	Identity                                           firstDatabase
	RWSystemID                                         uint64
	BoundClaimUID, PVHandle, AttachedNodeID            string
	SolePrimary, Retain, StrictLocal, Exclusive, Ready bool
	RoleVerified, SchemaVerified, PositiveVacancy      bool
}

func (d databaseObservation) matches(id firstDatabase, r bootstrapDecision) bool {
	return d.SchemaVerified && d.storageMatches(id, r)
}
func (d databaseObservation) storageMatches(id firstDatabase, r bootstrapDecision) bool {
	return d.Identity == id && id.ClusterUID != "" && id.ClusterUID == r.DatabaseUID && id.NodeID == r.Seed.OriginalNodeID &&
		id.SystemID != 0 && id.SystemID == d.RWSystemID && id.ClaimUID != "" && id.ClaimUID == d.BoundClaimUID &&
		id.PVUID != "" && id.VolumeHandle != "" && d.PVHandle == id.VolumeHandle && id.VolumeUID != "" && d.AttachedNodeID == id.NodeID &&
		d.SolePrimary && d.Retain && d.StrictLocal && d.Exclusive && d.Ready && d.RoleVerified
}

func lockInitialSeed(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "LOCK TABLE engine.cluster_state, engine.cluster_nodes, engine.cluster_operations IN SHARE ROW EXCLUSIVE MODE NOWAIT")
	return err
}

// Resolve a lost seed commit using one consistent statement on the RW route.
// An empty store is an observation, never permission to create. SQL cannot
// attest the Kubernetes, host, operation or custody bindings by itself.
func observeInitialMember(ctx context.Context, tx *sql.Tx, s installationSeed, m topologyMember, release string) (observedResource, error) {
	if tx == nil || !s.valid() || m.NodeID != s.OriginalNodeID || m.MachineID != s.MachineID || release == "" {
		return observationUnknown, errors.New("unbound initial member")
	}
	var writable, vacant, matches bool
	err := tx.QueryRowContext(ctx, `SELECT NOT pg_is_in_recovery() AND current_setting('transaction_read_only')='off',
 NOT EXISTS(SELECT FROM engine.cluster_state) AND NOT EXISTS(SELECT FROM engine.cluster_nodes)
 AND NOT EXISTS(SELECT FROM engine.cluster_operations),
 (SELECT count(*) FROM engine.cluster_state)=1 AND (SELECT count(*) FROM engine.cluster_nodes)=1
 AND NOT EXISTS(SELECT FROM engine.cluster_operations)
 AND EXISTS(SELECT FROM engine.cluster_state
 WHERE id=1 AND cluster_id=$1 AND status='Initializing' AND enabled=0
 AND active_size=1 AND desired_size=1 AND active_operation_id IS NULL
 AND baseline_release=$2 AND baseline_sha=$3 AND hmr_state='inactive'
 AND control_plane_vip IS NULL AND edge_vip IS NULL)
 AND EXISTS(SELECT FROM engine.cluster_nodes
 WHERE id=$4 AND node_name=$5 AND management_ip=$6 AND release_tag=$2 AND release_sha=$3
 AND membership_state='Pending Quorum' AND application_state='standby')`,
		s.ClusterID, release, s.SourceSHA, m.NodeID, m.Name, m.Address).Scan(&writable, &vacant, &matches)
	if err != nil {
		return observationUnknown, err
	}
	if !writable || vacant == matches {
		return observationUnknown, errors.New("conflicting or incomplete initialization evidence")
	}
	if matches {
		return observationPresent, nil
	}
	return observationAbsent, nil
}

// Only seed existing control tables, in one transaction. The installed schema
// and actual CNPG origin are prerequisites. Never upsert a healthy predecessor
// or use an empty SELECT to authorize initialization. On ambiguous commit,
// reobserve both records and the installation receipt before another decision.
func seedInitialMember(ctx context.Context, tx *sql.Tx, o bootstrapObservation, m topologyMember, release, arch, osVersion string, now time.Time) error {
	s := o.Receipt.Seed
	if tx == nil || nextBootstrapStep(o).Action != bootstrapSeedSQL || m.NodeID != s.OriginalNodeID || m.MachineID != s.MachineID ||
		m.UID == "" || m.Name == "" || m.VoterID == 0 || len(validateClusterIP("node", m.Address)) != 0 ||
		release == "" || arch == "" || osVersion == "" || now.Unix() <= 0 {
		return errors.New("unverified original member or database")
	}
	// Serialize the initial pair even if two old installer processes race.
	if err := lockInitialSeed(ctx, tx); err != nil {
		return err
	}
	observed, err := observeInitialMember(ctx, tx, s, m, release)
	if err != nil {
		return err
	}
	if observed != observationAbsent {
		return errors.New("initial member already exists")
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO engine.cluster_state
 (id,cluster_id,enabled,status,active_size,desired_size,baseline_release,baseline_sha,created_at,updated_at)
 VALUES (1,$1,0,'Initializing',1,1,$2,$3,$4,$4)`, s.ClusterID, release, s.SourceSHA, now.Unix())
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO engine.cluster_nodes
 (id,node_name,hostname,management_ip,architecture,os_version,release_tag,release_sha,created_at,updated_at)
 VALUES ($1,$2,$2,$3,$4,$5,$6,$7,$8,$8)`, m.NodeID, m.Name, m.Address, arch, osVersion, release, s.SourceSHA, now.Unix())
	return err
}

// Projected identity is required even at 1/1 with no VIP. This is only the
// staging step. The future importer must reserve a refresh before any delete.
func stageInitialRestore(files map[string]engineBackupFile) ([]engineBackupStagedFile, error) {
	return stageBackupForKeySource(files, true)
}

// The same pending-member predicate used to reconcile the installation
// transaction must still hold. Never derive execution authority from historical
// provenance. Verify expiry on the database clock as well as the dispatch clock.
func initialMemberLease(ctx context.Context, db *sql.DB, seed installationSeed, release string, member topologyMember, holder string, system uint64, acquire bool) (time.Time, error) {
	return checkedInitialLease(ctx, db, seed, release, member, holder, system, acquire, nil)
}

func checkedInitialLease(ctx context.Context, db *sql.DB, seed installationSeed, release string, member topologyMember, holder string, system uint64, acquire bool, verify func(context.Context, *sql.Tx) error) (time.Time, error) {
	if ctx.Err() != nil || db == nil || holder == "" {
		return time.Time{}, errBootstrapPassive
	}
	ctx, cancel := context.WithTimeout(ctx, clusterControllerLeaseAcquireTimeout)
	defer cancel()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return time.Time{}, err
	}
	defer tx.Rollback()
	if !initialRWMatches(ctx, tx, system) {
		return time.Time{}, errBootstrapPassive
	}
	// Serialize the singleton proof with membership or operation changes.
	// A single short SQL transaction covers identity, claim and readback.
	if err := lockInitialMembership(ctx, tx); err != nil {
		return time.Time{}, err
	}
	if verify != nil {
		if err := verify(ctx, tx); err != nil {
			return time.Time{}, err
		}
	}
	expires, err := pendingMemberLease(ctx, tx, seed, release, member, holder, acquire)
	if err != nil || expires.IsZero() {
		return time.Time{}, err
	}
	if err := tx.Commit(); err != nil {
		return time.Time{}, err
	}
	return expires, nil
}

func pendingMemberLease(ctx context.Context, tx *sql.Tx, seed installationSeed, release string, member topologyMember, holder string, acquire bool) (time.Time, error) {
	state, err := observeInitialMember(ctx, tx, seed, member, release)
	if err != nil || state != observationPresent {
		return time.Time{}, errors.Join(errBootstrapPassive, err)
	}
	if acquire {
		var now int64
		if err := tx.QueryRowContext(ctx, `SELECT floor(extract(epoch FROM clock_timestamp()))::bigint`).Scan(&now); err != nil {
			return time.Time{}, err
		}
		if owned, err := writeControllerLease(ctx, tx, holder, now); err != nil || !owned {
			return time.Time{}, err
		}
	}
	var expires int64
	err = tx.QueryRowContext(ctx, `SELECT expires_at FROM engine.cluster_application_leases
          WHERE name=$1 AND holder=$2 AND expires_at>extract(epoch FROM clock_timestamp())
          FOR SHARE NOWAIT`, clusterControllerLeaseName, holder).Scan(&expires)
	if err != nil || ctx.Err() != nil {
		return time.Time{}, errors.Join(errClusterControllerLeaseLost, err, ctx.Err())
	}
	return time.Unix(expires, 0), nil
}

// Verify the actual transaction endpoint. Neither the configured URL nor
// a writable database with the wrong role or system ID is sufficient.
func initialRWMatches(ctx context.Context, tx clusterAutomaticRecoveryReader, system uint64) bool {
	var actual string
	return tx.QueryRowContext(ctx, `SELECT system_identifier::text FROM pg_catalog.pg_control_system()
      WHERE NOT pg_catalog.pg_is_in_recovery() AND current_database()='borealis' AND current_user='borealis'
      AND pg_has_role(current_user,'pg_read_all_stats','MEMBER')
      AND current_setting('transaction_read_only')='off' AND current_setting('synchronous_commit')='on'`).Scan(&actual) == nil &&
		system != 0 && actual == strconv.FormatUint(system, 10)
}

// This is strictly the last pending-controller effect. The protected ready
// receipt precedes it and survives process loss. On uncertain commit the next
// tick observes enabled on the bound RW database before considering a retry.
func enableInitialMember(ctx context.Context, db *sql.DB, r initialRead, release string, member topologyMember, holder string, probes map[string]any, a initialAuthority) error {
	f, err := initialExpansionOrigin(r)
	if err != nil || db == nil || holder == "" || r.Owner.Holder != holder || initialStep(r, time.Now()) != initialReady {
		return errBootstrapPassive
	}
	ctx, cancel := context.WithTimeout(ctx, clusterControllerLeaseAcquireTimeout)
	defer cancel()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if !initialRWMatches(ctx, tx, f.System) {
		return errBootstrapPassive
	}
	if err := a.persistCompletion(ctx, tx, r.readyDigest); err != nil {
		return err
	}
	if err := finishInitialMembership(ctx, tx, r.Bootstrap.Receipt.Seed, release, member, holder, r.LeaseUntil, f, probes); err != nil {
		return err
	}
	return commitExpansion(tx)
}

var initialMemberProbes = []string{"startup", "readiness", "liveness", "direct_endpoint", "service", "database", "scheduler", "agent_path", "wireguard"}

func finishInitialMembership(ctx context.Context, tx *sql.Tx, seed installationSeed, release string, member topologyMember, holder string, lease time.Time, f expansionFence, probes map[string]any) error {
	if !clusterProbeSetHealthy(probes) || f.Closed || f.Epoch != 1 || f.Installation != seed.ClusterID || f.Operation != seed.OperationID {
		return errBootstrapPassive
	}
	if err := lockInitialSeed(ctx, tx); err != nil {
		return err
	}
	expires, err := pendingMemberLease(ctx, tx, seed, release, member, holder, false)
	if err != nil || !expires.Equal(lease) || !time.Now().Before(expires) {
		return errors.Join(errBootstrapPassive, err)
	}
	// Preserve only the actual nine Engine observations. Transport timing
	// and additional diagnostic fields are neither persisted nor a veto.
	observed := make(map[string]any, 9)
	for _, k := range initialMemberProbes {
		observed[k] = cleanText(probes[k])
	}
	var updated string
	err = tx.QueryRowContext(ctx, `UPDATE engine.cluster_nodes SET membership_state='Active',application_state='active',probe_health_json=$2,
 updated_at=floor(extract(epoch FROM clock_timestamp()))::bigint
 WHERE id=$1 AND membership_state='Pending Quorum' AND application_state='standby' AND COALESCE(drain_reason,'')=''
 RETURNING id`, member.NodeID, marshalClusterJSON(observed)).Scan(&updated)
	if err != nil || updated != member.NodeID {
		return errors.Join(errBootstrapPassive, err)
	}
	err = tx.QueryRowContext(ctx, `UPDATE engine.cluster_state SET enabled=1,status='Healthy',
 config_json=jsonb_set(config_json::jsonb,'{k3s_version}',to_jsonb($4::text),true)::text,
 updated_at=floor(extract(epoch FROM clock_timestamp()))::bigint
 WHERE id=1 AND enabled=0 AND status='Initializing' AND cluster_id=$1 AND config_json::jsonb->>'expansion_drain'=$2
 AND extract(epoch FROM clock_timestamp())<$3 AND (NOT(config_json::jsonb ? 'k3s_version') OR config_json::jsonb->>'k3s_version'=$4)
 RETURNING cluster_id`, seed.ClusterID, expansionWire(f), expires.Unix(), clusterbootstrap.K3sPins().Version).Scan(&updated)
	if err != nil || updated != seed.ClusterID {
		return errors.Join(errBootstrapPassive, err)
	}
	// The initial controller already holds the pending lease. Bind the
	// first serving generation in the same transaction as the handoff.
	_, err = tx.ExecContext(ctx, `INSERT INTO engine.cluster_operation_events(cluster_id,event_type,state,message,details_json,created_at)
 VALUES($1,'controller_tenure','succeeded','Activated the protected SQL controller lease.',
 jsonb_build_object('holder',$2::text,'database',$3::text,'projection',$4::text)::text,floor(extract(epoch FROM clock_timestamp()))::bigint)`, seed.ClusterID, holder, f.Database, f.Projection)
	return errors.Join(err, ctx.Err())
}

func lockInitialMembership(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "LOCK TABLE engine.cluster_state, engine.cluster_nodes, engine.cluster_operations IN SHARE MODE NOWAIT")
	return err
}
