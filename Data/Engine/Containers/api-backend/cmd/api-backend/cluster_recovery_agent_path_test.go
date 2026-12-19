package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func recoveryTestAgent(t *testing.T) (string, func(string) *recoveryAgentProof) {
	t.Helper()
	key, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return fingerprintFromSPKIDER(der), func(challenge string) *recoveryAgentProof {
		raw, err := hex.DecodeString(challenge)
		if err != nil {
			t.Fatal(err)
		}
		sig := ed25519.Sign(priv, append([]byte("borealis/recovery/agent-reachability/v1\x00"), raw...))
		return &recoveryAgentProof{base64.StdEncoding.EncodeToString(der), base64.StdEncoding.EncodeToString(sig)}
	}
}

func TestRecoveryArtifactRPCAgentProof(t *testing.T) {
	secret, q, ep := recoveryArtifactFixture(t)
	fingerprint, sign := recoveryTestAgent(t)
	q.Version, q.Step = 2, survivingEdgeVerified
	q.Agent = &recoveryAgentTarget{GUID: strings.ToUpper(newClusterUUID()), Fingerprint: fingerprint, Site: 3, Worker: schedulerK3sSiteWorkerGUID(3), Generation: 7, Port: 54321}
	authority := ep.authority
	ep.authority = func(ctx context.Context, req clusterRecoveryArtifactRequest) (clusterRecoveryArtifactAuthority, error) {
		v, err := authority(ctx, req)
		v.Step = q.Step
		return v, err
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: bootstrapRoundTripper(func(req *http.Request) (*http.Response, error) {
		host := siteWorkerServiceDNSName(siteWorkerServiceNameForSite(3, "", q.Agent.Worker), "borealis") + ":54321"
		if req.URL.Host != host || req.URL.Path != "/remote-ops/recovery/agent-reachability" || req.Method != "POST" || req.Header.Get(internalTokenHeader) != "" {
			t.Fatal("unexpected worker destination or authority")
		}
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		signature, err := hex.DecodeString(req.Header.Get("X-Borealis-Recovery-Probe"))
		if err != nil || !ed25519.Verify(public, append([]byte("borealis/recovery/worker-reachability/v2\x00"), body...), signature) {
			t.Fatal("worker probe signature mismatch")
		}
		var packet map[string]any
		digest, err := clusterSSHPreparationDigest(q)
		if err != nil || json.Unmarshal(body, &packet) != nil || len(packet) != 6 || packet["challenge"] != digest || packet["device_guid"] != q.Agent.GUID || packet["worker_guid"] != q.Agent.Worker || packet["generation"] != float64(7) || packet["site_id"] != float64(3) || packet["expires_at"] != float64(q.ExpiresAt) {
			t.Fatal("wrong device challenge")
		}
		reply, err := json.Marshal(sign(digest))
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(reply))}, nil
	})}
	ep.agent = func(ctx context.Context, req clusterRecoveryArtifactRequest) (*recoveryAgentProof, error) {
		return readAssignedAgent(ctx, private, client, req)
	}
	wire, err := encodeRecoveryArtifactRequest(secret, q, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	resp := recoveryArtifactCall(context.Background(), ep, clusterRecoveryArtifactPath, wire)
	if _, err := decodeRecoveryArtifactResponse(secret, q, resp.Body.Bytes(), time.Now()); resp.Code != 200 || err != nil {
		t.Fatalf("device proof rejected HTTP %d: %v", resp.Code, err)
	}
	digest, _ := clusterSSHPreparationDigest(q)
	proof := sign(digest)
	_, other := recoveryTestAgent(t)
	if other(digest).valid(q) {
		t.Fatal("unenrolled key accepted")
	}
	for _, change := range []func(*clusterRecoveryArtifactRequest){
		func(q *clusterRecoveryArtifactRequest) { q.ID = newClusterUUID() }, func(q *clusterRecoveryArtifactRequest) { q.PodUID = newClusterUUID() },
		func(q *clusterRecoveryArtifactRequest) { q.Agent.Generation++ }, func(q *clusterRecoveryArtifactRequest) { q.Agent.GUID = strings.ToUpper(newClusterUUID()) },
		func(q *clusterRecoveryArtifactRequest) { q.Version = 1; q.Agent = nil },
	} {
		changed := q
		target := *q.Agent
		changed.Agent = &target
		change(&changed)
		if proof.valid(changed) {
			t.Fatal("device proof accepted for another request")
		}
	}
}
