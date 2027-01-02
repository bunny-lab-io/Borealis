//go:build borealis_c2

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

func voterIdentityFixture(e clusterbootstrap.PreparationExpected) (voterHostIdentity, clusterbootstrap.VoterRequest) {
	id := func(i int) string { return fmt.Sprintf("10000000-0000-4000-8000-%012d", i) }
	h := voterHostIdentity{Release: "dev-" + strings.Repeat("e", 64), Installation: id(1), Namespace: e.KubeSystemUID, NodeUID: "99999999-9999-4999-8999-999999999999", Node: e.Target.Hostname, MachineID: e.Target.MachineID, Deployment: id(2), Revision: strings.Repeat("b", 40), Image: "borealis-engine/api-backend@sha256:" + strings.Repeat("e", 64), Binding: "sha256:" + strings.Repeat("d", 64), Completion: "sha256:" + strings.Repeat("a", 64), VoterID: 42}
	holder := "borealis-cluster-controller-" + h.Node + "-d4ab65b9c5-5d2fd"
	if len(holder) > 63 {
		holder = holder[:58] + "5d2fd"
	}
	req := clusterbootstrap.InitialRequest{Revision: h.Revision, Action: clusterbootstrap.ObserveInitial, Nonce: id(3), Binding: h.Binding, Node: h.Node, Deployment: h.Deployment, Holder: holder, ControllerPod: id(4), Container: strings.Repeat("6", 64), Expires: time.Now().Add(12 * time.Second).UnixMilli()}
	return h, clusterbootstrap.VoterRequest{Release: h.Release, InitialRequest: req, Installation: h.Installation, Namespace: h.Namespace, NodeUID: h.NodeUID, ReplicaSet: id(5), Completion: h.Completion, Address: e.Target.Address, Owner: holder, Generation: 1, LeaseUntil: req.Expires}
}

func voterPodFixture(h voterHostIdentity, q clusterbootstrap.VoterRequest) map[string]any {
	type obj = map[string]any
	const role = "borealis-cluster-controller"
	sc := obj{"allowPrivilegeEscalation": false, "runAsUser": 64646, "runAsGroup": 64646, "readOnlyRootFilesystem": true, "runAsNonRoot": true, "capabilities": obj{"drop": []string{"ALL"}}}
	labels := obj{"app.kubernetes.io/name": role, "borealis.io/node-workload": "true", "borealis.io/engine-node": h.Node, "borealis.io/traffic-state": "active", "borealis.io/update-candidate": "false"}
	mount := obj{"name": "native-voter", "mountPath": clusterbootstrap.VoterDirectory, "readOnly": true}
	volume := obj{"name": "native-voter", "hostPath": obj{"path": clusterbootstrap.VoterDirectory, "type": "Directory"}}
	owner := obj{"apiVersion": "apps/v1", "kind": "ReplicaSet", "uid": q.ReplicaSet, "name": role + "-" + h.Node + "-d4ab65b9c5", "controller": true}
	c := obj{"name": "controller", "image": h.Image, "command": []string{"/usr/local/bin/borealis-cluster-controller"}, "securityContext": sc, "volumeMounts": []obj{mount}}
	status := obj{"name": "controller", "containerID": "containerd://" + q.Container, "image": h.Image, "imageID": "docker.io/" + h.Image, "state": obj{"running": obj{"startedAt": "2026-12-12T12:00:00Z"}}}
	return obj{"apiVersion": "v1", "kind": "Pod", "metadata": obj{"name": q.Holder, "namespace": "borealis", "uid": q.ControllerPod, "ownerReferences": []obj{owner}, "labels": labels, "annotations": obj{"borealis.io/revision": h.Revision}},
		"spec":   obj{"nodeName": h.Node, "serviceAccountName": role, "containers": []obj{c}, "volumes": []obj{volume}},
		"status": obj{"phase": "Running", "containerStatuses": []obj{status}}}
}

