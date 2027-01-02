package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func testWireGuardRuntime(t *testing.T) *wireGuardRuntime {
	t.Helper()
	enginePrefix := netip.MustParsePrefix("10.255.0.1/32")
	peerPrefix := netip.MustParsePrefix("10.255.0.0/16")
	return &wireGuardRuntime{
		port:           defaultWireGuardPort,
		enginePrefix:   enginePrefix,
		peerPrefix:     peerPrefix,
		allowPorts:     []int{47002, 5900, 22},
		privateKeyPath: filepath.Join(t.TempDir(), "server.key"),
		publicKeyPath:  filepath.Join(t.TempDir(), "server.pub"),
		configRoot:     t.TempDir(),
		interfaceName:  defaultWireGuardInterface,
		managedPeers:   map[string]map[string]any{},
	}
}

func TestWireGuardPeerHealthRejectsStaleHandshake(t *testing.T) {
	runtime := testWireGuardRuntime(t)
	publicKey := "peer-public-key"
	handshakeAt := time.Now().Add(-2 * defaultVPNHandshakeMaxAge).Unix()
	runtime.commandRunner = func(args []string) (int, string, string) {
		if len(args) == 4 && args[1] == "show" && args[3] == "peers" {
			return 0, publicKey, ""
		}
		if len(args) == 4 && args[1] == "show" && args[3] == "latest-handshakes" {
			return 0, publicKey + " " + strconv.FormatInt(handshakeAt, 10), ""
		}
		return 0, "", ""
	}

	health := runtime.checkPeerHealth(publicKey)
	if boolFromAny(health["healthy"]) || cleanText(health["reason"]) != "handshake_stale" {
		t.Fatalf("stale handshake accepted: %#v", health)
	}
}

func TestWireGuardRuntimeRejectsBroadAllowedIPsBeforeCommand(t *testing.T) {
	runtime := testWireGuardRuntime(t)
	commandCount := 0
	runtime.commandRunner = func(args []string) (int, string, string) {
		commandCount++
		return 0, "", ""
	}

	err := runtime.upsertPeer(map[string]any{
		"agent_id":    "agent-1",
		"public_key":  "peer-public-key-1",
		"allowed_ips": []string{"10.255.0.0/16"},
	})

	if err == nil || !strings.Contains(err.Error(), "ipv4_32") {
		t.Fatalf("expected /32 validation error, got %v", err)
	}
	if commandCount != 0 {
		t.Fatalf("invalid peer touched command path %d time(s)", commandCount)
	}
}

func TestWireGuardRuntimePrefixesRejectUnsafeOverlayConfig(t *testing.T) {
	t.Setenv("BOREALIS_WIREGUARD_ENGINE_VIRTUAL_IP", "10.255.0.1/32")
	t.Setenv("BOREALIS_WIREGUARD_PEER_NETWORK", "0.0.0.0/0")

	enginePrefix, peerPrefix := parseWireGuardRuntimePrefixes()

	if enginePrefix.String() != defaultWireGuardEngineIP {
		t.Fatalf("unsafe peer network should keep default engine prefix, got %s", enginePrefix)
	}
	if peerPrefix.String() != defaultWireGuardPeerCIDR {
		t.Fatalf("unsafe peer network should fall back to default peer prefix, got %s", peerPrefix)
	}
}

func TestWireGuardRuntimePrefixesAcceptPrivateContainedOverlayConfig(t *testing.T) {
	t.Setenv("BOREALIS_WIREGUARD_ENGINE_VIRTUAL_IP", "192.168.200.1/32")
	t.Setenv("BOREALIS_WIREGUARD_PEER_NETWORK", "192.168.200.0/24")

	enginePrefix, peerPrefix := parseWireGuardRuntimePrefixes()

	if enginePrefix.String() != "192.168.200.1/32" {
		t.Fatalf("expected custom engine prefix, got %s", enginePrefix)
	}
	if peerPrefix.String() != "192.168.200.0/24" {
		t.Fatalf("expected custom peer prefix, got %s", peerPrefix)
	}
}

