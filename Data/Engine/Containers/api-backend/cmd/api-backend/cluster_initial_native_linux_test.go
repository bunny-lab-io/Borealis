package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Keep the wire protocol, key derivation, voter, storage and journal real.
// Only the external native commands, API server and operator are replaced.
func TestInitialNativeCreateAndRecover(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	host := custodyFixture(t, root)
	f := newSSHStorageFixture(t, false)
	m := f.a.Source.Members[0]
	host.Intent.Seed.MachineID = m.MachineID
	host.Intent.Release = "2026.12.1-rc.13"
	source := host.Read
	host.Read = func(ctx context.Context, actor initialActor) (initialRead, initialIdentity, error) {
		r, id, err := source(ctx, actor)
		id.Intent = host.Intent
		r.WireGuard = initialWireGuardBinding{}
		if r.Server == observationAbsent {
			r.Bootstrap.Origin = verifiedFresh(id.Intent.Seed)
		} else {
			id.NodeUID = ""
			id.VoterID = 0
		}
		return r, id, err
	}
	host.Signal = func(context.Context) (initialSignalProfile, error) {
		p := initialSignalFixture("40000000-0000-4000-8000-000000000000")
		p.MachineID = m.MachineID
		return p, nil
	}
	oldResolve := host.Resolve
	unsettled := false
	host.Resolve = func(ctx context.Context, a bootstrapAction, r initialRead) (observedResource, error) {
		if unsettled {
			return observationUnknown, nil
		}
		switch a {
		case initialWireGuard:
			return r.WireGuard.Read, nil
		case bootstrapCreateDB:
			return r.Bootstrap.Database.Read, nil
		}
		return oldResolve(ctx, a, r)
	}
	pair, err := generateWireGuardKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	original := pair
	// The same typed Cluster document as the authenticated renderer. The
	// storage fixture supplies the CNPG-managed Pod, PVC, PV and volume.
	pin, err := os.ReadFile("../../../../K3s/cluster/initial-images.json")
	if err != nil {
		t.Fatal(err)
	}
	media, err := decodeClusterSSHStorageObject(pin)
	if err != nil {
		t.Fatal(err)
	}
	operand := clusterSSHStorageText(clusterSSHStorageMap(media, "postgres"), "image")
	doc := f.objects[clusterSSHStoragePostgresPath]
	databaseUID := clusterSSHStorageMap(doc, "metadata")["uid"]
	delete(f.objects, clusterSSHStoragePostgresPath)
	delete(doc, "status")
	doc["metadata"] = map[string]any{"name": "borealis-postgres", "namespace": "borealis", "labels": map[string]any{"app.kubernetes.io/part-of": "borealis"}}
	spec := clusterSSHStorageMap(doc, "spec")
	spec["failoverDelay"], spec["enableSuperuserAccess"], spec["imageName"] = 10, false, operand
	spec["bootstrap"] = map[string]any{"initdb": map[string]any{"database": "borealis", "owner": "borealis"}}
	spec["managed"] = map[string]any{"roles": []any{map[string]any{"name": "borealis", "ensure": "present", "login": true, "inherit": true, "inRoles": []string{"pg_read_all_stats"}}}}
	spec["postgresql"] = map[string]any{"parameters": map[string]string{"synchronous_commit": "on"}}
	spec["backup"] = map[string]any{"volumeSnapshot": map[string]string{"className": "borealis-longhorn-snapshot", "snapshotOwnerReference": "backup"}}
	spec["affinity"] = map[string]any{"enablePodAntiAffinity": true, "nodeSelector": map[string]string{"borealis.io/engine-node": "true"}}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	ns := sshStorageObject("v1", "Namespace", "", "kube-system")
	clusterSSHStorageMap(ns, "metadata")["uid"] = "40000000-0000-4000-8000-000000000000"
	f.objects["/api/v1/namespaces/kube-system"] = ns
	node := sshSourceKubernetesFixture(m)
	node["apiVersion"], node["kind"] = "v1", "Node"
	clusterSSHStorageMap(node, "metadata")["labels"] = map[string]string{"borealis.io/engine-node": "true", "borealis.io/application-state": "active", "borealis.io/control-plane-eligible": "true", "borealis.io/postgres-primary-eligible": "true", "borealis.io/scheduler-eligible": "true", "borealis.io/edge-eligible": "true"}
	info := clusterSSHStorageMap(clusterSSHStorageMap(node, "status"), "nodeInfo")
	info["architecture"], info["operatingSystem"], info["kubeletVersion"] = "amd64", "linux", clusterbootstrap.K3sPins().Version
	f.objects["/api/v1/nodes/"+m.Name] = node
	member := m.Name + "-abc12345"
	observation := fmt.Sprintf(`{"members":[{"ID":18446744073709551615,"name":"%s","peerURLs":["https://%s:2380"],"clientURLs":["https://%s:2379"]}]}`, member, m.Address, m.Address)
	tag, index, _ := strings.Cut(operand, "@")
	plan := initialNativePlan{operand: operand, postgresIndex: clusterSSHPostgresRepository + "@" + index, cluster: raw, clusterDigest: fmt.Sprintf("sha256:%x", sha256.Sum256(raw)), manifestDigest: host.Intent.ManifestDigest,
		osVersion: "Ubuntu 26.04", selectedKeys: func(context.Context) (vpnClientKeys, error) { return pair, nil },
		voter: func(context.Context) (clusterbootstrap.K3sJoinedNodeIdentity, string, []byte, error) {
			return clusterbootstrap.K3sJoinedNodeIdentity{Hostname: m.Name, MachineID: m.MachineID, BootID: m.BootID, Address: m.Address, K3sVersion: clusterbootstrap.K3sPins().Version}, member, []byte(observation), nil
		}}
	// Even a consistently rehashed local recipe cannot replace the pinned
	// index with an AMD64 child, a config hash or an unversioned operand.
	for _, invalid := range []string{
		plan.postgresIndex, tag,
		tag + "@" + clusterSSHStorageText(clusterSSHStorageMap(media, "postgres"), "amd64"),
		tag + "@" + clusterSSHStorageText(clusterSSHStorageMap(media, "postgres"), "config"),
	} {
		altered := plan
		altered.operand = invalid
		altered.cluster = []byte(strings.Replace(string(raw), operand, invalid, 1))
		altered.clusterDigest = fmt.Sprintf("sha256:%x", sha256.Sum256(altered.cluster))
		if _, err := altered.recipe(); !errors.Is(err, errInitialNative) {
			t.Fatal("incompatible admission or archive identity", invalid)
		}
	}
	secretPath := initialSecretPrefix + initialWireGuardName
	posts := 0
	deny := false
	plan.kube = &kubernetesAPIClient{baseURL: "https://kubernetes.invalid", httpClient: &http.Client{Transport: bootstrapRoundTripper(func(req *http.Request) (*http.Response, error) {
		path := req.URL.RequestURI()
		respond := func(status int, data any) (*http.Response, error) {
			wire, err := json.Marshal(data)
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(wire)))}, err
		}
		switch req.Method {
		case "GET":
			if path == secretPath && deny {
				return respond(403, pair.Private)
			}
			if current, ok := f.objects[path]; ok {
				return respond(200, current)
			}
			name, kind, group := initialWireGuardName, "secrets", ""
			if path == clusterSSHStoragePostgresPath {
				name, kind, group = "borealis-postgres", "clusters", "postgresql.cnpg.io"
			} else if path == initialAppPath {
				if req.Header.Get("Accept") != "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1" {
					t.Fatal("full credential request")
				}
				name = initialAppSecret
			} else if path == expansionProjection {
				name, kind, group = "borealis", "borealisclusters", "engine.borealis.io"
			} else if path != secretPath {
				t.Fatal("unexpected read", path)
			}
			return respond(404, map[string]any{"apiVersion": "v1", "kind": "Status", "status": "Failure", "reason": "NotFound", "code": 404, "details": map[string]string{"name": name, "kind": kind, "group": group}})
		case "POST":
			var created map[string]any
			if json.NewDecoder(req.Body).Decode(&created) != nil {
				t.Fatal("create body")
			}
			meta := clusterSSHStorageMap(created, "metadata")
			target := path + "/" + clusterSSHStorageText(meta, "name")
			if f.objects[target] != nil || meta["namespace"] != "borealis" || target != secretPath && target != clusterSSHStoragePostgresPath {
				t.Fatal("unexpected write", target)
			}
			meta["uid"], meta["resourceVersion"] = newClusterUUID(), "513"
			if target == clusterSSHStoragePostgresPath {
				meta["uid"] = databaseUID
			}
			f.objects[target] = created
			posts++
			return respond(500, pair.Private) // result lost after effect
		default:
			t.Fatal("unauthorized verb")
		}
		return nil, errors.New("unexpected request")
	})}}
	run := func() error {
		b, err := protectedInitialInstaller(*host, plan)
		if err != nil {
			return err
		}
		return reconcileInitial(ctx, installer, b, time.Now)
	}
	for _, mutate := range []func(*initialNativePlan){
		func(p *initialNativePlan) { p.operand = strings.Split(p.operand, "@")[0] },
		func(p *initialNativePlan) { p.clusterDigest = "" },
		func(p *initialNativePlan) { p.manifestDigest = "" },
		func(p *initialNativePlan) { p.cluster = append([]byte(" "), p.cluster...) },
	} {
		bad := plan
		mutate(&bad)
		if _, err := protectedInitialInstaller(*host, bad); err == nil {
			t.Fatal("invalid bootstrap recipe")
		}
	}
	exerciseInitialHostMedia(t, ctx, *host, plan, root, media)
	// Dependency installation is an external effect in the disk fixture.
	if err := run(); err != nil {
		t.Fatal("dependency receipt", err)
	}
	deny = true
	if err := run(); !errors.Is(err, errInitialNative) || strings.Contains(err.Error(), pair.Private) || posts != 0 {
		t.Fatal("denied Secret read")
	}
	deny = false
	if err := run(); !errors.Is(err, clusterbootstrap.ErrMutationUnknown) || strings.Contains(err.Error(), pair.Private) || posts != 1 {
		t.Fatal("first key submission", err, posts)
	}
	secret := f.objects[secretPath]
	expected := initialWireGuardDigest(original)
	if b, ok := observeInitialWireGuard(secret, plan.owner(host.Intent, clusterSSHStorageMap(ns, "metadata")["uid"].(string)), expected); !ok || !initialWireGuardProjected(b, []byte(pair.Private+"\n"), []byte(pair.Public+"\n")) {
		t.Fatal("projected identity")
	}
	pair, err = generateWireGuardKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	if err := run(); err == nil || posts != 1 {
		t.Fatal("unverified replacement")
	}
	pair = original
	unsettled = true
	if err := run(); !errors.Is(err, clusterbootstrap.ErrMutationUnknown) || posts != 1 {
		t.Fatal("unsettled request advanced", err)
	}
	unsettled = false
	f.objects[initialAppPath] = sshStorageObject("meta.k8s.io/v1", "PartialObjectMetadata", "borealis", initialAppSecret)
	if err := run(); !errors.Is(err, errInitialNative) || posts != 1 {
		t.Fatal("foreign namesake permitted CNPG creation", err, posts)
	}
	delete(f.objects, initialAppPath)
	if err := run(); !errors.Is(err, clusterbootstrap.ErrMutationUnknown) || posts != 2 {
		t.Fatal("first database submission", err, posts)
	}
	data := clusterSSHStorageMap(secret, "data")
	key := data["server_private.key"]
	wrong, err := generateWireGuardKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	data["server_private.key"] = base64.StdEncoding.EncodeToString([]byte(wrong.Private + "\n"))
	if err := run(); !errors.Is(err, errInitialNative) {
		t.Fatal("different private key accepted", err)
	}
	data["server_private.key"] = key
	prior := clusterSSHStorageMap(secret, "metadata")["uid"]
	clusterSSHStorageMap(secret, "metadata")["uid"] = newClusterUUID()
	if err := run(); !errors.Is(err, clusterbootstrap.ErrSessionAuthority) {
		t.Fatal("replacement Secret adopted", err)
	}
	clusterSSHStorageMap(secret, "metadata")["uid"] = prior
	postgres := f.objects[clusterSSHStoragePostgresPath]
	requested := clusterSSHStorageMap(postgres, "spec")
	requested["instances"] = 2
	if err := run(); !errors.Is(err, errInitialNative) {
		t.Fatal("incompatible initial sizing", err)
	}
	requested["instances"] = 1
	initdb := clusterSSHStorageMap(clusterSSHStorageMap(requested, "bootstrap"), "initdb")
	initdb["secret"] = map[string]any{"name": initialAppSecret}
	if err := run(); !errors.Is(err, errInitialNative) {
		t.Fatal("user-provided source accepted", err)
	}
	delete(initdb, "secret")
	role := clusterSSHStorageMap(requested, "managed")["roles"].([]any)[0].(map[string]any)
	role["superuser"] = true
	if err := run(); !errors.Is(err, errInitialNative) {
		t.Fatal("elevated role accepted", err)
	}
	delete(role, "superuser")
	clusterSSHStorageMap(postgres, "metadata")["resourceVersion"] = "999"
	if err := run(); err != nil || posts != 2 {
		t.Fatal("lost acknowledgement reconciliation", err)
	}
	if err := run(); err != nil || posts != 2 {
		t.Fatal("blind database replay", err)
	}
	records, err := filepath.Glob(filepath.Join(host.Path, "initial-*.json"))
	if err != nil || len(records) != 7 {
		t.Fatal("receipt count", len(records), err)
	}
	for _, name := range records {
		data, err := os.ReadFile(name)
		if err != nil || strings.Contains(string(data), pair.Private) || strings.Contains(string(data), pair.Public) ||
			strings.Contains(string(data), base64.StdEncoding.EncodeToString([]byte(pair.Private+"\n"))) {
			t.Fatal("unsafe receipt")
		}
	}
	// The same live objects now satisfy the one-instance storage observer.
	postgres["status"] = map[string]any{"currentPrimary": "borealis-postgres-1", "targetPrimary": "borealis-postgres-1", "readyInstances": 1, "instances": 1, "systemID": "18446744073709551615"}
	clusterSSHStorageMap(f.pod(0), "spec")["containers"].([]any)[0].(map[string]any)["image"] = operand
	clusterSSHStorageMap(f.pod(0), "status")["containerStatuses"].([]any)[0].(map[string]any)["image"] = operand
	clusterSSHStorageMap(f.pod(0), "status")["containerStatuses"].([]any)[0].(map[string]any)["imageID"] = clusterSSHPostgresRepository + "@" + strings.Split(operand, "@")[1]
	// A retained CNPG initdb job does not compete with the running primary
	// only when every declared container is observed terminated.
	job := sshStorageObject("v1", "Pod", "borealis", "borealis-postgres-1-initdb-12345")
	job["spec"] = map[string]any{"containers": []any{map[string]string{"name": "initdb"}}, "initContainers": []any{map[string]string{"name": "bootstrap-controller"}}}
	ended := func(name string) map[string]any {
		return map[string]any{"name": name, "ready": false, "state": map[string]any{"terminated": map[string]any{"exitCode": 0, "finishedAt": "2026-01-01T00:00:00Z"}}}
	}
	startup := ended("bootstrap-controller")
	job["status"] = map[string]any{"phase": "Succeeded", "containerStatuses": []any{ended("initdb")}, "initContainerStatuses": []any{startup}}
	pods := f.objects[clusterSSHStoragePodsPath]
	pods["items"] = append(pods["items"].([]any), job)
	f.objects[clusterSSHStorageClaimsPath+"/borealis-postgres-1"] = f.claim(1)
	ps := clusterSSHStorageMap(f.pv(1), "spec")
	ps["persistentVolumeReclaimPolicy"] = "Retain"
	ps["nodeAffinity"] = map[string]any{"required": map[string]any{"nodeSelectorTerms": []any{map[string]any{"matchExpressions": []any{map[string]any{"key": "kubernetes.io/hostname", "operator": "In", "values": []string{m.Name}}}}}}}
	live, err := plan.named(ctx, clusterSSHStoragePostgresPath)
	if err != nil {
		t.Fatal(err)
	}
	memberID := topologyMember{NodeID: host.Intent.Seed.OriginalNodeID, Name: m.Name}
	clusterSSHStorageMap(f.pod(0), "status")["podIP"] = "10.62.0.4"
	storage, ip, err := plan.firstPlacement(ctx, live, memberID)
	if err != nil || ip != "10.62.0.4" || storage.SystemID != ^uint64(0) || storage.ClusterUID != databaseUID || storage.ClaimUID != clusterSSHStorageMap(f.claim(1), "metadata")["uid"] {
		t.Fatal("verified storage rejected", err)
	}
	clusterSSHStorageMap(f.pod(0), "status")["podIP"] = "10.62.0.5"
	if seen, ip, err := plan.firstPlacement(ctx, live, memberID); err != nil || seen != storage || ip != "10.62.0.5" {
		t.Fatal("runtime address was not refreshed independently of durable storage")
	}
	if err := run(); err == nil || posts != 2 {
		t.Fatal("missing SQL proof advanced")
	}
	for _, tc := range []struct {
		target  map[string]any
		field   string
		invalid any
	}{
		{startup, "name", "other"},
		{startup, "state", map[string]any{"running": map[string]any{}}},
		{clusterSSHStorageMap(job, "metadata"), "deletionTimestamp", "2026-01-01T00:00:00Z"},
		{clusterSSHStorageMap(job, "status"), "phase", "Pending"},
		{clusterSSHStorageMap(job, "status"), "initContainerStatuses", nil},
		{ps, "persistentVolumeReclaimPolicy", "Delete"},
		{clusterSSHStorageMap(ps, "claimRef"), "uid", newClusterUUID()},
		{clusterSSHStorageMap(f.volume(1), "status"), "currentNodeID", "another"},
		{clusterSSHStorageMap(live, "status"), "systemID", "0"},
		{clusterSSHStorageMap(live, "status"), "targetPrimary", "borealis-postgres-2"},
	} {
		prior := tc.target[tc.field]
		tc.target[tc.field] = tc.invalid
		if _, err := plan.firstStorage(ctx, live, memberID); err == nil {
			t.Fatal("accepted", tc.field)
		}
		tc.target[tc.field] = prior
	}
}

