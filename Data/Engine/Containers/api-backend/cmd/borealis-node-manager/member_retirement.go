package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Use the join-time VIP, never a server supplied by an action. Only the
// authenticated Kubernetes API on a surviving server can confirm deletion.
type removalWitness struct {
	Server  string `json:"server"`
	Boot    string `json:"boot"`
	Job     string `json:"job"`
	UID     string `json:"uid"`
	Started string `json:"started"`
}

func (w removalWitness) valid() bool {
	vip := strings.TrimSuffix(strings.TrimPrefix(w.Server, "https://"), ":6443")
	t, err := strconv.ParseUint(w.Started, 10, 64)
	return err == nil && t > 0 && clusterbootstrap.ValidVIPRequest(vip) && w.Server == "https://"+vip+":6443" &&
		clusterUUIDPattern.MatchString(w.Boot) && clusterUUIDPattern.MatchString(w.UID) && nodePattern.MatchString(w.Job)
}

func retirementServer() (string, error) {
	raw, err := os.ReadFile(k3sJoinConfigPath)
	line, _, ok := strings.Cut(string(raw), "\n")
	vip := strings.TrimSuffix(strings.TrimPrefix(line, "server: \"https://"), ":6443\"")
	if err != nil || !ok || !clusterbootstrap.ValidVIPRequest(vip) || line != "server: \"https://"+vip+":6443\"" {
		return "", errors.New("cannot verify original K3s join VIP")
	}
	return "https://" + vip + ":6443", nil
}

func (w removalWitness) query(ctx context.Context, out any, args ...string) error {
	server, err := retirementServer()
	if err != nil || server != w.Server {
		return errors.New("original K3s join endpoint changed")
	}
	cmd := append([]string{"kubectl", "--kubeconfig=/etc/rancher/k3s/k3s.yaml", "--server=" + w.Server, "--request-timeout=5s"}, args...)
	raw, err := exec.CommandContext(ctx, "k3s", append(cmd, "-o", "json")...).Output()
	if err != nil || json.Unmarshal(raw, out) != nil {
		return fmt.Errorf("survivor API unavailable or malformed during %s %s", args[0], args[1])
	}
	return nil
}

type removalJob struct {
	Metadata struct {
		Name, UID, ResourceVersion string
		DeletionTimestamp          *time.Time
		Labels, Annotations        map[string]string
	}
	Spec struct {
		Template struct {
			Spec struct {
				NodeName   string
				Containers []struct{ Args []string }
			}
		}
	}
	Status struct{ Succeeded, Failed int }
}

