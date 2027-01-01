//go:build borealis_c2 && !borealis_initial_db

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	cb "borealis/api-backend/internal/clusterbootstrap"
)

func TestPostSealTransport(t *testing.T) {
	const metadata = "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1"
	const roles = maintenanceAPIOwnerPrefix + "deployments"
	for _, test := range []struct {
		verb, path, accept       string
		observe, claim, complete bool
	}{
		{"GET", initialJobPath + "/borealis-source-test", "", true, true, true},
		{"GET", initialJobPath, "", false, false, false},
		{"GET", initialJobPath + "?" + sealedInitializerQuery, "", true, true, true},
		{"GET", initialAppPath, metadata, false, true, true},
		{"GET", initialAppPath, "application/json", false, false, false},
		{"GET", initialSecretPrefix + initialWireGuardName, metadata, false, false, false},
		{"GET", initialAppPath + "?watch=true", metadata, false, false, false},
		{"GET", initialRWServicePath, "", true, true, true},
		{"GET", maintenanceAPIOwnerPrefix + "replicasets/" + nodeWorkloadDeploymentName(initialControllerRole, "node") + "-c8dd8958b5", "", true, true, true},
		{"GET", maintenanceAPIOwnerPrefix + "replicasets/another-c8dd8958b5", "", false, false, false},
		{"GET", clusterSSHStoragePodsPath + "&watch=true", "", false, false, false},
		{"GET", clusterSSHSiteWorkerPodsPath("node"), "", true, true, true},
		{"GET", "/api/v1/namespaces/borealis/pods/someone/log", "", false, false, false},
		{"GET", "/api/v1/nodes/another", "", false, false, false},
		{"GET", "/api/v1/nodes/node", "", true, true, true},
		{"GET", initialRWSlicePath, "", true, true, true},
		{"GET", clusterSSHStoragePodsPath, "", true, true, true},
		{"PATCH", expansionProjection, "", false, false, true},
		{"PATCH", roles + "/other", "", false, false, false},
		{"DELETE", roles + "/other", "", false, false, false},
		{"POST", roles, "", false, false, false},
		{"POST", roles + "?fieldValidation=Strict", "", false, false, true},
		{"POST", initialJobPath + "?dryRun=All&fieldValidation=Strict", "", false, true, true},
		{"POST", initialJobPath + "?fieldValidation=Strict", "", false, true, true},
		{"POST", initialJobPath + "?fieldValidation=Ignore", "", false, false, false},
		{"POST", clusterSSHStoragePostgresPath, "", false, false, false},
		{"POST", initialAppPath, "", false, false, false},
	} {
		r, err := http.NewRequest(test.verb, "https://127.0.0.1:6443"+test.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Accept", test.accept)
		for action, want := range map[string]bool{cb.ObserveInitial: test.observe, cb.ClaimInitial: test.claim, cb.CompleteInitial: test.complete} {
			st := sealedTransport{request: cb.InitialRequest{Action: action, Node: "node"}}
			if st.permits(r) != want {
				t.Errorf("%s %s %s", action, r.Method, test.path)
			}
			if _, err := st.RoundTrip(r); err == nil {
				t.Fatal("expired authority")
			}
		}
	}
}
func TestPostSealEntryRequiresParent(t *testing.T) {
	for _, raw := range []string{"", "{}", "{\"Command\":\"ignored\"}", strings.Repeat("x", 1<<20+1)} {
		if runSealedHost(t.Context(), strings.NewReader(raw), io.Discard) == nil {
			t.Fatal("accepted unrelated caller")
		}
	}
}
func TestPostSealReleaseBindings(t *testing.T) {
	d := firstHostRenderFixture(t)
	if !d.setupBindings() {
		t.Fatal("missing fixed setup inputs")
	}
	owner := bootstrapDigest("first host")
	services := map[string]map[string]any{}
	for _, obj := range d.Dependencies {
		if obj["kind"] != "Service" {
			continue
		}
		target, name, err := firstTarget(obj, "borealis-node-01")
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		var have map[string]any
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.UseNumber()
		if dec.Decode(&have) != nil {
			t.Fatal("fixture")
		}
		m, s := clusterSSHStorageMap(have, "metadata"), clusterSSHStorageMap(have, "spec")
		m["uid"], m["resourceVersion"] = newClusterUUID(), "23"
		if m["annotations"] == nil {
			m["annotations"] = map[string]any{}
		}
		clusterSSHStorageMap(m, "annotations")[initialOwnerAnnotation] = owner
		s["type"], s["clusterIP"] = "ClusterIP", "10.43.0.88"
		services[target.prefix+name] = have
	}
	get := func(path string) (map[string]any, error) { return services[path], nil }
	var cp initialControllerPlan
	ip, err := d.sealedServices(get, &cp, owner)
	if err != nil || ip != "10.43.0.88" || cp.apiServiceUID == cp.webServiceUID {
		t.Fatal("service route", err)
	}
	if _, err = d.sealedServices(get, &initialControllerPlan{}, bootstrapDigest("foreign")); err == nil {
		t.Fatal("foreign services")
	}
	for _, name := range []string{"api-backend", "webui-frontend"} {
		path := "/api/v1/namespaces/borealis/services/" + name
		orig := services[path]
		delete(services, path)
		if _, err = d.sealedServices(get, &initialControllerPlan{}, owner); err == nil {
			t.Fatal("missing", name)
		}
		services[path] = orig
	}
	spec := clusterSSHStorageMap(clusterSSHStorageMap(clusterSSHStorageMap(d.Deployments["api-backend"], "spec"), "template"), "spec")
	delete(spec, "volumes")
	if d.setupBindings() {
		t.Fatal("absent trust mounts")
	}
}

func TestPostSealProofBoundary(t *testing.T) {
	root := t.TempDir()
	ctx := t.Context()
	host := custodyFixture(t, root)
	advance := func(actor initialActor) {
		t.Helper()
		if err := reconcileInitial(ctx, actor, host, time.Now); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range initialOrder {
		if step == bootstrapSeal {
			break
		}
		if step == bootstrapSeedSQL {
			advance(installer)
			custodySignal(t, root, "migration")
		}
		advance(installer)
	}
	custodySignal(t, root, "started")
	advance(installer)
	read := func() cb.InitialReceipt {
		got, err := cb.InspectInitialReceipt(ctx, host.Path)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	p := read()
	now := time.Now()
	digest := func(s string) string { return "sha256:" + strings.Repeat(s, 64) }
	s := cb.FirstHostSample{Node: cb.K3sJoinedNodeIdentity{MachineID: host.Intent.Seed.MachineID, Hostname: "first"}, Intent: host.Intent, Ubuntu: "24.04", Signal: "ubuntu-24.04", Sequence: p.Sequence,
		ClusterCA: p.Identity.ClusterCADigest, VoterID: p.Identity.VoterID, KubeUID: p.Binding.KubeSystemUID, NodeUID: p.Identity.NodeUID,
		Archive: cb.InitialPostgresArchive{Reference: cb.PostgresImageRepository + "@" + digest("1"), ManifestDigest: digest("2"), ConfigDigest: digest("3"), ArchiveSHA256: strings.Repeat("a", 64), ArchiveBytes: 100}}
	c := cb.PostSealCall{Sample: s, Peer: strings.Repeat("a", 64), Caller: cb.InitialCaller{Job: newClusterUUID(), Pod: newClusterUUID()},
		Request: cb.InitialRequest{Action: cb.ObserveInitial, Nonce: newClusterUUID(), Binding: digest("c"), Node: "first", Deployment: p.ControllerUID,
			Holder: "borealis-cluster-controller-first-pod", ControllerPod: newClusterUUID(), Container: strings.Repeat("d", 64), Expires: now.Add(15 * time.Second).UnixMilli()}}
	if !c.Matches(p, now) || c.Matches(p, now.Add(15*time.Second)) {
		t.Fatal("passive proof", p.NativeStage())
	}
	for _, alter := range []func(*cb.PostSealCall){
		func(x *cb.PostSealCall) { x.Sample.ClusterCA = digest("f") },
		func(x *cb.PostSealCall) { x.Sample.VoterID++ },
		func(x *cb.PostSealCall) { x.Sample.NodeUID = newClusterUUID() },
		func(x *cb.PostSealCall) { x.Request.Action = cb.CompleteInitial },
		func(x *cb.PostSealCall) { x.Request.Deployment = newClusterUUID() },
		func(x *cb.PostSealCall) { x.Caller.Job = x.Request.ControllerPod },
		func(x *cb.PostSealCall) { x.Sample.Node.MachineID = "foreign" },
		func(x *cb.PostSealCall) { x.Sample.Signal = "unverified" },
	} {
		wrong := c
		alter(&wrong)
		if wrong.Matches(p, now) {
			t.Fatal("accepted foreign proof")
		}
	}
	c.Request.Action = cb.ClaimInitial
	if !c.Matches(p, now) {
		t.Fatal("conditional claim unavailable")
	}
	advance(controller)
	claimed := read()
	if c.Matches(claimed, now) {
		t.Fatal("stale claim")
	}
	c.Sample.Sequence = claimed.Sequence
	if c.Matches(claimed, now) {
		t.Fatal("repeated claim")
	}
	c.Request.Action = cb.CompleteInitial
	if !c.Matches(claimed, now) {
		t.Fatal("claimed controller could not continue")
	}
}

func TestPostSealInitializerQuiescence(t *testing.T) {
	type obj = map[string]any
	metadata := func(suffix string) obj {
		return obj{"resourceVersion": "23", "uid": newClusterUUID(), "name": "borealis-initial-db-test" + suffix, "namespace": "borealis"}
	}
	complete := obj{"status": "True", "type": "Complete"}
	js := obj{"conditions": []any{complete}}
	term := obj{"terminated": obj{"exitCode": json.Number("0"), "finishedAt": "2026-01-01T00:00:00Z"}}
	ps := obj{"phase": "Succeeded", "containerStatuses": []any{obj{"name": "db", "ready": false, "state": term}}}
	jobs := obj{"kind": "JobList", "apiVersion": "batch/v1", "metadata": obj{}, "items": []any{obj{"metadata": metadata(""), "status": js}}}
	pods := obj{"kind": "PodList", "apiVersion": "v1", "metadata": obj{}, "items": []any{obj{"metadata": metadata("-pod"), "spec": obj{"containers": []any{obj{"name": "db"}}}, "status": ps}}}
	get := func(path string) (obj, error) {
		switch path {
		case initialJobPath + "?" + sealedInitializerQuery:
			return jobs, nil
		case "/api/v1/namespaces/borealis/pods?" + sealedInitializerQuery:
			return pods, nil
		default:
			t.Fatalf("unexpected inventory request %q", path)
			return nil, errInitialNative
		}
	}
	if err := sealedInitializerIdle(get); err != nil {
		t.Fatal("retained terminal history", err)
	}
	for _, tc := range []struct {
		m obj
		k string
		v any
	}{
		{js, "active", 1}, {js, "terminating", 1}, {js, "conditions", []any{complete, obj{"type": "Failed", "status": "True"}}},
		{ps, "phase", "Running"}, {ps, "containerStatuses", []any{}}, {pods, "metadata", obj{"continue": "more"}},
	} {
		saved, exists := tc.m[tc.k]
		tc.m[tc.k] = tc.v
		if err := sealedInitializerIdle(get); err == nil {
			t.Fatalf("trusted unsettled %s", tc.k)
		}
		if exists {
			tc.m[tc.k] = saved
		} else {
			delete(tc.m, tc.k)
		}
	}
}
