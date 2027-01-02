package main

import (
	"context"
	"crypto/cipher"
	"errors"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	clusterRecoveryArtifactPath      = "/internal/cluster/recovery/artifact-read"
	clusterRecoveryArtifactWireLimit = 4096
)

type clusterRecoveryArtifactRequest struct {
	Version     int                                 `json:"version"`
	ID          string                              `json:"id"`
	AdmissionID string                              `json:"admission_id"`
	OperationID string                              `json:"operation_id"`
	Attempt     int64                               `json:"attempt"`
	Step        string                              `json:"step"`
	Node        clusterAutomaticRecoveryNodeBinding `json:"node"`
	Pod         string                              `json:"pod"`
	PodUID      string                              `json:"pod_uid"`
	ArtifactID  string                              `json:"artifact_id"`
	ExpiresAt   int64                               `json:"expires_at"`
	Agent       *recoveryAgentTarget                `json:"agent,omitempty"`
}

func (q clusterRecoveryArtifactRequest) valid(now time.Time) bool {
	// The ReplicaSet's generated Pod name is a DNS label of at most 63
	// bytes. Rollout labels and the local Pod UID establish its serving role.
	prefix := "node:" + q.Node.NodeID + ":"
	storage := q.Version == 1 && q.Agent == nil && (q.Step == prefix+"minimum_ready_soak" || q.Step == prefix+"minimum_role_soak" || q.Step == originalDrainPersisted)
	device := q.Version == 2 && (q.Step == survivingEdgeVerified || q.Step == originalDeferredAgentCheck) && q.Agent != nil && q.Agent.valid()
	offline := q.Version == 3 && q.Step == survivingEdgeVerified && q.Agent == nil
	return (storage || device || offline) && vipScopeUUID(q.ID) && vipScopeUUID(q.AdmissionID) && vipScopeUUID(q.OperationID) &&
		q.Attempt > 0 && q.Node.valid() && clusterControllerNodeRegex.MatchString(q.Pod) &&
		vipScopeUUID(q.PodUID) && validRecoveryArtifactID(q.ArtifactID) && q.ExpiresAt > now.Unix() &&
		q.ExpiresAt <= now.Add(clusterControllerLeaseAcquireTimeout).Unix()
}

type clusterRecoveryArtifactResponse struct {
	RequestSHA256  string              `json:"request_sha256"`
	ManifestSHA256 string              `json:"manifest_sha256"`
	AgentProof     *recoveryAgentProof `json:"agent_proof,omitempty"`
}

func recoveryArtifactCipher(secret, direction string) (cipher.AEAD, error) {
	return clusterExistingIdentityScopedCipher(secret, direction, "recovery-artifact-read")
}

func encodeRecoveryArtifactRequest(secret string, q clusterRecoveryArtifactRequest, now time.Time) ([]byte, error) {
	c, err := recoveryArtifactCipher(secret, "request")
	if err != nil || !q.valid(now) {
		return nil, errClusterConflict
	}
	return sealClusterSSHVIP(c, clusterRecoveryArtifactPath, q, clusterRecoveryArtifactWireLimit)
}

func decodeRecoveryArtifactResponse(secret string, q clusterRecoveryArtifactRequest, wire []byte, now time.Time) (string, error) {
	c, err := recoveryArtifactCipher(secret, "response")
	var response clusterRecoveryArtifactResponse
	if err != nil || !q.valid(now) || openClusterSSHVIP(c, clusterRecoveryArtifactPath, wire, &response, clusterRecoveryArtifactWireLimit) != nil {
		return "", errClusterConflict
	}
	digest, err := clusterSSHPreparationDigest(q)
	if err != nil || response.RequestSHA256 != digest || !validClusterSSHPreparationDigest(response.ManifestSHA256) {
		return "", errClusterConflict
	}
	if (q.Agent != nil && !response.AgentProof.valid(q)) || (q.Agent == nil && response.AgentProof != nil) {
		return "", errClusterConflict
	}
	return response.ManifestSHA256, nil
}

type recoveryArtifactEndpoint struct {
	request, response cipher.AEAD
	local             clusterExistingIdentitySourceProcess
	authority         func(context.Context, clusterRecoveryArtifactRequest) (clusterRecoveryArtifactAuthority, error)
	read              func() (string, error)
	agent             func(context.Context, clusterRecoveryArtifactRequest) (*recoveryAgentProof, error)
	active            chan struct{}
	seen              map[string]int64 // Protected by active, including during interrupted reads.
}

func registerRecoveryArtifactRead(mux *http.ServeMux, auth *authService, signer *agentJWTSigner) {
	if auth == nil || os.Getenv("BOREALIS_API_BACKGROUND_LOOPS") != "1" {
		return
	}
	store, ok := auth.store.(*postgresOperatorStore)
	if !ok || store == nil || store.db == nil {
		return
	}
	secret := strings.TrimSpace(os.Getenv("BOREALIS_OPERATOR_SECRET"))
	request, err := recoveryArtifactCipher(secret, "request")
	response, responseErr := recoveryArtifactCipher(secret, "response")
	if err != nil || responseErr != nil {
		return
	}
	ep := &recoveryArtifactEndpoint{
		request: request, response: response, local: clusterExistingIdentitySourceProcess{
			PodName: os.Getenv("BOREALIS_ENGINE_POD_NAME"), PodUID: os.Getenv("BOREALIS_ENGINE_POD_UID"), NodeName: os.Getenv("BOREALIS_ENGINE_NODE_NAME"),
		},
		authority: func(ctx context.Context, q clusterRecoveryArtifactRequest) (clusterRecoveryArtifactAuthority, error) {
			return readRecoveryArtifactAuthority(ctx, store.db, q.Node.Controller, q.OperationID, q.Attempt, q.Node.NodeID)
		},
		agent: func(ctx context.Context, q clusterRecoveryArtifactRequest) (*recoveryAgentProof, error) {
			current, err := selectRecoveryAgent(ctx, store.db, q.Agent.GUID)
			if err != nil || current == nil || *current != *q.Agent || signer == nil {
				return nil, errClusterConflict
			}
			return readAssignedAgent(ctx, signer.privateKey, newRecoveryPodHTTPClient(4*time.Second), q)
		},
		read: readMountedRecoveryArtifact, active: make(chan struct{}, 1), seen: make(map[string]int64),
	}
	mux.Handle("POST "+clusterRecoveryArtifactPath, ep)
}

