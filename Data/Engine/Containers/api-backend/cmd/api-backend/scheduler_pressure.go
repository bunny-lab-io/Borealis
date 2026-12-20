package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"math"
	"time"
)

const pressureRetirement = "pressure_redistribution"

type usage [2]float64 // cores, bytes
type engineLoad struct {
	Name, UID      string
	Used, Capacity usage
	At             time.Time
}
type movePlan struct {
	UID, From, To     string
	Resource          int
	Before, Relief    float64
	Started, Verified int64
	Agents            []string
}
type pressureWindow struct {
	plan        movePlan
	first, last time.Time
	samples     int
}

func metricTime(m map[string]any, now time.Time) (time.Time, bool) {
	at, e := time.Parse(time.RFC3339Nano, cleanText(m["timestamp"]))
	window, w := time.ParseDuration(cleanText(m["window"]))
	return at, e == nil && w == nil && window > 0 && window <= 45*time.Second && !at.After(now) && now.Sub(at) <= 45*time.Second
}

func quantities(m map[string]any) usage {
	return usage{parseKubernetesCPUQuantityCores(m["cpu"]), float64(parseKubernetesByteQuantity(m["memory"]))}
}

func (u usage) valid() bool { return u[0] > 0 && u[1] > 0 && !math.IsInf(u[0], 0) }
func observedEngine(n, m map[string]any, now time.Time) (engineLoad, bool) {
	meta, spec, status := nestedMap(n, "metadata"), nestedMap(n, "spec"), nestedMap(n, "status")
	at, fresh := metricTime(m, now)
	a := engineLoad{cleanText(meta["name"]), cleanText(meta["uid"]), quantities(nestedMap(m, "usage")), quantities(nestedMap(status, "allocatable")), at}
	conditions := map[string]string{}
	for _, item := range schedulerAnyList(status["conditions"]) {
		c := schedulerAnyMap(item)
		conditions[cleanText(c["type"])] = cleanText(c["status"])
	}
	return a, fresh && schedulerPlacementName(a.Name) && vipScopeUUID(a.UID) && a.Used.valid() && a.Capacity.valid() &&
		meta["deletionTimestamp"] == nil && nestedMap(meta, "labels")["borealis.io/application-state"] == "active" && spec["unschedulable"] != true && len(schedulerAnyList(spec["taints"])) == 0 &&
		conditions["Ready"] == "True" && conditions["DiskPressure"] == "False" && conditions["MemoryPressure"] == "False" && conditions["PIDPressure"] == "False"
}

// Never return complete Node objects or accept arbitrary selectors from a caller.
func (o *borealisOperator) workerPressure(ctx context.Context) (map[string]any, int, error) {
	byName := map[string]map[string]any{}
	loads := map[string]engineLoad{}
	for i, path := range []string{"/apis/metrics.k8s.io/v1beta1/nodes", "/api/v1/nodes"} {
		var list struct {
			Items []map[string]any `json:"items"`
		}
		if err := o.kube.getJSON(ctx, path, &list); err != nil || len(list.Items) != 3 {
			return nil, 503, errors.New("incomplete Engine observations")
		}
		for _, item := range list.Items {
			name := cleanText(nestedMap(item, "metadata")["name"])
			if i == 0 {
				byName[name] = item
				continue
			}
			load, ok := observedEngine(item, byName[name], time.Now())
			if !ok {
				return nil, 503, errors.New("Engine placement unavailable")
			}
			loads[name] = load
		}
	}
	return map[string]any{"loads": loads}, 200, nil
}

// Reserve room for the worker's full resource limits. Kubernetes still makes
// the final fit decision and may ignore the preference to preserve service.
func proposeMove(src, dst engineLoad, used, limit usage, uid string) movePlan {
	if !src.Capacity.valid() || !dst.Capacity.valid() || src.Name == dst.Name || !used.valid() || !limit.valid() {
		return movePlan{}
	}
	for i := range used {
		if (dst.Used[i]+max(used[i], limit[i]))/dst.Capacity[i] > .70 || used[i] > src.Used[i] {
			return movePlan{}
		}
	}
	for i := range used {
		before, relief := src.Used[i]/src.Capacity[i], used[i]/src.Capacity[i]
		if before >= .85 && relief >= .02 {
			return movePlan{UID: uid, From: src.Name, To: dst.Name, Resource: i, Before: before, Relief: relief}
		}
	}
	return movePlan{}
}

