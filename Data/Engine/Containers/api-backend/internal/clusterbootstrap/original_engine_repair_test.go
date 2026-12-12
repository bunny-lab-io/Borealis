package clusterbootstrap

import (
	"strings"
	"testing"
)

func TestOriginalEngineRepairBindsModeJobMachineAndGeneration(t *testing.T) {
	const id = "9e5c0aed-bbd8-493d-a8d6-b79b34966c01"
	const other = "8e5c0aed-bbd8-493d-a8d6-b79b34966c01"
	r := OriginalEngineRepair{Cluster: id, Admission: id, Operation: id, ResourceUID: id, Attempt: 1, NodeID: id, NodeUID: id, Node: "engine", KubeSystemUID: id, Job: "job"}
	r.MachineDigest = r.MachineBinding(strings.Repeat("a", 32))
	raw := r.Args()[4]
	read, err := ParseOriginalEngineRepair(raw)
	if err != nil || read != r {
		t.Fatal(err)
	}
	if _, err = ParseOriginalEngineRepair(strings.Replace(raw, `"repair_attempt":1`, `"repair_attempt":2,"repair_attempt":1`, 1)); err == nil {
		t.Fatal("accepted ambiguous attempt")
	}
	if r.MachineBinding(strings.Repeat("0", 32)) != "" {
		t.Fatal("accepted unknown machine")
	}
	nonce := strings.Repeat("a", 64)
	challenge := r.Challenge(id, nonce)
	if !r.ValidChallenge(challenge, id) || r.ValidChallenge(challenge, other) {
		t.Fatal("challenge lost Job identity")
	}
	probe := r
	probe.VerifyOnly = true
	if probe.ValidChallenge(challenge, id) {
		t.Fatal("write grant crossed into read-only Job")
	}
	changed := r
	changed.Attempt++
	if changed.ValidChallenge(challenge, id) {
		t.Fatal("grant survived retry")
	}
	proof := OriginalRepairResult{Request: r, JobUID: id, Startup: "joined_needs_drain"}
	if proof.Valid(r) {
		t.Fatal("write Job reported success with active startup labels")
	}
	proof.Request = probe
	if !proof.Valid(probe) || proof.Valid(r) {
		t.Fatal("readback was not bound to exact request")
	}
	failure := OriginalRepairResult{Request: r, JobUID: id, Startup: "startup_attempt_unconfirmed", Check: "startup_file_replace"}
	if !failure.Valid(r) {
		t.Fatal("rejected verified failure check")
	}
	failure.Request = probe
	if failure.Valid(probe) {
		t.Fatal("readback claimed a write attempt")
	}
	failure.Request = r
	failure.Check = "unexpected process output"
	if failure.Valid(r) {
		t.Fatal("accepted unbounded failure detail")
	}
	failure.Startup = "joined_drained"
	if failure.Valid(r) {
		t.Fatal("accepted contradictory success and failure evidence")
	}
}
