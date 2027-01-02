package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestProtectedPoolRejectsUnboundOrOutOfBandCommands(t *testing.T) {
	for _, s := range []string{"", "BEGIN", "COMMIT", "END", "SET TRANSACTION READ WRITE", "SELECT 1; COMMIT", "LOCK TABLE engine.cluster_state IN ACCESS EXCLUSIVE MODE", "CREATE TABLE x(a int)", "COPY t FROM STDIN"} {
		if protectedStatement(s) {
			t.Fatal(s)
		}
	}
	for _, s := range []string{schedulerRoutePublicationLock, " SELECT 1; ", "WITH x AS (SELECT 1) SELECT * FROM x", "INSERT INTO x VALUES ($1) RETURNING id"} {
		if !protectedStatement(s) {
			t.Fatal(s)
		}
	}
	p := sql.OpenDB(protectedConnector{})
	defer p.Close()
	if _, err := p.ExecContext(context.Background(), "SELECT 1"); !errors.Is(err, errExpansionHeld) {
		t.Fatal(err)
	}
}

// Invoked by the existing isolated PostgreSQL barrier shard with current 1/1
// authority. Make the mutation observable independently of the returned row.
func testProtectedRuntimePool(t *testing.T, db *sql.DB, w expansionWriter, grant expansionGrant) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	pool := sql.OpenDB(protectedConnector{pool: db, writer: w})
	pool.SetMaxOpenConns(1)
	defer pool.Close()
	if got, err := w.currentRuntimeGrant(); err != nil || got != grant {
		t.Fatal("no current grant", err)
	}
	auth := &authService{store: &postgresOperatorStore{db: pool}}
	cfg := gatewayConfig{protected: &w}
	calls := 0
	handler := runtimeAdmission(cfg, auth, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		calls++
		rw.WriteHeader(204)
	}))
	request := func(h http.Handler) int {
		rw := httptest.NewRecorder()
		h.ServeHTTP(rw, httptest.NewRequest("POST", "/api/fixture", nil).WithContext(ctx))
		return rw.Code
	}
	if err := pool.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	if request(handler) != 204 || calls != 1 {
		t.Fatal("guarded gateway denied valid grant")
	}
	other := w
	other.runtime = new(expansionRuntime)
	if request(runtimeAdmission(gatewayConfig{protected: &other}, auth, handler)) != 503 || calls != 1 {
		t.Fatal("crossed private authority")
	}
	installed := new(aegisClusterKeyInstallerStub)
	peer := scopedInstaller{installed, auth, nil}
	if err := peer.installClusterKey(ctx, []byte("first")); err != nil {
		t.Fatal(err)
	}
	// The installer owns schema creation. Runtime verifies the existing
	// columns and unique active-link rule with its ordinary guarded pool.
	if err := (&postgresOperatorStore{db: db}).ensureAgentInstallLinkSchema(ctx); err != nil {
		t.Fatal("fixture install links", err)
	}
	if err := auth.store.(*postgresOperatorStore).ensureAgentInstallLinkSchema(ctx); err != nil {
		t.Fatal("runtime install links", err)
	}
	// A nullable field must survive the inner driver scan on the same
	// guarded connection, even after a non-null value in the previous row.
	nullable, err := pool.QueryContext(ctx, "SELECT v,decode('0102','hex') FROM (VALUES (1,'present'),(2,NULL)) x(i,v) ORDER BY i")
	if err != nil {
		t.Fatal(err)
	}
	defer nullable.Close()
	var value sql.NullString
	for _, want := range []sql.NullString{{String: "present", Valid: true}, {}} {
		var raw []byte
		if !nullable.Next() {
			t.Fatal("missing nullable row", nullable.Err())
		}
		if err := nullable.Scan(&value, &raw); err != nil || value != want || string(raw) != "\x01\x02" {
			t.Fatalf("nullable row: %v value=%v raw=%x", err, value, raw)
		}
	}
	if nullable.Next() || nullable.Err() != nil {
		t.Fatal("nullable rows", nullable.Err())
	}
	// Scheduler and API use independent connections during the HTTP dispatch.
	pool.SetMaxOpenConns(5)
	testProtectedSchedulerStartup(t, ctx, cfg, pool)
	pool.SetMaxOpenConns(1)
	testProtectedAPISends(t, ctx, cfg, pool, grant)
	testProtectedPeerAuthority(t, db, pool)
	conn, err := pool.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "COMMIT"); !errors.Is(err, errExpansionHeld) {
		t.Fatalf("transaction escape: %v", err)
	}
	const write = "UPDATE engine.cluster_state SET config_json=jsonb_set(config_json::jsonb,'{pool_marker}',to_jsonb($1::int))::text WHERE id=1"
	if _, err = conn.ExecContext(ctx, write, 1); err != nil {
		t.Fatal(err)
	}
	rows, err := conn.QueryContext(ctx, "SELECT generate_series(1,3)")
	if err != nil || !rows.Next() {
		t.Fatal(err)
	}
	if _, err = conn.ExecContext(ctx, write, 99); !errors.Is(err, errExpansionHeld) {
		t.Fatal("joined unfinished autocommit", err)
	}
	if err = rows.Close(); err != nil {
		t.Fatal(err)
	}
	for _, o := range []sql.TxOptions{{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, {Isolation: sql.LevelSerializable}, {ReadOnly: true}} {
		checked, e := conn.BeginTx(ctx, &o)
		if e != nil {
			t.Fatal(o, e)
		}
		if o.ReadOnly {
			var yes bool
			if e = checked.QueryRowContext(ctx, "SELECT current_setting('transaction_read_only')::boolean").Scan(&yes); e != nil || !yes {
				t.Fatal(e)
			}
		} else if _, e = checked.ExecContext(ctx, write, 1); e != nil {
			t.Fatal(e)
		}
		if e = checked.Commit(); e != nil {
			t.Fatal(o, e)
		}
	}
	stmt, err := conn.PrepareContext(ctx, write+" RETURNING config_json::jsonb->>'pool_marker'")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	var marker int
	if err = stmt.QueryRowContext(ctx, 2).Scan(&marker); err != nil || marker != 2 {
		t.Fatal(marker, err)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, write, 3); err != nil {
		t.Fatal(err)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRowContext(ctx, "SELECT config_json::jsonb->>'pool_marker' FROM engine.cluster_state WHERE id=1").Scan(&marker); err != nil || marker != 2 {
		t.Fatal("independent read", marker, err)
	}
	// Losing the grant after a write must roll it back. The next authorization
	// requires a fresh observation by the controller.
	tx, err = conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, write, 4); err != nil {
		t.Fatal(err)
	}
	w.runtime.revoke()
	if err = tx.Commit(); !errors.Is(err, errExpansionHeld) {
		t.Fatal("revoked grant", err)
	}
	if err = db.QueryRowContext(ctx, "SELECT config_json::jsonb->>'pool_marker' FROM engine.cluster_state WHERE id=1").Scan(&marker); err != nil || marker != 2 {
		t.Fatal("revoked write committed", marker, err)
	}
	if err = conn.Close(); err != nil {
		t.Fatal(err)
	}
	if request(handler) != 503 || calls != 1 {
		t.Fatal("revoked gateway reached handler")
	}
	if err = peer.installClusterKey(ctx, []byte("late")); err == nil || string(installed.key) != "first" {
		t.Fatal("revoked peer installed key")
	}
}