func TestVoterLocalAudience(t *testing.T) {
	h, q := voterIdentityFixture(bootstrapHostFilesFixture())
	raw, _ := json.Marshal(voterPodFixture(h, q))
	if !h.matches(q) || !h.controller(raw, q) {
		t.Fatal("healthy controller refused")
	}
	for _, needle := range []string{q.ControllerPod, q.ReplicaSet, q.Container, h.Revision, h.Image, "Running", "native-voter", "/usr/local/bin/borealis-cluster-controller", "serviceAccountName", "readOnly", "runAsUser"} {
		if h.controller(bytes.Replace(raw, []byte(needle), []byte("different"), 1), q) {
			t.Fatal("unexpected caller", needle)
		}
	}
	for _, change := range []func(*clusterbootstrap.VoterRequest){
		func(v *clusterbootstrap.VoterRequest) { v.Installation = v.ControllerPod },
		func(v *clusterbootstrap.VoterRequest) { v.Deployment = "20000000-0000-4000-8000-000000000011" },
		func(v *clusterbootstrap.VoterRequest) { v.Completion = v.Binding },
		func(v *clusterbootstrap.VoterRequest) { v.Binding = v.Completion },
		func(v *clusterbootstrap.VoterRequest) { v.Revision = strings.Repeat("a", 40) },
		func(v *clusterbootstrap.VoterRequest) { v.Release = "dev-" + strings.Repeat("d", 64) },
	} {
		bad := q
		change(&bad)
		if h.matches(bad) {
			t.Fatal("stale host binding")
		}
	}
}

func TestVoterNativeTLSReadScope(t *testing.T) {
	e := bootstrapHostFilesFixture()
	h, q := voterIdentityFixture(e)
	root, _, _, cert, roots := bootstrapJoinedTLSFixture(t, e, h.Node)
	member := h.Node + "-12345678"
	if root.MkdirAll("var/lib/rancher/k3s/server/db/etcd", 0700) != nil || root.WriteFile("var/lib/rancher/k3s/server/db/etcd/name", []byte(member), 0600) != nil {
		t.Fatal("member identity")
	}
	var pods, nodes, rosters, dials atomic.Int32
	var unavailable atomic.Bool
	pod := voterPodFixture(h, q)
	podPath := "/api/v1/namespaces/borealis/pods/" + q.Holder
	nodePath := "/api/v1/nodes/" + h.Node
	db := map[string]any{"members": []any{map[string]any{"ID": h.VoterID, "name": member, "peerURLs": []string{"https://" + q.Address + ":2380"}, "clientURLs": []string{"https://" + q.Address + ":2379"}}}}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.RawQuery != "" || r.Host != "127.0.0.1:6443" || len(r.TLS.VerifiedChains) == 0 {
			t.Error("unapproved transport")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case podPath:
			pods.Add(1)
			json.NewEncoder(w).Encode(pod)
		case nodePath:
			nodes.Add(1)
			json.NewEncoder(w).Encode(bootstrapJoinedNodeDocument(e))
		case "/db/info":
			rosters.Add(1)
			if unavailable.Load() {
				w.WriteHeader(503)
				return
			}
			json.NewEncoder(w).Encode(db)
		default:
			t.Error("unapproved discovery")
			http.NotFound(w, r)
		}
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	defer server.Close()
	factory := func(config *tls.Config) *http.Client {
		client := newBootstrapJoinedNodeClient(config)
		tr := client.Transport.(*http.Transport)
		tr.DisableKeepAlives = false
		tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != "127.0.0.1:6443" {
				t.Fatal("foreign endpoint")
			}
			dials.Add(1)
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		}
		return client
	}
	check := func(c context.Context) error { return c.Err() }
	sample := func(boot string, ok bool) {
		t.Helper()
		o, err := readNativeVoterAt(t.Context(), root, h, q, boot, check, factory)
		if ok != (err == nil) || ok != (o.Boot == e.TargetBootID && o.Roster.LocalID == 42) {
			t.Fatalf("observation mismatch: expected success=%t err=%v", ok, err)
		}
	}
	const count = 12
	start := time.Now()
	for i := 0; i < count; i++ {
		q.Nonce = fmt.Sprintf("10000000-0000-4000-8000-%012d", 100+i)
		sample(e.TargetBootID, true)
	}
	t.Logf("isolated native observations=%d mean=%s mTLS connections=%d Pod GET=%d Node GET=%d db/info GET=%d", count, time.Since(start)/count, dials.Load(), pods.Load(), nodes.Load(), rosters.Load())
	if pods.Load() != count || nodes.Load() != count || rosters.Load() != count || dials.Load() != count {
		t.Fatal("repeated discovery")
	}
	unavailable.Store(true)
	sample(e.TargetBootID, false)
	unavailable.Store(false)
	sample(e.TargetBootID, true)
	sample("20000000-0000-4000-8000-000000000012", false)
	q.Owner = "borealis-cluster-controller-previous"
	q.LeaseUntil = time.Now().Add(-time.Second).UnixMilli()
	q.Acquisition = true
	sample(e.TargetBootID, true)
	q.NodeUID = "20000000-0000-4000-8000-000000000010"
	sample(e.TargetBootID, false)
}

