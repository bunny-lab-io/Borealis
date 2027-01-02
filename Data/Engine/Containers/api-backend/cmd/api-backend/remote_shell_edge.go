package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"time"
)

// The worker supplies proof of admission, never a destination or port.
type edgeShellRequest struct {
	Pod      string `json:"pod_uid"`
	Job      int64  `json:"job_id"`
	Token    string `json:"token"`
	Approval string `json:"approval"`
}

type edgeShellGrant struct {
	request             edgeShellRequest
	site, generation    int64
	agent, guid, worker string
}

var errEdgeShell = errors.New("shell approval unavailable")

func (r edgeShellRequest) grant(s *agentJWTSigner) (edgeShellGrant, error) {
	if !vipScopeUUID(r.Pod) || r.Job < 1 || r.Job > 1<<53-1 || !schedulerWorkerOperationToken.MatchString(r.Token) || len(r.Approval) > 16384 {
		return edgeShellGrant{}, errEdgeShell
	}
	c, err := s.verifyAccessToken(r.Approval)
	if err != nil {
		return edgeShellGrant{}, errEdgeShell
	}
	g := edgeShellGrant{r, claimInt64(c, "site_id"), claimInt64(c, "route_generation"), claimString(c, "agent_id"), claimString(c, "device_guid"), claimString(c, "worker_guid")}
	caps, _ := c["capabilities"].([]any)
	if claimString(c, "iss") != remoteOpSessionIssuer || claimString(c, "aud") != remoteOpSessionAudience || claimString(c, "typ") != remoteOpSessionTokenType ||
		claimInt64(c, "exp") <= time.Now().Unix() || claimString(c, "sub") != "remote-op:"+claimString(c, "jti") || !schedulerWorkerOperationToken.MatchString(claimString(c, "jti")) ||
		g.site <= 0 || g.generation <= 0 || g.agent == "" || g.guid == "" || normalizeCanonicalGUID(g.guid) != g.guid ||
		g.worker != schedulerK3sSiteWorkerGUID(g.site) || !slices.Contains(caps, any("remote_shell")) {
		return edgeShellGrant{}, errEdgeShell
	}
	return g, nil
}

// Match the Worker activity hostname as in schedulerAgentResult. The signed
// device GUID, Agent ID, Site, operation and placement still bind the peer.
// Read the placement, charge, device assignment and peer together. A replacement
// with the same Pod name or address cannot inherit a previous worker's shell.
func (g edgeShellGrant) peer(ctx context.Context, db *sql.DB, vpn *vpnTunnelService, port int, phase string) (vpnPeerLease, error) {
	var peer vpnPeerLease
	var ports string
	err := db.QueryRowContext(ctx, `
 SELECT s.agent_id,s.virtual_ip,k.client_public_key,s.tunnel_id,s.allowed_ports_json
 FROM engine.job_scheduler_worker_routes r
 JOIN engine.cluster_nodes n ON n.node_name=r.metadata_json::jsonb#>>'{worker_placement,node_name}'
 JOIN engine.devices d ON upper(d.guid)=$5 AND d.agent_id=$6
 JOIN engine.device_sites ds ON ds.device_hostname=d.hostname AND ds.site_id=r.site_id
 JOIN engine.device_vpn_sessions s ON s.agent_id=d.agent_id AND s.state='active'
 JOIN engine.device_vpn_key_leases k ON k.agent_id=s.agent_id
 JOIN engine.device_vpn_ip_leases ip ON ip.agent_id=s.agent_id AND ip.virtual_ip=s.virtual_ip
 JOIN engine.activity_history h ON h.id=$7 AND LOWER(h.hostname)=LOWER(d.hostname) AND h.status='Running'
 CROSS JOIN LATERAL (SELECT r.metadata_json::jsonb AS meta,h.metadata_json::jsonb->'worker_operation' AS op) j
 WHERE r.site_id=$1 AND r.worker_guid=$2 AND r.generation=$3 AND r.status='active'
 AND n.membership_state='Active' AND n.application_state='active'
 AND lower(coalesce(nullif(trim(d.status),''),'active')) IN ('active','online')
 AND NOT EXISTS (SELECT 1 FROM engine.job_scheduler_worker_routes o WHERE o.site_id=r.site_id AND o.status='active' AND o.worker_guid<>r.worker_guid)
 AND NOT (meta ? 'worker_replacement_pending') AND (meta->>'fenced_worker_pod_uid') IS DISTINCT FROM $4
 AND meta->'worker_placement' @> jsonb_build_object('version',1,'pod_uid',$4::text,'site_id',r.site_id,'worker_guid',r.worker_guid,'route_generation',r.generation,'pod_name',r.container_name)
 AND meta->'worker_admission'->>'version'='1'
 AND meta->'worker_admission'->'operations'->$8::text = jsonb_build_object('kind','shell','agent_guid',$5::text,'pod_uid',$4::text,'site_id',r.site_id,'route_generation',r.generation,'node_name',n.node_name,'job_id',h.id)
 AND CASE $9::text
       WHEN 'open' THEN NOT (op ? 'grant_nonce')
       WHEN 'stdin' THEN op->>'grant_nonce' ~ '^[0-9a-f]{32}$'
       ELSE TRUE END
 AND op - 'grant_nonce' = (meta->'worker_admission'->'operations'->$8::text) || jsonb_build_object('version',1,'token',$8::text,'worker_guid',r.worker_guid)
 `, g.site, g.worker, g.generation, g.request.Pod, g.guid, g.agent, g.request.Job, g.request.Token, phase).Scan(&peer.agentID, &peer.virtualIP, &peer.publicKey, &peer.tunnelID, &ports)
	var allowed []int
	if err != nil || peer.tunnelID == "" || !vpn.usablePeerVirtualIP(peer.virtualIP) || !validWireGuardPublicKey(peer.publicKey) ||
		port < 1 || port > 65535 || !slices.Contains(vpn.allowPorts, port) || json.Unmarshal([]byte(ports), &allowed) != nil || !slices.Contains(allowed, port) {
		return vpnPeerLease{}, errEdgeShell
	}
	return peer, nil
}

// The existing control socket returns standby on a non-owner. Require the live
// kernel peer and the exact host route, not just a surviving database lease.
func edgeShellPeerPresent(ctx context.Context, peer vpnPeerLease, listener *wireGuardRuntime) bool {
	socket := os.Getenv("BOREALIS_WIREGUARD_CONTROL_SOCKET")
	if socket == "" || listener != nil && (!listener.verifiedSocket() || socket != listener.socket) {
		return false
	}
	code, out, _, err := runWireGuardControlSocketCommand(ctx, socket, "status", 2*time.Second)
	if err != nil || code != 0 || listener != nil && !listener.matchesListener(out) {
		return false
	}
	current := ""
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		if key, ok := strings.CutPrefix(line, "peer: "); ok {
			current = key
		}
		if current == peer.publicKey && line == "allowed ips: "+peer.virtualIP {
			return true
		}
	}
	return false
}
