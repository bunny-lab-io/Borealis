package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	_ "github.com/lib/pq"
)

type durableSessionTestWireGuard struct{}

func (durableSessionTestWireGuard) serverPublicKey() string { return "server-public" }
func (durableSessionTestWireGuard) buildPeerProfile(agentID string, virtualIP string, allowedPorts []int) map[string]any {
	return map[string]any{"agent_id": agentID, "allowed_ips": []string{virtualIP}, "allowed_ports": allowedPorts}
}
func (durableSessionTestWireGuard) upsertPeer(map[string]any) error       { return nil }
func (durableSessionTestWireGuard) removePeer(string, string) error       { return nil }
func (durableSessionTestWireGuard) reconcilePeers([]map[string]any) error { return nil }
func (durableSessionTestWireGuard) checkListenerHealth(int) map[string]any {
	return map[string]any{"healthy": true}
}
func (durableSessionTestWireGuard) checkPeerHealth(string) map[string]any {
	return map[string]any{"healthy": true, "peer_present": true}
}

type recordingVPNPeerSet struct {
	durableSessionTestWireGuard
	peers []map[string]any
}

func (r *recordingVPNPeerSet) reconcilePeers(peers []map[string]any) error {
	r.peers = peers
	return nil
}

func postgresVPNSessionTestService(db *sql.DB) *vpnTunnelService {
	auth := &authService{store: &postgresOperatorStore{db: db}}
	service := &vpnTunnelService{
		auth:            auth,
		scriptSigner:    &agentScriptSigner{},
		wg:              durableSessionTestWireGuard{},
		enginePrefix:    netip.MustParsePrefix(defaultWireGuardEngineIP),
		peerPrefix:      netip.MustParsePrefix(defaultWireGuardPeerCIDR),
		allowPorts:      []int{22, 47002},
		persistent:      true,
		ipLeases:        map[string]string{},
		keyLeases:       map[string]vpnClientKeys{},
		sessionsByAgent: map[string]*vpnSession{},
		sessionsByID:    map[string]*vpnSession{},
	}
	service.ready = sync.NewCond(&service.mu)
	return service
}

func TestVPNSessionStorePostgresReplicaConvergence(t *testing.T) {
	databaseURL := os.Getenv("BOREALIS_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("BOREALIS_TEST_DATABASE_URL not configured")
	}
	db, err := sql.Open("postgres", databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	agentID := "ci-durable-vpn-session"
	cleanup := func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM engine.device_vpn_sessions WHERE agent_id=$1`, agentID)
		_, _ = db.ExecContext(context.Background(), `DELETE FROM engine.device_vpn_ip_leases WHERE agent_id=$1`, agentID)
		_, _ = db.ExecContext(context.Background(), `DELETE FROM engine.device_vpn_key_leases WHERE agent_id=$1`, agentID)
	}
	cleanup()
	defer cleanup()

	first := postgresVPNSessionTestService(db)
	second := postgresVPNSessionTestService(db)
	type connectResult struct {
		payload map[string]any
		err     error
	}
	results := make(chan connectResult, 2)
	for _, service := range []*vpnTunnelService{first, second} {
		go func(runtime *vpnTunnelService) {
			payload, connectErr := runtime.connect(ctx, vpnConnectRequest{AgentID: agentID, OperatorID: "ci-admin", RequiredPorts: []int{5900}})
			results <- connectResult{payload: payload, err: connectErr}
		}(service)
	}
	left := <-results
	right := <-results
	if left.err != nil || right.err != nil {
		t.Fatalf("concurrent connect failed: left=%v right=%v", left.err, right.err)
	}
	if cleanText(left.payload["tunnel_id"]) == "" || cleanText(left.payload["tunnel_id"]) != cleanText(right.payload["tunnel_id"]) {
		t.Fatalf("replicas diverged on tunnel identity: left=%v right=%v", left.payload["tunnel_id"], right.payload["tunnel_id"])
	}
	if cleanText(left.payload["virtual_ip"]) != cleanText(right.payload["virtual_ip"]) {
		t.Fatalf("replicas diverged on virtual IP: left=%v right=%v", left.payload["virtual_ip"], right.payload["virtual_ip"])
	}

	tunnelID := cleanText(left.payload["tunnel_id"])
	t.Run("shared API prepares shell without confirming the worker path", func(t *testing.T) {
		t.Setenv("BOREALIS_CLUSTER_EDGE_VIP", "192.168.3.10")
		connector := goRemoteShellTunnelConnector{service: second}
		payload, status, failure := connector.connectTunnel(ctx, httptest.NewRequest(http.MethodPost, "https://engine.example.test/api/shell/establish", nil), agentID, "ci-admin")
		if status != http.StatusOK || failure != nil || cleanText(payload["tunnel_id"]) != tunnelID {
			t.Fatalf("shared API failed to prepare existing tunnel, status=%d", status)
		}
		session, err := first.loadPersistentSession(ctx, agentID)
		if err != nil || session == nil || !session.LastTransportConfirmedAt.IsZero() {
			t.Fatal("preparing the shell incorrectly confirmed the worker to Agent path")
		}
	})
	ready := second.recordAgentReady(ctx, agentID, tunnelID, []int{22, 5900}, "ci_ready", "running", cleanText(left.payload["virtual_ip"]))
	if ready == nil {
		t.Fatal("second replica could not record readiness")
	}
	loaded, err := first.loadPersistentSession(ctx, agentID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.LastAgentReadyTunnelID != tunnelID || loaded.LastAgentReadyReason != "ci_ready" {
		t.Fatalf("first replica did not observe readiness: %#v", loaded)
	}

	leftCopy, err := first.loadPersistentSession(ctx, agentID)
	if err != nil {
		t.Fatal(err)
	}
	rightCopy, err := second.loadPersistentSession(ctx, agentID)
	if err != nil {
		t.Fatal(err)
	}
	leftCopy.LastAgentReadyReason = "left"
	rightCopy.LastAgentReadyReason = "right"
	if err := first.savePersistentSession(ctx, leftCopy, leftCopy.Generation); err != nil {
		t.Fatal(err)
	}
	if err := second.savePersistentSession(ctx, rightCopy, rightCopy.Generation); !errors.Is(err, errVPNSessionGenerationConflict) {
		t.Fatalf("stale replica update did not conflict: %v", err)
	}

	observed := vpnPeerLease{agentID: agentID, virtualIP: leftCopy.VirtualIP, publicKey: leftCopy.ClientPublicKey, tunnelID: leftCopy.TunnelID}
	staleProof := observed
	staleProof.tunnelID = "old-" + leftCopy.TunnelID
	rotatedKey := observed
	rotatedKey.publicKey = "previous-key"
	if err := confirmPersistentPeerHealth(ctx, db, []vpnPeerLease{staleProof, rotatedKey}); err != nil {
		t.Fatal(err)
	}
	stale, err := second.loadPersistentSession(ctx, agentID)
	if err != nil || !stale.LastTransportConfirmedAt.IsZero() {
		t.Fatal("stale tunnel marked current session healthy", err)
	}
	capture := &recordingVPNPeerSet{}
	first.wg = capture
	if _, err := db.ExecContext(ctx, `UPDATE engine.device_vpn_ip_leases SET virtual_ip=$2 WHERE agent_id=$1`, agentID, "192.0.2.99/32"); err != nil {
		t.Fatal(err)
	}
	if err := first.reconcilePersistentPeers(ctx, db); err != nil {
		t.Fatal(err)
	}
	for _, peer := range capture.peers {
		if peer["agent_id"] == agentID {
			t.Fatal("published a peer with a mismatched address lease")
		}
	}
	if err := confirmPersistentPeerHealth(ctx, db, []vpnPeerLease{observed}); err != nil {
		t.Fatal(err)
	}
	if current, err := second.loadPersistentSession(ctx, agentID); err != nil || !current.LastTransportConfirmedAt.IsZero() {
		t.Fatal("confirmed an obsolete address lease", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE engine.device_vpn_ip_leases SET virtual_ip=$2 WHERE agent_id=$1`, agentID, observed.virtualIP); err != nil {
		t.Fatal(err)
	}
	if err := first.reconcilePersistentPeers(ctx, db); err != nil {
		t.Fatal(err)
	}
	confirmed, err := second.loadPersistentSession(ctx, agentID)
	if err != nil {
		t.Fatal(err)
	}
	if confirmed.LastTransportConfirmedAt.IsZero() {
		t.Fatal("edge-owner confirmation did not converge")
	}
}

