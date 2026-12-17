package main

import (
	"context"
	"testing"
	"time"
)

func TestPressurePolicy(t *testing.T) {
	now := time.Now()
	src := engineLoad{"one", "a", usage{9, 40}, usage{10, 100}, now}
	dst := engineLoad{"two", "b", usage{4, 40}, usage{10, 100}, now}
	plan := proposeMove(src, dst, usage{1, 5}, usage{2, 10}, "old")
	if plan.UID == "" {
		t.Fatal("missing relief")
	}
	for _, tc := range []struct {
		name           string
		source, target engineLoad
		used           usage
	}{
		{"no pressure", dst, src, usage{1, 5}}, {"original node", src, src, usage{1, 5}}, {"missing", src, dst, usage{}}, {"idle CPU", src, dst, usage{.01, 10}}, {"no headroom", src, engineLoad{Name: "third", Used: usage{4, 68}, Capacity: src.Capacity}, usage{1, 5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if proposeMove(tc.source, tc.target, tc.used, usage{2, 10}, "old").UID != "" {
				t.Fatal("unsafe move")
			}
		})
	}
	var w pressureWindow
	if w.observe(plan, now) || w.observe(plan, now) || w.observe(movePlan{}, now.Add(time.Second)) {
		t.Fatal("spike")
	}
	for i := 0; i <= 3; i++ {
		if w.observe(plan, now.Add(time.Duration(30*i)*time.Second)) != (i == 3) {
			t.Fatal(i)
		}
	}
	if w.observe(plan, now.Add(150*time.Second)) {
		t.Fatal("gap counted")
	}
	pod := map[string]any{"uid": "new", "node_name": "two", "ready": true, "created_at": now.Unix() - 90}
	if plan.recovered(pod, src) {
		t.Fatal("no relief")
	}
	src.Used[0] = 8
	if !plan.recovered(pod, src) || agentsReturned([]string{"original"}, []string{"another"}) {
		t.Fatal("verification")
	}
	for k, v := range map[string]any{"uid": "old", "node_name": "one", "ready": false, "created_at": now.Unix()} {
		bad := copyMap(pod)
		bad[k] = v
		if plan.recovered(bad, src) {
			t.Fatal(k)
		}
	}
	if _, ok := metricTime(map[string]any{"timestamp": now.Add(-time.Minute).Format(time.RFC3339), "window": "15s"}, now); ok {
		t.Fatal("stale")
	}
}
func TestPressurePostgres(t *testing.T) {
	m, ctx, _ := schedulerOwnershipFixture(t)
	t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "1")
	t.Setenv("BOREALIS_DEPLOYMENT_PROFILE_RANK", "1")
	const site int64 = 8192694
	s := schedulerAdmissionSnapshot(site)
	guid := schedulerK3sSiteWorkerGUID(site)
	s["name"] = siteWorkerPodNameForSite(site)
	owner := schedulerTestOwner(t, m, ctx, "pressure/"+newClusterUUID())
	defer m.store.db.ExecContext(ctx, "DELETE FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1", guid)
	defer m.store.db.ExecContext(ctx, "DELETE FROM engine.job_scheduler_workers WHERE worker_guid=$1", guid)
	meta := schedulerWorkerRouteMetadataForHost(guid, "10.43.2.8", 60022, 61012, "borealis-operator")
	meta[schedulerWorkerPlacementKey] = schedulerWorkerPlacement(s)
	upsert := func() error {
		return m.upsertWorker(owner, guid, cleanText(s["name"]), site, schedulerWorkerObservation{status: schedulerWorkerStatusRunning, phase: "Running"}, 60022, meta)
	}
	if err := upsert(); err != nil {
		t.Fatal(err)
	}
	p := movePlan{UID: cleanText(s["uid"]), From: "engine-one", To: "engine-two", Started: time.Now().Unix()}
	move := func(c context.Context) error {
		tx, err := m.beginWorkerRouteMutation(c)
		if err != nil {
			return err
		}
		defer rollbackQuietly(tx)
		if err := withdrawPressureWorker(c, tx, s, p); err != nil {
			return err
		}
		return tx.Commit()
	}
	checkIdle := func(want int) {
		tx, err := m.beginWorkerRouteMutation(owner)
		if err != nil {
			t.Fatal(err)
		}
		defer rollbackQuietly(tx)
		eligible, err := idlePressurePods(owner, tx, []map[string]any{s})
		if err != nil || len(eligible) != want {
			t.Fatal("idle filter", err, len(eligible), want)
		}
		if pressureCohort(owner, tx, nil) {
			t.Fatal("accepted unverified cohort")
		}
	}
	checkIdle(1)
	if move(ctx) == nil {
		t.Fatal("stale owner")
	}
	query := func(q string) {
		if _, err := m.store.db.ExecContext(ctx, q, guid); err != nil {
			t.Fatal(err)
		}
	}
	query(`UPDATE engine.job_scheduler_workers SET claimed_count=1 WHERE worker_guid=$1`)
	checkIdle(0)
	if move(owner) == nil {
		t.Fatal("claimed")
	}
	query(`UPDATE engine.job_scheduler_workers SET claimed_count=0 WHERE worker_guid=$1`)
	query(`UPDATE engine.job_scheduler_worker_routes SET metadata_json=jsonb_set(metadata_json::jsonb,'{worker_admission}','{"version":1,"operations":{"a":{"kind":"shell"}}}')::text WHERE worker_guid=$1`)
	checkIdle(0)
	if move(owner) == nil {
		t.Fatal("interactive or uncertain")
	}
	query(`UPDATE engine.job_scheduler_worker_routes SET metadata_json=(metadata_json::jsonb-'worker_admission')::text WHERE worker_guid=$1`)
	if err := move(owner); err != nil {
		t.Fatal(err)
	}
	if move(owner) == nil || upsert() == nil || m.pressurePreference(owner, guid) != p.To {
		t.Fatal("exclusive reservation")
	}
	s["uid"] = newClusterUUID()
	meta[schedulerWorkerPlacementKey] = schedulerWorkerPlacement(s)
	if err := upsert(); err != nil {
		t.Fatal(err)
	}
	if m.pressurePreference(owner, guid) != "" {
		t.Fatal("sticky preference")
	}
}

