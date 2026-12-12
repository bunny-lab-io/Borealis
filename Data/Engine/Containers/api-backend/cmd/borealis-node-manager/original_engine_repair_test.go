package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestOriginalEngineRepairRequiresLocalMachineActiveJobAndFreshGrant(t *testing.T) {
	for _, mode := range []string{"repair", "wrong machine", "foreign Job", "replaced operation", "old grant", "removal fence", "lost grant", "missing startup file", "founding", "read only", "read only drained"} {
		t.Run(mode, func(t *testing.T) {
			const machine = "01234567890abcdef01234567890abcd"
			const uid = "12345678-90ab-4def-8123-4567890abcdf"
			const jobUID = "a2345678-90ab-4def-8123-4567890abcdf"
			req := clusterbootstrap.OriginalEngineRepair{Cluster: uid, Admission: uid, Operation: uid, ResourceUID: uid, Attempt: 1, NodeID: uid, NodeUID: uid, Node: "engine-one", KubeSystemUID: uid, Job: "fixed-job"}
			req.MachineDigest = req.MachineBinding(machine)
			root := t.TempDir()
			config, local, fence := filepath.Join(root, "join.yaml"), filepath.Join(root, "machine"), filepath.Join(root, "removal")
			initial := "server: original\nnode-label:\n  - borealis.io/engine-node=true\n  - borealis.io/application-state=active\n  - borealis.io/control-plane-eligible=true\n  - borealis.io/edge-eligible=true\n  - borealis.io/scheduler-eligible=true\n  - borealis.io/postgres-primary-eligible=true\n"
			if mode == "read only" || mode == "read only drained" {
				req.VerifyOnly = true
			}
			if mode == "read only drained" {
				revised, err := joinedK3sRuntimeLabels([]byte(initial), "drained")
				if err != nil {
					t.Fatal(err)
				}
				initial = string(revised)
			}
			if mode == "founding" {
				if err := os.WriteFile(filepath.Join(root, "30-borealis-cluster.yaml"), []byte("cluster-init: true\ntls-san:\n  - 192.0.2.1\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if mode != "missing startup file" && mode != "founding" {
				if err := os.WriteFile(config, []byte(initial), 0600); err != nil {
					t.Fatal(err)
				}
			}
			value := machine
			if mode == "wrong machine" {
				value = strings.Repeat("a", 32)
			}
			if err := os.WriteFile(local, []byte(value+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if mode == "removal fence" {
				if err := os.WriteFile(fence, []byte("fenced"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			challenge := ""
			command := func(ctx context.Context, wd, bin string, args ...string) (string, error) {
				marshal := func(v any) (string, error) { b, err := json.Marshal(v); return string(b), err }
				var o repairNativeObject
				o.Metadata.ResourceVersion = "34"
				switch {
				case slices.Contains(args, "job"):
					actual := jobUID
					if mode == "foreign Job" && challenge != "" {
						actual = uid
					}
					return marshal(map[string]any{"metadata": map[string]any{"name": req.Job, "namespace": "borealis", "uid": actual, "labels": map[string]string{"app.kubernetes.io/name": "borealis-node-action", "borealis.io/operation-id": req.Operation}, "annotations": map[string]string{"borealis.io/operation-step": clusterbootstrap.OriginalEngineRepairStep}},
						"spec":   map[string]any{"activeDeadlineSeconds": 120, "template": map[string]any{"spec": map[string]any{"nodeName": req.Node, "serviceAccountName": "borealis-cluster-controller", "containers": []any{map[string]any{"name": "action", "command": []string{"/usr/local/bin/borealis-node-manager"}, "args": req.Args()}}}}},
						"status": map[string]any{"active": 1, "startTime": time.Now().UTC()}})
				case slices.Contains(args, "patch"):
					var patch repairNativeObject
					if json.Unmarshal([]byte(args[len(args)-1]), &patch) != nil || patch.Metadata.UID != req.NodeUID || patch.Metadata.ResourceVersion != "34" {
						t.Fatal("challenge without preconditions")
					}
					challenge = patch.Metadata.Annotations[clusterbootstrap.RepairChallengeAnnotation]
					if !req.ValidChallenge(challenge, jobUID) {
						t.Fatal("challenge did not bind Job and attempt")
					}
					return "", nil
				case slices.Contains(args, "namespace"):
					o.APIVersion, o.Kind, o.Metadata.Name, o.Metadata.UID = "v1", "Namespace", "kube-system", uid
				case slices.Contains(args, "node"):
					o.APIVersion, o.Kind, o.Metadata.Name, o.Metadata.UID = "v1", "Node", req.Node, req.NodeUID
					o.Metadata.Annotations = map[string]string{"borealis.io/drain-reason": "automatic_recovery:" + req.Operation, clusterbootstrap.RepairChallengeAnnotation: challenge}
					o.Metadata.Labels = map[string]string{"borealis.io/application-state": "drained", "node-role.kubernetes.io/etcd": "true"}
					for _, role := range []string{"control-plane", "edge", "scheduler", "postgres-primary"} {
						o.Metadata.Labels["borealis.io/"+role+"-eligible"] = "false"
					}
					o.Status.NodeInfo.MachineID = machine
					o.Status.Conditions = append(o.Status.Conditions, struct{ Type, Status string }{"Ready", "True"})
				case slices.Contains(args, "borealisclusteroperations.engine.borealis.io"):
					o.APIVersion, o.Kind, o.Metadata.Name, o.Metadata.UID, o.Metadata.Namespace = "engine.borealis.io/v1alpha1", "BorealisClusterOperation", req.Operation, req.ResourceUID, "borealis"
					o.Spec.OperationID, o.Spec.Kind, o.Spec.Step, o.Spec.TargetNodeID = req.Operation, "node_maintenance", clusterbootstrap.OriginalEngineRepairStep, req.NodeID
					grant := challenge
					if mode == "replaced operation" {
						o.Metadata.UID = jobUID
					}
					if mode == "old grant" {
						grant = req.Challenge(jobUID, strings.Repeat("a", 64))
					}
					if mode == "lost grant" && challenge != "" {
						return "", errors.New("private native response")
					}
					o.Metadata.Annotations = map[string]string{clusterbootstrap.RepairGrantAnnotation: grant}
				default:
					t.Fatalf("unexpected command %v", args)
				}
				return marshal(o)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			result, err := runOriginalEngineRepair(ctx, req, command, local, fence, fence+".conf", config)
			actual, _ := os.ReadFile(config)
			if mode == "missing startup file" {
				if err != nil || result["startup"] != "startup_attempt_unconfirmed" || result["check"] != "startup_file_missing" || len(actual) != 0 {
					t.Fatal("failure lost actual host receipt", result, err)
				}
			} else if mode == "founding" {
				if err != nil || result["startup"] != "founding_native_drain" || len(actual) != 0 {
					t.Fatal("incorrect founding receipt", result, err)
				}
			} else if req.VerifyOnly {
				want := "joined_needs_drain"
				if mode == "read only drained" {
					want = "joined_drained"
				}
				if err != nil || result["startup"] != want || string(actual) != initial || challenge != "" {
					t.Fatal("read-only check changed configuration or issued challenge", result, err)
				}
			} else if mode == "repair" {
				if err != nil || result["job_uid"] != jobUID || !strings.Contains(string(actual), "application-state=drained") {
					t.Fatal("repair failed", err, result)
				}
			} else if err == nil || (mode != "missing startup file" && string(actual) != initial) {
				t.Fatal("unsafe repair", mode, err)
			}
		})
	}
}
