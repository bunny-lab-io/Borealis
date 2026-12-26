package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestMemberRemovalRequiresPositiveK3sTaskOwnership(t *testing.T) {
	id, sandbox := strings.Repeat("a", 64), strings.Repeat("b", 64)
	shim := "/var/lib/rancher/k3s/data/" + strings.Repeat("c", 64) + "/bin/containerd-shim-runc-v2"
	uid := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	for _, mode := range []string{"container", "sandbox", "other-shim", "other-socket", "other-pod", "other-sandbox", "host", "unknown-kind", "pid-one"} {
		t.Run(mode, func(t *testing.T) {
			container, kind := id, "container"
			if mode == "sandbox" {
				container, kind = sandbox, "sandbox"
			}
			argv := strings.Join([]string{shim, "-namespace", "k8s.io", "-id", sandbox, "-address", "/run/k3s/containerd/containerd.sock", ""}, "\x00")
			group := "0::/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod" + strings.ReplaceAll(uid, "-", "_") + ".slice/cri-containerd-" + container + ".scope\n"
			exe, pid, sid, pod := shim, 772, sandbox, uid
			switch mode {
			case "other-shim":
				exe = "/usr/bin/containerd-shim-runc-v2"
			case "other-socket":
				argv = strings.ReplaceAll(argv, "/run/k3s/", "/run/")
			case "other-pod":
				pod = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
			case "other-sandbox":
				sid = strings.Repeat("d", 64)
			case "host":
				group = "0::/system.slice/k3s.service\n"
			case "unknown-kind":
				kind = "host"
			case "pid-one":
				pid = 1
			}
			task, err := identifyRemovalTask(container, pid, map[string]string{"io.kubernetes.cri.container-type": kind, "io.kubernetes.cri.sandbox-id": sid, "io.kubernetes.cri.sandbox-uid": pod}, group, exe, []byte(argv))
			if (err == nil) != (mode == "container" || mode == "sandbox") || err == nil && task.Sandbox != (mode == "sandbox") {
				t.Fatalf("task match err=%v", err)
			}
		})
	}
}

func TestMemberRemovalRequiresSurvivorAndDetachedStorage(t *testing.T) {
	raw := `{"items":[
 {"kind":"Node","metadata":{"name":"original"},"status":{"conditions":[{"type":"Ready","status":"True"},{"type":"EtcdIsVoter","status":"True"}]}},
 {"kind":"VolumeAttachment","spec":{"nodeName":"original","source":{"persistentVolumeName":"pg"}},"status":{"attached":true}},
 {"kind":"VolumeAttachment","spec":{"nodeName":"original","source":{"persistentVolumeName":"artifacts"}},"status":{"attached":true}},
 {"kind":"Volume","metadata":{"name":"pg","namespace":"longhorn-system"},"status":{"currentNodeID":"original","state":"attached","robustness":"healthy","kubernetesStatus":{"pvcName":"borealis-postgres-1"}}},
 {"kind":"Volume","metadata":{"name":"artifacts","namespace":"longhorn-system"},"status":{"currentNodeID":"original","state":"attached","robustness":"degraded","kubernetesStatus":{"pvcName":"borealis-agent-artifacts"}}},
 {"kind":"Volume","metadata":{"name":"old","namespace":"longhorn-system"},"status":{"state":"detached"}},
 {"kind":"Replica","metadata":{"namespace":"longhorn-system"},"spec":{"volumeName":"pg","nodeID":"original","healthyAt":"time"},"status":{"currentState":"running"}},
 {"kind":"Replica","metadata":{"namespace":"longhorn-system"},"spec":{"volumeName":"artifacts","nodeID":"original","healthyAt":"time"},"status":{"currentState":"running"}}`
	for _, svc := range []string{"kube-dns", "api-backend", "webui-frontend", "borealis-postgres-rw"} {
		ns := "borealis"
		if svc == "kube-dns" {
			ns = "kube-system"
		}
		raw += `,{"kind":"EndpointSlice","metadata":{"namespace":"` + ns + `","labels":{"kubernetes.io/service-name":"` + svc + `"}},"endpoints":[{"nodeName":"original","conditions":{"ready":true}}]}`
	}
	raw += "]}"
	for _, bad := range []string{"", "kube-dns", "api-backend", "webui-frontend", "borealis-postgres-rw", "EtcdIsVoter", "Ready", "healthyAt", "detached", "running", "borealis-agent-artifacts", "VolumeAttachment", "target-mounted", "still-member"} {
		t.Run("reject-"+bad, func(t *testing.T) {
			fixture := raw
			switch bad {
			case "":
			case "target-mounted":
				fixture = strings.Replace(raw, `"nodeName":"original"`, `"nodeName":"removed"`, 1)
			case "still-member":
				fixture = strings.Replace(raw, `"items":[`, `"items":[{"kind":"Node","metadata":{"name":"removed"}},`, 1)
			default:
				fixture = strings.Replace(raw, bad, "missing", 1)
			}
			var s retirementState
			if err := json.Unmarshal([]byte(fixture), &s); err != nil {
				t.Fatal(err)
			}
			if err := s.verify("removed", "original"); (err == nil) != (bad == "") {
				t.Fatalf("unexpected verdict %v", err)
			}
		})
	}
}

