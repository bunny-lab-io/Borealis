package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

func TestProtectedSingletonUpdateRoleRestore(t *testing.T) {
	b := testPrivateSource()
	tr := newExpansionTrial()
	x := runtimeFixtureFor(tr, 1, 1)
	member := x.e.Enrolled[0]
	op := clusterControllerOperation{ID: newClusterUUID(), Kind: "engine_update", State: "running", CurrentStep: "node:" + member.NodeID + ":restore_roles", Attempt: 1, TargetRelease: "dev-" + strings.Repeat("c", 64), TargetSHA: strings.Repeat("c", 40),
		Payload: map[string]any{"scope": "all", "source_release": b.Release, "source_sha": b.SHA, "source_k3s_version": b.K3s, "development_version_floor": b.Floor, "update_node_ids": []any{member.NodeID}}}
	step := clusterControllerStep{Name: op.CurrentStep, NodeID: member.NodeID}
	nodes := []clusterControllerNode{{ID: member.NodeID, Name: member.Name, ReleaseTag: b.Release, ReleaseSHA: b.SHA}}
	dep := nodeWorkloadDeploymentName("wireguard-tunnel", member.Name)
	lists := maintenanceAPIOwnerPrefix + "deployments"
	d, expression := testTunnelDeployment(member.Name)
	rollout := clusterSSHStorageMap(d, "status")
	leases, reads, patches := 0, 0, 0
	k := &kubernetesAPIClient{baseURL: "https://kube.test", httpClient: &http.Client{Transport: bootstrapRoundTripper(func(q *http.Request) (*http.Response, error) {
		code, body := 200, map[string]any{}
		switch q.Method + " " + q.URL.Path {
		case "GET " + expansionProjection:
			body = x.o.cluster
		case "GET /api/v1/nodes":
			body["items"] = []any{map[string]any{"metadata": map[string]any{"name": member.Name}, "status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}}}
		case "GET " + clusterSSHStoragePostgresPath:
			body["status"] = map[string]any{"currentPrimary": "borealis-postgres-1"}
		case "GET /api/v1/namespaces/borealis/pods/borealis-postgres-1":
			body["spec"] = map[string]any{"nodeName": member.Name}
		case "GET " + lists:
			body["items"] = []any{d}
		case "PATCH /api/v1/nodes/" + member.Name, "PATCH " + lists + "/" + dep:
			patches++
		case "GET " + lists + "/" + dep:
			reads++
			body = d
		case "GET " + clusterbootstrap.VIPLeasePath:
			leases++
			code = 404
		default:
			t.Fatalf("unexpected %s %s", q.Method, q.URL.Path)
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(expansionWire(body)))}, nil
	})}}
	u := privateUpdate{writer: expansionWriter{origin: tr.origin}, source: b, node: member.NodeID, name: member.Name, nodeUID: newClusterUUID(), owner: operationOwner{ID: op.ID, Holder: "owner", Generation: 4, Attempt: 1}, holder: "owner", kube: k, attempt: 1, id: op.ID, state: op.State, step: op.CurrentStep, sha: op.TargetSHA, release: op.TargetRelease, validUntil: time.Now().Add(time.Minute)}
	r := kubernetesClusterStepRunner{kube: k, namespace: "borealis", controllerHolder: "owner", protected: &u.writer}
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), privateUpdateKey{}, &u), time.Second)
	defer cancel()
	spec := clusterSSHStorageMap(x.o.cluster, "spec")
	spec["releaseChannel"], spec["baselineSHA"], spec["baselineRelease"] = "development", b.SHA, b.Release
	project := func() error { return u.project(ctx, x.e, x.o, false) }
	run := func() error { return r.Run(ctx, op, step, nodes) }
	delete(spec, "accessMode") // Remove the valid fixture field for the missing-mode control.
	if project() == nil || run() == nil || patches != 0 {
		t.Fatal("missing Direct configuration")
	}
	spec["accessMode"] = "Direct"
	if err := project(); err != nil {
		t.Fatal(err)
	}
	if err := run(); err != nil || reads != 1 || leases != 0 || patches != 2 {
		t.Fatal("Direct readiness", err, reads, leases, patches)
	}
	// After settlement, report the tunnel owner independently of the two
	// never-configured VIP roles. Require the actual grant and projection.
	state := x.e.State
	state.BaselineRelease, state.BaselineSHA = b.Release, b.SHA
	state.Config = map[string]any{"expansion_drain": expansionWire(tr.origin)}
	readRoles := func() (map[string]string, error) {
		return r.runtimeRoleOwners(ctx, nil, time.Now().Unix(), state, nodes)
	}
	if _, err := readRoles(); err == nil {
		t.Fatal("missing runtime grant")
	}
	u.writer.runtime = &expansionRuntime{}
	u.writer.runtime.latest.Store(&expansionSample{size: 1, grant: expansionGrant{fence: tr.origin, owner: operationOwner{Holder: "owner", Generation: 5}}, until: time.Now().Add(time.Minute)})
	// A synthetic development SHA is not a locally verified input. Exercise
	// the ordinary role reader with the accepted catalog ancestor instead.
	t.Setenv("BOREALIS_ENGINE_DEVELOPMENT_CANDIDATES", "")
	if _, err := readRoles(); err == nil {
		t.Fatal("unverified development catalog")
	}
	state.BaselineRelease, state.BaselineSHA = b.Ancestor, b.AncestorSHA
	spec["releaseChannel"], spec["baselineSHA"], spec["baselineRelease"] = "qualification", b.AncestorSHA, b.Ancestor
	if owners, err := readRoles(); err != nil || owners["control_vip_owner"] != "" || owners["edge_vip_owner"] != "" || owners["wireguard_owner"] != member.Name || leases != 0 {
		t.Fatal("runtime roles", owners, err)
	}
	rollout["replicas"] = 2
	if owners, err := readRoles(); err != nil || owners["wireguard_owner"] != "" {
		t.Fatal("incorrectly ready stale rollout", owners, err)
	}
	if !errors.Is(run(), errExpansionHeld) {
		t.Fatal("accepted stale WireGuard surge")
	}
	rollout["replicas"] = 1
	expression["values"] = []string{"engine-wrong"}
	if !errors.Is(run(), errExpansionHeld) {
		t.Fatal("accepted wrong tunnel placement")
	}
	spec["releaseChannel"], spec["baselineSHA"], spec["baselineRelease"] = "development", b.SHA, b.Release
	const vip = "10.0.0.8"
	spec["clusterVIP"] = vip
	if project() == nil {
		t.Fatal("mixed direct and VIP")
	}
	delete(spec, "accessMode")
	if project() == nil {
		t.Fatal("unexpected projected VIP")
	}
	x.e.State.EdgeVIP, x.e.State.ControlPlaneVIP = vip, vip
	if project() == nil {
		t.Fatal("edge changed during the step")
	}
	u.access = ""
	if err := project(); err != nil {
		t.Fatal(err)
	}
	if err := run(); err == nil || leases != 1 {
		t.Fatal("retained VIP lost lease verification", err, leases)
	}
}

