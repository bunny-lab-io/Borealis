package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

type repairNativeObject struct {
	APIVersion, Kind string
	Metadata         struct {
		Name, Namespace, UID, ResourceVersion string
		DeletionTimestamp                     *string
		Labels, Annotations                   map[string]string
	}
	Spec   struct{ OperationID, Kind, Step, TargetNodeID string }
	Status struct {
		NodeInfo   struct{ MachineID string }
		Conditions []struct{ Type, Status string }
	}
}

func readOriginalRepairObject(ctx context.Context, command memberRemovalRun, args ...string) (repairNativeObject, error) {
	var o repairNativeObject
	args = append([]string{"kubectl", "get"}, args...)
	raw, err := command(ctx, "", "k3s", append(args, "-o", "json")...)
	if err != nil || len(raw) > 2<<20 || json.Unmarshal([]byte(raw), &o) != nil || o.Metadata.DeletionTimestamp != nil || o.Metadata.ResourceVersion == "" {
		return o, errors.New("original Engine repair resource missing or terminating")
	}
	return o, nil
}

func originalRepairNode(ctx context.Context, req clusterbootstrap.OriginalEngineRepair, command memberRemovalRun, machineFile string) (repairNativeObject, error) {
	var zero repairNativeObject
	local, err := readBootstrapPublicFile(machineFile, 128)
	if err != nil || req.MachineBinding(strings.TrimSpace(string(local))) != req.MachineDigest {
		return zero, errors.New("local Ubuntu machine differs from admission")
	}
	ns, err := readOriginalRepairObject(ctx, command, "namespace", "kube-system")
	if err != nil || ns.APIVersion != "v1" || ns.Kind != "Namespace" || ns.Metadata.Name != "kube-system" || ns.Metadata.UID != req.KubeSystemUID {
		return zero, errors.New("local Kubernetes cluster differs from admission")
	}
	o, err := readOriginalRepairObject(ctx, command, "node", req.Node)
	m := o.Metadata
	ready := 0
	for _, c := range o.Status.Conditions {
		if c.Type == "Ready" {
			if c.Status != "True" {
				return zero, errors.New("original Engine is unavailable")
			}
			ready++
		}
	}
	if err != nil || o.APIVersion != "v1" || o.Kind != "Node" || m.Namespace != "" || m.UID != req.NodeUID || m.Name != req.Node || ready != 1 ||
		req.MachineBinding(o.Status.NodeInfo.MachineID) != req.MachineDigest || m.Annotations["borealis.io/drain-reason"] != "automatic_recovery:"+req.Operation ||
		m.Labels["borealis.io/application-state"] != "drained" || m.Labels["node-role.kubernetes.io/etcd"] != "true" {
		return zero, errors.New("original voter identity, readiness or incident drain differs")
	}
	for _, k := range []string{"etcd.k3s.cattle.io/remove", "etcd.k3s.cattle.io/removed-node-name"} {
		if _, ok := m.Annotations[k]; ok {
			return zero, errors.New("native voter removal in progress")
		}
	}
	for _, role := range []string{"control-plane", "edge", "scheduler", "postgres-primary"} {
		if m.Labels["borealis.io/"+role+"-eligible"] != "false" {
			return zero, errors.New("original Engine role is still eligible")
		}
	}
	return o, nil
}

func originalRepairGrant(ctx context.Context, req clusterbootstrap.OriginalEngineRepair, command memberRemovalRun) (string, error) {
	cr, err := readOriginalRepairObject(ctx, command, "borealisclusteroperations.engine.borealis.io", req.Operation, "-n", "borealis")
	if err != nil || cr.APIVersion != "engine.borealis.io/v1alpha1" || cr.Kind != "BorealisClusterOperation" || cr.Metadata.Namespace != "borealis" ||
		cr.Metadata.Name != req.Operation || cr.Metadata.UID != req.ResourceUID || cr.Spec.OperationID != req.Operation || cr.Spec.Kind != "node_maintenance" ||
		cr.Spec.TargetNodeID != req.NodeID || cr.Spec.Step != clusterbootstrap.OriginalEngineRepairStep {
		return "", errors.New("original repair operation identity or step differs")
	}
	return cr.Metadata.Annotations[clusterbootstrap.RepairGrantAnnotation], nil
}

