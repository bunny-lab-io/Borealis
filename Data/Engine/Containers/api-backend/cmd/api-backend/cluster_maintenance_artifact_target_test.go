package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

type maintenanceArtifactNativeFixture struct {
	authority                 clusterRecoveryArtifactAuthority
	objects                   map[string]map[string]any
	pod, list, rs, deployment map[string]any
	claim, pv, volume         map[string]any
}

func newMaintenanceArtifactNativeFixture() maintenanceArtifactNativeFixture {
	node, _, _ := automaticRecoveryNativeFixture()
	a := clusterRecoveryArtifactAuthority{Node: node, AdmissionID: newClusterUUID()}
	a.NamespaceUID, a.PVCUID, a.PVUID, a.LonghornUID = newClusterUUID(), newClusterUUID(), newClusterUUID(), newClusterUUID()
	a.PVName = "pvc-" + a.PVCUID
	a.LonghornName, a.ArtifactID, a.ManifestSHA256, a.ManifestSize = a.PVName, "engine-0123456789abcdef0123", strings.Repeat("c", 64), 123
	return newMaintenanceArtifactNativeFixtureFor(a)
}

func newMaintenanceArtifactNativeFixtureFor(a clusterRecoveryArtifactAuthority) maintenanceArtifactNativeFixture {
	app, objects := automaticRecoveryApplicationFixture()
	f := maintenanceArtifactNativeFixture{authority: a, objects: objects,
		pod:        objects["/api/v1/namespaces/borealis/pods/"+app.API.Pod],
		rs:         objects[maintenanceAPIOwnerPrefix+"replicasets/"+app.API.ReplicaSet],
		deployment: objects[maintenanceAPIOwnerPrefix+"deployments/"+app.API.Deployment]}
	node := objects["/api/v1/nodes/"+app.Node.NodeName]
	clusterSSHStorageMap(node, "metadata")["name"], clusterSSHStorageMap(node, "metadata")["uid"] = a.Node.NodeName, a.Node.NodeUID
	node["spec"] = map[string]any{"podCIDR": "10.42.0.0/24"}
	objects["/api/v1/nodes/"+a.Node.NodeName] = node
	clusterSSHStorageMap(objects["/api/v1/namespaces/kube-system"], "metadata")["uid"] = a.Node.KubeSystemUID
	clusterSSHStorageMap(objects["/api/v1/namespaces/borealis"], "metadata")["uid"] = a.NamespaceUID
	depName := maintenanceAPIDeploymentName(a.Node.NodeName)
	rsName := depName + "-7846db5576"
	objects[maintenanceAPIOwnerPrefix+"replicasets/"+rsName] = f.rs
	clusterSSHStorageMap(f.rs, "metadata")["name"] = rsName
	clusterSSHStorageMap(f.pod, "metadata")["ownerReferences"].([]any)[0].(map[string]any)["name"] = rsName
	objects[maintenanceAPIOwnerPrefix+"deployments/"+depName] = f.deployment
	clusterSSHStorageMap(f.deployment, "metadata")["name"] = depName
	clusterSSHStorageMap(f.rs, "metadata")["ownerReferences"].([]any)[0].(map[string]any)["name"] = depName
	for _, workload := range []map[string]any{f.deployment, f.rs} {
		spec := clusterSSHStorageMap(workload, "spec")
		meta := clusterSSHStorageMap(clusterSSHStorageMap(spec, "template"), "metadata")
		clusterSSHStorageMap(meta, "labels")["borealis.io/engine-node"] = a.Node.NodeName
		clusterSSHStorageMap(clusterSSHStorageMap(spec, "selector"), "matchLabels")["borealis.io/engine-node"] = a.Node.NodeName
		clusterSSHStorageMap(clusterSSHStorageMap(workload, "metadata"), "labels")["borealis.io/engine-node"] = a.Node.NodeName
	}
	clusterSSHStorageMap(clusterSSHStorageMap(f.pod, "metadata"), "labels")["borealis.io/engine-node"] = a.Node.NodeName
	clusterSSHStorageMap(f.pod, "spec")["nodeName"] = a.Node.NodeName
	objects[maintenanceArtifactPodsPath(a.Node.NodeName)] = map[string]any{"apiVersion": "v1", "kind": "PodList", "metadata": map[string]any{}, "items": []any{f.pod}}
	f.list = objects[maintenanceArtifactPodsPath(a.Node.NodeName)]
	const image = "borealis-engine/api-backend:sha-0123456789ab"
	for _, spec := range []map[string]any{clusterSSHStorageMap(f.pod, "spec"), clusterSSHStorageMap(clusterSSHStorageMap(clusterSSHStorageMap(f.rs, "spec"), "template"), "spec"),
		clusterSSHStorageMap(clusterSSHStorageMap(clusterSSHStorageMap(f.deployment, "spec"), "template"), "spec")} {
		spec["volumes"] = []any{map[string]any{"name": "agent-artifacts", "persistentVolumeClaim": map[string]any{"claimName": clusterSharedArtifactPVCName}}}
		c := spec["containers"].([]any)[0].(map[string]any)
		c["image"] = image
		c["volumeMounts"] = []any{map[string]any{"name": "agent-artifacts", "mountPath": recoveryArtifactMount}}
	}
	st := clusterSSHStorageMap(f.pod, "status")["containerStatuses"].([]any)[0].(map[string]any)
	st["image"], st["imageID"] = "docker.io/"+image, "sha256:"+strings.Repeat("a", 64)
	f.claim = sshStorageObject("v1", "PersistentVolumeClaim", "borealis", clusterSharedArtifactPVCName)
	f.pv = sshStorageObject("v1", "PersistentVolume", "", a.PVName)
	f.volume = sshStorageObject("longhorn.io/v1beta2", "Volume", "longhorn-system", a.LonghornName)
	clusterSSHStorageMap(f.claim, "metadata")["uid"], clusterSSHStorageMap(f.pv, "metadata")["uid"], clusterSSHStorageMap(f.volume, "metadata")["uid"] = a.PVCUID, a.PVUID, a.LonghornUID
	f.claim["spec"] = map[string]any{"volumeName": a.PVName, "volumeMode": "Filesystem", "accessModes": []any{"ReadWriteMany"}}
	f.pv["spec"] = map[string]any{"volumeMode": "Filesystem", "accessModes": []any{"ReadWriteMany"},
		"claimRef": map[string]any{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "namespace": "borealis", "name": clusterSharedArtifactPVCName, "uid": a.PVCUID},
		"csi":      map[string]any{"driver": clusterLonghornCSIDriver, "volumeHandle": a.LonghornName}}
	f.claim["status"], f.pv["status"] = map[string]any{"phase": "Bound"}, map[string]any{"phase": "Bound"}
	f.volume["spec"] = map[string]any{"accessMode": "rwx"}
	f.volume["status"] = map[string]any{"state": "attached", "robustness": "healthy", "kubernetesStatus": map[string]any{"namespace": "borealis", "pvcName": clusterSharedArtifactPVCName, "pvName": a.PVName, "pvStatus": "Bound"}}
	objects[clusterSSHStorageClaimsPath+"/"+clusterSharedArtifactPVCName], objects[clusterSSHStoragePVPrefix+a.PVName], objects[clusterSSHStorageVolumePrefix+a.LonghornName] = f.claim, f.pv, f.volume
	return f
}

