package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"
)

const recoveryAgentPathEvent = "original_agent_path_verified"
const recoveryAgentsOfflineEvent = "original_agent_path_deferred"

type recoveryAgentTarget struct {
	GUID        string `json:"device_guid"`
	Fingerprint string `json:"fingerprint"`
	Site        int64  `json:"site_id"`
	Worker      string `json:"worker_guid"`
	Generation  int64  `json:"generation"`
	Port        int64  `json:"port"`
}

func (t recoveryAgentTarget) valid() bool {
	return t.GUID != "" && t.GUID == normalizeCanonicalGUID(t.GUID) && validClusterSSHPreparationDigest(t.Fingerprint) &&
		t.Site > 0 && t.Worker == schedulerK3sSiteWorkerGUID(t.Site) && t.Generation > 0 && t.Port > 0 && t.Port <= 65535
}

// No rows means no recent approved device. Missing site, key or placement on a
// recently seen device is an unconfirmed path, never an offline deferral.
func selectRecoveryAgent(ctx context.Context, db clusterAutomaticRecoveryReader, guid string) (*recoveryAgentTarget, error) {
	var t recoveryAgentTarget
	var site sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT upper(d.guid),coalesce(d.ssl_key_fingerprint,''),ds.site_id
        FROM engine.devices d LEFT JOIN engine.device_sites ds ON ds.device_hostname=d.hostname
        WHERE lower(coalesce(nullif(d.status,''),'active')) IN ('active','online')
        AND d.last_seen >= floor(extract(epoch FROM clock_timestamp()))::bigint-$1
        AND ($2='' OR upper(d.guid)=$2) ORDER BY d.last_seen DESC,d.guid LIMIT 1`, agentOnlineWindowSeconds(), guid).Scan(&t.GUID, &t.Fingerprint, &site)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !site.Valid {
		return nil, originalRepairCheck("online Agent has no assigned site")
	}
	t.Site = site.Int64
	assignment, err := heartbeatWorkerAssignment(ctx, db, t.Site)
	if err != nil {
		return nil, err
	}
	if assignment == nil {
		return nil, originalRepairCheck("online Agent has no current Site Worker on a serving Engine")
	}
	t.Worker = assignment["worker_guid"].(string)
	t.Generation = assignment["route_generation"].(int64)
	err = db.QueryRowContext(ctx, `SELECT upstream_port FROM engine.job_scheduler_worker_routes WHERE site_id=$1 AND worker_guid=$2 AND generation=$3 AND status='active'`, t.Site, t.Worker, t.Generation).Scan(&t.Port)
	if err != nil {
		return nil, err
	}
	if !t.valid() {
		return nil, originalRepairCheck("online Agent or Site Worker identity is incomplete")
	}
	return &t, nil
}

type recoveryAgentProof struct {
	PublicKey string `json:"public_key"`
	Signature string `json:"signature"`
}

func (p *recoveryAgentProof) valid(q clusterRecoveryArtifactRequest) bool {
	if p == nil || q.Agent == nil || !q.Agent.valid() {
		return false
	}
	digest, err := clusterSSHPreparationDigest(q)
	if err != nil {
		return false
	}
	challenge, err := hex.DecodeString(digest)
	if err != nil {
		return false
	}
	der, err := base64.StdEncoding.Strict().DecodeString(p.PublicKey)
	if err != nil || len(der) > 128 || fingerprintFromSPKIDER(der) != q.Agent.Fingerprint {
		return false
	}
	pk, err := x509.ParsePKIXPublicKey(der)
	key, ok := pk.(ed25519.PublicKey)
	if err != nil || !ok {
		return false
	}
	sig, err := base64.StdEncoding.Strict().DecodeString(p.Signature)
	return err == nil && ed25519.Verify(key, append([]byte("borealis/recovery/agent-reachability/v1\x00"), challenge...), sig)
}

// The only destination is this site's generated Kubernetes Service. The MAC
// authenticates one expiring read and cannot authenticate normal worker calls.
func readAssignedAgent(ctx context.Context, secret []byte, client *http.Client, q clusterRecoveryArtifactRequest) (*recoveryAgentProof, error) {
	if len(secret) == 0 || client == nil || !q.valid(time.Now()) || q.Agent == nil {
		return nil, errClusterConflict
	}
	t := q.Agent
	digest, err := clusterSSHPreparationDigest(q)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(map[string]any{"device_guid": t.GUID, "site_id": t.Site, "worker_guid": t.Worker, "generation": t.Generation, "challenge": digest, "expires_at": q.ExpiresAt})
	if err != nil {
		return nil, err
	}
	host := siteWorkerServiceDNSName(siteWorkerServiceNameForSite(t.Site, "", t.Worker), "borealis")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+net.JoinHostPort(host, strconv.FormatInt(t.Port, 10))+"/remote-ops/recovery/agent-reachability", bytes.NewReader(body))
	if err != nil {
		return nil, errClusterConflict
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("borealis/recovery/worker-reachability/v1\x00"))
	mac.Write(body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Borealis-Recovery-Probe", hex.EncodeToString(mac.Sum(nil)))
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, context.DeadlineExceeded
		}
		return nil, originalRepairCheck("returning Engine could not reach the assigned Site Worker")
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, recoveryProbeHTTPStatus(resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1025))
	closeErr := resp.Body.Close()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || closeErr != nil || !q.valid(time.Now()) {
		return nil, originalRepairCheck("Site Worker response was incomplete or expired")
	}
	var proof recoveryAgentProof
	if len(raw) > 1024 || json.Unmarshal(raw, &proof) != nil || !proof.valid(q) {
		return nil, originalRepairCheck("Agent did not sign the returning Engine challenge with its enrolled key")
	}
	return &proof, nil
}

func recoveryAgentEventExists(ctx context.Context, db clusterAutomaticRecoveryReader, op clusterControllerOperation, event string) (bool, error) {
	var exists bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type=$2
        AND details_json::jsonb->>'attempt'=$3 AND details_json::jsonb->>'node_id'=$4)`, op.ID, event, strconv.FormatInt(op.Attempt, 10), op.TargetNodeID).Scan(&exists)
	return exists, err
}

