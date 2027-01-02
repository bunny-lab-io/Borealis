package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	clusterSSHSourceSnapshotTimeout   = 30 * time.Second
	clusterSSHReadOnlySnapshotTimeout = 60 * time.Second
	clusterSSHSourceBrokerPath        = "/internal/cluster/ssh-preparation-source"
	clusterSSHSourceBrokerHost        = "borealis-cluster-source.borealis.svc"
	clusterSSHSourceBrokerLimit       = 384 << 10
	clusterSSHSourceBrokerMedia       = "application/octet-stream"
)

// These wire types are used only inside authenticated encryption. Neither the
// sealed credential nor source settings belong in generic JSON responses/logs.
type clusterSSHSourceBrokerRequest struct {
	Joined       bool                        `json:"joined,omitempty"`
	Joining      bool                        `json:"joining,omitempty"`
	Version      int                         `json:"version"`
	ID           string                      `json:"id"`
	AcceptBefore int64                       `json:"accept_before,omitempty"` // Earlier admission deadline for an extended read-only source snapshot.
	ExpiresAt    int64                       `json:"expires_at"`
	Lease        clusterSSHTargetLease       `json:"lease"`
	Baseline     clusterbootstrap.Expected   `json:"baseline"`
	Binding      clusterSSHCredentialBinding `json:"binding"`
	Generation   string                      `json:"aegis_generation"`
	Ciphertext   string                      `json:"credential_ciphertext"`
}

func (clusterSSHSourceBrokerRequest) String() string   { return "source broker request [redacted]" }
func (clusterSSHSourceBrokerRequest) GoString() string { return "source broker request [redacted]" }

func (r clusterSSHSourceBrokerRequest) sealed() sealedClusterSSHCredentials {
	return sealedClusterSSHCredentials{binding: r.Binding, generation: r.Generation, ciphertext: r.Ciphertext}
}

func (r clusterSSHSourceBrokerRequest) valid(now time.Time) bool {
	return r.validWithin(now, 40)
}

// Only the separate source-Job broker opts into a longer transport window.
// Existing broker requests retain their forty-second ceiling. Persisted claim,
// credential expiry and Aegis authority remain independently authoritative.
func (r clusterSSHSourceBrokerRequest) validWithin(now time.Time, seconds int64) bool {
	// Other fixed brokers embed this contract. Joined completion is exclusive
	// to the source route and cannot be smuggled into custody/VIP/join requests.
	return r.AcceptBefore == 0 && !r.Joined && r.validSourceWithin(now, seconds)
}

func extendedClusterSSHSourceRead(lease clusterSSHTargetLease, joining bool) bool {
	if joining {
		return validClusterSSHPreparationLease(lease)
	}
	return lease.OperationStep == clusterSSHQualificationStep && lease.Step == "qualify"
}

func (r clusterSSHSourceBrokerRequest) validSource(now time.Time) bool {
	if r.AcceptBefore != 0 {
		// The extra time is for already-admitted work. The original request
		// arrival window, nonce checks and renewed database leases still apply.
		return !r.Joined && extendedClusterSSHSourceRead(r.Lease, r.Joining) &&
			r.AcceptBefore > now.Unix() && r.AcceptBefore <= now.Unix()+40 &&
			r.ExpiresAt-r.AcceptBefore == int64((clusterSSHReadOnlySnapshotTimeout-clusterSSHSourceSnapshotTimeout)/time.Second) &&
			r.validSourceWithin(now, int64(clusterSSHReadOnlySnapshotTimeout/time.Second)+10)
	}
	return r.validSourceWithin(now, 40)
}

func (r clusterSSHSourceBrokerRequest) snapshotTimeout() time.Duration {
	if r.AcceptBefore != 0 {
		return clusterSSHReadOnlySnapshotTimeout
	}
	return clusterSSHSourceSnapshotTimeout
}

func (r clusterSSHSourceBrokerRequest) validSourceWithin(now time.Time, seconds int64) bool {
	return (!r.Joining || !r.Joined) && (!(r.Joining || r.Joined) || validClusterSSHPreparationLease(r.Lease)) && seconds > 0 && seconds <= 90 && r.Version == 1 && clusterUUIDRE.MatchString(r.ID) && r.ID != "00000000-0000-0000-0000-000000000000" && r.ExpiresAt > now.Unix() && r.ExpiresAt <= now.Unix()+seconds &&
		(validClusterSSHObservationLease(r.Lease) || validClusterSSHIdentityRecoveryLease(r.Lease)) && r.Baseline.Validate() == nil && r.Baseline.Repository == clusterGitHubRepo() &&
		r.Binding.valid() && r.Binding.OperationID == r.Lease.OperationID && r.Binding.TargetID == r.Lease.TargetID &&
		r.Generation != "" && len(r.Generation) <= 16<<10 && strings.HasPrefix(r.Ciphertext, aegisEnvelopePrefix) && len(r.Ciphertext) <= 256<<10
}