func TestVPNSessionPayloadIncludesEngineWireGuardFallback(t *testing.T) {
	t.Setenv("BOREALIS_PUBLIC_WIREGUARD_HOST", "borealis.example.com")
	t.Setenv("BOREALIS_PUBLIC_WIREGUARD_PORT", "30000")
	t.Setenv("BOREALIS_ENGINE_IP_FALLBACK", "192.168.3.252")
	session := &vpnSession{
		TunnelID:         "tunnel-1",
		AgentID:          "agent-1",
		VirtualIP:        "10.255.0.35/32",
		ClientPrivateKey: "client-private",
		ClientPublicKey:  "client-public",
		Operators:        map[string]struct{}{},
	}

	payload := session.payload(false)
	if got := cleanText(payload["endpoint"]); got != "borealis.example.com:30000" {
		t.Fatalf("unexpected primary endpoint: %s", got)
	}
	if got := cleanText(payload["fallback_endpoint"]); got != "192.168.3.252:30000" {
		t.Fatalf("unexpected fallback endpoint: %s", got)
	}
}

func TestNormalizeVPNEndpointHostBoundsPersistedHeaderValue(t *testing.T) {
	if got := normalizeVPNEndpointHost(" [fd00::10] "); got != "fd00::10" {
		t.Fatalf("IPv6 endpoint not normalized: %q", got)
	}
	for _, invalid := range []string{"engine.example/evil", strings.Repeat("x", 254), "engine example"} {
		if got := normalizeVPNEndpointHost(invalid); got != "" {
			t.Fatalf("invalid endpoint accepted: %q", got)
		}
	}
}

func TestVPNTunnelAllocateVirtualIPSkipsPeerNetworkAddress(t *testing.T) {
	service := &vpnTunnelService{
		enginePrefix:    netip.MustParsePrefix("10.255.0.1/32"),
		peerPrefix:      netip.MustParsePrefix("10.255.0.0/16"),
		ipLeases:        map[string]string{},
		sessionsByAgent: map[string]*vpnSession{},
	}

	virtualIP, err := service.allocateVirtualIPLocked("agent-1")
	if err != nil {
		t.Fatalf("allocate virtual IP failed: %v", err)
	}
	if virtualIP != "10.255.0.2/32" {
		t.Fatalf("expected first usable peer IP after network and engine addresses, got %s", virtualIP)
	}
}

func TestVPNTunnelAllocateVirtualIPReplacesReservedLease(t *testing.T) {
	service := &vpnTunnelService{
		enginePrefix:    netip.MustParsePrefix("10.255.0.1/32"),
		peerPrefix:      netip.MustParsePrefix("10.255.0.0/16"),
		ipLeases:        map[string]string{"agent-1": "10.255.0.0/32"},
		sessionsByAgent: map[string]*vpnSession{},
	}

	virtualIP, err := service.allocateVirtualIPLocked("agent-1")
	if err != nil {
		t.Fatalf("allocate virtual IP failed: %v", err)
	}
	if virtualIP != "10.255.0.2/32" {
		t.Fatalf("expected reserved lease replacement, got %s", virtualIP)
	}
}

func TestWireGuardRuntimeRejectsReservedAllowedIP(t *testing.T) {
	runtime := testWireGuardRuntime(t)
	commandCount := 0
	runtime.commandRunner = func(args []string) (int, string, string) {
		commandCount++
		return 0, "", ""
	}

	err := runtime.upsertPeer(map[string]any{
		"agent_id":    "agent-1",
		"public_key":  "peer-public-key-1",
		"allowed_ips": []string{"10.255.0.0/32"},
	})

	if err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("expected reserved allowed IP rejection, got %v", err)
	}
	if commandCount != 0 {
		t.Fatalf("reserved peer touched command path %d time(s)", commandCount)
	}
}

