package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Exercise the in-cluster HTTPS reader and the real placement and action
// predicates, including before /ready is allowed. The fixture's host receipts
// are separate from the objects returned by Kubernetes.
func TestInitialControllerPlacement(t *testing.T) {
	exercisePlacementObjects(t, []string{"starting", "scaled down", "old generation", "surge", "terminating replicas", "before claim", "all", "normalized", "wrong registry", "candidate controller", "wrong account", "controller restarting", "controller predecessor", "missing api-backend", "missing webui-frontend", "missing traefik-edge", "service loss", "stale endpoint", "candidate", "wrong instance", "unowned", "missing deployment", "wrong image", "previous revision", "metadata churn", "history", "pending predecessor", "partial history", "deleted predecessor", "wrong node", "cordoned", "scheduler ineligible", "extra page", "wrong parent", "denied", "cancelled", "old controller", "controller missing"}, func(t *testing.T, mode string, p initialControllerPlan, r initialRead, objects map[string]map[string]any, launch map[string]protectedLaunchTarget) {
		const pods = "/api/v1/namespaces/borealis/pods"
		seed := testSeed()
		var calls atomic.Int32
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			calls.Add(1)
			if req.Method != "GET" || objects[req.URL.Path] == nil {
				t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
				http.NotFound(w, req)
				return
			}
			if mode == "denied" && req.URL.Path == pods {
				w.WriteHeader(403)
				return
			}
			if strings.HasSuffix(req.URL.Path, "s") && !strings.Contains(req.URL.Path, "replicasets/") && req.URL.Query().Get("labelSelector") == "" {
				t.Error("unscoped list")
			}
			if err := json.NewEncoder(w).Encode(objects[req.URL.Path]); err != nil {
				t.Error(err)
			}
		}))
		defer server.Close()
		k := &kubernetesAPIClient{baseURL: server.URL, httpClient: server.Client()}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
		defer cancel()
		if mode == "cancelled" {
			cancel()
		}
		err := p.placement(ctx, k, &r, seed.SourceSHA, mode != "before claim")
		switch mode {
		case "starting", "scaled down", "old generation", "surge", "terminating replicas":
			if err != nil || r.Setup || r.Roles["api-backend"].Ready {
				t.Fatal("premature readiness", err)
			}
			_, err := p.launchPlacement(initialKubeReader(ctx, k), "api-backend", seed.SourceSHA, launch["api-backend"])
			if (err == nil) != (mode == "starting") {
				t.Fatal("launch with disputed rollout", err)
			}
		case "before claim":
			if err != nil || r.ControllerReady || calls.Load() != 4 {
				t.Fatal("unexpected preclaim", err, calls.Load())
			}
		case "all", "history", "metadata churn", "normalized":
			if err != nil || !r.ControllerReady || !r.Setup || calls.Load() != 12 {
				t.Fatal("initial placement", err, calls.Load())
			}
			if len(launch) != 3 {
				t.Fatal("incomplete private process set")
			}
			for role, target := range launch {
				get := initialKubeReader(ctx, k)
				if uid, err := p.launchPlacement(get, role, seed.SourceSHA, target); err != nil || uid != r.Roles[role].UID {
					t.Fatal("missing deployment or wrong pod", role, err)
				}
				target.PodUID = newClusterUUID()
				if _, err := p.launchPlacement(get, role, seed.SourceSHA, target); err == nil {
					t.Fatal("foreign UID accepted")
				}
			}
			for n, v := range r.Roles {
				if !v.Ready {
					t.Fatal(n, "inactive")
				}
			}
		case "missing api-backend", "missing webui-frontend", "missing traefik-edge":
			if err != nil || r.Setup || nextInitialRole(r, initialSetup) != strings.TrimPrefix(mode, "missing ") {
				t.Fatal("no repair", err)
			}
		case "service loss", "stale endpoint":
			if err != nil || r.Setup {
				t.Fatal("setup still serving", err)
			}
		case "scheduler ineligible":
			r.Keys, r.Unlocked = true, true
			if err != nil || !r.Setup || nextInitialRole(r, initialRoles) != "" {
				t.Fatal("scheduler despite absent eligibility", err)
			}
		default:
			if err == nil {
				t.Fatal("accepted disputed evidence")
			}
		}
	})
}

