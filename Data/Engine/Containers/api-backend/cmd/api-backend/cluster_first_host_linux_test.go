//go:build borealis_c2 && !borealis_initial_db

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

func TestFirstHostRequestFence(t *testing.T) {
	var refreshes int
	var allowed bool
	check := func(ctx context.Context) error {
		refreshes++
		if !allowed {
			return clusterbootstrap.ErrSessionAuthority
		}
		return ctx.Err()
	}
	// Only a disposable HTTPS observer. The transport must strip the empty
	// bearer header without ever forwarding an arbitrary token.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.Header["Authorization"]; ok {
			t.Error("unexpected bearer credential")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	base := srv.Client().Transport.(*http.Transport).Clone()
	base.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	transport := firstHostTransport{Transport: base, refresh: check}
	defer transport.CloseIdleConnections()
	run := func(method, host, token string) error {
		req, err := http.NewRequestWithContext(t.Context(), method, "https://"+host+"/api/v1/nodes/test", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", token)
		reply, err := transport.RoundTrip(req)
		if reply != nil {
			reply.Body.Close()
		}
		return err
	}
	const host = "127.0.0.1:6443"
	if run("GET", host, "Bearer ") != nil || run("POST", host, "Bearer ") == nil || run("PATCH", host, "Bearer ") == nil || refreshes != 2 {
		t.Fatal("readback and mutation checks", refreshes)
	}
	allowed = true
	if run("POST", host, "Bearer ") != nil || run("PATCH", host, "Bearer ") != nil || run("DELETE", host, "") == nil || run("GET", "127.0.0.1:7443", "") == nil || run("GET", host, "Bearer other") == nil || refreshes != 4 {
		t.Fatal("unexpected refresh or request", refreshes)
	}
}

func TestFirstHostFencedLaunch(t *testing.T) {
	for _, raw := range []string{"", "{}", "{\"extra\":1}", expansionWire(clusterbootstrap.FirstHostSample{})} {
		if err := runFirstHost(t.Context(), strings.NewReader(raw)); !errors.Is(err, clusterbootstrap.ErrSessionAuthority) {
			t.Fatal("accepted incomplete bootstrap", err)
		}
	}
	now := time.Now()
	ca := newAegisTestCA(t, now, 1)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "system:admin", Organization: []string{"system:masters"}}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	pair, err := x509.CreateCertificate(rand.Reader, leaf, ca.cert, &ca.key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.MarshalECPrivateKey(ca.key)
	if err != nil {
		t.Fatal(err)
	}
	encode := base64.StdEncoding.EncodeToString
	config := fmt.Sprintf("apiVersion: v1\nclusters:\n- cluster:\n    certificate-authority-data: %s\n    server: https://127.0.0.1:6443\n  name: default\ncontexts:\n- context:\n    cluster: default\n    user: default\n  name: default\ncurrent-context: default\nkind: Config\npreferences: {}\nusers:\n- name: default\n  user:\n    client-certificate-data: %s\n    client-key-data: %s\n", encode(ca.pem), encode(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pair})), encode(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: key})))
	pin := fmt.Sprintf("sha256:%x", sha256.Sum256(ca.pem))
	for _, valid := range []string{config, strings.Replace(config, "preferences: {}\n", "", 1)} {
		if c, err := firstHostTLS([]byte(valid), pin); err != nil || len(c.Certificates) != 1 || c.InsecureSkipVerify {
			t.Fatal("fixed local client", err)
		}
	}
	for _, invalid := range []string{config + "\n", strings.Replace(config, "127.0.0.1", "10.0.0.1", 1), strings.Replace(config, "preferences: {}", "users:", 1), config + "    token: other\n", strings.Replace(config, "user: default", "user: another", 1)} {
		if _, err := firstHostTLS([]byte(invalid), pin); err == nil {
			t.Fatal("accepted tampered K3s connection")
		}
	}
	if _, err := firstHostTLS([]byte(config), bootstrapDigest("another CA")); err == nil {
		t.Fatal("CA substitution")
	}
}

