package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func schedulerReviewJob(t *testing.T, m *goSchedulerManager, ctx context.Context) int64 {
	t.Helper()
	var id int64
	if err := m.store.db.QueryRowContext(ctx, `INSERT INTO engine.scheduled_jobs
		(name,components_json,targets_json,schedule_type,execution_context)
		VALUES('ownership-review-test','[]','[]','immediate','system') RETURNING id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = m.store.db.ExecContext(cleanupCtx, `DELETE FROM engine.scheduled_jobs WHERE id=$1`, id)
	})
	return id
}

func TestSchedulerHostServiceDistinguishesAgentRejection(t *testing.T) {
	for _, test := range []struct {
		name     string
		status   int
		body     string
		rejected bool
	}{
		{"Agent rejection", 200, `{"called":true,"response":{"status":"error","detail":"could not persist update operation"}}`, true},
		{"worker error label", 502, `{"error":"agent_error","message":"worker unavailable"}`, false},
		{"missing reply", 200, `{"called":false}`, false},
		{"invalid reply", 200, `{"called":true,"response":{}}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()
			m := &goSchedulerManager{httpClient: server.Client()}
			response, state, err := m.callSiteWorkerHostService(context.Background(), routeForTestWorker(t, server.URL), map[string]any{}, time.Second)
			if err == nil || schedulerAgentRejectedResponse(response, state) != test.rejected {
				t.Fatalf("response=%v state=%s err=%v rejected=%v", response, state, err, test.rejected)
			}
			if test.rejected && !strings.Contains(err.Error(), "could not persist update operation") {
				t.Fatalf("Agent rejection diagnostic lost: %v", err)
			}
		})
	}
}

func TestSchedulerPostgresPatchResultAcknowledgementAtomic(t *testing.T) {
	testSchedulerResultAcknowledgementAtomic(t, schedulerKindPatchInstallRun, []string{scheduledStatusSuccess, scheduledStatusFailed})
}

func TestSchedulerPostgresMaintenanceAcknowledgementAtomic(t *testing.T) {
	testSchedulerResultAcknowledgementAtomic(t, schedulerKindAgentMaintenanceRun, []string{"Running", "Skipped", "Failed", "completion before acknowledgement"})
}