func exercisePlacementObjects(t *testing.T, modes []string, run func(*testing.T, string, initialControllerPlan, initialRead, map[string]map[string]any, map[string]protectedLaunchTarget)) {
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			type obj = map[string]any
			seed := testSeed()
			p := initialControllerPlan{
				member:        topologyMember{NodeID: seed.OriginalNodeID, MachineID: seed.MachineID, UID: newClusterUUID(), Name: "first", Address: "10.10.0.1", VoterID: 1<<63 + 1},
				apiServiceUID: newClusterUUID(), webServiceUID: newClusterUUID(), images: map[string]string{}, workerWindow: 60,
			}
			r := initialRead{NodeName: p.member.Name, SetupInputs: setupInputs(p.member.Name), Setup: true, Roles: map[string]initialRole{}}
			labels := r.SetupInputs.Labels
			if mode == "scheduler ineligible" {
				delete(labels, "borealis.io/scheduler-eligible")
			}
			node := obj{"kind": "Node", "apiVersion": "v1", "metadata": obj{"name": p.member.Name, "uid": p.member.UID, "resourceVersion": "20", "labels": labels}, "spec": obj{"unschedulable": mode == "cordoned"}, "status": obj{"daemonEndpoints": obj{"kubeletEndpoint": obj{"Port": 10250}}, "nodeInfo": obj{"machineID": seed.MachineID}, "conditions": []any{obj{"type": "Ready", "status": "True"}}}}
			objects := map[string]obj{"/api/v1/nodes/first": node}
			list := func(path, version, kind string) func(obj) {
				l := obj{"apiVersion": version, "kind": kind + "List", "metadata": obj{}, "items": []any{}}
				objects[path] = l
				return func(m obj) { l["items"] = append(l["items"].([]any), m) }
			}
			const pods = "/api/v1/namespaces/borealis/pods"
			launch := map[string]protectedLaunchTarget{}
			dep := list(maintenanceAPIOwnerPrefix+"deployments", "apps/v1", "Deployment")
			addPod := list(pods, "v1", "Pod")
			endpoint := list("/apis/discovery.k8s.io/v1/namespaces/borealis/endpointslices", "discovery.k8s.io/v1", "EndpointSlice")
			if mode == "extra page" {
				objects[pods]["metadata"] = obj{"continue": "page-two"}
			}
			owner := func(version, kind, name, uid string) []any {
				return []any{obj{"apiVersion": version, "kind": kind, "name": name, "uid": uid, "controller": true}}
			}
			roles := []string{initialControllerRole}
			if mode != "before claim" {
				roles = append(roles, permanentRoles[:]...)
			}
			for i, role := range roles {
				app := role
				container := role
				if role == initialControllerRole {
					app, container = "api-backend", "controller"
				}
				image := "borealis-engine/" + app + "@sha256:" + strings.Repeat("b", 64)
				p.images[app] = image
				name := nodeWorkloadDeploymentName(role, p.member.Name)
				dUID, rUID, pUID := newClusterUUID(), newClusterUUID(), newClusterUUID()
				if role == initialControllerRole {
					p.deploymentUID, p.podUID = dUID, pUID
					if mode == "old controller" {
						p.podUID = newClusterUUID()
					}
					if mode == "controller missing" {
						continue
					}
				} else {
					if mode == "missing "+role || role == "job-scheduler" && mode == "scheduler ineligible" {
						r.Roles[role] = initialRole{Read: observationAbsent}
						continue
					}
					r.Roles[role] = initialRole{Read: observationPresent, Owned: true, UID: dUID}
				}
				setName := name + "-5866b67b66"
				podName := setName + "-w2t3r"
				tags := obj{"app.kubernetes.io/name": role, "borealis.io/engine-node": p.member.Name, "borealis.io/node-workload": "true", "borealis.io/traffic-state": "active", "borealis.io/update-candidate": "false"}
				annotations := obj{"borealis.io/revision": seed.SourceSHA}
				metadata := func(name, uid string) obj {
					return obj{"namespace": "borealis", "name": name, "uid": uid, "resourceVersion": "19", "generation": 1, "labels": tags, "annotations": annotations}
				}
				spec := obj{"containers": []any{obj{"name": container, "image": image}}}
				if role == "traefik-edge" || role == "wireguard-tunnel" {
					spec["hostNetwork"] = true
				}
				if role == initialControllerRole {
					spec["serviceAccountName"] = initialControllerRole
				}
				templ := obj{"metadata": obj{"labels": tags, "annotations": annotations}, "spec": spec}
				rollout := func(name, uid string) obj {
					return obj{"metadata": metadata(name, uid), "spec": obj{"replicas": 1, "selector": obj{"matchLabels": tags}, "template": templ}, "status": obj{"observedGeneration": 1, "replicas": 1, "updatedReplicas": 1, "availableReplicas": 1, "readyReplicas": 1}}
				}
				deployment := rollout(name, dUID)
				rs := rollout(setName, rUID)
				rs["apiVersion"], rs["kind"] = "apps/v1", "ReplicaSet"
				rs["metadata"].(obj)["ownerReferences"] = owner("apps/v1", "Deployment", name, dUID)
				objects[maintenanceAPIOwnerPrefix+"replicasets/"+setName] = rs
				ip := fmt.Sprintf("10.42.0.%d", 10+i)
				running := obj{"name": container, "image": image, "imageID": image, "containerID": fmt.Sprintf("containerd://%064x", i+1), "ready": true, "started": true, "state": obj{"running": obj{"startedAt": "2026-01-01T00:00:00Z"}}}
				podSpec := copyMap(spec)
				podSpec["nodeName"] = p.member.Name
				status := obj{"phase": "Running", "podIP": ip, "conditions": []any{obj{"type": "Ready", "status": "True"}}, "containerStatuses": []any{running}}
				if mode == "before claim" {
					running["ready"] = false
				}
				pod := obj{"metadata": metadata(podName, pUID), "spec": podSpec, "status": status}
				pod["metadata"].(obj)["ownerReferences"] = owner("apps/v1", "ReplicaSet", setName, rUID)
				addPod(pod)
				if role == initialControllerRole {
					switch mode {
					case "candidate controller":
						labels := copyMap(tags)
						labels["borealis.io/update-candidate"] = "true"
						pod["metadata"].(obj)["labels"] = labels
					case "controller predecessor":
						rs["spec"].(obj)["replicas"] = 0
					case "wrong account":
						podSpec["serviceAccountName"] = "default"
					case "controller restarting":
						running["state"] = obj{"waiting": obj{"reason": "CrashLoopBackOff"}}
					}
				}
				if role == "api-backend" {
					switch mode {
					case "normalized":
						running["image"], running["imageID"] = "docker.io/"+image, "docker.io/"+image
					case "starting":
						running["ready"], running["started"] = false, false
						status["conditions"] = []any{obj{"type": "Ready", "status": "False"}}
						deployment["status"].(obj)["unavailableReplicas"] = 1
						delete(deployment["status"].(obj), "readyReplicas")
					case "scaled down":
						rs["spec"].(obj)["replicas"] = 0
					case "old generation":
						rs["metadata"].(obj)["generation"] = 2
					case "surge":
						deployment["status"].(obj)["replicas"] = 2
					case "terminating replicas":
						deployment["status"].(obj)["terminatingReplicas"] = 1
					case "wrong registry":
						running["imageID"] = "example.com/" + image
					case "wrong instance":
						deployment["metadata"].(obj)["uid"] = newClusterUUID()
					case "wrong parent":
						rs["metadata"].(obj)["ownerReferences"] = owner("apps/v1", "Deployment", name, newClusterUUID())
					case "wrong image":
						running["imageID"] = "borealis-engine/api-backend@sha256:" + strings.Repeat("c", 64)
					case "previous revision":
						annotations["borealis.io/revision"] = strings.Repeat("a", 40)
					case "candidate":
						tags["borealis.io/update-candidate"] = "true"
					case "unowned":
						r.Roles[role] = initialRole{Read: observationPresent, UID: dUID}
					case "missing deployment":
						continue
					case "metadata churn":
						deployment["metadata"].(obj)["resourceVersion"] = "88888888888888888888"
					case "wrong node":
						podSpec["nodeName"] = "another"
					case "history", "pending predecessor", "partial history", "deleted predecessor":
						old := metadata("old", newClusterUUID())
						stopped := obj{"exitCode": 1, "finishedAt": "2026-01-01T00:00:00Z"}
						phase := "Failed"
						switch mode {
						case "pending predecessor":
							phase = "Pending"
						case "partial history":
							delete(stopped, "finishedAt")
						case "deleted predecessor":
							old["deletionTimestamp"] = "2026-01-01T00:00:00Z"
						}
						addPod(obj{"metadata": old, "spec": podSpec, "status": obj{"phase": phase, "containerStatuses": []any{obj{"name": container, "ready": false, "state": obj{"terminated": stopped}}}}})
					}
				}
				dep(deployment)
				if textInSet(role, "api-backend", "job-scheduler", "borealis-operator") {
					target := protectedLaunchTarget{podName, pUID, p.member.Name}
					launch[role] = target
					d, instance := copyMap(deployment), copyMap(pod)
					d["apiVersion"], d["kind"] = "apps/v1", "Deployment"
					instance["apiVersion"], instance["kind"] = "v1", "Pod"
					objects[maintenanceAPIOwnerPrefix+"deployments/"+name] = d
					objects[pods+"/"+podName] = instance
				}
				if role == "api-backend" || role == "webui-frontend" {
					service := p.apiServiceUID
					if role == "webui-frontend" {
						service = p.webServiceUID
					}
					if mode == "stale endpoint" {
						pUID = newClusterUUID()
					}
					endpoint(obj{"metadata": obj{"namespace": "borealis", "name": role + "-ep", "uid": newClusterUUID(), "resourceVersion": "1", "labels": obj{"kubernetes.io/service-name": role}, "ownerReferences": owner("v1", "Service", role, service)}, "addressType": "IPv4",
						"endpoints": []any{obj{"nodeName": "first", "addresses": []any{ip}, "conditions": obj{"ready": mode != "service loss", "serving": true, "terminating": false}, "targetRef": obj{"kind": "Pod", "namespace": "borealis", "name": podName, "uid": pUID}}}})
				}
			}
			run(t, mode, p, r, objects, launch)
		})
	}
}

