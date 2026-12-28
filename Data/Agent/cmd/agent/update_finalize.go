package main

import (
	"fmt"
	"os"
	"strings"
	"time"

	agentconfig "github.com/bunny-lab-io/borealis/go-agent/internal/config"
)

func finalizeDeferredUpdate(configPath string, buildID string, expectedSHA256 string) error {
	normalizedBuildID := agentconfig.NormalizeBuildID(buildID)
	if normalizedBuildID == "" || strings.EqualFold(normalizedBuildID, "dev") {
		return fmt.Errorf("build id missing")
	}
	expected := strings.TrimSpace(strings.ToLower(expectedSHA256))
	if expected != "" {
		exePath, err := os.Executable()
		if err != nil {
			return err
		}
		actual, err := sha256File(exePath)
		if err != nil {
			return err
		}
		if !strings.EqualFold(actual, expected) {
			return fmt.Errorf("Agent binary hash mismatch expected=%s actual=%s", expected, actual)
		}
		_ = os.Remove(exePath + ".update")
	}
	if strings.TrimSpace(configPath) == "" {
		resolved, err := agentconfig.PathFromBinary()
		if err != nil {
			return err
		}
		configPath = resolved
	}
	return agentconfig.UpdateWithWriter(configPath, "updater:installed_build", func(current *agentconfig.AgentConfig) {
		current.Agent.InstalledBuildID = normalizedBuildID
		if updateOperationIsActive(current.Agent.Update) {
			current.Agent.Update.Status = "awaiting_reconnect"
			current.Agent.Update.UpdatedAt = time.Now().Unix()
			current.Agent.Update.CompletedAt = 0
			current.Agent.Update.LastError = ""
			current.Agent.Update.InstalledBuildAfter = normalizedBuildID
		}
	})
}