func TestPressureMeasurementIdentityAndCooldown(t *testing.T) {
	t.Setenv("BOREALIS_DEPLOYMENT_PROFILE_RANK", "1")
	now := time.Now()
	loads := map[string]engineLoad{}
	for _, name := range []string{"engine-one", "engine-two", "engine-three"} {
		loads[name] = engineLoad{name, newClusterUUID(), usage{2, 40}, usage{10, 100}, now}
	}
	src := loads["engine-one"]
	src.Used[0] = 9
	loads[src.Name] = src
	pod := schedulerAdmissionSnapshot(123)
	pod["operator_launch_image"] = schedulerDesiredSiteWorkerImage()
	pod["configured_image"] = pod["operator_launch_image"]
	pod["ready"], pod["kubernetes_phase"], pod["worker_signing_keys_hidden"] = true, "Running", true
	metric := map[string]any{"timestamp": now.Format(time.RFC3339Nano), "window": "15s", "source": "metrics.k8s.io", "cpu_usage_cores": 1.0, "cpu_limit_cores": 2.0, "memory_usage_bytes": 3, "memory_limit_bytes": 10}
	pod["kubernetes_metrics"] = metric
	pod["created_at"] = now.Unix() - 90
	test := func() movePlan { p, _, _ := pressureCandidate(loads, []map[string]any{pod}, now); return p }
	p := test()
	if p.UID == "" || p.To == "engine-one" {
		t.Fatal("no target")
	}
	p.Verified = now.Unix()
	if !p.cooling(now.Add(599*time.Second)) || p.cooling(now.Add(600*time.Second)) {
		t.Fatal("cooldown")
	}
	pod["created_at"] = now.Unix() - 4
	if test().UID != "" {
		t.Fatal("prior Pod measurement reused")
	}
	pod["created_at"] = now.Unix() - 90
	delete(metric, "memory_usage_bytes")
	if test().UID != "" {
		t.Fatal("incomplete measurement")
	}
}