func (f maintenanceArtifactNativeFixture) get(ctx context.Context, path string, out any) error {
	obj, exists := f.objects[path]
	if !exists || ctx.Err() != nil {
		return errClusterUnavailable
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func TestMaintenanceArtifactTarget(t *testing.T) {
	for _, mode := range []string{"ready", "readable degraded volume", "replacement node", "replacement kube-system", "replacement borealis", "replacement claim", "replacement PV", "replacement Longhorn",
		"claimRef", "wrong CSI volume", "detached", "faulted", "returned peer pod", "candidate", "public IP", "other node CIDR", "host IP", "unready pod", "second pod", "continued pod list", "foreign deployment", "replaced ReplicaSet",
		"wrong claim mount", "shadowed mount", "subpath", "aliased subpath", "changed template port", "wrong runtime image", "unversioned image ID", "stopped container", "expired context"} {
		t.Run(mode, func(t *testing.T) {
			f := newMaintenanceArtifactNativeFixture()
			a := f.authority
			spec, status := clusterSSHStorageMap(f.pod, "spec"), clusterSSHStorageMap(f.pod, "status")
			container := spec["containers"].([]any)[0].(map[string]any)
			runtime := status["containerStatuses"].([]any)[0].(map[string]any)
			mount := container["volumeMounts"].([]any)[0].(map[string]any)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch mode {
			case "ready":
				// Core Kubernetes lists can omit item TypeMeta.
				delete(f.pod, "apiVersion")
				delete(f.pod, "kind")
			case "readable degraded volume":
				clusterSSHStorageMap(f.volume, "status")["robustness"] = "degraded"
			case "faulted":
				clusterSSHStorageMap(f.volume, "status")["robustness"] = "faulted"
			case "replacement node":
				a.Node.NodeUID = newClusterUUID()
			case "replacement kube-system":
				a.Node.KubeSystemUID = newClusterUUID()
			case "replacement borealis":
				a.NamespaceUID = newClusterUUID()
			case "replacement claim":
				a.PVCUID = newClusterUUID()
			case "replacement PV":
				a.PVUID = newClusterUUID()
			case "replacement Longhorn":
				a.LonghornUID = newClusterUUID()
			case "claimRef":
				clusterSSHStorageMap(clusterSSHStorageMap(f.pv, "spec"), "claimRef")["uid"] = newClusterUUID()
			case "wrong CSI volume":
				clusterSSHStorageMap(clusterSSHStorageMap(f.pv, "spec"), "csi")["volumeHandle"] = "another"
			case "detached":
				clusterSSHStorageMap(f.volume, "status")["state"] = "detached"
			case "returned peer pod":
				spec["nodeName"] = "elsewhere"
			case "candidate":
				clusterSSHStorageMap(clusterSSHStorageMap(f.pod, "metadata"), "labels")["borealis.io/update-candidate"] = "true"
			case "public IP":
				status["podIP"] = "203.0.113.8"
			case "other node CIDR":
				status["podIP"] = "10.42.9.8"
			case "host IP":
				status["hostIP"] = status["podIP"]
			case "unready pod":
				status["conditions"].([]any)[0].(map[string]any)["status"] = "False"
			case "second pod":
				f.list["items"] = []any{f.pod, f.pod}
			case "continued pod list":
				clusterSSHStorageMap(f.list, "metadata")["continue"] = "another"
			case "foreign deployment":
				clusterSSHStorageMap(f.rs, "metadata")["ownerReferences"].([]any)[0].(map[string]any)["name"] = "api-backend-other"
			case "replaced ReplicaSet":
				clusterSSHStorageMap(f.rs, "metadata")["uid"] = newClusterUUID()
			case "wrong claim mount":
				clusterSSHStorageMap(spec["volumes"].([]any)[0].(map[string]any), "persistentVolumeClaim")["claimName"] = "another-claim"
			case "shadowed mount":
				container["volumeMounts"] = append(container["volumeMounts"].([]any), map[string]any{"name": "extra", "mountPath": recoveryArtifactMount + "/" + recoveryManifestName})
			case "subpath":
				mount["subPath"] = "different"
			case "aliased subpath":
				mount["SubPath"] = "different"
			case "changed template port":
				template := clusterSSHStorageMap(clusterSSHStorageMap(f.rs, "spec"), "template")
				c := clusterSSHStorageMap(template, "spec")["containers"].([]any)[0].(map[string]any)
				c["ports"].([]any)[0].(map[string]any)["containerPort"] = 8088
			case "wrong runtime image":
				runtime["image"] = "other.example/api:sha-0123456789ab"
			case "unversioned image ID":
				runtime["imageID"] = "api:latest"
			case "stopped container":
				runtime["state"] = map[string]any{"terminated": map[string]any{}}
			case "expired context":
				cancel()
			}
			got, err := readMaintenanceArtifactTarget(ctx, f.get, a)
			if mode == "ready" || mode == "readable degraded volume" {
				pod := clusterSSHStorageMap(f.pod, "metadata")
				if err != nil || got.Pod != pod["name"] || got.PodUID != pod["uid"] || got.Port != 5000 || got.PodIP != status["podIP"] ||
					got.ContainerID != runtime["containerID"] || got.ImageID != runtime["imageID"] || got.ReplicaSetUID != clusterSSHStorageMap(f.rs, "metadata")["uid"] ||
					got.DeploymentUID != clusterSSHStorageMap(f.deployment, "metadata")["uid"] {
					t.Fatalf("unexpected ready target %+v, %v", got, err)
				}
			} else if err == nil || got != (clusterRecoveryArtifactTarget{}) {
				t.Fatalf("unsafe target accepted %+v, %v", got, err)
			}
		})
	}
}

func TestMaintenanceArtifactTargetBindsNewRuntimeInstance(t *testing.T) {
	f := newMaintenanceArtifactNativeFixture()
	first, err := readMaintenanceArtifactTarget(context.Background(), f.get, f.authority)
	if err != nil {
		t.Fatal(err)
	}
	st := clusterSSHStorageMap(f.pod, "status")["containerStatuses"].([]any)[0].(map[string]any)
	st["containerID"] = "containerd://" + strings.Repeat("d", 64)
	second, err := readMaintenanceArtifactTarget(context.Background(), f.get, f.authority)
	if err != nil || first == second {
		t.Fatalf("container replacement not detected: %v", err)
	}
	f.authority.PVName = "../unapproved"
	_, err = readMaintenanceArtifactTarget(context.Background(), func(context.Context, string, any) error {
		t.Fatal("invalid reference reached Kubernetes")
		return nil
	}, f.authority)
	if !errors.Is(err, errClusterConflict) {
		t.Fatalf("unexpected invalid reference error: %v", err)
	}
}

func TestMaintenanceArtifactTargetLongNodeName(t *testing.T) {
	a := newMaintenanceArtifactNativeFixture().authority
	a.Node.NodeName = strings.Repeat("a", 63)
	if got := maintenanceAPIDeploymentName(a.Node.NodeName); got != "api-backend-"+strings.Repeat("a", 42)+"-7d3e74a0" {
		t.Fatalf("deployment differs from node-workload reconciler: %s", got)
	}
	f := newMaintenanceArtifactNativeFixtureFor(a)
	if len(clusterSSHStorageText(clusterSSHStorageMap(f.rs, "metadata"), "name")) <= 63 {
		t.Fatal("fixture must exercise a Kubernetes-generated long ReplicaSet name")
	}
	if _, err := readMaintenanceArtifactTarget(context.Background(), f.get, a); err != nil {
		t.Fatal(err)
	}
}

func TestMaintenanceArtifactTargetReadErrors(t *testing.T) {
	f := newMaintenanceArtifactNativeFixture()
	const privateBody = "private response contents"
	for _, mode := range []string{"failing GET", "cancelled GET"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			get := func(context.Context, string, any) error {
				if mode == "cancelled GET" {
					cancel()
				}
				return errors.New(privateBody)
			}
			want := errClusterUnavailable
			if mode == "cancelled GET" {
				want = context.Canceled
			}
			target, err := readMaintenanceArtifactTarget(ctx, get, f.authority)
			if target != (clusterRecoveryArtifactTarget{}) || !errors.Is(err, want) || strings.Contains(err.Error(), privateBody) {
				t.Fatalf("unexpected target/error class: %+v %v", target, err)
			}
		})
	}
}

