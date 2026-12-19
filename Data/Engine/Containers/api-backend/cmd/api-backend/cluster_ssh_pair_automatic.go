package main

import (
	"encoding/json"

	"slices"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// The original plan and confirmation remain byte-for-byte authoritative.
// Only the execution generation and holder change. A manual grant has its
// own explicit marker and must never be inferred from automatic attempt 2.
const pairRecoveryAttempts = 5
const pairReadinessWindow = 3 * time.Minute

type pairAutomatic struct {
	Attempt    int64  `json:"attempt"`
	Controller string `json:"controller"`
	After      int64  `json:"after"`
}

func automaticPair(payload string) (pairAutomatic, bool) {
	var p struct {
		Auto      *pairAutomatic  `json:"ssh_pair_auto"`
		Offset    int64           `json:"ssh_pair_reconciliation"`
		Resume    json.RawMessage `json:"ssh_pair_resume"`
		Readiness struct {
			Version int `json:"version"`
		} `json:"ssh_preparation_readiness"`
	}
	if json.Unmarshal([]byte(payload), &p) != nil || p.Auto == nil || p.Readiness.Version != 5 || len(p.Resume) != 0 {
		return pairAutomatic{}, false
	}
	a := *p.Auto
	validAttempt := p.Offset == 0 && a.Attempt == 0 || p.Offset == 1 && a.Attempt >= 1 && a.Attempt <= pairRecoveryAttempts
	return a, validAttempt && a.Controller != "" && len(a.Controller) <= 1024 && a.After > 0
}

func pairExecutionHolder(original string, payload ...string) string {
	if len(payload) == 1 {
		if a, ok := automaticPair(payload[0]); ok {
			return a.Controller
		}
	}
	return original
}

func manualPair(payload string) bool {
	if _, ok := automaticPair(payload); ok {
		return false
	}
	return pairRecoveryOffset(payload) == 2
}

func nextPairRecovery(offset, now int64, controller string) pairAutomatic {
	if offset < 0 || offset >= pairRecoveryAttempts {
		return pairAutomatic{}
	}
	delay := int64(15) << offset
	if delay > 120 {
		delay = 120
	}
	return pairAutomatic{Attempt: offset + 1, Controller: controller, After: now + delay}
}

// Bind a second digest at review, never reconstruct it from a changed host.
// A live read must first pass full network, socket and executable validation.
// Only the transient K3s process attributes may differ across generations.
// snapshotReadFor still pins the complete live evidence within each claim.
func pairRestartDigest(baseline clusterbootstrap.Expected, proof clusterSSHParentProof, inspection, version string, v clusterSSHPreparationSnapshot) (string, error) {
	plan, err := clusterSSHPreparationConfigurationPlan(baseline, proof, inspection, version, v.Sources)
	if err != nil || len(v.Sources) != 1 || !validClusterSSHPreparationDigest(v.Observation) {
		return "", clusterbootstrap.ErrPreparationConfig
	}
	config, err := clusterbootstrap.PreparationPlanConfigurationDigest(plan, v.Settings)
	if err != nil {
		return "", err
	}
	sources := slices.Clone(v.Sources)
	k := &sources[0].Kubelet
	k.PID, k.StartTicks, k.Invocation, k.ListenerInode, k.MountNamespace = 0, 0, "", 0, 0
	return clusterSSHPreparationDigest(struct {
		Domain, Inspection, Config, Secret, Postgres string
		Sources                                      []clusterbootstrap.SourceNetwork
	}{"pair-process-restart-v1", inspection, config, v.Observation, v.Storage.Requirements.PostgresImage.Resolved, sources})
}
