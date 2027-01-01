package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

func TestInitialProjectionAfterLostReply(t *testing.T) {
	ctx := context.Background()
	intent := custodyFixture(t, t.TempDir()).Intent
	intent.Release = "2026.12.1-rc.13"
	o := unseededFixture(intent.Seed)
	o.SQL, o.SQLSeed, o.SQLDatabaseUID = observationPresent, intent.Seed, o.Receipt.DatabaseUID
	o.Live.PositiveVacancy = false
	var current map[string]any
	var writes int
	kube := &kubernetesAPIClient{baseURL: "https://kubernetes.invalid", httpClient: &http.Client{Transport: bootstrapRoundTripper(func(r *http.Request) (*http.Response, error) {
		code := 200
		var body any = current
		switch {
		case r.Method == http.MethodGet && r.URL.Path == expansionProjection:
			if current == nil {
				code = 404
				body = map[string]any{"apiVersion": "v1", "kind": "Status", "status": "Failure", "reason": "NotFound", "code": 404, "details": map[string]string{"name": "borealis", "kind": "borealisclusters", "group": "engine.borealis.io"}}
			}
		case r.Method == http.MethodPost && r.URL.Path == strings.TrimSuffix(expansionProjection, "/borealis"):
			writes++
			if current != nil || json.NewDecoder(r.Body).Decode(&current) != nil {
				t.Fatal("duplicate create")
			}
			meta := clusterSSHStorageMap(current, "metadata")
			meta["resourceVersion"], meta["uid"] = "103", newClusterUUID()
			return nil, io.ErrUnexpectedEOF
		default:
			t.Fatal(r.Method, r.URL.Path)
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(expansionWire(body)))}, nil
	})}}
	plan := initialNativePlan{kube: kube, clusterDigest: intent.ManifestDigest}
	if err := plan.observeInitialProjection(ctx, intent, &o); err != nil || o.Projection.Read != observationAbsent {
		t.Fatal(err)
	}
	create := func() error {
		return plan.createInitialProjection(ctx, intent, initialRead{Actor: installer, Bootstrap: o}, func(context.Context) error { return nil })
	}
	if err := create(); !errors.Is(err, clusterbootstrap.ErrMutationUnknown) {
		t.Fatal("not uncertain", err)
	}
	o.Projection = bootstrapObject{}
	if err := plan.observeInitialProjection(ctx, intent, &o); err != nil || nextBootstrapStep(o).Action != bootstrapRecordCR {
		t.Fatal("readback", err)
	}
	if err := create(); err == nil || writes != 1 {
		t.Fatal("recreated after acknowledgement loss")
	}
	clusterSSHStorageMap(current, "metadata")["resourceVersion"] = "105"
	if err := plan.observeInitialProjection(ctx, intent, &o); err != nil {
		t.Fatal("unrelated metadata", err)
	}
	clusterSSHStorageMap(current, "spec")["clusterVIP"] = "10.0.0.9"
	if err := plan.observeInitialProjection(ctx, intent, &o); err == nil {
		t.Fatal("unexpected VIP")
	}
}