// Render through the actual pinned Python and Engine.sh template producers.
// Only the root-owned opt-in marker and locally installed paths are fixtures.
// A fixture is never accepted as a release or a host execution grant.
func firstHostRenderFixture(t *testing.T) firstResources {
	t.Helper()
	root := t.TempDir()
	const k = "Data/Engine/K3s/cluster/"
	for _, name := range []string{"Engine.sh", k + "render-first-host.py", k + "render-postgres.py", k + "postgres.yaml", k + "initial-images.json", k + "controller.yaml", k + "conversion_writers.py", k + "reconcile-node-workloads.py"} {
		src, err := os.ReadFile(filepath.Join("../../../../../..", name))
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, name)
		if os.MkdirAll(filepath.Dir(path), 0700) != nil || os.WriteFile(path, src, 0600) != nil {
			t.Fatal("stage source", name)
		}
	}
	dir := filepath.Join(root, "Engine/Deploy")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	settings := "BOREALIS_ENGINE_NETWORK_MODE=local\nTZ=UTC\nBOREALIS_OPERATOR_SECRET=LOCAL_TEST_ONLY\nBOREALIS_OPERATOR_BASE_URL=\nBOREALIS_SITE_WORKER_CPU_LIMIT=1.50\nBOREALIS_SITE_WORKER_MEMORY_LIMIT=512m\n"
	images := map[string]string{}
	for _, role := range append(permanentRoles[:len(permanentRoles):len(permanentRoles)], "site-worker") {
		settings += "BOREALIS_" + strings.ToUpper(strings.ReplaceAll(role, "-", "_")) + "_PIDS_LIMIT=256\n"
		images[role] = "borealis-engine/" + role + "@sha256:" + strings.Repeat("d", 64)
	}
	for _, name := range []string{"compose.env", "runtime.env"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(settings), 0600); err != nil {
			t.Fatal(err)
		}
	}
	input := map[string]any{"Revision": testSeed().SourceSHA, "Release": "dev-" + strings.Repeat("e", 64), "Installation": testSeed().ClusterID, "Node": "borealis-node-01", "Address": "192.168.4.1", "Workloads": true, "K3s": clusterbootstrap.K3sPins().Version, "Images": images}
	code := "import json,sys,runpy\nrun=runpy.run_path\ndef local(path):\n d=run(path)\n if 'initial_node_layout' in d: d['initial_node_layout'].__globals__['development_catalog_enabled']=lambda:True\n return d\nrunpy.run_path=local\nr=run('" + k + "render-first-host.py')\njson.dump(r['render'](json.load(sys.stdin)),sys.stdout,sort_keys=True,separators=(',',':'))\n"
	cmd := exec.CommandContext(t.Context(), "/usr/bin/python3", "-I", "-B", "-c", code)
	cmd.Dir = root
	cmd.Stdin = strings.NewReader(expansionWire(input))
	raw, err := cmd.Output()
	if err != nil {
		t.Fatal("render", err)
	}
	var d firstResources
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestFirstHostRenderedResources(t *testing.T) {
	ctx := t.Context()
	d := firstHostRenderFixture(t)
	if len(d.Dependencies) != 17 || len(d.Deployments) != 8 {
		t.Fatal("first host template coverage")
	}
	_, digest, _ := strings.Cut(d.Operand, "@")
	plan := initialNativePlan{cluster: d.Cluster, clusterDigest: bootstrapDigest(string(d.Cluster)), operand: d.Operand, postgresIndex: clusterSSHPostgresRepository + "@" + digest}
	if _, err := plan.recipe(); err != nil {
		t.Fatal("rendered Cluster", err)
	}
	seed := testSeed()
	q := clusterbootstrap.InitialWorkload{Cluster: seed.ClusterID, NodeID: seed.OriginalNodeID, Operation: seed.OperationID, Node: "borealis-node-01", KubeSystemUID: newClusterUUID(), DatabaseUID: newClusterUUID(), ProjectionUID: newClusterUUID(), ControllerUID: newClusterUUID(), Attempt: 1, Generation: seed.Generation, Holder: "controller", Revision: seed.SourceSHA, ReleaseDigest: bootstrapDigest("release")}
	images := map[string]string{}
	for _, role := range permanentRoles {
		q.Role = role
		raw, err := json.Marshal(d.Deployments[role])
		images[role] = "borealis-engine/" + role + "@sha256:" + strings.Repeat("d", 64)
		if err != nil || !(clusterbootstrap.InitialRecipe{Expected: q, Image: images[role], Content: raw, Digest: bootstrapDigest(string(raw))}).Valid() {
			t.Fatal("incompatible delegated recipe", role)
		}
	}
	if !d.boundWorkloads(q.Node, seed, images, "192.168.4.1") || d.boundWorkloads(q.Node, seed, images, "192.168.4.2") {
		t.Fatal("stale selector, placement or direct edge routing")
	}
	for role, dep := range d.Deployments {
		_, _, err := firstTarget(dep, "borealis-node-01")
		if (err == nil) != (role == initialControllerRole) {
			t.Fatal("preseal application deployment", role, err)
		}
	}
	owner := bootstrapDigest("first host")
	for _, doc := range append(d.Dependencies, d.Deployments[initialControllerRole]) {
		target, name, err := firstTarget(doc, "borealis-node-01")
		if err != nil {
			t.Fatal("unexpected target", doc["kind"], clusterSSHStorageMap(doc, "metadata")["name"])
		}
		t.Run(target.plural+"/"+name, func(t *testing.T) {
			var saved map[string]any
			var writes int
			k := &kubernetesAPIClient{baseURL: "https://kubernetes.invalid", httpClient: &http.Client{Transport: bootstrapRoundTripper(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPost && req.URL.Path == strings.TrimSuffix(target.prefix, "/") {
					writes++
					dec := json.NewDecoder(req.Body)
					dec.UseNumber()
					if saved != nil || req.URL.Query().Get("fieldValidation") != "Strict" || dec.Decode(&saved) != nil {
						t.Fatal("repeated or invalid POST")
					}
					meta := clusterSSHStorageMap(saved, "metadata")
					meta["uid"], meta["resourceVersion"] = newClusterUUID(), "3"
					return nil, io.ErrUnexpectedEOF
				}
				if req.Method != http.MethodGet || req.URL.Path != target.prefix+name {
					t.Fatal("unscoped request")
				}
				code, body := 200, saved
				if saved == nil {
					code = 404
					body = map[string]any{"apiVersion": "v1", "kind": "Status", "status": "Failure", "reason": "NotFound", "code": 404, "details": map[string]string{"name": name, "kind": target.plural, "group": target.group}}
				}
				return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(expansionWire(body)))}, nil
			})}}
			guard := func(context.Context) error { return clusterbootstrap.ErrSessionAuthority }
			call := func(create bool) error {
				_, err := firstEnsure(ctx, k, doc, "borealis-node-01", owner, create, guard)
				return err
			}
			if call(true) == nil || writes != 0 {
				t.Fatal("expired authority")
			}
			guard = func(context.Context) error { return nil }
			if err := call(true); err != nil || writes != 1 {
				t.Fatal("lost creation response", err)
			}
			meta := clusterSSHStorageMap(saved, "metadata")
			meta["resourceVersion"] = "4"
			if err := call(false); err != nil || writes != 1 {
				t.Fatal("restart", err)
			}
			clusterSSHStorageMap(meta, "annotations")[initialOwnerAnnotation] = bootstrapDigest("another")
			if call(true) == nil || writes != 1 {
				t.Fatal("foreign ownership")
			}
		})
	}
}

