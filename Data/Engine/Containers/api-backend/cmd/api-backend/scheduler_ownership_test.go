package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func schedulerOwnershipFixture(t *testing.T) (*goSchedulerManager, context.Context, func(string, string) int64) {
	t.Helper()
	dsn := os.Getenv("BOREALIS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("BOREALIS_TEST_DATABASE_URL not configured")
	}
	store, ownershipDB, closeStore, err := openSchedulerStores(gatewayConfig{
		DatabaseURL: dsn, DBSSLMode: "disable", DBConnectTimeout: 2 * time.Second,
		DBMaxOpenConns: 5, DBMaxIdleConns: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeStore)
	db := store.db
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	m := &goSchedulerManager{store: store, ownershipDB: ownershipDB, leaseTransport: &postgresLeaseTransport{dsn: dsn}}
	if err := m.store.ensureClusterSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.ensureTables(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM engine.cluster_application_leases WHERE name='scheduler-leader'`); err != nil {
		t.Fatal(err)
	}
	var ids []int64
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		for _, id := range ids {
			_, _ = db.ExecContext(cleanupCtx, `DELETE FROM engine.job_scheduler_work_items WHERE id=$1`, id)
		}
		_, _ = db.ExecContext(cleanupCtx, `DELETE FROM engine.cluster_application_leases WHERE name='scheduler-leader'`)
	})
	insert := func(kind, payload string) int64 {
		t.Helper()
		var id int64
		now := time.Now().Unix()
		if err := db.QueryRowContext(ctx, `INSERT INTO engine.job_scheduler_work_items
			(kind,lane,payload_json,status,attempt_count,priority,available_at,created_at,updated_at)
			VALUES($1,'scheduled_job',$2,'queued',0,1,$3,$3,$3) RETURNING id`, kind, payload, now).Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		return id
	}
	return m, ctx, insert
}

func schedulerTestOwner(t *testing.T, m *goSchedulerManager, ctx context.Context, holder string) context.Context {
	t.Helper()
	owned, err := m.acquireSchedulerLeadership(ctx, holder, time.Now().Unix())
	if err != nil || !owned {
		t.Fatalf("acquire scheduler owner=%s owned=%v error=%v", holder, owned, err)
	}
	return context.WithValue(ctx, schedulerOwnerContextKey{}, holder)
}

func TestSchedulerPostgresOwnershipFences(t *testing.T) {
	m, ctx, insert := schedulerOwnershipFixture(t)
	ownerA := schedulerTestOwner(t, m, ctx, "scheduler-a/"+newClusterUUID())
	id := insert(schedulerKindScheduledRun, `{}`)
	first, err := m.claimNextKindWorkItem(ownerA, []string{schedulerKindScheduledRun})
	if err != nil || first == nil || first.ID != id || first.AttemptCount != 1 {
		t.Fatalf("initial claim=%+v err=%v", first, err)
	}
	var expires int64
	if err := m.store.db.QueryRowContext(ctx, `SELECT lease_expires_at FROM engine.job_scheduler_work_items WHERE id=$1`, id).Scan(&expires); err != nil {
		t.Fatal(err)
	}
	if remaining := expires - time.Now().Unix(); remaining > schedulerWorkLeaseSeconds || remaining < 50 {
		t.Fatalf("work ownership followed script duration: remaining=%d", remaining)
	}
	if owned, err := m.heartbeatWorkItem(ownerA, *first); err != nil || !owned {
		t.Fatalf("current heartbeat owned=%v err=%v", owned, err)
	}
	if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.cluster_application_leases SET expires_at=$1 WHERE name='scheduler-leader'`, time.Now().Unix()-1); err != nil {
		t.Fatal(err)
	}
	ownerB := schedulerTestOwner(t, m, ctx, "scheduler-b/"+newClusterUUID())
	if err := m.completeWorkItem(ownerA, *first, workStatusSucceeded, "late response"); !errors.Is(err, errSchedulerOwnershipLost) {
		t.Fatalf("former leader completion=%v", err)
	}
	if owned, err := m.heartbeatWorkItem(ownerA, *first); err != nil || owned {
		t.Fatalf("former leader renewed claim: owned=%v err=%v", owned, err)
	}
	staleCtx := context.WithValue(ownerA, schedulerWorkContextKey{}, *first)
	if err := m.beginSchedulerDispatch(staleCtx, "late-dispatch"); !errors.Is(err, errSchedulerOwnershipLost) {
		t.Fatalf("former owner dispatch admission=%v", err)
	}
	for name, write := range map[string]func() error{
		"run start":        func() error { return m.markScheduledRunRunning(staleCtx, 999999) },
		"run failure":      func() error { return m.failScheduledRun(staleCtx, 999999, "late failure") },
		"activity failure": func() error { return m.markScheduledActivityFailed(staleCtx, 999999, "late failure") },
		"patch result": func() error {
			return m.updateScheduledPatchRunStatus(staleCtx, 999999, 0, scheduledStatusFailed, "", "", "late result")
		},
		"maintenance result": func() error {
			return m.updateAgentMaintenanceRunStatus(staleCtx, 999999, scheduledStatusFailed, "", "late result")
		},
	} {
		if err := write(); !errors.Is(err, errSchedulerOwnershipLost) {
			t.Fatalf("former owner %s write=%v", name, err)
		}
	}
	if err := m.expireStaleLeases(ownerA); !errors.Is(err, errSchedulerOwnershipLost) {
		t.Fatalf("former owner recovery write=%v", err)
	}
	if err := m.expireStaleLeases(ownerB); err != nil {
		t.Fatal(err)
	}
	second, err := m.claimNextKindWorkItem(ownerB, []string{schedulerKindScheduledRun})
	if err != nil || second == nil || second.ID != id || second.AttemptCount != 2 || second.LeaseOwner == first.LeaseOwner {
		t.Fatalf("takeover claim=%+v err=%v", second, err)
	}
	staleGeneration := *second
	staleGeneration.AttemptCount--
	if err := m.completeWorkItem(ownerB, staleGeneration, workStatusSucceeded, "old generation"); !errors.Is(err, errSchedulerOwnershipLost) {
		t.Fatalf("old generation completion=%v", err)
	}
	if owned, err := m.heartbeatWorkItem(ownerB, staleGeneration); err != nil || owned {
		t.Fatalf("old generation heartbeat owned=%v err=%v", owned, err)
	}
	runningCtx, cancelRunning := context.WithCancel(ownerB)
	entered := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		finished <- m.runClaimedWork(runningCtx, *second, func(workCtx context.Context, _ schedulerWorkItem) error {
			close(entered)
			<-workCtx.Done()
			return workCtx.Err()
		})
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("owned work did not start")
	}
	cancelRunning()
	select {
	case err := <-finished:
		if !errors.Is(err, errSchedulerOwnershipLost) {
			t.Fatalf("canceled owner result=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("work outlived owner cancellation")
	}
	if err := m.completeWorkItem(ownerB, *second, workStatusSucceeded, ""); err != nil {
		t.Fatal(err)
	}
	if err := m.completeWorkItem(ownerA, *first, workStatusFailed, "late failure"); !errors.Is(err, errSchedulerOwnershipLost) {
		t.Fatalf("late failure replaced terminal result: %v", err)
	}
}

func TestSchedulerPostgresDispatchRecovery(t *testing.T) {
	m, ctx, insert := schedulerOwnershipFixture(t)
	owner := schedulerTestOwner(t, m, ctx, "scheduler-ledger/"+newClusterUUID())
	for _, acknowledge := range []bool{false, true} {
		t.Run(fmt.Sprintf("acknowledged=%v", acknowledge), func(t *testing.T) {
			id := insert(schedulerKindServiceAction, `{}`)
			item, err := m.claimNextKindWorkItem(owner, []string{schedulerKindServiceAction})
			if err != nil || item == nil || item.ID != id {
				t.Fatalf("claim=%+v err=%v", item, err)
			}
			workCtx := context.WithValue(owner, schedulerWorkContextKey{}, *item)
			if err := m.beginSchedulerDispatch(workCtx, "retained-execution"); err != nil {
				t.Fatal(err)
			}
			scope := schedulerSend{kind: item.Kind, result: "retained-execution"}
			if err := m.verifyScheduledSend(workCtx, schedulerSend{kind: item.Kind, result: "other-execution"}); !errors.Is(err, errSchedulerOwnershipLost) {
				t.Fatal("other reservation accepted", err)
			}
			if err := m.verifyScheduledSend(workCtx, scope); err != nil {
				t.Fatal("current reservation rejected", err)
			}
			if acknowledge {
				if err := m.acknowledgeSchedulerDispatch(workCtx, "retained-execution"); err != nil {
					t.Fatal(err)
				}
			}
			// Owner death after send, with or without its acknowledgement commit.
			if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_work_items SET lease_expires_at=$1 WHERE id=$2`, time.Now().Unix()-1, id); err != nil {
				t.Fatal(err)
			}
			if err := m.verifyScheduledSend(workCtx, scope); !errors.Is(err, errSchedulerOwnershipLost) {
				t.Fatal("expired owner admitted after reservation", err)
			}
			if err := m.expireStaleLeases(owner); err != nil {
				t.Fatal(err)
			}
			reclaimed, err := m.claimNextKindWorkItem(owner, []string{schedulerKindServiceAction})
			if err != nil || reclaimed == nil || reclaimed.AttemptCount != 2 {
				t.Fatalf("reclaim=%+v err=%v", reclaimed, err)
			}
			newCtx := context.WithValue(owner, schedulerWorkContextKey{}, *reclaimed)
			skipped, resumeErr := m.resumeSchedulerExecution(newCtx)
			if acknowledge && (resumeErr != nil || !skipped) {
				t.Fatalf("acknowledged execution was not reused: skipped=%v err=%v", skipped, resumeErr)
			}
			if !acknowledge && !errors.Is(resumeErr, errSchedulerOutcomeUnknown) {
				t.Fatalf("unacknowledged dispatch was replayable: %v", resumeErr)
			}
			if err := m.acknowledgeSchedulerDispatch(workCtx, "late-ack"); !errors.Is(err, errSchedulerOwnershipLost) {
				t.Fatalf("stale acknowledgement=%v", err)
			}
			if err := m.completeWorkItem(newCtx, *reclaimed, workStatusSucceeded, ""); err != nil {
				t.Fatal(err)
			}
			var status, detail string
			if err := m.store.db.QueryRowContext(ctx, `SELECT status,COALESCE(error,'') FROM engine.job_scheduler_work_items WHERE id=$1`, id).Scan(&status, &detail); err != nil {
				t.Fatal(err)
			}
			if !acknowledge && (status != workStatusFailed || !strings.Contains(detail, "execution outcome unknown")) {
				t.Fatalf("uncertainty hidden: status=%s detail=%s", status, detail)
			}
			if acknowledge && status != workStatusSucceeded {
				t.Fatalf("acknowledged dispatch status=%s", status)
			}
		})
	}
	t.Run("partial component replay", func(t *testing.T) {
		id := insert(schedulerKindServiceAction, `{}`)
		item, err := m.claimNextKindWorkItem(owner, []string{schedulerKindServiceAction})
		if err != nil || item == nil || item.ID != id {
			t.Fatalf("component claim=%+v err=%v", item, err)
		}
		oldCtx := context.WithValue(owner, schedulerWorkContextKey{}, *item)
		firstCtx := withSchedulerExecution(oldCtx, "script:0")
		if err := m.beginSchedulerDispatch(firstCtx, "activity:first"); err != nil {
			t.Fatal(err)
		}
		if err := m.acknowledgeSchedulerDispatch(firstCtx, "activity:first"); err != nil {
			t.Fatal(err)
		}
		if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_work_items SET lease_expires_at=$1 WHERE id=$2`, time.Now().Unix()-1, id); err != nil {
			t.Fatal(err)
		}
		if err := m.expireStaleLeases(owner); err != nil {
			t.Fatal(err)
		}
		reclaimed, err := m.claimNextKindWorkItem(owner, []string{schedulerKindServiceAction})
		if err != nil || reclaimed == nil || reclaimed.ID != id {
			t.Fatalf("component reclaim=%+v err=%v", reclaimed, err)
		}
		newCtx := context.WithValue(owner, schedulerWorkContextKey{}, *reclaimed)
		if skipped, err := m.resumeSchedulerExecution(withSchedulerExecution(newCtx, "script:0")); err != nil || !skipped {
			t.Fatalf("acknowledged component replayed: skipped=%v err=%v", skipped, err)
		}
		secondCtx := withSchedulerExecution(newCtx, "script:1")
		if skipped, err := m.resumeSchedulerExecution(secondCtx); err != nil || skipped {
			t.Fatalf("unsent component did not resume: skipped=%v err=%v", skipped, err)
		}
		if err := m.beginSchedulerDispatch(secondCtx, "activity:second"); err != nil {
			t.Fatal(err)
		}
		if err := m.beginSchedulerDispatch(secondCtx, "duplicate"); !errors.Is(err, errSchedulerOutcomeUnknown) {
			t.Fatalf("same generation admitted duplicate send: %v", err)
		}
		if err := m.acknowledgeSchedulerDispatch(secondCtx, "activity:second"); err != nil {
			t.Fatal(err)
		}
		if err := m.completeWorkItem(newCtx, *reclaimed, workStatusSucceeded, ""); err != nil {
			t.Fatal(err)
		}
	})
	legacy := insert(schedulerKindScheduledRun, `{}`)
	if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_work_items SET status='running',lease_owner='job-scheduler',lease_expires_at=$1 WHERE id=$2`, time.Now().Unix()+7200, legacy); err != nil {
		t.Fatal(err)
	}
	if err := m.expireStaleLeases(owner); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := m.store.db.QueryRowContext(ctx, `SELECT payload_json::jsonb->>'recovery_state' FROM engine.job_scheduler_work_items WHERE id=$1`, legacy).Scan(&state); err != nil || state != "outcome_unknown" {
		t.Fatalf("legacy claim replay state=%s err=%v", state, err)
	}
}

func TestSchedulerPostgresWorkflowDispatchRetainsIdentity(t *testing.T) {
	t.Run("outgoing identity", testSchedulerPostgresWorkflowDispatchIdentity)
	t.Run("trigger only", testSchedulerWorkflowOccurrence)
	for _, status := range []string{workflowStatusPending, workflowStatusRunning, workflowStatusSuccess, workflowStatusSkipped, workflowStatusWarning, workflowStatusFailed, workflowStatusTimedOut} {
		t.Run("recovery/"+status, func(t *testing.T) {
			testSchedulerPostgresWorkflowDispatchRecovery(t, status, "matching", 1, false)
		})
	}
	t.Run("recovery/acknowledged Pending", func(t *testing.T) {
		testSchedulerPostgresWorkflowDispatchRecovery(t, workflowStatusPending, "matching", 1, true)
	})
	for _, tc := range []struct {
		name     string
		identity string
		rows     int
	}{
		{"no run", "matching", 0},
		{"missing identity", "", 1},
		{"unrelated identity", "unrelated-execution", 1},
		{"duplicate identity", "matching", 2},
		{"wrong job", "foreign job", 1},
		{"wrong occurrence", "foreign occurrence", 1},
		{"wrong workflow", "foreign workflow", 1},
		{"wrong source", "foreign source", 1},
	} {
		t.Run("recovery/"+tc.name, func(t *testing.T) {
			testSchedulerPostgresWorkflowDispatchRecovery(t, workflowStatusFailed, tc.identity, tc.rows, false)
		})
	}
}

func bindWorkflowOccurrence(t *testing.T, ctx context.Context, m *goSchedulerManager, id int64) (int64, int64) {
	t.Helper()
	var jobID, scheduledRunID int64
	if err := m.store.db.QueryRowContext(ctx, `INSERT INTO engine.scheduled_jobs
		(name,components_json,targets_json,schedule_type,execution_context)
		VALUES('workflow-recovery-test','[]','[]','immediate','system') RETURNING id`).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = m.store.db.ExecContext(cleanupCtx, `DELETE FROM engine.workflow_runs WHERE scheduled_job_id=$1`, jobID)
		_, _ = m.store.db.ExecContext(cleanupCtx, `DELETE FROM engine.scheduled_jobs WHERE id=$1`, jobID)
	})
	if err := m.store.db.QueryRowContext(ctx, `INSERT INTO engine.scheduled_job_runs
		(job_id,status,started_ts) VALUES($1,'Running',$2) RETURNING id`, jobID, time.Now().Unix()).Scan(&scheduledRunID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_work_items SET run_id=$1,job_id=$2 WHERE id=$3`, scheduledRunID, jobID, id); err != nil {
		t.Fatal(err)
	}
	return jobID, scheduledRunID
}

func workflowWorkReceipt(t *testing.T, ctx context.Context, m *goSchedulerManager, id int64) (string, string, string) {
	t.Helper()
	var workStatus, executionState, resultID string
	if err := m.store.db.QueryRowContext(ctx, `SELECT status,payload_json::jsonb->'executions'->'work'->>'state',payload_json::jsonb->'executions'->'work'->>'result_id'
		FROM engine.job_scheduler_work_items WHERE id=$1`, id).Scan(&workStatus, &executionState, &resultID); err != nil {
		t.Fatal(err)
	}
	return workStatus, executionState, resultID
}

func testSchedulerPostgresWorkflowDispatchIdentity(t *testing.T) {
	t.Setenv("BOREALIS_OPERATOR_SECRET", "fixture-bridge")
	m, ctx, insert := schedulerOwnershipFixture(t)
	owner := schedulerTestOwner(t, m, ctx, "scheduler-workflow/"+newClusterUUID())
	for _, scenario := range []string{"started", "minimal", "skipped", "missing", "foreign", "fractional", "absent status", "wrong status", "wrong occurrence"} {
		t.Run(scenario, func(t *testing.T) {
			id := insert(schedulerKindScheduledWorkflowRun, `{"workflow_component":{"assembly_guid":"wf-123","id":"node-1"},"workflow_site_scope":{"site_id":7}}`)
			jobID, scheduledID := bindWorkflowOccurrence(t, ctx, m, id)
			execution := fmt.Sprintf("work:%d:work", id)
			// Exercise the real internal response envelope and PostgreSQL
			// acknowledgement. Include an ID beyond float64 precision.
			const runID = int64(9007199254740993)
			run := workflowRunPayload(workflowRunRow{
				ID:                 sql.NullInt64{Int64: runID, Valid: true},
				Status:             sql.NullString{String: workflowStatusPending, Valid: true},
				SourceType:         sql.NullString{String: "scheduled_job", Valid: true},
				WorkflowGUID:       sql.NullString{String: "wf-123", Valid: true},
				ScheduledJobID:     sql.NullInt64{Int64: jobID, Valid: true},
				ScheduledJobRunID:  sql.NullInt64{Int64: scheduledID, Valid: true},
				SourceMetadataJSON: sql.NullString{String: fmt.Sprintf(`{"scheduler_execution_id":%q}`, execution), Valid: true},
			})
			switch scenario {
			case "skipped":
				run["status"] = workflowStatusSkipped
			case "missing":
				delete(run, "id")
			case "foreign":
				run["source_metadata"] = map[string]any{"scheduler_execution_id": "foreign"}
			case "fractional":
				run["id"] = 1.5
			case "minimal":
				run = map[string]any{"id": runID, "status": workflowStatusPending}
			case "absent status":
				delete(run, "status")
			case "wrong status":
				run["status"] = workflowStatusSkipped
			case "wrong occurrence":
				run["scheduled_job_run_id"] = scheduledID + 1
			}
			store := &fakeWorkflowStore{startResult: workflowStartResult{
				RunID: runID, Payload: map[string]any{"started": scenario != "skipped", "run": run},
			}}
			item, err := m.claimNextKindWorkItem(owner, []string{schedulerKindScheduledWorkflowRun})
			if err != nil || item == nil || item.ID != id {
				t.Fatalf("workflow claim=%+v err=%v", item, err)
			}
			auth := testWorkflowAuth(store)
			mux := http.NewServeMux()
			mux.HandleFunc("/api/internal/job-scheduler/workflow/start", internalWorkflowStartHandler(auth))
			server := httptest.NewServer(mux)
			m.apiBase, m.secret, m.httpClient = server.URL, auth.verifier.secret, server.Client()
			err = m.runClaimedWork(owner, *item, m.runGlobalWorkItem)
			server.Close()
			if err != nil {
				t.Fatal(err)
			}
			if store.startReq.WorkflowGUID != "wf-123" || store.startReq.SourceMetadata["scheduler_execution_id"] != execution {
				t.Fatal("workflow lost durable identity")
			}
			status, state, result := workflowWorkReceipt(t, ctx, m, id)
			if stringInSet(scenario, "started", "skipped") {
				if status != workStatusSucceeded || state != "acknowledged" || result != fmt.Sprint(runID) {
					t.Fatalf("workflow acknowledgement status=%s execution=%s result=%s", status, state, result)
				}
			} else if status != workStatusFailed || state != "dispatching" || result != fmt.Sprintf("scheduled-run:%d", scheduledID) {
				t.Fatalf("ambiguous workflow lost uncertainty: status=%s execution=%s result=%s", status, state, result)
			}
		})
	}
}

// Run a target-free job through tick, dispatch and asynchronous workflow
// completion. The queue can report dispatch success before either mirror
// is terminal. A second tick for the same occurrence must have no effect.
func testSchedulerWorkflowOccurrence(t *testing.T) {
	m, ctx, _ := schedulerOwnershipFixture(t)
	exerciseSchedulerWorkflow(t, ctx, m)
}

func exerciseSchedulerWorkflow(t *testing.T, ctx context.Context, m *goSchedulerManager) {
	t.Helper()
	t.Setenv("BOREALIS_OPERATOR_SECRET", "fixture-bridge")
	owner := schedulerTestOwner(t, m, ctx, "scheduler-workflow/"+newClusterUUID())
	profile := operatorProfile{Username: "test-scheduler", Role: "Admin"}
	auth := testWorkflowAuth(&fakeWorkflowStore{})
	auth.store = m.store
	auth.timeout = 5 * time.Second
	mux := http.NewServeMux()
	mux.HandleFunc("/api/internal/job-scheduler/workflow/start", internalWorkflowStartHandler(auth))
	var handler http.Handler = mux
	if m.cfg.protected != nil {
		handler = runtimeAdmission(m.cfg, auth, handler)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	m.apiBase, m.secret, m.httpClient = server.URL, auth.verifier.secret, server.Client()
	name := "trigger-" + newClusterUUID()
	graph := map[string]any{"nodes": []any{map[string]any{"id": "only", "type": workflowNodeTriggerScheduled, "data": map[string]any{}}}, "edges": []any{}}
	// The real handler must retain the full graph without sending it back
	// through the smaller scheduler receipt reader.
	if m.cfg.protected == nil {
		graph["notes"] = strings.Repeat("x", (2<<20)+1)
	}
	assembly, status, err := m.store.importAssembly(ctx, map[string]any{
		"domain": "user", "document": map[string]any{"name": name, "type": "workflow", "workflow": graph},
	})
	guid := cleanText(assembly["assembly_guid"])
	if err != nil || status != http.StatusCreated || guid == "" {
		t.Fatal("import", status, err)
	}
	defer m.store.deleteAssembly(ctx, guid)
	job, status, err := m.store.createScheduledJob(ctx, profile, map[string]any{
		"name": name, "schedule_type": "immediately", "targets": []any{}, "enabled": true,
		"components": []any{map[string]any{"kind": "workflow", "assembly_guid": guid}},
	})
	jobID := coerceInt64(schedulerAnyMap(job["job"])["id"])
	if err != nil || status != http.StatusOK || jobID <= 0 {
		t.Fatal("create", status, err)
	}
	db := m.store.db
	defer db.ExecContext(ctx, "DELETE FROM engine.scheduled_jobs WHERE id=$1", jobID)
	defer db.ExecContext(ctx, "DELETE FROM engine.workflow_runs WHERE scheduled_job_id=$1", jobID)
	defer db.ExecContext(ctx, "DELETE FROM engine.job_scheduler_work_items WHERE job_id=$1", jobID)
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := queryScheduledJobRows(ctx, conn, &jobID)
	conn.Close()
	if err != nil || len(rows) != 1 || len(parseJSONArray(rows[0].TargetsJSON)) != 0 {
		t.Fatal("job", err)
	}
	now := time.Now().Unix()
	tick := func() {
		t.Helper()
		if err := m.processScheduledJobTick(owner, profile, rows[0], now, schedulerFloorMinute(now), nil); err != nil {
			t.Fatal("tick", err)
		}
		if err := m.processGlobalScheduledWork(owner); err != nil {
			t.Fatal("dispatch", err)
		}
	}
	tick()
	var receiptID int64
	timeout := time.Now().Add(4 * time.Second)
	for {
		var terminal bool
		err = db.QueryRowContext(ctx, `SELECT i.id, r.finished_ts IS NOT NULL FROM engine.job_scheduler_work_items i
		  JOIN engine.scheduled_job_runs r ON r.id=i.run_id AND r.job_id=i.job_id WHERE i.job_id=$1`, jobID).Scan(&receiptID, &terminal)
		if err != nil {
			t.Fatal("work and run", err)
		}
		if terminal {
			break
		}
		if time.Now().After(timeout) {
			status, state, result := workflowWorkReceipt(t, ctx, m, receiptID)
			t.Fatal("terminal timeout", status, state, result)
		}
		time.Sleep(25 * time.Millisecond)
	}
	tick()
	if m.cfg.protected == nil {
		var n int
		if err := db.QueryRowContext(ctx, "SELECT octet_length(graph_snapshot_json) FROM engine.workflow_runs WHERE scheduled_job_id=$1", jobID).Scan(&n); err != nil || n <= 2<<20 {
			t.Fatal("large snapshot", n, err)
		}
	}
	var matched bool
	err = db.QueryRowContext(ctx, `SELECT (SELECT count(*)=1 FROM engine.job_scheduler_work_items WHERE job_id=$1)
	   AND (SELECT count(*)=1 FROM engine.scheduled_job_runs WHERE job_id=$1)
	   AND (SELECT count(*)=1 FROM engine.workflow_runs WHERE scheduled_job_id=$1)
	   AND (SELECT count(*)=1 FROM engine.workflow_node_runs WHERE workflow_run_id=w.id)
	   AND NOT EXISTS (SELECT FROM engine.scheduled_job_run_targets WHERE run_id=r.id)
	   AND i.attempt_count=1 AND i.dedupe_key='scheduled-workflow:'||r.id||':0'
	   AND i.payload_json::jsonb->'executions'->'work'->>'execution_id'=w.source_metadata_json::jsonb->>'scheduler_execution_id'
	   AND i.payload_json::jsonb->'executions'->'work'->>'result_id'=w.id::text
	   AND i.payload_json::jsonb->'executions'->'work'->>'state'='acknowledged'
	   AND i.status='succeeded' AND w.workflow_guid=$3 AND w.source_type='scheduled_job'
	   AND w.status='Success' AND r.status='Success' AND w.finished_ts IS NOT NULL AND r.finished_ts IS NOT NULL
	   AND n.node_id='only' AND n.node_type=$4 AND n.status='Success'
	   FROM engine.job_scheduler_work_items i JOIN engine.scheduled_job_runs r ON i.run_id=r.id AND i.job_id=r.job_id
	   JOIN engine.workflow_runs w ON w.id=r.workflow_run_id AND w.scheduled_job_run_id=r.id AND w.scheduled_job_id=r.job_id
	   JOIN engine.workflow_node_runs n ON n.workflow_run_id=w.id WHERE i.job_id=$1 AND i.id=$2`, jobID, receiptID, guid, workflowNodeTriggerScheduled).Scan(&matched)
	if err != nil || !matched {
		t.Fatal("receipt and terminal mirror", err)
	}
}

func testSchedulerPostgresWorkflowDispatchRecovery(t *testing.T, status, identity string, rows int, acknowledged bool) {
	t.Helper()
	m, ctx, insert := schedulerOwnershipFixture(t)
	owner := schedulerTestOwner(t, m, ctx, "scheduler-workflow-recovery/"+newClusterUUID())
	id := insert(schedulerKindScheduledWorkflowRun, `{"workflow_component":{"assembly_guid":"wf-recovery"}}`)
	jobID, scheduledRunID := bindWorkflowOccurrence(t, ctx, m, id)
	item, err := m.claimNextKindWorkItem(owner, []string{schedulerKindScheduledWorkflowRun})
	if err != nil || item == nil || item.ID != id {
		t.Fatalf("workflow recovery claim=%+v err=%v", item, err)
	}
	oldCtx := context.WithValue(owner, schedulerWorkContextKey{}, *item)
	if err := m.beginSchedulerDispatch(oldCtx, "response-not-received"); err != nil {
		t.Fatal(err)
	}
	// Pending can persist before executor launch. A skipped run or execution
	// progress can also precede acknowledgement. Retain the real mirrored result.
	metadata := map[string]any{"scheduled_job_id": jobID, "scheduled_job_run_id": scheduledRunID}
	if identity == "matching" || strings.HasPrefix(identity, "foreign ") {
		metadata["scheduler_execution_id"] = fmt.Sprintf("work:%d:work", id)
	} else if identity != "" {
		metadata["scheduler_execution_id"] = identity
	}
	var workflowRunID int64
	for i := 0; i < rows; i++ {
		rowStatus := status
		if i > 0 {
			// A duplicate Pending row must not disappear behind a status filter.
			rowStatus = workflowStatusPending
		}
		err := m.store.withWorkflowConn(ctx, func(conn *sql.Conn) error {
			receipt, err := workflowInsertRun(ctx, conn, "wf-recovery", "Recovery test", "scheduled_job", metadata, map[string]any{}, rowStatus, "scheduler", time.Now().Unix(), "retained skip reason")
			if err != nil {
				return err
			}
			workflowRunID = receipt.ID.Int64
			if _, err := conn.ExecContext(ctx, `UPDATE engine.workflow_runs SET error='retained workflow diagnostic' WHERE id=$1`, workflowRunID); err != nil {
				return err
			}
			if rowStatus == workflowStatusPending {
				return nil
			}
			return workflowMirrorScheduledRun(ctx, conn, workflowRunID, metadata, rowStatus, "retained workflow diagnostic")
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if strings.HasPrefix(identity, "foreign ") {
		_, err := m.store.db.ExecContext(ctx, `UPDATE engine.workflow_runs SET
            scheduled_job_id=CASE WHEN $2='foreign job' THEN NULL ELSE scheduled_job_id END,
            scheduled_job_run_id=CASE WHEN $2='foreign occurrence' THEN NULL ELSE scheduled_job_run_id END,
            workflow_guid=CASE WHEN $2='foreign workflow' THEN 'wf-other' ELSE workflow_guid END,
            source_type=CASE WHEN $2='foreign source' THEN 'manual' ELSE source_type END
            WHERE id=$1`, workflowRunID, identity)
		if err != nil {
			t.Fatal(err)
		}
	}
	if acknowledged {
		if err := m.acknowledgeSchedulerDispatch(oldCtx, fmt.Sprint(workflowRunID)); err != nil {
			t.Fatal(err)
		}
	}
	// Capture complete result rows, including timestamps and diagnostic fields.
	snapshot := func() string {
		t.Helper()
		var result string
		if err := m.store.db.QueryRowContext(ctx, `SELECT jsonb_build_object('scheduled',to_jsonb(r),'workflow',to_jsonb(w))::text
			FROM engine.scheduled_job_runs r LEFT JOIN engine.workflow_runs w ON w.id=$2 WHERE r.id=$1`, scheduledRunID, workflowRunID).Scan(&result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	before := snapshot()
	// Lose ownership after API persistence, with or without acknowledgement.
	if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_work_items SET lease_expires_at=$1 WHERE id=$2`, time.Now().Unix()-1, id); err != nil {
		t.Fatal(err)
	}
	if err := m.expireStaleLeases(owner); err != nil {
		t.Fatal(err)
	}
	reclaimed, err := m.claimNextKindWorkItem(owner, []string{schedulerKindScheduledWorkflowRun})
	if err != nil || reclaimed == nil || reclaimed.ID != id || reclaimed.AttemptCount != 2 {
		t.Fatalf("workflow reclaim=%+v err=%v", reclaimed, err)
	}
	newCtx := context.WithValue(owner, schedulerWorkContextKey{}, *reclaimed)
	accepted := acknowledged || (identity == "matching" && rows == 1 && status != workflowStatusPending)
	skipped, resumeErr := m.resumeSchedulerExecution(newCtx)
	if accepted {
		if resumeErr != nil || !skipped {
			t.Fatalf("persisted %s workflow was not accepted: skipped=%v err=%v", status, skipped, resumeErr)
		}
		if err := m.runGlobalWorkItem(newCtx, *reclaimed); err != nil {
			t.Fatalf("accepted workflow attempted dispatch again: %v", err)
		}
	} else if skipped || !errors.Is(resumeErr, errSchedulerOutcomeUnknown) {
		t.Fatalf("ambiguous workflow accepted: skipped=%v err=%v", skipped, resumeErr)
	}
	if err := m.beginSchedulerDispatch(newCtx, "duplicate"); !errors.Is(err, errSchedulerOutcomeUnknown) {
		t.Fatalf("workflow replay admitted: %v", err)
	}
	if err := m.acknowledgeSchedulerDispatch(oldCtx, "late-ack"); !errors.Is(err, errSchedulerOwnershipLost) {
		t.Fatalf("former workflow claim acknowledged: %v", err)
	}
	if err := m.completeWorkItem(newCtx, *reclaimed, workStatusSucceeded, ""); err != nil {
		t.Fatal(err)
	}
	workStatus, executionState, resultID := workflowWorkReceipt(t, ctx, m, id)
	if accepted {
		if workStatus != workStatusSucceeded || executionState != "acknowledged" || resultID != fmt.Sprint(workflowRunID) {
			t.Fatalf("workflow identity not retained: status=%s execution=%s result=%s", workStatus, executionState, resultID)
		}
		if after := snapshot(); after != before {
			t.Fatalf("workflow recovery changed saved results: before=%s after=%s", before, after)
		}
	} else if workStatus != workStatusFailed || executionState != "dispatching" || resultID != "response-not-received" {
		t.Fatalf("ambiguous workflow lost uncertainty: status=%s execution=%s result=%s", workStatus, executionState, resultID)
	}
	if !accepted && status == workflowStatusPending {
		var runStatus, runError, workflowStatus, workflowError string
		if err := m.store.db.QueryRowContext(ctx, `SELECT r.status,r.error,w.status,w.error
			FROM engine.scheduled_job_runs r,engine.workflow_runs w WHERE r.id=$1 AND w.id=$2`, scheduledRunID, workflowRunID).
			Scan(&runStatus, &runError, &workflowStatus, &workflowError); err != nil {
			t.Fatal(err)
		}
		if runStatus != "Running" || !strings.Contains(runError, "execution outcome unknown") || workflowStatus != workflowStatusPending || workflowError != "retained workflow diagnostic" {
			t.Fatalf("pending launch uncertainty hidden or result changed: scheduled=%s/%s workflow=%s/%s", runStatus, runError, workflowStatus, workflowError)
		}
	}
}

func TestSchedulerLeadershipPodIncarnation(t *testing.T) {
	for holder, want := range map[string]string{
		"job-scheduler-abc":                     "job-scheduler-abc",
		"job-scheduler-abc/" + newClusterUUID(): "job-scheduler-abc",
		"job-scheduler-abc/not-a-generation":    "",
	} {
		if got := schedulerLeadershipPod(holder); got != want {
			t.Fatalf("holder=%q pod=%q want=%q", holder, got, want)
		}
	}
}

func TestSchedulerPostgresUnknownOutcomePreservesExecution(t *testing.T) {
	for _, status := range []string{"Success", "Failed"} {
		t.Run(status, func(t *testing.T) {
			testSchedulerPostgresUnknownOutcomePreservesExecution(t, status)
		})
	}
}

func testSchedulerPostgresUnknownOutcomePreservesExecution(t *testing.T, terminalStatus string) {
	m, ctx, insert := schedulerOwnershipFixture(t)
	owner := schedulerTestOwner(t, m, ctx, "scheduler-results/"+newClusterUUID())
	var jobID, runID, activityID int64
	if err := m.store.db.QueryRowContext(ctx, `INSERT INTO engine.scheduled_jobs
		(name,components_json,targets_json,schedule_type,execution_context)
		VALUES('ownership-result-test','[]','[]','immediate','system') RETURNING id`).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = m.store.db.ExecContext(cleanupCtx, `DELETE FROM engine.scheduled_jobs WHERE id=$1`, jobID)
		_, _ = m.store.db.ExecContext(cleanupCtx, `DELETE FROM engine.activity_history WHERE id=$1`, activityID)
	})
	if err := m.store.db.QueryRowContext(ctx, `INSERT INTO engine.scheduled_job_runs
		(job_id,status,started_ts) VALUES($1,'Running',$2) RETURNING id`, jobID, time.Now().Unix()).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	id := insert(schedulerKindScheduledRun, `{}`)
	if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_work_items SET run_id=$1 WHERE id=$2`, runID, id); err != nil {
		t.Fatal(err)
	}
	item, err := m.claimNextKindWorkItem(owner, []string{schedulerKindScheduledRun})
	if err != nil || item == nil || item.ID != id {
		t.Fatalf("result claim=%+v err=%v", item, err)
	}
	workCtx := context.WithValue(owner, schedulerWorkContextKey{}, *item)
	activityID, err = m.insertScheduledActivity(workCtx, scheduledActivityInsert{
		RunID: runID, Hostname: "ownership-result-host", Status: "Running",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.beginSchedulerDispatch(workCtx, "remote-result"); err != nil {
		t.Fatal(err)
	}
	assertStillRunning := func() {
		t.Helper()
		var runStatus, activityStatus, runError, activityError string
		var runFinished, activityFinished sql.NullInt64
		if err := m.store.db.QueryRowContext(ctx, `SELECT r.status,r.finished_ts,COALESCE(r.error,''),a.status,a.finished_at,COALESCE(a.stderr,'')
			FROM engine.scheduled_job_runs r,engine.activity_history a WHERE r.id=$1 AND a.id=$2`, runID, activityID).
			Scan(&runStatus, &runFinished, &runError, &activityStatus, &activityFinished, &activityError); err != nil {
			t.Fatal(err)
		}
		if runStatus != "Running" || activityStatus != "Running" || runFinished.Valid || activityFinished.Valid {
			t.Fatalf("unknown result ended remote execution: run=%s/%v activity=%s/%v", runStatus, runFinished, activityStatus, activityFinished)
		}
		if !strings.Contains(runError, "execution outcome unknown") || !strings.Contains(activityError, "execution outcome unknown") {
			t.Fatalf("unknown result hidden: run=%q activity=%q", runError, activityError)
		}
	}
	if err := m.markScheduledActivityFailed(workCtx, activityID, "response lost"); err != nil {
		t.Fatal(err)
	}
	if err := m.failScheduledRun(workCtx, runID, "response lost"); err != nil {
		t.Fatal(err)
	}
	assertStillRunning()
	if err := m.updateScheduledPatchRunStatus(workCtx, runID, activityID, scheduledStatusFailed, "", "response lost", "response lost"); err != nil {
		t.Fatal(err)
	}
	assertStillRunning()
	if err := m.completeWorkItem(workCtx, *item, workStatusFailed, "response lost"); err != nil {
		t.Fatal(err)
	}
	assertStillRunning()
	// A delivered result can reconcile an unacknowledged send, but a matching
	// activity ID without its retained execution identity is insufficient.
	if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_work_items SET status='queued',lease_owner=NULL,lease_expires_at=NULL WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	reclaimed, err := m.claimNextKindWorkItem(owner, []string{schedulerKindScheduledRun})
	if err != nil || reclaimed == nil {
		t.Fatalf("result reconciliation claim=%+v err=%v", reclaimed, err)
	}
	newCtx := context.WithValue(owner, schedulerWorkContextKey{}, *reclaimed)
	if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.activity_history SET status=$2,metadata_json='{}',stderr='definitive result' WHERE id=$1`, activityID, terminalStatus); err != nil {
		t.Fatal(err)
	}
	if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.scheduled_job_runs SET status=$2,error='definitive result' WHERE id=$1`, runID, terminalStatus); err != nil {
		t.Fatal(err)
	}
	if _, err := m.resumeSchedulerExecution(newCtx); !errors.Is(err, errSchedulerOutcomeUnknown) {
		t.Fatalf("unrelated terminal result settled execution: %v", err)
	}
	if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.activity_history SET metadata_json=jsonb_build_object('scheduler_execution_id',$1::text)::text WHERE id=$2`, fmt.Sprintf("work:%d:work", id), activityID); err != nil {
		t.Fatal(err)
	}
	if skipped, err := m.resumeSchedulerExecution(newCtx); err != nil || !skipped {
		t.Fatalf("retained execution result did not reconcile: skip=%v err=%v", skipped, err)
	}
	if err := m.completeWorkItem(newCtx, *reclaimed, workStatusSucceeded, ""); err != nil {
		t.Fatal(err)
	}
	var runStatus, activityStatus, runError, activityError string
	if err := m.store.db.QueryRowContext(ctx, `SELECT r.status,a.status,r.error,a.stderr
		FROM engine.scheduled_job_runs r,engine.activity_history a WHERE r.id=$1 AND a.id=$2`, runID, activityID).
		Scan(&runStatus, &activityStatus, &runError, &activityError); err != nil {
		t.Fatal(err)
	}
	if runStatus != terminalStatus || activityStatus != terminalStatus || runError != "definitive result" || activityError != "definitive result" {
		t.Fatalf("reconciliation changed definitive result: run=%s/%s activity=%s/%s", runStatus, runError, activityStatus, activityError)
	}
}

func TestSchedulerPostgresReadOnlyHealthcheck(t *testing.T) {
	dsn := os.Getenv("BOREALIS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("BOREALIS_TEST_DATABASE_URL not configured")
	}
	dbURL, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	params := dbURL.Query()
	params.Set("default_transaction_read_only", "on")
	dbURL.RawQuery = params.Encode()
	cfg := gatewayConfig{DatabaseURL: dbURL.String(), DBSSLMode: "disable", DBConnectTimeout: 2 * time.Second}
	if err := runGoJobSchedulerHealthcheck(context.Background(), cfg); err != nil {
		t.Fatalf("scheduler probe on read-only database: %v", err)
	}
}

func TestProtectedSchedulerScopes(t *testing.T) {
	item := schedulerWorkItem{ID: 31, Kind: schedulerKindScheduledRun, SiteID: sql.NullInt64{Valid: true, Int64: 7}, RunID: sql.NullInt64{Valid: true, Int64: 11}}
	route := &agentWorkerRoute{SiteID: 7, podUID: newClusterUUID()}
	const event = "/remote-ops/host-service/event"
	const call = "/remote-ops/host-service/call"
	const workflow = "/api/internal/job-scheduler/workflow/start"
	packet := func(name string, fields map[string]any) map[string]any {
		return map[string]any{"event_name": name, "payload": fields}
	}
	for _, tc := range []struct {
		path, kind string
		body       map[string]any
		want       string
		activity   int64
	}{
		{event, item.Kind, packet("quick_job_run", map[string]any{"job_id": int64(29)}), "29", 29},
		{"/automation/ansible/run", item.Kind, map[string]any{"queue_run": map[string]any{"activity_id": int64(17)}}, "17", 17},
		{call, schedulerKindPatchInstallRun, packet("patch_install_request", map[string]any{"request_id": "patch-install"}), "patch-install", 0},
		{call, schedulerKindPatchPolicyEnforcement, packet("patch_policy_enforcement_request", map[string]any{"request_id": "patch-policy", "job_id": int64(12)}), "patch-policy", 12},
		{call, schedulerKindAgentMaintenanceRun, packet("agent_maintenance_request", map[string]any{"operation_id": "maintenance"}), "maintenance", 0},
		{workflow, schedulerKindScheduledWorkflowRun, map[string]any{"source_metadata": map[string]any{"scheduled_job_run_id": int64(11), "scheduler_execution_id": "work:31:work"}}, "scheduled-run:11", 0},
	} {
		work := item
		work.Kind = tc.kind
		ctx := context.WithValue(context.Background(), schedulerWorkContextKey{}, work)
		target := route
		if tc.path == workflow {
			target = nil
		}
		scope, err := schedulerRequestScope(ctx, tc.path, tc.body, target)
		if err != nil || scope.result != tc.want || scope.activity != tc.activity || scope.preparation || scope.route != target {
			t.Fatal(tc.kind, scope, err)
		}
		if _, err := schedulerRequestScope(ctx, tc.path, map[string]any{}, target); !errors.Is(err, errSchedulerOwnershipLost) {
			t.Fatal("missing identity", tc.kind, err)
		}
	}
	ctx := context.WithValue(context.Background(), schedulerWorkContextKey{}, item)
	for _, bad := range []*agentWorkerRoute{nil, {SiteID: 7}, {SiteID: 8, podUID: route.podUID}} {
		if _, err := schedulerRequestScope(ctx, event, packet("quick_job_run", map[string]any{"job_id": int64(29)}), bad); !errors.Is(err, errSchedulerOwnershipLost) {
			t.Fatal("wrong route", bad, err)
		}
	}
	if _, err := schedulerRequestScope(ctx, "/api/internal/job-scheduler/unknown", nil, nil); !errors.Is(err, errSchedulerOwnershipLost) {
		t.Fatal("unknown prep", err)
	}
	if scope, err := schedulerRequestScope(ctx, "/api/internal/job-scheduler/vpn-prepare", nil, nil); err != nil || !scope.preparation {
		t.Fatal(scope, err)
	}
}

func TestProtectedSchedulerServiceVeto(t *testing.T) {
	t.Setenv("BOREALIS_WEBUI_TRAFFIC_OWNER", "k3s")
	t.Setenv("BOREALIS_WIREGUARD_TUNNEL_RUNTIME_OWNER", "k3s")
	t.Setenv("BOREALIS_WIREGUARD_CONTROL_SOCKET", t.TempDir()+"/unavailable")
	m := goSchedulerManager{cfg: gatewayConfig{protected: &expansionWriter{}}, operator: &borealisOperatorClient{}}
	item := schedulerWorkItem{ID: 8, Kind: schedulerKindServiceAction}
	ctx := context.WithValue(context.Background(), schedulerWorkContextKey{}, item)
	for _, pair := range [][2]string{{"webui-frontend", "restart"}, {"site-worker", "recreate"}, {"wireguard-tunnel", "reconcile"}} {
		err := m.runServiceAction(ctx, map[string]any{"service_key": pair[0], "action": map[string]any{"action": pair[1], "worker_guid": newClusterUUID()}})
		if !errors.Is(err, errExpansionHeld) {
			t.Fatal("service action escaped before dispatch", pair, err)
		}
	}
}

func TestProtectedSchedulerWGExit(t *testing.T) {
	sock := t.TempDir() + "/w"
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	t.Setenv("BOREALIS_WIREGUARD_CONTROL_SOCKET", sock)
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		var request map[string]any
		if json.NewDecoder(c).Decode(&request) == nil && request["command"] == "reconcile" {
			_ = json.NewEncoder(c).Encode(map[string]any{"returncode": 7, "stderr": "private detail"})
		}
	}()
	m := goSchedulerManager{cfg: gatewayConfig{protected: &expansionWriter{}}}
	if err := m.runWireGuardControlServiceAction(context.Background(), "reconcile"); err == nil || !strings.Contains(err.Error(), "status 7") || strings.Contains(err.Error(), "private detail") {
		t.Fatal("nonzero exit was not reported safely", err)
	}
}

// Called by the existing 1/1 protected PostgreSQL pool fixture.
func testProtectedSchedulerStartup(t *testing.T, ctx context.Context, cfg gatewayConfig, db *sql.DB) {
	t.Helper()
	m := goSchedulerManager{cfg: cfg, store: &postgresOperatorStore{db: db}}
	if err := m.ensureTables(ctx); err != nil {
		t.Fatalf("protected scheduler schema check: %v", err)
	}
	t.Setenv("BOREALIS_SCHEDULER_LEADERSHIP_ELIGIBLE", "true")
	t.Setenv("BOREALIS_AEGIS_CLUSTER_FANOUT_ENABLED", "1")
	peer := schedulerAegisPeer(db)
	if peer == nil || verifyProtectedEffect(ctx, peer) != nil {
		t.Fatal("scheduler peer missed protected store")
	}
	t.Run("protected occurrence", func(t *testing.T) {
		defer db.ExecContext(ctx, "DELETE FROM engine.cluster_application_leases WHERE name='scheduler-leader'")
		exerciseSchedulerWorkflow(t, ctx, &m)
	})
}

func TestProtectedSchedulerNoBootstrapFallback(t *testing.T) {
	pool := sql.OpenDB(protectedConnector{})
	defer pool.Close()
	m := goSchedulerManager{cfg: gatewayConfig{protected: &expansionWriter{}}, store: &postgresOperatorStore{db: pool}}
	if err := m.ensureTables(context.Background()); !errors.Is(err, errExpansionHeld) {
		t.Fatal("unverified scheduler bootstrap", err)
	}
	t.Setenv("BOREALIS_SCHEDULER_LEADERSHIP_ELIGIBLE", "true")
	t.Setenv("BOREALIS_AEGIS_CLUSTER_FANOUT_ENABLED", "1")
	peer := schedulerAegisPeer(pool)
	if peer == nil || !errors.Is(verifyProtectedEffect(context.Background(), peer), errExpansionHeld) {
		t.Fatal("unbound scheduler peer")
	}
}
