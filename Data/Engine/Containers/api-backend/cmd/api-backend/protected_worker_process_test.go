//go:build borealis_c2

package main

import (
	"bufio"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// Child of test_private_worker_cross_process. Each child gets a fresh,
// disposable schema. The API and Worker use different connections to it.
// Only the observer sample, Kubernetes API and projected identity are fixtures.
func TestProtectedWorkerAPIProcess(t *testing.T) {
	if os.Getenv("BOREALIS_TEST_WORKER_API") != "1" {
		return
	}
	if dsn := os.Getenv("BOREALIS_TEST_DATABASE_URL"); !strings.HasPrefix(dsn, "postgresql://postgres@/fixture_") || !strings.Contains(dsn, "?host=/") || !strings.HasSuffix(dsn, "/socket&sslmode=disable") {
		t.Fatal("require disposable PostgreSQL socket")
	}
	input := bufio.NewScanner(os.Stdin)
	var x struct {
		Cert, Key, Node, Pod string
		Delay                bool
	}
	if !input.Scan() || json.Unmarshal(input.Bytes(), &x) != nil || !schedulerPlacementName(x.Node) || !vipScopeUUID(x.Pod) {
		t.Fatal("invalid worker fixture")
	}
	cert, err := tls.LoadX509KeyPair(x.Cert, x.Key)
	if err != nil {
		t.Fatal(err)
	}
	store, ctx, id, _ := clusterAdmissionFixtureWithTimeout(t, 85*time.Second)
	db := store.db
	exec := func(query string, args ...any) {
		t.Helper()
		r, err := db.ExecContext(ctx, query, args...)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := r.RowsAffected(); err != nil || n != 1 {
			t.Fatal("expected exactly one row", n, err)
		}
	}
	const site int64 = 7
	const agent = "11111111-2222-3333-4444-555555555555"
	guid, name := schedulerK3sSiteWorkerGUID(site), siteWorkerPodNameForSite(site)
	meta := map[string]any{schedulerWorkerPlacementKey: map[string]any{"version": 1, "worker_guid": guid, "site_id": site, "route_generation": 1, "pod_uid": x.Pod, "pod_name": name, "node_name": x.Node, "profile_rank": 0}}
	exec("UPDATE engine.cluster_nodes SET node_name=$1,hostname=$1 WHERE node_name='admission-test-01'", x.Node)
	exec("INSERT INTO engine.sites(id,name) VALUES ($1,'protected-process')", site)
	exec("INSERT INTO engine.devices(guid,hostname,agent_id,status,last_seen,ssl_key_fingerprint,token_version) VALUES ($1,'LAB-ONE',$2,'active',1,'fingerprint-1',1)", agent, "LAB-ONE_"+agent+"_SYSTEM")
	exec("INSERT INTO engine.device_sites(device_hostname,site_id,assigned_at) VALUES ('LAB-ONE',$1,1)", site)
	exec("INSERT INTO engine.job_scheduler_workers(worker_guid,container_name,site_id,status,started_at,last_seen_at,claimed_count,created_at,updated_at) VALUES($1,$2,$3,'running',1,1,0,1,1)", guid, name, site)
	exec(`INSERT INTO engine.job_scheduler_worker_routes(worker_guid,site_id,container_name,route_name,route_path_prefix,route_file_path,upstream_scheme,upstream_host,upstream_port,status,generation,metadata_json,created_at,updated_at)
 VALUES($1,$2,$3,$3,'/worker','fixture','http','10.43.12.3',60020,'active',1,$4,1,1)`, guid, site, name, mustJSON(meta))
	t.Setenv("BOREALIS_OPERATOR_SECRET", strings.Repeat("fixture-", 8))
	t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "1")
	token := workerReporterFixture(t, site, x.Pod)
	trial := newExpansionTrial()
	var addr string
	if err = db.QueryRowContext(ctx, `SELECT system_identifier::text,timeline_id,COALESCE(host(inet_server_addr()),'') FROM pg_catalog.pg_control_system() CROSS JOIN pg_catalog.pg_control_checkpoint()`).Scan(&trial.p.system, &trial.p.timeline, &addr); err != nil {
		t.Fatal(err)
	}
	trial.origin.Installation, trial.origin.System, trial.origin.Epoch = id, trial.p.system, 1
	trial.now = time.Now()
	trial.g.until = trial.now.Add(time.Minute)
	clusterSSHStorageMap(clusterSSHStorageMap(trial.cr, "metadata"), "annotations")[expansionClosureKey] = expansionWire(trial.origin)
	w := expansionWriter{origin: trial.origin, runtime: new(expansionRuntime)}
	s, ok := runtimeFixtureFor(trial, 1, 1).sample(w)
	if !ok {
		t.Fatal("invalid controller observation")
	}
	s.address = addr // UNIX socket inside the isolated fixture.
	exec("INSERT INTO engine.cluster_application_leases(name,holder,expires_at,updated_at) VALUES ($1,$2,$3,$4)", clusterControllerLeaseName, s.grant.owner.Holder, s.expiry, s.renewal)
	exec(`UPDATE engine.cluster_state SET control_plane_vip=NULL,edge_vip=NULL,config_json=jsonb_set(config_json::jsonb,'{expansion_drain}',to_jsonb($2::text))::text WHERE cluster_id=$1`, id, expansionWire(trial.origin))
	publish := func(closed bool, deadline time.Time) {
		snapshot := s
		snapshot.settlement = closed
		snapshot.grant.scope = new(byte)
		snapshot.grant.until, snapshot.until = deadline, deadline
		w.runtime.latest.Store(&snapshot)
	}
	until := s.until
	if x.Delay {
		until = time.Now().Add(4 * time.Second)
	}
	publish(false, until)
	pool := sql.OpenDB(protectedConnector{pool: db, writer: w})
	defer pool.Close()
	auth := &authService{store: &postgresOperatorStore{db: pool}}
	mux := http.NewServeMux()
	registerInternalSchedulerRoutes(mux, auth, nil, nil)
	api := runtimeAdmission(gatewayConfig{protected: &w}, auth, mux)
	// A dropped response can outlast a controller sample. Resample only
	// settlement on the same SQL lease. Never renew the ordinary permit.
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		prev := w.runtime.latest.Load()
		if prev != nil && prev.settlement && r.URL.Path == "/api/internal/job-scheduler/agent-result" {
			next := *prev
			tx, err := db.BeginTx(r.Context(), nil)
			if err != nil {
				out.WriteHeader(503)
				return
			}
			row, err := readExpansionSQL(r.Context(), tx, w.origin, prev.grant.lineup.primary, prev.grant.owner.Holder)
			_ = tx.Rollback()
			next.observed = row.now
			next.until = row.now.Add(clusterControllerLeaseRenewInterval)
			next.grant.until = next.until
			if err == nil && next.matches(row) {
				w.runtime.latest.CompareAndSwap(prev, &next)
			}
		}
		api.ServeHTTP(out, r)
	}))
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
	server.StartTLS()
	defer server.Close()
	if err = json.NewEncoder(os.Stdout).Encode(map[string]any{"port": server.Listener.Addr().(*net.TCPAddr).Port, "token": token, "installation": id}); err != nil {
		t.Fatal(err)
	}
	for input.Scan() {
		switch input.Text() {
		case "close":
			publish(true, s.until)
			if _, err := pool.ExecContext(ctx, "SELECT 1"); err == nil {
				t.Fatal("ordinary transaction accepted after closure")
			}
		case "open":
			s.grant.owner.Generation++
			publish(false, s.until)
		case "quit":
			return
		default:
			t.Fatal("unrecognized fixture command")
		}
		fmt.Println("ok")
	}
	t.Fatal("worker fixture interrupted", input.Err())
}