// Exercise the release producer and pre-seal pass in their real order. Lose
// every create reply, including the allocated Service, then replay readback.
func TestFirstHostOperatorProjection(t *testing.T) {
	const node = "borealis-node-01"
	const key = "BOREALIS_OPERATOR_BASE_URL"
	const ip = "10.43.232.70"
	d := firstHostRenderFixture(t)
	objects := map[string]map[string]any{}
	misses := map[string]map[string]any{}
	for _, doc := range d.Dependencies {
		target, name, err := firstTarget(doc, node)
		if err != nil {
			t.Fatal(err)
		}
		misses[target.prefix+name] = map[string]any{"apiVersion": "v1", "kind": "Status", "status": "Failure", "reason": "NotFound", "code": 404, "details": map[string]string{"name": name, "kind": target.plural, "group": target.group}}
	}
	httpClient := &http.Client{Transport: bootstrapRoundTripper(func(req *http.Request) (*http.Response, error) {
		path := req.URL.Path
		if req.Method == http.MethodPost {
			var obj map[string]any
			dec := json.NewDecoder(req.Body)
			dec.UseNumber()
			if dec.Decode(&obj) != nil {
				t.Fatal("bad request")
			}
			m := clusterSSHStorageMap(obj, "metadata")
			path += "/" + clusterSSHStorageText(m, "name")
			if misses[path] == nil || objects[path] != nil {
				t.Fatal("unexpected or duplicate create", path)
			}
			m["uid"], m["resourceVersion"] = newClusterUUID(), "4"
			if obj["kind"] == "Service" && m["name"] == "borealis-operator" {
				spec := clusterSSHStorageMap(obj, "spec")
				spec["clusterIP"], spec["clusterIPs"] = ip, []string{ip}
			}
			objects[path] = obj
			return nil, io.ErrUnexpectedEOF
		}
		if req.Method != http.MethodGet || misses[path] == nil {
			t.Fatal("unexpected request", path)
		}
		code, body := 200, objects[path]
		if body == nil {
			code, body = 404, misses[path]
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(expansionWire(body)))}, nil
	})}
	k := &kubernetesAPIClient{baseURL: "https://kubernetes.invalid", httpClient: httpClient}
	check := func() error {
		return d.ensureDependencies(t.Context(), k, clusterbootstrap.InitialReceipt{}, node, bootstrapDigest("first host"), func(context.Context) error { return nil })
	}
	for range 2 {
		if err := check(); err != nil {
			t.Fatal(err)
		}
	}
	const prefix = "/api/v1/namespaces/borealis/"
	for _, role := range []string{"api-backend", "job-scheduler"} {
		data := clusterSSHStorageMap(objects[prefix+"secrets/borealis-"+role+"-runtime-env"], "data")
		if data[key] != base64.StdEncoding.EncodeToString([]byte("http://"+ip+":8088")) || data["BOREALIS_DATABASE_URL"] != nil ||
			data["BOREALIS_OPERATOR_SECRET"] != base64.StdEncoding.EncodeToString([]byte("LOCAL_TEST_ONLY")) {
			t.Fatal("consumer projection", role)
		}
	}
	spec := clusterSSHStorageMap(objects[prefix+"services/borealis-operator"], "spec")
	spec["clusterIPs"] = []string{"10.43.232.71"}
	if check() == nil {
		t.Fatal("ambiguous operator Service address")
	}
	for _, value := range []string{"", "None", "127.0.0.1", "10.43.232.71"} {
		spec["clusterIP"], spec["clusterIPs"] = value, []string{value}
		if check() == nil {
			t.Fatal("unusable or conflicting operator address accepted", value)
		}
	}
}