func TestWireGuardRuntimeRejectsDuplicateAllowedIPAndPublicKey(t *testing.T) {
	runtime := testWireGuardRuntime(t)
	runtime.managedPeers["agent-1"] = map[string]any{
		"agent_id":    "agent-1",
		"public_key":  "peer-public-key-1",
		"allowed_ips": []string{"10.255.0.2/32"},
	}

	_, err := runtime.validatePeerPolicyLocked(
		"agent-2",
		"peer-public-key-2",
		[]string{"10.255.0.2/32"},
		runtime.occupiedPeerPolicyLocked("agent-2"),
	)
	if err == nil || !strings.Contains(err.Error(), "already_assigned") {
		t.Fatalf("expected duplicate allowed IP rejection, got %v", err)
	}

	_, err = runtime.validatePeerPolicyLocked(
		"agent-2",
		"peer-public-key-1",
		[]string{"10.255.0.3/32"},
		runtime.occupiedPeerPolicyLocked("agent-2"),
	)
	if err == nil || !strings.Contains(err.Error(), "public_key_already_assigned") {
		t.Fatalf("expected duplicate public key rejection, got %v", err)
	}
}

func TestWireGuardRuntimeCreatesGroupWritableKeys(t *testing.T) {
	runtime := testWireGuardRuntime(t)
	runtime.privateKeyPath = filepath.Join(t.TempDir(), "secrets", "server_private.key")
	runtime.publicKeyPath = filepath.Join(filepath.Dir(runtime.privateKeyPath), "server_public.key")

	privateKey, publicKey := runtime.ensureServerKeys()
	if privateKey == "" || publicKey == "" {
		t.Fatalf("expected generated WireGuard key pair")
	}
	assertFileMode(t, filepath.Dir(runtime.privateKeyPath), 0o770)
	assertFileMode(t, runtime.privateKeyPath, 0o640)
	assertFileMode(t, runtime.publicKeyPath, 0o640)
}

func TestWireGuardRuntimeCreatesGroupWritableConfig(t *testing.T) {
	runtime := testWireGuardRuntime(t)
	runtime.interfaceName = "test-edge"
	runtime.serverPrivate = "test-private-key"
	runtime.commandRunner = func(args []string) (int, string, string) {
		if len(args) >= 3 && filepath.Base(args[0]) == "wg" && args[1] == "show" {
			return 1, "", "missing interface"
		}
		if len(args) >= 5 && filepath.Base(args[0]) == "ip" && args[1] == "link" && args[2] == "show" {
			return 1, "", "missing interface"
		}
		return 0, "", ""
	}

	if err := runtime.ensureListenerLocked(); err != nil {
		t.Fatalf("ensureListenerLocked returned error: %v", err)
	}

	assertFileMode(t, runtime.configRoot, 0o770)
	assertFileMode(t, filepath.Join(runtime.configRoot, runtime.interfaceName+".conf"), 0o640)
}

func TestWireGuardRuntimeRepairsSharedConfigModeBeforeExistingListener(t *testing.T) {
	runtime := testWireGuardRuntime(t)
	if err := os.Chmod(runtime.configRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	runtime.commandRunner = func([]string) (int, string, string) {
		return 0, "", ""
	}

	if err := runtime.ensureListenerLocked(); err != nil {
		t.Fatalf("ensureListenerLocked returned error: %v", err)
	}

	assertFileMode(t, runtime.configRoot, 0o770)
}

func TestWireGuardRuntimeInstallsDefaultDenyFirewallChains(t *testing.T) {
	runtime := testWireGuardRuntime(t)
	var calls [][]string
	runtime.commandRunner = func(args []string) (int, string, string) {
		copied := append([]string{}, args...)
		calls = append(calls, copied)
		if len(args) >= 3 && args[1] == "-C" {
			return 1, "", "missing"
		}
		return 0, "", ""
	}

	if err := runtime.ensureLinuxFirewallLocked(); err != nil {
		t.Fatalf("ensureLinuxFirewallLocked returned error: %v", err)
	}

	for _, expected := range [][]string{
		{"iptables", "-F", wireGuardInputChain},
		{"iptables", "-A", wireGuardInputChain, "-m", "conntrack", "--ctstate", "INVALID", "-m", "comment", "--comment", "borealis wg drop invalid ingress", "-j", "DROP"},
		{"iptables", "-A", wireGuardInputChain, "-s", "10.255.0.0/16", "-m", "comment", "--comment", "borealis deny agent host ingress", "-j", "DROP"},
		{"iptables", "-A", wireGuardForwardChain, "-m", "conntrack", "--ctstate", "INVALID", "-m", "comment", "--comment", "borealis wg drop invalid forward", "-j", "DROP"},
		{"iptables", "-A", wireGuardForwardChain, "-i", defaultWireGuardInterface, "-o", defaultWireGuardInterface, "-m", "comment", "--comment", "borealis deny agent lateral wg", "-j", "DROP"},
		{"iptables", "-A", wireGuardForwardChain, "-s", "10.255.0.0/16", "-m", "comment", "--comment", "borealis deny agent forwarding", "-j", "DROP"},
		{"iptables", "-I", "INPUT", "1", "-i", defaultWireGuardInterface, "-j", wireGuardInputChain},
		{"iptables", "-I", "FORWARD", "1", "-i", defaultWireGuardInterface, "-j", wireGuardForwardChain},
	} {
		if !containsCommandSuffix(calls, expected) {
			t.Fatalf("missing firewall command %v in %#v", expected, calls)
		}
	}
}

func assertFileMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("mode %s = %o, want %o", path, got, want)
	}
}

