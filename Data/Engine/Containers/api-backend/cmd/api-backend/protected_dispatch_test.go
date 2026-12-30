package main

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"
)

// A live Worker charge survives loss of the scheduler's HTTP reply. A new
// leader can settle the matching Agent receipt without adopting the dispatch.
func testProtectedScheduledReceipt(t *testing.T, ctx context.Context, db, pool *sql.DB, w expansionWriter, q workerEffect) {
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	leader := "receipt/" + newClusterUUID()
	now := time.Now().Unix()
	exec("INSERT INTO engine.cluster_application_leases(name,holder,expires_at,updated_at) VALUES('scheduler-leader',$1,$2,$3)", leader, now+30, now)
	defer exec("DELETE FROM engine.cluster_application_leases WHERE name='scheduler-leader' AND holder=$1", leader)
	owner := settlementContext(context.WithValue(ctx, schedulerOwnerContextKey{}, leader))
	m := goSchedulerManager{cfg: gatewayConfig{protected: &w}, store: &postgresOperatorStore{db: pool}}
	report := schedulerAgentResult{Site: q.Site, Pod: q.Pod, Generation: q.Generation, Agent: strings.ToUpper(newClusterUUID()), Token: strings.ReplaceAll(newClusterUUID(), "-", ""), Status: "Completed", Stdout: "fixture"}
	host := "dispatch-" + newClusterUUID()
	exec("INSERT INTO engine.sites(id,name) VALUES($1,$2)", q.Site, host)
	defer exec("DELETE FROM engine.sites WHERE id=$1 AND name=$2", q.Site, host)
	exec("INSERT INTO engine.devices(guid,hostname,agent_id,status,last_seen) VALUES($1,$2,$3,'active',$4)", report.Agent, host, host+"_"+report.Agent+"_SYSTEM", now)
	defer exec("DELETE FROM engine.devices WHERE guid=$1", report.Agent)
	exec("INSERT INTO engine.device_sites(device_hostname,site_id,assigned_at) VALUES($1,$2,$3)", host, q.Site, now)
	defer exec("DELETE FROM engine.device_sites WHERE device_hostname=$1", host)
	exec("INSERT INTO engine.job_scheduler_workers(worker_guid,container_name,site_id,status,started_at,last_seen_at,claimed_count,created_at,updated_at) VALUES($1,$2,$3,'running',1,1,1,1,1)", q.Worker, siteWorkerPodNameForSite(q.Site), q.Site)
	defer exec("DELETE FROM engine.job_scheduler_workers WHERE worker_guid=$1", q.Worker)
	if err := db.QueryRowContext(ctx, "INSERT INTO engine.activity_history(hostname,script_name,script_path,status,ran_at) VALUES($1,'script','fixture','Running',1) RETURNING id", host).Scan(&report.Job); err != nil {
		t.Fatal(err)
	}
	defer exec("DELETE FROM engine.activity_history WHERE id=$1", report.Job)
	defer exec("DELETE FROM engine.job_scheduler_work_items WHERE kind=$1 AND site_id=$2", agentResultKind, q.Site)
	var id int64
	if err := db.QueryRowContext(ctx, `INSERT INTO engine.job_scheduler_work_items(kind,lane,payload_json,status,attempt_count,priority,available_at,created_at,updated_at)
 VALUES($1,'scheduled_job','{}','failed',1,1,1,1,1) RETURNING id`, schedulerKindScheduledRun).Scan(&id); err != nil {
		t.Fatal(err)
	}
	defer exec("DELETE FROM engine.job_scheduler_work_items WHERE id=$1", id)
	rec := schedulerExecutionRecord{ID: fmt.Sprintf("work:%d:script:0", id), State: "dispatching", Generation: 1, Holder: "previous/" + newClusterUUID(), ActivityID: report.Job, ResultID: fmt.Sprint(report.Job)}
	exec("UPDATE engine.job_scheduler_work_items SET payload_json=$1 WHERE id=$2", mustJSON(map[string]any{"executions": map[string]any{"script:0": rec}}), id)
	ref := map[string]any{"job_id": report.Job, "site_id": q.Site, "route_generation": q.Generation, "kind": "quick_job_run", "node_name": q.Node, "pod_uid": q.Pod, "agent_guid": report.Agent}
	op := copyMap(ref)
	op["version"], op["token"], op["grant_nonce"], op["worker_guid"] = 1, report.Token, strings.Repeat("a", 32), q.Worker
	meta := map[string]any{"scheduler_work_id": id, "scheduler_generation": 2, "scheduler_holder": rec.Holder, "scheduler_execution_id": rec.ID, "worker_operation": op}
	bind := func() {
		exec("UPDATE engine.activity_history SET metadata_json=$1 WHERE id=$2", mustJSON(meta), report.Job)
	}
	bind()
	exec(`UPDATE engine.job_scheduler_worker_routes SET metadata_json=jsonb_set(metadata_json::jsonb,'{worker_admission}',$2::jsonb)::text WHERE worker_guid=$1`, q.Worker, mustJSON(map[string]any{"version": 1, "operations": map[string]any{report.Token: ref}}))
	assertGate := func(want error) {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if got := settledExpansionEffects(ctx, tx, q.Installation); got != want {
			t.Fatalf("settlement mode got %v want %v", got, want)
		}
	}
	assertGate(errOutstandingReceipts)
	if done, err := report.submit(owner, pool); err != nil || done {
		t.Fatal("queue", done, err)
	}
	if err := m.processAgentResults(owner); err == nil {
		t.Fatal("mismatched generation acknowledged")
	}
	assertGate(errOutstandingReceipts)
	meta["scheduler_generation"] = rec.Generation
	bind()
	exec("UPDATE engine.job_scheduler_work_items SET available_at=0 WHERE kind=$1 AND site_id=$2", agentResultKind, q.Site)
	if err := m.processAgentResults(owner); err != nil {
		t.Fatal("settle", err)
	}
	if done, err := report.submit(owner, pool); err != nil || !done {
		t.Fatal("replay", done, err)
	}
	assertGate(nil)
	var state string
	if err := db.QueryRowContext(ctx, `SELECT payload_json::jsonb#>>'{executions,script:0,state}' FROM engine.job_scheduler_work_items WHERE id=$1`, id).Scan(&state); err != nil || state != "acknowledged" {
		t.Fatal("dispatch ledger", state, err)
	}

	// A lost response can reach the original sender after settlement.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	item := schedulerWorkItem{ID: id, Kind: schedulerKindScheduledRun, LeaseOwner: rec.Holder, AttemptCount: rec.Generation}
	script := withSchedulerExecution(ctx, "script:0")
	if !confirmedScriptReceipt(script, tx, item, report.Job) {
		t.Fatal("late response missed the matching terminal result")
	}
	item.AttemptCount++
	if confirmedScriptReceipt(script, tx, item, report.Job) {
		t.Fatal("different attempt accepted")
	}
	item.AttemptCount--
	if _, err := tx.ExecContext(ctx, "UPDATE engine.activity_history SET stderr='altered' WHERE id=$1", report.Job); err != nil {
		t.Fatal(err)
	}
	if confirmedScriptReceipt(script, tx, item, report.Job) {
		t.Fatal("changed terminal bytes accepted")
	}
}
