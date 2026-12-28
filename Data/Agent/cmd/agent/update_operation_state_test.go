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