func TestInitialProtectedProjection(t *testing.T) {
	for _, mode := range []string{"direct", "retained VIP", "effect changed", "withdraw VIP", "closed", "replaced", "denied", "expires", "wrong holder"} {
		t.Run(mode, func(t *testing.T) {
			s := newExpansionTrial()
			state := topologyFixture(1, time.Now()).State
			state.ClusterID, state.Status, state.BaselineRelease = s.origin.Installation, "Healthy", "2026.12.1-rc.13"
			state.Config = map[string]any{"expansion_drain": expansionWire(s.origin)}
			if mode == "retained VIP" || mode == "withdraw VIP" {
				state.EdgeVIP, state.ControlPlaneVIP = "10.0.0.99", "10.0.0.99"
			}
			spec, _, err := projectClusterResource(state, true)
			if err != nil {
				t.Fatal(err)
			}
			s.cr["spec"] = spec
			if mode == "withdraw VIP" {
				state.EdgeVIP, state.ControlPlaneVIP = "", ""
			}
			if mode == "closed" {
				clusterSSHStorageMap(clusterSSHStorageMap(s.cr, "metadata"), "annotations")[expansionClosureKey] = expansionWire(s.origin.transition(trialOperation, true))
			}
			if mode == "replaced" {
				clusterSSHStorageMap(s.cr, "metadata")["uid"] = newClusterUUID()
			}
			w := &expansionWriter{origin: s.origin, runtime: &expansionRuntime{}}
			g := expansionGrant{fence: s.origin, owner: operationOwner{Holder: "original", Generation: 2}}
			w.runtime.latest.Store(&expansionSample{size: 1, grant: g, until: time.Now().Add(time.Minute)})
			writes := 0
			kube := &kubernetesAPIClient{baseURL: "https://kubernetes.invalid", httpClient: &http.Client{Transport: bootstrapRoundTripper(func(req *http.Request) (*http.Response, error) {
				code := 200
				switch {
				case req.Method == "GET" && req.URL.Path == expansionProjection:
					if mode == "expires" {
						w.runtime.revoke()
					}
					if mode == "denied" {
						code = 403
					}
				case req.Method == "PATCH" && req.URL.Path == expansionProjection+"/status":
					var patch map[string]any
					if json.NewDecoder(req.Body).Decode(&patch) != nil || len(patch) != 2 || patch["status"] == nil || len(nestedMap(patch, "metadata")) != 2 ||
						strings.Contains(expansionWire(patch), "expansion_drain") || !sourceJSONEqual(nestedMap(patch, "metadata"), map[string]any{"uid": s.origin.Projection, "resourceVersion": "cr-2"}) {
						t.Fatal("unsafe patch")
					}
					mergeTrialPatch(s.cr, patch)
					if mode == "effect changed" {
						clusterSSHStorageMap(clusterSSHStorageMap(s.cr, "metadata"), "annotations")[expansionReceiptKey] = "conflicting stamp"
					}
					clusterSSHStorageMap(s.cr, "metadata")["resourceVersion"] = "cr-3"
					writes++
				default:
					t.Fatal("unexpected effect", req.Method, req.URL.Path)
				}
				return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(expansionWire(s.cr)))}, nil
			})}}
			r := kubernetesClusterStepRunner{controllerHolder: g.owner.Holder, kube: kube, namespace: "borealis", protected: w}
			if mode == "wrong holder" {
				r.controllerHolder = "other"
			}
			err = r.reconcileClusterResource(context.Background(), state, 100)
			if mode == "direct" || mode == "retained VIP" {
				if err != nil || writes != 1 || r.reconcileClusterResource(context.Background(), state, 101) != nil || writes != 1 ||
					expansionAnnotation(s.cr, expansionClosureKey) != expansionWire(s.origin) || state.Config["expansion_drain"] == nil {
					t.Fatal("status", err, writes)
				}
			} else if mode == "effect changed" {
				if _, grantErr := w.currentRuntimeGrant(); err == nil || writes != 1 || grantErr == nil {
					t.Fatal("status reply changed custody without revoking the sample", err, writes, grantErr)
				}
			} else if err == nil || writes != 0 {
				t.Fatal("stale projection", err, writes)
			}
		})
	}
}