func (job removalJob) matches(id memberRemovalIdentity) bool {
	spec := job.Spec.Template.Spec
	if job.Metadata.DeletionTimestamp != nil || job.Status.Failed != 0 || job.Metadata.Labels["borealis.io/operation-id"] != id.OperationID || job.Metadata.Annotations["borealis.io/operation-step"] != "node:"+id.NodeID+":prepare_member_removal" || spec.NodeName != id.NodeName || len(spec.Containers) != 1 || !clusterUUIDPattern.MatchString(job.Metadata.UID) || !nodePattern.MatchString(job.Metadata.Name) {
		return false
	}
	args := spec.Containers[0].Args
	for key, value := range map[string]string{"--verb": "PrepareMemberRemoval", "--node-uid": id.NodeUID, "--etcd-member-name": id.EtcdMemberName, "--operation-id": id.OperationID, "--node-id": id.NodeID, "--node-name": id.NodeName} {
		found := false
		for i, v := range args {
			if v == key {
				if found || i+1 >= len(args) || args[i+1] != value {
					return false
				}
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func bindRemovalWitness(ctx context.Context, id memberRemovalIdentity) (removalWitness, error) {
	var w removalWitness
	server, err := retirementServer()
	if err != nil {
		return w, err
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return w, err
	}
	started, err := run(ctx, "", "systemctl", "show", "--property=ExecMainStartTimestampMonotonic", "--value", "k3s.service")
	if err != nil || strings.TrimSpace(started) == "" || strings.TrimSpace(started) == "0" {
		return w, errors.New("K3s invocation timestamp unavailable")
	}
	w = removalWitness{Server: server, Boot: strings.TrimSpace(string(boot)), Started: strings.TrimSpace(started)}
	var jobs struct{ Items []removalJob }
	if err = w.query(ctx, &jobs, "get", "jobs", "-n", "borealis", "-l", "borealis.io/operation-id="+id.OperationID); err != nil {
		return w, err
	}
	for _, job := range jobs.Items {
		if job.matches(id) && job.Status.Succeeded == 0 {
			if w.UID != "" {
				return w, errors.New("ambiguous removal fence Job")
			}
			w.Job, w.UID = job.Metadata.Name, job.Metadata.UID
		}
	}
	if !w.valid() {
		return w, errors.New("original removal fence Job unavailable")
	}
	return w, nil
}

func (w removalWitness) report(ctx context.Context, m removalMarker, result string) error {
	var job removalJob
	if err := w.query(ctx, &job, "get", "job", w.Job, "-n", "borealis"); err != nil {
		return err
	}
	if !job.matches(m.memberRemovalIdentity) || job.Metadata.UID != w.UID || job.Status.Succeeded != 1 {
		return errors.New("successful original removal Job not confirmed")
	}
	key := localExitReceipt
	if strings.HasPrefix(result, "shutdown-requested/") {
		key = shutdownReceipt
		if job.Metadata.Annotations[localExitReceipt] != m.NodeUID+"/"+w.UID+"/grace-expired" {
			return errors.New("verified workload grace expiry missing")
		}
	}
	if job.Metadata.ResourceVersion == "" || job.Metadata.Annotations[key] != "" {
		return errors.New("cannot overwrite existing retirement evidence")
	}
	value := m.NodeUID + "/" + w.UID + "/" + result
	patch, _ := json.Marshal(map[string]any{"metadata": map[string]any{"resourceVersion": job.Metadata.ResourceVersion, "uid": w.UID, "annotations": map[string]string{key: value}}})
	if err := w.query(ctx, &job, "patch", "job", w.Job, "-n", "borealis", "--type=merge", "-p", string(patch)); err != nil {
		return err
	}
	if job.Metadata.Annotations[key] != value {
		return errors.New("retirement receipt not persisted")
	}
	return nil
}

func localRetirementFence(ctx context.Context, m removalMarker) error {
	w := m.Witness
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	server, serverErr := retirementServer()
	current, markerErr := loadRemovalMarker(memberFencePath, m.NodeName)
	if err != nil || strings.TrimSpace(string(boot)) != w.Boot || serverErr != nil || server != w.Server || markerErr != nil || current != m {
		return errors.New("removal boot, identity or endpoint changed")
	}
	if err := verifyRestartFence(ctx, run, memberFenceDropIn); err != nil {
		return err
	}
	if err := verifyNativeRemoval(removalEtcdDir, m.EtcdMemberName, true); err != nil {
		return err
	}
	raw, err := run(ctx, "", "systemctl", "show", "k3s.service", "--property=MainPID,ActiveState,ExecMainPID,ExecMainStartTimestampMonotonic,InvocationID")
	props := map[string]string{}
	for _, line := range strings.Split(raw, "\n") {
		k, v, _ := strings.Cut(line, "=")
		props[k] = v
	}
	if err != nil || props["MainPID"] != "0" || (props["ActiveState"] != "inactive" && props["ActiveState"] != "failed") || props["ExecMainPID"] != fmt.Sprint(m.Service.PID) || props["ExecMainStartTimestampMonotonic"] != w.Started || (props["InvocationID"] != "" && props["InvocationID"] != m.Service.Invocation) {
		return errors.New("original K3s exit not established")
	}
	for _, file := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		raw, err := os.ReadFile(file)
		if err != nil || !strings.Contains(string(raw), "local_address") {
			return errors.New("cannot confirm K3s listener withdrawal")
		}
		for _, line := range strings.Split(string(raw), "\n") {
			f := strings.Fields(line)
			if len(f) > 3 && f[3] == "0A" {
				_, port, _ := strings.Cut(f[1], ":")
				switch port {
				case "192B", "094B", "094C":
					return errors.New("Kubernetes or etcd listener still present")
				}
			}
		}
	}
	return nil
}

func retireRemovedWorkloads(ctx context.Context, m removalMarker) {
	start := time.Now()
	w := m.Witness
	result := "unconfirmed"
	var err error
	defer func() {
		reportCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		reportErr := w.report(reportCtx, m, result)
		log.Printf("local retirement operation=%s node=%s result=%s elapsed=%s check=%v receipt=%v", m.OperationID, m.NodeName, result, time.Since(start), err, reportErr)
	}()
	wait, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	last := ""
	for {
		err = localRetirementFence(wait, m)
		if err == nil {
			err = w.survivorReady(wait, m)
		}
		if err == nil {
			break
		}
		if err.Error() != last {
			last = err.Error()
			log.Printf("local retirement operation=%s node=%s waiting: %s", m.OperationID, m.NodeName, last)
		}
		select {
		case <-wait.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
	result = "workloads-incomplete"
	if err = stopRemovedTasks(wait, m); err != nil {
		if errors.Is(err, errGraceExpired) {
			result = "grace-expired"
		}
		return
	}
	if err = localRetirementFence(wait, m); err != nil {
		return
	}
	if err = w.survivorReady(wait, m); err != nil {
		return
	}
	result = "complete"
}

// Native, current observations only. The sole permanent survivor already
// holds the VIP after transferRemovalRolesAway. A retained detached volume
// may have stopped replicas on this host; never remove its files.
type retirementState struct {
	Items []struct {
		Kind     string
		Metadata struct {
			Name, Namespace string
			Labels          map[string]string
		}
		Spec struct {
			NodeName, NodeID, VolumeName, HealthyAt, FailedAt string
			Source                                            struct{ PersistentVolumeName string }
		}
		Status struct {
			State, CurrentNodeID, CurrentState, Robustness string
			KubernetesStatus                               struct{ PVCName string }
			Conditions                                     []struct{ Type, Status string }
			Attached                                       bool
		}
		Endpoints []struct {
			NodeName   string
			Conditions struct{ Ready, Serving, Terminating *bool }
		}
	}
}

func (s retirementState) verify(target, owner string) error {
	if !nodePattern.MatchString(owner) || owner == target {
		return errors.New("surviving VIP owner unverified")
	}
	ready := map[string]bool{}
	replicas := map[string]bool{}
	needed := map[string]bool{"api-backend": true, "webui-frontend": true, "borealis-postgres-rw": true, "kube-dns": true}
	var pg, shared bool
	attachments := map[string]bool{}
	for _, item := range s.Items {
		switch item.Kind {
		case "Node":
			if item.Metadata.Name == target {
				return errors.New("removed Node still present")
			}
			var healthy, voter bool
			for _, c := range item.Status.Conditions {
				if c.Type == "Ready" {
					healthy = c.Status == "True"
				}
				if c.Type == "EtcdIsVoter" {
					voter = c.Status == "True"
				}
			}
			ready[item.Metadata.Name] = healthy && voter
		case "VolumeAttachment":
			if item.Spec.NodeName == target || item.Spec.NodeName == "" {
				return errors.New("target storage detachment incomplete")
			}
			if item.Spec.NodeName == owner && item.Status.Attached {
				attachments[item.Spec.Source.PersistentVolumeName] = true
			}
		case "Replica":
			if item.Metadata.Namespace == "longhorn-system" && item.Spec.NodeID == owner && item.Status.CurrentState == "running" && item.Spec.HealthyAt != "" && item.Spec.FailedAt == "" {
				replicas[item.Spec.VolumeName] = true
			}
		}
	}
	if !ready[owner] {
		return errors.New("survivor storage or voting health unavailable")
	}
	for _, item := range s.Items {
		switch item.Kind {
		case "Volume":
			if item.Metadata.Namespace != "longhorn-system" {
				continue
			}
			st := item.Status
			if item.Spec.NodeID == target || st.CurrentNodeID == target {
				return errors.New("Longhorn still targets removed Engine")
			}
			if st.State == "detached" && st.CurrentNodeID == "" && item.Spec.NodeID == "" {
				continue
			}
			if st.State != "attached" || item.Metadata.Name == "" || !attachments[item.Metadata.Name] || st.CurrentNodeID != owner || !replicas[item.Metadata.Name] || (st.Robustness != "healthy" && st.Robustness != "degraded") {
				return errors.New("surviving Longhorn replica not established")
			}
			pvc := st.KubernetesStatus.PVCName
			pg = pg || strings.HasPrefix(pvc, "borealis-postgres-")
			shared = shared || pvc == "borealis-agent-artifacts"
		case "EndpointSlice":
			name := item.Metadata.Labels["kubernetes.io/service-name"]
			if (name == "kube-dns" && item.Metadata.Namespace != "kube-system") || (name != "kube-dns" && item.Metadata.Namespace != "borealis") {
				continue
			}
			for _, ep := range item.Endpoints {
				c := ep.Conditions
				if ready[ep.NodeName] && (name == "kube-dns" || ep.NodeName == owner) && c.Ready != nil && *c.Ready && (c.Serving == nil || *c.Serving) && (c.Terminating == nil || !*c.Terminating) {
					delete(needed, name)
				}
			}
		}
	}
	if !pg || !shared {
		return errors.New("surviving PostgreSQL or shared artifact storage unavailable")
	}
	for _, name := range []string{"kube-dns", "api-backend", "webui-frontend", "borealis-postgres-rw"} {
		if needed[name] {
			return fmt.Errorf("no ready surviving %s endpoint", name)
		}
	}
	return nil
}

func (w removalWitness) survivorReady(ctx context.Context, m removalMarker) error {
	return w.checkSurvivor(ctx, m, "")
}
func (w removalWitness) checkSurvivor(ctx context.Context, m removalMarker, expected string) error {
	var job removalJob
	if err := w.query(ctx, &job, "get", "job", w.Job, "-n", "borealis"); err != nil {
		return err
	}
	if !job.matches(m.memberRemovalIdentity) || job.Metadata.UID != w.UID || job.Status.Succeeded != 1 {
		return errors.New("original fence Job not confirmed")
	}
	if expected != "" {
		expected = m.NodeUID + "/" + w.UID + "/" + expected
	}
	if job.Metadata.Annotations[localExitReceipt] != expected || job.Metadata.Annotations[shutdownReceipt] != "" {
		return errors.New("local retirement result already recorded")
	}
	var lease struct {
		Spec struct {
			HolderIdentity       string
			RenewTime            time.Time
			LeaseDurationSeconds int
		}
	}
	if err := w.query(ctx, &lease, "get", "lease", "borealis-cluster-vip", "-n", "kube-system"); err != nil {
		return err
	}
	if age := time.Since(lease.Spec.RenewTime); age < 0 || age >= time.Duration(lease.Spec.LeaseDurationSeconds)*time.Second {
		return errors.New("survivor VIP lease not current")
	}
	var observations retirementState
	if err := w.query(ctx, &observations, "get", "nodes,volumeattachments.storage.k8s.io,volumes.longhorn.io,replicas.longhorn.io,endpointslices.discovery.k8s.io", "-A"); err != nil {
		return err
	}
	return observations.verify(m.NodeName, lease.Spec.HolderIdentity)
}
