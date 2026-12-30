package main

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

func verifiedFresh(s installationSeed) freshInstallProof {
	return freshInstallProof{Intent: s, MachineID: s.MachineID, VerifiedSHA: s.SourceSHA, Locked: true, SupportedHost: true,
		VerifiedMedia: true, CapacityReserved: true, NewStorage: true, NoPredecessor: true, NoExternalCustody: true, NoExistingServer: true}
}
func initialDatabaseFixture(s installationSeed) databaseObservation {
	id := firstDatabase{"db", s.OriginalNodeID, "claim", "pv", "handle", "volume", 1<<63 + 37}
	return databaseObservation{Identity: id, RWSystemID: id.SystemID, BoundClaimUID: id.ClaimUID, PVHandle: id.VolumeHandle, AttachedNodeID: id.NodeID,
		SolePrimary: true, Retain: true, StrictLocal: true, Exclusive: true, Ready: true, RoleVerified: true, SchemaVerified: true, PositiveVacancy: true}
}
func unseededFixture(s installationSeed) bootstrapObservation {
	d := initialDatabaseFixture(s)
	return bootstrapObservation{Origin: verifiedFresh(s), Receipt: bootstrapDecision{Seed: s, KubeSystemUID: "kube", DatabaseUID: "db"},
		HostLocked: true, OriginalHostVerified: true, KubeSystemUID: "kube", Database: bootstrapObject{observationPresent, s, "db", true},
		SQL: observationAbsent, Claim: observationAbsent, Projection: bootstrapObject{Read: observationAbsent}, First: d.Identity, Live: d}
}
func TestBootstrapPositiveEvidence(t *testing.T) {
	for i, edit := range []func(*bootstrapObservation){
		func(o *bootstrapObservation) { o.Origin.NoPredecessor = false },
		func(o *bootstrapObservation) { o.Origin.NoExternalCustody = false },
		func(o *bootstrapObservation) { o.Origin.VerifiedSHA = "old" },
		func(o *bootstrapObservation) { o.Origin.Intent.Generation++ },
		func(o *bootstrapObservation) { o.SQL = observationUnknown },
		func(o *bootstrapObservation) { o.Live.PositiveVacancy = false },
		func(o *bootstrapObservation) { o.Live.RoleVerified = false },
		func(o *bootstrapObservation) { o.Live.SchemaVerified = false },
		func(o *bootstrapObservation) { o.Live.Exclusive = false },
		func(o *bootstrapObservation) { o.Live.Identity.SystemID++ },
		func(o *bootstrapObservation) { o.Live.RWSystemID++ },
		func(o *bootstrapObservation) { o.Live.BoundClaimUID = "different" },
		func(o *bootstrapObservation) { o.Live.Identity.PVUID = "different" },
		func(o *bootstrapObservation) { o.Live.PVHandle = "other" },
		func(o *bootstrapObservation) { o.Live.AttachedNodeID = "other" },
		func(o *bootstrapObservation) { o.Live.Identity.VolumeUID = "different" },
		func(o *bootstrapObservation) { o.Live.Retain = false },
	} {
		o := unseededFixture(testSeed())
		edit(&o)
		if d := nextBootstrapStep(o); d.Action != bootstrapHold {
			t.Fatalf("%d: %v", i, d)
		}
	}
}