func exerciseInitialHostMedia(t *testing.T, ctx context.Context, host initialCustody, plan initialNativePlan, root string, doc map[string]any) {
	t.Helper()
	in := clusterSSHStorageMap(doc, "postgres")
	archive := clusterbootstrap.InitialPostgresArchive{Reference: plan.postgresIndex, ManifestDigest: clusterSSHStorageText(in, "amd64"),
		ConfigDigest: clusterSSHStorageText(in, "config"), ArchiveSHA256: strings.Repeat("a", 64), ArchiveBytes: 7}
	starts, reads := 0, 0
	media := initialHostMedia{intent: host.Intent, archive: archive, scratch: root,
		start: func(ctx context.Context, config string, check func(context.Context) error) error {
			starts++
			if config != "cluster-init: true\n" {
				t.Fatal("not first embedded voter")
			}
			return host.Apply(ctx, initialServer, initialRead{}, check)
		},
		open: func(context.Context) (*os.File, error) { reads++; return nil, os.ErrNotExist },
		prepare: func(context.Context, *clusterbootstrap.PostgresImage, clusterbootstrap.PostgresImageDemand, func(context.Context) error) error {
			t.Fatal("unverified import")
			return nil
		},
		consumed: func(context.Context) (clusterbootstrap.ExternalImageProof, error) {
			return clusterbootstrap.ExternalImageProof{}, nil
		},
	}
	for i := range 3 {
		if err := reconcileProtectedFirstBoot(ctx, host, media, plan); err != nil {
			t.Fatal("embedded boot", i, err)
		}
	}
	if starts != 1 || reads != 0 {
		t.Fatal("unexpected dependency replay", starts, reads)
	}
	bad := media
	bad.archive.Reference = clusterbootstrap.PostgresImageRepository + "@sha256:" + strings.Repeat("b", 64)
	if err := reconcileProtectedFirstBoot(ctx, host, bad, plan); err == nil || reads != 0 {
		t.Fatal("foreign reference")
	}
	if err := reconcileProtectedFirstBoot(ctx, host, media, plan); !errors.Is(err, clusterbootstrap.ErrImageArchive) || reads != 1 {
		t.Fatal("archive absence", err)
	}
}

