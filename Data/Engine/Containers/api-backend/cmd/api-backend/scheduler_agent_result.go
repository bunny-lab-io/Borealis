package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Only the elected scheduler can turn an authenticated report into a final
// activity and release its admission charge. The Agent retains unacknowledged
// reports and may resubmit through the site's replacement worker.
type schedulerAgentResult struct {
	Site       int64  `json:"site_id"`
	Pod        string `json:"pod_uid"`
	Generation int64  `json:"generation"`
	Agent      string `json:"agent_guid"`
	Job        int64  `json:"job_id"`
	Token      string `json:"token"`
	Status     string `json:"status"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
}

var errResultBinding = errors.New("worker result does not match its current assignment")
var errResultKind = errors.New("worker result requires operation-specific settlement")

func (r schedulerAgentResult) normalized() (string, string, error) {
	if r.Site <= 0 || r.Site > (1<<53)-1 || r.Generation <= 0 || r.Generation > (1<<53)-1 || !vipScopeUUID(r.Pod) || r.Agent == "" || normalizeCanonicalGUID(r.Agent) != r.Agent {
		return "", "", errResultBinding
	}
	if strings.ContainsRune(r.Stdout, 0) || strings.ContainsRune(r.Stderr, 0) {
		return "", "", errResultBinding
	}
	status := r.Status
	switch status {
	case "Completed":
		status = "Success"
	case "Failed", "Skipped":
	default:
		return "", "", errResultBinding
	}
	digest, err := schedulerTerminalReceiptDigest(r.Job, status, r.Stdout, r.Stderr, r.Token)
	return status, digest, err
}

// Locks the reporting placement, serving member, device and site assignment.
// The original grant may belong to an older Pod on a different Engine.
func (r schedulerAgentResult) lockAssignment(ctx context.Context, tx *sql.Tx) (string, json.RawMessage, error) {
	var raw, container string
	guid := schedulerK3sSiteWorkerGUID(r.Site)
	err := tx.QueryRowContext(ctx, `SELECT r.metadata_json,r.container_name
		FROM engine.job_scheduler_worker_routes r
		JOIN engine.cluster_nodes n ON n.node_name=r.metadata_json::jsonb#>>'{worker_placement,node_name}'
		WHERE r.worker_guid=$1 AND r.site_id=$2 AND r.generation=$3 AND r.status='active'
		AND n.membership_state='Active' AND n.application_state='active'
		AND NOT EXISTS (SELECT 1 FROM engine.job_scheduler_worker_routes other
		    WHERE other.site_id=r.site_id AND other.status='active' AND other.worker_guid<>r.worker_guid)
		FOR UPDATE OF r FOR SHARE OF n`, guid, r.Site, r.Generation).Scan(&raw, &container)
	if err != nil {
		return "", nil, err
	}
	metadata, err := schedulerAdmissionMetadata(raw)
	if err != nil {
		return "", nil, err
	}
	pod := nativeWorkerRoutePodUID(sql.NullString{String: string(metadata[schedulerWorkerPlacementKey]), Valid: true}, guid, r.Site, container, r.Generation)
	if pod != r.Pod || container != siteWorkerPodNameForSite(r.Site) {
		return "", nil, errResultBinding
	}
	var device string
	err = tx.QueryRowContext(ctx, `SELECT d.hostname FROM engine.devices d JOIN engine.device_sites ds ON ds.device_hostname=d.hostname
		WHERE UPPER(d.guid)=$1 AND ds.site_id=$2 AND LOWER(COALESCE(NULLIF(TRIM(d.status),''),'active')) IN ('active','online')
        AND NOT EXISTS (SELECT 1 FROM engine.devices other WHERE UPPER(other.guid)=UPPER(d.guid) AND other.guid<>d.guid)
		FOR SHARE OF d,ds`, r.Agent, r.Site).Scan(&device)
	return device, metadata[schedulerWorkerAdmissionKey], err
}

func (r schedulerAgentResult) boundResult(raw, digest string) (map[string]json.RawMessage, bool, error) {
	meta, err := schedulerAdmissionMetadata(raw)
	if err != nil {
		return nil, false, err
	}
	op, err := schedulerAdmissionMetadata(string(meta[schedulerWorkerOperationKey]))
	if err != nil {
		return nil, false, errResultBinding
	}
	proof, ok := grantedWorkerReceipt(r.Job, op)
	if !ok || proof == nil || proof.agent != r.Agent || proof.token != r.Token ||
		string(op["site_id"]) != strconv.FormatInt(r.Site, 10) || string(op["worker_guid"]) != strconv.Quote(schedulerK3sSiteWorkerGUID(r.Site)) {
		return nil, false, errResultBinding
	}
	if proof.digest != "" && proof.digest != digest {
		return nil, false, errResultBinding
	}
	if proof.kind != "quick_job_run" {
		return nil, false, errResultKind
	}
	return op, proof.digest != "", nil
}

// A retry must pass the same authorization and content checks as a first
// report. Only a successful transaction (including the lease check) can ack.
func (r schedulerAgentResult) settle(ctx context.Context, tx *sql.Tx, protected bool) error {
	status, digest, err := r.normalized()
	if err != nil {
		return err
	}
	if _, err = requireSchedulerLeadership(ctx, tx); err != nil {
		return err
	}
	// Admission takes the original node lock before the route and activity.
	// Recheck the node against the locked grant after a Pod relocation.
	var originalNode string
	err = tx.QueryRowContext(ctx, `SELECT metadata_json::jsonb#>>'{worker_operation,node_name}' FROM engine.activity_history WHERE id=$1`, r.Job).Scan(&originalNode)
	if err != nil {
		return err
	}
	if !schedulerPlacementName(originalNode) {
		return errResultBinding
	}
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "borealis.worker-admission.v1/node/"+originalNode); err != nil {
		return err
	}
	hostname, ledger, err := r.lockAssignment(ctx, tx)
	if err != nil {
		return err
	}
	var raw, savedStatus, savedOut, savedErr string
	err = tx.QueryRowContext(ctx, `SELECT metadata_json,status,COALESCE(stdout,''),COALESCE(stderr,'') FROM engine.activity_history WHERE id=$1 AND LOWER(hostname)=LOWER($2) FOR UPDATE`, r.Job, hostname).Scan(&raw, &savedStatus, &savedOut, &savedErr)
	if err != nil {
		return err
	}
	op, committed, err := r.boundResult(raw, digest)
	if err != nil {
		return err
	}
	if string(op["node_name"]) != strconv.Quote(originalNode) {
		return errResultBinding
	}
	if committed {
		if savedStatus != status || savedOut != r.Stdout || savedErr != r.Stderr {
			return errResultBinding
		}
		return nil
	}
	if protected {
		if err := reconcileProtectedScriptReceipt(ctx, tx, raw, r.Job); err != nil {
			return err
		}
	}
	if !validWorkerChargeLedger(ledger) {
		return errResultBinding
	}
	guid := schedulerK3sSiteWorkerGUID(r.Site)
	ref := make(map[string]json.RawMessage, 7)
	for _, key := range []string{"job_id", "node_name", "pod_uid", "route_generation", "site_id", "kind", "agent_guid"} {
		ref[key] = op[key]
	}
	refRaw, _ := json.Marshal(ref)
	// The placement row is locked. Remove only the original charge and
	// require its count to match the complete retained ledger.
	var remaining int64
	err = tx.QueryRowContext(ctx, `UPDATE engine.job_scheduler_worker_routes
		SET metadata_json=(metadata_json::jsonb #- ARRAY['worker_admission','operations',$2])::text
		WHERE worker_guid=$1 AND metadata_json::jsonb#>'{worker_admission,version}'='1'::jsonb
		AND metadata_json::jsonb#>ARRAY['worker_admission','operations',$2]=$3::jsonb
		RETURNING (SELECT count(*) FROM jsonb_object_keys(metadata_json::jsonb#>'{worker_admission,operations}'))`, guid, r.Token, string(refRaw)).Scan(&remaining)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE engine.job_scheduler_workers SET claimed_count=$2 WHERE worker_guid=$1 AND claimed_count=$2::bigint+1`, guid, remaining)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errResultBinding
	}
	_, err = tx.ExecContext(ctx, `UPDATE engine.activity_history SET metadata_json=jsonb_set(metadata_json::jsonb,'{worker_operation,receipt_sha256}',to_jsonb($2::text))::text,
		status=$3,stdout=$4,stderr=$5,updated_at=EXTRACT(EPOCH FROM now())::bigint,finished_at=EXTRACT(EPOCH FROM now())::bigint WHERE id=$1`, r.Job, digest, status, r.Stdout, r.Stderr)
	return err
}

// Use a dedicated status outside every dispatch lane. A queued report can
// never run as a new endpoint job. One row per activity bounds retries.
const agentResultPending = "awaiting_agent_result_commit"
const agentResultKind = "agent_terminal_receipt"

func (r schedulerAgentResult) submit(ctx context.Context, db *sql.DB) (bool, error) {
	normalizedStatus, digest, err := r.normalized()
	if err != nil {
		return false, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer rollbackQuietly(tx)
	host, _, err := r.lockAssignment(ctx, tx)
	if err != nil {
		return false, err
	}
	var raw string
	var outputMatches bool
	err = tx.QueryRowContext(ctx, `SELECT metadata_json,COALESCE(status=$3 AND stdout=$4 AND stderr=$5,false)
        FROM engine.activity_history WHERE id=$1 AND LOWER(hostname)=LOWER($2) FOR SHARE`,
		r.Job, host, normalizedStatus, r.Stdout, r.Stderr).Scan(&raw, &outputMatches)
	if err != nil {
		return false, err
	}
	_, terminal, err := r.boundResult(raw, digest)
	if err != nil {
		return false, err
	}
	if terminal && !outputMatches {
		return false, errResultBinding
	}
	key := "agent-result:" + strconv.FormatInt(r.Job, 10)
	var old, status string
	err = tx.QueryRowContext(ctx, `SELECT payload_json,status FROM engine.job_scheduler_work_items WHERE dedupe_key=$1 AND kind=$2 AND site_id=$3 FOR UPDATE`, key, agentResultKind, r.Site).Scan(&old, &status)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if err == nil {
		var previous schedulerAgentResult
		if status != agentResultPending && status != agentResultCommitted {
			return false, errResultBinding
		}
		if err := openQueuedResult(key, status, old, &previous); err != nil {
			return false, err
		}
		samePlacement := previous.Pod == r.Pod && previous.Generation == r.Generation
		previous.Pod, previous.Generation = r.Pod, r.Generation
		if previous != r {
			return false, errResultBinding
		}
		if status == agentResultCommitted {
			if !terminal {
				return false, errResultBinding
			}
			return true, tx.Commit()
		}
		if samePlacement {
			return false, tx.Commit()
		}
	}
	body, err := sealQueuedResult(key, agentResultPending, r)
	if err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO engine.job_scheduler_work_items AS w
        (dedupe_key,kind,site_id,lane,payload_json,status,available_at,created_at,updated_at)
        VALUES($1,$2,$3,'scheduler',$4,$5,0,EXTRACT(EPOCH FROM now())::bigint,EXTRACT(EPOCH FROM now())::bigint)
        ON CONFLICT(dedupe_key) DO UPDATE SET payload_json=EXCLUDED.payload_json,available_at=0,updated_at=EXCLUDED.updated_at
        WHERE w.kind=EXCLUDED.kind AND w.status=EXCLUDED.status AND w.site_id=EXCLUDED.site_id`, key, agentResultKind, r.Site, body, agentResultPending)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return false, errResultBinding
	}
	return false, tx.Commit()
}