func (r *kubernetesClusterStepRunner) deferOfflineAgentCheck(ctx context.Context, op clusterControllerOperation) error {
	exists, err := recoveryAgentEventExists(ctx, r.db, op, recoveryAgentsOfflineEvent)
	if err != nil || exists {
		return err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockClusterAutomaticRecovery(ctx, tx, op.ID); err != nil {
		return err
	}
	current, err := readAutomaticMaintenance(ctx, tx, r.controllerHolder, op.ID)
	if err != nil || current.step != survivingEdgeVerified || current.record.NodeID != op.TargetNodeID || current.record.Attempt != op.Attempt {
		return errClusterConflict
	}
	selected, err := selectRecoveryAgent(ctx, tx, "")
	if err != nil || selected != nil {
		return errClusterConflict
	}
	exists, err = recoveryAgentEventExists(ctx, tx, op, recoveryAgentsOfflineEvent)
	if err != nil || exists {
		return err
	}
	details := map[string]any{"attempt": op.Attempt, "node_id": op.TargetNodeID, "node_uid": current.record.NodeUID, "controller": r.controllerHolder}
	if err = insertClusterEvent(ctx, tx, op.ID, "", current.record.ClusterID, recoveryAgentsOfflineEvent, "waiting", "No enrolled device is reporting online. The cluster will confirm device traffic when an Agent returns.", details, time.Now().Unix()); err != nil {
		return err
	}
	if err = checkClusterAutomaticRecoveryLease(ctx, tx, r.controllerHolder); err != nil {
		return err
	}
	return tx.Commit()
}
