package agentruntime

import (
	"path/filepath"
	"testing"
	"time"

	agentconfig "github.com/bunny-lab-io/borealis/go-agent/internal/config"
)

func TestReconcileUpdateWithRoleHealthCompletesOnlyAfterHealthyRoles(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), agentconfig.FileName)
	cfg := agentconfig.AgentConfig{}
	cfg.Agent.Update = agentconfig.AgentUpdateSection{
		OperationID: "op-health",
		Source:      "operator_initiated",
		Status:      "awaiting_health",
		DeadlineAt:  time.Now().Add(time.Minute).Unix(),
	}
	if err := agentconfig.Save(configPath, &cfg); err != nil {
		t.Fatal(err)
	}

	reconcileUpdateWithRoleHealth(configPath, map[string]any{
		"roles": []map[string]any{
			{"role_id": "system:remote_shell", "role_label": "Remote Shell", "status_code": "healthy"},
			{"role_id": "system:rdp", "role_label": "Native RDP", "status_code": "unsupported"},
		},
	}, "build-42")

	loaded, err := agentconfig.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Agent.Update.Status != "success" || loaded.Agent.Update.InstalledBuildAfter != "build-42" {
		t.Fatalf("expected healthy terminal update, got %+v", loaded.Agent.Update)
	}
	last := loaded.Agent.Update.Events[len(loaded.Agent.Update.Events)-1]
	if last.PhaseID != "update_completed" || last.TerminalStatus != "success" {
		t.Fatalf("expected terminal progress event, got %+v", last)
	}
}

func TestReconcileUpdateWithRoleHealthTimesOutUnhealthyRoles(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), agentconfig.FileName)
	cfg := agentconfig.AgentConfig{}
	cfg.Agent.Update = agentconfig.AgentUpdateSection{
		OperationID: "op-timeout",
		Source:      "operator_initiated",
		Status:      "awaiting_health",
		DeadlineAt:  time.Now().Add(-time.Minute).Unix(),
	}
	if err := agentconfig.Save(configPath, &cfg); err != nil {
		t.Fatal(err)
	}

	reconcileUpdateWithRoleHealth(configPath, map[string]any{
		"roles": []map[string]any{
			{"role_id": "system:wireguard", "role_label": "WireGuard", "status_code": "recovering", "recovery_attempts": 2},
		},
	}, "build-42")

	loaded, err := agentconfig.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Agent.Update.Status != "timed_out" || loaded.Agent.Update.CompletedAt == 0 {
		t.Fatalf("expected timed-out update, got %+v", loaded.Agent.Update)
	}
	last := loaded.Agent.Update.Events[len(loaded.Agent.Update.Events)-1]
	if last.TerminalStatus != "timed_out" {
		t.Fatalf("expected timed-out terminal event, got %+v", last)
	}
}

func TestReconcileUpdateWithRoleHealthDoesNotCompleteBeforeUpdaterRestarts(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), agentconfig.FileName)
	cfg := agentconfig.AgentConfig{}
	cfg.Agent.Update = agentconfig.AgentUpdateSection{
		OperationID: "op-requested",
		Source:      "operator_initiated",
		Status:      "requested",
		DeadlineAt:  time.Now().Add(time.Minute).Unix(),
	}
	if err := agentconfig.Save(configPath, &cfg); err != nil {
		t.Fatal(err)
	}

	reconcileUpdateWithRoleHealth(configPath, map[string]any{
		"roles": []map[string]any{{"role_id": "system:remote_shell", "status_code": "healthy"}},
	}, "build-42")

	loaded, err := agentconfig.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Agent.Update.Status != "requested" || len(loaded.Agent.Update.Events) != 0 {
		t.Fatalf("pre-update heartbeat completed operation: %+v", loaded.Agent.Update)
	}
}

