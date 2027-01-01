package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

func initialFixtureRecipe(t *testing.T, role string, body []byte) clusterbootstrap.InitialRecipe {
	t.Helper()
	uid := func(i int) string { return fmt.Sprintf("%08d-0000-4000-8000-000000000000", i) }
	req := clusterbootstrap.InitialWorkload{
		Cluster: uid(1), Operation: uid(2), NodeID: uid(3), Node: "first", ControllerUID: uid(4),
		KubeSystemUID: uid(5), DatabaseUID: uid(6), ProjectionUID: uid(7), Holder: "controller-1", Attempt: 1, Generation: 2,
		Role: role, Revision: strings.Repeat("b", 40), ReleaseDigest: "sha256:" + strings.Repeat("d", 64),
	}
	image := "borealis-engine/" + role + "@sha256:" + strings.Repeat("e", 64)
	if body == nil {
		meta := map[string]any{"labels": map[string]string{"app.kubernetes.io/name": role, "borealis.io/engine-node": "first", "borealis.io/node-workload": "true"}, "annotations": map[string]string{"borealis.io/revision": req.Revision}}
		pod := map[string]any{"metadata": meta, "spec": map[string]any{"containers": []any{map[string]any{"image": image, "env": []any{map[string]string{"name": "BOREALIS_API_BACKGROUND_LOOPS", "value": "0"}}}}}}
		md := map[string]any{"name": req.Deployment(), "namespace": "borealis", "labels": meta["labels"], "annotations": meta["annotations"]}
		body, _ = json.Marshal(map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": md, "spec": map[string]any{"replicas": 1, "template": pod}})
	}
	return clusterbootstrap.InitialRecipe{Expected: req, Image: image, Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(body)), Content: body}
}

func TestInitialNativeWorkload(t *testing.T) {
	// Optional evidence from the Engine.sh renderer is checked under the
	// identical executor rules as the self-contained fixtures in Go CI.
	rendered := map[string]json.RawMessage{}
	if path := os.Getenv("BOREALIS_TEST_INITIAL_RENDER"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(data, &rendered) != nil || len(rendered) != 8 {
			t.Fatal("invalid renderer input", err)
		}
	}
	for _, role := range clusterbootstrap.PermanentRoles() {
		if len(rendered) > 0 && rendered[role] == nil {
			t.Fatal(role)
		}
		recipe := initialFixtureRecipe(t, role, rendered[role])
		if !recipe.Valid() {
			t.Fatal("recipe mismatch", role)
		}
		req := recipe.Expected
		calls := 0
		settled, created, observed := true, false, true
		exe := clusterbootstrap.InitialWorkloadExecutor{
			Resolve: func(context.Context, clusterbootstrap.InitialWorkload) (clusterbootstrap.InitialRecipe, error) {
				return recipe, nil
			},
			Observe: func(context.Context, clusterbootstrap.InitialRecipe) (bool, string, error) {
				if observed && created {
					return false, "30000000-0000-4000-8000-000000000001", nil
				}
				return settled && !created, "", nil
			},
		}
		exe.Submit = func(_ context.Context, r clusterbootstrap.InitialWorkload, digest string) (string, error) {
			if r != req || digest != recipe.Digest {
				t.Fatal("unbounded delegation")
			}
			calls++
			created = true
			return "", context.DeadlineExceeded
		}
		ctx := context.Background()
		permit := func(context.Context) error { return nil }
		for _, replace := range []func(*clusterbootstrap.InitialWorkload){
			func(r *clusterbootstrap.InitialWorkload) { r.Role = "borealis-cluster-controller" },
			func(r *clusterbootstrap.InitialWorkload) { r.Holder = "other" },
			func(r *clusterbootstrap.InitialWorkload) { r.Generation++ },
			func(r *clusterbootstrap.InitialWorkload) { r.Node = "second" },
			func(r *clusterbootstrap.InitialWorkload) { r.DatabaseUID = r.Cluster },
			func(r *clusterbootstrap.InitialWorkload) { r.ControllerUID = "" },
			func(r *clusterbootstrap.InitialWorkload) { r.ReleaseDigest = "tag" },
		} {
			stale := req
			replace(&stale)
			if exe.Create(ctx, stale, permit) == nil {
				t.Fatal("stale request")
			}
		}
		settled = false
		if !errors.Is(exe.Create(ctx, req, permit), clusterbootstrap.ErrMutationUnknown) {
			t.Fatal("uncertain absence")
		}
		settled = true
		checks := 0
		if exe.Create(ctx, req, func(context.Context) error {
			checks++
			if checks > 1 {
				return context.Canceled
			}
			return nil
		}) == nil || calls != 0 {
			t.Fatal("expired authority at dispatch")
		}
		observed = false
		if !errors.Is(exe.Create(ctx, req, permit), clusterbootstrap.ErrMutationUnknown) || calls != 1 {
			t.Fatal("premature completion")
		}
		observed = true
		if err := exe.Create(ctx, req, permit); err != nil || calls != 1 {
			t.Fatal("replayed create", err)
		}
		// Simulate a missing role after a fresh independent observation.
		created = false
		if err := exe.Create(ctx, req, permit); err != nil || calls != 2 {
			t.Fatal("lost response", err)
		}
	}
}

func TestInitialRejectUnboundRecipe(t *testing.T) {
	r := initialFixtureRecipe(t, "api-backend", nil)
	for _, pair := range [][2]string{{"Deployment", "Job"}, {`"namespace":"borealis"`, `"namespace":"other"`}, {"first", "another"}, {"api-backend", "debug"}, {`"value":"0"`, `"value":"1"`}} {
		body := []byte(strings.ReplaceAll(string(r.Content), pair[0], pair[1]))
		if initialFixtureRecipe(t, "api-backend", body).Valid() {
			t.Fatal(pair)
		}
	}
	r.Content = append(r.Content, ' ')
	if r.Valid() {
		t.Fatal("unbound bytes")
	}
}