const agentResultCommitted = "agent_result_committed"

// Go's internal JSON representation can escape a bounded output byte as six
// bytes. The Agent wire and receipt digest retain their original 1 MiB bound.
const queuedResultLimit = 4 << 20

func sealQueuedResult(key, status string, r schedulerAgentResult) (string, error) {
	aead, err := workerReviewCipher([]byte(strings.TrimSpace(os.Getenv("BOREALIS_OPERATOR_SECRET"))))
	if err != nil {
		return "", err
	}
	blob, err := sealClusterSSHVIP(aead, key+"/"+status, r, queuedResultLimit)
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(map[string]string{"sealed": base64.RawStdEncoding.EncodeToString(blob)})
	return string(body), err
}

func openQueuedResult(key, status, raw string, r *schedulerAgentResult) error {
	var envelope struct {
		Sealed string `json:"sealed"`
	}
	if len(raw) > 6<<20 || json.Unmarshal([]byte(raw), &envelope) != nil {
		return errResultBinding
	}
	aead, err := workerReviewCipher([]byte(strings.TrimSpace(os.Getenv("BOREALIS_OPERATOR_SECRET"))))
	if err != nil {
		return err
	}
	blob, err := base64.RawStdEncoding.DecodeString(envelope.Sealed)
	if err != nil || openClusterSSHVIP(aead, key+"/"+status, blob, r, queuedResultLimit) != nil || key != "agent-result:"+strconv.FormatInt(r.Job, 10) {
		return errResultBinding
	}
	return nil
}