func testSchedulerResultAcknowledgementAtomic(t *testing.T, kind string, statuses []string) {
	t.Helper()
	for _, resultStatus := range statuses {
		t.Run(resultStatus, func(t *testing.T) {
			earlyCompletion := resultStatus == "completion before acknowledgement"
			if earlyCompletion {
				resultStatus = "Running"
			}
			m, ctx, insert := schedulerOwnershipFixture(t)
			owner := schedulerTestOwner(t, m, ctx, "patch-results/"+newClusterUUID())
			jobID := schedulerReviewJob(t, m, ctx)
			var runID int64
			if err := m.store.db.QueryRowContext(ctx, `INSERT INTO engine.scheduled_job_runs
				(job_id,status,started_ts) VALUES($1,'Running',$2) RETURNING id`, jobID, time.Now().Unix()).Scan(&runID); err != nil {
				t.Fatal(err)
			}
			id := insert(kind, `{}`)
			if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_work_items SET run_id=$1 WHERE id=$2`, runID, id); err != nil {
				t.Fatal(err)
			}
			item, err := m.claimNextKindWorkItem(owner, []string{kind})
			if err != nil || item == nil || item.ID != id {
				t.Fatalf("claim=%+v err=%v", item, err)
			}
			workCtx := context.WithValue(owner, schedulerWorkContextKey{}, *item)
			activityID, err := m.insertScheduledActivity(workCtx, scheduledActivityInsert{
				RunID: runID, Hostname: "patch-result-host", Status: scheduledStatusRunning,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = m.store.db.ExecContext(context.Background(), `DELETE FROM engine.activity_history WHERE id=$1`, activityID)
			})
			requestID := fmt.Sprintf("patch-job-%d-run-%d", jobID, runID)
			finish := func(resultCtx context.Context, status, stdout string) error {
				errorText := ""
				if status == scheduledStatusFailed {
					errorText = "could not persist update operation"
				}
				if kind == schedulerKindAgentMaintenanceRun {
					return m.finishAgentMaintenanceDispatch(resultCtx, requestID, runID, status, stdout, errorText)
				}
				return m.finishScheduledPatchDispatch(resultCtx, requestID, runID, activityID, status, stdout, "patch diagnostics", errorText)
			}
			runner := m.runPatchInstallWorkItem
			if kind == schedulerKindAgentMaintenanceRun {
				runner = m.runAgentMaintenanceWorkItem
			}
			if err := m.beginSchedulerDispatch(workCtx, requestID); err != nil {
				t.Fatal(err)
			}
			// Block the final activity write after acknowledgement and run update
			// have executed. Cancellation must roll back all three changes.
			blocker, err := m.store.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer blocker.Rollback()
			if _, err := blocker.ExecContext(ctx, `SELECT id FROM engine.activity_history WHERE id=$1 FOR UPDATE`, activityID); err != nil {
				t.Fatal(err)
			}
			shortCtx, cancel := context.WithCancel(workCtx)
			defer cancel()
			finished := make(chan error, 1)
			go func() {
				finished <- finish(shortCtx, resultStatus, "terminal response\n")
			}()
			for {
				var waiting bool
				if err := m.store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
					WHERE datname=current_database() AND wait_event_type='Lock'
					AND query LIKE '%UPDATE engine.activity_history%')`).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				if waiting {
					break
				}
				select {
				case err := <-finished:
					t.Fatalf("result exited before final activity write: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(10 * time.Millisecond):
				}
			}
			cancel()
			select {
			case err := <-finished:
				if err == nil {
					t.Fatal("blocked result write was acknowledged")
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if err := blocker.Rollback(); err != nil {
				t.Fatal(err)
			}
			assertResult := func(wantState, wantStatus, wantOutput string) {
				t.Helper()
				var state, runStatus, activityStatus, output, runError string
				var runFinished, activityFinished sql.NullInt64
				if err := m.store.db.QueryRowContext(ctx, `SELECT w.payload_json::jsonb->'executions'->'work'->>'state',
					r.status,r.finished_ts,a.status,a.finished_at,COALESCE(a.stdout,''),COALESCE(r.error,'')
					FROM engine.job_scheduler_work_items w,engine.scheduled_job_runs r,engine.activity_history a
					WHERE w.id=$1 AND r.id=$2 AND a.id=$3`, id, runID, activityID).
					Scan(&state, &runStatus, &runFinished, &activityStatus, &activityFinished, &output, &runError); err != nil {
					t.Fatal(err)
				}
				terminal := scheduledTerminalStatus(wantStatus)
				if state != wantState || runStatus != wantStatus || activityStatus != wantStatus || output != wantOutput ||
					runFinished.Valid != terminal || activityFinished.Valid != terminal {
					t.Fatalf("result state=%s run=%s/%v activity=%s/%v output=%q", state, runStatus, runFinished, activityStatus, activityFinished, output)
				}
				if wantStatus == scheduledStatusFailed && runError != "could not persist update operation" {
					t.Fatalf("rejection diagnostic lost: %q", runError)
				}
			}
			assertResult("dispatching", scheduledStatusRunning, "")
			wantStatus, wantOutput := resultStatus, "terminal response\n"
			if earlyCompletion {
				// Simulate an independent Agent result callback committing before
				// the scheduler receives acceptance of the same operation.
				tx, err := m.store.db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				if _, err := tx.ExecContext(ctx, `UPDATE engine.scheduled_job_runs SET status='Success',finished_ts=$1 WHERE id=$2`, time.Now().Unix(), runID); err != nil {
					t.Fatal(err)
				}
				if _, err := tx.ExecContext(ctx, `UPDATE engine.activity_history SET status='Success',finished_at=$1,stdout='actual completion' WHERE id=$2`, time.Now().Unix(), activityID); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				wantStatus, wantOutput = "Success", "actual completion"
			}
			if err := finish(workCtx, resultStatus, "terminal response\n"); err != nil {
				t.Fatal(err)
			}
			assertResult("acknowledged", wantStatus, wantOutput)
			// Simulate death after the result transaction but before queue completion.
			if _, err := m.store.db.ExecContext(ctx, `UPDATE engine.job_scheduler_work_items SET lease_expires_at=$1 WHERE id=$2`, time.Now().Unix()-1, id); err != nil {
				t.Fatal(err)
			}
			if err := m.expireStaleLeases(owner); err != nil {
				t.Fatal(err)
			}
			reclaimed, err := m.claimNextKindWorkItem(owner, []string{kind})
			if err != nil || reclaimed == nil || reclaimed.AttemptCount != 2 {
				t.Fatalf("reclaim=%+v err=%v", reclaimed, err)
			}
			// Empty dispatch payload cannot execute: successful replay proves the
			// acknowledged component was skipped and its result retained.
			if err := m.runClaimedWork(owner, *reclaimed, runner); err != nil {
				t.Fatal(err)
			}
			assertResult("acknowledged", wantStatus, wantOutput)
			if err := finish(workCtx, resultStatus, "late overwrite"); !errors.Is(err, errSchedulerOwnershipLost) {
				t.Fatalf("stale patch result=%v", err)
			}
		})
	}
}

func TestSchedulerPostgresSnapshotOutlivesOwnershipTransactionBudget(t *testing.T) {
	m, ctx, _ := schedulerOwnershipFixture(t)
	jobID := schedulerReviewJob(t, m, ctx)
	var ordinaryTimeout, ownershipTimeout string
	if err := m.store.db.QueryRowContext(ctx, `SHOW transaction_timeout`).Scan(&ordinaryTimeout); err != nil {
		t.Fatal(err)
	}
	if err := m.ownershipPool().QueryRowContext(ctx, `SHOW transaction_timeout`).Scan(&ownershipTimeout); err != nil {
		t.Fatal(err)
	}
	if ordinaryTimeout != "0" || ownershipTimeout != "5s" {
		t.Fatalf("snapshot timeout=%q ownership timeout=%q", ordinaryTimeout, ownershipTimeout)
	}
	blocker, err := m.store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback()
	if _, err := blocker.ExecContext(ctx, `LOCK TABLE engine.scheduled_job_run_targets IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	started := time.Now()
	go func() {
		done <- m.store.recordScheduledGeneralSnapshot(ctx, jobID, started.Unix(), []*scheduledResolvedTarget{
			{Hostname: "snapshot-host-01"}, {Hostname: "snapshot-host-02"},
		}, started.Unix())
	}()
	// Observe the real snapshot waiting in PostgreSQL, then keep it blocked
	// beyond the ownership transaction budget. No large synthetic fleet needed.
	for {
		var waiting bool
		err := m.store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND wait_event_type='Lock'
			AND query LIKE '%INSERT INTO engine.scheduled_job_run_targets%')`).Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("snapshot exited before lock wait: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	select {
	case err := <-done:
		t.Fatalf("ordinary snapshot hit ownership deadline after %s: %v", time.Since(started), err)
	case <-time.After(5250 * time.Millisecond):
	}
	if err := blocker.Rollback(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var count int
	var hosts string
	if err := m.store.db.QueryRowContext(ctx, `SELECT COUNT(*),string_agg(t.hostname,',' ORDER BY t.hostname)
		FROM engine.scheduled_job_run_targets t JOIN engine.scheduled_job_runs r ON r.id=t.run_id
		WHERE r.job_id=$1`, jobID).Scan(&count, &hosts); err != nil {
		t.Fatal(err)
	}
	if count != 2 || !strings.Contains(hosts, "snapshot-host-01,snapshot-host-02") {
		t.Fatalf("snapshot incomplete: targets=%d hosts=%s", count, hosts)
	}
	t.Logf("ordinary snapshot committed both targets after %s; ownership transaction budget remains 5s", time.Since(started))
}

func TestSchedulerPostgresDisconnectedScriptDeferral(t *testing.T) {
	for _, scenario := range []string{"reconnect", "partial run", "expires", "lost response", "existing grant", "malformed reply", "unexpected worker queue"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "1")
			m, ctx, insert := schedulerOwnershipFixture(t)
			owner := schedulerTestOwner(t, m, ctx, "defer/"+newClusterUUID())
			jobID := schedulerReviewJob(t, m, ctx)
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := m.store.db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			var runID int64
			if err := m.store.db.QueryRowContext(ctx, `INSERT INTO engine.scheduled_job_runs(job_id,status,scheduled_ts) VALUES($1,'Running',$2) RETURNING id`, jobID, time.Now().Unix()-120).Scan(&runID); err != nil {
				t.Fatal(err)
			}
			id := insert(schedulerKindScheduledRun, `{}`)
			exec(`UPDATE engine.job_scheduler_work_items SET job_id=$1,run_id=$2 WHERE id=$3`, jobID, runID, id)
			claim := func() schedulerWorkItem {
				t.Helper()
				item, err := m.claimNextKindWorkItem(owner, []string{schedulerKindScheduledRun})
				if err != nil || item == nil || item.ID != id {
					t.Fatalf("claim %+v / %v", item, err)
				}
				return *item
			}
			first := claim()
			execution := func(c context.Context) context.Context { return withSchedulerExecution(c, "script:1") }
			var activityID int64
			sent := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["allow_pending"] != false || r.URL.Path != "/remote-ops/host-service/event" {
					t.Errorf("unexpected delivery request, error=%v", err)
				}
				switch {
				case scenario == "lost response":
					http.Error(w, "service unavailable", 503)
				case scenario == "unexpected worker queue":
					fmt.Fprint(w, `{"emitted":false,"queued":true}`)
				case scenario == "malformed reply":
					fmt.Fprint(w, `{}`)
				case sent:
					fmt.Fprint(w, `{"emitted":true,"queued":false}`)
				default:
					fmt.Fprint(w, `{"emitted":false,"queued":false}`)
				}
			}))
			defer server.Close()
			m.httpClient = server.Client()
			route := routeForTestWorker(t, server.URL)
			send := func(c context.Context, _ schedulerWorkItem) error {
				c = execution(c)
				if done, err := m.resumeSchedulerExecution(c); done || err != nil {
					return err
				}
				act, err := m.insertScheduledActivity(c, scheduledActivityInsert{RunID: runID, Hostname: "fixture", Status: "Queued", ComponentKind: "script"})
				if err != nil {
					return err
				}
				if activityID != 0 && activityID != act {
					t.Fatalf("activity identity changed from %d to %d", activityID, act)
				}
				activityID = act
				if scenario == "existing grant" {
					exec(`UPDATE engine.activity_history SET metadata_json=jsonb_set(metadata_json::jsonb,'{worker_operation}','{}')::text WHERE id=$1`, act)
				}
				return m.sendScheduledScript(c, scheduledScriptDispatch{RunID: runID, Hostname: "fixture"}, act, route, "system", map[string]any{"job_id": act})
			}
			if scenario == "partial run" {
				prior := withSchedulerExecution(context.WithValue(owner, schedulerWorkContextKey{}, first), "script:0")
				if err := m.beginSchedulerDispatch(prior, "previous"); err != nil {
					t.Fatal(err)
				}
				if err := m.acknowledgeSchedulerDispatch(prior, "previous"); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.runClaimedWork(owner, first, send); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				m.store.db.ExecContext(context.Background(), `DELETE FROM engine.activity_history WHERE id=$1`, activityID)
			})
			var work, run, state string
			var available int64
			check := func() {
				t.Helper()
				if err := m.store.db.QueryRowContext(ctx, `SELECT w.status,r.status,w.payload_json::jsonb->'executions'->'script:1'->>'state',w.available_at FROM engine.job_scheduler_work_items w JOIN engine.scheduled_job_runs r ON r.id=w.run_id WHERE w.id=$1`, id).Scan(&work, &run, &state, &available); err != nil {
					t.Fatal(err)
				}
			}
			check()
			if scenario == "lost response" || scenario == "existing grant" || scenario == "malformed reply" || scenario == "unexpected worker queue" {
				if work != "failed" || state != "dispatching" {
					t.Fatalf("uncertain work authorized for replay: %s/%s", work, state)
				}
				return
			}
			wantRun := "Pending"
			if scenario == "partial run" {
				wantRun = "Running"
			}
			if work != "queued" || run != wantRun || state != "prepared" || available%60 != 0 {
				t.Fatalf("wrong deferral %s/%s/%s at %d", work, run, state, available)
			}
			if err := m.completeWorkItem(owner, first, workStatusSucceeded, "stale"); !errors.Is(err, errSchedulerOwnershipLost) {
				t.Fatalf("stale owner completed deferred work: %v", err)
			}
			exec(`UPDATE engine.job_scheduler_work_items SET available_at=0 WHERE id=$1`, id)
			second := claim()
			if second.AttemptCount != first.AttemptCount+1 || !boolFromAny(second.Payload["awaiting_agent"]) {
				t.Fatal("lost deferred claim identity")
			}
			if scenario == "expires" {
				exec(`UPDATE engine.scheduled_jobs SET expiration='1m' WHERE id=$1`, jobID)
			}
			c := context.WithValue(owner, schedulerWorkContextKey{}, second)
			proceed, err := m.resumeDeferredScheduledRun(c, runID)
			if err != nil || proceed == (scenario == "expires") {
				t.Fatalf("resume=%v err=%v", proceed, err)
			}
			if !proceed {
				check()
				if run != "Expired" {
					t.Fatalf("expired occurrence is %s", run)
				}
				if err := m.runClaimedWork(owner, second, m.runScheduledRunWorkItem); err != nil {
					t.Fatal(err)
				}
				var activity string
				if err := m.store.db.QueryRowContext(ctx, `SELECT status FROM engine.activity_history WHERE id=$1`, activityID).Scan(&activity); err != nil {
					t.Fatal(err)
				}
				check()
				if work != workStatusCancelled || activity != "Skipped" {
					t.Fatalf("closed occurrence retained %s/%s", work, activity)
				}
				return
			}
			if scenario == "partial run" {
				done, err := m.resumeSchedulerExecution(withSchedulerExecution(c, "script:0"))
				if err != nil || !done {
					t.Fatal("acknowledged component would replay")
				}
			}
			sent = true
			if err := m.runClaimedWork(owner, second, send); err != nil {
				t.Fatal(err)
			}
			check()
			if work != "succeeded" || state != "acknowledged" {
				t.Fatalf("reconnected work is %s/%s", work, state)
			}
		})
	}
}