// The service starts before the updater finishes reporting. Its copy of the
// config may already be stale when both writers use the same Unix second.
func TestUpdateProgressSurvivesSameSecondSave(t *testing.T) {
	for _, status := range []string{"awaiting_health", "timed_out", "success"} {
		t.Run(status, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), agentconfig.FileName)
			startup := agentconfig.Default()
			startup.Agent.Update = agentconfig.AgentUpdateSection{
				OperationID: "hourly", Status: "running", TargetBuildID: "new", UpdatedAt: 42,
				Events: []agentconfig.AgentUpdateEvent{{PhaseID: "reconciling_agent_host", State: "running"}},
			}
			if err := agentconfig.Save(path, &startup); err != nil {
				t.Fatal(err)
			}
			err := agentconfig.UpdateWithWriter(path, "fixture", func(cfg *agentconfig.AgentConfig) {
				cfg.Agent.InstalledBuildID = "new"
				u := &cfg.Agent.Update
				u.Status, u.InstalledBuildAfter = status, "new"
				u.ScheduledJobRunID = 17
				appendAgentUpdateEvent(u, agentconfig.AgentUpdateEvent{
					PhaseID: "waiting_agent_reconnection", State: "success", AgentTimestamp: 42,
				})
				if status != "awaiting_health" {
					u.CompletedAt = 42
					appendAgentUpdateEvent(u, agentconfig.AgentUpdateEvent{
						PhaseID: "update_completed", State: status, TerminalStatus: status, AgentTimestamp: 42,
					})
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			startup.Agent.Liveness.LastLocalTickAt = 43
			if err := agentconfig.Save(path, &startup); err != nil {
				t.Fatal(err)
			}
			got, err := agentconfig.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			u := got.Agent.Update
			if u.Status != status || u.ScheduledJobRunID != 17 || len(u.Events) < 2 ||
				got.Agent.InstalledBuildID != "new" || got.Agent.Liveness.LastLocalTickAt != 43 {
				t.Fatalf("stale save left status=%q run=%d events=%d build=%q tick=%d", u.Status,
					u.ScheduledJobRunID, len(u.Events), got.Agent.InstalledBuildID, got.Agent.Liveness.LastLocalTickAt)
			}
		})
	}
}

func TestWatchdogSettlesExpiredRoleHealthOnce(t *testing.T) {
	original := startLocalUpdaterForRequest
	t.Cleanup(func() { startLocalUpdaterForRequest = original })
	startLocalUpdaterForRequest = func(string) error {
		t.Fatal("health deadline retried installation")
		return nil
	}
	path := filepath.Join(t.TempDir(), agentconfig.FileName)
	cfg := agentconfig.Default()
	cfg.Agent.InstalledBuildID = "new"
	cfg.Agent.Update = agentconfig.AgentUpdateSection{
		OperationID: "hourly", Source: "hourly_update_checker", TargetBuildID: "new",
		Status: "awaiting_health", ScheduledJobRunID: 17, DeadlineAt: time.Now().Unix() + 60,
	}
	if err := agentconfig.Save(path, &cfg); err != nil {
		t.Fatal(err)
	}
	roles := map[string]any{"roles": []map[string]any{
		{"role_id": "system:wireguard_tunnel", "status_code": "recovering"},
	}}
	reconcileUpdateWithRoleHealth(path, roles, "new")
	expired, err := agentconfig.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(expired.Agent.Update.DeadlineAt+2, 0)
	if _, err := recoverExpiredUpdateOperation(path, expired, now); err != nil {
		t.Fatal(err)
	}
	// A second watchdog with a stale observation must not restart this attempt.
	if _, err := recoverExpiredUpdateOperation(path, expired, now); err != nil {
		t.Fatal(err)
	}
	reconcileUpdateWithRoleHealth(path, map[string]any{"roles": []map[string]any{
		{"role_id": "system:wireguard_tunnel", "status_code": "healthy"},
	}}, "new")
	got, err := agentconfig.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	u := got.Agent.Update
	if u.Status != "timed_out" || u.CompletedAt != now.Unix() || u.ScheduledJobRunID != 17 ||
		u.DeadlineAt != expired.Agent.Update.DeadlineAt || u.RecoveryAttempts != 0 ||
		len(u.Events) != len(expired.Agent.Update.Events)+1 || u.Events[len(u.Events)-1].TerminalStatus != "timed_out" {
		t.Fatalf("health deadline status=%s retries=%d events=%d", u.Status, u.RecoveryAttempts, len(u.Events))
	}
}