// First cluster test in a disposable shard. Exercise the real schema twice,
// rollback, then drop the success reply and verify durable effects independently.
func TestBootstrapInitialMemberPostgres(t *testing.T) {
	dsn := os.Getenv("BOREALIS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("BOREALIS_TEST_DATABASE_URL not configured")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for range 2 {
		store := &postgresOperatorStore{db: db}
		if err := store.ensureClusterSchema(ctx); err != nil {
			t.Fatal(err)
		}
	}
	e := topologyFixture(1, time.Now())
	s := e.Seed
	s.ClusterID = newClusterUUID()
	s.OriginalNodeID = newClusterUUID()
	m := e.Enrolled[0]
	m.NodeID = s.OriginalNodeID
	o := unseededFixture(s)
	begin := func() *sql.Tx {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	seed := func(tx *sql.Tx) error {
		return seedInitialMember(ctx, tx, o, m, "fixture", "amd64", "Ubuntu 24.04", time.Now())
	}
	tx := begin()
	defer tx.Rollback()
	var systemID uint64
	var installedRole bool
	if err := tx.QueryRowContext(ctx, `SELECT system_identifier::text,
        current_user='borealis' AND current_database()='borealis' AND pg_has_role(current_user,'pg_read_all_stats','MEMBER')
        AND current_setting('synchronous_commit')='on'
        FROM pg_catalog.pg_control_system()`).Scan(&systemID, &installedRole); err != nil {
		t.Fatal(err)
	}
	if initialRWMatches(ctx, tx, 0) || initialRWMatches(ctx, tx, systemID+1) || initialRWMatches(ctx, tx, systemID) != installedRole {
		t.Fatal("bootstrap RW route and role verification")
	}
	if err := seed(tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	tx = begin()
	defer tx.Rollback()
	if err := seed(tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, q := range []struct{ statement, id string }{{"DELETE FROM engine.cluster_nodes WHERE id=$1", m.NodeID}, {"DELETE FROM engine.cluster_state WHERE cluster_id=$1", s.ClusterID}} {
			if _, err := db.ExecContext(ctx, q.statement, q.id); err != nil {
				t.Error(err)
			}
		}
	}()
	// The pending singleton never grants authority. Exercise the same lease
	// used by the ordinary controller, including expiry and successor turnover.
	holder := newClusterUUID()
	check := func(id, release string, want bool) {
		t.Helper()
		lease := begin()
		defer lease.Rollback()
		expires, e := pendingMemberLease(ctx, lease, s, release, m, id, false)
		if (e == nil) != want || want && !time.Now().Before(expires) {
			t.Fatalf("pending lease available=%v expected %v: %v", e == nil, want, e)
		}
	}
	check(holder, "fixture", false)
	// A misrouted controller must not create a lease on a foreign database.
	if _, err := initialMemberLease(ctx, db, s, "fixture", m, holder, systemID+1, true); err == nil {
		t.Fatal("wrong database authorized startup")
	}
	probeTx := begin()
	defer probeTx.Rollback()
	if _, err := pendingMemberLease(ctx, probeTx, s, "other-release", m, holder, true); err == nil {
		t.Fatal("wrong release authorized startup")
	}
	expires, err := pendingMemberLease(ctx, probeTx, s, "fixture", m, holder, true)
	if err != nil || expires.IsZero() {
		t.Fatal("pending lease acquisition", err)
	}
	if expires, err := pendingMemberLease(ctx, probeTx, s, "fixture", m, newClusterUUID(), true); err != nil || !expires.IsZero() {
		t.Fatal("concurrent pending lease acquired", err)
	}
	if err := probeTx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO engine.cluster_application_leases(name,holder,expires_at,updated_at)
        VALUES ($1,$2,0,0)`, clusterControllerLeaseName, holder); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := db.ExecContext(ctx, `DELETE FROM engine.cluster_application_leases WHERE name=$1 AND holder=$2`, clusterControllerLeaseName, holder); err != nil {
			t.Error(err)
		}
	}()
	check(holder, "fixture", false)
	old := holder
	holder = newClusterUUID()
	cc := clusterController{holder: holder, store: &postgresOperatorStore{db: db}, now: time.Now}
	if ok, err := cc.acquireLease(ctx); err != nil || !ok {
		holder = old
		t.Fatal("pending controller could not acquire lease", err)
	}
	check(old, "fixture", false)
	check(holder, "other-release", false)
	check(holder, "fixture", true)
	if _, err := initialMemberLease(ctx, db, s, "fixture", m, holder, systemID+1, false); err == nil {
		t.Fatal("correct holder at the wrong RW authority")
	}
	if _, err := initialMemberLease(ctx, db, s, "fixture", m, holder, systemID, true); (err == nil) != installedRole {
		t.Fatal("unexpected current role admission", err)
	}
	tx = begin()
	defer tx.Rollback()
	if got, err := observeInitialMember(ctx, tx, s, m, "fixture"); err != nil || got != observationPresent {
		t.Fatal("lost commit", got, err)
	}
	// The real SQL readiness probe must work while the first member is
	// still pending and no administrative API is available.
	api := initialSetupGateway(&authService{store: &postgresOperatorStore{db: db}}, func(context.Context) bool { return true })
	probe := httptest.NewRecorder()
	api.ServeHTTP(probe, httptest.NewRequest(http.MethodGet, "/ready", nil))
	if probe.Code != http.StatusOK {
		t.Fatalf("pending setup unavailable %d", probe.Code)
	}
	exerciseInitialSetupSelfFanout(t, db)
	bad := m
	bad.Address = "10.0.0.77"
	if got, err := observeInitialMember(ctx, tx, s, bad, "fixture"); err == nil || got != observationUnknown {
		t.Fatal("conflicting member", got, err)
	}
	if err := seed(tx); err == nil {
		t.Fatal("stale installer overwrote committed seed")
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM engine.cluster_state s,engine.cluster_nodes n
 WHERE s.cluster_id=$1 AND n.id=$2 AND s.enabled=0 AND s.baseline_sha=$3 AND n.release_sha=s.baseline_sha
 AND s.control_plane_vip IS NULL AND s.edge_vip IS NULL AND s.desired_size=1 AND n.application_state='standby'`, s.ClusterID, m.NodeID, s.SourceSHA).Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
}

func TestTopologyFounderHistoryIsNotAuthority(t *testing.T) {
	now := time.Unix(100, 0)
	e := topologyFixture(3, now)
	old := e.Enrolled[0]
	e.Database.PrimaryNodeID = e.Enrolled[1].NodeID
	e.Nodes = e.Nodes[1:]
	e.Database.ReadyNodes = e.Database.ReadyNodes[1:]
	if v := projectTopology(e, now); v.Phase != topologyDegraded || v.Desired != 3 || v.Eligible {
		t.Fatal(v)
	}
	e.Enrolled = e.Enrolled[1:]
	e.Voters = e.Voters[1:]
	if v := projectTopology(e, now); v.Phase != topologyDisputed {
		t.Fatal(v)
	}
	e.Retirement = &founderRetirement{e.Seed, old, e.Enrolled[0], "40000000-0000-4000-8000-000000000002", true, true}
	replacement := topologyFixture(4, now)
	e.Enrolled = append(e.Enrolled, replacement.Enrolled[3])
	e.Nodes = append(e.Nodes, replacement.Nodes[3])
	e.Voters = append(e.Voters, replacement.Voters[3])
	e.Database.ReadyNodes = append(e.Database.ReadyNodes, replacement.Enrolled[3].NodeID)
	if v := projectTopology(e, now); !v.Redundant || !v.Eligible || v.Phase != topologySettled {
		t.Fatal(v)
	}
	e.State.ActiveSize, e.State.DesiredSize = 1, 1
	e.Nodes = e.Nodes[:1]
	e.Enrolled = e.Enrolled[:1]
	e.Voters = e.Voters[:1]
	e.Database.ReadyNodes = e.Database.ReadyNodes[:1]
	if v := projectTopology(e, now); !v.Eligible || v.Redundant || v.Address != e.State.EdgeVIP {
		t.Fatal(v)
	}
	e.State.EdgeVIP, e.State.ControlPlaneVIP = "", ""
	if v := projectTopology(e, now); !v.Eligible || v.Address != e.Enrolled[0].Address {
		t.Fatal(v)
	}
	e.LeaseUntil = now
	if projectTopology(e, now).Eligible {
		t.Fatal("retirement granted a lease")
	}
	for _, edit := range []func(*founderRetirement){
		func(r *founderRetirement) { r.Settled = false }, func(r *founderRetirement) { r.PermanentlyFenced = false },
		func(r *founderRetirement) { r.Previous.UID = r.Survivor.UID }, func(r *founderRetirement) { r.Seed.Generation++ },
		func(r *founderRetirement) { r.Survivor.MachineID = "forged" },
	} {
		r := *e.Retirement
		edit(&r)
		bad := e
		bad.Retirement = &r
		if projectTopology(bad, now).Phase != topologyDisputed {
			t.Fatal(r)
		}
	}
}