type pendingAgentResult struct {
	id       int64
	key, raw string
}

func (m *goSchedulerManager) commitPendingAgentResult(ctx context.Context, p pendingAgentResult) error {
	var report schedulerAgentResult
	if err := openQueuedResult(p.key, agentResultPending, p.raw, &report); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	tx, err := m.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollbackQuietly(tx)
	if err = report.settle(ctx, tx, m.cfg.protected != nil); err != nil {
		return err
	}
	ack, err := sealQueuedResult(p.key, agentResultCommitted, report)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE engine.job_scheduler_work_items SET status=$5,payload_json=$6,finished_at=EXTRACT(EPOCH FROM now())::bigint
        WHERE id=$1 AND kind=$2 AND status=$3 AND payload_json=$4`, p.id, agentResultKind, agentResultPending, p.raw, agentResultCommitted, ack)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return errResultBinding
	}
	if _, err = requireSchedulerLeadership(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (m *goSchedulerManager) processAgentResults(ctx context.Context) error {
	// Load IDs only. Encrypted, potentially large reports are processed one at a time.
	rows, err := m.store.db.QueryContext(ctx, `SELECT id FROM engine.job_scheduler_work_items WHERE kind=$1 AND status=$2
        AND available_at<=EXTRACT(EPOCH FROM now()) ORDER BY available_at,id LIMIT 16`, agentResultKind, agentResultPending)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	var failures error
	for _, id := range ids {
		p := pendingAgentResult{id: id}
		err = m.store.db.QueryRowContext(ctx, `SELECT dedupe_key,payload_json FROM engine.job_scheduler_work_items WHERE id=$1 AND status=$2 AND kind=$3`, id, agentResultPending, agentResultKind).Scan(&p.key, &p.raw)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return errors.Join(failures, err)
		}
		if err = m.commitPendingAgentResult(ctx, p); err == nil {
			continue
		}
		failures = errors.Join(failures, fmt.Errorf("result queue item %d: %w", id, err))
		// The Agent retains its report. Delay only this row, allowing other
		// sites to progress while an original charge or placement is repaired.
		retryTx, retryErr := m.beginWorkerRouteMutation(ctx)
		if retryErr != nil {
			return errors.Join(failures, retryErr)
		}
		_, retryErr = retryTx.ExecContext(ctx, `UPDATE engine.job_scheduler_work_items SET available_at=EXTRACT(EPOCH FROM now())::bigint+30,attempt_count=attempt_count+1 WHERE id=$1 AND payload_json=$2 AND status=$3`, id, p.raw, agentResultPending)
		if retryErr != nil {
			rollbackQuietly(retryTx)
			return errors.Join(failures, retryErr)
		}
		if retryErr = retryTx.Commit(); retryErr != nil {
			return errors.Join(failures, retryErr)
		}
	}
	return failures
}

// A charged Agent operation can finish before the original dispatch reply.
// Reconcile only the scheduler's exact prior script reservation, while the
// elected scheduler still holds the activity and original charge. Failure
// anywhere in result settlement rolls this update back too.
func reconcileProtectedScriptReceipt(ctx context.Context, tx *sql.Tx, activity string, job int64) error {
	meta, err := schedulerAdmissionMetadata(activity)
	if err != nil {
		return err
	}
	if meta["scheduler_execution_id"] == nil && meta["scheduler_work_id"] == nil && meta["scheduler_holder"] == nil && meta["scheduler_generation"] == nil {
		return nil
	}
	var id, gen int64
	var holder, execution string
	if json.Unmarshal(meta["scheduler_execution_id"], &execution) != nil || json.Unmarshal(meta["scheduler_work_id"], &id) != nil ||
		json.Unmarshal(meta["scheduler_holder"], &holder) != nil || json.Unmarshal(meta["scheduler_generation"], &gen) != nil || id <= 0 || gen <= 0 || holder == "" {
		return errResultBinding
	}
	index, ok := strings.CutPrefix(execution, fmt.Sprintf("work:%d:script:", id))
	i, e := strconv.ParseUint(index, 10, 63)
	if !ok || e != nil || strconv.FormatUint(i, 10) != index {
		return errResultBinding
	}
	key := "script:" + index
	// Do not invert the ordinary work-item -> activity lock order.
	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT payload_json FROM engine.job_scheduler_work_items
 WHERE id=$1 AND kind=$2 AND attempt_count>=$3 FOR UPDATE NOWAIT`, id, schedulerKindScheduledRun, gen).Scan(&raw); err != nil {
		return err
	}
	payload, err := schedulerAdmissionMetadata(raw)
	if err != nil {
		return err
	}
	var records map[string]schedulerExecutionRecord
	if err = json.Unmarshal(payload["executions"], &records); err != nil {
		return errResultBinding
	}
	record := records[key]
	if record.ID != execution || record.ActivityID != job || record.Holder != holder || record.Generation != gen ||
		record.ResultID != strconv.FormatInt(job, 10) || !stringInSet(record.State, "dispatching", "acknowledged") {
		return errResultBinding
	}
	if record.State == "acknowledged" {
		return nil
	}
	record.State = "acknowledged"
	return storeSchedulerExecution(withSchedulerExecution(ctx, key), tx, schedulerWorkItem{ID: id}, record)
}

