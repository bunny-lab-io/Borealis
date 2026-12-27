package agentruntime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	agentconfig "github.com/bunny-lab-io/borealis/go-agent/internal/config"
	agenttransport "github.com/bunny-lab-io/borealis/go-agent/internal/transport"
)

var startLocalUpdaterForRequest = startLocalUpdater

func (a *Agent) handleUpdateRequest(ctx context.Context, payload any) (any, error) {
	return a.prepareUpdate(payload, "")
}

func (a *Agent) prepareUpdate(payload any, binding string) (any, error) {
	if a == nil {
		return map[string]any{"status": "error", "detail": "agent unavailable"}, nil
	}
	a.updateMu.Lock()
	defer a.updateMu.Unlock()
	body, _ := payload.(map[string]any)
	current, err := agentconfig.Load(a.configPath)
	if err != nil {
		return map[string]any{"status": "error", "detail": "cannot verify current update"}, nil
	}
	if updateOperationActive(current.Agent.Update) || (binding != "" && current.Agent.Update.OperationID == stringFromPayload(body, "operation_id")) {
		return map[string]any{
			"status":       "active",
			"operation_id": current.Agent.Update.OperationID,
			"detail":       "Agent update already underway.",
		}, nil
	}
	operation := a.previewUpdateOperation(
		stringFromPayload(body, "operation_id", "request_id"),
		"update_now",
	)
	operation.Source = stringFromPayload(body, "source")
	if operation.Source == "" {
		operation.Source = "operator_initiated"
	}
	operation.RequestedBy = stringFromPayload(body, "requested_by")
	operation.WorkerBinding = binding
	operation.ScheduledJobID = int64FromPayload(body, "scheduled_job_id")
	if binding == "" && operation.ScheduledJobID == 0 {
		operation.ScheduledJobID = int64FromPayload(body, "job_id")
	}
	operation.ScheduledJobRunID = int64FromPayload(body, "scheduled_job_run_id", "run_id")
	stored, err := a.authClient.StoreAgentUpdateOperationDetails(operation)
	if err != nil {
		return map[string]any{"status": "error", "detail": "could not persist update operation"}, nil
	}
	response := map[string]any{
		"status":       "ok",
		"operation_id": stored.OperationID,
	}
	if binding != "" {
		persisted, readErr := agentconfig.Load(a.configPath)
		if readErr != nil || persisted.Agent.Update.WorkerBinding != binding || persisted.Agent.Update.OperationID != stored.OperationID {
			return nil, errWorkerOperation
		}
	}
	return a.responseWithUpdateAfterAck(response, stored, "update request"), nil
}

func (a *Agent) handleAgentMaintenanceRequest(ctx context.Context, payload any) (any, error) {
	return a.handleUpdateRequest(ctx, payload)
}

func (a *Agent) responseWithUpdateAfterAck(response map[string]any, operation agentconfig.AgentUpdateSection, reason string) any {
	if a == nil {
		return response
	}
	return agenttransport.NewAfterAckResponse(response, func() {
		a.startLocalUpdaterAfterAck(operation, reason)
	})
}

func (a *Agent) previewUpdateOperation(operationID string, kind string) agentconfig.AgentUpdateSection {
	now := time.Now().Unix()
	if strings.TrimSpace(operationID) == "" {
		operationID = fmt.Sprintf("%d", now)
	}
	return agentconfig.AgentUpdateSection{
		OperationID: strings.TrimSpace(operationID),
		Kind:        strings.TrimSpace(kind),
		Status:      "ack_pending_config",
		StartedAt:   now,
		UpdatedAt:   now,
		DeadlineAt:  now + int64(15*time.Minute/time.Second),
	}
}

