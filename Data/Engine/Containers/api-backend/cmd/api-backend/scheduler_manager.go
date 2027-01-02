package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"
)

const (
	schedulerLaneServiceAction = "service_action"
	schedulerKindServiceAction = "service_action"

	schedulerWorkerStatusStarting = "starting"
	schedulerWorkerStatusRunning  = "running"
	schedulerWorkerStatusIdle     = "idle"
	schedulerWorkerStatusStopped  = "stopped"
	schedulerWorkerStatusLost     = "lost"

	schedulerRouteStatusActive  = "active"
	schedulerRouteStatusRetired = "retired"
	schedulerRouteStatusLost    = "lost"

	schedulerDefaultRouteRoot            = "/_borealis/site-workers"
	schedulerDefaultRemoteOpsPortBase    = 56000
	schedulerDefaultRemoteOpsPortRange   = 5000
	schedulerDefaultRemoteDeskPortBase   = 61000
	schedulerDefaultRemoteDeskPortRange  = 3000
	schedulerK3sWorkerGUIDNamespace      = "borealis:k3s:site-worker"
	schedulerDefaultWorkerHistorySeconds = 300
	schedulerMinWorkerHistorySeconds     = 60
	schedulerMaxWorkerHistorySeconds     = 86400
	agentMaintenanceTimeoutMessage       = "Agent update did not report terminal health before timeout."
)

type goSchedulerManager struct {
	pressure       pressureWindow
	leaseTransport leaseExecutor
	ownershipDB    *sql.DB
	cfg            gatewayConfig
	store          *postgresOperatorStore
	secret         []byte
	apiBase        string
	projectRoot    string
	httpClient     *http.Client
	operator       *borealisOperatorClient
}

type schedulerWorkItem struct {
	LeaseOwner   string
	ID           int64
	Kind         string
	SiteID       sql.NullInt64
	Lane         string
	JobID        sql.NullInt64
	RunID        sql.NullInt64
	Payload      map[string]any
	AttemptCount int64
}

type schedulerRoute struct {
	WorkerGUID     string
	SiteID         int64
	ContainerName  string
	RouteName      string
	RoutePath      string
	RouteFilePath  string
	UpstreamScheme string
	UpstreamHost   string
	UpstreamPort   int64
	Status         string
	Generation     int64
	Metadata       map[string]any
}

func runGoJobSchedulerManager(ctx context.Context, cfg gatewayConfig) error {
	pgStore, ownershipDB, closeStore, err := openSchedulerStores(cfg)
	if err != nil {
		return err
	}
	defer closeStore()
	var secret string
	if cfg.protected != nil {
		secret, err = protectedEngineSecret(cfg)
	} else {
		secret, err = loadOrCreateEngineSecret(cfg.EngineSecretPath)
	}
	if err != nil {
		return err
	}
	manager := &goSchedulerManager{
		leaseTransport: &postgresLeaseTransport{dsn: normalizePostgresDriverURL(cfg)},
		ownershipDB:    ownershipDB,
		cfg:            cfg,
		store:          pgStore,
		secret:         []byte(secret),
		apiBase:        strings.TrimRight(envDefault("BOREALIS_INTERNAL_API_BASE_URL", "http://127.0.0.1:5000"), "/"),
		projectRoot:    envDefault("BOREALIS_PROJECT_ROOT", "/opt/Borealis"),
		httpClient:     &http.Client{Timeout: 30 * time.Second},
	}
	return manager.runWithAegisPeer(ctx)
}

// Longhorn can replace all API pods together when remounting Agent artifacts.
// Each active scheduler runs without that volume, including on standby Engines.
// It holds only a verified in-memory copy, independent of scheduler leadership.
func schedulerAegisPeer(db *sql.DB) *authService {
	if !schedulerLeadershipEligible() || !aegisClusterFanoutEnabled() {
		return nil
	}
	peer := &authService{aegis: newGoAegisService(db, nil)}
	if db != nil {
		if _, protected := db.Driver().(protectedDriver); protected {
			// Reuse the same protected pool for current effect verification.
			peer.store = &postgresOperatorStore{db: db}
		}
	}
	return peer
}

func (m *goSchedulerManager) runWithAegisPeer(ctx context.Context) error {
	peer := schedulerAegisPeer(m.store.db)
	if peer == nil {
		return m.run(ctx)
	}
	defer peer.aegis.(*goAegisService).clearActiveKey()
	server, exited, err := startAegisClusterKeyServer(peer)
	if err != nil {
		return fmt.Errorf("scheduler Aegis peer: %w", err)
	}
	defer server.Close()
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	startAegisClusterKeyFanoutLoop(runCtx, peer)
	done := make(chan error, 1)
	go func() { done <- m.run(runCtx) }()
	select {
	case err := <-done:
		return err
	case err := <-exited:
		cancel()
		return errors.Join(errors.New("scheduler Aegis listener stopped"), err, <-done)
	}
}

func runGoJobSchedulerHealthcheck(ctx context.Context, cfg gatewayConfig) error {
	if _, err := os.Stat("/tmp/borealis-draining"); err == nil {
		return errors.New("scheduler is draining")
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect scheduler drain marker: %w", err)
	}
	// Opening the application store bootstraps schema. A Kubernetes probe
	// must also work on a read-only connection and leave an empty DB alone.
	db, err := openPostgresPool(cfg, false)
	if err != nil {
		return err
	}
	defer db.Close()
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return verifySchedulerTables(probeCtx, db)
}

func verifySchedulerTables(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `SELECT q.id,w.worker_guid,r.generation,s.service_key
		FROM engine.job_scheduler_work_items q, engine.job_scheduler_workers w,
		     engine.job_scheduler_worker_routes r, engine.job_scheduler_service_snapshots s
		LIMIT 0`)
	return err
}

func schedulerWorkerHistorySeconds() int {
	return envInt(
		"BOREALIS_WORKER_HISTORY_SECONDS",
		schedulerDefaultWorkerHistorySeconds,
		schedulerMinWorkerHistorySeconds,
		schedulerMaxWorkerHistorySeconds,
	)
}

func (m *goSchedulerManager) run(ctx context.Context) error {
	bootstrapCtx, bootstrapCancel := context.WithTimeout(ctx, 30*time.Second)
	err := m.ensureTables(bootstrapCtx)
	bootstrapCancel()
	if err != nil {
		return err
	}
	if !schedulerLeadershipEligible() {
		log.Printf("Go job-scheduler manager running as isolated update candidate")
		<-ctx.Done()
		return nil
	}
	log.Printf("Go job-scheduler manager starting")
	if clusterWorkerRoutesEnabled() {
		routeCtx, stopRoutes := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			m.runClusterWorkerRouteReplica(routeCtx)
		}()
		defer func() { stopRoutes(); <-done }()
	}
	for ctx.Err() == nil {
		holder := firstText(strings.TrimSpace(os.Getenv("HOSTNAME")), "job-scheduler") + "/" + newClusterUUID()
		confirmed := time.Now()
		owned, err := m.acquireSchedulerLeadership(ctx, holder, confirmed.Unix())
		if err == nil && owned {
			guard := startOwnershipLeaseGuard(ctx, 5*time.Second, 15*time.Second, confirmed, errSchedulerOwnershipLost, func(renewCtx context.Context) (bool, error) {
				return m.acquireSchedulerLeadership(renewCtx, holder, time.Now().Unix())
			})
			m.store.db.SetMaxIdleConns(0)
			m.store.db.SetMaxIdleConns(m.cfg.DBMaxIdleConns)
			m.ownershipPool().SetMaxIdleConns(0)
			m.ownershipPool().SetMaxIdleConns(m.cfg.DBMaxIdleConns)
			ownerCtx := context.WithValue(guard.Context(), schedulerOwnerContextKey{}, holder)
			log.Printf("Go job-scheduler manager acquired active leadership holder=%s", holder)
			_ = m.runLeader(ownerCtx)
			guard.Close()
		} else if err != nil {
			log.Printf("job-scheduler leadership unavailable: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(2 * time.Second):
		}
	}
	return nil
}

func (m *goSchedulerManager) runLeader(ctx context.Context) error {
	m.pressure = pressureWindow{}
	// Leadership may change between minutes. Resume scheduled work at the
	// next wall-clock boundary while continuing normal reconciliation.
	nextTick := nextScheduledMinute(time.Now())
	workersObserved := false
	if err := m.reconcileSiteWorkers(ctx); err != nil {
		log.Printf("site-worker leadership reconcile failed: %v", err)
	} else {
		workersObserved = true
	}
	nextReconcile := int64(0)
	reconcileInterval := int64(envInt("BOREALIS_SITE_WORKER_RECONCILE_SECONDS", 30, 10, 3600))
	historySeconds := schedulerWorkerHistorySeconds()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	minuteTimer := time.NewTimer(time.Until(nextTick))
	defer minuteTimer.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Printf("Go job-scheduler manager shutdown requested")
			return nil
		case <-ticker.C:
		case <-minuteTimer.C:
		}
		now := time.Now().Unix()
		if m.cfg.protected != nil {
			if _, err := m.cfg.protected.currentRuntimeGrant(); err != nil {
				if clusterWorkerRoutesEnabled() {
					if e := m.processAgentResults(settlementContext(ctx)); e != nil {
						log.Printf("terminal settlement deferred: %v", e)
					}
				}
				if !nextTick.After(time.Now()) {
					nextTick = nextScheduledMinute(time.Now())
					minuteTimer.Reset(time.Until(nextTick))
				}
				continue
			}
		}
		if err := m.heartbeatManager(ctx); err != nil {
			log.Printf("job-scheduler manager heartbeat failed: %v", err)
		}
		tickDue := now >= nextTick.Unix()
		// Read current worker placement before scheduling the minute's jobs.
		refreshWorkers := now >= nextReconcile || (tickDue && clusterWorkerRoutesEnabled())
		if refreshWorkers {
			nextReconcile = now + reconcileInterval
		}
		if err := m.expireStaleLeases(ctx); err != nil {
			log.Printf("stale lease expiration failed: %v", err)
		}
		var workerErr error
		workersObserved, workerErr = m.reconcileSiteWorkerLifecycle(ctx, refreshWorkers, workersObserved, historySeconds)
		if workerErr != nil {
			log.Printf("site-worker lifecycle unavailable: %v", workerErr)
		}
		if tickDue {
			if err := m.tickOnce(ctx, now); err != nil {
				log.Printf("scheduled tick failed: %v", err)
			}
			nextTick = nextScheduledMinute(time.Unix(now, 0))
			minuteTimer.Reset(time.Until(nextTick))
		}
		if clusterWorkerRoutesEnabled() {
			if err := m.processAgentResults(ctx); err != nil {
				log.Printf("scheduler Agent result settlement deferred: %v", err)
			}
		}
		if err := m.processServiceAction(ctx); err != nil {
			log.Printf("failed to process service action queue: %v", err)
		}
		if err := m.processGlobalScheduledWork(ctx); err != nil {
			log.Printf("failed to process global scheduled work: %v", err)
		}
		if err := m.processScheduledRunWork(ctx); err != nil {
			log.Printf("failed to process scheduled run work: %v", err)
		}
		if err := m.processPatchInstallWork(ctx); err != nil {
			log.Printf("failed to process patch install work: %v", err)
		}
		if err := m.processPatchPolicyEnforcementWork(ctx); err != nil {
			log.Printf("failed to process patch policy enforcement work: %v", err)
		}
		if err := m.processOnboardingWork(ctx); err != nil {
			log.Printf("failed to process onboarding work: %v", err)
		}
		if err := m.processAgentMaintenanceWork(ctx); err != nil {
			log.Printf("failed to process agent maintenance work: %v", err)
		}
	}
}

func schedulerLeadershipEligible() bool {
	return parseBoolEnvDefault("BOREALIS_SCHEDULER_LEADERSHIP_ELIGIBLE", true)
}