func TestMemberRemovalWitnessRequiresOriginalPlannedJob(t *testing.T) {
	id, _ := memberRemovalFixture()
	var job removalJob
	job.Metadata.UID = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	job.Metadata.Name = "cluster-111111111111-01234567"
	job.Metadata.Labels = map[string]string{"borealis.io/operation-id": id.OperationID}
	job.Metadata.Annotations = map[string]string{"borealis.io/operation-step": "node:" + id.NodeID + ":prepare_member_removal"}
	spec := &job.Spec.Template.Spec
	spec.NodeName = id.NodeName
	spec.Containers = []struct{ Args []string }{{[]string{"client", "--verb", "PrepareMemberRemoval", "--reason", "planned", "--operation-id", id.OperationID, "--node-id", id.NodeID, "--node-name", id.NodeName, "--node-uid", id.NodeUID, "--etcd-member-name", id.EtcdMemberName}}}
	if !job.matches(id) {
		t.Fatal("original Job rejected")
	}
	for i := range spec.Containers[0].Args {
		if i == 0 || i == 3 || i == 4 {
			continue
		}
		saved := spec.Containers[0].Args[i]
		spec.Containers[0].Args[i] = "changed"
		if job.matches(id) {
			t.Fatalf("substitution at %d accepted", i)
		}
		spec.Containers[0].Args[i] = saved
	}
	job.Metadata.Annotations["borealis.io/operation-step"] = "node:" + id.NodeID + ":enter_drain"
	if job.matches(id) {
		t.Fatal("ordinary drain authorized retirement")
	}
}

func TestMemberRemovalShutdownIsExplicitAndLocal(t *testing.T) {
	id, _ := memberRemovalFixture()
	for _, tc := range []struct {
		input  string
		reject bool
		called bool
	}{
		{"", false, false}, {"SHUT DOWN engine-2", false, false}, {"SHUT DOWN engine-1\n", false, false}, {"SHUT DOWN engine-2\n", true, false}, {"SHUT DOWN engine-2\n", false, true},
	} {
		var output strings.Builder
		count := 0
		err := authorizeRemovedShutdown(strings.NewReader(tc.input), &output, removalMarker{memberRemovalIdentity: id}, func() error {
			if tc.reject {
				return errors.New("fence or survivor invalid")
			}
			return nil
		}, func() error { count++; return nil })
		if (err == nil) != tc.called || (count == 1) != tc.called || !strings.Contains(output.String(), "entire Engine engine-2 will shut down") {
			t.Errorf("unexpected authority for %q", tc.input)
		}
	}
}

func TestMemberRemovalShutdownHostMounts(t *testing.T) {
	root := "23 19 8:1 / / rw - ext4 /dev/sda1 rw"
	if !removedStorageDetached(root + "\n24 23 0:1 / /var/lib/kubelet/pods/x/volumes/kubernetes.io~projected/y rw - tmpfs tmpfs rw\n") {
		t.Fatal("projected mount blocked")
	}
	for _, line := range []string{"", "broken", root + "\n25 23 8:2 / /mnt rw - ext4 /dev/longhorn/pvc-x rw", root + "\n26 23 8:3 / /var/lib/kubelet/pods/x/volumes/kubernetes.io~csi/pvc-x/mount rw - ext4 /dev/sdb rw"} {
		if removedStorageDetached(line) {
			t.Fatal("unverified storage accepted")
		}
	}
}
