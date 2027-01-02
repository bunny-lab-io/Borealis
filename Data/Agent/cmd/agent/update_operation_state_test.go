package main

import (
	"path/filepath"
	"testing"

	agentconfig "github.com/bunny-lab-io/borealis/go-agent/internal/config"
)

func TestTerminalUpdateOperationCannotBeResurrectedByHourlyCheck(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), agentconfig.FileName)
	cfg := agentconfig.AgentConfig{}
	cfg.Agent.Update = agentconfig.AgentUpdateSection{
		OperationID: "op-complete",
		Source:      updateSourceOperator,
		Status:      "success",
		CompletedAt: 1700000000,
	}
	if err := agentconfig.Save(configPath, &cfg); err != nil {
		t.Fatal(err)
	}

	markConfigUpdateOperation(configPath, "running", "")
	// A subsequent automatic check may fail before a new operation exists.
	markConfigUpdateOperation(configPath, "failed", "manifest unavailable")
	loaded, err := agentconfig.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Agent.Update.Status != "success" || loaded.Agent.Update.CompletedAt != 1700000000 {
		t.Fatalf("terminal update was resurrected: %+v", loaded.Agent.Update)
	}
}

func TestActiveUpdateRetainsFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), agentconfig.FileName)
	cfg := agentconfig.Default()
	cfg.Agent.Update = agentconfig.AgentUpdateSection{OperationID: "current", Status: "running"}
	if err := agentconfig.Save(path, &cfg); err != nil {
		t.Fatal(err)
	}
	markConfigUpdateOperation(path, "failed", "manifest unavailable")
	loaded, err := agentconfig.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	got := loaded.Agent.Update
	if got.OperationID != "current" || got.Status != "failed" || got.LastError != "manifest unavailable" || got.CompletedAt == 0 {
		t.Fatalf("lost active failure: %+v", got)
	}
}

func TestDeferredBuildReceiptCannotReopenSettledUpdate(t *testing.T) {
	for _, status := range []string{"restarting", "success", "timed_out"} {
		t.Run(status, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), agentconfig.FileName)
			cfg := agentconfig.Default()
			cfg.Agent.Update = agentconfig.AgentUpdateSection{OperationID: "once", Status: status, TargetBuildID: "new"}
			if status != "restarting" {
				cfg.Agent.Update.CompletedAt = 100
			}
			if err := agentconfig.Save(path, &cfg); err != nil {
				t.Fatal(err)
			}
			if err := finalizeDeferredUpdate(path, "NEW", ""); err != nil {
				t.Fatal(err)
			}
			got, err := agentconfig.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			u := got.Agent.Update
			if got.Agent.InstalledBuildID != "new" || u.OperationID != "once" || u.CompletedAt != cfg.Agent.Update.CompletedAt {
				t.Fatal("build receipt changed update identity or completion")
			}
			if status == "restarting" {
				if u.Status != "awaiting_reconnect" || u.InstalledBuildAfter != "new" {
					t.Fatal("active update did not enter health gate")
				}
			} else if u.Status != status {
				t.Fatal("reopened terminal outcome")
			}
		})
	}
}