func containsCommandSuffix(calls [][]string, expected []string) bool {
	for _, call := range calls {
		if len(call) != len(expected) {
			continue
		}
		matched := true
		for index := range expected {
			actual := call[index]
			if index == 0 {
				actual = filepath.Base(actual)
			}
			if actual != expected[index] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func TestClusterWireGuardUsesOwnerListener(t *testing.T) {
	t.Setenv("BOREALIS_CLUSTER_EDGE_VIP", "192.168.3.10")
	w := testWireGuardRuntime(t)
	// No API-side creation is possible underneath an ordinary file.
	w.configRoot = filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(w.configRoot, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		out         string
		code        int
		ready, fail bool
	}{
		{"standby", 0, false, false}, {"interface: " + w.interfaceName + "\n  public key: fixture", 0, true, false},
		{"standby", 1, false, true}, {"", 0, false, true},
	} {
		socket := filepath.Join(t.TempDir(), "wg.sock")
		l, err := net.Listen("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("BOREALIS_WIREGUARD_CONTROL_SOCKET", socket)
		handled := make(chan error, 1)
		go func() {
			c, err := l.Accept()
			if err != nil {
				handled <- err
				return
			}
			defer c.Close()
			var request map[string]any
			if err = json.NewDecoder(c).Decode(&request); err == nil && request["command"] != "status" {
				err = fmt.Errorf("unexpected command %v", request["command"])
			}
			if err == nil {
				err = json.NewEncoder(c).Encode(map[string]any{"returncode": tc.code, "stdout": tc.out})
			}
			handled <- err
		}()
		ready, err := w.peerListenerReadyLocked()
		l.Close()
		if h := <-handled; h != nil {
			t.Fatal(h)
		}
		if ready != tc.ready || (err != nil) != tc.fail {
			t.Errorf("status %q exit %d: ready=%v err=%v", tc.out, tc.code, ready, err)
		}
	}
}

func TestClusterWireGuardRejectsVolatileSession(t *testing.T) {
	t.Setenv("BOREALIS_CLUSTER_EDGE_VIP", "192.168.3.10")
	service := &vpnTunnelService{}
	if _, err := service.connect(context.Background(), vpnConnectRequest{AgentID: "endpoint"}); err == nil {
		t.Fatal("accepted cluster tunnel without a shared session store")
	}
}

func TestWireGuardReconciliationRetriesUnknownInventoryAndFailedRemoval(t *testing.T) {
	w := testWireGuardRuntime(t)
	keys, err := generateWireGuardKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	w.managedPeers["old"] = map[string]any{"public_key": keys.Public}
	mode := "list failure"
	removes := 0
	w.commandRunner = func(a []string) (int, string, string) {
		if len(a) == 4 && a[1] == "show" && a[3] == "peers" {
			if mode == "list failure" {
				return 1, "", "read failed"
			}
			return 0, keys.Public, ""
		}
		if len(a) == 6 && a[5] == "remove" {
			removes++
			if mode == "remove failure" {
				return 1, "", "failed"
			}
		}
		return 0, "", ""
	}
	for _, step := range []string{"list failure", "remove failure", "success"} {
		mode = step
		err := w.reconcilePeers(nil)
		if (err != nil) != (step != "success") {
			t.Fatalf("%s: %v", step, err)
		}
		if _, ok := w.managedPeers["old"]; ok != (step != "success") {
			t.Fatalf("lost removal state at %s", step)
		}
	}
	if removes != 2 {
		t.Fatalf("expected failed removal followed by retry, got %d", removes)
	}
}

func protectedPeerFixture(t *testing.T, pool *sql.DB) (*vpnTunnelService, string) {
	t.Helper()
	home := t.TempDir()
	root := filepath.Join(home, "wireguard-tunnel")
	keys, socket := filepath.Join(root, "secrets"), filepath.Join(root, "run", "control.sock")
	t.Setenv("BOREALIS_ENGINE_CERT_ROOT", home)
	t.Setenv("BOREALIS_WIREGUARD_KEY_ROOT", keys)
	t.Setenv("BOREALIS_WIREGUARD_CONFIG_ROOT", filepath.Join(root, "config"))
	t.Setenv("BOREALIS_WIREGUARD_CONTROL_SOCKET", socket)
	t.Setenv("BOREALIS_WIREGUARD_PERSISTENT", "true")
	t.Setenv("BOREALIS_WIREGUARD_SERVER_PUBLIC_KEY", "")
	t.Setenv("BOREALIS_CLUSTER_EDGE_VIP", "")
	t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "1")
	pair, err := generateWireGuardKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	b := initialWireGuardBinding{Read: observationPresent, UID: newClusterUUID(), PublicDigest: initialWireGuardDigest(pair)}
	auth := &authService{store: &postgresOperatorStore{db: pool}, initialWireGuard: b}
	for _, dir := range []string{keys, filepath.Dir(socket)} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for name, v := range map[string]string{"server_private.key": pair.Private, "server_public.key": pair.Public} {
		if err := os.WriteFile(filepath.Join(keys, name), []byte(v+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	service := newVPNTunnelService(auth)
	w, err := service.protectedPeerRuntime()
	if err != nil || w.serverPublic != pair.Public || w.serverPrivate != "" || !clusterWireGuardAPI(auth) {
		t.Fatal("direct edge did not use projected identity", err)
	}
	return service, socket
}

// Exercise the actual installed SQL shape under the current singleton grant.
func testProtectedPeerAuthority(t *testing.T, source, pool *sql.DB) {
	t.Helper()
	s, _ := protectedPeerFixture(t, pool)
	// Deliberately split the SQL addresses after an otherwise valid Direct grant.
	ctx := t.Context()
	if _, err := source.ExecContext(ctx, "UPDATE engine.cluster_state SET control_plane_vip='192.168.90.248' WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := source.ExecContext(ctx, "UPDATE engine.cluster_state SET control_plane_vip=NULL WHERE id=1"); err != nil {
			t.Error(err)
		}
	}()
	if _, err := s.verifyProtectedEdge(ctx, pool); !errors.Is(err, errProtectedWireGuard) {
		t.Fatal("split VIP accepted", err)
	}
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	check := func(vip string, want bool) {
		var got bool
		if err := tx.QueryRowContext(ctx, protectedEdgeSQL, vip).Scan(&got); err != nil || got != want {
			t.Fatal("edge binding", got, err)
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE engine.cluster_state SET control_plane_vip=NULL,edge_vip=NULL WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	check("", true)
	const retained = "192.168.90.248"
	check(retained, false)
	if _, err := tx.ExecContext(ctx, "UPDATE engine.cluster_state SET control_plane_vip=$1,edge_vip=$1 WHERE id=1", retained); err != nil {
		t.Fatal(err)
	}
	check(retained, true)
	check("", false)
}

func TestWGDirect(t *testing.T) {
	pool := sql.OpenDB(protectedConnector{})
	defer pool.Close()
	s, socket := protectedPeerFixture(t, pool)
	w := s.wg.(*wireGuardRuntime)
	w.commandRunner = func([]string) (int, string, string) { t.Fatal("local command"); return 1, "", "" }
	if w.ensureListenerLocked() == nil {
		t.Fatal("API owns listener")
	}
	if _, err := os.Stat(w.configRoot); !os.IsNotExist(err) {
		t.Fatal("local listener configuration")
	}
	if _, err := s.connect(t.Context(), vpnConnectRequest{AgentID: "fixture"}); !errors.Is(err, errExpansionHeld) {
		t.Fatal("unavailable SQL fell through to local session", err)
	}
	if err := s.startClusterPeerReconciler(t.Context(), gatewayConfig{}); err == nil {
		t.Fatal("unguarded peer observer")
	}
	if !s.sharedOwnerTransportConfirmed(&vpnSession{LastTransportConfirmedAt: time.Now()}, time.Now()) {
		t.Fatal("direct edge confirmation")
	}
	// Verifies route selection before request validation. No Agent connection.
	probe := func(want int) {
		rec := httptest.NewRecorder()
		edgeShellHandler(s.auth, nil, s).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", nil))
		if rec.Code != want {
			t.Fatalf("shell route %d, want %d", rec.Code, want)
		}
	}
	probe(400)
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	peer := vpnPeerLease{publicKey: "agent-key", virtualIP: "10.255.0.8/32"}
	status := "interface: " + w.interfaceName + "\n  public key: " + w.serverPublic + "\npeer: " + peer.publicKey + "\n  allowed ips: " + peer.virtualIP
	for _, body := range []string{status, strings.Replace(status, w.serverPublic, "foreign", 1), "standby"} {
		done := make(chan error, 1)
		go func() {
			for range 2 {
				conn, e := ln.Accept()
				if e != nil {
					done <- e
					return
				}
				var req map[string]any
				e = json.NewDecoder(conn).Decode(&req)
				if e == nil && req["command"] != "status" {
					e = errors.New("unexpected daemon mutation")
				}
				if e == nil {
					e = json.NewEncoder(conn).Encode(map[string]any{"returncode": 0, "stdout": body})
				}
				conn.Close()
				if e != nil {
					done <- e
					return
				}
			}
			done <- nil
		}()
		ready, err := w.peerListenerReadyLocked()
		route := edgeShellPeerPresent(t.Context(), peer, w)
		if ready != (status == body) || (err == nil) != ready || route != ready {
			t.Fatal("listener identity or ownership")
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("BOREALIS_WIREGUARD_CONTROL_SOCKET", "")
	probe(503)
	if code, _, _ := w.runCommand([]string{"wg", "show", w.interfaceName}); code == 0 {
		t.Fatal("missing socket")
	}
	t.Setenv("BOREALIS_WIREGUARD_CONTROL_SOCKET", socket)
	s.persistent = false
	s.sessionsByAgent["fixture"] = &vpnSession{AgentID: "fixture", State: "active"}
	if s.sharedSession(t.Context(), "fixture") != nil || s.requestAgentStart(t.Context(), "fixture", true, "", nil) != nil || s.disconnect(t.Context(), "fixture", "", true) {
		t.Fatal("volatile peer used")
	}
	if err := os.Remove(w.privateKeyPath); err != nil {
		t.Fatal(err)
	}
	s.auth.initialWireGuard = initialWireGuardBinding{}
	if v := newVPNTunnelService(s.auth).wg.(*wireGuardRuntime); !v.protected || v.serverPublic != "" || v.serverPrivate != "" {
		t.Fatal("missing key fallback")
	}
	if _, err := os.Stat(w.privateKeyPath); !os.IsNotExist(err) {
		t.Fatal("regenerated local keys")
	}
}
