//go:build borealis_c2 && !borealis_initial_db

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	cb "borealis/api-backend/internal/clusterbootstrap"
)

// Exercise the real renderer, resolver, typed HTTP client, verified missing
// result and placement verifier. Only the apiserver replies are a fixture.
func TestPostSealRoleCustody(t *testing.T) {
	d := firstHostRenderFixture(t)
	seed := testSeed()
	images := map[string]string{}
	for _, role := range permanentRoles {
		images[role] = "borealis-engine/" + role + "@sha256:" + strings.Repeat("d", 64)
	}
	const node = "borealis-node-01"
	if !d.boundWorkloads(node, seed, images, "192.168.4.1") {
		t.Fatal("invalid local release")
	}
	owner := bootstrapDigest("host")
	verify := d.postSealVerifier(owner)
	ctx := t.Context()
	request := cb.InitialWorkload{Cluster: seed.ClusterID, NodeID: seed.OriginalNodeID, Operation: seed.OperationID, Node: node, KubeSystemUID: newClusterUUID(), DatabaseUID: newClusterUUID(), ProjectionUID: newClusterUUID(), ControllerUID: newClusterUUID(), Attempt: 1, Generation: seed.Generation, Holder: "controller", Revision: seed.SourceSHA, ReleaseDigest: bootstrapDigest("release")}
	permit := func(context.Context) error { return nil }
	for _, role := range permanentRoles {
		t.Run(role, func(t *testing.T) {
			q := request
			q.Role = role
			original := expansionWire(d.Deployments[role])
			var saved map[string]any
			var creates, gets int
			mode := "lost"
			k := &kubernetesAPIClient{baseURL: "https://kubernetes.invalid", httpClient: &http.Client{Transport: bootstrapRoundTripper(func(req *http.Request) (*http.Response, error) {
				const path = maintenanceAPIOwnerPrefix + "deployments"
				reply := func(code int, obj map[string]any) (*http.Response, error) {
					return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(expansionWire(obj)))}, nil
				}
				if req.Method == http.MethodGet && req.URL.Path == path+"/"+q.Deployment() && req.URL.RawQuery == "" {
					gets++
					if mode == "denied" {
						return reply(403, nil)
					}
					if saved == nil {
						name := q.Deployment()
						if mode == "ambiguous" {
							name = "other"
						}
						return reply(404, map[string]any{"apiVersion": "v1", "kind": "Status", "status": "Failure", "reason": "NotFound", "code": 404, "details": map[string]string{"name": name, "kind": "deployments", "group": "apps"}})
					}
					return reply(200, saved)
				}
				if req.Method != http.MethodPost || req.URL.Path != path || req.URL.RawQuery != "fieldValidation=Strict" || saved != nil {
					t.Fatal("unscoped or duplicate submission")
				}
				creates++
				dec := json.NewDecoder(req.Body)
				dec.UseNumber()
				if dec.Decode(&saved) != nil {
					t.Fatal("bad create")
				}
				meta := clusterSSHStorageMap(saved, "metadata")
				if meta["name"] != q.Deployment() || meta["namespace"] != "borealis" || nestedMap(meta, "annotations")[initialOwnerAnnotation] != owner || meta["uid"] != nil {
					t.Fatal("unbound local recipe")
				}
				meta["uid"], meta["resourceVersion"] = newClusterUUID(), "3"
				postSealFixtureDefaults(saved)
				switch mode {
				case "lost":
					return nil, io.ErrUnexpectedEOF
				case "replaced":
					ack, err := reply(201, saved)
					meta["uid"] = newClusterUUID()
					return ack, err
				}
				return reply(201, saved)
			})}}
			e := postSealRoles(k, d, owner, images)
			if _, err := e.Submit(ctx, q, bootstrapDigest("other")); err == nil || creates != 0 {
				t.Fatal("unverified content accepted")
			}
			for _, mode = range []string{"denied", "ambiguous"} {
				if err := e.Create(ctx, q, permit); err == nil || creates != 0 {
					t.Fatal("uncertain observation authorized create", mode)
				}
			}
			mode = "lost"
			checks := 0
			if err := e.Create(ctx, q, func(context.Context) error {
				checks++
				if checks > 1 {
					return context.Canceled
				}
				return nil
			}); err == nil || creates != 0 {
				t.Fatal("expired authority at dispatch")
			}
			gets = 0
			if err := e.Create(ctx, q, permit); err != nil || creates != 1 || gets != 2 {
				t.Fatal("lost reply", err, creates, gets)
			}
			if expansionWire(d.Deployments[role]) != original {
				t.Fatal("local recipe changed")
			}
			if got, err := verify(role, saved); err != nil || !got.Owned || got.Ready || got.UID != nestedMap(saved, "metadata")["uid"] {
				t.Fatal("bad readiness or ownership", got, err)
			}
			meta := clusterSSHStorageMap(saved, "metadata")
			meta["resourceVersion"] = "4"
			saved["status"] = map[string]any{"observedGeneration": 5}
			if err := postSealRoles(k, d, owner, images).Create(ctx, q, permit); err != nil || creates != 1 || gets != 3 {
				t.Fatal("restart replayed create", err)
			}
			pod := clusterSSHStorageMap(clusterSSHStorageMap(clusterSSHStorageMap(saved, "spec"), "template"), "spec")
			container := anySlice(pod["containers"])[0].(map[string]any)
			for _, bad := range []struct {
				target map[string]any
				key    string
				value  any
			}{
				{clusterSSHStorageMap(meta, "annotations"), initialOwnerAnnotation, bootstrapDigest("stale")},
				{meta, "namespace", "other"}, {meta, "deletionTimestamp", "2026-12-31T20:00:00Z"},
				{pod, "nodeName", "other"}, {pod, "affinity", nil}, {pod, "hostPID", true}, {pod, "serviceAccountName", "other"}, {pod, "volumes", []any{}},
				{container, "command", []string{"other"}}, {container, "image", "other:latest"}, {container, "envFrom", []any{map[string]string{"name": "other"}}}, {container, "lifecycle", nil},
				{container, "readinessProbe", map[string]any{"exec": map[string]any{"command": []string{"other"}}}},
			} {
				old, ok := bad.target[bad.key]
				bad.target[bad.key] = bad.value
				if err := e.Create(ctx, q, permit); err == nil || creates != 1 {
					t.Fatal("foreign deployment accepted", bad.key, err)
				}
				if ok {
					bad.target[bad.key] = old
				} else {
					delete(bad.target, bad.key)
				}
			}
			mode, saved = "replaced", nil
			if err := e.Create(ctx, q, permit); !errors.Is(err, cb.ErrMutationUnknown) || creates != 2 {
				t.Fatal("conflicting acknowledgement UID accepted", err)
			}
			mode, saved = "accepted", nil
			if err := e.Create(ctx, q, permit); err != nil || creates != 3 {
				t.Fatal("normal create", err)
			}
			for _, bad := range []string{initialControllerRole, "site-worker", "../arbitrary"} {
				q.Role = bad
				if err := e.Create(ctx, q, permit); err == nil || creates != 3 {
					t.Fatal("unsupported workload", bad)
				}
			}
		})
	}
}

func postSealFixtureDefaults(dep map[string]any) {
	spec := clusterSSHStorageMap(clusterSSHStorageMap(clusterSSHStorageMap(dep, "spec"), "template"), "spec")
	c := anySlice(spec["containers"])[0].(map[string]any)
	if spec["hostNetwork"] == false {
		delete(spec, "hostNetwork")
	}
	for _, x := range anySlice(c["env"]) {
		v := x.(map[string]any)
		if v["value"] == "" {
			delete(v, "value")
		}
		if ref := clusterSSHStorageMap(clusterSSHStorageMap(v, "valueFrom"), "fieldRef"); ref != nil {
			ref["apiVersion"] = "v1"
		}
	}
	for _, x := range anySlice(spec["volumes"]) {
		cm := clusterSSHStorageMap(x.(map[string]any), "configMap")
		if cm != nil && cm["defaultMode"] == nil {
			cm["defaultMode"] = 0644
		}
	}
	for _, key := range []string{"readinessProbe", "startupProbe", "livenessProbe"} {
		p := clusterSSHStorageMap(c, key)
		p["successThreshold"] = 1
		if get := clusterSSHStorageMap(p, "httpGet"); get != nil {
			get["scheme"] = "HTTP"
		}
	}
}
