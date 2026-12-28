package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestEdgeShellApproval(t *testing.T) {
	signer := testAgentJWTSigner(t)
	site := int64(7)
	d := remoteOpsSessionDevice{GUID: strings.ToUpper(newClusterUUID()), AgentID: "fixture", SiteID: &site}
	r := agentWorkerRoute{SiteID: site, WorkerGUID: schedulerK3sSiteWorkerGUID(site), Generation: 4}
	req := edgeShellRequest{Pod: newClusterUUID(), Job: 19, Token: strings.Repeat("e", 32)}
	for _, tc := range []struct {
		name, cap string
		ttl       time.Duration
		valid     bool
	}{
		{"shell", "remote_shell", time.Minute, true}, {"expired", "remote_shell", time.Second, false}, {"files", "remote_files", time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op, err := signer.issueRemoteOpsSession(operatorProfile{Username: "tester"}, d, r, []string{tc.cap}, time.Now().Add(-3*time.Second), tc.ttl)
			if err != nil {
				t.Fatal(err)
			}
			req.Approval = op.Token
			g, err := req.grant(signer)
			if (err == nil) != tc.valid || (tc.valid && (g.site != site || g.generation != r.Generation || g.guid != d.GUID || g.agent != d.AgentID)) {
				t.Fatal("incorrect session decision")
			}
			if _, err := req.grant(testAgentJWTSigner(t)); err == nil {
				t.Fatal("accepted unrelated signing key")
			}
		})
	}
}

