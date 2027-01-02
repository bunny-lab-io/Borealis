//go:build borealis_c2

package main

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

func privateSchemaRequest(t *testing.T) initialSQLRequest {
	t.Helper()
	q := testSQLInspection()
	release, manifest, _ := prepareTestDevelopmentCatalog(t, true, q.Intent.Seed.SourceSHA)
	q.Intent.Release, q.Intent.ManifestDigest, q.Intent.SchemaDigest = release, bootstrapDigest(string(manifest)), clusterbootstrap.InitialSchemaDigest()
	q.Development = initialDevelopmentIdentity(q.Intent)
	q.Primary = "127.0.0.1"
	q.Expires = time.Now().Add(25 * time.Second).Unix()
	return q
}

func testFreshSchema(q initialSQLRequest) initialSQLRequest {
	q = testSQLSeed(q, newClusterUUID())
	q.Before.Live.SchemaVerified = false
	q.OS, q.Action = "", initialSQLSchema
	return q
}

func TestInitialSchemaValidatesAuthority(t *testing.T) {
	req := testFreshSchema(privateSchemaRequest(t))
	if !req.valid(time.Now()) {
		t.Fatal("invalid fresh fixture")
	}
	for name, change := range map[string]func(*initialSQLRequest){
		"unverified":         func(q *initialSQLRequest) { q.Before.OriginalHostVerified = false },
		"unsafe vacancy":     func(q *initialSQLRequest) { q.Before.Live.PositiveVacancy = false },
		"sealed":             func(q *initialSQLRequest) { q.Before.Sealed = true },
		"claimed":            func(q *initialSQLRequest) { q.Before.Claim = observationPresent },
		"installer expired":  func(q *initialSQLRequest) { q.Expires = time.Now().Unix() },
		"authority missing":  func(q *initialSQLRequest) { q.Before = nil },
		"schema changed":     func(q *initialSQLRequest) { q.Intent.SchemaDigest = q.Intent.ProfileDigest },
		"wrong generation":   func(q *initialSQLRequest) { q.Intent.Seed.Generation++ },
		"unverified storage": func(q *initialSQLRequest) { q.Storage.VolumeUID = newClusterUUID() },
		"existing state":     func(q *initialSQLRequest) { q.Before.SQL = observationPresent },
	} {
		bad := testFreshSchema(req)
		change(&bad)
		if bad.valid(time.Now()) {
			t.Error(name)
		}
	}
}

func TestInitialSchemaPostgres(t *testing.T) {
	if os.Getenv("BOREALIS_TEST_INITIAL_DB") != "isolated" || os.Getenv("BOREALIS_TEST_DATABASE_URL") != "postgresql://borealis@127.0.0.1:5432/borealis?sslmode=disable" {
		t.Skip("offline TLS PostgreSQL empty fixture required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	db, err := sql.Open("postgres", "postgresql://borealis@127.0.0.1:5432/borealis?sslmode=require")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxIdleConns(0)
	defer db.Close()
	q := privateSchemaRequest(t)
	if err = db.QueryRowContext(ctx, "SELECT system_identifier::text FROM pg_catalog.pg_control_system()").Scan(&q.Storage.SystemID); err != nil {
		t.Fatal(err)
	}
	run := func(r initialSQLRequest, ok bool) initialSQLReply {
		t.Helper()
		r.Nonce = newClusterUUID()
		reply, e := runTestInitializer(ctx, r)
		if (e == nil) != ok {
			t.Fatalf("action=%s valid=%t expected=%t err=%v", r.Action, r.valid(time.Now()), ok, e)
		}
		return reply
	}
	create := testFreshSchema(q)
	if run(q, true).Schema != observationAbsent {
		t.Fatal("fresh inventory")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var pending initialSQLReply
	if created, e := create.reconcileSchema(ctx, tx, &pending); e != nil || !created {
		t.Fatalf("before interruption: %v", e)
	}
	run(create, false) // concurrent second helper must not observe an uncommitted catalog as fresh
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if run(q, true).Schema != observationAbsent {
		t.Fatal("DDL escaped aborted transaction")
	}
	run(create, true) // discard the committed reply
	r := run(q, true)
	if r.Schema != observationPresent || r.Member != observationAbsent || r.Migration != q.migrationDigest() {
		t.Fatal("independent durable readback")
	}
	xid := func() string {
		var v string
		if e := db.QueryRowContext(ctx, "SELECT xmin::text FROM engine.cluster_schema_phases WHERE phase='expand'").Scan(&v); e != nil {
			t.Fatal(e)
		}
		return v
	}
	recorded := xid()
	run(create, true)
	if xid() != recorded {
		t.Fatal("replayed committed initialization")
	}
	stale := create
	stale.Intent.Seed.OperationID = newClusterUUID()
	run(testFreshSchema(stale), false)
	run(testSQLSeed(q, create.Before.KubeSystemUID), true)
	if run(q, true).Member != observationPresent {
		t.Fatal("initialized member not observed")
	}
	run(create, false)
	// A new controller must be able to check for outstanding work before
	// its first runtime grant. No ordinary API bootstrap may fill in tables.
	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := settledExpansionIntents(ctx, tx, q.Intent.Seed.ClusterID); err != nil {
		t.Fatal("fresh administrative settlement", err)
	}
	if err := settledExpansionEffects(ctx, tx, q.Intent.Seed.ClusterID); err != nil {
		t.Fatal("fresh runtime settlement", err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT c.target_id, l.link_nonce
		FROM engine.cluster_onboarding_credentials c, engine.site_agent_install_links l LIMIT 0`); err != nil {
		t.Fatal("fresh API relations", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := verifySchedulerTables(ctx, db); err != nil {
		t.Fatal("fresh scheduler relations", err)
	}
	if _, err = db.ExecContext(ctx, "ALTER TABLE engine.devices ADD COLUMN conflict INTEGER"); err != nil {
		t.Fatal(err)
	}
	run(q, false)
	run(create, false)
	t.Log("empty catalog, concurrent exclusion, pre-commit rollback, lost reply, exact readback after restart, stale owner, drift and post-seed rejection")
}
