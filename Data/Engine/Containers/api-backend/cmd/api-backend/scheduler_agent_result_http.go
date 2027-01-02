package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// The Operator service uses cluster HTTP. Protect the projected bearer on that
// hop and authenticate its answer against a fresh challenge. The existing
// Engine/Operator secret never reaches a worker.
func workerReviewCipher(secret []byte) (cipher.AEAD, error) {
	if len(secret) < 32 {
		return nil, errors.New("operator proof unavailable")
	}
	k := hmac.New(sha256.New, secret)
	k.Write([]byte("borealis/worker-identity-review/v1"))
	key := k.Sum(nil)
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

type workerReviewChallenge struct {
	ID     string               `json:"id"`
	Review workerIdentityReview `json:"review"`
}

func (o *borealisOperator) sealedWorkerReview(ctx context.Context, encoded string) (map[string]any, int, error) {
	aead, err := workerReviewCipher(o.secret)
	if err != nil {
		return nil, 503, err
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	var challenge workerReviewChallenge
	if err != nil || openClusterSSHVIP(aead, "worker-review/request", raw, &challenge, 32<<10) != nil || !vipScopeUUID(challenge.ID) {
		return nil, 400, errors.New("invalid worker proof")
	}
	_, status, err := o.verifySiteWorkerIdentity(ctx, map[string]any{"site_id": challenge.Review.Site, "pod_uid": challenge.Review.PodUID, "token": challenge.Review.Token})
	if err != nil {
		return nil, status, err
	}
	proof, err := sealClusterSSHVIP(aead, "worker-review/accepted", challenge.ID, 256)
	if err != nil {
		return nil, 503, errors.New("operator proof unavailable")
	}
	return map[string]any{"proof": base64.RawURLEncoding.EncodeToString(proof)}, 200, nil
}

func verifyResultReporter(ctx context.Context, review workerIdentityReview) error {
	client, configured := newBorealisOperatorClientFromEnv()
	if !configured {
		return errors.New("operator unavailable")
	}
	aead, err := workerReviewCipher([]byte(strings.TrimSpace(os.Getenv("BOREALIS_OPERATOR_SECRET"))))
	if err != nil {
		return err
	}
	id := newClusterUUID()
	raw, err := sealClusterSSHVIP(aead, "worker-review/request", workerReviewChallenge{id, review}, 32<<10)
	if err != nil {
		return err
	}
	client.httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	reply, err := client.command(ctx, "VerifySiteWorkerIdentity", map[string]any{"sealed": base64.RawURLEncoding.EncodeToString(raw)})
	if err != nil {
		return err
	}
	result, _ := reply["result"].(map[string]any)
	encoded, _ := result["proof"].(string)
	raw, err = base64.RawURLEncoding.DecodeString(encoded)
	var accepted string
	if reply["ok"] != true || reply["verb"] != "VerifySiteWorkerIdentity" || err != nil || openClusterSSHVIP(aead, "worker-review/accepted", raw, &accepted, 256) != nil || subtle.ConstantTimeCompare([]byte(accepted), []byte(id)) != 1 {
		return errResultBinding
	}
	return nil
}

func schedulerAgentResultHandler(auth *authService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		if !clusterWorkerRoutesEnabled() {
			http.NotFound(w, r)
			return
		}
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		review := workerIdentityReview{Token: token}
		expiry := review.tokenExpiry(time.Now().Unix())
		if !ok || expiry == 0 {
			writeJSON(w, 401, map[string]any{"error": "worker_identity_required"})
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
		fields, parseErr := schedulerAdmissionMetadata(string(raw))
		var report schedulerAgentResult
		if err != nil || parseErr != nil || len(fields) != 9 || r.URL.RawQuery != "" || json.Unmarshal(raw, &report) != nil {
			writeJSON(w, 400, map[string]any{"error": "invalid_worker_result"})
			return
		}
		for _, k := range []string{"site_id", "pod_uid", "generation", "agent_guid", "job_id", "token", "status", "stdout", "stderr"} {
			if v, ok := fields[k]; !ok || string(v) == "null" {
				writeJSON(w, 400, map[string]any{"error": "invalid_worker_result"})
				return
			}
		}
		if _, _, err := report.normalized(); err != nil {
			writeJSON(w, 400, map[string]any{"error": "invalid_worker_result"})
			return
		}
		review.Site, review.PodUID = report.Site, report.Pod
		deadline := time.Now().Add(12 * time.Second)
		if expires := time.Unix(expiry, 0); expires.Before(deadline) {
			deadline = expires
		}
		ctx, cancel := context.WithDeadline(r.Context(), deadline)
		defer cancel()
		if err = verifyResultReporter(ctx, review); err != nil {
			writeJSON(w, 403, map[string]any{"error": "worker_identity_unverified"})
			return
		}
		store, ok := auth.store.(*postgresOperatorStore)
		if !ok || store == nil {
			writeJSON(w, 503, map[string]any{"error": "scheduler_unavailable"})
			return
		}
		committed, err := report.submit(ctx, store.db)
		switch {
		case errors.Is(err, errResultKind):
			writeJSON(w, 409, map[string]any{"error": "operation_specific_receipt"})
		case errors.Is(err, errResultBinding), errors.Is(err, sql.ErrNoRows):
			writeJSON(w, 409, map[string]any{"error": "worker_result_unbound"})
		case err != nil:
			writeJSON(w, 503, map[string]any{"error": "scheduler_unavailable"})
		case committed:
			writeJSON(w, 200, map[string]any{"status": "committed", "job_id": report.Job, "worker_operation": map[string]any{"version": 1, "token": report.Token}})
		default:
			writeJSON(w, 202, map[string]any{"status": "pending"})
		}
	}
}