func TestWatchdogRechecksOwnershipAndRetainsInterruptedRecovery(t *testing.T) {
	original := startLocalUpdaterForRequest
	t.Cleanup(func() { startLocalUpdaterForRequest = original })
	now := time.Unix(100, 0)
	for _, tc := range []struct {
		name       string
		change     func(*agentconfig.AgentUpdateSection)
		wantStarts int
	}{
		{"different operation", func(u *agentconfig.AgentUpdateSection) { u.OperationID = "other" }, 0},
		{"different owner", func(u *agentconfig.AgentUpdateSection) { u.WorkerBinding = "other" }, 0},
		{"different target", func(u *agentconfig.AgentUpdateSection) { u.TargetBuildID = "other" }, 0},
		{"already settled", func(u *agentconfig.AgentUpdateSection) { u.Status = "success"; u.CompletedAt = 87 }, 0},
		{"deadline renewed", func(u *agentconfig.AgentUpdateSection) { u.DeadlineAt = 111 }, 0},
		{"already advanced", func(u *agentconfig.AgentUpdateSection) { u.Status = "awaiting_health" }, 0},
		{"unconfirmed stage", func(*agentconfig.AgentUpdateSection) {}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), agentconfig.FileName)
			cfg := agentconfig.Default()
			cfg.Agent.Update = agentconfig.AgentUpdateSection{OperationID: "first", WorkerBinding: "owner", Status: "staging", DeadlineAt: 90, TargetBuildID: "new"}
			observed := cfg
			tc.change(&cfg.Agent.Update)
			if err := agentconfig.Save(path, &cfg); err != nil {
				t.Fatal(err)
			}
			starts := 0
			startLocalUpdaterForRequest = func(string) error { starts++; return nil }
			for i := 0; i < 2; i++ {
				if _, err := recoverExpiredUpdateOperation(path, observed, now); err != nil {
					t.Fatal(err)
				}
			}
			got, err := agentconfig.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			u := got.Agent.Update
			if starts != tc.wantStarts || u.RecoveryAttempts != tc.wantStarts || (starts == 0 && (u.Status != cfg.Agent.Update.Status || u.DeadlineAt != cfg.Agent.Update.DeadlineAt)) {
				t.Fatalf("starts=%d status=%q attempts=%d", starts, u.Status, u.RecoveryAttempts)
			}
		})
	}
}

func TestUpdateHealthRejectsWrongBuildAndLateSuccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), agentconfig.FileName)
	cfg := agentconfig.Default()
	cfg.Agent.InstalledBuildID = "new"
	cfg.Agent.Update = agentconfig.AgentUpdateSection{OperationID: "hourly", Status: "awaiting_health", TargetBuildID: "new", DeadlineAt: time.Now().Unix() - 1}
	if err := agentconfig.Save(path, &cfg); err != nil {
		t.Fatal(err)
	}
	healthy := map[string]any{"roles": []map[string]any{{"role_id": "system:wireguard_tunnel", "status_code": "healthy"}}}
	for _, build := range []string{"old", ""} {
		reconcileUpdateWithRoleHealth(path, healthy, build)
		got, err := agentconfig.Load(path)
		if err != nil || got.Agent.Update.Status != "awaiting_health" || len(got.Agent.Update.Events) != 0 {
			t.Fatalf("unverified build reported health: %v", err)
		}
	}
	reconcileUpdateWithRoleHealth(path, healthy, "new")
	got, err := agentconfig.Load(path)
	if err != nil || got.Agent.Update.Status != "timed_out" {
		t.Fatalf("late health status=%q err=%v", got.Agent.Update.Status, err)
	}
}