func TestInitialProtectedControllerStartup(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	const release = "2026.12.1-rc.13"
	c := custodyFixtureForRelease(t, dir, release)
	for _, step := range initialOrder {
		if step == bootstrapSeal {
			break
		}
		if step == bootstrapSeedSQL {
			custodySignal(t, dir, "migration")
		}
		if err := reconcileInitial(ctx, installer, c, c.Clock); err != nil {
			t.Fatal(step, err)
		}
	}
	e := topologyFixture(1, time.Now())
	f := expansionFence{Installation: e.Seed.ClusterID, Operation: e.Seed.OperationID, Epoch: 1, System: 1<<63 + 37,
		Database: "50000000-0000-4000-8000-000000000000", Projection: "60000000-0000-4000-8000-000000000000"}
	w := expansionWriter{origin: f, runtime: &expansionRuntime{}, observe: func(context.Context, *sql.Tx) (expansionObservation, error) {
		t.Fatal("unbound SQL")
		return expansionObservation{}, nil
	}}
	plan := initialControllerPlan{member: e.Enrolled[0], manifestDigest: c.Intent.ManifestDigest, deploymentUID: "70000000-0000-4000-8000-000000000000", podUID: newClusterUUID(),
		apiServiceUID: newClusterUUID(), webServiceUID: newClusterUUID(), workerWindow: 60, images: map[string]string{},
		probes: func(context.Context, topologyMember) (map[string]any, error) {
			t.Fatal("premature probe")
			return nil, nil
		}}
	plan.member.UID, plan.member.VoterID = "80000000-0000-4000-8000-000000000000", 1<<63+47
	for _, role := range permanentRoles {
		plan.images[role] = "borealis-engine/" + role + "@sha256:" + strings.Repeat("3", 64)
	}
	h := protectedFirstBootHost{custody: *c, controller: plan, clusterDigest: plan.manifestDigest,
		runtime: func(context.Context, bool) (topologyEvidence, []expansionMember, error) {
			t.Fatal("premature topology")
			return e, nil, nil
		}}
	h.custody.Workload = nil
	if _, err := h.startup(&w); err == nil {
		t.Fatal("no approved executor")
	}
	exe := clusterbootstrap.InitialWorkloadExecutor{
		Resolve: func(context.Context, clusterbootstrap.InitialWorkload) (clusterbootstrap.InitialRecipe, error) {
			t.Fatal("unbound recipe")
			return clusterbootstrap.InitialRecipe{}, nil
		},
		Observe: func(context.Context, clusterbootstrap.InitialRecipe) (bool, string, error) {
			t.Fatal("unbound observe")
			return false, "", nil
		},
		Submit: func(context.Context, clusterbootstrap.InitialWorkload, string) (string, error) {
			t.Fatal("unbound mutation")
			return "", nil
		},
	}
	if err := h.bindExecutor(exe); err != nil {
		t.Fatal(err)
	}
	if err := h.bindExecutor(exe); err == nil {
		t.Fatal("replaced executor")
	}
	other := clusterbootstrap.InitialWorkload{Cluster: f.Installation, Operation: f.Operation, Attempt: 1, Holder: "controller", Generation: e.Seed.Generation,
		NodeID: e.Seed.OriginalNodeID, Node: plan.member.Name, KubeSystemUID: newClusterUUID(), DatabaseUID: f.Database, ProjectionUID: f.Projection,
		ControllerUID: newClusterUUID(), Revision: e.Seed.SourceSHA, ReleaseDigest: plan.manifestDigest, Role: "api-backend"}
	if other.Validate() != nil || h.create(ctx, other, func(context.Context) error { return nil }) == nil {
		t.Fatal("foreign controller")
	}
	kube := &kubernetesAPIClient{httpClient: &http.Client{Transport: bootstrapRoundTripper(func(*http.Request) (*http.Response, error) {
		t.Fatal("network access before handoff")
		return nil, errBootstrapPassive
	})}}
	p := privateControllerPlan{host: h, evidence: protectedExpansionEvidence{gate: func(context.Context, *sql.Tx) (expansionGate, error) {
		t.Fatal("admission before handoff")
		return expansionGate{}, errBootstrapPassive
	}}}
	t.Setenv("BOREALIS_ENGINE_POD_NAME", "controller-1")
	t.Setenv("BOREALIS_CLUSTER_CONTROLLER_ID", "controller-1")
	t.Setenv("BOREALIS_ENGINE_POD_UID", plan.podUID)
	t.Setenv("BOREALIS_ENGINE_NODE_NAME", plan.member.Name)
	t.Setenv("BOREALIS_INSTALLATION_ID", f.Installation)
	t.Setenv("BOREALIS_ENGINE_SOURCE_SHA", other.Revision)
	t.Setenv("BOREALIS_CLUSTER_ACTION_IMAGE", plan.images["api-backend"])
	start, bound, err := p.compose(ctx, kube)
	if err != nil || bound.origin != f || start.kube == nil || start.kube == kube || start.kube.httpClient != kube.httpClient || bound.selectProof == nil {
		t.Fatal("verified native composition", err)
	}
	for _, alter := range []func(*privateControllerPlan){
		func(p *privateControllerPlan) { p.host.controller.member.UID = newClusterUUID() },
		func(p *privateControllerPlan) { p.host.controller.member.VoterID++ },
		func(p *privateControllerPlan) { p.host.controller.deploymentUID = newClusterUUID() },
		func(p *privateControllerPlan) { p.host.controller.podUID = newClusterUUID() },
		func(p *privateControllerPlan) { p.evidence.gate = nil },
	} {
		bad := p
		alter(&bad)
		if _, _, err := bad.compose(ctx, kube); err == nil {
			t.Fatal("untrusted controller")
		}
	}
	cfg := gatewayConfig{DatabaseURL: "postgres://test@localhost:1/unused", protected: bound}
	store, closeStore, err := start.openStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer closeStore()
	lease := &passiveLease{}
	cc := &clusterController{startup: start, store: store.(*postgresOperatorStore), holder: "controller", now: time.Now, leaseTransport: lease}
	if start.pendingDB == cc.store.db || start.pendingDB.Stats().MaxOpenConnections != 1 {
		t.Fatal("unrestricted lease pool")
	}
	_, eligible := start.leaseRoute(ctx)
	if err := cc.runOnce(ctx); err != nil || eligible || start.serving(ctx) || lease.calls.Load() != 0 || start.pendingDB.Stats().OpenConnections != 0 {
		t.Fatal("pre-seal effect", err)
	}
	a := newGoAegisService(start.pendingDB, nil)
	auth := &authService{store: &postgresOperatorStore{db: start.pendingDB}, aegis: a, bootstrapGate: &goBootstrapGate{store: &postgresOperatorStore{db: start.pendingDB}, aegis: a}}
	api, err := h.restrictedSetup(auth)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/bootstrap/state", "/api/devices", "/ready"} {
		out := httptest.NewRecorder()
		api.ServeHTTP(out, httptest.NewRequest("GET", path, nil))
		if out.Code != 503 || start.pendingDB.Stats().OpenConnections != 0 {
			t.Fatal("pre-claim API exposure")
		}
	}
	custodySignal(t, dir, "started")
	if err := reconcileInitial(ctx, installer, c, c.Clock); err != nil {
		t.Fatal(err)
	}
	if got, err := start.stage(ctx); err != nil || got != (controllerStage{sealed: true}) {
		t.Fatal(got, err)
	}
	foreign := w
	foreign.origin.System++
	wrong, err := h.startup(&foreign)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wrong.stage(ctx); err == nil {
		t.Fatal("foreign database authority")
	}
	if err := cc.runOnce(ctx); err == nil || start.serving(ctx) || lease.calls.Load() != 0 {
		t.Fatal("missing controller transport")
	}
	if err := runProtectedInitialController(ctx, gatewayConfig{}, kube); err == nil {
		t.Fatal("missing runtime guard")
	}
	if err := runProtectedInitialSetup(ctx, cfg, h, nil); err == nil {
		t.Fatal("no setup authority")
	}
}