func TestInitialNativeReadCompleteness(t *testing.T) {
	path := initialSecretPrefix + initialWireGuardName
	missing := `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"NotFound","code":404,"details":{"kind":"secrets","name":"` + initialWireGuardName + `"}}`
	object := `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"` + initialWireGuardName + `"}}`
	for _, tc := range []struct {
		name   string
		status int
		wire   string
		short  bool
	}{
		{"truncated after status", 404, missing, true},
		{"truncated after object", 200, object, true},
		{"oversize absence", 404, missing + strings.Repeat(" ", 4096), false},
		{"wrong identity", 404, strings.Replace(missing, initialWireGuardName, "another", 1), false},
		{"redirect", 302, object, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := initialNativePlan{kube: &kubernetesAPIClient{baseURL: "https://kubernetes.invalid", httpClient: &http.Client{Transport: bootstrapRoundTripper(func(r *http.Request) (*http.Response, error) {
				if r.Method != "GET" || r.URL.Path != path {
					t.Fatal("unexpected request")
				}
				var body io.Reader = strings.NewReader(tc.wire)
				if tc.short {
					body = io.MultiReader(body, iotest.ErrReader(io.ErrUnexpectedEOF))
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(body)}, nil
			})}}}
			if _, err := plan.named(context.Background(), path); !errors.Is(err, errInitialNative) {
				t.Fatal("accepted inconclusive observation")
			}
		})
	}
}
