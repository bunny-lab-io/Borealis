package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestProtectedAPIKeyObservation(t *testing.T) {
	src, p := testLaunchObservation(t)
	t.Setenv("BOREALIS_OPERATOR_SECRET", strings.Repeat("isolated", 8))
	t.Setenv("BOREALIS_ENGINE_POD_UID", p.PodUID)
	t.Setenv("BOREALIS_ENGINE_POD_NAME", "backend-1")
	t.Setenv("BOREALIS_ENGINE_NODE_NAME", "borealis-node-01")
	t.Setenv("BOREALIS_INSTALLATION_ID", p.Origin.Installation)
	t.Setenv("BOREALIS_ENGINE_SOURCE_SHA", p.Revision)
	status := &coldAPIStatus{node: "borealis-node-01"}
	startup := &initialControllerStartup{holder: p.Holder, boundary: childOwnership{}, deploymentUID: p.ControllerUID, apiStatus: status,
		launch: func(context.Context, *clusterController, string, protectedLaunchTarget) (protectedLaunchProof, error) {
			return p, nil
		}}
	controller := clusterController{startup: startup, holder: p.Holder, runner: &kubernetesClusterStepRunner{protected: src}}
	handler := controller.healthServer().Handler
	const address = "10.42.0.11"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = address + ":45431"
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	c, err := newClusterSSHSourceBrokerClientFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	c.peers = func(context.Context) ([]string, error) { return []string{server.URL}, nil }
	var a initialAuthority
	a.Seed.ClusterID = p.Origin.Installation
	a.Member.Name = "borealis-node-01"
	a.WireGuard = p.WireGuard
	pod := func(name, uid, ip string) map[string]any {
		return map[string]any{
			"metadata": map[string]any{"uid": uid, "name": name}, "status": map[string]any{"podIP": ip},
		}
	}
	actual := pod("backend-1", p.PodUID, address)
	key := &goAegisService{}
	defer observeAPIKey(gatewayConfig{protected: src, initialWireGuard: p.WireGuard}, key)()
	observe := func(expected initialWireGuardBinding) protectedObservation {
		t.Helper()
		o, err := c.protectedObservation(context.Background(), p.Role)
		if err != nil {
			t.Fatal(err)
		}
		if o.Request.Wire != expected {
			t.Fatal("wire identity does not match current key state")
		}
		return o
	}
	observe(initialWireGuardBinding{})
	if status.matches(actual, a, p.Revision, time.Now()) {
		t.Fatal("locked API advertised an active key")
	}
	// Distinguish these two sends at the protocol's millisecond resolution.
	time.Sleep(time.Until(time.UnixMilli(time.Now().UnixMilli() + 1)))
	key.mu.Lock()
	key.key = bytes.Repeat([]byte{1}, aegisKeyLength)
	key.mu.Unlock()
	defer key.clearActiveKey()
	// Request equality must survive serialization in both directions.
	o := observe(p.WireGuard)
	if o.PairReady {
		t.Fatal("API advertised expansion without a WAL witness")
	}
	now := time.Now()
	if err = o.adopt(&expansionWriter{runtime: new(expansionRuntime), origin: p.Origin}, nil, now); err != nil {
		t.Fatal(err)
	}
	// Reports are broadcast to controller peers. A newer sibling report must
	// neither displace local proof nor prevent the next local veto.
	for _, wire := range []initialWireGuardBinding{{}, p.WireGuard} {
		peer := o.Request
		peer.Target = protectedLaunchTarget{"backend-2", newClusterUUID(), "borealis-node-02"}
		peer.Wire, peer.Challenge = wire, newClusterUUID()
		peer.Expires++
		body, err := sealInternalObservation(c.requestCipher, protectedControllerPath, peer)
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, protectedControllerPath, bytes.NewReader(body))
		request.RemoteAddr = "10.42.0.12:45431"
		request.Header.Set("Content-Type", "application/octet-stream")
		handler.ServeHTTP(httptest.NewRecorder(), request)
		if !status.matches(actual, a, p.Revision, now) {
			t.Fatal("remote API masked the selected local API")
		}
	}
	probe := o.Request
	probe.Wire = initialWireGuardBinding{}
	probe.KeyReported = false
	probe.Expires++
	status.record(probe, address)
	if !status.matches(actual, a, p.Revision, now) {
		t.Fatal("fresh observation rejected")
	}
	if status.matches(actual, a, p.Revision, time.UnixMilli(o.Request.Expires)) ||
		status.matches(actual, a, strings.Repeat("d", 40), now) ||
		status.matches(pod("backend-2", p.PodUID, address), a, p.Revision, now) ||
		status.matches(pod("backend-1", p.ControllerUID, address), a, p.Revision, now) ||
		status.matches(pod("backend-1", p.PodUID, "10.42.0.12"), a, p.Revision, now) {
		t.Fatal("stale or mismatched API process accepted")
	}
	for _, change := range []func(*initialAuthority){
		func(w *initialAuthority) { w.Seed.ClusterID = p.NodeID },
		func(w *initialAuthority) { w.Member.Name = "borealis-node-02" },
		func(w *initialAuthority) { w.WireGuard.UID = p.ControllerUID },
	} {
		other := a
		change(&other)
		if status.matches(actual, other, p.Revision, now) {
			t.Fatal("other authority accepted")
		}
	}
	key.clearActiveKey()
	locked := observe(initialWireGuardBinding{})
	if status.matches(actual, a, p.Revision, time.Now()) {
		t.Fatal("relocked status retained a prior key")
	}

	// An old key advertisement can remain in transit after the client relocks.
	// It must lose to the locked observation even if both share a clock tick.
	for _, exp := range []int64{locked.Request.Expires - 1, locked.Request.Expires} {
		old := o.Request
		old.Expires = exp
		if !old.valid(p, time.Now()) {
			t.Fatal("delayed control not independently current")
		}
		wire, err := sealInternalObservation(c.requestCipher, protectedControllerPath, old)
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, protectedControllerPath, bytes.NewReader(wire))
		request.RemoteAddr = address + ":45431"
		request.Header.Set("Content-Type", "application/octet-stream")
		handler.ServeHTTP(httptest.NewRecorder(), request)
		if status.matches(actual, a, p.Revision, time.Now()) {
			t.Fatal("delayed request advertised the previous key")
		}
	}

	// A message from another Pod must not reset the observation ordering
	// during rollout and allow an older local advertisement to win.
	other := o.Request
	other.Expires = locked.Request.Expires - 2
	other.Target.PodUID = p.ControllerUID
	status.record(other, "10.42.0.12")
	prior := o.Request
	prior.Expires = locked.Request.Expires - 1
	status.record(prior, address)
	if status.matches(actual, a, p.Revision, time.Now()) {
		t.Fatal("other Pod reset key observation ordering")
	}
}
