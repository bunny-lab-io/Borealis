package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"
)

const fencedWorkerRetirement = "fenced_taint_eviction"
const fencedWorkerPodKey = "fenced_worker_pod_uid"
const workerReplacementPendingKey = "worker_replacement_pending"

// The native release renderer supplies this digest only after comparing the
// incumbent and candidate OCI filesystems and process configuration. It is
// usable for retirement only; launch authorization stays release-specific.
func equivalentWorkerForRetirement(image string) bool {
	return immutableSiteWorkerImage(image) && image == os.Getenv("BOREALIS_EQUIVALENT_SITE_WORKER_IMAGE")
}

func immutableSiteWorkerImage(image string) bool {
	digest, worker := strings.CutPrefix(strings.TrimPrefix(image, "docker.io/"), "borealis-engine/site-worker@")
	return worker && clusterBootstrapDigestPattern.MatchString(digest)
}

// Once the release hands launch authority to the new schedulers, gracefully
// replace the previous image on a reachable worker. Serialize the idle check
// and dispatch withdrawal with admission. Older Pods' receipts stay intact.
func (m *goSchedulerManager) withdrawIdlePreviousWorker(ctx context.Context, snapshot map[string]any, desired string) (bool, error) {
	image := cleanText(snapshot["configured_image"])
	if !clusterWorkerRoutesEnabled() || image == desired || !immutableSiteWorkerImage(image) || !immutableSiteWorkerImage(desired) ||
		desired != os.Getenv("BOREALIS_STAGED_SITE_WORKER_IMAGE") ||
		snapshot["operator_launch_image"] != image || equivalentWorkerForRetirement(image) || snapshot["worker_signing_keys_hidden"] != true ||
		snapshot["ready"] != true || snapshot["kubernetes_phase"] != "Running" || cleanText(snapshot["deletion_timestamp"]) != "" {
		return false, nil
	}
	placement := schedulerWorkerPlacement(snapshot)
	if placement == nil || snapshot["name"] != siteWorkerPodNameForSite(schedulerPlacementSiteID(snapshot["site_id"])) {
		return false, nil
	}
	tx, err := m.beginWorkerRouteMutation(ctx)
	if err != nil {
		return false, err
	}
	defer rollbackQuietly(tx)
	guid, uid := cleanText(snapshot["worker_guid"]), cleanText(snapshot["uid"])
	var raw string
	var count int64
	var busy, withdrawn bool
	err = tx.QueryRowContext(ctx, `SELECT r.metadata_json,w.claimed_count,
        EXISTS (SELECT 1 FROM jsonb_each(r.metadata_json::jsonb#>'{worker_admission,operations}') item WHERE item.value->>'pod_uid'=$5),
        r.metadata_json::jsonb->'worker_placement'='null'::jsonb
        FROM engine.job_scheduler_worker_routes r JOIN engine.job_scheduler_workers w USING(worker_guid,site_id)
        WHERE r.worker_guid=$1 AND r.site_id=$2 AND r.container_name=$3 AND r.status='active'
        AND ((r.metadata_json::jsonb->'worker_placement')=($4::jsonb || jsonb_build_object('route_generation',r.generation))
           OR (r.metadata_json::jsonb->'worker_placement'='null'::jsonb AND r.metadata_json::jsonb->>'fenced_worker_pod_uid'=$5
              AND r.metadata_json::jsonb->'worker_replacement_pending'='true'::jsonb))
        AND NOT EXISTS (SELECT 1 FROM engine.job_scheduler_worker_routes other WHERE other.site_id=r.site_id AND other.worker_guid<>r.worker_guid AND other.status='active')
        FOR UPDATE OF r,w`, guid, placement["site_id"], snapshot["name"], mustJSON(placement), uid).Scan(&raw, &count, &busy, &withdrawn)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if busy || !evictedWorkerChargesSafe(raw, count) {
		return false, nil
	}
	if !withdrawn {
		_, err = tx.ExecContext(ctx, `UPDATE engine.job_scheduler_worker_routes
            SET metadata_json=(metadata_json::jsonb || jsonb_build_object('worker_placement',NULL,'fenced_worker_pod_uid',$2::text,'worker_replacement_pending',true))::text,
            generation=generation+1,updated_at=EXTRACT(EPOCH FROM clock_timestamp())::bigint WHERE worker_guid=$1`, guid, uid)
		if err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if !withdrawn {
		log.Printf("idle Site Worker withdrawn for release update site=%v pod_uid=%s", placement["site_id"], uid)
	}
	return true, nil
}

// Taint eviction identifies a candidate. The durable SQL fence below revokes
// device control even if the old process is still alive on an isolated host.
func fenceableEvictedPod(snapshot map[string]any) bool {
	site := schedulerPlacementSiteID(snapshot["site_id"])
	return schedulerWorkerPodIdentity(snapshot) != nil && snapshot["name"] == siteWorkerPodNameForSite(site) &&
		snapshot["taint_eviction"] == true && cleanText(snapshot["deletion_timestamp"]) != "" &&
		snapshot["worker_signing_keys_hidden"] == true && borealisOperatorImmutableImageRefPattern.MatchString(cleanText(snapshot["operator_launch_image"]))
}

// Endpoint operations already granted can finish and settle using their original
// receipt. An unfinished worker-local action (e.g. Ansible) could still control
// a device independently. Its original reservation must remain in force.
func evictedWorkerChargesSafe(metadata string, claimed int64) bool {
	fields, err := schedulerAdmissionMetadata(metadata)
	if err != nil {
		return false
	}
	raw, exists := fields[schedulerWorkerAdmissionKey]
	if !exists {
		return claimed == 0
	}
	if !validWorkerChargeLedger(raw) {
		return false
	}
	var ledger struct {
		Operations map[string]map[string]json.RawMessage
	}
	if json.Unmarshal(raw, &ledger) != nil || int64(len(ledger.Operations)) != claimed {
		return false
	}
	for _, fields := range ledger.Operations {
		charge, valid := parseWorkerCharge(fields)
		if !valid || charge.Agent == "" {
			return false
		}
		// File staging/transfer and worker-side Ansible have additional
		// local custody. Unknown operation kinds also require settlement.
		switch charge.Kind {
		case "quick_job_run", "shell", "service_control_action", "software_inventory_refresh_request",
			"patch_inventory_refresh_request", "process_management_request", "registry_management_request",
			"file_management_request", "remote_shell_restart", "patch_policy_enforcement_request", "rdp_start":
		default:
			return false
		}
	}
	return true
}

func (m *goSchedulerManager) retireEvictedWorker(ctx context.Context, client *borealisOperatorClient, snapshot map[string]any) error {
	start := time.Now()
	site := schedulerPlacementSiteID(snapshot["site_id"])
	guid, uid := cleanText(snapshot["worker_guid"]), cleanText(snapshot["uid"])
	tx, err := m.beginWorkerRouteMutation(ctx)
	if err != nil {
		return err
	}
	defer rollbackQuietly(tx)
	// serialize with worker admission, preflight, shell input and settlement.
	var raw string
	var count int64
	err = tx.QueryRowContext(ctx, `SELECT r.metadata_json,w.claimed_count FROM engine.job_scheduler_worker_routes r
 JOIN engine.job_scheduler_workers w ON w.worker_guid=r.worker_guid AND w.site_id=r.site_id
 WHERE r.worker_guid=$1 AND r.site_id=$2 AND r.container_name=$3 AND r.status='active'
 AND r.metadata_json::jsonb->'worker_placement'='null'::jsonb
 AND NOT EXISTS (SELECT 1 FROM engine.job_scheduler_worker_routes other WHERE other.site_id=r.site_id AND other.worker_guid<>r.worker_guid AND other.status='active')
 FOR UPDATE OF r,w`, guid, site, snapshot["name"]).Scan(&raw, &count)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("site %d Pod %s: withdrawn placement unconfirmed", site, uid)
	}
	if err != nil {
		return err
	}
	if !evictedWorkerChargesSafe(raw, count) {
		return fmt.Errorf("site %d Pod %s: outstanding worker custody unconfirmed", site, uid)
	}
	result, err := tx.ExecContext(ctx, `UPDATE engine.job_scheduler_worker_routes SET metadata_json=(metadata_json::jsonb || jsonb_build_object('fenced_worker_pod_uid',$2::text,'worker_replacement_pending',true))::text
 WHERE worker_guid=$1 AND (metadata_json::jsonb->>'fenced_worker_pod_uid') IS DISTINCT FROM $2`, guid, uid)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if changed == 1 {
		log.Printf("site-worker device control revoked site=%d pod_uid=%s elapsed=%s", site, uid, time.Since(start))
	}
	_, err = client.retireSiteWorker(ctx, guid, fencedWorkerRetirement, uid)
	if err != nil {
		return fmt.Errorf("retire fenced Site Worker site=%d pod_uid=%s: %w", site, uid, err)
	}
	log.Printf("evicted Site Worker retired site=%d pod_uid=%s elapsed=%s", site, uid, time.Since(start))
	return nil
}

