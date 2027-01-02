package agentruntime

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	agentconfig "github.com/bunny-lab-io/borealis/go-agent/internal/config"
	"regexp"
	"strings"
	"time"
)

// Pin the Worker process to the Engine's authenticated route at registration.
type workerEffectRoute struct {
	workerAssignment
	installation, pod, node, agent string
}

var workerEffectID = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$")
var workerAgentID = regexp.MustCompile("^[0-9A-F]{8}(-[0-9A-F]{4}){3}-[0-9A-F]{12}$")

func workerIdentity(ack []any, route agentconfig.RemoteOpsSection, guid string) (workerEffectRoute, error) {
	var r workerEffectRoute
	if !route.RequireWorkerRouteAck || len(ack) != 1 || validateSocketRegistrationAck(ack, route) != nil {
		return r, errWorkerOperation
	}
	body, _ := ack[0].(map[string]any)
	id, _ := body["worker_identity"].(map[string]any)
	r.workerAssignment = workerAssignment{route.SiteID, route.WorkerGUID, route.RouteGeneration}
	r.agent = strings.ToUpper(guid)
	r.installation, _ = id["installation"].(string)
	r.pod, _ = id["pod_uid"].(string)
	r.node, _ = id["node_name"].(string)
	if len(id) != 3 || !workerEffectID.MatchString(r.installation) || !workerEffectID.MatchString(r.pod) ||
		!workerEffectID.MatchString(r.WorkerGUID) || !workerAgentID.MatchString(r.agent) || len(r.node) == 0 || len(r.node) > 253 {
		return workerEffectRoute{}, errWorkerOperation
	}
	return r, nil
}

type workerEffectOwner struct {
	owner             string
	generation, epoch int64
}

type workerDecision struct {
	status  string
	owner   workerEffectOwner
	until   time.Time
	expires int64
}

func (d workerDecision) current() bool {
	now := time.Now()
	return d.status == "execute" && now.Before(d.until) && now.UnixMilli() < d.expires
}

func workerEffectKind(event string, payload map[string]any) string {
	switch event {
	case "vpn_shell_open":
		return "shell"
	case "file_management_request":
		switch payload["action"] {
		case "upload_start":
			return "file_transfer_upload"
		case "download_start":
			return "file_transfer_download"
		}
	}
	return event
}

func workerEffectHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func (r workerEffectRoute) binding(key agentconfig.WorkerOperationKey, nonce, kind, challenge string) string {
	// Sorted ASCII matches the authenticated Worker-to-Engine request.
	// The Agent journal already binds the nonce to the exact payload.
	raw, _ := json.Marshal(map[string]any{
		"worker_guid": r.WorkerGUID, "site_id": r.SiteID, "route_generation": r.Generation, "node_name": r.node,
		"pod_uid": r.pod, "installation": r.installation, "challenge": challenge, "kind": kind, "agent_guid": r.agent,
		"job_id": key.JobID, "effect": "grant_reply", "token_sha256": workerEffectHash(key.Token), "grant_nonce_sha256": workerEffectHash(nonce),
	})
	return workerEffectHash(string(raw))
}

func workerPermitNumber(value any) int64 {
	n, valid := workerOperationInteger(value)
	if !valid {
		return 0
	}
	return n
}

// A final positive packet represents one already charged in-flight effect.
// Replaying it against another input, attempt, route or receipt query fails.
func (c *workerOperationConnection) requestWorkerDecision(ctx context.Context, key agentconfig.WorkerOperationKey, nonce, kind string, settlement bool) (workerDecision, error) {
	var d workerDecision
	if !c.currentRoute() || c.identity.installation == "" || ctx.Err() != nil {
		return d, errWorkerOperation
	}
	challenge := make([]byte, 16)
	if _, err := rand.Read(challenge); err != nil {
		return d, err
	}
	id := hex.EncodeToString(challenge)
	proof := map[string]any{"version": 1, "nonce": nonce, "challenge": id, "settlement": settlement}
	const budget = 10 * time.Second
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	start := time.Now()
	ack, err := c.emitter.EmitWithAck(ctx, "quick_job_progress", map[string]any{
		"job_id": key.JobID, "status": "Running", "context": map[string]any{"worker_operation": workerOperationCorrelation(key.Token)},
		"worker_operation_preflight": proof,
	}, budget)
	if err != nil || len(ack) != 1 {
		return d, errWorkerOperation
	}
	body, _ := ack[0].(map[string]any)
	echo, _ := body["worker_operation_preflight"].(map[string]any)
	v := workerPermitNumber(echo["version"])
	op, _ := body["worker_operation"].(map[string]any)
	ov := workerPermitNumber(op["version"])
	job := workerPermitNumber(body["job_id"])
	status, _ := body["status"].(string)
	if len(echo) != 4 || v != 1 || echo["nonce"] != nonce || echo["challenge"] != id || echo["settlement"] != settlement ||
		len(op) != 2 || ov != 1 || op["token"] != key.Token || job != key.JobID {
		return d, errWorkerOperation
	}
	if len(body) == 4 && ((settlement && (status == "issued" || status == "ungranted")) || (!settlement && status == "deny")) {
		if ctx.Err() != nil || !c.currentRoute() {
			return d, errWorkerOperation
		}
		d.status = status
		return d, nil
	}
	permit, _ := body["worker_authority"].(map[string]any)
	if settlement || status != "execute" || len(body) != 5 || len(permit) != 7 || permit["challenge"] != id ||
		permit["binding"] != c.identity.binding(key, nonce, kind, id) {
		return d, errWorkerOperation
	}
	d.owner.owner, _ = permit["owner"].(string)
	d.owner.generation = workerPermitNumber(permit["generation"])
	d.owner.epoch = workerPermitNumber(permit["epoch"])
	issued := workerPermitNumber(permit["issued_at_ms"])
	d.expires = workerPermitNumber(permit["expires_at_ms"])
	if strings.TrimSpace(d.owner.owner) == "" || len(d.owner.owner) > 253 || d.owner.generation < 1 || d.owner.epoch < 1 ||
		issued < 1 || d.expires <= issued {
		return workerDecision{}, errWorkerOperation
	}
	d.status = status
	// Deduct the entire round trip using the monotonic clock, independently
	// of absolute expiry. A slow clock cannot extend the SQL owner's TTL.
	ttl := min(d.expires-issued, budget.Milliseconds())
	d.until = start.Add(time.Duration(ttl) * time.Millisecond)
	if ctx.Err() != nil {
		d.until = time.Time{}
	}
	return d, nil
}