func TestFirstHostQuiescence(t *testing.T) {
	ctx := t.Context()
	list := func(v, kind string) map[string]any {
		return map[string]any{"apiVersion": v, "kind": kind + "List", "metadata": map[string]any{}, "items": []any{}}
	}
	jobs, pods := list("batch/v1", "Job"), list("v1", "Pod")
	k := &kubernetesAPIClient{baseURL: "https://kubernetes.invalid", httpClient: &http.Client{Transport: bootstrapRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.Method != "GET" || req.URL.RawQuery != "limit=128" {
			t.Fatal("unexpected request")
		}
		var result map[string]any
		switch req.URL.Path {
		case initialJobPath:
			result = jobs
		case "/api/v1/namespaces/borealis/pods":
			result = pods
		default:
			t.Fatal("unexpected path")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(expansionWire(result)))}, nil
	})}}
	image := "borealis-engine/api-backend@sha256:" + strings.Repeat("a", 64)
	seed := testSeed()
	member := topologyMember{Name: "borealis-node-01"}
	p := clusterbootstrap.InitialReceipt{Sequence: 6, Binding: bootstrapDecision{Seed: seed, DatabaseUID: newClusterUUID()}, Identity: initialIdentity{Intent: initialIntent{Seed: seed}}}
	available := func() error { return firstHostQuiescent(ctx, k, p, member, image) }
	if err := available(); err != nil {
		t.Fatal(err)
	}
	job := sshStorageObject("batch/v1", "Job", "borealis", "borealis-initial-db-"+strings.Repeat("a", 32))
	labels := map[string]any{"app.kubernetes.io/name": "borealis-initial-db", "borealis.io/operation-id": seed.OperationID}
	clusterSSHStorageMap(job, "metadata")["labels"] = labels
	jobs["items"] = []any{job}
	if !errors.Is(available(), errInitialProvisioning) {
		t.Fatal("running pre-bind inspection must settle")
	}
	labels["borealis.io/operation-id"] = newClusterUUID()
	if !errors.Is(available(), errInitialNative) {
		t.Fatal("unknown executor was not refused")
	}
	job["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Complete", "status": "True"}}}
	if err := available(); err != nil {
		t.Fatal("historical Job", err)
	}
	pod := sshStorageObject("v1", "Pod", "borealis", "retained-initializer")
	pod["spec"] = map[string]any{"containers": []any{map[string]any{"name": "init"}}}
	state := map[string]any{"name": "init", "ready": false, "state": map[string]any{"terminated": map[string]any{"exitCode": 0, "finishedAt": time.Now().UTC().Format(time.RFC3339Nano)}}}
	pod["status"] = map[string]any{"phase": "Succeeded", "containerStatuses": []any{state}}
	pods["items"] = []any{pod}
	if err := available(); err != nil {
		t.Fatal("historical Pod", err)
	}
	state["state"] = map[string]any{"running": map[string]any{}}
	if available() == nil {
		t.Fatal("retained phase concealed present execution")
	}
	pods["items"] = []any{}
	p.Sequence = 14
	p.ControllerUID = newClusterUUID()
	a := initialAuthority{initialIntent: p.Identity.Intent, Member: member}
	q := clusterbootstrap.InitialRequest{Action: clusterbootstrap.ObserveInitial, Nonce: newClusterUUID(), Binding: bootstrapDigest("custody"), Node: member.Name,
		Deployment: p.ControllerUID, Holder: initialControllerRole + "-pod", ControllerPod: newClusterUUID(), Container: strings.Repeat("a", 64), Expires: time.Now().Add(20 * time.Second).UnixMilli()}
	_, job = a.job(q, image)
	meta := clusterSSHStorageMap(job, "metadata")
	meta["uid"], meta["resourceVersion"] = newClusterUUID(), "9"
	jobs["items"] = []any{job}
	if err := available(); err != nil {
		t.Fatal("passive observation blocked seal", err)
	}
	uid := meta["uid"]
	probe := sshStorageObject("v1", "Pod", "borealis", "borealis-source-observer")
	pm := clusterSSHStorageMap(probe, "metadata")
	pm["ownerReferences"] = []any{map[string]any{"kind": "Job", "apiVersion": "batch/v1", "name": meta["name"], "controller": true, "uid": uid}}
	pm["labels"] = map[string]any{"batch.kubernetes.io/job-name": meta["name"], "batch.kubernetes.io/controller-uid": uid}
	probe["spec"] = nestedMap(nestedMap(nestedMap(job, "spec"), "template"), "spec")
	pods["items"] = []any{probe}
	if err := available(); err != nil {
		t.Fatal("passive observer Pod", err)
	}
	q.Action = clusterbootstrap.ClaimInitial
	_, mutator := a.job(q, image)
	probe["spec"] = nestedMap(nestedMap(nestedMap(mutator, "spec"), "template"), "spec")
	if available() == nil {
		t.Fatal("active controller claim ignored")
	}
}

