package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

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

func TestSchedulerPostgresStandbyWorkerRouteSync(t *testing.T) {
	m, ctx, _ := schedulerOwnershipFixture(t)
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
	if err := m.upsertWorkerRoute(ctx, guid, siteWorkerPodNameForSite(site), site, 58432, meta); err != nil {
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
	sync()
	check := func() {
		t.Helper()
		got, err := os.ReadFile(path)
		if err != nil || string(got) != string(want) {
			t.Fatalf("route differs from scheduler, read error %v", err)
		}
	}
	check()
	checkAssignment := func(want bool) {
		t.Helper()
		assignment, err := heartbeatWorkerAssignment(ctx, m.store.db, site)
		if err != nil || (assignment != nil) != want || (want && (assignment["worker_guid"] != guid || assignment["site_id"] != site)) {
			t.Fatalf("heartbeat assignment %v want current=%v: %v", assignment, want, err)
		}
	}
	checkAssignment(false)
	removeNode := seedAdmissionPeer(t, m.store, ctx, "engine-one", "192.0.2.71")
	t.Cleanup(removeNode)
	checkAssignment(true)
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
	if err := m.upsertWorkerRoute(ctx, guid, siteWorkerPodNameForSite(site), site, 58432, meta); !errors.Is(err, errSchedulerOwnershipLost) {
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
	owner := schedulerTestOwner(t, m, ctx, "scheduler-a/"+newClusterUUID())
	if err := m.upsertWorkerRoute(owner, guid, siteWorkerPodNameForSite(site), site, 58432, meta); err != nil {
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