// Called with the original work item locked. Acknowledged dispatch does not
// imply successful execution. Preserve both failed and successful receipts.
func confirmedScriptReceipt(ctx context.Context, tx *sql.Tx, item schedulerWorkItem, job int64) bool {
	record, err := loadSchedulerExecution(ctx, tx, item)
	if err != nil || item.Kind != schedulerKindScheduledRun || record.State != "acknowledged" || job <= 0 ||
		record.ActivityID != job || record.ResultID != strconv.FormatInt(job, 10) || record.Holder != item.LeaseOwner ||
		record.Generation != item.AttemptCount {
		return false
	}
	var raw, status, stdout, stderr string
	if tx.QueryRowContext(ctx, `SELECT metadata_json,status,stdout,stderr FROM engine.activity_history
  WHERE id=$1 AND finished_at IS NOT NULL AND metadata_json::jsonb->>'scheduler_execution_id'=$2
  AND metadata_json::jsonb->>'scheduler_holder'=$3 AND metadata_json::jsonb->>'scheduler_generation'=$4
  AND metadata_json::jsonb->>'scheduler_work_id'=$5 FOR SHARE NOWAIT`, job, record.ID, record.Holder,
		strconv.FormatInt(record.Generation, 10), strconv.FormatInt(item.ID, 10)).Scan(&raw, &status, &stdout, &stderr) != nil {
		return false
	}
	meta, err := schedulerAdmissionMetadata(raw)
	if err != nil {
		return false
	}
	op, err := schedulerAdmissionMetadata(string(meta[schedulerWorkerOperationKey]))
	proof, valid := grantedWorkerReceipt(job, op)
	if err != nil || !valid || proof == nil || proof.kind != "quick_job_run" || proof.digest == "" {
		return false
	}
	digest, err := schedulerTerminalReceiptDigest(job, status, stdout, stderr, proof.token)
	return err == nil && digest == proof.digest
}
