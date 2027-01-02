package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

type workerEffect struct {
	Installation string `json:"installation"`
	Worker       string `json:"worker_guid"`
	Site         int64  `json:"site_id"`
	Pod          string `json:"pod_uid"`
	Node         string `json:"node_name"`
	Generation   int64  `json:"route_generation"`
	Effect       string `json:"effect"`
	Kind         string `json:"kind"`
	Agent        string `json:"agent_guid"`
	Job          int64  `json:"job_id"`
	Token        string `json:"token_sha256"`
	Nonce        string `json:"grant_nonce_sha256"`
	Challenge    string `json:"challenge"`
}

var workerEffectKind = regexp.MustCompile("^[a-z][a-z0-9_]{0,63}$")
var workerEffectChallenge = regexp.MustCompile("^[a-f0-9]{32}$")

func (q *workerEffect) decode(raw []byte) bool {
	fields, err := schedulerAdmissionMetadata(string(raw))
	if err != nil || len(fields) != 13 || json.Unmarshal(raw, q) != nil {
		return false
	}
	for _, name := range []string{"installation", "worker_guid", "site_id", "pod_uid", "node_name", "route_generation", "effect", "kind", "agent_guid", "job_id", "token_sha256", "grant_nonce_sha256", "challenge"} {
		if value, ok := fields[name]; !ok || string(value) == "null" {
			return false
		}
	}
	return q.Site > 0 && q.Site < 1<<53 && q.Generation > 0 && q.Generation < 1<<53 && q.Job >= 0 && q.Job < 1<<53 &&
		vipScopeUUID(q.Installation) && vipScopeUUID(q.Pod) && q.Worker == schedulerK3sSiteWorkerGUID(q.Site) && schedulerPlacementName(q.Node) &&
		textInSet(q.Effect, "admit", "dispatch", "heartbeat", "tunnel_control", "grant", "grant_reply", "progress", "shell_input", "desktop_input", "queue") &&
		(q.Kind == "" || workerEffectKind.MatchString(q.Kind)) && (q.Agent == "" || normalizeCanonicalGUID(q.Agent) == q.Agent) &&
		(q.Token == "" || clusterSSHSourceObservationRE.MatchString(q.Token)) && (q.Nonce == "" || clusterSSHSourceObservationRE.MatchString(q.Nonce)) && workerEffectChallenge.MatchString(q.Challenge)
}

// The Worker holds its original assignment, admission and effect locks.
// Read the committed placement without trying to lock it a second time
// through the API. Never admit a requester using a new uncommitted route.
func (q workerEffect) check(ctx context.Context, db *sql.DB, g expansionGrant) (int64, error) {
	driver, ok := db.Driver().(protectedDriver)
	if !ok || driver.runtime == nil || q.Installation != g.fence.Installation || g.fence.Closed || g.fence.Epoch == 0 || g.owner.Generation <= 0 || g.owner.Holder == "" {
		return 0, errExpansionHeld
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer rollbackQuietly(tx)
	var now time.Time
	var container string
	var placement sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT clock_timestamp(),container_name,metadata_json::jsonb->'worker_placement'`+servingWorkerRoutesSQL+`
 AND r.worker_guid=$1 AND r.site_id=$2 AND r.generation=$3 AND r.metadata_json::jsonb#>>'{worker_placement,node_name}'=$4
 AND ($5='' OR (SELECT count(*)=1 AND bool_and(ds.site_id=$2 AND LOWER(COALESCE(NULLIF(TRIM(d.status),''),'active')) IN ('active','online'))
 FROM engine.devices d LEFT JOIN engine.device_sites ds ON d.hostname=ds.device_hostname WHERE UPPER(d.guid)=$5))`,
		q.Worker, q.Site, q.Generation, q.Node, q.Agent).Scan(&now, &container, &placement)
	if err != nil || container != siteWorkerPodNameForSite(q.Site) || nativeWorkerRoutePodUID(placement, q.Worker, q.Site, container, q.Generation) != q.Pod || !now.Before(g.until) || tx.Commit() != nil {
		return 0, errExpansionHeld
	}
	live := driver.runtime.latest.Load()
	if live == nil || !live.grant.coversGrant(g, time.Now()) || ctx.Err() != nil {
		return 0, errExpansionHeld
	}
	return now.UnixMilli(), nil
}

// Only a freshness observation for the exact challenged request over the
// authenticated Worker transport. The durable charge remains authoritative
// even if this reply is delayed, lost or sent immediately before closure.
func protectedWorkerAuthority(auth *authService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		g, bound := r.Context().Value(protectedRequestGrantKey{}).(expansionGrant)
		if !bound || auth == nil || r.Method != "POST" || r.URL.RawQuery != "" || r.URL.RawPath != "" || !clusterWorkerRoutesEnabled() {
			http.NotFound(w, r)
			return
		}
		store, ok := auth.store.(*postgresOperatorStore)
		if !ok || store == nil || store.db == nil {
			w.WriteHeader(503)
			return
		}
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		var q workerEffect
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
		if err != nil || !q.decode(raw) {
			w.WriteHeader(400)
			return
		}
		review := workerIdentityReview{Token: token, Site: q.Site, PodUID: q.Pod}
		expiry := time.Unix(review.tokenExpiry(time.Now().Unix()), 0)
		if !ok || !expiry.After(time.Now()) {
			w.WriteHeader(401)
			return
		}
		if g.until.Before(expiry) {
			expiry = g.until
		}
		ctx, cancel := context.WithDeadline(r.Context(), expiry)
		defer cancel()
		if verifyResultReporter(ctx, review) != nil {
			w.WriteHeader(403)
			return
		}
		issued, err := q.check(ctx, store.db, g)
		if err != nil || issued <= 0 || issued >= expiry.UnixMilli() {
			w.WriteHeader(503)
			return
		}
		digest := sha256.Sum256(raw)
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 200, map[string]any{"challenge": q.Challenge, "binding": hex.EncodeToString(digest[:]), "owner": g.owner.Holder, "generation": g.owner.Generation, "epoch": g.fence.Epoch, "issued_at_ms": issued, "expires_at_ms": expiry.UnixMilli()})
	}
}