func TestFirstHostArtifactStorage(t *testing.T) {
	f := newSSHStorageFixture(t, false)
	claim := f.objects[clusterSSHStorageClaimsPath]["items"].([]any)[0].(map[string]any)
	owner := bootstrapDigest("host allocation")
	clusterSSHStorageMap(claim, "metadata")["annotations"] = map[string]any{initialOwnerAnnotation: owner}
	f.objects[clusterSSHStorageClaimsPath+"/"+clusterSharedArtifactPVCName] = claim
	name := clusterSSHStorageText(clusterSSHStorageMap(claim, "spec"), "volumeName")
	pv := f.objects[clusterSSHStoragePVPrefix+name]
	clusterSSHStorageMap(pv, "spec")["persistentVolumeReclaimPolicy"] = "Delete"
	volume := f.objects[clusterSSHStorageVolumePrefix+name]
	s, st := clusterSSHStorageMap(volume, "spec"), clusterSSHStorageMap(volume, "status")
	s["nodeID"], st["currentNodeID"], st["state"], st["robustness"] = "", "", "detached", "unknown"
	get := func(path string) (map[string]any, error) {
		return decodeClusterSSHStorageObject([]byte(expansionWire(f.objects[path])))
	}
	if err := firstArtifactStorage(get, owner); err != nil {
		t.Fatal("fresh binding", err)
	}
	if firstArtifactStorage(get, bootstrapDigest("another")) == nil {
		t.Fatal("wrong allocation")
	}
	node := "borealis-node-01"
	rs := nodeWorkloadDeploymentName("api-backend", node) + "-95dfd4c295"
	pod := rs + "-bcdef"
	ms := clusterSSHStorageMap(st, "kubernetesStatus")
	ms["workloadsStatus"] = []any{map[string]any{"podName": pod, "workloadName": rs, "workloadType": "ReplicaSet"}}
	s["nodeID"], st["currentNodeID"], st["state"], st["robustness"] = node, node, "attached", "healthy"
	f.objects["/api/v1/namespaces/borealis/pods/"+pod] = map[string]any{
		"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": pod, "namespace": "borealis", "uid": newClusterUUID(), "resourceVersion": "2", "ownerReferences": []any{map[string]any{"kind": "ReplicaSet", "apiVersion": "apps/v1", "controller": true, "uid": newClusterUUID(), "name": rs}}},
		"spec": map[string]any{"nodeName": node}, "status": map[string]any{"phase": "Running"}}
	if err := initialArtifactBinding(get, owner, node); err != nil {
		t.Fatal("bound API", err)
	}
	if firstArtifactStorage(get, owner) == nil || initialArtifactBinding(get, owner, "another") == nil {
		t.Fatal("installer or foreign node accepted active mount")
	}
	ms["workloadsStatus"] = append(anySlice(ms["workloadsStatus"]), map[string]any{"podName": "another"})
	if initialArtifactBinding(get, owner, node) == nil {
		t.Fatal("unexpected additional consumer")
	}
	delete(ms, "workloadsStatus")
	s["nodeID"], st["state"], st["robustness"] = "", "detached", "unknown"
	st["currentNodeID"] = "unexpected"
	if firstArtifactStorage(get, owner) == nil {
		t.Fatal("unresolved attachment")
	}
	st["currentNodeID"] = ""
	s["numberOfReplicas"] = 3
	if firstArtifactStorage(get, owner) == nil {
		t.Fatal("unexpected topology")
	}
	s["numberOfReplicas"] = 1
	clusterSSHStorageMap(clusterSSHStorageMap(pv, "spec"), "claimRef")["uid"] = newClusterUUID()
	if firstArtifactStorage(get, owner) == nil {
		t.Fatal("wrong PVC")
	}
}

