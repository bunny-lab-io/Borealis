package main

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func seedSchedulerWorkerRoute(t *testing.T, m *goSchedulerManager, ctx context.Context, guid, name string, siteID, port int64, meta map[string]any) error {
	t.Helper()
	route := schedulerBuildRoute(guid, name, siteID, port, meta)
	tx, err := m.beginWorkerRouteMutation(ctx)
	if err != nil {
		return err
	}
	defer rollbackQuietly(tx)
	files, err := saveSchedulerWorkerRoute(ctx, tx, &route, time.Now().Unix())
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if clusterWorkerRoutesEnabled() {
		return nil
	}
	schedulerRemoveRouteFiles(files)
	return schedulerWriteRouteFile(route)
}

func TestStandbyWorkerRouteRejectsInvalidDestinations(t *testing.T) {
	guid := schedulerK3sSiteWorkerGUID(1)
	path := schedulerDefaultRouteRoot + "/" + guid
	for _, host := range []string{"127.0.0.1", "169.254.169.254", "worker.example", "foo.borealis.svc.cluster.local", "site-worker-x/../../tmp"} {
		if _, err := standbyWorkerRoute(guid, 1, path, "http", host, 60020, sql.NullString{}); err == nil {
			t.Fatalf("accepted %q", host)
		}
	}
	for _, host := range []string{"10.43.12.22", "site-worker-site-1.borealis.svc.cluster.local"} {
		if _, err := standbyWorkerRoute(guid, 1, path, "http", host, 60020, sql.NullString{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := standbyWorkerRoute(guid, 1, "/api", "http", "10.43.0.2", 60020, sql.NullString{}); err == nil {
		t.Fatal("accepted unrelated public prefix")
	}
	if _, err := standbyWorkerRoute(guid, 1, path, "http", "10.43.0.2", 60020, sql.NullString{Valid: true, String: `{"host":"localhost","port":61000,"scheme":"http","path_prefix":"/"}`}); err == nil {
		t.Fatal("accepted alternate desktop destination")
	}
}

// Exercise the normal scheduler tick with a fresh device heartbeat, across
// withdrawal and readmission of the original site's serving route.
func pendingWorkerScriptCheck(t *testing.T, m *goSchedulerManager, ctx context.Context, site int64, expiration string) func(int64, string, int) {
	t.Helper()
	jobID := schedulerReviewJob(t, m, ctx)
	now := schedulerFloorMinute(time.Now().Unix())
	host := "route-outage-agent"
	job := scheduledJobRow{
		Expiration:     sql.NullString{String: expiration, Valid: true},
		ID:             sql.NullInt64{Int64: jobID, Valid: true},
		ComponentsJSON: sql.NullString{String: `[{"kind":"script","name":"hostname"}]`, Valid: true},
		ScheduleType:   sql.NullString{String: "immediately", Valid: true},
	}
	if err := m.store.recordScheduledGeneralSnapshot(ctx, jobID, now, []*scheduledResolvedTarget{{Hostname: host, SiteID: &site}}, now); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		m.store.db.ExecContext(context.Background(), `DELETE FROM engine.job_scheduler_work_items WHERE job_id=$1`, jobID)
	})
	return func(elapsed int64, want string, count int) {
		t.Helper()
		if err := m.processScheduledJobTick(ctx, operatorProfile{Role: "Admin"}, job, now+elapsed, schedulerFloorMinute(now+elapsed), map[string]bool{host: true}); err != nil {
			t.Fatal(err)
		}
		var status string
		var work int
		if err := m.store.db.QueryRowContext(ctx, `SELECT r.status, (SELECT count(*) FROM engine.job_scheduler_work_items WHERE run_id=r.id) FROM engine.scheduled_job_runs r WHERE job_id=$1`, jobID).Scan(&status, &work); err != nil || status != want || work != count {
			t.Fatalf("scheduled script after route observation: status=%s work=%d want %s/%d: %v", status, work, want, count, err)
		}
	}
}

// A standby can retain a database connection to the lost primary even after
// the new primary is writable. The failed observation must leave its route
// intact, return on deadline, and permit the next pass to withdraw the route.
func TestSchedulerPostgresStandbyRouteSyncAfterPrimaryLoss(t *testing.T) {
	dsn := os.Getenv("BOREALIS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("BOREALIS_TEST_DATABASE_URL not configured")
	}
	_, ctx, _ := schedulerOwnershipFixture(t)
	endpoint, err := url.Parse(dsn)
	if err != nil || endpoint.Host == "" {
		t.Fatal("expected a PostgreSQL TCP URL")
	}
	proxy := newPostgresBlackholeProxy(t, endpoint.Host)
	endpoint.Host = proxy.listener.Addr().String()
	cfg := gatewayConfig{DatabaseURL: endpoint.String(), DBConnectTimeout: time.Second, DBMaxOpenConns: 1, DBMaxIdleConns: 1}
	pool := func(control bool) *sql.DB {
		db, err := openPostgresPool(cfg, control)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		if err := db.PingContext(ctx); err != nil {
			t.Fatal(err)
		}
		return db
	}
	m := &goSchedulerManager{store: &postgresOperatorStore{db: pool(false)}, ownershipDB: pool(true)}
	dir := t.TempDir()
	t.Setenv("BOREALIS_TRAEFIK_DYNAMIC_CONFIG_DIR", dir)
	path := filepath.Join(dir, "site-worker-"+newClusterUUID()+".yml")
	if err := os.WriteFile(path, []byte("previous route"), 0600); err != nil {
		t.Fatal(err)
	}

	proxy.blocked.Store(true)
	attempt, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.syncClusterWorkerRoutes(attempt) }()
	select {
	case err := <-done:
		if err == nil || attempt.Err() != context.DeadlineExceeded {
			t.Fatalf("expected expired route observation, got %v", err)
		}
	case <-time.After(2 * time.Second):
		// Release the disconnected test sockets even with an unbounded driver.
		proxy.mu.Lock()
		for _, conn := range proxy.sockets {
			_ = conn.Close()
		}
		proxy.mu.Unlock()
		t.Fatal("standby route observation outlived its database deadline")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "previous route" {
		t.Fatalf("incomplete observation changed route: %v", err)
	}
	proxy.blocked.Store(false)
	if err := m.syncClusterWorkerRoutes(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retired route survived successful reconciliation: %v", err)
	}
}

// An election failure must not leave this Engine routing to a retired worker
// when it can still read the committed placement from PostgreSQL.
func TestSchedulerPostgresRoutesDuringElectionFailure(t *testing.T) {
	m, ctx, _ := schedulerOwnershipFixture(t)
	unavailable, err := sql.Open("postgres", os.Getenv("BOREALIS_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	if err := unavailable.Close(); err != nil {
		t.Fatal(err)
	}
	m.leaseTransport = unavailable
	dir := t.TempDir()
	t.Setenv("BOREALIS_TRAEFIK_DYNAMIC_CONFIG_DIR", dir)
	t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "true")
	t.Setenv("BOREALIS_SCHEDULER_LEADERSHIP_ELIGIBLE", "true")
	stale := filepath.Join(dir, "site-worker-"+newClusterUUID()+".yml")
	if err := os.WriteFile(stale, []byte("retired worker"), 0600); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- m.run(runCtx) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(2 * time.Second):
			t.Error("scheduler did not stop")
		}
	}()
	deadline := time.Now().Add(4 * time.Second)
	for {
		_, err := os.Stat(stale)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("retired route still present during failed election: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSchedulerPostgresStandbyWorkerRouteSync(t *testing.T) {
	m, ctx, _ := schedulerOwnershipFixture(t)
	t.Run("future one-time job waits for its scheduled minute", func(t *testing.T) {
		jobID := schedulerReviewJob(t, m, ctx)
		due := time.Date(2026, 12, 12, 18, 3, 0, 0, time.UTC).Unix()
		for _, minute := range []int64{due - 120, due - 60, due} {
			got, err := m.resolveOccurrenceForTick(ctx, jobID, "once", &due, nil, minute)
			if err != nil || (minute < due && got != nil) || (minute == due && (got == nil || *got != due)) {
				t.Fatalf("minute %d: occurrence %v for due %d, err %v", minute, got, due, err)
			}
		}
	})
	// A failed target lookup must leave the run eligible for a later tick.
	// Genuine legacy runs without target rows retain their original site-zero behavior.
	missing, err := m.siteTargetRowsForRun(ctx, -1)
	if err != nil || len(missing) != 1 || missing[0] == nil {
		t.Fatalf("legacy run with no target rows: %v, %v", missing, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if sites, err := m.siteTargetRowsForRun(canceled, -1); err == nil || sites != nil {
		t.Fatalf("failed target read was accepted as an unassigned run: %v, %v", sites, err)
	}
	leader, edge := t.TempDir(), t.TempDir()
	t.Setenv("BOREALIS_TRAEFIK_DYNAMIC_CONFIG_DIR", leader)
	site := int64(8215911)
	guid := schedulerK3sSiteWorkerGUID(site)
	defer m.store.db.ExecContext(ctx, `DELETE FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1`, guid)
	name := "site-worker-" + guid + ".yml"
	t.Setenv("BOREALIS_DEPLOYMENT_PROFILE_RANK", "2")
	meta := schedulerWorkerRouteMetadataForHost(guid, "10.43.21.4", 58432, 61012, "borealis-operator")
	snapshot := schedulerAdmissionSnapshot(site)
	snapshot["name"] = siteWorkerPodNameForSite(site)
	meta[schedulerWorkerPlacementKey] = schedulerWorkerPlacement(snapshot)
	if err := seedSchedulerWorkerRoute(t, m, ctx, guid, siteWorkerPodNameForSite(site), site, 58432, meta); err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join(leader, name))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("BOREALIS_TRAEFIK_DYNAMIC_CONFIG_DIR", edge)
	path := filepath.Join(edge, name)
	other := filepath.Join(edge, "core.yml")
	if err := os.WriteFile(other, []byte("core"), 0644); err != nil {
		t.Fatal(err)
	}
	sync := func() {
		t.Helper()
		if err := m.syncClusterWorkerRoutes(ctx); err != nil {
			t.Fatal(err)
		}
	}
	check := func() {
		t.Helper()
		got, err := os.ReadFile(path)
		if err != nil || string(got) != string(want) {
			t.Fatalf("route differs from scheduler, read error %v", err)
		}
	}
	t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "1")
	checkAssignment := func(want bool) {
		t.Helper()
		assignment, err := heartbeatWorkerAssignment(ctx, m.store.db, site)
		if err != nil || (assignment != nil) != want || (want && (assignment["worker_guid"] != guid || assignment["site_id"] != site)) {
			t.Fatalf("heartbeat assignment %v want current=%v: %v", assignment, want, err)
		}
		route, err := fetchAgentWorkerRoute(ctx, m.store.db, site)
		if err != nil || (route != nil) != want || (route != nil && route.WorkerGUID != guid) {
			t.Fatalf("Agent and operator route mismatch: %v, %v", route, err)
		}
	}
	absent := func() {
		t.Helper()
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("withdrawn worker route remains: %v", err)
		}
	}
	checkScript := pendingWorkerScriptCheck(t, m, ctx, site, "no_expire")
	checkExpired := pendingWorkerScriptCheck(t, m, ctx, site, "1m")
	checkScript(0, scheduledStatusPending, 0)
	checkExpired(60, scheduledStatusExpired, 0)
	checkAssignment(false)
	sync()
	absent()
	removeNode := seedAdmissionPeer(t, m.store, ctx, "engine-one", "192.0.2.71")
	t.Cleanup(removeNode)
	checkScript(70, scheduledStatusPending, 1)
	checkScript(80, scheduledStatusPending, 1)
	checkExpired(80, scheduledStatusExpired, 0)
	checkAssignment(true)
	sync()
	check()
	// A second site on another member remains routable through the first
	// site's drain. The same SQL generations survive withdrawal and restore.
	secondSite := site + 1
	secondGUID := schedulerK3sSiteWorkerGUID(secondSite)
	t.Cleanup(seedAdmissionPeer(t, m.store, ctx, "engine-two", "192.0.2.72"))
	defer m.store.db.ExecContext(ctx, `DELETE FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1`, secondGUID)
	secondSnapshot := schedulerAdmissionSnapshot(secondSite)
	secondSnapshot["name"], secondSnapshot["node_name"] = siteWorkerPodNameForSite(secondSite), "engine-two"
	secondMeta := schedulerWorkerRouteMetadataForHost(secondGUID, "10.43.21.5", 58433, 61013, "borealis-operator")
	secondMeta[schedulerWorkerPlacementKey] = schedulerWorkerPlacement(secondSnapshot)
	owner := schedulerTestOwner(t, m, ctx, "drain/"+newClusterUUID())
	if err := seedSchedulerWorkerRoute(t, m, owner, secondGUID, siteWorkerPodNameForSite(secondSite), secondSite, 58433, secondMeta); err != nil {
		t.Fatal(err)
	}
	secondPath := filepath.Join(edge, "site-worker-"+secondGUID+".yml")
	setState := func(state string) {
		t.Helper()
		if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.cluster_nodes SET application_state=$1 WHERE node_name='engine-one'`, state); err != nil {
			t.Fatal(err)
		}
	}
	sync()
	healthy, err := os.ReadFile(secondPath)
	if err != nil {
		t.Fatal(err)
	}
	// Prefer the first site by timestamp, then verify that Engine-scoped work
	// can use only the eligible site while site-scoped work never crosses over.
	if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_worker_routes SET updated_at=updated_at+3600 WHERE worker_guid=$1`, guid); err != nil {
		t.Fatal(err)
	}
	setState("drained")
	if route, err := m.store.watchdogAnsibleRoute(ctx, nil); err != nil || route == nil || route.SiteID != secondSite {
		t.Fatalf("Engine-side work selected a drained route: %v, %v", route, err)
	}
	if route, err := m.store.watchdogAnsibleRoute(ctx, &site); err == nil || route != nil {
		t.Fatal("site-scoped work escaped the drain")
	}
	checkAssignment(false)
	sync()
	absent()
	if got, err := os.ReadFile(secondPath); err != nil || string(healthy) != string(got) {
		t.Fatal("drain affected another site", err)
	}
	setState("active")
	sync()
	checkAssignment(true)
	check()
	// An extra active row is ambiguous even when its own placement is missing.
	foreign := newClusterUUID()
	defer m.store.db.ExecContext(ctx, `DELETE FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1`, foreign)
	if _, err := m.store.db.ExecContext(ctx, `INSERT INTO engine.job_scheduler_worker_routes(worker_guid,site_id,container_name,route_name,route_path_prefix,route_file_path,upstream_scheme,upstream_host,upstream_port,status,generation,metadata_json,created_at,updated_at)
	SELECT $2,site_id,$2,$2,route_path_prefix,route_file_path,upstream_scheme,upstream_host,upstream_port,'active',1,'{}',1,1 FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1`, guid, foreign); err != nil {
		t.Fatal(err)
	}
	checkAssignment(false)
	sync()
	absent()
	if _, err := m.store.db.ExecContext(ctx, `DELETE FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1`, foreign); err != nil {
		t.Fatal(err)
	}
	sync()
	check()
	// A malformed desktop destination also makes the HTTP/socket route
	// unavailable. The Agent can still heartbeat and the other site stays up.
	if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_worker_routes SET metadata_json=jsonb_set(metadata_json::jsonb,'{remote_desktop_guacamole,host}','"localhost"')::text WHERE worker_guid=$1`, guid); err != nil {
		t.Fatal(err)
	}
	checkAssignment(false)
	sync()
	absent()
	if got, err := os.ReadFile(secondPath); err != nil || string(healthy) != string(got) {
		t.Fatal("invalid route affected another site", err)
	}
	if err := seedSchedulerWorkerRoute(t, m, owner, guid, siteWorkerPodNameForSite(site), site, 58432, meta); err != nil {
		t.Fatal(err)
	}
	checkAssignment(true)
	sync()
	check()
	stamp := time.Unix(100, 0)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	sync()
	if info, err := os.Stat(path); err != nil || !info.ModTime().Equal(stamp) {
		t.Fatal("unchanged route was rewritten", err)
	}
	if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_worker_routes SET status='retired' WHERE worker_guid=$1`, guid); err != nil {
		t.Fatal(err)
	}
	checkAssignment(false)
	lock, err := m.store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackQuietly(lock)
	if _, err := lock.ExecContext(ctx, "LOCK TABLE engine.job_scheduler_worker_routes IN ROW EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	if err := m.syncClusterWorkerRoutes(ctx); err == nil {
		t.Fatal("published during conflicting route transaction")
	}
	check()
	rollbackQuietly(lock)
	broken, cancel := context.WithCancel(ctx)
	cancel()
	if err := m.syncClusterWorkerRoutes(broken); err == nil {
		t.Fatal("accepted interrupted snapshot")
	}
	check()
	sync()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("retired route still present", err)
	}
	// An older worker can reactivate SQL after retirement. The retired
	// incarnation's observation cannot authorize the new generation.
	if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_worker_routes SET status='active', generation=generation+1 WHERE worker_guid=$1`, guid); err != nil {
		t.Fatal(err)
	}
	checkAssignment(false)
	sync()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("heartbeat restored stale route", err)
	}
	t.Setenv("BOREALIS_TRAEFIK_DYNAMIC_CONFIG_DIR", leader)
	t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "1")
	if err := seedSchedulerWorkerRoute(t, m, ctx, guid, siteWorkerPodNameForSite(site), site, 58432, meta); !errors.Is(err, errSchedulerOwnershipLost) {
		t.Fatalf("unowned update: %v", err)
	}
	for _, retire := range []func() error{
		func() error { return m.stopWorker(ctx, guid, schedulerWorkerStatusLost) },
		func() error { return m.markLostWorkers(ctx) },
		func() error { return m.markMissingWorkersLost(ctx, nil) },
		func() error { return m.pruneWorkerAdmissionHistory(ctx, 1) },
	} {
		if err := retire(); !errors.Is(err, errSchedulerOwnershipLost) {
			t.Fatalf("unowned retirement: %v", err)
		}
	}
	if err := seedSchedulerWorkerRoute(t, m, owner, guid, siteWorkerPodNameForSite(site), site, 58432, meta); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BOREALIS_TRAEFIK_DYNAMIC_CONFIG_DIR", edge)
	sync()
	check()
	if got, err := os.ReadFile(other); err != nil || string(got) != "core" {
		t.Fatal("unrelated file changed", err)
	}
}

func TestClusterWorkerRouteUsesSharedTLS(t *testing.T) {
	t.Setenv("BOREALIS_ACME_EMAIL", "operator@example.test")
	for _, tc := range []struct {
		cluster  string
		resolver bool
	}{{"0", true}, {"1", false}} {
		t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", tc.cluster)
		lines := strings.Join(schedulerRouteTLSLines("engine.example.test"), "\n")
		if strings.Contains(lines, "certResolver:") != tc.resolver {
			t.Fatalf("cluster=%s TLS = %s", tc.cluster, lines)
		}
	}
}