func TestVoterListenerRecreation(t *testing.T) {
	root, err := os.MkdirTemp("", "voter-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	dir := filepath.Join(root, "voter")
	path := filepath.Join(dir, "observe.sock")
	open := func() (*net.UnixListener, func()) {
		t.Helper()
		l, closeListener, err := openVoterListener(dir, os.Getegid())
		if err != nil {
			t.Fatal(err)
		}
		return l, closeListener
	}
	refuse := func() {
		t.Helper()
		if _, closeListener, err := openVoterListener(dir, os.Getegid()); err == nil {
			closeListener()
			t.Fatal("listener ownership conflict")
		}
	}
	l, closeListener := open()
	refuse()
	l.SetUnlinkOnClose(false)
	closeListener()
	l, closeListener = open()
	done := make(chan error, 1)
	go func() { done <- (&manager{}).serveVoters(t.Context(), l) }()
	if _, err := clusterbootstrap.ObserveVoters(t.Context(), clusterbootstrap.VoterRequest{}); err == nil {
		t.Fatal("empty request accepted")
	}
	// No one except a verified controller can observe the current roster.
	c, err := net.DialUnix("unix", nil, l.Addr().(*net.UnixAddr))
	if err != nil {
		t.Fatal(err)
	}
	_, _, release, err := initialPeer(initialPeerContext(t.Context(), c), clusterbootstrap.InitialCaller{Pod: "10000000-0000-4000-8000-000000000010"})
	if err == nil {
		release()
		t.Fatal("ordinary local peer accepted")
	}
	c.Close()
	closeListener()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	existing, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	refuse()
	existing.Close()
	if os.Symlink("unrelated", path) != nil {
		t.Fatal("symlink fixture")
	}
	refuse()
	if _, err = os.Readlink(path); err != nil {
		t.Fatal("socket symlink disturbed")
	}
}

func sealedVoterFixture(t *testing.T) (voterHostIdentity, clusterbootstrap.VoterRequest, clusterbootstrap.InitialReceipt) {
	t.Helper()
	h, q := voterIdentityFixture(bootstrapHostFilesFixture())
	id := func(i int) string { return fmt.Sprintf("30000000-0000-4000-8000-%012d", i) }
	seed := clusterbootstrap.InstallationSeed{ClusterID: h.Installation, OriginalNodeID: id(1), MachineID: h.MachineID, SourceSHA: h.Revision, Generation: 1, OperationID: id(2)}
	intent := clusterbootstrap.InitialIntent{Seed: seed, Release: "dev-" + strings.Repeat("e", 64), ManifestDigest: h.Binding, ProfileDigest: h.Completion, SchemaDigest: h.Binding}
	p := clusterbootstrap.InitialReceipt{Version: 1, Sequence: len(clusterbootstrap.InitialOrder()), ControllerUID: h.Deployment,
		Identity: clusterbootstrap.InitialIdentity{Intent: intent, NodeUID: h.NodeUID, VoterID: h.VoterID, ClusterCADigest: h.Completion, MigrationDigest: h.Binding,
			WireGuard: clusterbootstrap.InitialWireGuardBinding{Read: clusterbootstrap.ObservationPresent, UID: id(3), PublicDigest: h.Binding}},
		Binding: clusterbootstrap.BootstrapDecision{Seed: seed, KubeSystemUID: h.Namespace, DatabaseUID: id(4), ProjectionUID: id(5)},
		Storage: clusterbootstrap.FirstDatabase{ClusterUID: id(4), NodeID: id(1), ClaimUID: id(6), PVUID: id(7), VolumeHandle: "fixture", VolumeUID: id(8), SystemID: 123},
		Origin:  clusterbootstrap.FreshInstallProof{Intent: seed, MachineID: h.MachineID, VerifiedSHA: h.Revision, SupportedHost: true, VerifiedMedia: true, CapacityReserved: true, NewStorage: true, NoPredecessor: true, NoExternalCustody: true, NoExistingServer: true},
	}
	digest := func(x any) string {
		b, err := json.Marshal(x)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("sha256:%x", sha256.Sum256(b))
	}
	q.Binding, q.Completion = digest(intent), digest(p)
	return h, q, p
}

func TestVoterSealedIdentity(t *testing.T) {
	h, q, p := sealedVoterFixture(t)
	got, err := initialVoterIdentity(p, h.Node)
	got.Image = h.Image
	if err != nil || !got.matches(q) || got.MachineID != h.MachineID || got.VoterID != h.VoterID {
		t.Fatal("sealed intent or placement mismatch", err)
	}
	for _, change := range []func(*clusterbootstrap.InitialReceipt){
		func(r *clusterbootstrap.InitialReceipt) { r.Sequence -= 2 },
		func(r *clusterbootstrap.InitialReceipt) { r.ControllerUID = h.NodeUID },
		func(r *clusterbootstrap.InitialReceipt) { r.ControllerUID = "30000000-0000-4000-8000-000000000011" },
		func(r *clusterbootstrap.InitialReceipt) { r.Identity.Intent.Release = "dev-" + strings.Repeat("f", 64) },
		func(r *clusterbootstrap.InitialReceipt) { r.Storage.SystemID++ },
	} {
		altered := p
		change(&altered)
		if x, err := initialVoterIdentity(altered, h.Node); err == nil {
			x.Image = h.Image
			if x.matches(q) {
				t.Fatal("unclaimed, mismatched or replaced installation accepted")
			}
		}
	}
}

func TestVoterExistingCatalogProjection(t *testing.T) {
	h, q := voterIdentityFixture(bootstrapHostFilesFixture())
	type obj = map[string]any
	pod := voterPodFixture(h, q)
	spec := pod["spec"].(obj)
	container := spec["containers"].([]obj)[0]
	env := obj{"name": voterCatalogEnv, "value": voterCatalogPath}
	volume := obj{"name": "engine-development-catalog", "hostPath": obj{"path": voterCatalogPath, "type": "Directory"}}
	mount := obj{"name": "engine-development-catalog", "mountPath": voterCatalogPath, "readOnly": true}
	spec["volumes"] = append(spec["volumes"].([]obj), volume)
	container["volumeMounts"] = append(container["volumeMounts"].([]obj), mount)
	container["env"] = []obj{env}
	check := func(want bool) {
		t.Helper()
		raw, err := json.Marshal(pod)
		if err != nil || h.controller(raw, q) != want {
			t.Fatalf("projection mismatch, expected %v", want)
		}
	}
	t.Setenv(voterCatalogEnv, "")
	check(false)
	q.Joined = &clusterbootstrap.VoterPreparation{}
	check(false)
	container["env"] = []obj{env, {"name": "BOREALIS_INSTALLATION_ID", "value": h.Installation}}
	check(true)
	container["env"] = []obj{env, {"name": "BOREALIS_INSTALLATION_ID", "value": q.ControllerPod}}
	check(false)
	container["env"] = []obj{env}
	q.Joined = nil
	t.Setenv(voterCatalogEnv, voterCatalogPath)
	check(true)
	for _, bad := range []struct {
		field obj
		name  string
		value any
	}{
		{mount, "readOnly", false}, {mount, "subPath", "..."},
		{volume, "hostPath", obj{"path": initialJournalPath, "type": "Directory"}},
		{container, "env", nil}, {container, "env", []obj{env, env}},
		{spec, "volumes", append(spec["volumes"].([]obj), obj{"name": "control", "hostPath": obj{"path": "/etc/borealis", "type": "Directory"}})},
		{container, "volumeMounts", append(container["volumeMounts"].([]obj), obj{"name": "shadow", "mountPath": clusterbootstrap.VoterSocket})},
	} {
		initial := bad.field[bad.name]
		bad.field[bad.name] = bad.value
		check(false)
		bad.field[bad.name] = initial
	}
}

func TestVoterReusedImageAlias(t *testing.T) {
	h, q := voterIdentityFixture(bootstrapHostFilesFixture())
	// The manifest selects an exact digest rebuilt at a prior revision.
	h.Import = clusterbootstrap.ImageReference("api-backend", strings.Repeat("1", 40))
	pod := voterPodFixture(h, q)
	status := pod["status"].(map[string]any)["containerStatuses"].([]map[string]any)[0]
	for _, trial := range []struct {
		reported, id string
		accept       bool
	}{
		{h.Import, h.Image, true},
		{h.Import, h.Image + "0", false},
		{clusterbootstrap.ImageReference("api-backend", q.Revision), h.Image, false},
		{h.Image, h.Image, true},
	} {
		status["image"], status["imageID"] = trial.reported, trial.id
		raw, err := json.Marshal(pod)
		if err != nil || h.controller(raw, q) != trial.accept {
			t.Fatal("observed image did not match authenticated inventory", trial)
		}
	}
}

func TestVoterJoinedDirectoryAndBoot(t *testing.T) {
	if os.Geteuid() != 0 || os.Getegid() != 0 {
		t.Skip("isolated root fixture required")
	}
	dir := t.TempDir()
	const unit = "etc/systemd/system/k3s.service"
	const link = "etc/systemd/system/multi-user.target.wants/k3s.service"
	for _, path := range []string{clusterbootstrap.VoterDirectory, bootstrapMutationRoot, filepath.Dir(link)} {
		if err := os.MkdirAll(filepath.Join(dir, path), 0750); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	voter := strings.TrimPrefix(clusterbootstrap.VoterDirectory, "/")
	if root.Chown(voter, 0, actionRuntimeID) != nil || root.Chmod(voter, 0750) != nil || !installedVoterPeer(root) {
		t.Fatal("prepared voter channel")
	}
	if joinedBootEnabled(root) {
		t.Fatal("manager existence confirms boot")
	}
	if root.WriteFile(unit, []byte("fixture"), 0644) != nil || root.Symlink("/"+unit, link) != nil || !joinedBootEnabled(root) {
		t.Fatal("settled boot")
	}
	listener, closeSocket, err := openVoterListener(filepath.Join(dir, voter), actionRuntimeID)
	if err != nil {
		t.Fatal(err)
	}
	defer closeSocket()
	defer listener.Close()
	if !installedVoterPeer(root) {
		t.Fatal("observation socket invalidated prepared directory")
	}
	if root.WriteFile(strings.TrimPrefix(memberFencePath, "/"), nil, 0600) != nil || joinedBootEnabled(root) {
		t.Fatal("retired member accepted")
	}
	if root.Mkdir(strings.TrimPrefix(initialJournalPath, "/"), 0700) != nil || installedVoterPeer(root) {
		t.Fatal("ambiguous founder custody")
	}
}
