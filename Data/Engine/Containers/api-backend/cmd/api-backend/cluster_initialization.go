package main

import (
	"context"
	"database/sql"
	"errors"
	"time"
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
	if _, err := tx.ExecContext(ctx, "LOCK TABLE engine.cluster_state, engine.cluster_nodes, engine.cluster_operations IN SHARE ROW EXCLUSIVE MODE NOWAIT"); err != nil {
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