func TestProtectedGatewayBeforeBootstrap(t *testing.T) {
	p := filepath.Join(t.TempDir(), "engine-secret")
	w := new(expansionWriter)
	if _, _, err := newAuthService(gatewayConfig{protected: w, EngineSecretPath: p}); err == nil {
		t.Fatal("unbound startup")
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("generated key before proof")
	}
	receiver := new(aegisClusterKeyInstallerStub)
	verified := true
	guarded := scopedInstaller{receiver, nil, func(context.Context) bool { return verified }}
	if err := guarded.installClusterKey(context.Background(), []byte("setup")); err != nil {
		t.Fatal(err)
	}
	verified = false
	if err := guarded.installClusterKey(context.Background(), []byte("delayed")); err == nil || string(receiver.key) != "setup" {
		t.Fatal("late setup key accepted")
	}
}

func TestProtectedRefreshOnRenewal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan struct{}, 1)
	s := initialControllerStartup{refreshGrant: func(ctx context.Context) error { done <- struct{}{}; return nil }}
	renewed := make(chan struct{}, 1)
	stop := s.keepCurrent(ctx, renewed)
	renewed <- struct{}{}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("renewal did not refresh")
	}
	stop()
	renewed <- struct{}{}
	if len(done) != 0 {
		t.Fatal("refresh outlived lease")
	}
}