func TestFirstHostSQLResolution(t *testing.T) {
	for _, step := range []bootstrapAction{initialSchema, bootstrapSeedSQL} {
		r := initialRead{Bootstrap: unseededFixture(testSeed()), SchemaJob: observationAbsent, Current: true, NoConflicts: true, SchemaCommitted: step == bootstrapSeedSQL}
		r.Bootstrap.Live.SchemaVerified = r.SchemaCommitted
		if state, err := firstHostResolution(t.Context(), step, r); err != nil || state != observationAbsent {
			t.Fatalf("lost pre-dispatch receipt %v, %v", state, err)
		}
		for _, change := range []func(*initialRead){
			func(o *initialRead) { o.Bootstrap.Live.Exclusive = false },
			func(o *initialRead) { o.Bootstrap.Live.PositiveVacancy = false },
			func(o *initialRead) { o.Bootstrap.Live.Identity.SystemID++ },
			func(o *initialRead) { o.Bootstrap.Sealed = true },
			func(o *initialRead) { o.Bootstrap.Projection.Read = observationUnknown },
			func(o *initialRead) { o.SchemaJob = observationPresent },
			func(o *initialRead) { o.NoConflicts = false },
		} {
			bad := r
			change(&bad)
			if state, err := firstHostResolution(t.Context(), step, bad); err == nil || state != observationUnknown {
				t.Fatal("unsafe replay", step)
			}
		}
	}
}

