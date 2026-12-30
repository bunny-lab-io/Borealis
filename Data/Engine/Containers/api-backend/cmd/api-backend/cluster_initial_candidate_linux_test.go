package main

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestInitialPassiveCandidatePlacement(t *testing.T) {
	type obj = map[string]any
	exercisePlacementObjects(t, []string{"all"}, func(t *testing.T, _ string, p initialControllerPlan, r initialRead, objects map[string]obj, launch map[string]protectedLaunchTarget) {
		for _, role := range []string{"api-backend", "borealis-operator", "job-scheduler", initialControllerRole} {
			t.Run(role, func(t *testing.T) {
				rev := testSeed().SourceSHA
				old := nodeWorkloadDeploymentName(role, p.member.Name)
				if role == initialControllerRole {
					p.member.Name = "borealis-node-01"
				}
				name := maintenanceCandidateName(role, p.member.Name)
				var dep, pod obj
				if role == initialControllerRole {
					dep = sourceActionCopy(t, anySlice(objects[maintenanceAPIOwnerPrefix+"deployments"]["items"])[0].(obj))
					pod = sourceActionCopy(t, anySlice(objects["/api/v1/namespaces/borealis/pods"]["items"])[0].(obj))
					dep["apiVersion"], dep["kind"], pod["apiVersion"], pod["kind"] = "apps/v1", "Deployment", "v1", "Pod"
				} else {
					dep = sourceActionCopy(t, objects[maintenanceAPIOwnerPrefix+"deployments/"+old])
					pod = sourceActionCopy(t, objects["/api/v1/namespaces/borealis/pods/"+launch[role].PodName])
				}
				rs := sourceActionCopy(t, objects[maintenanceAPIOwnerPrefix+"replicasets/"+old+"-5866b67b66"])
				candidate := map[string]obj{}
				rm := clusterSSHStorageMap(rs, "metadata")
				pm := clusterSSHStorageMap(pod, "metadata")
				dm := clusterSSHStorageMap(dep, "metadata")
				dm["name"], rm["name"], pm["name"] = name, name+"-5866b67b66", name+"-5866b67b66-w2t3r"
				if role == initialControllerRole {
					if len(rm["name"].(string)) <= 63 {
						t.Fatal("short ReplicaSet")
					}
					pm["name"] = name[:min(len(name), 57)] + "-w2t3r"
					clusterSSHStorageMap(pod, "spec")["nodeName"] = p.member.Name
				}
				anySlice(pm["ownerReferences"])[0].(obj)["name"] = rm["name"]
				anySlice(rm["ownerReferences"])[0].(obj)["name"] = dm["name"]
				target := protectedLaunchTarget{PodName: pm["name"].(string), PodUID: pm["uid"].(string), Node: p.member.Name}
				candidate[maintenanceAPIOwnerPrefix+"deployments/"+name] = dep
				candidate[maintenanceAPIOwnerPrefix+"replicasets/"+rm["name"].(string)] = rs
				candidate["/api/v1/namespaces/borealis/pods/"+target.PodName] = pod
				get := func(path string) (obj, error) {
					v := candidate[path]
					if v == nil {
						return nil, errors.New("missing")
					}
					return decodeClusterSSHStorageObject([]byte(expansionWire(v)))
				}
				for _, o := range []obj{dep, rs, pod, clusterSSHStorageMap(clusterSSHStorageMap(dep, "spec"), "template"), clusterSSHStorageMap(clusterSSHStorageMap(rs, "spec"), "template")} {
					labels := clusterSSHStorageMap(clusterSSHStorageMap(o, "metadata"), "labels")
					labels["app.kubernetes.io/name"] = role + "-candidate"
					labels["borealis.io/engine-node"] = p.member.Name
					labels["borealis.io/update-candidate"], labels["borealis.io/traffic-state"] = "true", "candidate"
					spec := clusterSSHStorageMap(o, "spec")
					if selector := clusterSSHStorageMap(spec, "selector"); selector != nil {
						selector["matchLabels"] = labels
					}
					if a := anySlice(spec["containers"]); len(a) == 1 {
						a[0].(obj)["env"] = []any{obj{"name": "BOREALIS_CLUSTER_CONTROLLER_ELIGIBLE", "value": "false"}, obj{"name": "BOREALIS_API_BACKGROUND_LOOPS", "value": "0"}, obj{"name": "BOREALIS_SCHEDULER_LEADERSHIP_ELIGIBLE", "value": "false"}}
					}
				}
				if selected, err := p.maintenancePlacement(get, role, rev, target); err != nil || selected != dm["uid"] {
					t.Fatal("candidate rejected", err)
				}
				if _, err := p.launchPlacement(get, role, rev, target); err == nil {
					t.Fatal("ordinary placement accepted candidate")
				}
				if role == initialControllerRole {
					t.Setenv("BOREALIS_CLUSTER_CONTROLLER_ELIGIBLE", "false")
					// No authenticated API client means an otherwise eligible-looking
					// environment cannot manufacture a claim or obtain an ordinary lease.
					if clusterControllerEligible() {
						t.Fatal("eligible")
					}
					if _, ok := (&initialControllerStartup{}).leaseRoute(context.Background()); ok {
						t.Fatal("passive route")
					}
				}
				if _, err := p.maintenancePlacement(get, role, strings.Repeat("e", 40), target); err == nil {
					t.Fatal("different target")
				}
				if role != "borealis-operator" {
					c := anySlice(clusterSSHStorageMap(pod, "spec")["containers"])[0].(obj)
					env := c["env"]
					delete(c, "env")
					if _, err := p.maintenancePlacement(get, role, rev, target); err == nil {
						t.Fatal("missing passivity setting")
					}
					c["env"] = env
				}
				clusterSSHStorageMap(pm, "labels")["borealis.io/traffic-state"] = "active"
				if _, err := p.maintenancePlacement(get, role, rev, target); err == nil {
					t.Fatal("mixed traffic ownership")
				}
			})
		}
	})
}
