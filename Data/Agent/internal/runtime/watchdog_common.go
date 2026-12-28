package agentruntime

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	agentconfig "github.com/bunny-lab-io/borealis/go-agent/internal/config"
	"github.com/bunny-lab-io/borealis/go-agent/internal/logutil"
)

type watchdogUpdateActivity struct {
	Active  bool
	Expired bool
	Reason  string
}

func watchdogUpdateState(configPath string, cfg agentconfig.AgentConfig, now time.Time) watchdogUpdateActivity {
	if updateOperationActive(cfg.Agent.Update) {
		deadline := cfg.Agent.Update.DeadlineAt
		if deadline <= 0 {
			base := cfg.Agent.Update.UpdatedAt
			if base <= 0 {
				base = cfg.Agent.Update.StartedAt
			}
			deadline = base + int64(15*time.Minute/time.Second)
		}
		expired := deadline > 0 && now.Unix() > deadline
		return watchdogUpdateActivity{
			Active:  true,
			Expired: expired,
			Reason:  fmt.Sprintf("operation_status=%s", cfg.Agent.Update.Status),
		}
	}
	if updateFilesActive(configPath, now) {
		return watchdogUpdateActivity{Active: true, Expired: false, Reason: "update_files_active"}
	}
	return watchdogUpdateActivity{}
}

func updateOperationActive(update agentconfig.AgentUpdateSection) bool {
	switch strings.ToLower(strings.TrimSpace(update.Status)) {
	case "requested", "config_written", "updater_started", "running", "staging", "restarting", "awaiting_reconnect", "awaiting_health", "verifying", "rollback_requested", "rollback_started", "factory_reset_requested", "factory_reset_started":
		return strings.TrimSpace(update.OperationID) != ""
	default:
		return false
	}
}

// A restarted runtime can already be reporting the target build while one
// required role is still recovering. Retrying installation cannot settle that
// health check. Keep the original deadline, operation and failure evidence.
func updateHasReportedHealth(cfg *agentconfig.AgentConfig) bool {
	u := &cfg.Agent.Update
	if u.Status != "awaiting_health" || u.TargetBuildID == "" ||
		u.InstalledBuildAfter != u.TargetBuildID || cfg.Agent.InstalledBuildID != u.TargetBuildID {
		return false
	}
	for _, event := range u.Events {
		if event.ParentPhaseID == "verifying_post_update_health" && strings.HasPrefix(event.PhaseID, "role:") {
			return true
		}
	}
	return false
}

func recoverExpiredUpdateOperation(configPath string, cfg agentconfig.AgentConfig, now time.Time) (bool, error) {
	observed := cfg.Agent.Update
	if strings.HasPrefix(observed.Status, "factory_reset_") {
		return false, nil
	}
	var retry, timedOut bool
	err := agentconfig.UpdateWithWriter(configPath, "watchdog:update_recovery", func(current *agentconfig.AgentConfig) {
		u := &current.Agent.Update
		// Another writer may have settled, replaced or advanced the operation.
		if u.OperationID != observed.OperationID || u.WorkerBinding != observed.WorkerBinding ||
			u.TargetBuildID != observed.TargetBuildID || u.Status != observed.Status ||
			u.CompletedAt != 0 || u.PreviousEnrollment || !watchdogUpdateState(configPath, *current, now).Expired {
			return
		}
		if updateHasReportedHealth(current) {
			timeOutUpdateHealth(u, now.Unix())
			timedOut = true
			return
		}
		u.Status = "factory_reset_started"
		u.UpdatedAt = now.Unix()
		u.DeadlineAt = now.Add(15 * time.Minute).Unix()
		u.LastError = ""
		u.RecoveryAttempts++
		retry = true
	})
	if err != nil {
		return true, err
	}
	if timedOut {
		logWatchdog(configPath, "watchdog", "update_health", "timed_out", "role_health_deadline", nil)
		return false, nil // Continue independent service liveness checks.
	}
	if !retry {
		return true, nil
	}
	err = startLocalUpdaterForRequest(configPath)
	if err == nil {
		logWatchdog(configPath, "watchdog", "update_recovery", "started", "operation_status="+observed.Status, nil)
	}
	return true, err
}

func updateFilesActive(configPath string, now time.Time) bool {
	root := filepath.Dir(configPath)
	for _, candidate := range []string{
		filepath.Join(root, "Agent.exe.update"),
		filepath.Join(root, "Agent.exe.update.tmp"),
		filepath.Join(root, "Agent.exe.tmp"),
		filepath.Join(root, "Agent.update"),
		filepath.Join(root, "Agent.update.tmp"),
		filepath.Join(root, "Temp", "Updater"),
		filepath.Join(root, "Updater"),
	} {
		if info, err := os.Stat(candidate); err == nil {
			if now.Sub(info.ModTime()) > 15*time.Minute {
				continue
			}
			return true
		}
	}
	return false
}

func recordWatchdogRecovery(configPath string, action string, reason string) {
	_ = agentconfig.UpdateWithWriter(configPath, "watchdog:recovery", func(cfg *agentconfig.AgentConfig) {
		cfg.Agent.Liveness.LastRecoveryAction = strings.TrimSpace(action + ":" + reason)
		cfg.Agent.Liveness.LastRecoveryAt = time.Now().Unix()
	})
}

func logWatchdog(configPath string, component string, action string, outcome string, reason string, err error) {
	errorText := ""
	if err != nil {
		errorText = err.Error()
	}
	logutil.Append(
		filepath.Join(filepath.Dir(configPath), "Logs", "Agent", "role_recovery.log"),
		logutil.RetentionDaysFromConfig(configPath),
		"[%s] [role-recovery] component=%s role_id=watchdog action=%s outcome=%s reason=%s error=%s",
		time.Now().Format("2006-01-02T15:04:05"),
		component,
		action,
		outcome,
		strings.ReplaceAll(strings.TrimSpace(reason), "\n", " "),
		strings.ReplaceAll(strings.TrimSpace(errorText), "\n", " "),
	)
}