func TestFirstHostKubeletEndpoint(t *testing.T) {
	// The core/v1 Node emitted by K3s uses uppercase Port here. The first
	// label check and every post-seal placement read use this same reader.
	exercisePlacementObjects(t, []string{"all"}, func(t *testing.T, _ string, p initialControllerPlan, _ initialRead, objects map[string]map[string]any, _ map[string]protectedLaunchTarget) {
		node := objects["/api/v1/nodes/first"]
		labels := node["metadata"].(map[string]any)["labels"].(map[string]string)
		for _, key := range []string{"control-plane-eligible", "postgres-primary-eligible", "scheduler-eligible", "engine-node", "edge-eligible"} {
			labels["borealis.io/"+key] = "true"
		}
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/api/v1/nodes/first" {
				t.Error("unexpected request", r.Method, r.URL.Path)
				http.NotFound(w, r)
				return
			}
			if err := json.NewEncoder(w).Encode(node); err != nil {
				t.Error(err)
			}
		}))
		defer srv.Close()
		k := &kubernetesAPIClient{baseURL: srv.URL, httpClient: srv.Client()}
		if err := firstHostLabels(t.Context(), k, p.member, true, func(context.Context) error { t.Fatal("unexpected mutation"); return nil }); err != nil {
			t.Fatal(err)
		}
		p.member.UID = newClusterUUID()
		if firstHostLabels(t.Context(), k, p.member, false, nil) == nil {
			t.Fatal("accepted replacement Node")
		}
	})
}