func testTunnelDeployment(node string) (map[string]any, map[string]any) {
	dep := nodeWorkloadDeploymentName("wireguard-tunnel", node)
	expression := map[string]any{"key": "kubernetes.io/hostname", "operator": "In", "values": []string{node}}
	required := map[string]any{"nodeSelectorTerms": []any{map[string]any{"matchExpressions": []any{expression}}}}
	labels := map[string]any{"borealis.io/engine-node": node, "app.kubernetes.io/name": "wireguard-tunnel", "borealis.io/node-workload": "true", "borealis.io/update-candidate": "false", "borealis.io/traffic-state": "active"}
	rollout := map[string]any{"replicas": 1, "observedGeneration": 2, "availableReplicas": 1, "readyReplicas": 1, "updatedReplicas": 1}
	d := map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"name": dep, "namespace": "borealis", "uid": newClusterUUID(), "generation": 2, "resourceVersion": "5", "labels": labels},
		"spec": map[string]any{"replicas": 1, "template": map[string]any{"spec": map[string]any{"affinity": map[string]any{"nodeAffinity": map[string]any{"requiredDuringSchedulingIgnoredDuringExecution": required}}}}}, "status": rollout}

	return d, expression
}

func TestAdmissionTunnelReadback(t *testing.T) {
	const node = "engine-1"
	for _, scenario := range []string{"ready", "zero", "missing status", "replaced", "terminating", "surge", "wrong placement", "wrong before scale", "delayed", "already active"} {
		t.Run(scenario, func(t *testing.T) {
			d, affinity := testTunnelDeployment(node)
			m := clusterSSHStorageMap(d, "metadata")
			id := m["uid"]
			name := m["name"].(string)
			spec := clusterSSHStorageMap(d, "spec")
			if scenario != "already active" {
				spec["replicas"] = 0
			}
			list := maintenanceAPIOwnerPrefix + "deployments"
			path := list + "/" + name
			reads, patches := 0, 0
			bound := false
			client := &kubernetesAPIClient{baseURL: "https://kube.test", httpClient: &http.Client{Transport: bootstrapRoundTripper(func(req *http.Request) (*http.Response, error) {
				obj := d
				switch req.Method + " " + req.URL.Path {
				case "GET " + list:
					if scenario == "wrong before scale" {
						affinity["values"] = []string{"other"}
					}
					obj = map[string]any{"apiVersion": "apps/v1", "kind": "DeploymentList", "metadata": map[string]any{}, "items": []any{d}}
				case "PATCH " + path:
					patches++
					var patch map[string]any
					if json.NewDecoder(req.Body).Decode(&patch) != nil {
						t.Fatal("patch")
					}
					meta := nestedMap(patch, "metadata")
					bound = meta["uid"] == id && meta["resourceVersion"] == "5" && nestedMap(patch, "spec")["replicas"] == float64(1)
					m["generation"], m["resourceVersion"] = 3, "6"
					clusterSSHStorageMap(d, "status")["observedGeneration"] = 3
					spec["replicas"] = 1
				case "GET " + path:
					reads++
					switch scenario {
					case "zero":
						spec["replicas"] = 0
						delete(d, "status")
					case "missing status":
						delete(d, "status")
					case "replaced":
						m["uid"] = newClusterUUID()
					case "terminating":
						m["deletionTimestamp"] = "2027-01-02T00:00:00Z"
					case "surge":
						clusterSSHStorageMap(d, "status")["replicas"] = 2
					case "wrong placement":
						affinity["values"] = []string{"other"}
					case "delayed":
						clusterSSHStorageMap(d, "status")["observedGeneration"] = min(3, 1+reads)
					}
				default:
					t.Fatal("unexpected request", req.Method, req.URL.Path)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(expansionWire(obj)))}, nil
			})}}
			runner := kubernetesClusterStepRunner{namespace: "borealis", kube: client}
			limit := 200 * time.Millisecond
			if scenario == "delayed" {
				limit = 4 * time.Second
			}
			ctx, stop := context.WithTimeout(context.Background(), limit)
			defer stop()
			err := runner.scaleNodeWorkload(ctx, node, "wireguard-tunnel", true)
			if scenario == "wrong before scale" {
				if !errors.Is(err, errClusterConflict) || patches != 0 || reads != 0 {
					t.Fatal("misplaced Deployment activated")
				}
				return
			}
			success := textInSet(scenario, "ready", "delayed", "already active")
			if (err == nil) != success || reads < 1 || scenario == "delayed" && reads != 2 {
				t.Fatalf("readback %v, reads %d", err, reads)
			}
			if scenario == "already active" {
				if patches != 0 {
					t.Fatal("redundant mutation")
				}
			} else if !bound || patches != 1 {
				t.Fatal("missing target preconditions or duplicate scale")
			}
		})
	}
}