func (p movePlan) same(q movePlan) bool {
	return p.UID != "" && p.UID == q.UID && p.From == q.From && p.To == q.To && p.Resource == q.Resource
}

func (w *pressureWindow) observe(p movePlan, at time.Time) bool {
	if p.UID == "" {
		*w = pressureWindow{}
		return false
	}
	reason := "sample"
	gap := at.Sub(w.last)
	switch {
	case w.samples == 0:
		reason, gap = "start", 0
	case !p.same(w.plan):
		reason = "placement_changed"
	case at.Before(w.last):
		reason = "time_regressed"
	case gap > 45*time.Second:
		reason = "observation_gap"
	}
	if reason != "sample" {
		*w = pressureWindow{plan: p, first: at}
	}
	if at.After(w.last) {
		w.last = at
		w.samples++
		log.Printf("Site Worker pressure observation reason=%s source=%s destination=%s resource=%d utilization=%.3f relief=%.3f samples=%d span=%s gap=%s",
			reason, p.From, p.To, p.Resource, p.Before, p.Relief, w.samples, at.Sub(w.first), gap)
	}
	return w.samples >= 4 && at.Sub(w.first) >= 90*time.Second
}

func (p movePlan) cooling(now time.Time) bool { return p.Verified > 0 && now.Unix()-p.Verified < 600 }

func (p movePlan) recovered(pod map[string]any, src engineLoad) bool {
	i := p.Resource
	created := coerceInt64(pod["created_at"])
	return i >= 0 && i < 2 && created > 0 && src.Name == p.From && src.Capacity.valid() && src.Used.valid() && pod["uid"] != p.UID && pod["ready"] == true && pod["node_name"] == p.To &&
		src.At.Unix() > created+45 && src.Used[i]/src.Capacity[i] <= p.Before-p.Relief/2
}

func (m *goSchedulerManager) pressurePreference(ctx context.Context, guid string) string {
	if !clusterWorkerRoutesEnabled() {
		return ""
	}
	var name string
	_ = m.store.db.QueryRowContext(ctx, `SELECT metadata_json::jsonb#>>'{pressure_move,To}' FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1 AND metadata_json::jsonb->>'worker_replacement_pending'='true' AND metadata_json::jsonb#>>'{pressure_move,Verified}'='0' AND metadata_json::jsonb#>>'{pressure_move,UID}'=metadata_json::jsonb->>'fenced_worker_pod_uid'`, guid).Scan(&name)
	return name
}