// Replay an interrupted takeover from the committed fence, including after the
// Agent online window expired. A different site's delayed termination must not
// suppress this recovery. Fresh Operator inventory still owns Service cleanup.
func (m *goSchedulerManager) replaceAbsentFencedWorkers(ctx context.Context, client *borealisOperatorClient, inventory []map[string]any) (bool, error) {
	rows, err := m.store.db.QueryContext(ctx, `SELECT r.site_id,r.worker_guid FROM engine.job_scheduler_worker_routes r
 JOIN engine.job_scheduler_workers w ON w.worker_guid=r.worker_guid AND w.site_id=r.site_id
 WHERE r.status IN ('active','lost') AND r.metadata_json::jsonb->'worker_placement'='null'::jsonb
 AND r.metadata_json::jsonb->>'fenced_worker_pod_uid' IS NOT NULL AND r.metadata_json::jsonb->'worker_replacement_pending'='true'::jsonb
 AND w.status IN ('starting','running','idle','lost') ORDER BY r.site_id`)
	if err != nil {
		return false, err
	}
	type missing struct {
		site int64
		guid string
	}
	presentSites := make(map[int64]bool, len(inventory))
	presentWorkers := make(map[string]bool, len(inventory))
	for _, pod := range inventory {
		presentSites[schedulerPlacementSiteID(pod["site_id"])] = true
		presentWorkers[cleanText(pod["worker_guid"])] = true
	}
	var absent []missing
	for rows.Next() {
		var item missing
		if err := rows.Scan(&item.site, &item.guid); err != nil {
			rows.Close()
			return false, err
		}
		if item.guid != schedulerK3sSiteWorkerGUID(item.site) {
			rows.Close()
			return false, errSchedulerWorkerInventory
		}
		if !presentSites[item.site] && !presentWorkers[item.guid] {
			absent = append(absent, item)
		}
	}
	err = rows.Err()
	closeErr := rows.Close()
	if err != nil || closeErr != nil {
		return false, errors.Join(err, closeErr)
	}
	var conflicts error
	replaced := false
	for _, item := range absent {
		if err := retireSchedulerSiteWorker(ctx, client, item.site, item.guid, "missing_pod_cleanup", ""); err != nil {
			// A Pod or Service changed for this site. Keep its reservation.
			// Inventory, transport and leadership failures still stop the pass.
			if errors.Is(err, errSiteWorkerRetirementConflict) {
				conflicts = errors.Join(conflicts, fmt.Errorf("site %d pending cleanup: %w", item.site, err))
				continue
			}
			return replaced, errors.Join(conflicts, err)
		}
		if err := m.stopWorker(ctx, item.guid, schedulerWorkerStatusLost); err != nil {
			return replaced, errors.Join(conflicts, err)
		}
		if err := m.spawnSiteWorker(ctx, item.site); err != nil {
			return replaced, errors.Join(conflicts, err)
		}
		replaced = true
	}
	return replaced, conflicts
}