func (m *goSchedulerManager) acquireSchedulerLeadership(ctx context.Context, holder string, now int64) (bool, error) {
	if m == nil || m.store == nil || m.store.db == nil || strings.TrimSpace(holder) == "" {
		return false, errors.New("scheduler leadership store unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	executor := m.leaseTransport
	if m.cfg.protected != nil {
		if d, ok := m.store.db.Driver().(protectedDriver); !ok || d.runtime == nil || d.runtime != m.cfg.protected.runtime {
			return false, errExpansionHeld
		}
		executor = m.store.db
		ctx = settlementContext(ctx)
	}
	if executor == nil {
		executor = m.store.db
	}
	result, err := executor.ExecContext(ctx, `
		INSERT INTO engine.cluster_application_leases(name,holder,expires_at,updated_at)
		VALUES('scheduler-leader',$1,$2,$3)
		ON CONFLICT(name) DO UPDATE
		SET holder=EXCLUDED.holder,expires_at=EXCLUDED.expires_at,updated_at=EXCLUDED.updated_at
		WHERE engine.cluster_application_leases.holder=EXCLUDED.holder
		   OR engine.cluster_application_leases.expires_at < EXCLUDED.updated_at
	`, holder, now+20, now)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
}

func (m *goSchedulerManager) operatorClient() (*borealisOperatorClient, error) {
	if m.operator != nil {
		return m.operator, nil
	}
	client, configured := newBorealisOperatorClientFromEnv()
	if !configured {
		return nil, errors.New("borealis-operator client is not configured")
	}
	m.operator = client
	return m.operator, nil
}

func (m *goSchedulerManager) ensureTables(ctx context.Context) error {
	if m.cfg.protected != nil {
		// DDL belongs to the verified schema phase. A missing table is a
		// startup failure, never permission to initialize an empty database.
		d, ok := m.store.db.Driver().(protectedDriver)
		if !ok || d.runtime == nil || d.runtime != m.cfg.protected.runtime {
			return errExpansionHeld
		}
		return verifySchedulerTables(settlementContext(ctx), m.store.db)
	}
	conn, err := m.store.db.Conn(ctx)
	if err != nil {
		return errors.Join(errOperatorStoreDown, err)
	}
	defer conn.Close()
	statements := []string{
		`CREATE SCHEMA IF NOT EXISTS engine`,
		`CREATE TABLE IF NOT EXISTS engine.job_scheduler_work_items (
			id BIGSERIAL PRIMARY KEY,
			dedupe_key TEXT UNIQUE,
			kind TEXT NOT NULL,
			site_id BIGINT,
			lane TEXT NOT NULL,
			job_id BIGINT,
			run_id BIGINT,
			target_id BIGINT,
			payload_json TEXT NOT NULL,
			status TEXT NOT NULL,
			attempt_count BIGINT NOT NULL DEFAULT 0,
			priority BIGINT NOT NULL DEFAULT 0,
			available_at BIGINT NOT NULL,
			lease_owner TEXT,
			lease_expires_at BIGINT,
			heartbeat_at BIGINT,
			worker_guid TEXT,
			container_name TEXT,
			error TEXT,
			created_at BIGINT NOT NULL,
			updated_at BIGINT NOT NULL,
			started_at BIGINT,
			finished_at BIGINT
		)`,
		`CREATE TABLE IF NOT EXISTS engine.job_scheduler_workers (
			worker_guid TEXT PRIMARY KEY,
			container_name TEXT NOT NULL,
			site_id BIGINT,
			status TEXT NOT NULL,
			started_at BIGINT NOT NULL,
			last_seen_at BIGINT NOT NULL,
			idle_since BIGINT,
			stopped_at BIGINT,
			current_lanes_json TEXT,
			claimed_count BIGINT NOT NULL DEFAULT 0,
			task_links_json TEXT,
			docker_state TEXT,
			exit_code BIGINT,
			created_at BIGINT NOT NULL,
			updated_at BIGINT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS engine.job_scheduler_worker_routes (
			worker_guid TEXT PRIMARY KEY,
			site_id BIGINT NOT NULL,
			container_name TEXT NOT NULL,
			route_name TEXT NOT NULL,
			route_path_prefix TEXT NOT NULL,
			route_file_path TEXT NOT NULL,
			upstream_scheme TEXT NOT NULL,
			upstream_host TEXT NOT NULL,
			upstream_port BIGINT NOT NULL DEFAULT 0,
			status TEXT NOT NULL,
			generation BIGINT NOT NULL DEFAULT 1,
			metadata_json TEXT NOT NULL,
			created_at BIGINT NOT NULL,
			updated_at BIGINT NOT NULL,
			retired_at BIGINT
		)`,
		`CREATE TABLE IF NOT EXISTS engine.job_scheduler_service_snapshots (
			service_key TEXT PRIMARY KEY,
			payload_json TEXT NOT NULL,
			updated_at BIGINT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_job_scheduler_work_claim ON engine.job_scheduler_work_items(site_id, lane, status, available_at, priority)`,
		`CREATE INDEX IF NOT EXISTS idx_job_scheduler_work_lease ON engine.job_scheduler_work_items(status, lease_expires_at)`,
		`CREATE INDEX IF NOT EXISTS idx_job_scheduler_workers_site ON engine.job_scheduler_workers(site_id, status, last_seen_at)`,
		`CREATE INDEX IF NOT EXISTS idx_job_scheduler_worker_routes_site ON engine.job_scheduler_worker_routes(site_id, status, updated_at)`,
		`CREATE INDEX IF NOT EXISTS idx_job_scheduler_worker_routes_status ON engine.job_scheduler_worker_routes(status, retired_at)`,
	}
	for _, statement := range statements {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

func (m *goSchedulerManager) heartbeatManager(ctx context.Context) error {
	return m.upsertWorker(ctx, "job-scheduler", envDefault("BOREALIS_JOB_SCHEDULER_CONTAINER_NAME", "borealis-engine-job-scheduler"), 0, schedulerWorkerObservation{status: schedulerWorkerStatusRunning, lanes: []string{"scheduled_tick", "worker_reconcile", "service_action"}, taskLinks: []map[string]any{{
		"kind":  "manager",
		"label": "Job Scheduler Manager",
		"path":  "/server-info",
	}}}, 0, nil)
}

func nextScheduledMinute(now time.Time) time.Time {
	return now.Truncate(time.Minute).Add(time.Minute)
}

func (m *goSchedulerManager) tickOnce(ctx context.Context, now int64) error {
	if err := m.reconcileRunningScheduledRuns(ctx, now); err != nil {
		log.Printf("scheduled run reconciliation failed: %v", err)
	}
	if err := m.reconcileScheduledTerminalActivities(ctx, now); err != nil {
		log.Printf("scheduled activity reconciliation failed: %v", err)
	}
	if err := m.purgeOldScheduledRuns(ctx, now); err != nil {
		log.Printf("scheduled run history purge failed: %v", err)
	}
	nowMinute := schedulerFloorMinute(now)
	profile := operatorProfile{Username: "job-scheduler", Role: "Admin"}
	if err := m.processPatchPolicyTick(ctx, profile, now, nowMinute); err != nil {
		log.Printf("patch policy tick failed: %v", err)
	}
	jobs, err := m.enabledScheduledJobs(ctx)
	if err != nil {
		return err
	}
	onlineHosts, err := m.store.loadSchedulerOnlineHostnames(ctx, int64(envInt("BOREALIS_AGENT_ONLINE_WINDOW_SECONDS", 300, 60, 3600)))
	if err != nil {
		log.Printf("online host snapshot lookup failed: %v", err)
	}
	online := map[string]bool{}
	for _, host := range schedulerHostnameVariants(onlineHosts) {
		online[strings.ToLower(strings.TrimSpace(host))] = true
	}
	for _, job := range jobs {
		if err := m.processScheduledJobTick(ctx, profile, job, now, nowMinute, online); err != nil {
			log.Printf("scheduled job tick failed job_id=%d: %v", nullInt(job.ID), err)
		}
	}
	return nil
}

func (m *goSchedulerManager) enabledScheduledJobs(ctx context.Context) ([]scheduledJobRow, error) {
	conn, err := m.store.db.Conn(ctx)
	if err != nil {
		return nil, errors.Join(errOperatorStoreDown, err)
	}
	defer conn.Close()
	rows, err := conn.QueryContext(ctx, `
		SELECT id, name, components_json, targets_json, schedule_type, start_ts,
		       duration_stop_enabled, expiration, execution_context, credential_id,
		       use_service_account, enabled, created_at, updated_at, job_kind
		  FROM engine.scheduled_jobs
		 WHERE enabled = 1
		 ORDER BY id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []scheduledJobRow{}
	for rows.Next() {
		var row scheduledJobRow
		if err := rows.Scan(&row.ID, &row.Name, &row.ComponentsJSON, &row.TargetsJSON, &row.ScheduleType, &row.StartTS, &row.DurationStopEnabled, &row.Expiration, &row.ExecutionContext, &row.CredentialID, &row.UseServiceAccount, &row.Enabled, &row.CreatedAt, &row.UpdatedAt, &row.JobKind); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (m *goSchedulerManager) processScheduledJobTick(ctx context.Context, profile operatorProfile, job scheduledJobRow, now, nowMinute int64, online map[string]bool) error {
	jobID := nullInt(job.ID)
	if jobID <= 0 {
		return nil
	}
	occurrence, err := m.resolveOccurrenceForTick(ctx, jobID, nullString(job.ScheduleType), schedulerNullInt64Ptr(job.StartTS), schedulerNullInt64Ptr(job.CreatedAt), nowMinute)
	if err != nil || occurrence == nil {
		return err
	}
	components := parseJSONArray(job.ComponentsJSON)
	if len(components) == 0 {
		return nil
	}
	rawTargets := parseJSONArray(job.TargetsJSON)
	jobKind := normalizeScheduledJobKind(nullString(job.JobKind))
	if jobKind == scheduledJobKindAgentMaintenance {
		return nil
	}
	if jobKind == scheduledJobKindOnboarding {
		return m.processOnboardingTick(ctx, job, jobID, *occurrence, now, components, rawTargets)
	}
	if jobKind == scheduledJobKindPatchInstall {
		return m.processPatchInstallTick(ctx, profile, job, jobID, *occurrence, now, components, rawTargets, online)
	}
	buckets := scheduledClassifyComponents(components)
	if len(buckets.Workflow) > 0 && (len(buckets.Workflow) != 1 || len(buckets.Script) > 0 || len(buckets.Ansible) > 0) {
		log.Printf("skipping invalid workflow-backed scheduled job configuration job=%d", jobID)
		return nil
	}
	if len(buckets.Workflow) == 0 && len(buckets.Script) == 0 && len(buckets.Ansible) == 0 {
		return nil
	}
	conn, err := m.store.db.Conn(ctx)
	if err != nil {
		return errors.Join(errOperatorStoreDown, err)
	}
	runs, err := loadScheduledRunsForOccurrence(ctx, conn, jobID, *occurrence)
	if closeErr := conn.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	runMode := strings.ToLower(firstText(nullString(job.ExecutionContext), "system"))
	sharedAnsible := len(buckets.Ansible) > 0 && len(buckets.Script) == 0 && stringInSet(runMode, "local", "ssh", "winrm")
	individualAnsible := len(buckets.Ansible) > 0 && len(buckets.Script) == 0 && stringInSet(runMode, "ssh_individual", "winrm_individual")
	if len(runs) == 0 {
		if len(buckets.Workflow) == 1 {
			if err := m.store.recordScheduledWorkflowSnapshot(ctx, jobID, *occurrence, buckets.Workflow[0], now); err != nil {
				return err
			}
		} else {
			resolution, err := m.store.resolveScheduledRerunTargets(ctx, profile, rawTargets)
			if err != nil {
				resolution = scheduledTargetResolution{Targets: []*scheduledResolvedTarget{}}
			}
			switch {
			case sharedAnsible:
				err = m.store.recordScheduledSharedAnsibleSnapshot(ctx, jobID, *occurrence, runMode, buckets.Ansible, resolution.Targets, now)
			case individualAnsible:
				err = m.store.recordScheduledIndividualAnsibleSnapshot(ctx, jobID, *occurrence, runMode, buckets.Ansible, resolution.Targets, now)
			default:
				err = m.store.recordScheduledGeneralSnapshot(ctx, jobID, *occurrence, resolution.Targets, now)
			}
			if err != nil {
				return err
			}
		}
		conn, err := m.store.db.Conn(ctx)
		if err != nil {
			return errors.Join(errOperatorStoreDown, err)
		}
		runs, err = loadScheduledRunsForOccurrence(ctx, conn, jobID, *occurrence)
		if closeErr := conn.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	}
	expSeconds := schedulerParseExpiration(nullString(job.Expiration))
	servingSites := make(map[int64]bool)
	for _, run := range runs {
		if scheduledTerminalStatus(nullString(run.Status)) || scheduledActiveStatus(nullString(run.Status)) {
			continue
		}
		runID := nullInt(run.ID)
		if runID <= 0 {
			continue
		}
		if len(buckets.Workflow) == 1 {
			if _, err := m.enqueueWorkItem(ctx, schedulerKindScheduledWorkflowRun, map[string]any{
				"job_id":             jobID,
				"run_id":             runID,
				"scheduled_ts":       *occurrence,
				"site_id":            0,
				"workflow_component": buckets.Workflow[0],
				"task_link":          schedulerTaskLink(jobID, runID, "workflow"),
			}); err != nil {
				return err
			}
			continue
		}
		if sharedAnsible && boolInt64(run.SharedExecution) {
			componentIndex := int(nullInt(run.ComponentIndex))
			sites, err := m.siteTargetRowsForRun(ctx, runID)
			if err != nil {
				return err
			}
			for siteID, targetRows := range sites {
				if _, err := m.enqueueWorkItem(ctx, schedulerKindScheduledRun, map[string]any{
					"job_id":              jobID,
					"run_id":              runID,
					"scheduled_ts":        *occurrence,
					"site_id":             siteID,
					"run_mode":            runMode,
					"script_components":   []any{},
					"ansible_components":  mapsToAnyList(buckets.Ansible),
					"credential_id":       nullableInt64Any(job.CredentialID),
					"use_service_account": boolInt64(job.UseServiceAccount) && normalizeScheduledAnsibleTransport(runMode) == "winrm",
					"shared_execution":    true,
					"component_index":     componentIndex,
					"target_row_ids":      int64sToAnyList(targetRows),
					"task_link":           schedulerTaskLink(jobID, runID, "ansible"),
				}); err != nil {
					return err
				}
			}
			continue
		}
		host := strings.TrimSpace(nullString(run.TargetHostname))
		if host == "" {
			continue
		}
		dispatchReady := online[strings.ToLower(host)]
		waitReason := "Device offline"
		var siteID int64
		if dispatchReady {
			sites, err := m.siteTargetRowsForRun(ctx, runID)
			if err != nil {
				return err
			}
			for candidate := range sites {
				siteID = candidate
				break
			}
			// An Agent can continue reporting inventory through the VIP while its
			// worker is unavailable. Keep an undispatched script pending in that gap.
			if siteID > 0 && len(buckets.Script) > 0 && clusterWorkerRoutesEnabled() {
				serving, checked := servingSites[siteID]
				if !checked {
					route, err := servingWorkerRoute(ctx, m.store.db, &siteID)
					if err != nil {
						return err
					}
					serving = route != nil
					servingSites[siteID] = serving
				}
				dispatchReady = serving
				waitReason = "Site Worker unavailable"
			}
		}
		if dispatchReady {
			componentIndex := any(nil)
			if individualAnsible && run.ComponentIndex.Valid {
				componentIndex = run.ComponentIndex.Int64
			}
			if _, err := m.enqueueWorkItem(ctx, schedulerKindScheduledRun, map[string]any{
				"job_id":              jobID,
				"run_id":              runID,
				"scheduled_ts":        *occurrence,
				"site_id":             siteID,
				"run_mode":            runMode,
				"script_components":   mapsToAnyList(buckets.Script),
				"ansible_components":  mapsToAnyList(buckets.Ansible),
				"credential_id":       nullableInt64Any(job.CredentialID),
				"use_service_account": boolInt64(job.UseServiceAccount) && normalizeScheduledAnsibleTransport(runMode) == "winrm",
				"component_index":     componentIndex,
				"task_link":           schedulerTaskLink(jobID, runID, "scheduled_job"),
			}); err != nil {
				return err
			}
			continue
		}
		if expSeconds != nil && *occurrence+*expSeconds <= now {
			if err := m.markScheduledRunExpired(ctx, runID, now, waitReason); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *goSchedulerManager) processPatchInstallTick(ctx context.Context, profile operatorProfile, job scheduledJobRow, jobID, occurrence, now int64, components, rawTargets []any, online map[string]bool) error {
	component := scheduledPatchInstallComponent(components)
	if component == nil {
		return nil
	}
	conn, err := m.store.db.Conn(ctx)
	if err != nil {
		return errors.Join(errOperatorStoreDown, err)
	}
	runs, err := loadScheduledRunsForOccurrence(ctx, conn, jobID, occurrence)
	if closeErr := conn.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if len(runs) == 0 {
		resolution, err := m.store.resolveScheduledRerunTargets(ctx, profile, rawTargets)
		if err != nil {
			resolution = scheduledTargetResolution{Targets: []*scheduledResolvedTarget{}}
		}
		if err := m.store.recordScheduledPatchInstallSnapshot(ctx, jobID, occurrence, scheduledPatchInstallDisplayName(component), resolution.Targets, now); err != nil {
			return err
		}
		conn, err := m.store.db.Conn(ctx)
		if err != nil {
			return errors.Join(errOperatorStoreDown, err)
		}
		runs, err = loadScheduledRunsForOccurrence(ctx, conn, jobID, occurrence)
		if closeErr := conn.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	}
	expSeconds := schedulerParseExpiration(nullString(job.Expiration))
	for _, run := range runs {
		if scheduledTerminalStatus(nullString(run.Status)) || scheduledActiveStatus(nullString(run.Status)) {
			continue
		}
		runID := nullInt(run.ID)
		if runID <= 0 {
			continue
		}
		host := strings.TrimSpace(nullString(run.TargetHostname))
		if host == "" {
			continue
		}
		if online[strings.ToLower(host)] {
			siteID := int64(0)
			sites, err := m.siteTargetRowsForRun(ctx, runID)
			if err != nil {
				return err
			}
			for candidate := range sites {
				siteID = candidate
				break
			}
			if _, err := m.enqueueWorkItem(ctx, schedulerKindPatchInstallRun, map[string]any{
				"job_id":          jobID,
				"run_id":          runID,
				"scheduled_ts":    occurrence,
				"site_id":         siteID,
				"hostname":        host,
				"patch_component": component,
				"task_link":       schedulerTaskLink(jobID, runID, patchInstallComponentKind),
			}); err != nil {
				return err
			}
			continue
		}
		if expSeconds != nil && occurrence+*expSeconds <= now {
			if err := m.markScheduledRunExpired(ctx, runID, now, "Device offline"); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *goSchedulerManager) processOnboardingTick(ctx context.Context, job scheduledJobRow, jobID, occurrence, now int64, components, targets []any) error {
	conn, err := m.store.db.Conn(ctx)
	if err != nil {
		return errors.Join(errOperatorStoreDown, err)
	}
	runs, err := loadScheduledRunsForOccurrence(ctx, conn, jobID, occurrence)
	if closeErr := conn.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if len(runs) == 0 {
		if err := m.store.recordScheduledOnboardingSnapshot(ctx, jobID, occurrence, now); err != nil {
			return err
		}
		conn, err := m.store.db.Conn(ctx)
		if err != nil {
			return errors.Join(errOperatorStoreDown, err)
		}
		runs, err = loadScheduledRunsForOccurrence(ctx, conn, jobID, occurrence)
		if closeErr := conn.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	}
	siteID := schedulerOnboardingSiteID(targets)
	if siteID <= 0 {
		for _, run := range runs {
			if nullInt(run.ID) > 0 && !scheduledTerminalStatus(nullString(run.Status)) {
				_ = m.markScheduledRunFailed(ctx, nullInt(run.ID), now, "Onboarding scope site is required.")
			}
		}
		return nil
	}
	for _, run := range runs {
		if scheduledTerminalStatus(nullString(run.Status)) || scheduledActiveStatus(nullString(run.Status)) {
			continue
		}
		if _, err := m.enqueueWorkItem(ctx, schedulerKindOnboardingRun, map[string]any{
			"job_id":        jobID,
			"run_id":        nullInt(run.ID),
			"scheduled_ts":  occurrence,
			"site_id":       siteID,
			"components":    components,
			"targets":       targets,
			"credential_id": nullableInt64Any(job.CredentialID),
		}); err != nil {
			return err
		}
	}
	return nil
}

func (m *goSchedulerManager) resolveOccurrenceForTick(ctx context.Context, jobID int64, scheduleType string, startTS *int64, createdAt *int64, nowMinute int64) (*int64, error) {
	conn, err := m.store.db.Conn(ctx)
	if err != nil {
		return nil, errors.Join(errOperatorStoreDown, err)
	}
	latest, err := latestScheduledOccurrence(ctx, conn, jobID)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if latest == nil {
		var occ *int64
		if strings.EqualFold(scheduleType, "immediately") {
			value := schedulerFloorMinute(nowMinute)
			if createdAt != nil {
				value = schedulerFloorMinute(*createdAt)
			}
			occ = &value
		} else if startTS != nil {
			value := schedulerFloorMinute(*startTS)
			occ = &value
		} else {
			occ = schedulerComputeNextRun(scheduleType, startTS, nil, nowMinute)
		}
		_ = conn.Close()
		if occ == nil || nowMinute < *occ {
			return nil, nil
		}
		return occ, nil
	}
	runs, err := loadScheduledRunsForOccurrence(ctx, conn, jobID, *latest)
	if closeErr := conn.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	for _, run := range runs {
		if !scheduledTerminalStatus(nullString(run.Status)) {
			value := *latest
			return &value, nil
		}
	}
	next := schedulerComputeNextRun(scheduleType, startTS, latest, nowMinute)
	if next == nil || nowMinute < *next {
		return nil, nil
	}
	return next, nil
}

func (m *goSchedulerManager) enqueueWorkItem(ctx context.Context, kind string, payload map[string]any) (int64, error) {
	item, updateRunRunning, err := schedulerWorkItemFromPayload(kind, payload)
	if err != nil {
		return 0, err
	}
	conn, err := m.store.db.Conn(ctx)
	if err != nil {
		return 0, errors.Join(errOperatorStoreDown, err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	workID, err := insertSchedulerWorkItem(ctx, tx, item)
	if err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	if updateRunRunning && item.RunID.Valid {
		now := time.Now().Unix()
		if _, err := tx.ExecContext(ctx, `UPDATE engine.scheduled_job_runs SET status=$1, started_ts=COALESCE(started_ts, $2), updated_at=$3 WHERE id=$4`, scheduledStatusRunning, now, now, item.RunID.Int64); err != nil {
			_ = tx.Rollback()
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return workID, nil
}

func (m *goSchedulerManager) processGlobalScheduledWork(ctx context.Context) error {
	item, err := m.claimNextKindWorkItem(ctx, []string{schedulerKindScheduledWorkflowRun})
	if err != nil || item == nil {
		return err
	}
	return m.runClaimedWork(ctx, *item, m.runGlobalWorkItem)
}

const schedulerWorkflowStartPath = "/api/internal/job-scheduler/workflow/start"

func (m *goSchedulerManager) runGlobalWorkItem(ctx context.Context, item schedulerWorkItem) error {
	if acknowledged, err := m.resumeSchedulerExecution(ctx); err != nil || acknowledged {
		return err
	}
	switch item.Kind {
	case schedulerKindScheduledWorkflowRun:
		component := schedulerAnyMap(item.Payload["workflow_component"])
		workflowGUID := assemblyCoerceGUID(firstNonEmptyAny(component["assembly_guid"], component["assemblyGuid"], component["workflow_guid"], component["workflowGuid"]))
		if workflowGUID == "" {
			return m.failScheduledRun(ctx, nullInt(item.RunID), "Workflow GUID is required.")
		}
		sourceMetadata := map[string]any{
			"scheduled_job_id":       nullInt(item.JobID),
			"scheduled_job_run_id":   nullInt(item.RunID),
			"scheduled_ts":           coerceInt64(item.Payload["scheduled_ts"]),
			"component_name":         scheduledComponentDisplayName(component, "Workflow"),
			"workflow_site_scope":    schedulerAnyMap(item.Payload["workflow_site_scope"]),
			"workflow_component_id":  firstNonEmptyAny(component["id"], component["component_id"]),
			"scheduler_execution_id": fmt.Sprintf("work:%d:%s", item.ID, schedulerExecutionKey(ctx)),
		}
		body := map[string]any{
			"workflow_guid":    workflowGUID,
			"source_type":      "scheduled_job",
			"source_metadata":  sourceMetadata,
			"created_by":       "scheduler",
			"runner_username":  "job-scheduler",
			"runner_role":      "Admin",
			"scheduled_job_id": nullInt(item.JobID),
		}
		if err := m.beginSchedulerDispatch(ctx, fmt.Sprintf("scheduled-run:%d", nullInt(item.RunID))); err != nil {
			return err
		}
		response, err := m.internalJSON(ctx, http.MethodPost, schedulerWorkflowStartPath, body, 30*time.Second)
		if err != nil {
			return err
		}
		// The reservation names the scheduled occurrence. Only the API's
		// receipt identifies the workflow run, including an explicit skip.
		run, _ := response["run"].(map[string]any)
		number, _ := run["id"].(json.Number)
		id, err := number.Int64()
		started, ok := response["started"].(bool)
		status, _ := run["status"].(string)
		validStatus := stringInSet(status, workflowStatusPending, workflowStatusRunning, workflowStatusSuccess,
			workflowStatusWarning, workflowStatusFailed, workflowStatusTimedOut, workflowStatusSkipped)
		if err != nil || id <= 0 || !ok || !validStatus || started == (status == workflowStatusSkipped) {
			return errSchedulerOutcomeUnknown
		}
		// The producer can return only id and status when the post-insert
		// read is unavailable. Bind the full response to this occurrence.
		if _, full := run["source_metadata"]; full || run["workflow_guid"] != nil || run["source_type"] != nil ||
			run["scheduled_job_id"] != nil || run["scheduled_job_run_id"] != nil {
			meta, _ := run["source_metadata"].(map[string]any)
			if meta["scheduler_execution_id"] != sourceMetadata["scheduler_execution_id"] ||
				run["source_type"] != "scheduled_job" || run["workflow_guid"] != workflowGUID ||
				run["scheduled_job_id"] != json.Number(strconv.FormatInt(nullInt(item.JobID), 10)) ||
				run["scheduled_job_run_id"] != json.Number(strconv.FormatInt(nullInt(item.RunID), 10)) {
				return errSchedulerOutcomeUnknown
			}
		}
		return m.acknowledgeSchedulerDispatch(ctx, number.String())
	case schedulerKindScheduledRun:
		return m.failScheduledRun(ctx, nullInt(item.RunID), "No site worker is available for unassigned scheduled run.")
	default:
		return fmt.Errorf("unsupported global work kind %s", item.Kind)
	}
}

func (m *goSchedulerManager) processAgentMaintenanceWork(ctx context.Context) error {
	if err := m.expireTimedOutAgentMaintenanceRuns(ctx); err != nil {
		return err
	}
	for i := 0; i < envInt("BOREALIS_AGENT_MAINTENANCE_MANAGER_BATCH", 4, 1, 32); i++ {
		item, err := m.claimNextKindWorkItem(ctx, []string{schedulerKindAgentMaintenanceRun})
		if err != nil || item == nil {
			return err
		}
		m.startClaimedWork(ctx, *item, m.runAgentMaintenanceWorkItem)
	}
	return nil
}

func (m *goSchedulerManager) runAgentMaintenanceWorkItem(ctx context.Context, item schedulerWorkItem) error {
	if acknowledged, err := m.resumeSchedulerExecution(ctx); err != nil || acknowledged {
		return err
	}
	payload := item.Payload
	runID := firstPositiveInt64(coerceInt64(payload["run_id"]), nullInt(item.RunID))
	hostname := cleanText(payload["hostname"])
	operationID := cleanText(payload["operation_id"])
	eventPayload := schedulerAnyMap(payload["event_payload"])
	if runID <= 0 || hostname == "" || operationID == "" || len(eventPayload) == 0 {
		err := errors.New("agent maintenance work item payload incomplete")
		_ = m.updateAgentMaintenanceRunStatus(ctx, runID, "Failed", "", err.Error())
		return err
	}
	serviceMode := firstText(cleanText(payload["service_mode"]), "system")
	eventName := firstText(cleanText(payload["event_name"]), "agent_maintenance_request")
	action := cleanText(payload["action"])
	waitText := fmt.Sprintf(
		"Job scheduler waiting for Agent %s socket operation_id=%s action=%s artifact_source=%s\n",
		firstText(serviceMode, "system"),
		operationID,
		firstText(action, "-"),
		agentArtifactSourceEngine,
	)
	if err := m.updateAgentMaintenanceRunStatus(ctx, runID, "Running", waitText, ""); err != nil {
		return err
	}

	deadline := time.Now().Add(time.Duration(schedulerAgentMaintenanceSocketWaitSeconds()) * time.Second)
	pollDelay := schedulerAgentMaintenanceSocketWaitPoll()
	var lastState string
	var lastErr error
	var response map[string]any
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		callTimeout := remaining
		if callTimeout > 30*time.Second {
			callTimeout = 30 * time.Second
		}
		snapshot, status, err := m.store.loadDeviceProcessContext(ctx, operatorProfile{Username: "job-scheduler", Role: "Admin"}, hostname)
		if err != nil || snapshot.Route == nil {
			lastState = "site_worker_unavailable"
			if err != nil {
				lastErr = err
			} else {
				lastErr = fmt.Errorf("site worker unavailable status=%d", status)
			}
		} else {
			body := map[string]any{
				"hostname":        firstText(snapshot.Hostname, hostname),
				"service_mode":    serviceMode,
				"event_name":      eventName,
				"timeout_seconds": callTimeout.Seconds(),
				"payload":         eventPayload,
			}
			if err := m.beginSchedulerDispatch(ctx, operationID); err != nil {
				return err
			}
			response, lastState, lastErr = m.callSiteWorkerHostService(ctx, snapshot.Route, body, callTimeout+2*time.Second)
			if lastErr == nil || schedulerAgentRejectedResponse(response, lastState) {
				break
			}
			return fmt.Errorf("%w: %s: %v", errSchedulerOutcomeUnknown, operationID, lastErr)
		}
		if time.Until(deadline) <= 0 {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(minDuration(pollDelay, maxDuration(50*time.Millisecond, time.Until(deadline)))):
		}
	}
	if lastErr != nil {
		errorText := schedulerAgentMaintenanceError(hostname, lastState, lastErr)
		if schedulerAgentRejectedResponse(response, lastState) {
			if err := m.finishAgentMaintenanceDispatch(ctx, operationID, runID, "Failed", "", errorText); err != nil {
				return err
			}
			return errors.New(errorText)
		}
		_ = m.updateAgentMaintenanceRunStatus(ctx, runID, "Failed", "", errorText)
		return errors.New(errorText)
	}
	responseStatus := strings.ToLower(cleanText(response["status"]))
	stdout := fmt.Sprintf(
		"Job scheduler delivered agent maintenance operation_id=%s action=%s artifact_source=%s\n",
		operationID,
		firstText(action, "-"),
		agentArtifactSourceEngine,
	)
	if responseStatus != "" {
		stdout += "Agent response status=" + responseStatus + "\n"
	}
	if responseStatus == "active" {
		activeOperationID := cleanText(response["operation_id"])
		stdout += fmt.Sprintf("Request coalesced with active operation_id=%s.\n", firstText(activeOperationID, "unknown"))
		return m.finishAgentMaintenanceDispatch(ctx, operationID, runID, "Skipped", stdout, "")
	}
	return m.finishAgentMaintenanceDispatch(ctx, operationID, runID, "Running", stdout, "")
}

func (m *goSchedulerManager) finishAgentMaintenanceDispatch(ctx context.Context, operationID string, runID int64, status, stdout, stderr string) error {
	tx, item, cleanup, err := m.beginOwnedWorkTx(ctx)
	if err != nil {
		return err
	}
	defer cleanup()
	record, err := loadSchedulerExecution(ctx, tx, item)
	if err != nil {
		return err
	}
	if item.Kind != schedulerKindAgentMaintenanceRun || !item.RunID.Valid || item.RunID.Int64 != runID ||
		record.ResultID != operationID || !stringInSet(status, "Running", "Skipped", "Failed") {
		return errors.New("maintenance response does not match owned execution")
	}
	var currentStatus string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM engine.scheduled_job_runs WHERE id=$1 FOR UPDATE`, runID).Scan(&currentStatus); err != nil {
		return err
	}
	if err := acknowledgeSchedulerDispatchTx(ctx, tx, item, operationID); err != nil {
		return err
	}
	// An asynchronous completion may beat the acceptance response. Its actual
	// terminal result already exists; acknowledgement must not reset it to Running.
	if status == "Running" && scheduledTerminalStatus(currentStatus) {
		return tx.Commit()
	}
	if err := updateAgentMaintenanceRunStatusTx(ctx, tx, runID, status, stdout, stderr); err != nil {
		return err
	}
	return tx.Commit()
}

func (m *goSchedulerManager) expireTimedOutAgentMaintenanceRuns(ctx context.Context) error {
	conn, err := m.store.db.Conn(ctx)
	if err != nil {
		return errors.Join(errOperatorStoreDown, err)
	}
	defer conn.Close()
	now := time.Now().Unix()
	cutoff := now - int64(envInt("BOREALIS_AGENT_UPDATE_TIMEOUT_SECONDS", 900, 60, 86400))
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollbackQuietly(tx)
	rows, err := tx.QueryContext(ctx, `
		UPDATE engine.scheduled_job_runs AS r
		   SET status='Timed Out', updated_at=$1, finished_ts=$1,
		       error=$3
		  FROM engine.scheduled_jobs AS j
		 WHERE j.id=r.job_id
		   AND COALESCE(j.job_kind, '')='agent_maintenance'
		   AND LOWER(COALESCE(r.status, '')) IN ('pending', 'running')
		   AND COALESCE(r.started_ts, r.created_at) <= $2
		 RETURNING r.id
	`, now, cutoff, agentMaintenanceTimeoutMessage)
	if err != nil {
		return err
	}
	runIDs := []int64{}
	for rows.Next() {
		var runID int64
		if err := rows.Scan(&runID); err != nil {
			rows.Close()
			return err
		}
		runIDs = append(runIDs, runID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(runIDs) > 0 {
		if _, err := tx.ExecContext(ctx, `
			UPDATE engine.job_scheduler_work_items
			   SET status=$1, lease_owner=NULL, lease_expires_at=NULL, heartbeat_at=$2,
			       error=$3, finished_at=$2, updated_at=$2
			 WHERE kind=$4
			   AND run_id=ANY($5)
			   AND status=$6
		`, workStatusCancelled, now, agentMaintenanceTimeoutMessage, schedulerKindAgentMaintenanceRun, pq.Array(runIDs), workStatusQueued); err != nil {
			return err
		}
	}
	for _, runID := range runIDs {
		if _, err := tx.ExecContext(ctx, `
			UPDATE engine.scheduled_job_run_targets
			   SET resolution_status='unresolved',
			       resolution_reason=$2
			 WHERE run_id=$1
		`, runID, agentMaintenanceTimeoutMessage); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE engine.activity_history AS h
			   SET status='Timed Out', updated_at=$2, finished_at=$2,
			       stderr=COALESCE(h.stderr, '') || $3
			  FROM engine.scheduled_job_run_activity AS a
			 WHERE a.activity_id=h.id AND a.run_id=$1
		`, runID, now, agentMaintenanceTimeoutMessage+"\n"); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func schedulerAgentMaintenanceSocketWaitSeconds() int {
	return envInt("BOREALIS_AGENT_MAINTENANCE_SOCKET_WAIT_SECONDS", 180, 1, 3600)
}

func schedulerAgentMaintenanceSocketWaitPoll() time.Duration {
	raw := strings.TrimSpace(os.Getenv("BOREALIS_AGENT_MAINTENANCE_SOCKET_WAIT_POLL_SECONDS"))
	if raw == "" {
		return 2 * time.Second
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || value < 0.05 {
		return 2 * time.Second
	}
	return time.Duration(value * float64(time.Second))
}

func schedulerAgentMaintenanceError(hostname string, state string, err error) string {
	detail := ""
	if err != nil {
		detail = strings.TrimSpace(err.Error())
	}
	switch state {
	case "agent_error":
		return fmt.Sprintf("Agent rejected maintenance request for host %s: %s", hostname, firstText(detail, "Agent rejected the maintenance request."))
	case "no_response":
		return fmt.Sprintf("Agent did not acknowledge maintenance request for host %s before timeout.", hostname)
	case "site_worker_unavailable":
		return fmt.Sprintf("No active site-worker route is available for host %s.", hostname)
	default:
		return fmt.Sprintf("Job scheduler could not dispatch agent maintenance for host %s: %s", hostname, firstText(detail, state))
	}
}

// Only an actual Agent response proves rejection. A worker/HTTP error carrying
// the same state label without that response leaves dispatch outcome unknown.
func schedulerAgentRejectedResponse(response map[string]any, state string) bool {
	return state == "agent_error" && strings.EqualFold(cleanText(response["status"]), "error")
}

func (m *goSchedulerManager) callSiteWorkerHostService(ctx context.Context, route *agentWorkerRoute, body map[string]any, timeout time.Duration) (map[string]any, string, error) {
	target := workerInternalURL(route, "/remote-ops/host-service/call")
	if target == "" {
		return nil, "site_worker_unavailable", errors.New("site worker unavailable")
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	requestCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, "invalid_request", err
	}
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, target, bytes.NewReader(raw))
	if err != nil {
		return nil, "worker_request_failed", err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(internalTokenHeader, goInternalToken(m.secret))
	client := m.httpClient
	if client == nil {
		client = http.DefaultClient
	}
	if client.Timeout > 0 && timeout > client.Timeout {
		clone := *client
		clone.Timeout = timeout
		client = &clone
	}
	resp, err := m.sendSchedulerRequest(client, req, "/remote-ops/host-service/call", body, route)
	if err != nil {
		return nil, "site_worker_unavailable", err
	}
	defer resp.Body.Close()
	var payload map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return nil, "invalid_worker_response", err
	}
	if resp.StatusCode >= 400 {
		state := firstText(cleanText(payload["error"]), "worker_error")
		return nil, state, errors.New(firstText(cleanText(payload["message"]), state))
	}
	if !boolFromAny(payload["called"]) {
		return nil, "no_response", errors.New("agent did not answer")
	}
	response := schedulerAnyMap(payload["response"])
	if len(response) == 0 {
		return nil, "invalid_agent_response", errors.New("invalid agent response")
	}
	if strings.EqualFold(cleanText(response["status"]), "error") {
		return response, "agent_error", errors.New(firstText(cleanText(response["detail"]), cleanText(response["message"]), cleanText(response["error"]), "agent_error"))
	}
	// A duplicate delivery may only acknowledge custody. Match the
	// operation before allowing any scheduler transition, including failure.
	request := schedulerAnyMap(body["payload"])
	status := strings.ToLower(cleanText(response["status"]))
	switch cleanText(body["event_name"]) {
	case "patch_install_request":
		ok, typed := response["ok"].(bool)
		if !typed || ok != (status == "completed") || (status != "completed" && status != "failed") || cleanText(response["request_id"]) == "" ||
			cleanText(response["request_id"]) != cleanText(request["request_id"]) {
			return response, "patch_outcome_unconfirmed", errSchedulerOutcomeUnknown
		}
	case "agent_maintenance_request":
		op := cleanText(response["operation_id"])
		if op == "" || (status != "active" && (status != "ok" || op != cleanText(request["operation_id"]))) {
			return response, "maintenance_outcome_unconfirmed", errSchedulerOutcomeUnknown
		}
	}
	return response, "called", nil
}

func (m *goSchedulerManager) updateAgentMaintenanceRunStatus(ctx context.Context, runID int64, status string, stdout string, stderr string) error {
	if runID <= 0 {
		return nil
	}
	tx, _, cleanup, err := m.beginOwnedWorkTx(ctx)
	if err != nil {
		return err
	}
	defer cleanup()
	if err := updateAgentMaintenanceRunStatusTx(ctx, tx, runID, status, stdout, stderr); err != nil {
		return err
	}
	return tx.Commit()
}

func updateAgentMaintenanceRunStatusTx(ctx context.Context, tx *sql.Tx, runID int64, status, stdout, stderr string) error {
	now := time.Now().Unix()
	var finished any
	if stringInSet(status, "Success", "Failed", "Timed Out", "Skipped") {
		finished = now
	}
	errorText := truncateString(stderr, 512)
	if _, err := tx.ExecContext(ctx, `
		UPDATE engine.scheduled_job_runs
		   SET status=$1, updated_at=$2, finished_ts=COALESCE($3, finished_ts), error=$4
		 WHERE id=$5
	`, status, now, finished, errorText, runID); err != nil {
		return err
	}
	resolutionStatus := "eligible"
	if status == "Failed" || status == "Timed Out" {
		resolutionStatus = "unresolved"
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE engine.scheduled_job_run_targets
		   SET resolution_status=$1, resolution_reason=$2
		 WHERE run_id=$3
	`, resolutionStatus, errorText, runID); err != nil {
		return err
	}
	var activityID sql.NullInt64
	err := tx.QueryRowContext(ctx, `
		SELECT activity_id
		  FROM engine.scheduled_job_run_activity
		 WHERE run_id=$1
		 ORDER BY id ASC
		 LIMIT 1
	`, runID).Scan(&activityID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if activityID.Valid && activityID.Int64 > 0 {
		if _, err := tx.ExecContext(ctx, `
			UPDATE engine.activity_history
			   SET status=$1,
			       stdout=COALESCE(stdout, '') || $2,
			       stderr=COALESCE(stderr, '') || $3,
			       updated_at=$4,
			       finished_at=COALESCE($5, finished_at)
			 WHERE id=$6
		`, status, stdout, stderr, now, finished, activityID.Int64); err != nil {
			return err
		}
	}
	return nil
}

func (m *goSchedulerManager) processServiceAction(ctx context.Context) error {
	item, err := m.claimNextWorkItem(ctx, 0, []string{schedulerLaneServiceAction})
	if err != nil || item == nil {
		return err
	}
	return m.runClaimedWork(ctx, *item, func(workCtx context.Context, claimed schedulerWorkItem) error {
		if acknowledged, err := m.resumeSchedulerExecution(workCtx); err != nil || acknowledged {
			return err
		}
		// A recreate retires the current Pod before periodic maintenance
		// can replace it. Refuse before recording a possible dispatch.
		if m.cfg.protected != nil && strings.EqualFold(cleanText(claimed.Payload["service_key"]), "site-worker") {
			return errExpansionHeld
		}
		if err := m.beginSchedulerDispatch(workCtx, fmt.Sprintf("service-action:%d", claimed.ID)); err != nil {
			return err
		}
		if err := m.runServiceAction(workCtx, claimed.Payload); err != nil {
			return err
		}
		return m.acknowledgeSchedulerDispatch(workCtx, "")
	})
}

func (m *goSchedulerManager) runServiceAction(ctx context.Context, payload map[string]any) error {
	serviceKey := strings.ToLower(cleanText(payload["service_key"]))
	action := schedulerAnyMap(payload["action"])
	actionName := strings.ToLower(cleanText(action["action"]))
	if serviceKey == "" || actionName == "" {
		return errors.New("service action payload incomplete")
	}
	if serviceKey == "site-worker" && actionName == "recreate" {
		return m.runSiteWorkerRecreate(ctx, action)
	}
	if schedulerServiceActionUsesWireGuardControl(serviceKey, actionName) {
		if err := m.verifyServiceSend(ctx, serviceKey, action); err != nil {
			return err
		}
		return m.runWireGuardControlServiceAction(ctx, actionName)
	}
	if schedulerServiceActionUsesOperator(serviceKey, actionName) {
		client, err := m.operatorClient()
		if err != nil {
			return err
		}
		switch actionName {
		case "restart", "reload":
			if err := m.verifyServiceSend(ctx, serviceKey, action); err != nil {
				return err
			}
			if _, err := client.restartKnownWorkload(ctx, serviceKey); err != nil {
				return err
			}
			log.Printf("queued service action via borealis-operator service=%s action=%s", serviceKey, actionName)
			return nil
		default:
			return fmt.Errorf("unsupported borealis-operator service action service=%s action=%s", serviceKey, actionName)
		}
	}
	return fmt.Errorf("unsupported service action service=%s action=%s", serviceKey, actionName)
}

func (m *goSchedulerManager) runWireGuardControlServiceAction(ctx context.Context, actionName string) error {
	socketPath := cleanText(os.Getenv("BOREALIS_WIREGUARD_CONTROL_SOCKET"))
	if socketPath == "" {
		socketPath = "/opt/Borealis/Engine/Services/wireguard-tunnel/run/control.sock"
	}
	code, out, errOut, err := runWireGuardControlSocketCommand(ctx, socketPath, actionName, 30*time.Second)
	if err != nil {
		return fmt.Errorf("wireguard control socket action failed: %w", err)
	}
	if code != 0 {
		if m.cfg.protected != nil {
			return fmt.Errorf("wireguard control returned nonzero status %d", code)
		}
		log.Printf("wireguard control socket action returned nonzero service=wireguard-tunnel action=%s code=%d stdout=%q stderr=%q", actionName, code, out, errOut)
		return nil
	}
	log.Printf("queued service action via wireguard control socket service=wireguard-tunnel action=%s", actionName)
	return nil
}

func (m *goSchedulerManager) runSiteWorkerRecreate(ctx context.Context, action map[string]any) error {
	if m.cfg.protected != nil {
		return errExpansionHeld
	}
	workerGUID := cleanText(action["worker_guid"])
	containerName := cleanText(action["container_name"])
	if containerName == "" && workerGUID != "" {
		containerName = "site-worker-" + workerGUID
	}
	if containerName == "" {
		return errors.New("site-worker recreate payload missing container name")
	}
	client, err := m.operatorClient()
	if err != nil {
		return err
	}
	if _, err := client.retireSiteWorker(ctx, workerGUID, "recreate", ""); err != nil {
		return err
	}
	log.Printf("site-worker recreate retired K3s pod=%s worker_guid=%s", containerName, workerGUID)
	return nil
}

func (m *goSchedulerManager) claimNextWorkItem(ctx context.Context, siteID int64, lanes []string) (*schedulerWorkItem, error) {
	if len(lanes) == 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := m.ownershipPool().Conn(ctx)
	if err != nil {
		return nil, errors.Join(errOperatorStoreDown, err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer rollbackQuietly(tx)
	leaseOwner, err := requireSchedulerLeadership(ctx, tx)
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	rows, err := tx.QueryContext(ctx, `
		SELECT id
		  FROM engine.job_scheduler_work_items
		 WHERE site_id=$1
		   AND lane = ANY($2)
		   AND status=$3
		   AND available_at <= $4
		 ORDER BY priority DESC, available_at ASC, id ASC
		 LIMIT 1
		 FOR UPDATE SKIP LOCKED
	`, siteID, pq.Array(lanes), workStatusQueued, now)
	if err != nil {
		return nil, err
	}
	var workID int64
	if rows.Next() {
		if err := rows.Scan(&workID); err != nil {
			_ = rows.Close()
			return nil, err
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if workID <= 0 {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return nil, nil
	}
	lease := now + schedulerWorkLeaseSeconds
	if _, err := tx.ExecContext(ctx, `
		UPDATE engine.job_scheduler_work_items
		   SET status=$1, lease_owner=$2, lease_expires_at=$3, heartbeat_at=$4,
		       worker_guid=$5, container_name=NULL, attempt_count=attempt_count+1,
		       payload_json=jsonb_set(payload_json::jsonb,'{ownership_version}','1'::jsonb,true)::text,
		       started_at=COALESCE(started_at, $6), updated_at=$7
		 WHERE id=$8
	`, workStatusRunning, leaseOwner, lease, now, leaseOwner, now, now, workID); err != nil {
		return nil, err
	}
	var item schedulerWorkItem
	var payloadRaw sql.NullString
	err = tx.QueryRowContext(ctx, `
		SELECT id, kind, site_id, lane, job_id, run_id, payload_json, attempt_count
		  FROM engine.job_scheduler_work_items
		 WHERE id=$1
	`, workID).Scan(&item.ID, &item.Kind, &item.SiteID, &item.Lane, &item.JobID, &item.RunID, &payloadRaw, &item.AttemptCount)
	if err != nil {
		return nil, err
	}
	item.LeaseOwner = leaseOwner
	item.Payload = schedulerJSONMap(payloadRaw)
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &item, nil
}

func (m *goSchedulerManager) claimNextKindWorkItem(ctx context.Context, kinds []string) (*schedulerWorkItem, error) {
	normalizedKinds := []string{}
	for _, kind := range kinds {
		if cleaned := strings.TrimSpace(kind); cleaned != "" {
			normalizedKinds = append(normalizedKinds, cleaned)
		}
	}
	if len(normalizedKinds) == 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := m.ownershipPool().Conn(ctx)
	if err != nil {
		return nil, errors.Join(errOperatorStoreDown, err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer rollbackQuietly(tx)
	leaseOwner, err := requireSchedulerLeadership(ctx, tx)
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	rows, err := tx.QueryContext(ctx, `
		SELECT id
		  FROM engine.job_scheduler_work_items
		 WHERE kind = ANY($1)
		   AND status=$2
		   AND available_at <= $3
		 ORDER BY priority DESC, available_at ASC, id ASC
		 LIMIT 1
		 FOR UPDATE SKIP LOCKED
	`, pq.Array(normalizedKinds), workStatusQueued, now)
	if err != nil {
		return nil, err
	}
	var workID int64
	if rows.Next() {
		if err := rows.Scan(&workID); err != nil {
			_ = rows.Close()
			return nil, err
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if workID <= 0 {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return nil, nil
	}
	lease := now + schedulerWorkLeaseSeconds
	if _, err := tx.ExecContext(ctx, `
		UPDATE engine.job_scheduler_work_items
		   SET status=$1, lease_owner=$2, lease_expires_at=$3, heartbeat_at=$4,
		       worker_guid=$5, container_name=NULL, attempt_count=attempt_count+1,
		       payload_json=jsonb_set(payload_json::jsonb,'{ownership_version}','1'::jsonb,true)::text,
		       started_at=COALESCE(started_at, $6), updated_at=$7
		 WHERE id=$8
	`, workStatusRunning, leaseOwner, lease, now, leaseOwner, now, now, workID); err != nil {
		return nil, err
	}
	var item schedulerWorkItem
	var payloadRaw sql.NullString
	err = tx.QueryRowContext(ctx, `
		SELECT id, kind, site_id, lane, job_id, run_id, payload_json, attempt_count
		  FROM engine.job_scheduler_work_items
		 WHERE id=$1
	`, workID).Scan(&item.ID, &item.Kind, &item.SiteID, &item.Lane, &item.JobID, &item.RunID, &payloadRaw, &item.AttemptCount)
	if err != nil {
		return nil, err
	}
	item.LeaseOwner = leaseOwner
	item.Payload = schedulerJSONMap(payloadRaw)
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &item, nil
}

func (m *goSchedulerManager) expireStaleLeases(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := m.ownershipPool().Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	holder, err := requireSchedulerLeadership(ctx, tx)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	// A new leadership incarnation can reclaim the former owner's claims
	// immediately. Instrumented executions retain their ledger across claims;
	// legacy running work has no proof of whether dispatch already happened.
	if _, err := tx.ExecContext(ctx, `WITH recovered AS (
		UPDATE engine.job_scheduler_work_items SET
		status=CASE WHEN payload_json::jsonb->>'ownership_version'='1' THEN $1 ELSE $2 END,
		lease_owner=NULL,lease_expires_at=NULL,heartbeat_at=NULL,worker_guid=NULL,container_name=NULL,
		error=CASE WHEN payload_json::jsonb->>'ownership_version'='1' THEN 'reconciling work after ownership loss' ELSE $3 END,
		available_at=$4,updated_at=$4,
		finished_at=CASE WHEN payload_json::jsonb->>'ownership_version'='1' THEN NULL ELSE $4 END,
		payload_json=CASE WHEN payload_json::jsonb->>'ownership_version'='1' THEN payload_json
		ELSE jsonb_set(payload_json::jsonb,'{recovery_state}','"outcome_unknown"'::jsonb,true)::text END
		WHERE status=$5 AND (lease_expires_at < $4 OR lease_owner IS DISTINCT FROM $6)
		RETURNING run_id,status
	) UPDATE engine.scheduled_job_runs SET error=$3,updated_at=$4
	WHERE id IN (SELECT run_id FROM recovered WHERE status=$2)`, workStatusQueued, workStatusFailed,
		errSchedulerOutcomeUnknown.Error()+": legacy running claim has no dispatch evidence", now, workStatusRunning, holder); err != nil {
		return err
	}
	return tx.Commit()
}

func (m *goSchedulerManager) markLostWorkers(ctx context.Context) error {
	tx, err := m.beginWorkerRouteMutation(ctx)
	if err != nil {
		return err
	}
	defer rollbackQuietly(tx)
	now := time.Now().Unix()
	staleBefore := now - int64(envInt("BOREALIS_SITE_WORKER_LOST_SECONDS", 180, 30, 3600))
	routeFiles, err := schedulerRouteFilesForStaleWorkers(ctx, tx, staleBefore)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE engine.job_scheduler_workers
		   SET status=$1, stopped_at=COALESCE(stopped_at, $2), updated_at=$3
		 WHERE site_id > 0
		   AND status IN ($4,$5,$6)
		   AND last_seen_at < $7
	`, schedulerWorkerStatusLost, now, now, schedulerWorkerStatusStarting, schedulerWorkerStatusRunning, schedulerWorkerStatusIdle, staleBefore)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE engine.job_scheduler_worker_routes
		   SET status=$1, generation=generation+1, retired_at=COALESCE(retired_at, $2), updated_at=$3
		 WHERE status=$4
		   AND worker_guid IN (
		       SELECT worker_guid FROM engine.job_scheduler_workers WHERE status=$5
		   )
	`, schedulerRouteStatusLost, now, now, schedulerRouteStatusActive, schedulerWorkerStatusLost)
	if err != nil {
		return err
	}
	return finishWorkerRouteRetirement(tx, routeFiles)
}

func (m *goSchedulerManager) pruneWorkerHistory(ctx context.Context, retentionSeconds int) error {
	return m.pruneWorkerAdmissionHistory(ctx, retentionSeconds)
}

func (m *goSchedulerManager) siteIDsNeedingWorkers(ctx context.Context) ([]int64, error) {
	queued, err := m.queuedSiteIDs(ctx)
	if err != nil {
		return nil, err
	}
	counts, err := m.store.loadSchedulerOnlineSites(ctx, int64(envInt("BOREALIS_AGENT_ONLINE_WINDOW_SECONDS", 300, 60, 3600)), nil)
	if err != nil {
		return nil, err
	}
	seen := map[int64]struct{}{}
	for _, siteID := range queued {
		if siteID > 0 {
			seen[siteID] = struct{}{}
		}
	}
	for siteID := range counts {
		if siteID > 0 {
			seen[siteID] = struct{}{}
		}
	}
	out := make([]int64, 0, len(seen))
	for siteID := range seen {
		out = append(out, siteID)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

func (m *goSchedulerManager) queuedSiteIDs(ctx context.Context) ([]int64, error) {
	conn, err := m.store.db.Conn(ctx)
	if err != nil {
		return nil, errors.Join(errOperatorStoreDown, err)
	}
	defer conn.Close()
	rows, err := conn.QueryContext(ctx, `
		SELECT DISTINCT site_id
		  FROM engine.job_scheduler_work_items
		 WHERE status=$1
		   AND site_id IS NOT NULL
		   AND site_id > 0
		 ORDER BY site_id ASC
	`, workStatusQueued)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var siteID sql.NullInt64
		if err := rows.Scan(&siteID); err != nil {
			return nil, err
		}
		if siteID.Valid && siteID.Int64 > 0 {
			out = append(out, siteID.Int64)
		}
	}
	return out, rows.Err()
}

func (m *goSchedulerManager) spawnSiteWorker(ctx context.Context, siteID int64) error {
	if siteID <= 0 {
		return nil
	}
	active, err := m.activeWorkerForSite(ctx, siteID)
	if err != nil || active {
		return err
	}
	workerGUID := randomUUID()
	siteName, err := m.siteNameForSite(ctx, siteID)
	if err != nil {
		log.Printf("site-worker site name lookup failed site_id=%d: %v", siteID, err)
	}
	workerGUID = schedulerK3sSiteWorkerGUID(siteID)
	remoteOpsPort := schedulerWorkerPort(workerGUID, siteID, "BOREALIS_SITE_WORKER_REMOTE_OPS_PORT_BASE", "BOREALIS_SITE_WORKER_REMOTE_OPS_PORT_RANGE", schedulerDefaultRemoteOpsPortBase, schedulerDefaultRemoteOpsPortRange)
	remoteDesktopPort := schedulerWorkerPort(workerGUID, siteID, "BOREALIS_SITE_WORKER_REMOTE_DESKTOP_PORT_BASE", "BOREALIS_SITE_WORKER_REMOTE_DESKTOP_PORT_RANGE", schedulerDefaultRemoteDeskPortBase, schedulerDefaultRemoteDeskPortRange)
	containerName := siteWorkerPodNameForSite(siteID)
	return m.spawnK3sSiteWorker(ctx, siteID, siteName, workerGUID, containerName, remoteOpsPort, remoteDesktopPort)
}

func (m *goSchedulerManager) spawnK3sSiteWorker(ctx context.Context, siteID int64, siteName string, workerGUID string, containerName string, remoteOpsPort int64, remoteDesktopPort int64) error {
	if m.cfg.protected != nil && !m.canSpawn(ctx) {
		return errExpansionHeld // never reserve Starting for a held launch
	}
	if m.cfg.protected == nil {
		if err := m.upsertWorker(ctx, workerGUID, containerName, siteID, schedulerWorkerObservation{status: schedulerWorkerStatusStarting, lanes: []string{}}, 0, map[string]any{
			"lifecycle_owner": "borealis-operator",
			"route_kind":      "site_worker",
			"worker_guid":     workerGUID,
		}); err != nil {
			return err
		}
	}
	client, err := m.operatorClient()
	if err != nil {
		if m.cfg.protected == nil {
			_ = m.stopWorker(ctx, workerGUID, schedulerWorkerStatusLost)
		}
		return err
	}
	image := schedulerDesiredSiteWorkerImage()
	response, err := m.launchWorker(ctx, client, borealisOperatorLaunchSiteWorkerRequest{
		PreferredNode:     m.pressurePreference(ctx, workerGUID),
		SiteID:            siteID,
		SiteName:          siteName,
		WorkerGUID:        workerGUID,
		ImageRef:          image,
		ResourceProfile:   schedulerSiteWorkerResourceProfile(),
		RemoteOpsPort:     remoteOpsPort,
		RemoteDesktopPort: remoteDesktopPort,
	})
	if err != nil {
		// CREATE may have succeeded before its response was lost. Preserve this
		// original Starting identity until fresh inventory and cleanup reconcile it.
		return fmt.Errorf("failed to launch K3s %s: %w", containerName, err)
	}
	if m.cfg.protected != nil {
		// Wait for independent ready Pod and Service observations before
		// publishing a route or acknowledging the placement.
		return nil
	}
	result := schedulerAnyMap(response["result"])
	pod := schedulerAnyMap(result["pod"])
	containerName = firstText(cleanText(result["pod_name"]), cleanText(pod["name"]), containerName)
	host := firstText(cleanText(pod["service_cluster_ip"]), cleanText(schedulerAnyMap(result["service"])["cluster_ip"]), cleanText(pod["remote_ops_host"]), cleanText(result["remote_ops_host"]))
	metadata := schedulerWorkerRouteMetadataForHost(workerGUID, host, remoteOpsPort, remoteDesktopPort, "borealis-operator")
	if host != "" {
		if err := m.upsertWorker(ctx, workerGUID, containerName, siteID, schedulerWorkerObservation{status: schedulerWorkerStatusStarting, lanes: []string{}}, remoteOpsPort, metadata); err != nil {
			// A new leader may have adopted this Pod. Fresh inventory reconciles the launch.
			return err
		}
	}
	log.Printf("launched K3s site-worker pod=%s site_id=%d service_host=%s", containerName, siteID, host)
	return nil
}

func (m *goSchedulerManager) siteNameForSite(ctx context.Context, siteID int64) (string, error) {
	if siteID <= 0 {
		return "", nil
	}
	conn, err := m.store.db.Conn(ctx)
	if err != nil {
		return "", errors.Join(errOperatorStoreDown, err)
	}
	defer conn.Close()
	var name sql.NullString
	err = conn.QueryRowContext(ctx, `SELECT name FROM engine.sites WHERE id=$1`, siteID).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return nullString(name), nil
}

func (m *goSchedulerManager) activeWorkerForSite(ctx context.Context, siteID int64) (bool, error) {
	conn, err := m.store.db.Conn(ctx)
	if err != nil {
		return false, errors.Join(errOperatorStoreDown, err)
	}
	defer conn.Close()
	var count int64
	err = conn.QueryRowContext(ctx, `
		SELECT COUNT(*)
		  FROM engine.job_scheduler_workers
		 WHERE site_id=$1
		   AND status IN ($2,$3,$4)
	`, siteID, schedulerWorkerStatusStarting, schedulerWorkerStatusRunning, schedulerWorkerStatusIdle).Scan(&count)
	return count > 0, err
}

func (m *goSchedulerManager) reconcileSiteWorkers(ctx context.Context) error {
	return m.reconcileK3sSiteWorkers(ctx)
}

func (m *goSchedulerManager) reconcileK3sSiteWorkers(ctx context.Context) (result error) {
	defer func() {
		if result != nil {
			m.pressure = pressureWindow{}
		}
	}()
	client, err := m.operatorClient()
	if err != nil {
		return err
	}
	snapshots, err := client.listSiteWorkers(ctx)
	if err != nil {
		return err
	}
	inventoryErr := validateSchedulerWorkerInventory(snapshots)
	onlyRefresh := errors.Is(inventoryErr, errSchedulerWorkerTerminating)
	if inventoryErr != nil && !onlyRefresh {
		return inventoryErr
	}
	// Ordinary Worker maintenance has no dispatch receipt. Keep native
	// inventory and the existing SQL route refresh under scheduler leadership
	// and the protected transaction gate. Neither can authorize a Pod change.
	protected := m.cfg.protected != nil
	if protected {
		if !clusterWorkerRoutesEnabled() {
			return errExpansionHeld
		}
		if _, err := m.cfg.protected.currentRuntimeGrant(); err != nil {
			return err
		}
		onlyRefresh = true
	}
	if clusterWorkerRoutesEnabled() && !onlyRefresh {
		if err := m.resumePressureRetirement(ctx, client, snapshots); err != nil {
			return err
		}
	}
	desiredImage := schedulerDesiredSiteWorkerImage()
	if err := m.retireWorkersWithSigningKeys(ctx, client, snapshots, desiredImage); err != nil {
		if !errors.Is(err, errSchedulerWorkerTerminating) {
			return err
		}
		onlyRefresh = true
		inventoryErr = errors.Join(inventoryErr, err)
	}
	sort.SliceStable(snapshots, func(i, j int) bool {
		leftSite := coerceInt64(snapshots[i]["site_id"])
		rightSite := coerceInt64(snapshots[j]["site_id"])
		if leftSite != rightSite {
			return leftSite < rightSite
		}
		leftMatches := schedulerSiteWorkerImageMatches(snapshots[i], desiredImage)
		rightMatches := schedulerSiteWorkerImageMatches(snapshots[j], desiredImage)
		if leftMatches != rightMatches {
			return leftMatches
		}
		leftReady := boolFromAny(snapshots[i]["ready"])
		rightReady := boolFromAny(snapshots[j]["ready"])
		if leftReady != rightReady {
			return leftReady
		}
		leftCreated := coerceInt64(snapshots[i]["created_at"])
		rightCreated := coerceInt64(snapshots[j]["created_at"])
		if leftCreated != rightCreated {
			return leftCreated > rightCreated
		}
		return cleanText(snapshots[i]["worker_guid"]) < cleanText(snapshots[j]["worker_guid"])
	})
	live := []string{}
	liveSites := map[int64]string{}
	for _, snapshot := range snapshots {
		workerGUID := cleanText(snapshot["worker_guid"])
		siteID := coerceInt64(snapshot["site_id"])
		if workerGUID == "" || siteID <= 0 {
			continue
		}
		containerName := firstText(cleanText(snapshot["container_name"]), cleanText(snapshot["name"]), "site-worker-"+workerGUID)
		expectedWorkerGUID := schedulerK3sSiteWorkerGUID(siteID)
		serviceHost, clusterIPMigrationReason := schedulerK3sSiteWorkerServiceHost(snapshot)
		ready := boolFromAny(snapshot["ready"]) && cleanText(snapshot["kubernetes_phase"]) == "Running" && cleanText(snapshot["deletion_timestamp"]) == ""
		if protected && (!ready || workerGUID != expectedWorkerGUID || !protectedWorkerService(snapshot, siteID, workerGUID, serviceHost) || clusterIPMigrationReason != "") {
			inventoryErr = errors.Join(inventoryErr, errExpansionHeld)
			if err := m.withdrawObservedWorkerPlacement(ctx, snapshot); err != nil {
				return err
			}
			continue
		}
		if !ready && clusterWorkerRoutesEnabled() {
			if err := m.withdrawObservedWorkerPlacement(ctx, snapshot); err != nil {
				return err
			}
		}
		launchImage := cleanText(snapshot["operator_launch_image"])
		if !protected && clusterWorkerRoutesEnabled() && fenceableEvictedPod(snapshot) && desiredImage == os.Getenv("BOREALIS_STAGED_SITE_WORKER_IMAGE") &&
			(launchImage == desiredImage || equivalentWorkerForRetirement(launchImage)) {
			if err := m.retireEvictedWorker(ctx, client, snapshot); err != nil {
				inventoryErr = errors.Join(inventoryErr, err)
			}
			// The next complete native list reconciles Service cleanup and spawn.
			continue
		}
		if onlyRefresh && (!ready || workerNeedsSigningMountUpgrade(snapshot, desiredImage) || workerGUID != expectedWorkerGUID || serviceHost == "" || clusterIPMigrationReason != "") {
			continue
		}
		if expectedWorkerGUID != "" && workerGUID != expectedWorkerGUID {
			if err := retireSchedulerSiteWorker(ctx, client, siteID, workerGUID, "stable_site_worker_guid_migration", cleanText(snapshot["uid"])); err != nil {
				return fmt.Errorf("retire legacy site-worker %s: %w", workerGUID, err)
			} else {
				log.Printf("retired K3s site-worker with legacy guid pod=%s worker_guid=%s expected_worker_guid=%s", containerName, workerGUID, expectedWorkerGUID)
			}
			if err := m.stopWorker(ctx, workerGUID, schedulerWorkerStatusLost); err != nil {
				return err
			}
			continue
		}
		if schedulerK3sSiteWorkerTerminal(snapshot) {
			phase := cleanText(snapshot["kubernetes_phase"])
			if err := retireSchedulerSiteWorker(ctx, client, siteID, workerGUID, "terminal_phase", cleanText(snapshot["uid"])); err != nil {
				return fmt.Errorf("retire terminal site-worker %s: %w", workerGUID, err)
			} else {
				log.Printf("retired terminal K3s site-worker pod=%s worker_guid=%s phase=%s", containerName, workerGUID, phase)
			}
			if err := m.stopWorker(ctx, workerGUID, schedulerWorkerStatusLost); err != nil {
				return err
			}
			continue
		}
		if !onlyRefresh {
			rotating, err := m.withdrawIdlePreviousWorker(ctx, snapshot, desiredImage)
			if err != nil {
				return err
			}
			if rotating {
				// Use ordinary grace and the exact Pod UID. An interrupted
				// deletion is retried, and replacement waits for native absence.
				_, err := client.retireSiteWorker(ctx, workerGUID, "stale_image", cleanText(snapshot["uid"]))
				onlyRefresh = true
				inventoryErr = errors.Join(inventoryErr, errSchedulerWorkerTerminating, err)
				continue
			}
		}
		imageOK, err := m.reconcileWorkerImage(ctx, snapshot, desiredImage)
		if err != nil {
			return err
		}
		if !imageOK {
			if protected {
				inventoryErr = errors.Join(inventoryErr, errExpansionHeld)
				if err := m.withdrawObservedWorkerPlacement(ctx, snapshot); err != nil {
					return err
				}
			}
			if onlyRefresh {
				continue
			}
			if err := retireSchedulerSiteWorker(ctx, client, siteID, workerGUID, "stale_image", cleanText(snapshot["uid"])); err != nil {
				return fmt.Errorf("retire stale site-worker %s: %w", workerGUID, err)
			} else {
				log.Printf("retired stale K3s site-worker pod=%s worker_guid=%s image=%s desired=%s", containerName, workerGUID, cleanText(snapshot["configured_image"]), desiredImage)
			}
			if err := m.stopWorker(ctx, workerGUID, schedulerWorkerStatusLost); err != nil {
				return err
			}
			continue
		}
		if clusterIPMigrationReason == "cluster_ip_route_migration" {
			if err := retireSchedulerSiteWorker(ctx, client, siteID, workerGUID, "cluster_ip_route_migration", cleanText(snapshot["uid"])); err != nil {
				return fmt.Errorf("retire host-loopback site-worker %s: %w", workerGUID, err)
			} else {
				log.Printf("retired host-loopback K3s site-worker pod=%s worker_guid=%s for ClusterIP route migration", containerName, workerGUID)
			}
			if err := m.stopWorker(ctx, workerGUID, schedulerWorkerStatusLost); err != nil {
				return err
			}
			continue
		}
		if clusterIPMigrationReason == "cluster_ip_service_missing" {
			if err := retireSchedulerSiteWorker(ctx, client, siteID, workerGUID, "cluster_ip_service_missing", cleanText(snapshot["uid"])); err != nil {
				return fmt.Errorf("retire site-worker missing service %s: %w", workerGUID, err)
			} else {
				log.Printf("retired K3s site-worker missing ClusterIP service pod=%s worker_guid=%s", containerName, workerGUID)
			}
			if err := m.stopWorker(ctx, workerGUID, schedulerWorkerStatusLost); err != nil {
				return err
			}
			continue
		}
		live = append(live, workerGUID)
		liveSites[siteID] = workerGUID
		remoteOpsPort := coerceInt64(snapshot["remote_ops_port"])
		if remoteOpsPort <= 0 {
			remoteOpsPort = schedulerWorkerPort(workerGUID, siteID, "BOREALIS_SITE_WORKER_REMOTE_OPS_PORT_BASE", "BOREALIS_SITE_WORKER_REMOTE_OPS_PORT_RANGE", schedulerDefaultRemoteOpsPortBase, schedulerDefaultRemoteOpsPortRange)
		}
		remoteDesktopPort := coerceInt64(snapshot["remote_desktop_port"])
		if remoteDesktopPort <= 0 {
			remoteDesktopPort = schedulerWorkerPort(workerGUID, siteID, "BOREALIS_SITE_WORKER_REMOTE_DESKTOP_PORT_BASE", "BOREALIS_SITE_WORKER_REMOTE_DESKTOP_PORT_RANGE", schedulerDefaultRemoteDeskPortBase, schedulerDefaultRemoteDeskPortRange)
		}
		status := schedulerWorkerStatusStarting
		if ready {
			status = schedulerWorkerStatusRunning
		}
		metadata := schedulerWorkerRouteMetadataForHost(workerGUID, serviceHost, remoteOpsPort, remoteDesktopPort, "borealis-operator")
		if ready || !clusterWorkerRoutesEnabled() {
			metadata[schedulerWorkerPlacementKey] = schedulerWorkerPlacement(snapshot)
		}
		upstreamPort := int64(0)
		if serviceHost != "" {
			upstreamPort = remoteOpsPort
		}
		observation := schedulerWorkerObservation{status: status, phase: cleanText(snapshot["kubernetes_phase"]), exitCode: coerceInt64Ptr(snapshot["exit_code"])}
		if err := m.upsertWorker(ctx, workerGUID, containerName, siteID, observation, upstreamPort, metadata); err != nil {
			return err
		}
	}
	if protected {
		return inventoryErr // no replacement, broad cleanup or pressure moves
	}
	if clusterWorkerRoutesEnabled() {
		replaced, err := m.replaceAbsentFencedWorkers(ctx, client, snapshots)
		if err != nil {
			return err
		}
		if replaced {
			return errSchedulerWorkerTerminating
		} // refresh before broad missing-worker cleanup
	}
	// Keep the existing site and execution reservations until a fresh list
	// proves the old Pod is absent. No broad cleanup or launch on this pass.
	if onlyRefresh {
		return inventoryErr
	}
	if err := m.retireMissingSchedulerWorkers(ctx, client, live, liveSites); err != nil {
		return err
	}
	if err := m.markMissingWorkersLost(ctx, live); err != nil {
		return err
	}
	if clusterWorkerRoutesEnabled() {
		m.reviewPressure(ctx, client, snapshots)
		return nil
	}
	return m.pruneOrphanSiteWorkerRouteFiles(ctx)
}

type schedulerWorkerObservation struct {
	status    string
	lanes     []string
	taskLinks []map[string]any
	phase     string
	exitCode  *int64
}

func (m *goSchedulerManager) upsertWorker(ctx context.Context, workerGUID, containerName string, siteID int64, state schedulerWorkerObservation, upstreamPort int64, metadata map[string]any) error {
	tx, err := m.beginWorkerRouteMutation(ctx)
	if err != nil {
		return err
	}
	defer rollbackQuietly(tx)
	now := time.Now().Unix()
	var route schedulerRoute
	var retiredFiles []string
	if siteID > 0 && upstreamPort > 0 {
		// Admission and worker heartbeats lock routes before the worker row.
		route = schedulerBuildRoute(workerGUID, containerName, siteID, upstreamPort, metadata)
		retiredFiles, err = saveSchedulerWorkerRoute(ctx, tx, &route, now)
		if err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO engine.job_scheduler_workers(
			worker_guid, container_name, site_id, status, started_at, last_seen_at,
			current_lanes_json, claimed_count, task_links_json, created_at, updated_at, docker_state, exit_code
		) VALUES ($1,$2,$3,$4,$5,$5,$6,0,$7,$5,$5,NULLIF($8,''),$9)
		ON CONFLICT (worker_guid) DO UPDATE SET
			container_name=EXCLUDED.container_name,
			site_id=EXCLUDED.site_id,
			status=EXCLUDED.status,
			last_seen_at=EXCLUDED.last_seen_at,
			stopped_at=NULL,
			current_lanes_json=EXCLUDED.current_lanes_json,
			task_links_json=EXCLUDED.task_links_json,
			docker_state=COALESCE(EXCLUDED.docker_state,job_scheduler_workers.docker_state),
			exit_code=CASE WHEN EXCLUDED.docker_state IS NULL THEN job_scheduler_workers.exit_code ELSE EXCLUDED.exit_code END,
			updated_at=EXCLUDED.updated_at
	`, workerGUID, containerName, siteID, state.status, now, mustJSON(state.lanes), mustJSON(state.taskLinks), state.phase, state.exitCode)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if route.WorkerGUID != "" && !clusterWorkerRoutesEnabled() {
		schedulerRemoveRouteFiles(retiredFiles)
		return schedulerWriteRouteFile(route)
	}
	return nil
}

func saveSchedulerWorkerRoute(ctx context.Context, tx *sql.Tx, route *schedulerRoute, now int64) ([]string, error) {
	workerGUID, siteID := route.WorkerGUID, route.SiteID
	// Lock the existing site cohort in one order before any same-site retirement.
	locked, err := tx.QueryContext(ctx, `SELECT worker_guid FROM engine.job_scheduler_worker_routes WHERE site_id=$1 ORDER BY worker_guid FOR UPDATE`, siteID)
	if err != nil {
		return nil, err
	}
	for locked.Next() {
		var ignored string
		if err := locked.Scan(&ignored); err != nil {
			locked.Close()
			return nil, err
		}
	}
	lockErr := locked.Err()
	closeErr := locked.Close()
	if lockErr != nil || closeErr != nil {
		return nil, errors.Join(lockErr, closeErr)
	}
	inserted, err := tx.ExecContext(ctx, `INSERT INTO engine.job_scheduler_worker_routes(
		worker_guid,site_id,container_name,route_name,route_path_prefix,route_file_path,
		upstream_scheme,upstream_host,upstream_port,status,generation,metadata_json,created_at,updated_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,1,'{}',$11,$11) ON CONFLICT(worker_guid) DO NOTHING`,
		route.WorkerGUID, route.SiteID, route.ContainerName, route.RouteName, route.RoutePath,
		route.RouteFilePath, route.UpstreamScheme, route.UpstreamHost, route.UpstreamPort, route.Status, now)
	if err != nil {
		return nil, err
	}
	created, err := inserted.RowsAffected()
	if err != nil {
		return nil, err
	}
	var previous, oldContainer, oldHost, oldStatus string
	var generation, oldSite, oldPort int64
	err = tx.QueryRowContext(ctx, `SELECT metadata_json,generation,container_name,site_id,upstream_host,upstream_port,status
		FROM engine.job_scheduler_worker_routes WHERE worker_guid=$1 FOR UPDATE`, workerGUID).
		Scan(&previous, &generation, &oldContainer, &oldSite, &oldHost, &oldPort, &oldStatus)
	if err != nil {
		return nil, err
	}
	if created == 1 {
		generation = 0
	}
	changed := oldContainer != route.ContainerName || oldSite != route.SiteID || oldHost != route.UpstreamHost || oldPort != route.UpstreamPort || oldStatus != route.Status
	route.Metadata, generation, err = schedulerMergeAdmissionMetadata(previous, route.Metadata, generation, changed)
	if err != nil {
		return nil, err
	}
	retiredFiles := []string{}
	rows, err := tx.QueryContext(ctx, `
		SELECT route_file_path
		  FROM engine.job_scheduler_worker_routes
		 WHERE site_id=$1
		   AND status=$2
		   AND worker_guid<>$3
	`, siteID, schedulerRouteStatusActive, workerGUID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var path sql.NullString
		if err := rows.Scan(&path); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if path.Valid {
			retiredFiles = append(retiredFiles, path.String)
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE engine.job_scheduler_worker_routes
		   SET status=$1, generation=generation+1, updated_at=$2, retired_at=COALESCE(retired_at, $3)
		 WHERE site_id=$4
		   AND status=$5
		   AND worker_guid<>$6
	`, schedulerRouteStatusRetired, now, now, siteID, schedulerRouteStatusActive, workerGUID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO engine.job_scheduler_worker_routes(
			worker_guid, site_id, container_name, route_name, route_path_prefix,
			route_file_path, upstream_scheme, upstream_host, upstream_port,
			status, generation, metadata_json, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$14,$11,$12,$13)
		ON CONFLICT (worker_guid) DO UPDATE SET
			site_id=EXCLUDED.site_id,
			container_name=EXCLUDED.container_name,
			route_name=EXCLUDED.route_name,
			route_path_prefix=EXCLUDED.route_path_prefix,
			route_file_path=EXCLUDED.route_file_path,
			upstream_scheme=EXCLUDED.upstream_scheme,
			upstream_host=EXCLUDED.upstream_host,
			upstream_port=EXCLUDED.upstream_port,
			status=EXCLUDED.status,
			metadata_json=EXCLUDED.metadata_json,
			generation=EXCLUDED.generation,
			retired_at=NULL,
			updated_at=EXCLUDED.updated_at
	`, route.WorkerGUID, route.SiteID, route.ContainerName, route.RouteName, route.RoutePath, route.RouteFilePath, route.UpstreamScheme, route.UpstreamHost, route.UpstreamPort, route.Status, mustJSON(route.Metadata), now, now, generation); err != nil {
		return nil, err
	}
	return retiredFiles, nil
}

func (m *goSchedulerManager) stopWorker(ctx context.Context, workerGUID, status string) error {
	tx, err := m.beginWorkerRouteMutation(ctx)
	if err != nil {
		return err
	}
	defer rollbackQuietly(tx)
	now := time.Now().Unix()
	routeFiles, err := schedulerRouteFilesForWorkers(ctx, tx, []string{workerGUID})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE engine.job_scheduler_workers
		   SET status=$1, stopped_at=COALESCE(stopped_at, $2), updated_at=$3
		 WHERE worker_guid=$4
	`, status, now, now, workerGUID)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE engine.job_scheduler_worker_routes
		   SET status=$1, generation=generation+1, retired_at=COALESCE(retired_at, $2), updated_at=$3
		 WHERE worker_guid=$4
		   AND status=$5
	`, schedulerRouteStatusLost, now, now, workerGUID, schedulerRouteStatusActive)
	if err != nil {
		return err
	}
	return finishWorkerRouteRetirement(tx, routeFiles)
}

func (m *goSchedulerManager) markMissingWorkersLost(ctx context.Context, live []string) error {
	tx, err := m.beginWorkerRouteMutation(ctx)
	if err != nil {
		return err
	}
	defer rollbackQuietly(tx)
	now := time.Now().Unix()
	routeFiles := []string{}
	if len(live) == 0 {
		routeFiles, err = schedulerRouteFilesForMissingWorkers(ctx, tx, nil)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE engine.job_scheduler_workers
			   SET status=$1, stopped_at=COALESCE(stopped_at, $2), updated_at=$3
			 WHERE site_id > 0
			   AND status IN ($4,$5,$6)
		`, schedulerWorkerStatusLost, now, now, schedulerWorkerStatusStarting, schedulerWorkerStatusRunning, schedulerWorkerStatusIdle)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE engine.job_scheduler_worker_routes
			   SET status=$1, generation=generation+1, retired_at=COALESCE(retired_at, $2), updated_at=$3
			 WHERE status=$4
			   AND worker_guid IN (
			       SELECT worker_guid FROM engine.job_scheduler_workers WHERE site_id > 0 AND status=$5
			   )
		`, schedulerRouteStatusLost, now, now, schedulerRouteStatusActive, schedulerWorkerStatusLost)
		if err != nil {
			return err
		}
		return finishWorkerRouteRetirement(tx, routeFiles)
	}
	routeFiles, err = schedulerRouteFilesForMissingWorkers(ctx, tx, live)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE engine.job_scheduler_workers
		   SET status=$1, stopped_at=COALESCE(stopped_at, $2), updated_at=$3
		 WHERE site_id > 0
		   AND status IN ($4,$5,$6)
		   AND NOT (worker_guid = ANY($7))
	`, schedulerWorkerStatusLost, now, now, schedulerWorkerStatusStarting, schedulerWorkerStatusRunning, schedulerWorkerStatusIdle, pq.Array(live))
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE engine.job_scheduler_worker_routes
		   SET status=$1, generation=generation+1, retired_at=COALESCE(retired_at, $2), updated_at=$3
		 WHERE status=$4
		   AND worker_guid IN (
		       SELECT worker_guid FROM engine.job_scheduler_workers
		        WHERE site_id > 0 AND status=$5 AND NOT (worker_guid = ANY($6))
		   )
	`, schedulerRouteStatusLost, now, now, schedulerRouteStatusActive, schedulerWorkerStatusLost, pq.Array(live))
	if err != nil {
		return err
	}
	return finishWorkerRouteRetirement(tx, routeFiles)
}

func (m *goSchedulerManager) reconcileRunningScheduledRuns(ctx context.Context, now int64) error {
	conn, err := m.store.db.Conn(ctx)
	if err != nil {
		return errors.Join(errOperatorStoreDown, err)
	}
	defer conn.Close()
	rows, err := conn.QueryContext(ctx, `
		SELECT r.id, r.started_ts, j.expiration, r.component_kind,
            EXISTS (SELECT 1 FROM engine.scheduled_job_run_activity l
                    JOIN engine.activity_history h ON h.id=l.activity_id
                    WHERE l.run_id=r.id AND l.component_kind IN ('script','ansible') AND h.finished_at IS NOT NULL)
		  FROM engine.scheduled_job_runs r
		  JOIN engine.scheduled_jobs j ON j.id = r.job_id
		 WHERE r.status IN ($1,$2)
	`, scheduledStatusRunning, scheduledStatusEstablishingConnection)
	if err != nil {
		return err
	}
	type candidateRun struct {
		id             int64
		timeoutMessage string
	}
	var candidates []candidateRun
	orphanTimeout := scheduledRunOrphanTimeoutSeconds()
	for rows.Next() {
		var id int64
		var started sql.NullInt64
		var expiration, componentKind sql.NullString
		var hasFinishedActivity bool
		if err := rows.Scan(&id, &started, &expiration, &componentKind, &hasFinishedActivity); err != nil {
			rows.Close()
			return err
		}
		if strings.EqualFold(nullString(componentKind), "workflow") {
			continue
		}
		candidate := candidateRun{id: id}
		seconds := scheduledRunTimeoutSeconds(nullString(expiration), nullString(componentKind), orphanTimeout)
		if started.Valid && seconds != nil && started.Int64+*seconds <= now {
			candidate.timeoutMessage = fmt.Sprintf("Scheduled run timed out after %s without Agent completion.", durationForOperator(*seconds))
		}
		if hasFinishedActivity || candidate.timeoutMessage != "" {
			candidates = append(candidates, candidate)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, candidate := range candidates {
		if err := settleScheduledRun(ctx, conn, candidate.id, now, candidate.timeoutMessage); err != nil {
			return err
		}
	}
	return nil
}

func scheduledRunOrphanTimeoutSeconds() int64 {
	raw := strings.TrimSpace(os.Getenv("BOREALIS_SCHEDULED_RUN_ORPHAN_TIMEOUT_SECONDS"))
	if raw == "0" {
		return 0
	}
	return int64(envInt("BOREALIS_SCHEDULED_RUN_ORPHAN_TIMEOUT_SECONDS", 3600, 60, 604800))
}

func scheduledRunTimeoutSeconds(expiration string, componentKind string, orphanTimeout int64) *int64 {
	if strings.EqualFold(strings.TrimSpace(componentKind), "workflow") {
		return nil
	}
	if seconds := schedulerParseExpiration(expiration); seconds != nil {
		return seconds
	}
	if orphanTimeout <= 0 {
		return nil
	}
	value := orphanTimeout
	return &value
}

func (m *goSchedulerManager) reconcileScheduledTerminalActivities(ctx context.Context, now int64) error {
	tx, err := m.store.db.BeginTx(ctx, nil)
	if err != nil {
		return errors.Join(errOperatorStoreDown, err)
	}
	defer rollbackQuietly(tx)
	if _, err := requireSchedulerLeadership(ctx, tx); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE engine.activity_history AS h
		   SET status=r.status,
		       stderr=CASE
		           WHEN COALESCE(NULLIF(h.stderr, ''), '') = '' THEN COALESCE(NULLIF(r.error, ''), h.stderr, '')
		           ELSE h.stderr
		       END,
		       updated_at=$1,
		       finished_at=COALESCE(h.finished_at, r.finished_ts, $2)
		  FROM engine.scheduled_job_run_activity AS s
		  JOIN engine.scheduled_job_runs AS r ON r.id=s.run_id
		 WHERE h.id=s.activity_id
		   AND LOWER(COALESCE(h.status, '')) IN ('queued','running','pending','created','started','in_progress')
		   AND LOWER(COALESCE(r.status, '')) IN ('success','warning','failed','expired','timed out','skipped')
	`, now, now)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func settleScheduledRun(ctx context.Context, conn *sql.Conn, runID, now int64, message string) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollbackQuietly(tx)
	if _, err := requireSchedulerLeadership(ctx, tx); err != nil {
		return err
	}
	var current string
	err = tx.QueryRowContext(ctx, `SELECT status FROM engine.scheduled_job_runs WHERE id=$1 FOR UPDATE`, runID).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if current != scheduledStatusRunning && current != scheduledStatusEstablishingConnection {
		return nil
	}
	result, finished, err := scheduledActivityResult(ctx, tx, runID)
	if err != nil {
		return err
	}
	if result != "" {
		_, err = tx.ExecContext(ctx, `UPDATE engine.scheduled_job_runs SET status=$1,finished_ts=$2,updated_at=$3,
			error=COALESCE((SELECT left(COALESCE(NULLIF(trim(h.stderr),''),NULLIF(trim(h.stdout),''),'Ansible playbook execution failed'),512)
			  FROM engine.scheduled_job_run_activity l JOIN engine.activity_history h ON h.id=l.activity_id
			  WHERE l.run_id=$4 AND l.component_kind='ansible' AND h.status=$1 AND $1 IN ('Failed','Timed Out','Warning')
			  ORDER BY h.finished_at DESC,h.id LIMIT 1),error) WHERE id=$4`, result, finished, now, runID)
		if err != nil {
			return err
		}
		return tx.Commit()
	}
	if message == "" {
		return nil
	}
	status := scheduledStatusTimedOut

	if _, err := tx.ExecContext(ctx, `
		UPDATE engine.scheduled_job_runs
		   SET status=$1, finished_ts=$2, updated_at=$3, error=COALESCE(NULLIF(error, ''), $4)
		 WHERE id=$5
	`, status, now, now, truncateString(message, 512), runID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE engine.scheduled_job_run_targets
		   SET resolution_status=CASE
		           WHEN COALESCE(NULLIF(resolution_status, ''), '') = '' THEN $1
		           ELSE resolution_status
		       END,
		       resolution_reason=CASE
		           WHEN COALESCE(NULLIF(resolution_reason, ''), '') = '' THEN $2
		           ELSE resolution_reason
		       END
		 WHERE run_id=$3
	`, schedulerResolutionUnresolved, truncateString(message, 512), runID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE engine.activity_history AS h
		   SET status=$1,
		       stderr=CASE
		           WHEN COALESCE(NULLIF(h.stderr, ''), '') = '' THEN $2
		           ELSE h.stderr
		       END,
		       updated_at=$3,
		       finished_at=COALESCE(h.finished_at, $4)
		  FROM engine.scheduled_job_run_activity AS s
		 WHERE s.activity_id=h.id
		   AND s.run_id=$5
		   AND LOWER(COALESCE(h.status, '')) IN ('queued','running','pending','created','started','in_progress')
	`, status, truncateString(message, 2000), now, now, runID); err != nil {
		return err
	}
	return tx.Commit()
}

// Older terminal records may have only their start or schedule time.
const expiredScheduledHistory = `lower(status) IN ('success','warning','failed','expired','timed out','skipped')
	AND COALESCE(finished_ts,started_ts,scheduled_ts,0) < $1`

func (m *goSchedulerManager) purgeOldScheduledRuns(ctx context.Context, now int64) error {
	retentionDays := envInt("BOREALIS_JOB_HISTORY_DAYS", defaultScheduledRunHistoryDays, 1, 3650)
	cutoff := now - int64(retentionDays*86400)
	conn, err := m.store.db.Conn(ctx)
	if err != nil {
		return errors.Join(errOperatorStoreDown, err)
	}
	defer conn.Close()
	rows, err := conn.QueryContext(ctx, `SELECT id FROM engine.scheduled_job_runs WHERE `+expiredScheduledHistory+` ORDER BY id`, cutoff)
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
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, id := range ids {
		if err := purgeExpiredScheduledRun(ctx, conn, id, cutoff); err != nil && !errors.Is(err, errWorkerOperationActivityRetained) {
			return err
		}
	}
	return nil
}

func purgeExpiredScheduledRun(ctx context.Context, conn *sql.Conn, id, cutoff int64) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollbackQuietly(tx)
	if _, err := requireSchedulerLeadership(ctx, tx); err != nil {
		return err
	}
	var lockedID int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM engine.scheduled_job_runs WHERE `+expiredScheduledHistory+` AND id=$2 FOR UPDATE`, cutoff, id).Scan(&lockedID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	activityIDs, err := scheduledActivityIDsForRunIDs(ctx, tx, []int64{lockedID})
	if err != nil {
		return err
	}
	for _, statement := range []string{
		`DELETE FROM engine.scheduled_job_run_activity WHERE run_id=$1`,
		`DELETE FROM engine.scheduled_job_run_targets WHERE run_id=$1`,
		`DELETE FROM engine.scheduled_job_onboarding_target_events WHERE run_id=$1`,
		`DELETE FROM engine.scheduled_job_onboarding_targets WHERE run_id=$1`,
		`DELETE FROM engine.scheduled_job_runs WHERE id=$1`,
	} {
		if _, err := tx.ExecContext(ctx, statement, lockedID); err != nil {
			return err
		}
	}
	if _, err := deleteScheduledActivityHistoryRows(ctx, tx, activityIDs); err != nil {
		return err
	}
	return tx.Commit()
}

func (m *goSchedulerManager) siteTargetRowsForRun(ctx context.Context, runID int64) (map[int64][]int64, error) {
	rows, err := m.store.db.QueryContext(ctx, `SELECT id, site_id FROM engine.scheduled_job_run_targets WHERE run_id=$1 ORDER BY id ASC`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	grouped := map[int64][]int64{}
	for rows.Next() {
		var id, siteID sql.NullInt64
		if err := rows.Scan(&id, &siteID); err != nil {
			return nil, err
		}
		key := int64(0)
		if siteID.Valid && siteID.Int64 > 0 {
			key = siteID.Int64
		}
		if id.Valid && id.Int64 > 0 {
			grouped[key] = append(grouped[key], id.Int64)
		} else if _, ok := grouped[key]; !ok {
			grouped[key] = []int64{}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(grouped) == 0 {
		grouped[0] = []int64{}
	}
	return grouped, nil
}

func (m *goSchedulerManager) markScheduledRunExpired(ctx context.Context, runID, now int64, errorText string) error {
	conn, err := m.store.db.Conn(ctx)
	if err != nil {
		return errors.Join(errOperatorStoreDown, err)
	}
	defer conn.Close()
	_, err = conn.ExecContext(ctx, `UPDATE engine.scheduled_job_runs SET status=$1, finished_ts=$2, updated_at=$3, error=$4 WHERE id=$5`, scheduledStatusExpired, now, now, truncateString(errorText, 512), runID)
	return err
}

func (m *goSchedulerManager) markScheduledRunFailed(ctx context.Context, runID, now int64, errorText string) error {
	if runID <= 0 {
		return nil
	}
	conn, err := m.store.db.Conn(ctx)
	if err != nil {
		return errors.Join(errOperatorStoreDown, err)
	}
	defer conn.Close()
	_, err = conn.ExecContext(ctx, `UPDATE engine.scheduled_job_runs SET status=$1, finished_ts=$2, updated_at=$3, error=$4 WHERE id=$5`, scheduledStatusFailed, now, now, truncateString(errorText, 512), runID)
	return err
}

func (m *goSchedulerManager) internalJSON(ctx context.Context, method string, path string, body map[string]any, timeout time.Duration) (map[string]any, error) {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	requestCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var reader io.Reader
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(requestCtx, method, m.apiBase+path, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set(internalTokenHeader, goInternalToken(m.secret))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := m.httpClient
	if client == nil {
		client = http.DefaultClient
	} else if client.Timeout > 0 && client.Timeout < timeout {
		// Request context owns this operation's deadline. A shorter shared-client
		// timeout must not cut long-running VPN readiness probes short.
		requestClient := *client
		requestClient.Timeout = 0
		client = &requestClient
	}
	client, err = schedulerEngineClient(req, raw, client)
	if err != nil {
		return nil, err
	}
	resp, err := m.sendSchedulerRequest(client, req, path, body, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, fmt.Errorf("internal API redirect rejected (HTTP %d)", resp.StatusCode)
	}
	// Preserve BIGINT identities and reject ambiguous or truncated receipts.
	if path == schedulerWorkflowStartPath && resp.StatusCode < 300 {
		data, err := io.ReadAll(io.LimitReader(resp.Body, (2<<20)+1))
		if err != nil {
			return nil, errSchedulerOutcomeUnknown
		}
		payload, err := decodeClusterSSHStorageObject(data)
		if err != nil {
			return nil, errSchedulerOutcomeUnknown
		}
		return payload, nil
	}
	var payload map[string]any
	_ = json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&payload)
	if payload == nil {
		payload = map[string]any{}
	}
	if resp.StatusCode >= 400 {
		return payload, fmt.Errorf("internal API %s returned %d: %s", path, resp.StatusCode, firstText(cleanText(payload["error"]), cleanText(payload["message"])))
	}
	return payload, nil
}

func schedulerComputeNextRun(scheduleType string, startTS *int64, lastRunTS *int64, nowTS int64) *int64 {
	st := strings.ToLower(strings.TrimSpace(scheduleType))
	if st == "" {
		st = "immediately"
	}
	var start *int64
	if startTS != nil && *startTS > 0 {
		value := schedulerFloorMinute(*startTS)
		start = &value
	}
	var last *int64
	if lastRunTS != nil && *lastRunTS > 0 {
		value := schedulerFloorMinute(*lastRunTS)
		last = &value
	}
	nowTS = schedulerFloorMinute(nowTS)
	if st == "immediately" {
		if last != nil {
			return nil
		}
		return &nowTS
	}
	if st == "once" {
		if start == nil || last != nil {
			return nil
		}
		return start
	}
	if start == nil {
		return nil
	}
	periods := map[string]int64{
		"every_5_minutes":  5 * 60,
		"every_10_minutes": 10 * 60,
		"every_15_minutes": 15 * 60,
		"every_30_minutes": 30 * 60,
		"every_hour":       60 * 60,
	}
	if period, ok := periods[st]; ok {
		if last == nil {
			return start
		}
		value := *last + period
		return &value
	}
	if last == nil {
		return start
	}
	switch st {
	case "daily":
		value := schedulerAddDays(*last, 1)
		return &value
	case "weekly":
		value := schedulerAddDays(*last, 7)
		return &value
	case "monthly":
		value := schedulerAddMonths(*last, 1)
		return &value
	case "yearly":
		value := schedulerAddYears(*last, 1)
		return &value
	default:
		return nil
	}
}

func engineScheduleLocation() *time.Location {
	timezoneID := strings.TrimSpace(currentTimezoneID())
	if timezoneID != "" {
		if loc, err := time.LoadLocation(timezoneID); err == nil {
			return loc
		}
	}
	if time.Local != nil {
		return time.Local
	}
	return time.UTC
}

func schedulerAddDays(ts int64, days int) int64 {
	loc := engineScheduleLocation()
	base := time.Unix(ts, 0).In(loc)
	return base.AddDate(0, 0, days).Unix()
}

func schedulerAddMonths(ts int64, months int) int64 {
	loc := engineScheduleLocation()
	base := time.Unix(ts, 0).In(loc)
	year, month, day := base.Date()
	hour, min, sec := base.Clock()
	targetMonth := int(month) + months
	year += (targetMonth - 1) / 12
	targetMonth = ((targetMonth - 1) % 12) + 1
	lastDay := daysInMonth(year, time.Month(targetMonth), loc)
	if day > lastDay {
		day = lastDay
	}
	return time.Date(year, time.Month(targetMonth), day, hour, min, sec, 0, loc).Unix()
}

func schedulerAddYears(ts int64, years int) int64 {
	loc := engineScheduleLocation()
	base := time.Unix(ts, 0).In(loc)
	year, month, day := base.Date()
	hour, min, sec := base.Clock()
	year += years
	if month == time.February && day == 29 && daysInMonth(year, month, loc) < day {
		day = 28
	}
	return time.Date(year, month, day, hour, min, sec, 0, loc).Unix()
}

func daysInMonth(year int, month time.Month, loc *time.Location) int {
	return time.Date(year, month+1, 0, 0, 0, 0, 0, loc).Day()
}

func schedulerFloorMinute(ts int64) int64 {
	if ts <= 0 {
		return 0
	}
	return ts - (ts % 60)
}

func schedulerParseExpiration(value string) *int64 {
	value = strings.TrimSpace(strings.ToLower(value))
	if value == "" || value == "no_expire" {
		return nil
	}
	unit := value[len(value)-1:]
	numberText := strings.TrimSpace(value[:len(value)-1])
	multiplier := int64(60)
	switch unit {
	case "m":
		multiplier = 60
	case "h":
		multiplier = 3600
	case "d":
		multiplier = 86400
	default:
		numberText = value
		multiplier = 60
	}
	parsed, err := strconv.ParseInt(numberText, 10, 64)
	if err != nil || parsed <= 0 {
		return nil
	}
	result := parsed * multiplier
	return &result
}

func scheduledTerminalStatus(status string) bool {
	return stringInSet(status, scheduledStatusSuccess, scheduledStatusWarning, scheduledStatusFailed, scheduledStatusExpired, scheduledStatusTimedOut, scheduledStatusSkipped)
}

func scheduledActiveStatus(status string) bool {
	return stringInSet(status, scheduledStatusRunning, scheduledStatusEstablishingConnection)
}

func durationForOperator(seconds int64) string {
	if seconds <= 0 {
		return "0s"
	}
	if seconds%86400 == 0 {
		return strconv.FormatInt(seconds/86400, 10) + "d"
	}
	if seconds%3600 == 0 {
		return strconv.FormatInt(seconds/3600, 10) + "h"
	}
	if seconds%60 == 0 {
		return strconv.FormatInt(seconds/60, 10) + "m"
	}
	return strconv.FormatInt(seconds, 10) + "s"
}

func schedulerOnboardingSiteID(targets []any) int64 {
	for _, raw := range targets {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		kind := strings.ToLower(cleanText(firstNonEmptyAny(entry["kind"], entry["type"])))
		if kind != "onboarding_scope" {
			continue
		}
		if siteID := coerceInt64(entry["site_id"]); siteID > 0 {
			return siteID
		}
	}
	return 0
}

func schedulerTaskLink(jobID, runID int64, kind string) map[string]any {
	label := "Scheduled Job " + strconv.FormatInt(jobID, 10)
	path := fmt.Sprintf("/jobs/%d?tab=job_history", jobID)
	if kind == "workflow" {
		label = "Workflow Job " + strconv.FormatInt(jobID, 10)
	}
	return map[string]any{"kind": kind, "label": label, "job_id": jobID, "run_id": runID, "path": path}
}

func mapsToAnyList(values []map[string]any) []any {
	out := make([]any, 0, len(values))
	for _, value := range values {
		out = append(out, value)
	}
	return out
}

func int64sToAnyList(values []int64) []any {
	out := make([]any, 0, len(values))
	for _, value := range values {
		out = append(out, value)
	}
	return out
}

func firstPositiveInt64(values ...int64) int64 {
	for _, value := range values {
		if value > 0 {
			return value
		}
	}
	return 0
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func schedulerNullInt64Ptr(value sql.NullInt64) *int64 {
	if value.Valid {
		return &value.Int64
	}
	return nil
}

func nullableInt64Any(value sql.NullInt64) any {
	if value.Valid {
		return value.Int64
	}
	return nil
}

func schedulerJSONMap(value sql.NullString) map[string]any {
	if !value.Valid || strings.TrimSpace(value.String) == "" {
		return map[string]any{}
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(value.String), &payload); err != nil || payload == nil {
		return map[string]any{}
	}
	return payload
}

func mustJSON(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

func truncateString(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(value) <= limit {
		return value
	}
	return value[:limit]
}

func schedulerDesiredSiteWorkerImage() string {
	return envDefault("BOREALIS_SITE_WORKER_IMAGE", "borealis-engine/site-worker:local")
}

func schedulerSiteWorkerSocketIOAsyncMode() string {
	return envDefault("BOREALIS_SITE_WORKER_SOCKETIO_ASYNC_MODE", "eventlet")
}

func schedulerK3sSiteWorkerTerminal(snapshot map[string]any) bool {
	phase := strings.ToLower(cleanText(snapshot["kubernetes_phase"]))
	return phase == "failed" || phase == "succeeded"
}

func schedulerK3sSiteWorkerServiceHost(snapshot map[string]any) (string, string) {
	networkMode := strings.ToLower(cleanText(snapshot["network_mode"]))
	serviceHost := firstText(cleanText(snapshot["service_cluster_ip"]), cleanText(snapshot["service_dns"]), cleanText(snapshot["remote_ops_host"]))
	if networkMode != "" && networkMode != "cluster-ip" {
		return serviceHost, "cluster_ip_route_migration"
	}
	if networkMode == "cluster-ip" && serviceHost == "" {
		return serviceHost, "cluster_ip_service_missing"
	}
	return serviceHost, ""
}

func schedulerSiteWorkerLifecycleMode() string {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("BOREALIS_SITE_WORKER_LIFECYCLE_MODE")))
	switch mode {
	case "k3s", "kubernetes":
		return "k3s"
	case "docker", "compose", "site-worker-orchestrator":
		return "k3s"
	case "auto", "":
		return "k3s"
	default:
		return "k3s"
	}
}

func schedulerServiceActionUsesOperator(serviceKey string, actionName string) bool {
	serviceKey = strings.ToLower(strings.TrimSpace(serviceKey))
	actionName = strings.ToLower(strings.TrimSpace(actionName))
	if actionName != "restart" && !(serviceKey == "traefik-edge" && actionName == "reload") {
		return false
	}
	if _, ok := borealisOperatorKnownWorkloadForService(serviceKey); !ok {
		return false
	}
	switch serviceKey {
	case "webui-frontend", "api-backend", "remote-desktop-guacd", "postgres-db":
		return true
	case "traefik-edge":
		return actionName == "reload" && schedulerEnvOwnerIsK3s("BOREALIS_TRAEFIK_EDGE_RUNTIME_OWNER")
	case "job-scheduler":
		// Self-restart stays CLI-only so the current scheduler can finish any active queue item.
		return false
	default:
		return false
	}
}

func schedulerServiceActionUsesWireGuardControl(serviceKey string, actionName string) bool {
	serviceKey = strings.ToLower(strings.TrimSpace(serviceKey))
	actionName = strings.ToLower(strings.TrimSpace(actionName))
	if serviceKey != "wireguard-tunnel" || actionName != "reconcile" {
		return false
	}
	return schedulerEnvOwnerIsK3s("BOREALIS_WIREGUARD_TUNNEL_RUNTIME_OWNER")
}

func schedulerEnvOwnerIsK3s(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "k3s", "kubernetes":
		return true
	default:
		return false
	}
}

func schedulerSiteWorkerResourceProfile() string {
	return firstText(strings.ToLower(cleanText(os.Getenv("BOREALIS_SITE_WORKER_RESOURCE_PROFILE"))), "standard")
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func schedulerRouteDirectory() string {
	return envDefault("BOREALIS_TRAEFIK_DYNAMIC_CONFIG_DIR", filepath.Join(envDefault("BOREALIS_PROJECT_ROOT", "/opt/Borealis"), "Engine", "Services", "traefik-edge", "config", "dynamic"))
}

func schedulerBuildRoute(workerGUID, containerName string, siteID int64, upstreamPort int64, metadata map[string]any) schedulerRoute {
	segment := schedulerSafeSegment(workerGUID)
	routeDir := schedulerRouteDirectory()
	routeMetadata := copyMap(metadata)
	lifecycleOwner := firstText(cleanText(routeMetadata["lifecycle_owner"]), "borealis-operator")
	upstreamHost := firstText(cleanText(routeMetadata["upstream_host"]), "127.0.0.1")
	routeMetadata["lifecycle_owner"] = lifecycleOwner
	routeMetadata["route_kind"] = "site_worker"
	routeMetadata["worker_guid"] = workerGUID
	return schedulerRoute{
		WorkerGUID:     workerGUID,
		SiteID:         siteID,
		ContainerName:  firstText(containerName, "site-worker-"+workerGUID),
		RouteName:      "borealis-site-worker-" + segment,
		RoutePath:      schedulerDefaultRouteRoot + "/" + segment,
		RouteFilePath:  filepath.Join(routeDir, "site-worker-"+segment+".yml"),
		UpstreamScheme: "http",
		UpstreamHost:   upstreamHost,
		UpstreamPort:   upstreamPort,
		Status:         schedulerRouteStatusActive,
		Metadata:       routeMetadata,
	}
}

func schedulerWorkerRouteMetadataForHost(workerGUID string, host string, remoteOpsPort, remoteDesktopPort int64, lifecycleOwner string) map[string]any {
	host = firstText(strings.TrimSpace(host), "127.0.0.1")
	lifecycleOwner = firstText(strings.TrimSpace(lifecycleOwner), "borealis-operator")
	return map[string]any{
		"upstream_host":   host,
		"lifecycle_owner": lifecycleOwner,
		"remote_ops_socket": map[string]any{
			"host":        host,
			"path":        "/socket.io/",
			"port":        remoteOpsPort,
			"worker_guid": workerGUID,
		},
		"remote_desktop_guacamole": map[string]any{
			"host":        host,
			"scheme":      "http",
			"path":        "/remote-desktop/vnc/guacamole",
			"path_prefix": "/remote-desktop/vnc",
			"port":        remoteDesktopPort,
			"worker_guid": workerGUID,
		},
	}
}

func schedulerRouteFileMatches(path, content string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(content)) {
		return false
	}
	raw, err := os.ReadFile(path)
	return err == nil && string(raw) == content
}

func schedulerWriteRouteFile(route schedulerRoute) error {
	if route.UpstreamPort <= 0 || route.RouteFilePath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(route.RouteFilePath), 0o755); err != nil {
		return err
	}
	content := schedulerRouteYAML(route)
	if schedulerRouteFileMatches(route.RouteFilePath, content) {
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(route.RouteFilePath), ".site-worker-route-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), route.RouteFilePath)
}

func schedulerRouteYAML(route schedulerRoute) string {
	hostname := firstText(strings.TrimSpace(os.Getenv("BOREALIS_PUBLIC_HOSTNAME")), "localhost")
	hostRule := schedulerPublicHostRule(hostname)
	stripName := route.RouteName + "-strip"
	upstreamURL := fmt.Sprintf("%s://%s:%d", route.UpstreamScheme, route.UpstreamHost, route.UpstreamPort)
	tlsLines := schedulerRouteTLSLines(hostname)
	guacamole := schedulerAnyMap(route.Metadata["remote_desktop_guacamole"])
	guacamolePort := coerceInt64(guacamole["port"])
	guacamolePathPrefix := firstText(cleanText(guacamole["path_prefix"]), "/remote-desktop/vnc")
	guacamoleEnabled := guacamolePort > 0 && guacamolePathPrefix != ""
	guacamoleRouteName := route.RouteName + "-remote-desktop"
	guacamoleRoutePath := strings.TrimRight(route.RoutePath, "/") + guacamolePathPrefix
	guacamoleURL := ""
	if guacamoleEnabled {
		guacamoleScheme := firstText(cleanText(guacamole["scheme"]), route.UpstreamScheme)
		guacamoleHost := firstText(cleanText(guacamole["host"]), route.UpstreamHost)
		guacamoleURL = fmt.Sprintf("%s://%s:%d", guacamoleScheme, guacamoleHost, guacamolePort)
	}
	lines := []string{
		"http:",
		"  middlewares:",
		"    " + stripName + ":",
		"      stripPrefix:",
		"        prefixes:",
		"          - " + quoteYAML(route.RoutePath),
	}
	lines = append(lines,
		"  routers:",
		"    "+route.RouteName+":",
		"      entryPoints:",
		"        - websecure",
		fmt.Sprintf("      rule: \"%s && (Path(`%[2]s`) || PathPrefix(`%[2]s/`))\"", hostRule, route.RoutePath),
		"      middlewares:",
		"        - "+stripName,
		"      service: "+route.RouteName,
		"      priority: 120",
	)
	lines = append(lines, tlsLines...)
	if guacamoleEnabled {
		lines = append(lines,
			"    "+guacamoleRouteName+":",
			"      entryPoints:",
			"        - websecure",
			fmt.Sprintf("      rule: \"%s && (Path(`%[2]s`) || PathPrefix(`%[2]s/`))\"", hostRule, guacamoleRoutePath),
			"      middlewares:",
			"        - "+stripName,
			"      service: "+guacamoleRouteName,
			"      priority: 130",
		)
		lines = append(lines, tlsLines...)
	}
	lines = append(lines,
		"  services:",
		"    "+route.RouteName+":",
		"      loadBalancer:",
		"        servers:",
		"          - url: "+quoteYAML(upstreamURL),
	)
	if guacamoleEnabled {
		lines = append(lines,
			"    "+guacamoleRouteName+":",
			"      loadBalancer:",
			"        servers:",
			"          - url: "+quoteYAML(guacamoleURL),
		)
	}
	lines = append(lines, "")
	return strings.Join(lines, "\n")
}

func schedulerPublicHostRule(primary string) string {
	rawHosts := []string{primary}
	if aliases := strings.TrimSpace(os.Getenv("BOREALIS_PUBLIC_HOSTNAME_ALIASES")); aliases != "" {
		rawHosts = append(rawHosts, strings.Split(strings.ReplaceAll(aliases, "\n", ","), ",")...)
	}
	seen := map[string]bool{}
	var rules []string
	for _, raw := range rawHosts {
		host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), ".")
		if host == "" || seen[host] || strings.ContainsAny(host, "`\"' \t\r\n") {
			continue
		}
		seen[host] = true
		rules = append(rules, "Host(`"+host+"`)")
	}
	switch len(rules) {
	case 0:
		return "Host(`localhost`)"
	case 1:
		return rules[0]
	default:
		return "(" + strings.Join(rules, " || ") + ")"
	}
}

func schedulerRouteTLSLines(hostname string) []string {
	acmeEmail := strings.TrimSpace(os.Getenv("BOREALIS_ACME_EMAIL"))
	if !clusterWorkerRoutesEnabled() && acmeEmail != "" && strings.TrimSpace(hostname) != "" && strings.TrimSpace(hostname) != "localhost" {
		return []string{"      tls:", "        certResolver: letsencrypt"}
	}
	return []string{"      tls: {}"}
}

func quoteYAML(value string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(value, `\`, `\\`), `"`, `\"`) + `"`
}

func schedulerSafeSegment(value string) string {
	var b strings.Builder
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return "worker"
	}
	return out
}

func schedulerWorkerPort(workerGUID string, siteID int64, baseEnv, rangeEnv string, defaultBase, defaultRange int64) int64 {
	baseDefault := int64ToIntDefault(defaultBase, 1024)
	rangeDefault := int64ToIntDefault(defaultRange, 1)
	base := int64(envInt(baseEnv, baseDefault, 1024, 65000))
	portRange := int64(envInt(rangeEnv, rangeDefault, 1, int64ToIntDefault(65535-base, rangeDefault)))
	hash := fnv32(fmt.Sprintf("%s:%d", workerGUID, siteID))
	if portRange <= 0 || portRange > int64(^uint32(0)) {
		portRange = int64(rangeDefault)
	}
	if portRange <= 0 || portRange > int64(^uint32(0)) {
		portRange = 1
	}
	return base + (int64(hash) % portRange)
}

func fnv32(value string) uint32 {
	var hash uint32 = 2166136261
	for i := 0; i < len(value); i++ {
		hash ^= uint32(value[i])
		hash *= 16777619
	}
	return hash
}

// Cluster rollout promotes the staged worker image only after the new operators
// and schedulers are ready. Preserve the serving worker until that handoff.
func workerNeedsSigningMountUpgrade(snapshot map[string]any, desired string) bool {
	hidden, observed := snapshot["worker_signing_keys_hidden"].(bool)
	if clusterWorkerRoutesEnabled() {
		staged := os.Getenv("BOREALIS_STAGED_SITE_WORKER_IMAGE")
		return staged != "" && staged == desired && !hidden
	}
	return observed && !hidden
}

// A rolling release can change launch policy while a worker is serving a site.
// Only preserve an old-image Pod that is still Ready with its original placement.
func (m *goSchedulerManager) reconcileWorkerImage(ctx context.Context, snapshot map[string]any, desired string) (bool, error) {
	if schedulerSiteWorkerImageMatches(snapshot, desired) {
		return true, nil
	}
	if !clusterWorkerRoutesEnabled() {
		return false, nil
	}
	configured := cleanText(snapshot["configured_image"])
	if !borealisOperatorImmutableImageRefPattern.MatchString(configured) {
		return false, nil
	}
	// During handoff another updated scheduler can already launch the staged
	// image. Its exact reference was set by the same immutable release.
	if configured == os.Getenv("BOREALIS_STAGED_SITE_WORKER_IMAGE") {
		return true, nil
	}
	placement := schedulerWorkerPlacement(snapshot)
	attested, supported := snapshot["operator_launch_image"]
	launchImage := cleanText(attested)
	if !supported {
		// Older operators do not report the native launch annotation.
		launchImage = os.Getenv("BOREALIS_PREVIOUS_SITE_WORKER_IMAGE")
	}
	if configured != launchImage || placement == nil || !boolFromAny(snapshot["ready"]) || cleanText(snapshot["kubernetes_phase"]) != "Running" {
		return false, nil
	}
	var admitted bool
	err := m.store.db.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM engine.job_scheduler_worker_routes
		WHERE worker_guid=$1 AND site_id=$2 AND container_name=$3 AND status='active'
		AND metadata_json::jsonb->'worker_placement' =
			($4::jsonb || jsonb_build_object('route_generation', generation))
		AND generation > 0)`, placement["worker_guid"], placement["site_id"], placement["pod_name"], mustJSON(placement)).Scan(&admitted)
	return admitted, err
}

func schedulerSiteWorkerImageMatches(snapshot map[string]any, desiredImage string) bool {
	configured := cleanText(snapshot["configured_image"])
	if configured != "" {
		return configured == desiredImage
	}
	image := cleanText(snapshot["image"])
	return image != "" && image == desiredImage
}

func schedulerRouteFilesForWorkers(ctx context.Context, conn *sql.Tx, workerGUIDs []string) ([]string, error) {
	if len(workerGUIDs) == 0 {
		return nil, nil
	}
	rows, err := conn.QueryContext(ctx, `
		SELECT route_file_path
		  FROM engine.job_scheduler_worker_routes
		 WHERE status=$1
		   AND worker_guid = ANY($2)
	 ORDER BY worker_guid FOR UPDATE
	`, schedulerRouteStatusActive, pq.Array(workerGUIDs))
	if err != nil {
		return nil, err
	}
	return schedulerCollectRouteFilePaths(rows)
}

func schedulerRouteFilesForMissingWorkers(ctx context.Context, conn *sql.Tx, live []string) ([]string, error) {
	var rows *sql.Rows
	var err error
	if len(live) == 0 {
		rows, err = conn.QueryContext(ctx, `
			SELECT route_file_path
			  FROM engine.job_scheduler_worker_routes
			 WHERE status=$1
			   AND worker_guid IN (
			       SELECT worker_guid
			         FROM engine.job_scheduler_workers
			        WHERE site_id > 0
			          AND status IN ($2,$3,$4)
			   )
		 ORDER BY worker_guid FOR UPDATE
		`, schedulerRouteStatusActive, schedulerWorkerStatusStarting, schedulerWorkerStatusRunning, schedulerWorkerStatusIdle)
	} else {
		rows, err = conn.QueryContext(ctx, `
			SELECT route_file_path
			  FROM engine.job_scheduler_worker_routes
			 WHERE status=$1
			   AND worker_guid IN (
			       SELECT worker_guid
			         FROM engine.job_scheduler_workers
			        WHERE site_id > 0
			          AND status IN ($2,$3,$4)
			          AND NOT (worker_guid = ANY($5))
			   )
		 ORDER BY worker_guid FOR UPDATE
		`, schedulerRouteStatusActive, schedulerWorkerStatusStarting, schedulerWorkerStatusRunning, schedulerWorkerStatusIdle, pq.Array(live))
	}
	if err != nil {
		return nil, err
	}
	return schedulerCollectRouteFilePaths(rows)
}

func schedulerRouteFilesForStaleWorkers(ctx context.Context, conn *sql.Tx, staleBefore int64) ([]string, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT route_file_path
		  FROM engine.job_scheduler_worker_routes
		 WHERE status=$1
		   AND worker_guid IN (
		       SELECT worker_guid
		         FROM engine.job_scheduler_workers
		        WHERE site_id > 0
		          AND status IN ($2,$3,$4)
		          AND last_seen_at < $5
		   )
	 ORDER BY worker_guid FOR UPDATE
	`, schedulerRouteStatusActive, schedulerWorkerStatusStarting, schedulerWorkerStatusRunning, schedulerWorkerStatusIdle, staleBefore)
	if err != nil {
		return nil, err
	}
	return schedulerCollectRouteFilePaths(rows)
}

func schedulerRouteFilesForTerminalRoutes(ctx context.Context, conn *sql.Conn, cutoff int64) ([]string, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT route_file_path
		  FROM engine.job_scheduler_worker_routes
		 WHERE status IN ($1,$2)
		   AND COALESCE(retired_at, updated_at, created_at) < $3
	`, schedulerRouteStatusRetired, schedulerRouteStatusLost, cutoff)
	if err != nil {
		return nil, err
	}
	return schedulerCollectRouteFilePaths(rows)
}

func (m *goSchedulerManager) pruneOrphanSiteWorkerRouteFiles(ctx context.Context) error {
	conn, err := m.store.db.Conn(ctx)
	if err != nil {
		return errors.Join(errOperatorStoreDown, err)
	}
	rows, err := conn.QueryContext(ctx, `
		SELECT route_file_path
		  FROM engine.job_scheduler_worker_routes
		 WHERE status=$1
	`, schedulerRouteStatusActive)
	if err != nil {
		conn.Close()
		return err
	}
	activeFiles, err := schedulerCollectRouteFilePaths(rows)
	if err != nil {
		conn.Close()
		return err
	}
	if err := conn.Close(); err != nil {
		return err
	}
	schedulerRemoveOrphanRouteFiles(activeFiles)
	return nil
}

func schedulerCollectRouteFilePaths(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	paths := []string{}
	for rows.Next() {
		var path sql.NullString
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		if path.Valid {
			paths = append(paths, path.String)
		}
	}
	return paths, rows.Err()
}

func schedulerRemoveRouteFiles(paths []string) {
	seen := map[string]struct{}{}
	for _, rawPath := range paths {
		path := strings.TrimSpace(rawPath)
		if path == "" {
			continue
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		if !strings.HasPrefix(filepath.Base(path), "site-worker-") {
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("failed to remove retired site-worker route file %s: %v", path, err)
		}
	}
}

func schedulerRemoveOrphanRouteFiles(activePaths []string) {
	routeDir := schedulerRouteDirectory()
	active := map[string]struct{}{}
	for _, rawPath := range activePaths {
		path := strings.TrimSpace(rawPath)
		if path == "" {
			continue
		}
		active[filepath.Clean(path)] = struct{}{}
	}
	matches, err := filepath.Glob(filepath.Join(routeDir, "site-worker-*.yml"))
	if err != nil {
		return
	}
	remove := []string{}
	for _, path := range matches {
		cleaned := filepath.Clean(path)
		if _, ok := active[cleaned]; ok {
			continue
		}
		remove = append(remove, cleaned)
	}
	schedulerRemoveRouteFiles(remove)
}

func schedulerK3sSiteWorkerGUID(siteID int64) string {
	if siteID <= 0 {
		return ""
	}
	digest := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", schedulerK3sWorkerGUIDNamespace, siteID)))
	raw := digest[:16]
	raw[6] = (raw[6] & 0x0f) | 0x50
	raw[8] = (raw[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16])
}

func envListLookup(values []any) map[string]string {
	out := map[string]string{}
	for _, raw := range values {
		text := cleanText(raw)
		if key, value, ok := strings.Cut(text, "="); ok {
			out[key] = value
		}
	}
	return out
}

func parseDockerComposePS(raw []byte) []map[string]any {
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return nil
	}
	var list []map[string]any
	if err := json.Unmarshal([]byte(text), &list); err == nil {
		return list
	}
	var single map[string]any
	if err := json.Unmarshal([]byte(text), &single); err == nil {
		return []map[string]any{single}
	}
	out := []map[string]any{}
	for _, line := range strings.Split(text, "\n") {
		var row map[string]any
		if err := json.Unmarshal([]byte(line), &row); err == nil && row != nil {
			out = append(out, row)
		}
	}
	return out
}

func randomShortID() string {
	id := randomUUID()
	if len(id) >= 8 {
		return strings.ReplaceAll(id[:8], "-", "")
	}
	return strconv.FormatInt(time.Now().UnixNano(), 16)
}

func randomUUID() string {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16])
}

func shellJoin(values []string) string {
	parts := make([]string, 0, len(values))
	for _, value := range values {
		parts = append(parts, shellQuote(value))
	}
	return strings.Join(parts, " ")
}

func nestedMap(value map[string]any, key string) map[string]any {
	if value == nil {
		return map[string]any{}
	}
	return mapStringAny(value[key])
}

func coerceInt64Ptr(value any) *int64 {
	if value == nil {
		return nil
	}
	parsed := coerceInt64(value)
	return &parsed
}