// Read the outstanding move on every leadership epoch. Once fenced, finish
// the same UID retirement even if the original delete response was lost.
func (m *goSchedulerManager) resumePressureRetirement(ctx context.Context, c *borealisOperatorClient, pods []map[string]any) error {
	var uid string
	err := m.store.db.QueryRowContext(ctx, `SELECT metadata_json::jsonb->>'fenced_worker_pod_uid' FROM engine.job_scheduler_worker_routes WHERE metadata_json::jsonb->>'worker_replacement_pending'='true' AND metadata_json::jsonb#>>'{pressure_move,UID}'=metadata_json::jsonb->>'fenced_worker_pod_uid'`).Scan(&uid)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, pod := range pods {
		if pod["uid"] != uid {
			continue
		}
		tx, err := m.beginWorkerRouteMutation(ctx)
		if err != nil {
			return err
		}
		defer rollbackQuietly(tx)
		var ok bool
		guid := cleanText(pod["worker_guid"])
		err = tx.QueryRowContext(ctx, `SELECT metadata_json::jsonb->'worker_placement'='null'::jsonb AND metadata_json::jsonb->>'fenced_worker_pod_uid'=$2 AND metadata_json::jsonb->>'worker_replacement_pending'='true' FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1 FOR SHARE`, guid, uid).Scan(&ok)
		if err != nil {
			return err
		}
		if !ok {
			return errSchedulerWorkerTerminating
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		if _, err = c.retireSiteWorker(ctx, guid, pressureRetirement, uid); err != nil {
			return err
		}
		return errSchedulerWorkerTerminating
	}
	return nil
}

func pressureCohort(ctx context.Context, tx *sql.Tx, loads map[string]engineLoad) bool {
	var holder string
	if tx.QueryRowContext(ctx, `SELECT l.holder FROM engine.cluster_state c JOIN engine.cluster_application_leases l ON l.name=$1
 WHERE c.id=1 AND c.status='Healthy' AND (SELECT count(*) FROM pg_stat_replication WHERE state='streaming' AND sync_state IN ('sync','quorum'))>=2
 AND NOT EXISTS(SELECT 1 FROM engine.cluster_operations WHERE state IN ('queued','running','waiting'))
 FOR SHARE OF c NOWAIT`, clusterControllerLeaseName).Scan(&holder) != nil {
		return false
	}
	snap, _, err := readClusterAutomaticRecoverySnapshot(ctx, tx, holder)
	if err != nil {
		return false
	}
	members, err := readAutomaticRecoveryAdmittedNodes(ctx, tx, snap, holder)
	if err != nil || len(members) != 3 {
		return false
	}
	for _, member := range members {
		if loads[member.NodeName].UID != member.NodeUID {
			return false
		}
	}
	return true
}

func pressureCandidate(loads map[string]engineLoad, pods []map[string]any, now time.Time) (movePlan, map[string]any, time.Time) {
	var best movePlan
	var selected map[string]any
	oldest := now
	for _, node := range loads {
		if node.At.After(now) || now.Sub(node.At) > 45*time.Second || !node.Used.valid() || !node.Capacity.valid() {
			return movePlan{}, nil, now
		}
		if node.At.Before(oldest) {
			oldest = node.At
		}
	}
	for _, pod := range pods {
		src, ok := loads[cleanText(pod["node_name"])]
		metrics := nestedMap(pod, "kubernetes_metrics")
		at, fresh := metricTime(metrics, now)
		created := coerceInt64(pod["created_at"])
		image, _ := pod["operator_launch_image"].(string)
		if !ok || !fresh || metrics["source"] != "metrics.k8s.io" || created <= 0 || at.Unix() <= created+45 || schedulerWorkerPlacement(pod) == nil || pod["ready"] != true ||
			pod["worker_signing_keys_hidden"] != true || image == "" || pod["configured_image"] != image || pod["kubernetes_phase"] != "Running" || cleanText(pod["deletion_timestamp"]) != "" {
			return movePlan{}, nil, now
		}
		if at.Before(oldest) {
			oldest = at
		}
		used := usage{parseKubernetesCPUQuantityCores(metrics["cpu_usage_cores"]), float64(coerceInt64(metrics["memory_usage_bytes"]))}
		limit := usage{parseKubernetesCPUQuantityCores(metrics["cpu_limit_cores"]), float64(coerceInt64(metrics["memory_limit_bytes"]))}
		if !used.valid() || !limit.valid() {
			return movePlan{}, nil, now
		}
		// Rolling promotion can retain an equivalent incumbent. Its placement
		// and measurements still count, but only current-image Pods may move.
		if image != schedulerDesiredSiteWorkerImage() {
			if !equivalentWorkerForRetirement(image) {
				return movePlan{}, nil, now
			}
			continue
		}
		for _, dst := range loads {
			p := proposeMove(src, dst, used, limit, cleanText(pod["uid"]))
			if p.Relief > best.Relief || p.Relief == best.Relief && p.UID+p.To < best.UID+best.To {
				best = p
				selected = pod
			}
		}
	}
	return best, selected, oldest
}

func pressureAgents(ctx context.Context, tx *sql.Tx, site, since int64) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT encode(sha256(convert_to(d.guid::text,'UTF8')),'hex')
 FROM engine.devices d JOIN engine.device_sites s ON lower(d.hostname)=lower(s.device_hostname)
 WHERE s.site_id=$1 AND d.last_seen>=$2 AND lower(coalesce(nullif(d.status,''),'active')) IN ('active','online') ORDER BY 1`, site, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var agents []string
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			return nil, err
		}
		agents = append(agents, hash)
	}
	return agents, rows.Err()
}

// Exclude busy sites before ranking. Re-read under the admission lock at
// withdrawal because a session or grant can start after this observation.
func idlePressurePods(ctx context.Context, tx *sql.Tx, pods []map[string]any) ([]map[string]any, error) {
	rows, err := tx.QueryContext(ctx, `SELECT r.metadata_json FROM engine.job_scheduler_worker_routes r
 JOIN engine.job_scheduler_workers w USING(worker_guid,site_id)
 WHERE r.status='active' AND w.status IN ('running','idle') AND w.claimed_count=0
 AND NOT EXISTS(SELECT 1 FROM engine.job_scheduler_work_items q WHERE q.site_id=r.site_id AND q.status IN ('queued','running'))`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	idle := map[string]bool{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var fields map[string]any
		if schedulerAdmissionEmpty(raw) && json.Unmarshal([]byte(raw), &fields) == nil {
			idle[cleanText(nestedMap(fields, schedulerWorkerPlacementKey)["pod_uid"])] = true
		}
	}
	var eligible []map[string]any
	for _, pod := range pods {
		if idle[cleanText(pod["uid"])] {
			eligible = append(eligible, pod)
		}
	}
	return eligible, rows.Err()
}

func (m *goSchedulerManager) reviewPressure(ctx context.Context, c *borealisOperatorClient, pods []map[string]any) {
	if len(pods) == 0 {
		m.pressure = pressureWindow{}
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	retain := false
	stage := "engine_metrics"
	defer func() {
		if !retain {
			if m.pressure.samples > 0 {
				log.Printf("Site Worker pressure window closed stage=%s samples=%d span=%s", stage, m.pressure.samples, m.pressure.last.Sub(m.pressure.first))
			}
			m.pressure = pressureWindow{}
		}
	}()
	loads := map[string]engineLoad{}
	payload, err := c.command(ctx, "ListSiteWorkers", map[string]any{"pressure": true})
	if err != nil || json.Unmarshal([]byte(mustJSON(nestedMap(payload, "result")["loads"])), &loads) != nil || len(loads) != 3 {
		return
	}
	now := time.Now()
	for key, n := range loads {
		if n.Name != key || !n.Capacity.valid() || !n.Used.valid() || n.At.After(now) || now.Sub(n.At) > 45*time.Second {
			return
		}
	}
	stage = "route_authority"
	plan, pod, at := pressureCandidate(loads, pods, now)
	tx, err := m.beginWorkerRouteMutation(ctx)
	if err != nil {
		return
	}
	defer rollbackQuietly(tx)
	stage = "pending_move"
	var pending movePlan
	var guid, raw string
	var site int64
	err = tx.QueryRowContext(ctx, `SELECT worker_guid,site_id,metadata_json::jsonb->>'pressure_move' FROM engine.job_scheduler_worker_routes WHERE metadata_json::jsonb ? 'pressure_move' ORDER BY (metadata_json::jsonb#>>'{pressure_move,Verified}')::bigint=0 DESC,(metadata_json::jsonb#>>'{pressure_move,Verified}')::bigint DESC LIMIT 1`).Scan(&guid, &site, &raw)
	if err == nil {
		if json.Unmarshal([]byte(raw), &pending) != nil {
			return
		}
		if pending.Verified == 0 {
			for _, p := range pods {
				if schedulerWorkerPlacement(p) == nil || p["worker_guid"] != guid || !pending.recovered(p, loads[pending.From]) || !pressureCohort(ctx, tx, loads) {
					continue
				}
				agents, err := pressureAgents(ctx, tx, site, max(now.Unix()-120, coerceInt64(p["created_at"])+1))
				if err != nil || !agentsReturned(pending.Agents, agents) {
					continue
				}
				pending.Verified = now.Unix()
				pending.Agents = nil
				result, err := tx.ExecContext(ctx, `UPDATE engine.job_scheduler_worker_routes SET metadata_json=jsonb_set(metadata_json::jsonb,'{pressure_move}',$2::jsonb)::text WHERE worker_guid=$1 AND status='active' AND metadata_json::jsonb#>>'{worker_placement,pod_uid}'=$3 AND metadata_json::jsonb->'pressure_move'=$4::jsonb`, guid, mustJSON(pending), p["uid"], raw)
				if err == nil {
					if n, _ := result.RowsAffected(); n == 1 && tx.Commit() == nil {
						log.Printf("Site Worker pressure relief verified site=%d destination=%s elapsed=%ds", site, pending.To, pending.Verified-pending.Started)
					}
				}
				return
			}
			if now.Unix()-pending.Started >= 120 {
				log.Printf("capacity constrained site=%d awaiting placement, Agent return or relief on %s", site, pending.From)
			}
			return
		}
		if pending.cooling(now) {
			return
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return
	}
	stage = "idle_workers"
	if pod != nil {
		eligible, err := idlePressurePods(ctx, tx, pods)
		if err != nil {
			return
		}
		plan, pod, at = pressureCandidate(loads, eligible, now)
	}
	stage = "no_eligible_move"
	if pod == nil {
		for _, n := range loads {
			if n.Used[0] >= .85*n.Capacity[0] || n.Used[1] >= .85*n.Capacity[1] {
				log.Printf("capacity constrained node=%s no verified beneficial destination or worker", n.Name)
			}
		}
		return
	}
	stage = "cluster_health"
	if !pressureCohort(ctx, tx, loads) {
		log.Printf("capacity constrained source=%s no verified healthy idle cohort", plan.From)
		return
	}
	if !m.pressure.observe(plan, at) {
		retain = true
		return
	}
	stage = "cluster_reservation"
	// Serialize the final reservation with other controller transitions. Never
	// hold this lock across an Operator request.
	var id int
	if tx.QueryRowContext(ctx, `SELECT id FROM engine.cluster_state WHERE id=1 AND status='Healthy' AND coalesce(active_operation_id,'')='' FOR UPDATE NOWAIT`).Scan(&id) != nil {
		return
	}
	stage = "observation_expired"
	if time.Since(at) > 45*time.Second {
		return
	}
	stage = "worker_reservation"
	plan.Started = now.Unix()
	if err := withdrawPressureWorker(ctx, tx, pod, plan); err != nil {
		log.Printf("pressure move withheld source=%s destination=%s: %v", plan.From, plan.To, err)
		return
	}
	stage = "commit"
	if err := tx.Commit(); err != nil {
		return
	}
	stage = "retired"
	log.Printf("idle worker fenced for pressure relief source=%s destination=%s uid=%s resource=%d expected=%.3f", plan.From, plan.To, plan.UID, plan.Resource, plan.Relief)
	if err = m.resumePressureRetirement(ctx, c, pods); err != nil && !errors.Is(err, errSchedulerWorkerTerminating) {
		log.Printf("pressure retirement awaiting observation: %v", err)
	}
}

func agentsReturned(previous, current []string) bool {
	seen := map[string]bool{}
	for _, a := range current {
		seen[a] = true
	}
	for _, a := range previous {
		if !seen[a] {
			return false
		}
	}
	return true
}

// This lock is shared with interactive admission and execution accounting.
// Withdrawal and the durable single-move reservation commit together.
func withdrawPressureWorker(ctx context.Context, tx *sql.Tx, pod map[string]any, p movePlan) error {
	site := schedulerPlacementSiteID(pod["site_id"])
	guid := cleanText(pod["worker_guid"])
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT r.metadata_json FROM engine.job_scheduler_worker_routes r JOIN engine.job_scheduler_workers w USING(worker_guid,site_id)
 WHERE r.worker_guid=$1 AND r.site_id=$2 AND r.container_name=$3 AND r.status='active' AND w.status IN ('running','idle') AND w.claimed_count=0
 AND r.metadata_json::jsonb->'worker_placement'=($4::jsonb || jsonb_build_object('route_generation',r.generation))
 AND NOT EXISTS(SELECT 1 FROM engine.job_scheduler_worker_routes x WHERE (x.site_id=r.site_id AND x.status='active' AND x.worker_guid<>r.worker_guid) OR x.metadata_json::jsonb->>'worker_replacement_pending'='true' OR x.metadata_json::jsonb#>>'{pressure_move,Verified}'='0')
 AND NOT EXISTS(SELECT 1 FROM engine.job_scheduler_work_items WHERE site_id=$2 AND status IN ('queued','running'))
 FOR UPDATE OF r,w NOWAIT`, guid, site, pod["name"], mustJSON(schedulerWorkerPlacement(pod))).Scan(&raw)
	if err != nil {
		return err
	}
	if schedulerWorkerPlacement(pod) == nil || !schedulerAdmissionEmpty(raw) || p.UID != pod["uid"] || p.From != pod["node_name"] || p.From == p.To {
		return errors.New("worker busy or placement changed")
	}
	p.Agents, err = pressureAgents(ctx, tx, site, p.Started-int64(envInt("BOREALIS_AGENT_ONLINE_WINDOW_SECONDS", 300, 60, 3600)))
	if err != nil {
		return err
	}
	if _, err = requireSchedulerLeadership(ctx, tx); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE engine.job_scheduler_worker_routes SET metadata_json=(metadata_json::jsonb || jsonb_build_object('worker_placement',NULL,'fenced_worker_pod_uid',$2::text,'worker_replacement_pending',true,'pressure_move',$3::jsonb))::text,generation=generation+1,updated_at=EXTRACT(EPOCH FROM clock_timestamp())::bigint WHERE worker_guid=$1`, guid, p.UID, mustJSON(p))
	return err
}
