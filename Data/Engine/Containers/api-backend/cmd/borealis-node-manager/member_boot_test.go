package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

func TestAdmittedMemberBootRequiresCommittedJobAndPreservesRemovalFence(t *testing.T) {
	identity, _ := memberRemovalFixture()
	req := clusterbootstrap.AdmittedMemberBoot{OperationID: identity.OperationID, NodeID: identity.NodeID, NodeUID: identity.NodeUID, NodeName: identity.NodeName,
		MemberName: identity.NodeName + "-0123abcd", KubeSystemUID: "11111111-1111-4111-8111-111111111111", Namespace: "borealis", Job: "borealis-fixture-123"}
	foreign := req
	foreign.Namespace = "untrusted"
	if _, err := clusterbootstrap.ParseAdmittedMemberBoot(foreign.Args()[4]); err == nil {
		t.Fatal("granted activation through an untrusted Kubernetes namespace")
	}
	t.Run("client verifies the acknowledged request", func(t *testing.T) {
		ack := func(request clusterbootstrap.AdmittedMemberBoot, state, verb string) []byte {
			raw, err := json.Marshal(map[string]any{"ok": true, "verb": verb, "result": map[string]any{"request": request, "unit_file_state": state}})
			if err != nil {
				t.Fatal(err)
			}
			return raw
		}
		if err := validateMemberBootAcknowledgement(ack(req, "enabled", clusterbootstrap.AdmittedMemberBootVerb), req); err != nil {
			t.Fatal(err)
		}
		for _, invalid := range [][]byte{ack(foreign, "enabled", clusterbootstrap.AdmittedMemberBootVerb), ack(req, "disabled", clusterbootstrap.AdmittedMemberBootVerb), ack(req, "enabled", "Status"), []byte(`{"ok":true}`)} {
			if validateMemberBootAcknowledgement(invalid, req) == nil {
				t.Fatal("client accepted an acknowledgement for another action or state")
			}
		}
	})
	for _, mode := range []string{"disabled", "enabled", "lost acknowledgement", "pending", "wrong job", "failed job", "expired job", "deadline during check", "terminating job", "wrong namespace", "changed uid", "removed", "deleting", "removing", "nonvoter", "marker", "drop-in", "unit override", "inactive", "enable fails", "verification fails"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			fence, drop := filepath.Join(root, "fence"), filepath.Join(root, "drop")
			if mode == "marker" || mode == "drop-in" {
				p := fence
				if mode == "drop-in" {
					p = drop
				}
				if err := os.WriteFile(p, []byte("fence"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			enabled := mode == "enabled"
			writes, calls := 0, 0
			cmd := func(ctx context.Context, _, binary string, args ...string) (string, error) {
				calls++
				switch {
				case binary == "k3s" && args[4] == "job":
					if mode == "pending" {
						return "", errors.New("not found")
					}
					spec := map[string]any{"nodeName": req.NodeName, "serviceAccountName": "borealis-cluster-controller", "containers": []any{map[string]any{"name": "action", "command": []string{"/usr/local/bin/borealis-node-manager"}, "args": req.Args()}}}
					if mode == "wrong job" {
						spec["nodeName"] = "other"
					}
					job := map[string]any{"metadata": map[string]any{"name": req.Job, "namespace": req.Namespace, "labels": map[string]string{"app.kubernetes.io/name": "borealis-node-action", "borealis.io/operation-id": req.OperationID}, "annotations": map[string]string{"borealis.io/operation-step": "node:" + req.NodeID + ":activate_member_boot"}}, "spec": map[string]any{"template": map[string]any{"spec": spec}}}
					status := map[string]any{"active": 1, "startTime": time.Now().UTC().Format(time.RFC3339Nano)}
					job["status"] = status
					job["spec"].(map[string]any)["activeDeadlineSeconds"] = 120
					switch mode {
					case "failed job":
						status["failed"] = 1
					case "deadline during check":
						status["startTime"] = time.Now().Add(-120*time.Second + 35*time.Millisecond).UTC().Format(time.RFC3339Nano)
					case "expired job":
						status["startTime"] = time.Now().Add(-3 * time.Minute).UTC().Format(time.RFC3339Nano)
					case "terminating job":
						status["conditions"] = []any{map[string]any{"type": "FailureTarget", "status": "True"}}
					}
					raw, _ := json.Marshal(job)
					return string(raw), nil
				case binary == "k3s" && args[2] == "namespace":
					if mode == "wrong namespace" {
						return "foreign", nil
					}
					return req.KubeSystemUID, nil
				case binary == "k3s" && args[2] == "node":
					uid := req.NodeUID
					if mode == "changed uid" {
						uid = "foreign"
					}
					a := map[string]string{"etcd.k3s.cattle.io/node-name": req.MemberName}
					if mode == "removed" {
						a["etcd.k3s.cattle.io/removed-node-name"] = req.MemberName
					}
					meta := map[string]any{"name": req.NodeName, "uid": uid, "annotations": a, "labels": map[string]string{"node-role.kubernetes.io/etcd": "true"}}
					switch mode {
					case "deleting":
						meta["deletionTimestamp"] = "now"
					case "removing":
						a["etcd.k3s.cattle.io/remove"] = "true"
					case "nonvoter":
						delete(meta, "labels")
					}
					b, _ := json.Marshal(map[string]any{"metadata": meta})
					return string(b), nil
				case binary == "systemctl" && args[0] == "show":
					if mode == "deadline during check" {
						<-ctx.Done()
					}
					state, drop, active := "disabled", "", "active"
					if enabled {
						state = "enabled"
					}
					if mode == "unit override" {
						drop = "override.conf"
					}
					if mode == "inactive" {
						active = "inactive"
					}
					return "Id=k3s.service\nLoadState=loaded\nActiveState=" + active + "\nUnitFileState=" + state + "\nFragmentPath=/etc/systemd/system/k3s.service\nDropInPaths=" + drop + "\nNeedDaemonReload=no\nJob=\n", nil
				case binary == "systemctl" && strings.Join(args, " ") == "enable -- k3s.service":
					writes++
					if mode == "enable fails" {
						return "", errors.New("enable failed")
					}
					enabled = true
					if mode == "lost acknowledgement" {
						return "", context.Canceled
					}
					return "", nil
				case binary == "systemctl" && strings.Join(args, " ") == "is-enabled -- k3s.service":
					if !enabled || mode == "verification fails" {
						return "disabled", errors.New("not enabled")
					}
					return "enabled", nil
				default:
					t.Fatalf("unexpected host command %s %v", binary, args)
					return "", nil
				}
			}
			err := ensureMemberBootEnabled(context.Background(), req, cmd, fence, drop)
			if mode == "lost acknowledgement" {
				if err == nil || writes != 1 {
					t.Fatal("missing ambiguous enablement")
				}
				err = ensureMemberBootEnabled(context.Background(), req, cmd, fence, drop)
			}
			ok := mode == "disabled" || mode == "enabled" || mode == "lost acknowledgement"
			expectedWrites := 0
			if mode == "disabled" || mode == "lost acknowledgement" || mode == "enable fails" || mode == "verification fails" {
				expectedWrites = 1
			}
			if (err == nil) != ok || writes != expectedWrites {
				t.Fatalf("boot result err=%v writes=%d", err, writes)
			}
			if (mode == "marker" || mode == "drop-in") && calls != 0 {
				t.Fatal("fenced host contacted a service")
			}
		})
	}
}