type observedVPNPeerSet struct {
	durableSessionTestWireGuard
	applied chan struct{}
}

func (w observedVPNPeerSet) reconcilePeers([]map[string]any) error {
	select {
	case w.applied <- struct{}{}:
	default:
	}
	return nil
}

func TestVPNPeerReconciliationPostgresAfterPrimaryLoss(t *testing.T) {
	dsn := os.Getenv("BOREALIS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("BOREALIS_TEST_DATABASE_URL not configured")
	}
	endpoint, err := url.Parse(dsn)
	if err != nil || endpoint.Host == "" {
		t.Fatal("expected PostgreSQL TCP URL")
	}
	proxy := newPostgresBlackholeProxy(t, endpoint.Host)
	endpoint.Host = proxy.listener.Addr().String()
	cfg := gatewayConfig{DatabaseURL: endpoint.String(), DBConnectTimeout: time.Second, DBMaxOpenConns: 1, DBMaxIdleConns: 1}
	db, err := openPostgresPool(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	// Tear down sockets before waiting for an unhealthy driver's pool to close.
	defer db.Close()
	defer func() {
		proxy.mu.Lock()
		defer proxy.mu.Unlock()
		for _, conn := range proxy.sockets {
			_ = conn.Close()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	s := postgresVPNSessionTestService(db)
	s.loadLeases(ctx)
	w := observedVPNPeerSet{applied: make(chan struct{}, 1)}
	s.wg = w
	t.Setenv("BOREALIS_CLUSTER_EDGE_VIP", "192.168.3.10")
	if err := s.startClusterPeerReconciler(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	select {
	case <-w.applied:
	case <-ctx.Done():
		t.Fatal("initial peer inventory missing")
	}
	proxy.blocked.Store(true)
	select {
	case <-proxy.firstDrop:
	case <-ctx.Done():
		t.Fatal("no outstanding database request")
	}
	proxy.blocked.Store(false)
	// The lost request will never receive a reply. Subsequent connections work.
	select {
	case <-w.applied:
	case <-ctx.Done():
		t.Fatal("peer reconciliation never resumed after losing the writer connection")
	}
}