func (m *manager) persistOriginalEngineDrain(ctx context.Context, params map[string]any) (map[string]any, error) {
	raw, _ := params["payload"].(string)
	req, err := clusterbootstrap.ParseOriginalEngineRepair(raw)
	if err != nil || len(params) != 1 || req.Node != m.nodeName {
		return nil, errors.New("original Engine repair request differs from local host")
	}
	m.memberLifecycle.Lock()
	defer m.memberLifecycle.Unlock()
	return runOriginalEngineRepair(ctx, req, run, "/etc/machine-id", memberFencePath, memberFenceDropIn, k3sJoinConfigPath)
}

func runOriginalEngineRepair(ctx context.Context, req clusterbootstrap.OriginalEngineRepair, command memberRemovalRun, machine, marker, dropIn, config string) (map[string]any, error) {
	checkFence := func() error {
		for _, path := range []string{marker, dropIn} {
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				return errors.New("member removal fence present or unreadable")
			}
		}
		return nil
	}
	job := func() (string, time.Time, error) {
		return inspectActiveNodeJob(ctx, command, "borealis", req.Job, req.Node, req.Operation, clusterbootstrap.OriginalEngineRepairStep, req.Args())
	}
	if err := checkFence(); err != nil {
		return nil, err
	}
	uid, deadline, err := job()
	if err != nil {
		return nil, err
	}
	ctx, stop := context.WithDeadline(ctx, deadline)
	defer stop()
	if req.VerifyOnly {
		if _, err = originalRepairNode(ctx, req, command, machine); err != nil {
			return nil, err
		}
		if _, err = originalRepairGrant(ctx, req, command); err != nil {
			return nil, err
		}
		outcome, err := originalStartupDrain(config, false)
		if err != nil {
			return nil, err
		}
		latest, _, err := job()
		if err != nil || latest != uid || ctx.Err() != nil {
			return nil, errors.New("original repair observation lost Job ownership")
		}
		return map[string]any{"request": req, "job_uid": uid, "startup": outcome}, nil
	}
	for ctx.Err() == nil {
		node, err := originalRepairNode(ctx, req, command, machine)
		if err != nil {
			return nil, err
		}
		if _, err = originalRepairGrant(ctx, req, command); err != nil {
			return nil, err
		}
		var random [32]byte
		if _, err = rand.Read(random[:]); err != nil {
			return nil, err
		}
		challenge := req.Challenge(uid, hex.EncodeToString(random[:]))
		if challenge == "" {
			return nil, errors.New("original repair Job lacks native UID")
		}
		// The host clock bounds each challenge from before publication. A
		// cached response for a previous process or Job cannot satisfy it.
		freshUntil := time.Now().Add(8 * time.Second)
		patch, _ := json.Marshal(map[string]any{"metadata": map[string]any{"uid": req.NodeUID, "resourceVersion": node.Metadata.ResourceVersion, "annotations": map[string]string{clusterbootstrap.RepairChallengeAnnotation: challenge}}})
		if _, err = command(ctx, "", "k3s", "kubectl", "patch", "node", req.Node, "--type=merge", "-p", string(patch)); err != nil {
			return nil, errors.New("could not publish original Engine repair challenge")
		}
		for time.Now().Before(freshUntil) && ctx.Err() == nil {
			grant, err := originalRepairGrant(ctx, req, command)
			if err != nil {
				return nil, err
			}
			if grant == challenge {
				original, err := originalRepairNode(ctx, req, command, machine)
				if err != nil || original.Metadata.Annotations[clusterbootstrap.RepairChallengeAnnotation] != challenge {
					return nil, errors.New("original Engine repair challenge changed")
				}
				latest, _, err := job()
				if err != nil || latest != uid {
					return nil, errors.New("original repair Job changed before persistence")
				}
				if err = checkFence(); err != nil {
					return nil, err
				}
				if !time.Now().Before(freshUntil) || ctx.Err() != nil {
					break
				}
				outcome, err := originalStartupDrain(config, true)
				if err != nil {
					var check originalStartupCheck
					if errors.As(err, &check) {
						return map[string]any{"request": req, "job_uid": uid, "startup": "startup_attempt_unconfirmed", "check": string(check)}, nil
					}
					return nil, err
				}
				return map[string]any{"request": req, "job_uid": uid, "startup": outcome}, nil
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(400 * time.Millisecond):
			}
		}
	}
	return nil, ctx.Err()
}