func TestInitialControllerComposition(t *testing.T) {
	host := custodyFixture(t, t.TempDir())
	s := host.Intent.Seed
	plan := initialControllerPlan{
		member:         topologyMember{NodeID: s.OriginalNodeID, MachineID: s.MachineID, UID: newClusterUUID(), Name: "first", Address: "10.10.0.1", VoterID: 1<<63 + 1},
		manifestDigest: host.Intent.ManifestDigest, deploymentUID: newClusterUUID(), podUID: newClusterUUID(),
		apiServiceUID: newClusterUUID(), webServiceUID: newClusterUUID(), workerWindow: 60, images: map[string]string{},
	}
	for _, name := range permanentRoles {
		plan.images[name] = "borealis-engine/" + name + "@sha256:" + strings.Repeat("b", 64)
	}
	current := func(context.Context) bool { return false }
	safe, err := protectedInitialController(*host, plan, current)
	if err != nil {
		t.Fatal(err)
	}
	if err = safe.reconcile(context.Background(), &clusterController{}, false); err == nil {
		t.Fatal("absent in-cluster transport accepted")
	}
	for i, edit := range []func(*initialControllerPlan){
		func(p *initialControllerPlan) { p.member.MachineID = "other" },
		func(p *initialControllerPlan) { p.member.VoterID = 0 },
		func(p *initialControllerPlan) { p.manifestDigest = host.Intent.ProfileDigest },
		func(p *initialControllerPlan) { p.webServiceUID = p.apiServiceUID },
		func(p *initialControllerPlan) { p.podUID = p.deploymentUID },
		func(p *initialControllerPlan) { p.workerWindow = 0 },
		func(p *initialControllerPlan) { p.images["job-scheduler"] = p.images["api-backend"] },
	} {
		candidate := plan
		edit(&candidate)
		if _, err = protectedInitialController(*host, candidate, current); err == nil {
			t.Fatal("invalid protected controller", i)
		}
	}
}
