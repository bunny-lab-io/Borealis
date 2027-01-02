//go:build borealis_c2 && !borealis_initial_db

package main

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Start with the release renderer and keep both owner templates fixed. Only
// the admitted Pod changes. A matching image and a passing startup probe
// must not authorize the irreversible seal for a different process.
func TestFirstHostObservedController(t *testing.T) {
	type obj = map[string]any
	const node = "borealis-node-01"
	d := firstHostRenderFixture(t)
	seed, owner := testSeed(), bootstrapDigest("first host")
	dep := sourceActionCopy(t, d.Deployments[initialControllerRole])
	postSealFixtureDefaults(dep)
	meta := clusterSSHStorageMap(dep, "metadata")
	uid, rsUID := newClusterUUID(), newClusterUUID()
	meta["uid"], meta["resourceVersion"], meta["generation"] = uid, "3", 1
	clusterSSHStorageMap(meta, "annotations")[initialOwnerAnnotation] = owner
	dep["status"] = obj{"observedGeneration": 1, "replicas": 1, "updatedReplicas": 1}
	parent := func(kind string, name any, id string) []any {
		return []any{obj{"apiVersion": "apps/v1", "kind": kind, "name": name, "uid": id, "controller": true}}
	}
	rsName := meta["name"].(string) + "-7d4c6d5cbf"
	rs := sourceActionCopy(t, dep)
	rs["kind"] = "ReplicaSet"
	rm := clusterSSHStorageMap(rs, "metadata")
	rm["name"], rm["uid"], rm["ownerReferences"] = rsName, rsUID, parent("Deployment", meta["name"], uid)
	tpl := clusterSSHStorageMap(clusterSSHStorageMap(dep, "spec"), "template")
	pod := sourceActionCopy(t, tpl)
	pm := clusterSSHStorageMap(pod, "metadata")
	pm["name"], pm["namespace"], pm["uid"], pm["resourceVersion"] = rsName+"-abcde", "borealis", newClusterUUID(), "4"
	pm["ownerReferences"] = parent("ReplicaSet", rsName, rsUID)
	ps := clusterSSHStorageMap(pod, "spec")
	ps["nodeName"], ps["enableServiceLinks"], ps["serviceAccount"] = node, true, initialControllerRole
	c := anySlice(ps["containers"])[0].(obj)
	// Standard kube-api-access-* projection, as admitted by K3s.
	sample := sourceActionCopy(t, tpl)
	sshLonghornCSISocketPodFixture(sample)
	sa := clusterSSHStorageMap(sample, "spec")
	ps["volumes"] = append(anySlice(ps["volumes"]), anySlice(sa["volumes"])[1])
	c["volumeMounts"] = append(anySlice(c["volumeMounts"]), anySlice(anySlice(sa["containers"])[0].(obj)["volumeMounts"])[1])
	image := c["image"].(string)
	pod["status"] = obj{"phase": "Running", "containerStatuses": []any{obj{"name": "controller", "image": image, "imageID": image, "containerID": "containerd://" + strings.Repeat("c", 64), "started": true, "ready": false, "state": obj{"running": obj{"startedAt": "2027-01-01T00:00:00Z"}}}}}
	list := func(version, kind string, item obj) obj {
		return obj{"apiVersion": version, "kind": kind + "List", "metadata": obj{}, "items": []any{item}}
	}
	delete(dep, "apiVersion")
	delete(dep, "kind")
	o := unseededFixture(seed)
	o.Live.PositiveVacancy = false
	o.SQL, o.SQLSeed, o.SQLDatabaseUID = observationPresent, seed, o.Database.UID
	o.Projection = bootstrapObject{observationPresent, seed, newClusterUUID(), true}
	o.Receipt.ProjectionUID = o.Projection.UID
	p := clusterbootstrap.InitialReceipt{Sequence: 1 + slices.Index(initialOrder, initialBindController), Binding: o.Receipt, ControllerUID: uid}
	for _, mode := range []string{"standard", "command", "envFrom", "privileged", "writable mount", "missing projection", "foreign audience", "extra volume", "startup probe", "working directory", "shared PID"} {
		t.Run(mode, func(t *testing.T) {
			admitted := sourceActionCopy(t, pod)
			s := clusterSSHStorageMap(admitted, "spec")
			x := anySlice(s["containers"])[0].(obj)
			vols, mounts := anySlice(s["volumes"]), anySlice(x["volumeMounts"])
			switch mode {
			case "command":
				x["command"] = []any{"/other"}
			case "envFrom":
				x["envFrom"] = []any{obj{"secretRef": obj{"name": "other"}}}
			case "privileged":
				clusterSSHStorageMap(x, "securityContext")["privileged"] = true
			case "writable mount":
				mounts[len(mounts)-1].(obj)["readOnly"] = false
			case "missing projection":
				s["volumes"], x["volumeMounts"] = vols[:len(vols)-1], mounts[:len(mounts)-1]
			case "foreign audience":
				clusterSSHStorageMap(anySlice(clusterSSHStorageMap(vols[len(vols)-1].(obj), "projected")["sources"])[0].(obj), "serviceAccountToken")["audience"] = "other"
			case "extra volume":
				s["volumes"] = append(vols, obj{"name": "extra", "emptyDir": obj{}})
			case "startup probe":
				clusterSSHStorageMap(clusterSSHStorageMap(x, "startupProbe"), "httpGet")["path"] = "/other"
			case "working directory":
				x["workingDir"] = "/other"
			case "shared PID":
				s["shareProcessNamespace"] = true
			}
			replies := map[string]obj{maintenanceAPIOwnerPrefix + "deployments": list("apps/v1", "Deployment", dep), maintenanceAPIOwnerPrefix + "replicasets/" + rsName: rs, "/api/v1/namespaces/borealis/pods": list("v1", "Pod", admitted)}
			k := &kubernetesAPIClient{baseURL: "https://kubernetes.invalid", httpClient: &http.Client{Transport: bootstrapRoundTripper(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || replies[req.URL.Path] == nil {
					t.Fatal("unexpected request")
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(expansionWire(replies[req.URL.Path])))}, nil
			})}}
			r := initialRead{Actor: installer, Bootstrap: o, Current: true, NoConflicts: true, Intent: observationPresent, Server: observationPresent, ServerVerified: true, Dependencies: observationPresent, DependenciesReady: true, WireGuard: initialWireGuardFixture(), SchemaJob: observationAbsent, SchemaCommitted: true, ControllerUID: uid}
			err := d.controller(t.Context(), k, p, topologyMember{Name: node}, owner, map[string]string{"api-backend": image}, &r)
			step := initialStep(r, time.Now())
			if mode == "standard" {
				if err != nil || !r.ControllerStarted || step != bootstrapSeal {
					t.Fatal("canonical Pod blocked", err, r.ControllerStarted, step)
				}
			} else if err == nil || r.ControllerStarted || step == bootstrapSeal {
				t.Fatal("altered Pod accepted", err, r.ControllerStarted, step)
			}
		})
	}
}