func originalRepairAck(raw []byte, req clusterbootstrap.OriginalEngineRepair) (clusterbootstrap.OriginalRepairResult, error) {
	var ack struct {
		OK     bool
		Verb   string
		Result clusterbootstrap.OriginalRepairResult
	}
	if json.Unmarshal(raw, &ack) != nil || !ack.OK || ack.Verb != clusterbootstrap.OriginalEngineRepairVerb || !ack.Result.Valid(req) {
		return ack.Result, errors.New("original Engine repair acknowledgement is unconfirmed")
	}
	return ack.Result, nil
}

func recordOriginalRepairAck(raw []byte, req clusterbootstrap.OriginalEngineRepair) error {
	ack, err := originalRepairAck(raw, req)
	if err != nil {
		return err
	}
	data, err := json.Marshal(ack)
	if err != nil || len(data) > 4096 {
		return errors.New("invalid original Engine repair receipt")
	}
	out, err := os.OpenFile("/dev/termination-log", os.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer out.Close()
	st, err := out.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return errors.New("invalid repair termination log")
	}
	if err = out.Truncate(0); err != nil {
		return err
	}
	_, err = out.Write(data)
	return err
}

type originalStartupCheck string

func (check originalStartupCheck) Error() string { return string(check) }
func originalStartupDrain(path string, apply bool) (string, error) {
	_, absent := os.Lstat(path)
	if errors.Is(absent, os.ErrNotExist) {
		// Only an absent joined config and the original conversion marker
		// establish the founding node's separate, native-only drain path.

		raw, e := readBootstrapPublicFile(filepath.Join(filepath.Dir(path), "30-borealis-cluster.yaml"), 4096)
		if e != nil || !bytes.Contains(append([]byte{'\n'}, raw...), []byte("\ncluster-init: true\n")) {
			return "", originalStartupCheck("startup_file_missing")
		}
		return "founding_native_drain", nil
	}
	before, err := readBootstrapPublicFile(path, 1<<20)
	if err != nil {
		return "", originalStartupCheck("startup_file_unreadable")
	}
	desired, err := joinedK3sRuntimeLabels(before, "drained")
	if err != nil {
		return "", originalStartupCheck("startup_label_layout")
	}
	if !canonicalDrainLabels(desired) {
		return "", originalStartupCheck("startup_label_layout")
	}
	if !bytes.Equal(before, desired) {
		if !apply {
			return "joined_needs_drain", nil
		}
		if err = replaceSecureConfig(path, desired); err != nil {
			return "", originalStartupCheck("startup_file_replace")
		}
	}
	// Retain durable proof across power loss between rename and Job completion.
	{
		dir, err := os.Open(filepath.Dir(path))
		if err != nil {
			return "", originalStartupCheck("startup_directory_sync")
		}
		defer dir.Close()
		if err = dir.Sync(); err != nil {
			return "", originalStartupCheck("startup_directory_sync")
		}
	}
	after, err := readBootstrapPublicFile(path, 1<<20)
	if err != nil || !bytes.Equal(after, desired) {
		return "", originalStartupCheck("startup_readback")
	}
	return "joined_drained", nil
}

// The shipped K3s join file has one top-level node-label list. Text from
// another YAML key cannot establish which labels the kubelet will register.
func canonicalDrainLabels(raw []byte) bool {
	expected := map[string]bool{
		"- borealis.io/application-state=drained":       true,
		"- borealis.io/control-plane-eligible=false":    true,
		"- borealis.io/edge-eligible=false":             true,
		"- borealis.io/scheduler-eligible=false":        true,
		"- borealis.io/postgres-primary-eligible=false": true,
	}
	inside := false
	lists := 0
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if !strings.HasPrefix(line, " ") {
			inside = line == "node-label:"
			if inside {
				lists++
			}
			continue
		}
		if inside && strings.HasPrefix(line, "  - ") {
			delete(expected, trimmed)
		}
	}
	return lists == 1 && len(expected) == 0
}