func TestInitialMountedIdentity(t *testing.T) {
	root := t.TempDir()
	t.Setenv("BOREALIS_WIREGUARD_KEY_ROOT", root)
	key, err := generateWireGuardKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	b := initialWireGuardBinding{Read: observationPresent, UID: newClusterUUID(), PublicDigest: initialWireGuardDigest(key)}
	if initialWireGuardMounted(b) {
		t.Fatal("missing projection")
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatal("created local shadow")
	}
	for name, value := range map[string]string{"server_private.key": key.Private, "server_public.key": key.Public} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(value+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if !initialWireGuardMounted(b) {
		t.Fatal("projected keys")
	}
	b.PublicDigest = "sha256:" + strings.Repeat("1", 64)
	if initialWireGuardMounted(b) {
		t.Fatal("wrong deployment")
	}
}

func TestInitialDirectEdge(t *testing.T) {
	const env = `{"name":"BOREALIS_INSTALLATION_ID","value":"10000000-0000-4000-8000-000000000000"},{"name":"BOREALIS_CLUSTER_EDGE_VIP","value":""},{"name":"BOREALIS_ENGINE_DIRECT_EDGE_IP","value":"10.0.0.1"}`
	validate := func(items string) bool {
		raw := `{"spec":{"template":{"spec":{"containers":[{"env":[` + items + `]}]}}}}`
		return initialDirectEdge([]byte(raw), testSeed().ClusterID, "10.0.0.1")
	}
	if !validate(env) {
		t.Fatal("valid direct edge")
	}
	for _, bad := range []string{strings.Replace(env, "10.0.0.1", "10.0.0.2", 1), strings.Replace(env, "10000000-", "20000000-", 1),
		strings.Replace(env, `"value":""`, `"value":"10.0.0.3"`, 1), env + "," + env, strings.Replace(env, "EDGE_VIP", "OLD_VIP", 1),
		strings.Replace(env, `"value":""`, `"value":"","valueFrom":{"secretKeyRef":{}}`, 1)} {
		if validate(bad) {
			t.Fatal("stale, redirected or ambiguous first edge")
		}
	}
}
