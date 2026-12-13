package main

import (
	"errors"
	"testing"
	"time"
)

func TestSchedulerPostgresScriptResults(t *testing.T) {
	m, ctx, insert := schedulerOwnershipFixture(t)
	db := m.store.db
	owner := schedulerTestOwner(t, m, ctx, "script-results/"+newClusterUUID())
	now := time.Now().Unix()
	job := schedulerReviewJob(t, m, ctx)
	var run int64
	if err := db.QueryRowContext(ctx, `INSERT INTO engine.scheduled_job_runs(job_id,status,started_ts) VALUES($1,'Running',$2) RETURNING id`, job, now).Scan(&run); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	addActivity := func() int64 {
		t.Helper()
		var id int64
		if err := db.QueryRowContext(ctx, `INSERT INTO engine.activity_history(hostname,script_path,script_name,script_type,ran_at,status) VALUES('fixture','fixture','fixture','shell',$1,'Running') RETURNING id`, now).Scan(&id); err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO engine.scheduled_job_run_activity(run_id,activity_id,component_kind) VALUES($1,$2,'script')`, run, id)
		t.Cleanup(func() {
			if _, err := db.ExecContext(ctx, `DELETE FROM engine.activity_history WHERE id=$1`, id); err != nil {
				t.Error(err)
			}
		})
		return id
	}
	first, second := addActivity(), addActivity()
	work := insert(schedulerKindScheduledRun, "{}")
	exec(`UPDATE engine.job_scheduler_work_items SET run_id=$1 WHERE id=$2`, run, work)
	assertStatus := func(want string) {
		t.Helper()
		if err := m.reconcileRunningScheduledRuns(owner, now); err != nil {
			t.Fatal(err)
		}
		var got string
		if err := db.QueryRowContext(ctx, `SELECT status FROM engine.scheduled_job_runs WHERE id=$1`, run).Scan(&got); err != nil || got != want {
			t.Fatalf("run status %q, want %q, err %v", got, want, err)
		}
	}
	exec(`UPDATE engine.activity_history SET status='Success',finished_at=$1 WHERE id=$2`, now, first)
	assertStatus("Running")
	exec(`UPDATE engine.activity_history SET status='Failed',finished_at=$1 WHERE id=$2`, now, second)
	assertStatus("Running")
	exec(`UPDATE engine.job_scheduler_work_items SET status='succeeded' WHERE id=$1`, work)
	exec(`UPDATE engine.activity_history SET metadata_json='{"worker_operation":{"version":1}}' WHERE id=$1`, first)
	assertStatus("Running")
	op := map[string]any{"version": 1, "job_id": first, "site_id": 1, "route_generation": 1, "pod_uid": newClusterUUID(), "worker_guid": newClusterUUID(), "node_name": "node01", "kind": "quick_job_run", "token": "0123456789abcdef0123456789abcdef", "agent_guid": "12345678-1234-4123-8123-1234567890AB", "grant_nonce": "0123456789abcdef0123456789abcdef", "receipt_sha256": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
	exec(`UPDATE engine.activity_history SET metadata_json=$1 WHERE id=$2`, mustJSON(map[string]any{"worker_operation": op}), first)
	if err := m.reconcileRunningScheduledRuns(ctx, now); !errors.Is(err, errSchedulerOwnershipLost) {
		t.Fatalf("missing leadership: %v", err)
	}
	assertStatus("Running") // A well-shaped digest alone does not establish a matching result.
	const output = "fixture script output"
	digest, err := schedulerTerminalReceiptDigest(first, "Success", output, "", op["token"].(string))
	if err != nil {
		t.Fatal(err)
	}
	op["receipt_sha256"] = digest
	exec(`UPDATE engine.activity_history SET stdout='partial',stderr='',metadata_json=$1 WHERE id=$2`, mustJSON(map[string]any{"worker_operation": op}), first)
	assertStatus("Running")
	exec(`UPDATE engine.activity_history SET stdout=$1,status='Failed' WHERE id=$2`, output, first)
	assertStatus("Running")
	exec(`UPDATE engine.activity_history SET status='Success' WHERE id=$1`, first)
	assertStatus("Failed")
	exec(`UPDATE engine.activity_history SET status='Success' WHERE id=$1`, second)
	assertStatus("Failed")
	// The playbook worker commits the activity and recap, then may disappear.
	// Only the elected scheduler can settle the linked run and retain its error.
	exec(`UPDATE engine.scheduled_job_runs SET status='Running',finished_ts=NULL,error=NULL WHERE id=$1`, run)
	exec(`UPDATE engine.scheduled_job_run_activity SET component_kind='ansible' WHERE run_id=$1`, run)
	exec(`UPDATE engine.activity_history SET status='Timed Out',stderr='playbook timed out',metadata_json='{}' WHERE id=$1`, second)
	assertStatus("Timed Out")
	var reason string
	if err := db.QueryRowContext(ctx, `SELECT error FROM engine.scheduled_job_runs WHERE id=$1`, run).Scan(&reason); err != nil || reason != "playbook timed out" {
		t.Fatal("lost playbook result", reason, err)
	}
}

func TestSchedulerPostgresHistoryTakeover(t *testing.T) {
	m, ctx, _ := schedulerOwnershipFixture(t)
	db := m.store.db
	old := schedulerTestOwner(t, m, ctx, "history-old/"+newClusterUUID())
	job := schedulerReviewJob(t, m, ctx)
	t.Setenv("BOREALIS_JOB_HISTORY_DAYS", "1")
	// Use a cutoff near the epoch to keep unrelated modern test history intact.
	const now = 86410
	addRun := func(status string, started int) int64 {
		t.Helper()
		var id int64
		if err := db.QueryRowContext(ctx, `INSERT INTO engine.scheduled_job_runs(job_id,status,started_ts) VALUES($1,$2,$3) RETURNING id`, job, status, started).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	addActivity := func(run int64, metadata string) int64 {
		t.Helper()
		var id int64
		if err := db.QueryRowContext(ctx, `INSERT INTO engine.activity_history(hostname,script_path,script_name,script_type,ran_at,status,metadata_json) VALUES('fixture','fixture','fixture','shell',1,'Running',$1) RETURNING id`, metadata).Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := db.ExecContext(ctx, `DELETE FROM engine.activity_history WHERE id=$1`, id); err != nil {
				t.Error(err)
			}
		})
		if _, err := db.ExecContext(ctx, `INSERT INTO engine.scheduled_job_run_activity(run_id,activity_id,component_kind) VALUES($1,$2,'script')`, run, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	pending := addRun("Running", 1)
	unresolved := addRun("Timed Out", 1)
	waiting := addActivity(unresolved, `{"worker_operation":{"version":1}}`)
	expired := addRun("Success", 1)
	fresh := addRun("Failed", now)
	if _, err := db.ExecContext(ctx, `UPDATE engine.cluster_application_leases SET expires_at=0 WHERE name='scheduler-leader'`); err != nil {
		t.Fatal(err)
	}
	leader := schedulerTestOwner(t, m, ctx, "history-new/"+newClusterUUID())
	if err := m.reconcileScheduledTerminalActivities(old, now); !errors.Is(err, errSchedulerOwnershipLost) {
		t.Fatalf("former scheduler updated activity: %v", err)
	}
	if err := m.purgeOldScheduledRuns(old, now); !errors.Is(err, errSchedulerOwnershipLost) {
		t.Fatalf("former scheduler removed history: %v", err)
	}
	if err := m.reconcileScheduledTerminalActivities(leader, now); err != nil {
		t.Fatal(err)
	}
	if err := m.purgeOldScheduledRuns(leader, now); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int64]bool{pending: true, unresolved: true, expired: false, fresh: true} {
		var exists bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM engine.scheduled_job_runs WHERE id=$1)`, id).Scan(&exists); err != nil || exists != want {
			t.Fatalf("run %d exists=%v want=%v err=%v", id, exists, want, err)
		}
	}
	var status string
	if err := db.QueryRowContext(ctx, `SELECT h.status FROM engine.scheduled_job_run_activity l JOIN engine.activity_history h ON h.id=l.activity_id WHERE l.run_id=$1 AND l.activity_id=$2`, unresolved, waiting).Scan(&status); err != nil || status != "Timed Out" {
		t.Fatalf("retained activity status=%q err=%v", status, err)
	}
}