func TestMaintenanceArtifactDigestPinnedRelease(t *testing.T) {
	const repo = "docker.io/borealis-engine/api-backend"
	pinned := repo + "@sha256:" + strings.Repeat("a", 64)
	alias := repo + ":release-" + strings.Repeat("b", 40)
	for _, tc := range []struct {
		name, reported, id string
		valid              bool
	}{
		{"containerd release tag", alias, pinned, true},
		{"different digest", alias, repo + "@sha256:" + strings.Repeat("c", 64), false},
		{"conflicting pinned identity", pinned, repo + "@sha256:" + strings.Repeat("c", 64), false},
		{"different repository", "other.example/api-backend:release-" + strings.Repeat("b", 40), pinned, false},
		{"mutable alias", repo + ":latest", pinned, false},
		{"invalid release", alias + "0", pinned, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMaintenanceArtifactNativeFixture()
			for _, obj := range []map[string]any{f.pod, f.rs, f.deployment} {
				spec := clusterSSHStorageMap(obj, "spec")
				if spec["template"] != nil {
					spec = clusterSSHStorageMap(clusterSSHStorageMap(spec, "template"), "spec")
				}
				spec["containers"].([]any)[0].(map[string]any)["image"] = pinned
			}
			st := clusterSSHStorageMap(f.pod, "status")["containerStatuses"].([]any)[0].(map[string]any)
			st["image"], st["imageID"] = tc.reported, tc.id
			got, err := readMaintenanceArtifactTarget(context.Background(), f.get, f.authority)
			if (err == nil) != tc.valid || tc.valid && got.ImageID != pinned {
				t.Fatalf("unexpected image decision: %v", err)
			}
		})
	}
}
