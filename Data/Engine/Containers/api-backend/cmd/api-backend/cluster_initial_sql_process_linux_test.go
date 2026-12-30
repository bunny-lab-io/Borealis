//go:build borealis_c2

package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"
)

// Only the rootless offline fixture maps this name to its own loopback.
// The fixed helper has no test flags, alternate termination path or DSN flag.
func runTestInitializer(ctx context.Context, q initialSQLRequest) (initialSQLReply, error) {
	if os.Getenv("BOREALIS_TEST_INITIAL_DB") != "isolated" {
		return initialSQLReply{}, errBootstrapPassive
	}
	raw, err := json.Marshal(q)
	if err != nil {
		return initialSQLReply{}, err
	}
	cmd := exec.CommandContext(ctx, "/borealis-initial-db", base64.RawURLEncoding.EncodeToString(raw))
	cmd.Env = []string{"BOREALIS_DATABASE_URL=postgresql://borealis:fixture@borealis-postgres-rw:5432/borealis?sslmode=require", "PGOPTIONS=--invalid-setting"}
	output, err := cmd.CombinedOutput()
	if len(output) != 0 {
		return initialSQLReply{}, errors.New("initializer emitted unexpected diagnostics")
	}
	if err != nil {
		return initialSQLReply{}, err
	}
	b, err := os.ReadFile("/dev/termination-log")
	if err != nil {
		return initialSQLReply{}, err
	}
	return decodeInitialSQLReply(b, q)
}

func testSQLSeed(q initialSQLRequest, ns string) initialSQLRequest {
	o := unseededFixture(q.Intent.Seed)
	o.First, o.Live.Identity = q.Storage, q.Storage
	o.Live.RWSystemID, o.Live.BoundClaimUID, o.Live.PVHandle = q.Storage.SystemID, q.Storage.ClaimUID, q.Storage.VolumeHandle
	o.KubeSystemUID, o.Receipt.KubeSystemUID = ns, ns
	o.Database.UID, o.Receipt.DatabaseUID = q.Storage.ClusterUID, q.Storage.ClusterUID
	q.Before, q.OS, q.Action = &o, "Ubuntu 24.04", initialSQLSeed
	return q
}

func TestInitialSQLPostgres(t *testing.T) {
	dsn := os.Getenv("BOREALIS_TEST_DATABASE_URL")
	if os.Getenv("BOREALIS_TEST_INITIAL_DB") != "isolated" || dsn != "postgresql://borealis@127.0.0.1:5432/borealis?sslmode=disable" {
		t.Skip("offline TLS PostgreSQL helper fixture required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*25)
	defer cancel()
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = (&postgresOperatorStore{db: db}).ensureClusterSchema(ctx); err != nil {
		t.Fatal(err)
	}
	q := testSQLInspection()
	q.Primary = "127.0.0.1"
	if err = db.QueryRowContext(ctx, "SELECT system_identifier::text FROM pg_catalog.pg_control_system()").Scan(&q.Storage.SystemID); err != nil {
		t.Fatal(err)
	}
	run := func(r initialSQLRequest, want bool) initialSQLReply {
		t.Helper()
		reply, e := runTestInitializer(ctx, r)
		if (e == nil) != want {
			t.Fatalf("action=%s valid=%t want=%t err=%v", r.Action, r.valid(time.Now()), want, e)
		}
		return reply
	}
	wrong := q
	wrong.Primary = "127.0.0.2"
	run(wrong, false)
	wrong = q
	wrong.Storage.SystemID++
	run(wrong, false)
	wrong = q
	wrong.Expires = time.Now().Unix()
	run(wrong, false)
	run(q, true)
	// A short-lived inability to open the route must not be a vacancy
	// proof. The next request must freshly establish its identity.
	cancelled, stop := context.WithCancel(ctx)
	stop()
	if _, e := runTestInitializer(cancelled, q); e == nil {
		t.Fatal("cancelled initializer")
	}
	q.Nonce = newClusterUUID()
	run(q, true)
	q.Action = initialSQLMember
	if run(q, true).Member != observationAbsent {
		t.Fatal("prior seed")
	}
	seed := testSQLSeed(q, newClusterUUID())
	run(seed, true) // discard committed reply, as if Job retention expired
	q.Nonce = newClusterUUID()
	if run(q, true).Member != observationPresent {
		t.Fatal("missing commit evidence")
	}
	run(seed, true) // duplicate Job Pod, no second effect
	wrong = q
	wrong.Storage.ClaimUID = newClusterUUID()
	run(wrong, false)
	wrong = q
	wrong.Member.UID = newClusterUUID()
	run(wrong, false)
	var count int
	if err = db.QueryRowContext(ctx, "SELECT count(*) FROM engine.cluster_nodes").Scan(&count); err != nil || count != 1 {
		t.Fatal("seed count", count, err)
	}
	t.Log("wrong primary/system, stale request and foreign custody refused; one committed member after lost reply, exact readback and duplicate process")
}