type clusterSSHSourceBrokerResponse struct {
	Joined   bool                           `json:"joined,omitempty"`
	Targets  *clusterSSHJoinedTargets       `json:"targets,omitempty"`
	Joining  bool                           `json:"joining,omitempty"`
	Version  int                            `json:"version"`
	ID       string                         `json:"id"`
	Status   string                         `json:"status"`
	Snapshot *clusterSSHPreparationSnapshot `json:"snapshot"`
}

func (clusterSSHSourceBrokerResponse) String() string   { return "source broker response [redacted]" }
func (clusterSSHSourceBrokerResponse) GoString() string { return "source broker response [redacted]" }

// Separate HMAC contexts derive independent AES-256 keys from the existing
// high-entropy operator secret. Go supplies random GCM nonces. Fixed path is
// authenticated associated data; request UUID binds each response to one call.
func clusterSSHSourceBrokerCipher(secret, direction string) (cipher.AEAD, error) {
	if len(secret) < 32 || len(secret) > 4096 || (direction != "request" && direction != "response") {
		return nil, clusterbootstrap.ErrPreparationConfig
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte("borealis/cluster/ssh-preparation-source/v1/" + direction))
	key := mac.Sum(nil)
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, clusterbootstrap.ErrPreparationConfig
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func sealClusterSSHSourceBroker(aead cipher.AEAD, value any) ([]byte, error) {
	return sealInternalObservation(aead, clusterSSHSourceBrokerPath, value)
}

func sealInternalObservation(aead cipher.AEAD, path string, value any) ([]byte, error) {
	if aead == nil {
		return nil, clusterbootstrap.ErrPreparationConfig
	}
	raw, err := json.Marshal(value)
	defer clear(raw)
	if err != nil || len(raw)+aead.Overhead() > clusterSSHSourceBrokerLimit {
		return nil, clusterbootstrap.ErrPreparationConfig
	}
	return aead.Seal(nil, nil, raw, []byte(path)), nil
}

func openClusterSSHSourceBroker(aead cipher.AEAD, wire []byte, out any) error {
	return openInternalObservation(aead, clusterSSHSourceBrokerPath, wire, out)
}

func openInternalObservation(aead cipher.AEAD, path string, wire []byte, out any) error {
	if aead == nil || len(wire) > clusterSSHSourceBrokerLimit {
		return clusterbootstrap.ErrPreparationConfig
	}
	raw, err := aead.Open(nil, nil, wire, []byte(path))
	defer clear(raw)
	if err != nil || !utf8.Valid(raw) || json.Unmarshal(raw, out) != nil {
		return clusterbootstrap.ErrPreparationConfig
	}
	canonical, err := json.Marshal(out)
	defer clear(canonical)
	if err != nil || !sameClusterSSHStoredJSON(raw, canonical, 0) {
		return clusterbootstrap.ErrPreparationConfig
	}
	return nil
}

type clusterSSHSourceBroker struct {
	holder                        string
	requestCipher, responseCipher cipher.AEAD
	read                          func(context.Context, clusterSSHSourceBrokerRequest) (clusterSSHPreparationSnapshot, error)
	readRecovery                  func(context.Context, clusterSSHSourceBrokerRequest) error
	readJoined                    func(context.Context, clusterSSHSourceBrokerRequest) (clusterSSHJoinedTargets, error)
	mu                            sync.Mutex
	seen                          map[string]int64
	active                        int
}

func newClusterSSHSourceBroker(store *postgresOperatorStore, runner *kubernetesClusterStepRunner, holder, secret string) *clusterSSHSourceBroker {
	b := &clusterSSHSourceBroker{holder: holder, seen: make(map[string]int64)}
	b.requestCipher, _ = clusterSSHSourceBrokerCipher(secret, "request")
	b.responseCipher, _ = clusterSSHSourceBrokerCipher(secret, "response")
	var traces storageTraceWindow
	b.read = func(ctx context.Context, request clusterSSHSourceBrokerRequest) (clusterSSHPreparationSnapshot, error) {
		if !clusterControllerEligible() || runner == nil || runner.kube == nil || runner.controllerHolder != holder || request.Lease.ControllerHolder != holder {
			return clusterSSHPreparationSnapshot{}, clusterbootstrap.ErrPreparationConfig
		}
		// The controller checks persisted Aegis generation/ciphertext only. Actual
		// unlocked-key checks remain on the worker on both sides of this transfer.
		authority := func(ctx context.Context) (clusterSSHPreparationAuthority, error) {
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			return store.loadClusterSSHPreparationAuthority(ctx, request.Lease, request.Baseline, request.sealed())
		}
		var trace storageTrace
		if request.Joining {
			trace = make(storageTrace)
			ctx = context.WithValue(ctx, storageTraceKey{}, trace)
		}
		value, err := runner.readSSHStoragePreparationSnapshotFor(ctx, authority, request.Joining, request.snapshotTimeout(), func(ctx context.Context, window int64) ([]int64, error) {
			return readClusterSSHWorkerCensus(ctx, store.db, window)
		}, func(phase string) {
			if request.Joining || request.Lease.isNetworkQualification() {
				store.recordSSHWorkerStorageFailure(ctx, request.Lease, phase)
			}
		})
		if err == nil && request.Joining {
			a, e := authority(ctx)
			if e != nil {
				return clusterSSHPreparationSnapshot{}, e
			}
			if _, auto := automaticPair(a.payload); auto {
				var allocated bool
				if e := store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type=$2 AND details_json::jsonb->>'worker_sha256'=$3)`, a.Lease.OperationID, sshPreparationAllocated, sshPreparationFenceDigest(a.Lease.Holder)).Scan(&allocated); e != nil {
					return clusterSSHPreparationSnapshot{}, e
				}
				if !allocated {
					if reason := runner.verifyPairOriginalVoter(ctx, a, value, authority); reason != "" {
						store.recordSSHWorkerStorageFailure(ctx, a.Lease, reason)
						return clusterSSHPreparationSnapshot{}, clusterbootstrap.ErrPreparationConfig
					}
				}
			}
		}
		if err == nil && len(trace) > 0 {
			if changes := traces.compare(request.Lease, trace); changes != "" {
				l := request.Lease
				log.Printf("paired storage observation operation=%s target=%s attempt=%d generation=%d receipt=%s changed=%s", l.OperationID, l.TargetID, l.OperationAttempt, l.Generation, value.Storage.Observation, changes)
			}
		}
		return value, err
	}
	b.readJoined = func(ctx context.Context, request clusterSSHSourceBrokerRequest) (clusterSSHJoinedTargets, error) {
		if !clusterControllerEligible() || runner == nil || runner.kube == nil || runner.controllerHolder != holder ||
			request.Lease.ControllerHolder != holder || !request.Joined || request.Joining || !validClusterSSHPreparationLease(request.Lease) {
			return clusterSSHJoinedTargets{}, clusterbootstrap.ErrPreparationConfig
		}
		read := func(ctx context.Context) (clusterSSHPreparationAuthority, error) {
			bound, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			return store.loadClusterSSHPreparationAuthority(bound, request.Lease, request.Baseline, request.sealed())
		}
		return readClusterSSHJoinedTargetsNative(ctx, runner.kube, read)
	}

	b.readRecovery = func(ctx context.Context, request clusterSSHSourceBrokerRequest) error {
		if !clusterControllerEligible() || runner == nil || runner.kube == nil || runner.controllerHolder != holder ||
			request.Lease.ControllerHolder != holder || !validClusterSSHIdentityRecoveryLease(request.Lease) {
			return clusterbootstrap.ErrPreparationConfig
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		authority, err := store.loadClusterSSHPreparationAuthority(ctx, request.Lease, request.Baseline, request.sealed())
		if err != nil || newClusterSSHIdentityRecoveryAuthorityNodeRead(runner.kube.getJSON)(ctx, authority) != nil || ctx.Err() != nil {
			return clusterbootstrap.ErrPreparationConfig
		}
		return nil
	}
	return b
}

// Joined settlement uses the existing strict, fixed-path Node/Namespace decoder
// and owns all response cleanup. A deleted namespace or child-expired response
// cannot be reduced to an apparently unchanged UID and accepted as fresh proof.
func readClusterSSHJoinedTargetsNative(ctx context.Context, original *kubernetesAPIClient, authority clusterSSHPreparationAuthorityRead) (clusterSSHJoinedTargets, error) {
	fail := func() (clusterSSHJoinedTargets, error) {
		return clusterSSHJoinedTargets{}, clusterbootstrap.ErrSessionAuthority
	}
	if original == nil || original.httpClient == nil || authority == nil || ctx.Err() != nil {
		return fail()
	}
	transport := original.httpClient.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	cleanup := &clusterSSHMembershipHTTP{transport: clusterSSHPreparationConfigurationHTTP{transport}}
	kube, client := *original, *original.httpClient
	client.Transport, kube.httpClient = cleanup, &client
	read := func(ctx context.Context) (clusterSSHPreparationAuthority, error) {
		if !cleanup.clean() || ctx.Err() != nil {
			return clusterSSHPreparationAuthority{}, clusterbootstrap.ErrSessionAuthority
		}
		value, err := authority(ctx)
		if err != nil || !cleanup.clean() || ctx.Err() != nil {
			return clusterSSHPreparationAuthority{}, clusterbootstrap.ErrSessionAuthority
		}
		return value, nil
	}
	get := func(ctx context.Context, path string, out any) error {
		if !cleanup.clean() || ctx.Err() != nil {
			return clusterbootstrap.ErrSessionAuthority
		}
		if err := kube.getClusterSSHNodeCohortJSON(ctx, path, out); err != nil || !cleanup.clean() || ctx.Err() != nil {
			return clusterbootstrap.ErrSessionAuthority
		}
		return nil
	}
	value, err := readClusterSSHJoinedTargets(ctx, read, get)
	if err != nil || !cleanup.clean() || ctx.Err() != nil {
		return fail()
	}
	return value, nil
}

func (b *clusterSSHSourceBroker) handle(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	fail := func(status int) { http.Error(w, "source unavailable", status) }
	if r.Method != http.MethodPost || r.URL.Path != clusterSSHSourceBrokerPath || r.URL.RawQuery != "" || r.URL.ForceQuery ||
		r.Header.Get("Content-Type") != clusterSSHSourceBrokerMedia || r.Header.Get("Content-Encoding") != "" {
		fail(http.StatusBadRequest)
		return
	}
	// Bound unauthenticated upload time before any body read, including callers
	// with no Content-Length. The server never logs body or decoder diagnostics.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(5 * time.Second))
	wire, err := io.ReadAll(io.LimitReader(r.Body, clusterSSHSourceBrokerLimit+1))
	var request clusterSSHSourceBrokerRequest
	if err != nil || b == nil || openClusterSSHSourceBroker(b.requestCipher, wire, &request) != nil || !request.validSource(time.Now()) {
		fail(http.StatusUnauthorized)
		return
	}
	reply := func(status string, snapshot *clusterSSHPreparationSnapshot, targets *clusterSSHJoinedTargets) {
		wire, err := sealClusterSSHSourceBroker(b.responseCipher, clusterSSHSourceBrokerResponse{Joining: request.Joining, Joined: request.Joined, Version: 55, ID: request.ID, Status: status, Snapshot: snapshot, Targets: targets})
		if err != nil {
			fail(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", clusterSSHSourceBrokerMedia)
		_, _ = w.Write(wire)
	}
	if request.Lease.ControllerHolder != b.holder {
		reply("not_owner", nil, nil)
		return
	}
	// Replay memory is bounded and fails closed when full. Replays are never
	// a reason to renew authority or adopt an earlier source-action Job.
	b.mu.Lock()
	now := time.Now().Unix()
	for id, expires := range b.seen {
		if expires <= now {
			delete(b.seen, id)
		}
	}
	_, replay := b.seen[request.ID]
	handlerReady := b.read != nil
	if validClusterSSHIdentityRecoveryLease(request.Lease) {
		handlerReady = b.readRecovery != nil
	}
	if request.Joined {
		handlerReady = b.readJoined != nil
	}
	accepted := !replay && len(b.seen) < 128 && b.active < 2 && handlerReady
	if accepted {
		b.seen[request.ID] = request.ExpiresAt
		b.active++
	}
	b.mu.Unlock()
	if !accepted {
		reply("unavailable", nil, nil)
		return
	}
	defer func() { b.mu.Lock(); b.active--; b.mu.Unlock() }()
	ctx, cancel := context.WithDeadline(r.Context(), time.Unix(request.ExpiresAt, 0))
	defer cancel()
	if request.AcceptBefore != 0 {
		// The shared listener normally bounds response writes at forty seconds.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Unix(request.ExpiresAt, 0))
	}
	ctx, stop := context.WithTimeout(ctx, request.snapshotTimeout())
	defer stop()
	if request.Joined {
		value, err := b.readJoined(ctx, request)
		if err != nil || ctx.Err() != nil {
			reply("unavailable", nil, nil)
			return
		}
		reply("joined_nodes_ok", nil, &value)
		return
	}

	if validClusterSSHIdentityRecoveryLease(request.Lease) {
		if b.readRecovery(ctx, request) != nil || ctx.Err() != nil {
			reply("unavailable", nil, nil)
			return
		}
		reply("recovery_node_ok", nil, nil)
		return
	}
	value, err := b.read(ctx, request)
	if err != nil || ctx.Err() != nil {
		reply("unavailable", nil, nil)
		return
	}
	reply("ok", &value, nil)
}