// The transport already runs AfterAck asynchronously. Keep updater execution
// and its persisted result inside that callback's lifetime.
func (a *Agent) startLocalUpdaterAfterAck(operation agentconfig.AgentUpdateSection, reason string) {
	if a == nil {
		return
	}
	configPath := a.configPath
	current, loadErr := agentconfig.Load(configPath)
	if loadErr != nil || current.Agent.Update.OperationID != operation.OperationID ||
		current.Agent.Update.WorkerBinding != operation.WorkerBinding || current.Agent.Update.Status != "requested" {
		return
	}
	logger := a.logger
	if logger != nil {
		logger.Printf("update operation starting after %s ack operation_id=%s", reason, operation.OperationID)
	}
	if err := startLocalUpdaterForRequest(configPath); err != nil {
		markUpdateOperationStatus(configPath, operation, "failed", err.Error())
		if logger != nil {
			logger.Printf("local updater start failed after %s: %v", reason, err)
		}
		return
	}
	markUpdateOperationStatus(configPath, operation, "updater_started", "")
}

func int64FromPayload(payload map[string]any, keys ...string) int64 {
	for _, key := range keys {
		value, exists := payload[key]
		if !exists {
			continue
		}
		switch typed := value.(type) {
		case int64:
			return typed
		case int:
			return int64(typed)
		case float64:
			return int64(typed)
		}
	}
	return 0
}

func stringFromPayload(payload map[string]any, keys ...string) string {
	for _, key := range keys {
		if payload == nil {
			return ""
		}
		value, exists := payload[key]
		if !exists {
			continue
		}
		switch typed := value.(type) {
		case string:
			if text := strings.TrimSpace(typed); text != "" {
				return text
			}
		case fmt.Stringer:
			if text := strings.TrimSpace(typed.String()); text != "" {
				return text
			}
		default:
			if text := strings.TrimSpace(fmt.Sprint(value)); text != "" && text != "<nil>" {
				return text
			}
		}
	}
	return ""
}

func removeUpdateStatusFile(configPath string) {
	base := filepath.Dir(strings.TrimSpace(configPath))
	if base == "." || base == "" {
		base, _ = os.Getwd()
	}
	_ = os.Remove(filepath.Join(base, "Updater", "update_status.json"))
}

func writeInstalledBuildID(configPath string, buildID string) error {
	removeUpdateStatusFile(configPath)
	buildID = agentconfig.NormalizeBuildID(buildID)
	if buildID == "" || strings.EqualFold(buildID, "dev") {
		return nil
	}
	cfg, err := agentconfig.LoadOrCreate(configPath)
	if err != nil {
		return err
	}
	cfg.Agent.InstalledBuildID = buildID
	if updateOperationCanEnterHealthGate(cfg.Agent.Update) {
		now := time.Now().Unix()
		cfg.Agent.Update.Status = "awaiting_health"
		cfg.Agent.Update.UpdatedAt = now
		cfg.Agent.Update.CompletedAt = 0
		cfg.Agent.Update.LastError = ""
		cfg.Agent.Update.InstalledBuildAfter = buildID
	}
	if err := agentconfig.Save(configPath, &cfg); err != nil {
		return err
	}
	return nil
}

func updateOperationCanEnterHealthGate(update agentconfig.AgentUpdateSection) bool {
	if strings.TrimSpace(update.OperationID) == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(update.Status)) {
	case "staging", "restarting", "awaiting_reconnect", "awaiting_health", "verifying", "recovering":
		return true
	default:
		return false
	}
}

func markUpdateOperationStatus(configPath string, operation agentconfig.AgentUpdateSection, status string, detail string) {
	status = strings.ToLower(strings.TrimSpace(status))
	if status == "" {
		return
	}
	_ = agentconfig.UpdateWithWriter(configPath, "runtime:update_operation", func(cfg *agentconfig.AgentConfig) {
		// A completed or superseding updater can win the race with the
		// launcher returning. Never regress the newer health checkpoint.
		current := cfg.Agent.Update
		if current.OperationID == "" || current.OperationID != operation.OperationID || current.WorkerBinding != operation.WorkerBinding || current.Status != "requested" {
			return
		}
		now := time.Now().Unix()
		cfg.Agent.Update.Status = status
		cfg.Agent.Update.UpdatedAt = now
		cfg.Agent.Update.LastError = strings.TrimSpace(detail)
		if status == "success" || status == "failed" {
			cfg.Agent.Update.CompletedAt = now
		}
	})
}