func TestEdgeShellPostgresAssignment(t *testing.T) {
	f := newPolicyEnforcementSQLFixture(t)
	ctx, db := f.ctx, f.m.store.db
	node := "rc-shell-" + newClusterUUID()
	t.Cleanup(seedAdmissionPeer(t, f.m.store, ctx, node, "192.0.2.141"))
	worker, pod := schedulerK3sSiteWorkerGUID(f.siteID), newClusterUUID()
	name := siteWorkerPodNameForSite(f.siteID)
	r := schedulerAgentResult{Site: f.siteID, Pod: pod, Generation: 1, Agent: f.guid, Token: strings.ReplaceAll(newClusterUUID(), "-", ""), Status: "Completed", Stdout: "reported ✓\n", Stderr: ""}
	if err := db.QueryRowContext(ctx, `INSERT INTO engine.activity_history(hostname,script_name,script_path,status,ran_at) VALUES($1,'fixture','fixture','Running',1) RETURNING id`, f.hostname).Scan(&r.Job); err != nil {
		t.Fatal(err)
	}
	ref := map[string]any{"job_id": r.Job, "node_name": node, "pod_uid": pod, "route_generation": 1, "site_id": f.siteID, "kind": "shell", "agent_guid": r.Agent}
	op := copyMap(ref)
	op["version"], op["token"], op["worker_guid"], op["grant_nonce"] = 1, r.Token, worker, strings.Repeat("a", 32)
	f.exec(`UPDATE engine.activity_history SET metadata_json=$1 WHERE id=$2`, mustJSON(map[string]any{"worker_operation": op}), r.Job)
	placement := map[string]any{"version": 1, "worker_guid": worker, "site_id": f.siteID, "route_generation": 1, "pod_uid": pod, "pod_name": name, "node_name": node, "profile_rank": 0}
	meta := map[string]any{"worker_placement": placement, "worker_admission": map[string]any{"version": 1, "operations": map[string]any{r.Token: ref}}}
	vpn := postgresVPNSessionTestService(db)
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	vpn.peerPrefix = netip.MustParsePrefix("127.0.0.0/30")
	vpn.allowPorts = []int{port}
	defer f.exec(`DELETE FROM engine.device_vpn_key_leases WHERE agent_id=$1`, f.agentID)
	defer f.exec(`DELETE FROM engine.device_vpn_ip_leases WHERE agent_id=$1`, f.agentID)
	defer f.exec(`DELETE FROM engine.device_vpn_sessions WHERE agent_id=$1`, f.agentID)
	if _, err := vpn.connect(ctx, vpnConnectRequest{AgentID: f.agentID, OperatorID: "fixture", RequiredPorts: []int{port}}); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO engine.job_scheduler_worker_routes(worker_guid,site_id,container_name,route_name,route_path_prefix,route_file_path,upstream_scheme,upstream_host,upstream_port,status,generation,metadata_json,created_at,updated_at)
		VALUES($1,$2,$3,$3,'/worker','fixture','http','10.43.12.3',60020,'active',1,$4,1,1)`, worker, f.siteID, name, mustJSON(meta))
	f.exec(`INSERT INTO engine.job_scheduler_workers(worker_guid,container_name,site_id,status,started_at,last_seen_at,claimed_count,created_at,updated_at) VALUES($1,$2,$3,'running',1,1,1,1,1)`, worker, name, f.siteID)
	g := edgeShellGrant{edgeShellRequest{Pod: pod, Job: r.Job, Token: r.Token}, r.Site, r.Generation, f.agentID, f.guid, worker}
	// Worker activity and inventory can differ in hostname case. Only case
	// may differ within the same signed assignment.
	t.Cleanup(func() { f.exec(`DELETE FROM engine.activity_history WHERE id=$1`, r.Job) })
	f.exec(`UPDATE engine.activity_history SET hostname=$1 WHERE id=$2`, "different-"+f.hostname, r.Job)
	if _, err := g.peer(ctx, db, vpn, port, "stdin"); err == nil {
		t.Fatal("accepted a shell activity for another hostname")
	}
	f.exec(`UPDATE engine.activity_history SET hostname=$1 WHERE id=$2`, strings.ToUpper(f.hostname), r.Job)
	if _, err := g.peer(ctx, db, vpn, port, "stdin"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.peer(ctx, db, vpn, port, "open"); err == nil {
		t.Fatal("accepted a second connection for an already granted job")
	}
	for _, change := range []func(*edgeShellGrant){
		func(x *edgeShellGrant) { x.request.Pod = newClusterUUID() },
		func(x *edgeShellGrant) { x.request.Token = strings.Repeat("1", 32) },
		func(x *edgeShellGrant) { x.request.Job++ },
		func(x *edgeShellGrant) { x.generation++ },
		func(x *edgeShellGrant) { x.site++ },
		func(x *edgeShellGrant) { x.agent += "other" },
		func(x *edgeShellGrant) { x.guid = strings.ToUpper(newClusterUUID()) },
	} {
		stale := g
		change(&stale)
		if _, err := stale.peer(ctx, db, vpn, port, "stdin"); err == nil {
			t.Fatal("accepted unrelated shell")
		}
	}
	delete(op, "grant_nonce")
	f.exec(`UPDATE engine.activity_history SET metadata_json=$1 WHERE id=$2`, mustJSON(map[string]any{"worker_operation": op}), r.Job)
	if _, err := g.peer(ctx, db, vpn, port, "stdin"); err == nil {
		t.Fatal("allowed input without execution grant")
	}
	peer, err := g.peer(ctx, db, vpn, port, "open")
	if err != nil || peer.virtualIP != "127.0.0.1/32" {
		t.Fatal("fixture shell lease", peer.virtualIP, err)
	}
	checkShellUpgrade(t, g, vpn, listener, peer)
	f.exec(`UPDATE engine.job_scheduler_worker_routes SET status='stopped' WHERE worker_guid=$1`, worker)
	if _, err := g.peer(ctx, db, vpn, port, "stdin"); err == nil {
		t.Fatal("accepted retired worker")
	}
}

// Exercise the actual HTTP upgrade against a local listener. Both the
// Operator and the WireGuard control socket are isolated test doubles.
func checkShellUpgrade(t *testing.T, g edgeShellGrant, vpn *vpnTunnelService, l *net.TCPListener, p vpnPeerLease) {
	t.Helper()
	t.Setenv("BOREALIS_OPERATOR_SECRET", strings.Repeat("fixture-", 8))
	t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "1")
	t.Setenv("BOREALIS_CLUSTER_EDGE_VIP", "192.0.2.1")
	t.Setenv("BOREALIS_WIREGUARD_SHELL_PORT", strconv.Itoa(l.Addr().(*net.TCPAddr).Port))
	token := workerReporterFixture(t, g.site, g.request.Pod)
	socket := filepath.Join(t.TempDir(), "wg.sock")
	control, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	t.Setenv("BOREALIS_WIREGUARD_CONTROL_SOCKET", socket)
	var ready atomic.Bool
	go func() {
		for {
			c, err := control.Accept()
			if err != nil {
				return
			}
			var cmd map[string]any
			out := "standby"
			if json.NewDecoder(c).Decode(&cmd) == nil && cmd["command"] == "status" && ready.Load() {
				out = "peer: " + p.publicKey + "\n  allowed ips: " + p.virtualIP + "\n"
			}
			_ = json.NewEncoder(c).Encode(map[string]any{"returncode": 0, "stdout": out})
			c.Close()
		}
	}()
	signer := testAgentJWTSigner(t)
	d := remoteOpsSessionDevice{GUID: g.guid, AgentID: g.agent, SiteID: &g.site}
	route := agentWorkerRoute{SiteID: g.site, WorkerGUID: g.worker, Generation: g.generation}
	issued, err := signer.issueRemoteOpsSession(operatorProfile{Username: "tester"}, d, route, []string{"remote_shell"}, time.Now(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	g.request.Approval = issued.Token
	server := httptest.NewServer(edgeShellHandler(vpn.auth, signer, vpn))
	defer server.Close()
	deadline := time.Now().Add(12 * time.Second)
	_ = l.SetDeadline(deadline)
	open := func(raw, bearer string, want int) (net.Conn, *bufio.Reader) {
		t.Helper()
		c, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		_ = c.SetDeadline(deadline)
		req, err := http.NewRequest("POST", server.URL, strings.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", edgeShellProtocol)
		if err = req.Write(c); err != nil {
			t.Fatal(err)
		}
		reader := bufio.NewReader(c)
		resp, err := http.ReadResponse(reader, req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != want {
			t.Fatalf("upgrade returned %d, want %d", resp.StatusCode, want)
		}
		if want != 101 {
			resp.Body.Close()
			c.Close()
		}
		return c, reader
	}
	raw := mustJSON(g.request)
	open(raw[:len(raw)-1]+`,"host":"127.0.0.1"}`, token, 400)
	open(raw, "invalid", 403)
	open(raw, token, 409)
	ready.Store(true)
	client, reader := open(raw, token, 101)
	defer client.Close()
	endpoint, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer endpoint.Close()
	_ = endpoint.SetDeadline(deadline)
	ping := mustJSON(map[string]any{"type": "ping", "session_id": strings.Repeat("a", 32)}) + "\n"
	if _, err = io.WriteString(client, ping); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(endpoint).ReadString('\n'); err != nil || line != ping {
		t.Fatal("missing ping", err)
	}
	if _, err = io.WriteString(endpoint, "ready\n"); err != nil {
		t.Fatal(err)
	}
	if line, err := reader.ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatal("missing reply", err)
	}
	ready.Store(false)
	if _, err := reader.ReadByte(); err != io.EOF {
		t.Fatal("lost VIP retained shell", err)
	}
}

func TestEdgeShellRejectsUnboundFrames(t *testing.T) {
	r := edgeShellRequest{Job: 47, Token: strings.Repeat("1", 32)}
	sid := strings.Repeat("f", 32)
	session, bound := "", false
	frame := map[string]any{"type": "stdin", "session_id": sid}
	valid := func() bool { return r.validFrame([]byte(mustJSON(frame)), &session, &bound) }
	if valid() {
		t.Fatal("input before bind")
	}
	frame["type"] = "worker_operation_bind"
	frame["job_id"] = r.Job
	op := map[string]any{"version": 1, "token": "wrong"}
	frame["context"] = map[string]any{"worker_operation": op}
	if valid() {
		t.Fatal("wrong operation")
	}
	op["token"] = r.Token
	if !valid() || valid() {
		t.Fatal("must bind once")
	}
	frame = map[string]any{"type": "stdin", "session_id": sid}
	if !valid() {
		t.Fatal("bound input")
	}
	frame["session_id"] = strings.Repeat("0", 32)
	if valid() {
		t.Fatal("session switched")
	}
	frame = map[string]any{"type": "close", "session_id": sid, "reason": "close_request"}
	if !valid() {
		t.Fatal("bound orderly disconnect rejected")
	}
	frame["session_id"] = strings.Repeat("0", 32)
	if valid() {
		t.Fatal("orderly disconnect switched sessions")
	}
}

func TestEdgeShellWithdrawal(t *testing.T) {
	for _, idle := range []bool{false, true} {
		t.Run(fmt.Sprintf("idle=%v", idle), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
			defer cancel()
			worker, client := net.Pipe()
			agent, endpoint := net.Pipe()
			defer client.Close()
			defer endpoint.Close()
			limit, _ := ctx.Deadline()
			client.SetDeadline(limit)
			endpoint.SetDeadline(limit)
			var current atomic.Bool
			current.Store(true)
			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				streamEdgeShell(ctx, worker, worker, agent, edgeShellRequest{}, func(string) bool { return current.Load() })
			}()
			ping := mustJSON(map[string]any{"type": "ping", "session_id": strings.Repeat("1", 32)}) + "\n"
			if _, err := io.WriteString(client, ping); err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, len(ping))
			if _, err := io.ReadFull(endpoint, buf); err != nil || string(buf) != ping {
				t.Fatal("missing approved readiness request", err)
			}
			current.Store(false)
			if !idle {
				_, _ = io.WriteString(client, ping)
			}
			if n, e := endpoint.Read(buf); n != 0 || e != io.EOF || ctx.Err() != nil {
				t.Fatal("stale worker retained access", n, e)
			}
			select {
			case <-stopped:
			case <-ctx.Done():
				t.Fatal("reader leak")
			}
		})
	}
}