func (e *recoveryArtifactEndpoint) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, err := vipBrokerBody(w, r, clusterRecoveryArtifactPath, clusterRecoveryArtifactWireLimit)
	var q clusterRecoveryArtifactRequest
	now := time.Now()
	if err != nil || r.URL.EscapedPath() != clusterRecoveryArtifactPath ||
		openClusterSSHVIP(e.request, clusterRecoveryArtifactPath, raw, &q, clusterRecoveryArtifactWireLimit) != nil || !q.valid(now) ||
		q.Pod != e.local.PodName || q.PodUID != e.local.PodUID || q.Node.NodeName != e.local.NodeName {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if err := r.Body.Close(); err != nil || r.Context().Err() != nil || !q.valid(time.Now()) {
		q.logFailure("request_body_incomplete_or_expired", now)
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	select {
	case e.active <- struct{}{}:
	default:
		q.logFailure("previous_read_in_progress", now)
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	for id, expires := range e.seen {
		if expires <= now.Unix() {
			delete(e.seen, id)
		}
	}
	if _, replay := e.seen[q.ID]; replay || len(e.seen) >= 32 {
		<-e.active
		w.WriteHeader(http.StatusConflict)
		return
	}
	e.seen[q.ID] = q.ExpiresAt
	ctx, cancel := context.WithDeadline(r.Context(), time.Unix(q.ExpiresAt, 0))
	defer cancel()
	done := make(chan []byte, 1)
	go func() {
		// A failed hard NFS mount can block inside the kernel past an HTTP
		// deadline. Keep the one slot until the actual file read and close finish.
		wire := e.reply(ctx, q, now)
		<-e.active
		done <- wire
	}()
	select {
	case wire := <-done:
		if len(wire) != 0 && ctx.Err() == nil && q.valid(time.Now()) {
			w.Header().Set("Content-Type", clusterSSHSourceBrokerMedia)
			_, _ = w.Write(wire)
			return
		}
	case <-ctx.Done():
	}
	if ctx.Err() == context.Canceled {
		q.logFailure("request_cancelled", now)
	} else if ctx.Err() == context.DeadlineExceeded || !q.valid(time.Now()) {
		q.logFailure("request_expired", now)
	}
	w.WriteHeader(http.StatusServiceUnavailable)
}

func (q clusterRecoveryArtifactRequest) logFailure(stage string, started time.Time) {
	log.Printf("maintenance storage read rejected operation=%s attempt=%d node=%s pod_uid=%s request=%s check=%s elapsed_ms=%d",
		q.OperationID, q.Attempt, q.Node.NodeName, q.PodUID, q.ID, stage, time.Since(started).Milliseconds())
}

func (e *recoveryArtifactEndpoint) reply(ctx context.Context, q clusterRecoveryArtifactRequest, started time.Time) []byte {
	fail := func(stage string) []byte {
		if ctx.Err() == nil {
			q.logFailure(stage, started)
		}
		return nil
	}
	before, err := e.authority(ctx, q)
	if err != nil || ctx.Err() != nil || before.AdmissionID != q.AdmissionID || before.Node != q.Node || before.Step != q.Step ||
		before.ArtifactID != q.ArtifactID || !validClusterSSHPreparationDigest(before.ManifestSHA256) {
		return fail("restore_authority_before_read")
	}
	manifest, err := e.read()
	if reason, ok := err.(recoveryArtifactReadError); ok {
		return fail(string(reason))
	}
	if err != nil || !validClusterSSHPreparationDigest(manifest) || ctx.Err() != nil {
		return fail("fixed_manifest_read")
	}
	var proof *recoveryAgentProof
	if q.Agent != nil {
		if e.agent == nil {
			return fail("agent_probe_unavailable")
		}
		proof, err = e.agent(ctx, q)
		if err != nil {
			var status recoveryProbeHTTPStatus
			var check originalRepairCheck
			switch {
			case errors.Is(err, context.DeadlineExceeded):
				return fail("assigned_worker_deadline")
			case errors.Is(err, context.Canceled):
				return fail("assigned_worker_cancelled")
			case errors.As(err, &status):
				return fail("assigned_worker_http_" + strconv.Itoa(int(status)))
			case errors.As(err, &check):
				return fail(string(check))
			default:
				return fail("assigned_worker_identity_unconfirmed")
			}
		}
		if !proof.valid(q) || ctx.Err() != nil {
			return fail("assigned_agent_signature_unconfirmed")
		}
	}
	after, err := e.authority(ctx, q)
	if err != nil || before != after || ctx.Err() != nil {
		return fail("restore_authority_after_read")
	}
	requestDigest, err := clusterSSHPreparationDigest(q)
	if err != nil {
		return fail("request_digest")
	}
	wire, err := sealClusterSSHVIP(e.response, clusterRecoveryArtifactPath, clusterRecoveryArtifactResponse{RequestSHA256: requestDigest, ManifestSHA256: manifest, AgentProof: proof}, clusterRecoveryArtifactWireLimit)
	if err != nil {
		return fail("seal_response")
	}
	return wire
}