func TestRecoveryKubeletPortScope(t *testing.T) {
	const status = `"status":{"daemonEndpoints":{"kubeletEndpoint":{"Port":10250}}}`
	const node = `{"apiVersion":"v1","kind":"Node",` + status + `}`
	const list = `{"apiVersion":"v1","kind":"NodeList","items":[` + node + `,{` + status + `}]}`
	for raw, valid := range map[string]bool{
		node: true, list: true,
		strings.Replace(node, "Node", "Service", 1):                                          false,
		strings.Replace(node, "v1", "v2", 1):                                                 false,
		strings.Replace(node, "Port", "port", 1):                                             false,
		strings.Replace(node, "Port", "PORT", 1):                                             false,
		strings.Replace(node, "Port", "port\":10250,\"Port", 1):                              false,
		strings.Replace(node, "10250", "0", 1):                                               false,
		strings.Replace(node, "10250", "65536", 1):                                           false,
		strings.Replace(node, "10250", "1.2", 1):                                             false,
		strings.Replace(node, `{"Port":10250}`, "true", 1):                                   false,
		strings.Replace(node, "10250", "\"10250\"", 1):                                       false,
		strings.Replace(node, "daemonEndpoints", "other", 1):                                 false,
		strings.Replace(list, "Node\",", "Pod\",", 1):                                        false,
		strings.Replace(list, "NodeList", "PodList", 1):                                      false,
		`{"apiVersion":"v1","kind":"Node","metadata":{"UID":"bogus"},` + status + `}`:        false,
		`{"apiVersion":"v1","kind":"Service","spec":{"ports":[{"Port":443}]}}`:               false,
		`{"apiVersion":"v1","kind":"Service","spec":{"ports":[{"port":443}]}}`:               true,
		`{"apiVersion":"discovery.k8s.io/v1","kind":"EndpointSlice","ports":[{"Port":443}]}`: false,
	} {
		obj, err := decodeClusterSSHStorageObject([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if recoveryApplicationExactFields(obj) != valid || recoveryDatabaseExactFields(clusterNativeObservationObject(obj)) != valid {
			t.Errorf("wrong field policy for %s", raw)
		}
	}
}

func TestFirstHostDiagnosticBoundary(t *testing.T) {
	secret := errors.New("sensitive response must stay private")
	node := errors.Join(secret, clusterbootstrap.FirstLabels, clusterbootstrap.FirstDependencies)
	for _, tc := range []struct {
		err  error
		want int
	}{
		{secret, 1},
		{errors.Join(secret, clusterbootstrap.FirstReconcile), int(clusterbootstrap.FirstReconcile)},
		{errors.Join(secret, clusterbootstrap.FirstDatabaseImage, clusterbootstrap.FirstReconcile), int(clusterbootstrap.FirstDatabaseImage)},
		{errors.Join(clusterbootstrap.FirstSQLRoute, errInitialProvisioning), 75},
		{errors.Join(clusterbootstrap.FirstSQLAdmission, clusterbootstrap.ErrMutationUnknown), int(clusterbootstrap.FirstEffect)},
		{clusterbootstrap.FirstReconcile + 1, 1},
		{node, int(clusterbootstrap.FirstLabels)},
		{errors.Join(node, errInitialProvisioning), 75},
		{errors.Join(node, errInitialProvisioning, clusterbootstrap.ErrMutationUnknown), int(clusterbootstrap.FirstEffect)},
		{errors.Join(node, clusterbootstrap.ErrMutationJournal), int(clusterbootstrap.FirstJournal)},
		{errors.Join(node, context.DeadlineExceeded), int(clusterbootstrap.FirstDeadline)},
		{clusterbootstrap.FirstHostCheck(75), 1},
	} {
		code := firstHostExit(tc.err)
		if code != tc.want || strings.Contains(clusterbootstrap.FirstHostCheck(code).Error(), secret.Error()) {
			t.Fatalf("unexpected diagnostic %d, want %d", code, tc.want)
		}
	}
	if text := clusterbootstrap.FirstHostCheck(firstHostExit(node)).Error(); !strings.Contains(text, "Node identity") {
		t.Fatal("lost label check")
	}
}
