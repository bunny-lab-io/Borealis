package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

func (m *manager) activateMemberBoot(ctx context.Context, params map[string]any) (map[string]any, error) {
	payload, ok := params["payload"].(string)
	req, err := clusterbootstrap.ParseAdmittedMemberBoot(payload)
	if len(params) != 1 || !ok || err != nil || req.NodeName != m.nodeName {
		return nil, errors.New("admitted boot request does not match this host")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	// A pending removal serializes with activation and leaves a persistent veto
	// on both sides of a node-manager process restart.
	m.memberLifecycle.Lock()
	defer m.memberLifecycle.Unlock()
	if err := ensureMemberBootEnabled(ctx, req, run, memberFencePath, memberFenceDropIn); err != nil {
		return nil, err
	}
	return map[string]any{"request": req, "unit_file_state": "enabled"}, nil
}

func validateMemberBootAcknowledgement(raw []byte, req clusterbootstrap.AdmittedMemberBoot) error {
	var ack struct {
		OK     bool
		Verb   string
		Result struct {
			Request clusterbootstrap.AdmittedMemberBoot
			State   string `json:"unit_file_state"`
		}
	}
	if json.Unmarshal(raw, &ack) != nil || !ack.OK || ack.Verb != clusterbootstrap.AdmittedMemberBootVerb || ack.Result.Request != req || ack.Result.State != "enabled" {
		return errors.New("identity-bound K3s boot enablement acknowledgement required")
	}
	return nil
}

func ensureMemberBootEnabled(ctx context.Context, req clusterbootstrap.AdmittedMemberBoot, command memberRemovalRun, markerPath, dropInPath string) error {
	for _, path := range []string{markerPath, dropInPath} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return errors.New("member removal fence present or unreadable")
		}
	}
	_, deadline, err := inspectActiveNodeJob(ctx, command, req.Namespace, req.Job, req.NodeName, req.OperationID, "node:"+req.NodeID+":activate_member_boot", req.Args())
	if err != nil {
		return err
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	uid, err := command(ctx, "", "k3s", "kubectl", "get", "namespace", "kube-system", "-o", "jsonpath={.metadata.uid}")
	if err != nil || strings.TrimSpace(uid) != req.KubeSystemUID {
		return errors.New("boot activation cluster UID differs from admitted cohort")
	}
	node, err := command(ctx, "", "k3s", "kubectl", "get", "node", req.NodeName, "-o", "json")
	if err != nil || req.VerifyNode([]byte(node)) != nil {
		return errors.New("native voter UID, role or removal state differs from admitted cohort")
	}
	const props = "Id,LoadState,ActiveState,UnitFileState,FragmentPath,DropInPaths,NeedDaemonReload,Job"
	state, err := command(ctx, "", "systemctl", "show", "--all", "--property="+props, "--no-pager", "--", "k3s.service")
	values, parseErr := bootstrapUnitProperties([]byte(strings.TrimSuffix(state, "\n")+"\n"), props)
	if err != nil || parseErr != nil || values["Id"] != "k3s.service" || values["LoadState"] != "loaded" ||
		values["ActiveState"] != "active" || values["FragmentPath"] != "/etc/systemd/system/k3s.service" ||
		values["DropInPaths"] != "" || values["NeedDaemonReload"] != "no" || values["Job"] != "" ||
		(values["UnitFileState"] != "enabled" && values["UnitFileState"] != "disabled") {
		return errors.New("expected original loaded active k3s.service without overrides, reload or pending job")
	}
	if ctx.Err() != nil {
		return errors.New("boot activation Job deadline elapsed before enablement")
	}
	if values["UnitFileState"] == "disabled" {
		if _, err := command(ctx, "", "systemctl", "enable", "--", "k3s.service"); err != nil {
			return errors.New("enable admitted k3s.service failed; boot state requires verification")
		}
	}
	result, err := command(ctx, "", "systemctl", "is-enabled", "--", "k3s.service")
	if err != nil || strings.TrimSpace(result) != "enabled" || ctx.Err() != nil {
		return errors.New("admitted k3s.service boot activation remains unconfirmed")
	}
	return nil
}

func inspectActiveNodeJob(ctx context.Context, command memberRemovalRun, namespace, name, node, operation, step string, args []string) (string, time.Time, error) {
	var job struct {
		Metadata struct {
			Name, Namespace, UID string
			Labels, Annotations  map[string]string
			DeletionTimestamp    *string
		}
		Spec struct {
			ActiveDeadlineSeconds int64
			Template              struct {
				Spec struct {
					NodeName, ServiceAccountName string
					Containers                   []struct {
						Name          string
						Command, Args []string
					}
				}
			}
		}
		Status struct {
			Active, Failed, Succeeded int
			StartTime                 time.Time
			Conditions                []struct{ Type, Status string }
		}
	}
	raw, err := command(ctx, "", "k3s", "kubectl", "-n", namespace, "get", "job", name, "-o", "json")
	if err != nil || json.Unmarshal([]byte(raw), &job) != nil || job.Metadata.Name != name ||
		job.Metadata.Namespace != namespace || job.Metadata.DeletionTimestamp != nil || job.Metadata.Labels["app.kubernetes.io/name"] != "borealis-node-action" ||
		job.Metadata.Labels["borealis.io/operation-id"] != operation || job.Metadata.Annotations["borealis.io/operation-step"] != step ||
		job.Spec.Template.Spec.NodeName != node || job.Spec.Template.Spec.ServiceAccountName != "borealis-cluster-controller" ||
		len(job.Spec.Template.Spec.Containers) != 1 || job.Spec.Template.Spec.Containers[0].Name != "action" ||
		!slices.Equal(job.Spec.Template.Spec.Containers[0].Command, []string{"/usr/local/bin/borealis-node-manager"}) ||
		!slices.Equal(job.Spec.Template.Spec.Containers[0].Args, args) || job.Status.Succeeded != 0 || job.Status.Failed != 0 ||
		job.Status.Active != 1 || job.Spec.ActiveDeadlineSeconds != 120 || job.Status.StartTime.IsZero() ||
		!time.Now().Before(job.Status.StartTime.Add(120*time.Second)) {
		return "", time.Time{}, errors.New("action Job identity or state differs from admitted request")
	}
	for _, cond := range job.Status.Conditions {
		if cond.Status == "True" && (cond.Type == "FailureTarget" || cond.Type == "Failed" || cond.Type == "Complete" || cond.Type == "SuccessCriteriaMet") {
			return "", time.Time{}, errors.New("action Job is already terminating")
		}
	}
	return job.Metadata.UID, job.Status.StartTime.Add(120 * time.Second), nil
}