func TestSchedulerHostServiceDoesNotSettleUnknownMaintenance(t *testing.T) {
	for _, tt := range []struct {
		event, status, id string
		uncertain         bool
	}{
		{"patch_install_request", "pending", "original", true},
		{"patch_install_request", "completed", "another", true},
		{"patch_install_request", "completed", "original", false},
		{"patch_install_request", "failed", "original", false},
		{"agent_maintenance_request", "rejected", "original", true},
		{"agent_maintenance_request", "pending", "original", true},
		{"agent_maintenance_request", "ok", "another", true},
		{"agent_maintenance_request", "ok", "original", false},
		{"agent_maintenance_request", "active", "existing", false},
	} {
		t.Run(tt.event+"/"+tt.status+"/"+tt.id, func(t *testing.T) {
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, 200, map[string]any{"called": true, "response": map[string]any{"ok": tt.status != "failed", "status": tt.status, "request_id": tt.id, "operation_id": tt.id}})
			}))
			defer endpoint.Close()
			m := &goSchedulerManager{httpClient: endpoint.Client()}
			body := map[string]any{"event_name": tt.event, "payload": map[string]any{"request_id": "original", "operation_id": "original"}}
			_, _, err := m.callSiteWorkerHostService(context.Background(), routeForTestWorker(t, endpoint.URL), body, time.Second)
			if errors.Is(err, errSchedulerOutcomeUnknown) != tt.uncertain || (err != nil && !tt.uncertain) {
				t.Fatal("incorrect custody", err)
			}
		})
	}
}