func TestProtectedGatewayProbesAndPendingFanout(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	guard := runtimeAdmission(gatewayConfig{protected: &expansionWriter{}}, &authService{}, ok)
	for _, tt := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/live", 204}, {"GET", "/startup", 204}, {"GET", "/ready", 503}, {"POST", "/live", 503},
		{"GET", "/li%76e", 503}, {"POST", "/api/bootstrap/aegis/setup", 503},
	} {
		w := httptest.NewRecorder()
		guard.ServeHTTP(w, httptest.NewRequest(tt.method, tt.path, nil))
		if w.Code != tt.want {
			t.Errorf("%s %s returned %d", tt.method, tt.path, w.Code)
		}
	}
	for _, tt := range []struct {
		method, path string
		grant        bool
	}{
		{"POST", "/api/bootstrap/aegis/setup", true}, {"POST", "/api/bootstrap/aegis/unlock", true},
		{"POST", "/api/bootstrap/admin/setup", false}, {"GET", "/api/bootstrap/state", false},
		{"GET", "/api/bootstrap/aegis/setup", false}, {"POST", "/api/bootstrap/aegis%2Fsetup", false},
	} {
		current := true
		var sent bool
		handler := initialSetupOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sent = verifyKeyFanout(r.Context(), nil) == nil
			current = false
			if verifyKeyFanout(r.Context(), nil) == nil {
				t.Error("revoked pending owner retained key fanout")
			}
		}), func(context.Context) bool { return current })
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(tt.method, tt.path, nil))
		if sent != tt.grant {
			t.Errorf("%s %s fanout=%v", tt.method, tt.path, sent)
		}
	}
}

func TestProtectedStatementLifetime(t *testing.T) {
	life, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	tx := protectedTx{ctx: life}
	first, release := tx.statement(context.Background())
	deadline, bounded := first.Deadline()
	end, _ := life.Deadline()
	if !bounded || !deadline.Equal(end) || first.Err() != nil {
		t.Fatal("unbounded statement")
	}
	release()
	if first.Err() == nil || life.Err() != nil {
		t.Fatal("releasing a statement must preserve the transaction")
	}
	parent, stop := context.WithTimeout(context.Background(), time.Second/2)
	defer stop()
	second, done := tx.statement(parent)
	defer done()
	deadline, _ = second.Deadline()
	end, _ = parent.Deadline()
	stop()
	if !deadline.Equal(end) || second.Err() == nil || life.Err() != nil {
		t.Fatal("caller deadline or cancellation lost")
	}
	third, finish := tx.statement(context.Background())
	defer finish()
	cancel()
	select {
	case <-third.Done():
		if !errors.Is(third.Err(), context.Canceled) {
			t.Fatal("active statement survived cancellation")
		}
	case <-time.After(time.Second):
		t.Fatal("transaction cancellation did not reach statement")
	}
}
