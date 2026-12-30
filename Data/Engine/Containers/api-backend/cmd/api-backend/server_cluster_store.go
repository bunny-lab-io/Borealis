package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

func (s *postgresOperatorStore) ensureClusterSchema(ctx context.Context) error {
	if s == nil || s.db == nil {
		return errClusterUnavailable
	}
	s.clusterSchemaMu.Lock()
	defer s.clusterSchemaMu.Unlock()
	if s.clusterSchemaOK {
		return nil
	}
	statements := []string{
		`CREATE SCHEMA IF NOT EXISTS engine`,
		`CREATE TABLE IF NOT EXISTS engine.cluster_state (
			id BIGINT PRIMARY KEY,
			cluster_id TEXT UNIQUE NOT NULL,
			enabled BIGINT NOT NULL DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'Standalone',
			active_size BIGINT NOT NULL DEFAULT 1,
			desired_size BIGINT NOT NULL DEFAULT 1,
			control_plane_vip TEXT,
			edge_vip TEXT,
			baseline_release TEXT,
			baseline_sha TEXT,
			hmr_state TEXT NOT NULL DEFAULT 'inactive',
			hmr_node_id TEXT,
			active_operation_id TEXT,
			config_json TEXT NOT NULL DEFAULT '{}',
			created_at BIGINT NOT NULL,
			updated_at BIGINT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS engine.cluster_nodes (
			id TEXT PRIMARY KEY,
			node_name TEXT UNIQUE NOT NULL,
			hostname TEXT NOT NULL,
			management_ip TEXT NOT NULL,
			architecture TEXT NOT NULL,
			os_version TEXT NOT NULL,
			membership_state TEXT NOT NULL DEFAULT 'Pending Quorum',
			application_state TEXT NOT NULL DEFAULT 'standby',
			release_tag TEXT,
			release_sha TEXT,
			drain_reason TEXT,
			roles_json TEXT NOT NULL DEFAULT '{}',
			probe_health_json TEXT NOT NULL DEFAULT '{}',
			last_seen_at BIGINT,
			created_at BIGINT NOT NULL,
			updated_at BIGINT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_cluster_nodes_membership ON engine.cluster_nodes(membership_state, node_name)`,
		`CREATE TABLE IF NOT EXISTS engine.cluster_invitations (
			id TEXT PRIMARY KEY,
			cluster_id TEXT NOT NULL,
			node_name TEXT NOT NULL,
			token_hash TEXT UNIQUE NOT NULL,
			created_by TEXT NOT NULL,
			expires_at BIGINT NOT NULL,
			consumed_at BIGINT,
			created_at BIGINT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_cluster_invitations_expiry ON engine.cluster_invitations(expires_at, consumed_at)`,
		`CREATE TABLE IF NOT EXISTS engine.cluster_admissions (
			id TEXT PRIMARY KEY,
			invitation_id TEXT UNIQUE NOT NULL,
			cluster_id TEXT NOT NULL,
			node_name TEXT NOT NULL,
			hostname TEXT NOT NULL,
			management_ip TEXT NOT NULL,
			architecture TEXT NOT NULL,
			os_version TEXT NOT NULL,
			state TEXT NOT NULL DEFAULT 'Pending Quorum',
			approved_by TEXT,
			approved_at BIGINT,
			created_at BIGINT NOT NULL,
			updated_at BIGINT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_cluster_admissions_state ON engine.cluster_admissions(state, created_at)`,
		`CREATE TABLE IF NOT EXISTS engine.cluster_operations (
			id TEXT PRIMARY KEY,
			kind TEXT NOT NULL,
			state TEXT NOT NULL,
			current_step TEXT NOT NULL,
			target_node_id TEXT,
			target_release TEXT,
			target_sha TEXT,
			requested_by TEXT NOT NULL,
			payload_json TEXT NOT NULL DEFAULT '{}',
			error_text TEXT,
			attempt BIGINT NOT NULL DEFAULT 1,
			created_at BIGINT NOT NULL,
			started_at BIGINT,
			finished_at BIGINT,
			updated_at BIGINT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_cluster_operations_state ON engine.cluster_operations(state, created_at)`,
		`CREATE TABLE IF NOT EXISTS engine.cluster_operation_events (
			id BIGSERIAL PRIMARY KEY,
			operation_id TEXT,
			admission_id TEXT,
			cluster_id TEXT,
			event_type TEXT NOT NULL,
			state TEXT NOT NULL,
			message TEXT NOT NULL,
			details_json TEXT NOT NULL DEFAULT '{}',
			created_at BIGINT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_cluster_operation_events_operation ON engine.cluster_operation_events(operation_id, id)`,
		`CREATE TABLE IF NOT EXISTS engine.cluster_audit_events (
			id BIGSERIAL PRIMARY KEY,
			actor TEXT NOT NULL,
			action TEXT NOT NULL,
			target_id TEXT,
			result TEXT NOT NULL,
			details_json TEXT NOT NULL DEFAULT '{}',
			created_at BIGINT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_cluster_audit_events_created ON engine.cluster_audit_events(created_at)`,
		`CREATE TABLE IF NOT EXISTS engine.realtime_outbox (
			id BIGSERIAL PRIMARY KEY,
			event_name TEXT NOT NULL,
			payload_json TEXT NOT NULL,
			created_at BIGINT NOT NULL,
			published_at BIGINT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_realtime_outbox_pending ON engine.realtime_outbox(published_at, id)`,
		`CREATE TABLE IF NOT EXISTS engine.cluster_application_leases (
			name TEXT PRIMARY KEY,
			holder TEXT NOT NULL,
			expires_at BIGINT NOT NULL,
			updated_at BIGINT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS engine.cluster_schema_phases (
			release_sha TEXT NOT NULL,
			phase TEXT NOT NULL CHECK(phase IN ('expand','finalize')),
			completed_at BIGINT NOT NULL,
			PRIMARY KEY (release_sha, phase)
		)`,
	}
	statements = append(statements, clusterSSHSchemaStatements...)
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return errors.Join(errClusterUnavailable, err)
	}
	defer conn.Close()
	for _, statement := range statements {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	s.clusterSchemaOK = true
	return nil
}

func (s *postgresOperatorStore) clusterSnapshot(ctx context.Context) (map[string]any, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, errors.Join(errClusterUnavailable, err)
	}
	defer conn.Close()
	payload := map[string]any{
		"enabled": false, "status": "Standalone", "active_size": int64(1), "desired_size": int64(1),
		"hmr": map[string]any{"state": "inactive"}, "nodes": []map[string]any{}, "admissions": []map[string]any{}, "operations": []map[string]any{},
	}
	var clusterID, status, controlVIP, edgeVIP, baselineRelease, baselineSHA, hmrState, hmrNodeID, activeOperationID, configJSON string
	var enabled, activeSize, desiredSize, createdAt, updatedAt int64
	err = conn.QueryRowContext(ctx, `
		SELECT cluster_id, enabled, status, active_size, desired_size,
		       COALESCE(control_plane_vip,''), COALESCE(edge_vip,''),
		       COALESCE(baseline_release,''), COALESCE(baseline_sha,''),
		       hmr_state, COALESCE(hmr_node_id,''), COALESCE(active_operation_id,''),
		       config_json, created_at, updated_at
		  FROM engine.cluster_state WHERE id=1
	`).Scan(&clusterID, &enabled, &status, &activeSize, &desiredSize, &controlVIP, &edgeVIP, &baselineRelease, &baselineSHA, &hmrState, &hmrNodeID, &activeOperationID, &configJSON, &createdAt, &updatedAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err == nil {
		config := parseClusterJSON(configJSON)
		payload["cluster_id"] = clusterID
		payload["enabled"] = enabled != 0
		payload["status"] = status
		payload["active_size"] = activeSize
		payload["desired_size"] = desiredSize
		payload["cluster_vip"] = nilIfEmpty(firstText(controlVIP, edgeVIP))
		payload["control_plane_vip"] = nilIfEmpty(controlVIP)
		payload["edge_vip"] = nilIfEmpty(edgeVIP)
		payload["baseline_release"] = nilIfEmpty(baselineRelease)
		payload["baseline_sha"] = nilIfEmpty(baselineSHA)
		releaseChannel := cleanText(config["release_channel"])
		if releaseChannel != clusterReleaseChannel(baselineRelease) {
			releaseChannel = clusterReleaseChannel(baselineRelease)
		}
		payload["release_channel"] = nilIfEmpty(releaseChannel)
		lastStableRelease := cleanText(config["last_stable_release"])
		lastStableSHA := cleanText(config["last_stable_sha"])
		if releaseChannel == "stable" {
			lastStableRelease = baselineRelease
			lastStableSHA = baselineSHA
		} else if clusterReleaseChannel(lastStableRelease) != "stable" || !validClusterBaselineRelease(lastStableRelease, lastStableSHA) {
			lastStableRelease = ""
			lastStableSHA = ""
		}
		payload["last_stable_release"] = nilIfEmpty(lastStableRelease)
		payload["last_stable_sha"] = nilIfEmpty(lastStableSHA)
		payload["qualification_schema_finalize_pending"] = coerceClusterBool(config["qualification_schema_finalize_pending"])
		payload["active_operation_id"] = nilIfEmpty(activeOperationID)
		payload["hmr"] = map[string]any{"state": hmrState, "node_id": nilIfEmpty(hmrNodeID)}
		payload["config"] = config
		payload["database"] = mapStringAny(config["database_runtime"])
		payload["created_at"] = createdAt
		payload["updated_at"] = updatedAt
	}
	nodes, err := queryClusterRows(ctx, conn, `
		SELECT id, node_name, hostname, management_ip, architecture, os_version,
		       membership_state, application_state, COALESCE(release_tag,''), COALESCE(release_sha,''),
		       COALESCE(drain_reason,''), roles_json, probe_health_json, COALESCE(last_seen_at,0), created_at, updated_at
		  FROM engine.cluster_nodes ORDER BY node_name
	`, func(rows *sql.Rows) (map[string]any, error) {
		var id, nodeName, hostname, managementIP, architecture, osVersion, membershipState, applicationState, releaseTag, releaseSHA, drainReason, rolesJSON, probesJSON string
		var lastSeenAt, rowCreatedAt, rowUpdatedAt int64
		if err := rows.Scan(&id, &nodeName, &hostname, &managementIP, &architecture, &osVersion, &membershipState, &applicationState, &releaseTag, &releaseSHA, &drainReason, &rolesJSON, &probesJSON, &lastSeenAt, &rowCreatedAt, &rowUpdatedAt); err != nil {
			return nil, err
		}
		return map[string]any{"id": id, "node_name": nodeName, "hostname": hostname, "management_ip": managementIP, "architecture": architecture, "os_version": osVersion, "membership_state": membershipState, "application_state": applicationState, "release_tag": nilIfEmpty(releaseTag), "release_sha": nilIfEmpty(releaseSHA), "drain_reason": nilIfEmpty(drainReason), "roles": parseClusterJSON(rolesJSON), "probe_health": parseClusterJSON(probesJSON), "last_seen_at": nilIfZero(lastSeenAt), "created_at": rowCreatedAt, "updated_at": rowUpdatedAt}, nil
	})
	if err != nil {
		return nil, err
	}
	payload["nodes"] = nodes
	admissions, err := queryClusterRows(ctx, conn, `
		SELECT id, node_name, hostname, management_ip, architecture, os_version, state, COALESCE(approved_by,''), COALESCE(approved_at,0), created_at, updated_at
		  FROM engine.cluster_admissions WHERE state IN ('Pending Quorum','Approved','Recovery Required') ORDER BY created_at
	`, func(rows *sql.Rows) (map[string]any, error) {
		var id, nodeName, hostname, managementIP, architecture, osVersion, state, approvedBy string
		var approvedAt, rowCreatedAt, rowUpdatedAt int64
		if err := rows.Scan(&id, &nodeName, &hostname, &managementIP, &architecture, &osVersion, &state, &approvedBy, &approvedAt, &rowCreatedAt, &rowUpdatedAt); err != nil {
			return nil, err
		}
		return map[string]any{"id": id, "node_name": nodeName, "hostname": hostname, "management_ip": managementIP, "architecture": architecture, "os_version": osVersion, "state": state, "approved_by": nilIfEmpty(approvedBy), "approved_at": nilIfZero(approvedAt), "created_at": rowCreatedAt, "updated_at": rowUpdatedAt}, nil
	})
	if err != nil {
		return nil, err
	}
	payload["admissions"] = admissions
	operations, err := queryClusterRows(ctx, conn, `
		SELECT id, kind, state, current_step, COALESCE(target_node_id,''), COALESCE(target_release,''), COALESCE(target_sha,''), requested_by,
		       payload_json, COALESCE(error_text,''), attempt, created_at, COALESCE(started_at,0), COALESCE(finished_at,0), updated_at
		  FROM engine.cluster_operations ORDER BY created_at DESC LIMIT 100
	`, func(rows *sql.Rows) (map[string]any, error) {
		var id, kind, state, step, targetNodeID, targetRelease, targetSHA, requestedBy, payloadJSON, errorText string
		var attempt, rowCreatedAt, startedAt, finishedAt, rowUpdatedAt int64
		if err := rows.Scan(&id, &kind, &state, &step, &targetNodeID, &targetRelease, &targetSHA, &requestedBy, &payloadJSON, &errorText, &attempt, &rowCreatedAt, &startedAt, &finishedAt, &rowUpdatedAt); err != nil {
			return nil, err
		}
		return map[string]any{"id": id, "kind": kind, "state": state, "current_step": step, "target_node_id": nilIfEmpty(targetNodeID), "target_release": nilIfEmpty(targetRelease), "target_sha": nilIfEmpty(targetSHA), "requested_by": requestedBy, "payload": parseClusterJSON(payloadJSON), "error": nilIfEmpty(errorText), "attempt": attempt, "created_at": rowCreatedAt, "started_at": nilIfZero(startedAt), "finished_at": nilIfZero(finishedAt), "updated_at": rowUpdatedAt}, nil
	})
	if err != nil {
		return nil, err
	}
	payload["operations"] = annotateSupersededClusterOperations(operations)
	payload["leaders"] = collectClusterLeaders(nodes)
	return payload, nil
}

func annotateSupersededClusterOperations(operations []map[string]any) []map[string]any {
	for _, operation := range operations {
		kind := cleanText(operation["kind"])
		state := cleanText(operation["state"])
		if !clusterOperationKindSupportsSupersession(kind) || (state != "failed" && !(kind == "membership_admit" && state == "cancelled")) {
			continue
		}
		failedAt := coerceInt64(operation["finished_at"])
		var supersedingID string
		var supersedingAt int64
		for _, candidate := range operations {
			candidateAt := coerceInt64(candidate["finished_at"])
			if cleanText(candidate["kind"]) == kind && cleanText(candidate["state"]) == "succeeded" && candidateAt > failedAt && candidateAt > supersedingAt {
				supersedingID = cleanText(candidate["id"])
				supersedingAt = candidateAt
			}
		}
		if supersedingID != "" {
			operation["superseded_by"] = supersedingID
		}
	}
	return operations
}

func clusterOperationKindSupportsSupersession(kind string) bool {
	return textInSet(kind, "cluster_enable", "membership_admit", "membership_scale")
}

func clusterMutationSupportsDatabaseRecovery(mutation clusterMutation) bool {
	switch mutation.Kind {
	case "hmr_exit", "postgres_emergency_failover":
		return true
	case "node_maintenance":
		return cleanText(mutation.Payload["action"]) == "exit"
	case "node_remove":
		emergency, _ := mutation.Payload["emergency"].(bool)
		return emergency
	default:
		return false
	}
}

func clusterMutationSupportsQuorumRecovery(mutation clusterMutation) bool {
	if mutation.Kind == "postgres_emergency_failover" {
		return true
	}
	if mutation.Kind == "node_remove" {
		emergency, _ := mutation.Payload["emergency"].(bool)
		return emergency
	}
	return mutation.Kind == "node_maintenance" && cleanText(mutation.Payload["action"]) == "exit"
}

func clusterDatabaseRuntimeRequiresRecovery(configJSON string) bool {
	database := mapStringAny(parseClusterJSON(configJSON)["database_runtime"])
	if len(database) == 0 {
		return false
	}
	fullyReady, fullyReadyObserved := database["fully_ready"].(bool)
	durabilityQuorum, durabilityObserved := database["durability_quorum"].(bool)
	return (fullyReadyObserved && !fullyReady) || (durabilityObserved && !durabilityQuorum)
}

func (s *postgresOperatorStore) clusterEvents(ctx context.Context, afterID int64) ([]map[string]any, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, errors.Join(errClusterUnavailable, err)
	}
	defer conn.Close()
	return queryClusterRows(ctx, conn, `
		SELECT id, COALESCE(operation_id,''), COALESCE(admission_id,''), COALESCE(cluster_id,''), event_type, state, message, details_json, created_at
		  FROM engine.cluster_operation_events WHERE id > $1 ORDER BY id LIMIT 500
	`, func(rows *sql.Rows) (map[string]any, error) {
		var id, createdAt int64
		var operationID, admissionID, clusterID, eventType, state, message, detailsJSON string
		if err := rows.Scan(&id, &operationID, &admissionID, &clusterID, &eventType, &state, &message, &detailsJSON, &createdAt); err != nil {
			return nil, err
		}
		return map[string]any{"id": id, "operation_id": nilIfEmpty(operationID), "admission_id": nilIfEmpty(admissionID), "cluster_id": nilIfEmpty(clusterID), "event_type": eventType, "state": state, "message": message, "details": parseClusterJSON(detailsJSON), "created_at": createdAt}, nil
	}, afterID)
}

func (s *postgresOperatorStore) createClusterOperation(ctx context.Context, actor string, mutation clusterMutation) (map[string]any, error) {
	if mutation.Kind == "hmr_start" {
		return nil, errClusterHMREntryDisabled
	}
	if mutation.Kind == "engine_update" {
		if d, ok := s.db.Driver().(protectedDriver); ok {
			if d.update == nil {
				return nil, errExpansionHeld
			}
			return d.update(ctx, actor, mutation)
		}
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, errors.Join(errClusterUnavailable, err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	queued, err := queueClusterOperation(ctx, tx, actor, mutation)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return queued, nil
}

// Automatic return uses the normal admission, audit and outbox transaction
// after locking and rechecking the exact incident that owns the drain.
func queueClusterOperation(ctx context.Context, tx *sql.Tx, actor string, mutation clusterMutation) (map[string]any, error) {
	var enabled int64
	var activeSize int64
	var activeOperationID string
	var clusterID string
	var clusterStatus, hmrState, hmrNodeID, baselineRelease, baselineSHA, configJSON string
	err := tx.QueryRowContext(ctx, `SELECT enabled, active_size, COALESCE(active_operation_id,''), cluster_id, status, hmr_state, COALESCE(hmr_node_id,''), COALESCE(baseline_release,''), COALESCE(baseline_sha,''), config_json FROM engine.cluster_state WHERE id=1 FOR UPDATE`).Scan(&enabled, &activeSize, &activeOperationID, &clusterID, &clusterStatus, &hmrState, &hmrNodeID, &baselineRelease, &baselineSHA, &configJSON)
	if errors.Is(err, sql.ErrNoRows) {
		if mutation.Kind != "cluster_enable" {
			return nil, fmt.Errorf("%w: cluster is not enabled", errClusterConflict)
		}
		clusterID = newClusterUUID()
		activeSize = 1
		clusterStatus = "Enabling"
		hmrState = "inactive"
		now := time.Now().UTC().Unix()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO engine.cluster_state(id, cluster_id, enabled, status, active_size, desired_size, hmr_state, config_json, created_at, updated_at)
			VALUES(1,$1,0,'Enabling',1,1,'inactive','{}',$2,$2)
		`, clusterID, now); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	} else if mutation.Kind == "cluster_enable" && enabled != 0 {
		return nil, fmt.Errorf("%w: cluster is already enabled", errClusterConflict)
	} else if mutation.Kind != "cluster_enable" && enabled == 0 {
		return nil, fmt.Errorf("%w: cluster is not enabled", errClusterConflict)
	}
	operationID := newClusterUUID()
	heldRepair := ""
	if activeOperationID != "" {
		var activeState string
		if err := tx.QueryRowContext(ctx, `SELECT state FROM engine.cluster_operations WHERE id=$1`, activeOperationID).Scan(&activeState); err == nil && textInSet(activeState, "queued", "running", "waiting") {
			if activeState != "running" || !confirmedSingleEmergencyRemoval(mutation) {
				return nil, fmt.Errorf("%w: operation %s is %s", errClusterConflict, activeOperationID, activeState)
			}
			heldRepair = activeOperationID
		}
	}
	if confirmedSingleEmergencyRemoval(mutation) {
		if err := fencePoweredOffRepair(ctx, tx, heldRepair, operationID, mutation.TargetNodeID, actor); err != nil {
			return nil, err
		}
	}
	if mutation.Kind != "cluster_enable" {
		var drainedApplications int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM engine.cluster_nodes WHERE membership_state='Active' AND application_state<>'active'`).Scan(&drainedApplications); err != nil {
			return nil, err
		}
		if drainedApplications != 0 && !clusterMutationSupportsDatabaseRecovery(mutation) {
			return nil, fmt.Errorf("%w: %s is blocked until drained application node recovers", errClusterConflict, mutation.Kind)
		}
	}
	if mutation.Kind != "hmr_exit" && mutation.Kind != "cluster_enable" && hmrState != "inactive" {
		return nil, fmt.Errorf("%w: %s is blocked while HMR state is %s", errClusterConflict, mutation.Kind, hmrState)
	}
	if (clusterStatus == "Degraded Database" || clusterDatabaseRuntimeRequiresRecovery(configJSON)) && !clusterMutationSupportsDatabaseRecovery(mutation) {
		return nil, fmt.Errorf("%w: %s is blocked until PostgreSQL instances recover", errClusterConflict, mutation.Kind)
	}
	// Failed HMR entry/exit records retain the pinned restoration target. Permit
	// that recovery request; controller membership and health gates still apply.
	failedHMRRecovery := mutation.Kind == "hmr_exit" && hmrState == "restore_failed"
	if clusterStatus == "Degraded Quorum" && !clusterMutationSupportsQuorumRecovery(mutation) && !failedHMRRecovery {
		return nil, fmt.Errorf("%w: %s is blocked until three-node membership is restored", errClusterConflict, mutation.Kind)
	}
	if mutation.Kind == "hmr_exit" {
		if hmrState != "active" && hmrState != "restore_failed" {
			return nil, fmt.Errorf("%w: HMR is not active", errClusterConflict)
		}
		mutation.TargetNodeID = hmrNodeID
		mutation.TargetRelease = baselineRelease
		mutation.TargetSHA = baselineSHA
		mutation.Payload["baseline_release"] = baselineRelease
		mutation.Payload["baseline_sha"] = baselineSHA
	}
	if mutation.Kind == "node_maintenance" {
		action := cleanText(mutation.Payload["action"])
		var membershipState, applicationState string
		if err := tx.QueryRowContext(ctx, `SELECT membership_state,application_state FROM engine.cluster_nodes WHERE id=$1`, mutation.TargetNodeID).Scan(&membershipState, &applicationState); errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: maintenance target node does not exist", errClusterNotFound)
		} else if err != nil {
			return nil, err
		}
		if membershipState != "Active" {
			return nil, fmt.Errorf("%w: maintenance target node is not active", errClusterConflict)
		}
		if action == "enter" {
			if applicationState != "active" {
				return nil, fmt.Errorf("%w: maintenance target is already drained", errClusterConflict)
			}
			var otherDrained int64
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM engine.cluster_nodes WHERE membership_state='Active' AND id<>$1 AND application_state<>'active'`, mutation.TargetNodeID).Scan(&otherDrained); err != nil {
				return nil, err
			}
			if otherDrained != 0 {
				return nil, fmt.Errorf("%w: restore existing drained node before entering maintenance on another node", errClusterConflict)
			}
		} else if applicationState != "drained" {
			return nil, fmt.Errorf("%w: maintenance exit requires drained target", errClusterConflict)
		}
	}
	if mutation.Kind == "membership_scale" {
		desiredSize := coerceInt64(mutation.Payload["desired_size"])
		if err := validateCurrentReleaseClusterExpansion(activeSize, desiredSize); err != nil {
			return nil, fmt.Errorf("%w: %v", errClusterConflict, err)
		}
		if clusterStatus != "Healthy" && clusterStatus != "Pending Quorum" {
			return nil, fmt.Errorf("%w: membership expansion requires healthy quorum", errClusterConflict)
		}
	}
	if mutation.Kind == "node_remove" {
		emergency, _ := mutation.Payload["emergency"].(bool)
		ids := clusterRemovalNodeIDs(mutation.TargetNodeID, mutation.Payload)
		if emergency {
			if len(ids) != 1 || cleanText(mutation.Payload["fencing_confirmation"]) != "TARGET IS POWERED OFF" {
				return nil, fmt.Errorf("%w: emergency removal requires one externally fenced node", errClusterConflict)
			}
			if !currentReleaseClusterRemovalSupported(activeSize) {
				return nil, fmt.Errorf("%w: emergency removal requires three recorded active nodes in current release", errClusterConflict)
			}
		} else {
			if len(ids) != 2 || ids[0] == ids[1] || !currentReleaseClusterRemovalSupported(activeSize) {
				return nil, fmt.Errorf("%w: safe removal requires distinct pair from three-node cluster in current release", errClusterConflict)
			}
			if clusterStatus != "Healthy" {
				return nil, fmt.Errorf("%w: safe paired removal requires Healthy cluster", errClusterConflict)
			}
		}
		var recordedActive int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM engine.cluster_nodes WHERE membership_state='Active'`).Scan(&recordedActive); err != nil {
			return nil, err
		}
		if recordedActive != activeSize {
			return nil, fmt.Errorf("%w: recorded active membership does not match cluster state", errClusterConflict)
		}
		for _, id := range ids {
			var count int64
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM engine.cluster_nodes WHERE id=$1 AND membership_state='Active'`, id).Scan(&count); err != nil {
				return nil, err
			}
			if count != 1 {
				return nil, fmt.Errorf("%w: removal target %s is not active", errClusterNotFound, id)
			}
		}
		mutation.Payload["removal_node_ids"] = ids
		mutation.Payload["target_size"] = activeSize - int64(len(ids))
	}
	if mutation.Kind == "k3s_update" {
		if configured := cleanText(parseClusterJSON(configJSON)["k3s_version"]); !clusterK3sRE.MatchString(configured) || configured != cleanText(mutation.Payload["source_k3s_version"]) {
			return nil, fmt.Errorf("%w: source K3s version changed before operation was queued", errClusterConflict)
		}
		if clusterStatus != "Healthy" || (activeSize != 1 && activeSize != 3) {
			return nil, fmt.Errorf("%w: K3s update requires healthy supported membership", errClusterConflict)
		}
		if err := validateK3sUpgradePath(cleanText(mutation.Payload["source_k3s_version"]), mutation.TargetRelease); err != nil {
			return nil, fmt.Errorf("%w: %v", errClusterConflict, err)
		}
		if !borealisOperatorImmutableImageRefPattern.MatchString(cleanText(mutation.Payload["upgrade_image"])) {
			return nil, fmt.Errorf("%w: K3s upgrade image is not content-addressed", errClusterConflict)
		}
		var healthyCount int64
		rows, queryErr := tx.QueryContext(ctx, `SELECT probe_health_json FROM engine.cluster_nodes WHERE membership_state='Active'`)
		if queryErr != nil {
			return nil, queryErr
		}
		for rows.Next() {
			var probesJSON string
			if err := rows.Scan(&probesJSON); err != nil {
				rows.Close()
				return nil, err
			}
			if clusterProbeSetHealthy(parseClusterJSON(probesJSON)) {
				healthyCount++
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if healthyCount != activeSize {
			return nil, fmt.Errorf("%w: every K3s server must pass Engine probes before upgrade", errClusterConflict)
		}
	}
	if mutation.Kind == "engine_update" {
		if err := validateClusterEngineUpdateIdentity(mutation.TargetRelease, mutation.TargetSHA, mutation.Payload); err != nil {
			return nil, fmt.Errorf("%w: %v", errClusterConflict, err)
		}
		if cleanText(parseClusterJSON(configJSON)["k3s_version"]) != cleanText(mutation.Payload["source_k3s_version"]) {
			return nil, fmt.Errorf("%w: source K3s version changed before operation was queued", errClusterConflict)
		}
		compatibility := clusterCompatibilityMap(mutation.Payload["compatibility"])
		releaseChannel := firstText(cleanText(mutation.Payload["release_channel"]), clusterReleaseChannel(mutation.TargetRelease))
		if releaseChannel != clusterReleaseChannel(mutation.TargetRelease) || !textInSet(releaseChannel, "stable", "qualification", "development") {
			return nil, fmt.Errorf("%w: Engine update release channel does not match target tag", errClusterConflict)
		}
		if releaseChannel == "development" {
			floor := clusterReleaseBase(baselineRelease)
			if floor == "" {
				floor = cleanText(parseClusterJSON(configJSON)["development_version_floor"])
			}
			if floor == "" || cleanText(mutation.Payload["development_version_floor"]) != floor || cleanText(mutation.Payload["source_release"]) != baselineRelease || cleanText(mutation.Payload["source_sha"]) != baselineSHA {
				return nil, fmt.Errorf("%w: development baseline changed", errClusterConflict)
			}
		}
		if clusterSnapshotReleaseRE.MatchString(baselineRelease) && cleanText(mutation.Payload["scope"]) != "all" {
			return nil, fmt.Errorf("%w: leaving development requires a whole-cluster update", errClusterConflict)
		}
		mutation.Payload["release_channel"] = releaseChannel
		if sourceRelease := cleanText(mutation.Payload["source_release"]); sourceRelease != "" && sourceRelease != baselineRelease {
			return nil, fmt.Errorf("%w: Engine update source release changed before operation was queued", errClusterConflict)
		}
		if sourceSHA := cleanText(mutation.Payload["source_sha"]); sourceSHA != "" && sourceSHA != baselineSHA {
			return nil, fmt.Errorf("%w: Engine update source SHA changed before operation was queued", errClusterConflict)
		}
		if releaseChannel == "qualification" && cleanText(mutation.Payload["scope"]) != "all" {
			return nil, fmt.Errorf("%w: qualification release must update whole cluster", errClusterConflict)
		}
		if clusterReleaseChannel(baselineRelease) == "qualification" && releaseChannel == "stable" && cleanText(mutation.Payload["scope"]) != "all" {
			return nil, fmt.Errorf("%w: stable promotion from qualification must update whole cluster", errClusterConflict)
		}
		if releaseChannel == "stable" && coerceClusterBool(parseClusterJSON(configJSON)["qualification_schema_finalize_pending"]) && cleanText(compatibility["database_migration"]) != "expand-contract" {
			return nil, fmt.Errorf("%w: stable promotion must complete pending expand-contract schema migration", errClusterConflict)
		}
		if activeSize > 1 && (!textInSet(cleanText(compatibility["database_migration"]), "none", "expand-contract") || coerceInt64(compatibility["maximum_version_skew_releases"]) < 1) {
			return nil, fmt.Errorf("%w: release does not permit safe mixed-version rolling update", errClusterConflict)
		}
		if cleanText(mutation.Payload["scope"]) == "node" {
			var count int64
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM engine.cluster_nodes WHERE id=$1 AND membership_state='Active'`, mutation.TargetNodeID).Scan(&count); err != nil || count != 1 {
				return nil, fmt.Errorf("%w: selected update node is not active", errClusterNotFound)
			}
		}
		rows, queryErr := tx.QueryContext(ctx, `SELECT COALESCE(release_tag,''),probe_health_json FROM engine.cluster_nodes WHERE membership_state='Active'`)
		if queryErr != nil {
			return nil, queryErr
		}
		healthyCount := int64(0)
		for rows.Next() {
			var releaseTag, probesJSON string
			if scanErr := rows.Scan(&releaseTag, &probesJSON); scanErr != nil {
				rows.Close()
				return nil, scanErr
			}
			if baselineRelease != "" && releaseTag != baselineRelease && releaseTag != mutation.TargetRelease {
				rows.Close()
				return nil, fmt.Errorf("%w: active node version is outside permitted rolling window", errClusterConflict)
			}
			if clusterProbeSetHealthy(parseClusterJSON(probesJSON)) {
				healthyCount++
			}
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			rows.Close()
			return nil, rowsErr
		}
		if rowsErr := rows.Close(); rowsErr != nil {
			return nil, rowsErr
		}
		minimumHealthy := activeSize
		if activeSize > 1 {
			minimumHealthy = activeSize - 1
		}
		if (clusterStatus != "Healthy" && clusterStatus != "Mixed Version") || healthyCount < minimumHealthy {
			return nil, fmt.Errorf("%w: rolling update requires healthy quorum and spare application capacity", errClusterConflict)
		}
	}
	if mutation.Kind == "engine_update" || mutation.Kind == "k3s_update" {
		rows, queryErr := tx.QueryContext(ctx, `SELECT id,node_name,roles_json FROM engine.cluster_nodes WHERE membership_state='Active' ORDER BY node_name`)
		if queryErr != nil {
			return nil, queryErr
		}
		nodes := make([]clusterControllerNode, 0, 3)
		for rows.Next() {
			var node clusterControllerNode
			var rolesJSON string
			if scanErr := rows.Scan(&node.ID, &node.Name, &rolesJSON); scanErr != nil {
				rows.Close()
				return nil, scanErr
			}
			node.Roles = parseClusterJSON(rolesJSON)
			nodes = append(nodes, node)
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			rows.Close()
			return nil, rowsErr
		}
		if rowsErr := rows.Close(); rowsErr != nil {
			return nil, rowsErr
		}
		ordered, orderErr := clusterUpdateNodes(clusterControllerOperation{TargetNodeID: mutation.TargetNodeID, Payload: mutation.Payload}, nodes)
		if orderErr != nil {
			return nil, fmt.Errorf("%w: %v", errClusterConflict, orderErr)
		}
		pinnedOrder := make([]string, 0, len(ordered))
		for _, node := range ordered {
			pinnedOrder = append(pinnedOrder, node.ID)
		}
		mutation.Payload["update_node_ids"] = pinnedOrder
	}
	if mutation.Kind == "node_maintenance" || mutation.Kind == "node_remove" {
		delete(mutation.Payload, poweredOffRepairKey)
		if err := bindPoweredOffRepair(ctx, tx, mutation, false); err != nil {
			return nil, err
		}
		delete(mutation.Payload, "supersedes_automatic_incident")
		// This historical identifier only links terminal bookkeeping. Failure
		// must still invalidate active admission and recovery authority.
		delete(mutation.Payload, "removed_admission_id")
		if confirmedSingleEmergencyRemoval(mutation) {
			if id := cleanText(parseClusterJSON(configJSON)["current_admission_operation_id"]); vipScopeUUID(id) {
				mutation.Payload["removed_admission_id"] = id
			}
		}
		target := ""
		if mutation.Kind == "node_maintenance" && cleanText(mutation.Payload["action"]) == "exit" {
			target = mutation.TargetNodeID
		} else if mutation.Kind == "node_remove" {
			ids := clusterRemovalNodeIDs(mutation.TargetNodeID, mutation.Payload)
			if len(ids) == 1 {
				target = ids[0]
			}
		}
		if target != "" {
			var reason string
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(drain_reason,'') FROM engine.cluster_nodes WHERE id=$1 AND membership_state='Active'`, target).Scan(&reason); err != nil {
				return nil, err
			}
			if id, ok := strings.CutPrefix(reason, "automatic_recovery:"); ok && vipScopeUUID(id) {
				mutation.Payload["supersedes_automatic_incident"] = id
			}
		}
	}
	now := time.Now().UTC().Unix()
	payloadJSON := marshalClusterJSON(mutation.Payload)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO engine.cluster_operations(id, kind, state, current_step, target_node_id, target_release, target_sha, requested_by, payload_json, created_at, updated_at)
		VALUES($1,$2,'queued','preflight',$3,$4,$5,$6,$7,$8,$8)
	`, operationID, mutation.Kind, nullClusterString(mutation.TargetNodeID), nullClusterString(mutation.TargetRelease), nullClusterString(mutation.TargetSHA), actor, payloadJSON, now); err != nil {
		return nil, err
	}
	if mutation.Kind == "cluster_enable" {
		clusterVIP := cleanText(mutation.Payload["cluster_vip"])
		if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_state SET status='Enabling', control_plane_vip=$1, edge_vip=$1, active_operation_id=$2, updated_at=$3 WHERE id=1`, clusterVIP, operationID, now); err != nil {
			return nil, err
		}
	} else if mutation.Kind == "hmr_start" {
		if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_state SET active_operation_id=$1,hmr_state='activating',hmr_node_id=$2,status='HMR Transition',updated_at=$3 WHERE id=1`, operationID, mutation.TargetNodeID, now); err != nil {
			return nil, err
		}
	} else if mutation.Kind == "hmr_exit" {
		if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_state SET active_operation_id=$1,hmr_state='restoring',status='HMR Transition',updated_at=$2 WHERE id=1`, operationID, now); err != nil {
			return nil, err
		}
	} else if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_state SET active_operation_id=$1, updated_at=$2 WHERE id=1`, operationID, now); err != nil {
		return nil, err
	}
	if err := insertClusterEvent(ctx, tx, operationID, "", clusterID, "operation_queued", "queued", "Cluster operation queued.", mutation.Payload, now); err != nil {
		return nil, err
	}
	if err := insertClusterAudit(ctx, tx, actor, mutation.Kind, firstText(mutation.TargetNodeID, clusterID), "queued", mutation.Payload, now); err != nil {
		return nil, err
	}
	if err := insertClusterOutbox(ctx, tx, "cluster_operation_changed", map[string]any{"operation_id": operationID, "kind": mutation.Kind, "state": "queued"}, now); err != nil {
		return nil, err
	}
	return map[string]any{"operation_id": operationID, "kind": mutation.Kind, "state": "queued", "current_step": "preflight", "target_node_id": nilIfEmpty(mutation.TargetNodeID), "target_release": nilIfEmpty(mutation.TargetRelease), "target_sha": nilIfEmpty(mutation.TargetSHA)}, nil
}

func validateCurrentReleaseClusterExpansion(activeSize, desiredSize int64) error {
	if activeSize != 1 || desiredSize != 3 {
		return errors.New("current release supports only one-to-three membership expansion; odd membership changes beyond three nodes are future roadmap work")
	}
	return nil
}

func currentReleaseClusterRemovalSupported(activeSize int64) bool {
	return activeSize == 3
}

func currentReleaseAdmissionBatchSize(activeSize, desiredSize int64, status string) (int, error) {
	switch {
	case activeSize == 1 && (desiredSize == 1 || desiredSize == 3):
		return 2, nil
	case activeSize == 2 && desiredSize == 3 && status == "Degraded Quorum":
		return 1, nil
	default:
		return 0, errors.New("current release admits either a pair for one-to-three expansion or one replacement into a degraded two-of-three cluster")
	}
}

func clusterProbeSetHealthy(probes map[string]any) bool {
	for _, key := range []string{"startup", "readiness", "liveness", "direct_endpoint", "service", "database", "scheduler", "agent_path", "wireguard"} {
		if !textInSet(strings.ToLower(cleanText(probes[key])), "passed", "healthy") {
			return false
		}
	}
	return true
}

func clusterCompatibilityMap(value any) map[string]any {
	switch typed := value.(type) {
	case clusterReleaseManifest:
		return map[string]any{
			"required_k3s_baseline":         typed.RequiredK3sBaseline,
			"allowed_release_channels":      typed.AllowedReleaseChannels,
			"database_migration":            typed.DatabaseMigration,
			"maximum_version_skew_releases": typed.MaximumVersionSkewReleases,
		}
	case *clusterReleaseManifest:
		if typed != nil {
			return clusterCompatibilityMap(*typed)
		}
	}
	return mapStringAny(value)
}

func (s *postgresOperatorStore) createClusterInvitation(ctx context.Context, actor string, invitation map[string]any) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return errors.Join(errClusterUnavailable, err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var enabled, activeSize, desiredSize int64
	var clusterID, clusterStatus string
	if err := tx.QueryRowContext(ctx, `SELECT enabled,active_size,desired_size,cluster_id,status FROM engine.cluster_state WHERE id=1 FOR UPDATE`).Scan(&enabled, &activeSize, &desiredSize, &clusterID, &clusterStatus); errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: cluster is not enabled", errClusterConflict)
	} else if err != nil {
		return err
	}
	if enabled != 1 || clusterID != cleanText(invitation["cluster_id"]) {
		return fmt.Errorf("%w: node invitation does not match enabled cluster", errClusterConflict)
	}
	if err := reconcileClusterAdmissionsTx(ctx, tx, time.Now().Unix()); err != nil {
		return err
	}
	var reservedID string
	var reservedCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MIN(id),'') FROM engine.cluster_admissions
		WHERE cluster_id=$1 AND LOWER(node_name)=LOWER($2) AND state IN ('Approved','Recovery Required')`, clusterID, cleanText(invitation["node_name"])).Scan(&reservedCount, &reservedID); err != nil {
		return err
	}
	if reservedCount > 1 {
		return fmt.Errorf("%w: multiple retained admissions require operator recovery", errClusterConflict)
	}
	if _, err := currentReleaseAdmissionBatchSize(activeSize, desiredSize, clusterStatus); err != nil {
		return fmt.Errorf("%w: %v", errClusterConflict, err)
	}
	now := time.Now().UTC().Unix()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO engine.cluster_invitations(id, cluster_id, node_name, token_hash, created_by, expires_at, created_at)
		VALUES($1,$2,$3,$4,$5,$6,$7)
	`, cleanText(invitation["id"]), clusterID, cleanText(invitation["node_name"]), cleanText(invitation["token_hash"]), actor, coerceInt64(invitation["expires_at"]), now); err != nil {
		return err
	}
	if reservedID != "" {
		// Rotate only the bearer binding. Original target metadata, approval and
		// operation identity remain reserved even if the old client partly joined.
		if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_invitations SET consumed_at=$1 WHERE id=$2`, now, cleanText(invitation["id"])); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_admissions SET invitation_id=$1,updated_at=$2 WHERE id=$3`, cleanText(invitation["id"]), now, reservedID); err != nil {
			return err
		}
		if err := insertClusterEvent(ctx, tx, "", reservedID, clusterID, "admission_authorization_renewed", "retained", "Admin renewed original target authorization; previous invitation revoked and membership capacity retained.", nil, now); err != nil {
			return err
		}
		if err := insertClusterAudit(ctx, tx, actor, "admission_authorization_renew", reservedID, "retained", nil, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *postgresOperatorStore) consumeClusterInvitation(ctx context.Context, admission map[string]any) (map[string]any, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, errors.Join(errClusterUnavailable, err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := time.Now().UTC().Unix()
	var enabled, activeSize, desiredSize int64
	var clusterStatus, activeOperationID, currentClusterID string
	if err := tx.QueryRowContext(ctx, `SELECT enabled,active_size,desired_size,status,COALESCE(active_operation_id,''),cluster_id FROM engine.cluster_state WHERE id=1 FOR UPDATE`).Scan(&enabled, &activeSize, &desiredSize, &clusterStatus, &activeOperationID, &currentClusterID); err != nil {
		return nil, err
	}
	var invitationNodeName, invitationClusterID string
	var expiresAt, invitationCreatedAt int64
	var consumedAt sql.NullInt64
	err = tx.QueryRowContext(ctx, `
		SELECT node_name, cluster_id, expires_at, consumed_at, created_at
		  FROM engine.cluster_invitations
		 WHERE id=$1 AND token_hash=$2 FOR UPDATE
	`, cleanText(admission["invitation_id"]), cleanText(admission["token_hash"])).Scan(&invitationNodeName, &invitationClusterID, &expiresAt, &consumedAt, &invitationCreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: invitation was not found", errClusterNotFound)
	}
	if err != nil {
		return nil, err
	}
	if enabled != 1 || currentClusterID != invitationClusterID || invitationClusterID != cleanText(admission["cluster_id"]) || !strings.EqualFold(invitationNodeName, cleanText(admission["node_name"])) {
		return nil, fmt.Errorf("%w: invitation is expired or mismatched", errClusterConflict)
	}
	if consumedAt.Valid {
		accepted, err := existingClusterAdmission(ctx, tx, admission)
		if err != nil {
			return nil, err
		}
		if clusterAdmissionAuthorizationExpiry(cleanText(accepted["state"]), invitationCreatedAt, expiresAt) < now {
			return nil, fmt.Errorf("%w: accepted admission authorization expired", errClusterConflict)
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return accepted, nil
	}
	if expiresAt < now {
		return nil, fmt.Errorf("%w: invitation expired before acceptance", errClusterConflict)
	}
	if err := reconcileClusterAdmissionsTx(ctx, tx, time.Now().Unix()); err != nil {
		return nil, err
	}
	admissionBatchSize, admissionModeErr := currentReleaseAdmissionBatchSize(activeSize, desiredSize, clusterStatus)
	if enabled != 1 || admissionModeErr != nil {
		return nil, fmt.Errorf("%w: node invitation cannot be consumed for current membership state", errClusterConflict)
	}
	if activeOperationID != "" {
		return nil, fmt.Errorf("%w: cluster operation %s is active", errClusterConflict, activeOperationID)
	}
	var pendingAdmissions int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM engine.cluster_admissions WHERE state IN ('Pending Quorum','Approved','Recovery Required')`).Scan(&pendingAdmissions); err != nil {
		return nil, err
	}
	if pendingAdmissions >= admissionBatchSize {
		return nil, fmt.Errorf("%w: current membership recovery already has required pending admissions", errClusterConflict)
	}
	var duplicate bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM engine.cluster_nodes WHERE membership_state<>'Removed' AND (LOWER(node_name)=LOWER($1) OR management_ip=$2)
		UNION ALL SELECT 1 FROM engine.cluster_admissions WHERE state IN ('Pending Quorum','Approved','Recovery Required') AND (LOWER(node_name)=LOWER($1) OR management_ip=$2)
	)`, cleanText(admission["node_name"]), cleanText(admission["management_ip"])).Scan(&duplicate); err != nil {
		return nil, err
	}
	if duplicate {
		return nil, fmt.Errorf("%w: node name or management address is already reserved", errClusterConflict)
	}
	var activeArchitecture string
	architectureErr := tx.QueryRowContext(ctx, `SELECT architecture FROM engine.cluster_nodes WHERE membership_state='Active' ORDER BY created_at LIMIT 1`).Scan(&activeArchitecture)
	if architectureErr != nil && !errors.Is(architectureErr, sql.ErrNoRows) {
		return nil, architectureErr
	}
	if activeArchitecture != "" && activeArchitecture != cleanText(admission["architecture"]) {
		return nil, fmt.Errorf("%w: node architecture %s does not match active cluster architecture %s", errClusterConflict, cleanText(admission["architecture"]), activeArchitecture)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_invitations SET consumed_at=$1 WHERE id=$2`, now, cleanText(admission["invitation_id"])); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO engine.cluster_admissions(id, invitation_id, cluster_id, node_name, hostname, management_ip, architecture, os_version, state, created_at, updated_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,'Pending Quorum',$9,$9)
	`, cleanText(admission["id"]), cleanText(admission["invitation_id"]), invitationClusterID, cleanText(admission["node_name"]), cleanText(admission["hostname"]), cleanText(admission["management_ip"]), cleanText(admission["architecture"]), cleanText(admission["os_version"]), now); err != nil {
		return nil, err
	}
	message := "Node is waiting for paired quorum admission."
	responseMessage := "Node recorded. Add second node, then approve pair from Cluster Management."
	if admissionBatchSize == 1 {
		message = "Replacement node is waiting for degraded-quorum admission."
		responseMessage = "Replacement node recorded. Approve replacement from Cluster Management."
	}
	if err := insertClusterEvent(ctx, tx, "", cleanText(admission["id"]), invitationClusterID, "admission_pending", "Pending Quorum", message, map[string]any{"node_name": admission["node_name"]}, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return map[string]any{"admission_id": admission["id"], "state": "Pending Quorum", "message": responseMessage}, nil
}

func (s *postgresOperatorStore) approveClusterAdmission(ctx context.Context, actor string, admissionID string) (map[string]any, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, errors.Join(errClusterUnavailable, err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var enabled, activeSize, desiredSize int64
	var clusterID, clusterStatus, baselineRelease, baselineSHA, configJSON string
	if err := tx.QueryRowContext(ctx, `SELECT enabled,active_size,desired_size,cluster_id,status,COALESCE(baseline_release,''),COALESCE(baseline_sha,''),config_json FROM engine.cluster_state WHERE id=1 FOR UPDATE`).Scan(&enabled, &activeSize, &desiredSize, &clusterID, &clusterStatus, &baselineRelease, &baselineSHA, &configJSON); err != nil {
		return nil, err
	}
	if err := reconcileClusterAdmissionsTx(ctx, tx, time.Now().Unix()); err != nil {
		return nil, err
	}
	admissionBatchSize, admissionModeErr := currentReleaseAdmissionBatchSize(activeSize, desiredSize, clusterStatus)
	if enabled != 1 || admissionModeErr != nil {
		return nil, fmt.Errorf("%w: pending admissions cannot be approved for current membership state", errClusterConflict)
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,node_name FROM engine.cluster_admissions WHERE state='Pending Quorum' AND cluster_id=$2 ORDER BY CASE WHEN id=$1 THEN 0 ELSE 1 END, created_at FOR UPDATE`, admissionID, clusterID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0)
	nodeNames := make([]string, 0)
	for rows.Next() {
		var id, nodeName string
		if err := rows.Scan(&id, &nodeName); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
		nodeNames = append(nodeNames, nodeName)
	}
	rows.Close()
	if len(ids) < admissionBatchSize || ids[0] != admissionID {
		return nil, fmt.Errorf("%w: admission requires %d Pending Quorum node(s), including selected node", errClusterConflict, admissionBatchSize)
	}
	ids = ids[:admissionBatchSize]
	nodeNames = nodeNames[:admissionBatchSize]
	now := time.Now().UTC().Unix()
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_admissions SET state='Approved', approved_by=$1, approved_at=$2, updated_at=$2 WHERE id=$3`, actor, now, id); err != nil {
			return nil, err
		}
	}
	joinConfig, err := clusterAdmissionJoinConfig(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{"admission_ids": ids, "node_names": nodeNames, "join_config": joinConfig, "baseline_release": baselineRelease, "baseline_sha": baselineSHA, "k3s_version": cleanText(parseClusterJSON(configJSON)["k3s_version"])}
	operationID := newClusterUUID()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO engine.cluster_operations(id, kind, state, current_step, requested_by, payload_json, created_at, updated_at)
		VALUES($1,'membership_admit','queued','preflight',$2,$3,$4,$4)
	`, operationID, actor, marshalClusterJSON(payload), now); err != nil {
		return nil, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE engine.cluster_state SET active_operation_id=$1, updated_at=$2 WHERE id=1 AND COALESCE(active_operation_id,'')=''`, operationID, now)
	if err != nil {
		return nil, err
	}
	locked, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if locked != 1 {
		return nil, fmt.Errorf("%w: another cluster operation is active", errClusterConflict)
	}
	approvalMessage := "Pending node pair approved for admission."
	if admissionBatchSize == 1 {
		approvalMessage = "Replacement node approved for degraded-quorum recovery."
	}
	for _, approvedAdmissionID := range ids {
		if err := insertClusterEvent(ctx, tx, operationID, approvedAdmissionID, clusterID, "admission_pair_approved", "queued", approvalMessage, payload, now); err != nil {
			return nil, err
		}
	}
	if err := insertClusterAudit(ctx, tx, actor, "membership_admit", admissionID, "queued", payload, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return map[string]any{"operation_id": operationID, "admission_ids": ids, "state": "queued"}, nil
}

func (s *postgresOperatorStore) retryClusterOperation(ctx context.Context, actor string, operationID string, off ...string) (map[string]any, error) {
	return s.transitionClusterOperation(ctx, actor, operationID, "retry", off...)
}

func (s *postgresOperatorStore) cancelClusterOperation(ctx context.Context, actor string, operationID string) (map[string]any, error) {
	result, err := s.transitionClusterOperation(ctx, actor, operationID, "cancel")
	if err == nil && (cleanText(result["kind"]) == "ssh_onboarding" || cleanText(result["kind"]) == clusterExistingIdentityKind) {
		// transition has returned its pooled connection before credential cleanup.
		err = s.cleanupClusterSSHCredentials(ctx)
	}
	return result, err
}

func (s *postgresOperatorStore) transitionClusterOperation(ctx context.Context, actor string, operationID string, action string, off ...string) (map[string]any, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, errors.Join(errClusterUnavailable, err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// Admission approval/reconciliation and completion lock cluster state first.
	// Preserve that order before touching an operation and its retained cohort.
	if _, err := tx.ExecContext(ctx, `SELECT id FROM engine.cluster_state WHERE id=1 FOR UPDATE`); err != nil {
		return nil, err
	}
	var state, kind, currentStep, payloadJSON, targetNodeID string
	var attempt int64
	if err := tx.QueryRowContext(ctx, `SELECT state, kind, current_step, payload_json, attempt, coalesce(target_node_id,'') FROM engine.cluster_operations WHERE id=$1 FOR UPDATE`, operationID).Scan(&state, &kind, &currentStep, &payloadJSON, &attempt, &targetNodeID); errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: operation does not exist", errClusterNotFound)
	} else if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Unix()
	nextState, step, message := "", "", ""
	retryResumeStep := ""
	if action == "retry" {
		if kind == "node_maintenance" && currentStep == clusterAutomaticRecoveryStep {
			return nil, fmt.Errorf("%w: automatic recovery observation requires its own authority reconciliation", errClusterConflict)
		}
		if err := rejectClusterAutomaticRecoveryRetry(kind, payloadJSON); err != nil {
			return nil, fmt.Errorf("%w: %v", errClusterConflict, err)
		}
		if kind == "ssh_onboarding" || kind == clusterExistingIdentityKind {
			return nil, fmt.Errorf("%w: SSH retry requires explicit credential resubmission and target reconciliation", errClusterConflict)
		}
		if kind == "hmr_start" {
			return nil, errClusterHMREntryDisabled
		}
		if state != "failed" && !(kind == "membership_admit" && state == "cancelled") {
			return nil, fmt.Errorf("%w: only failed operation or retained cancelled admission can be retried", errClusterConflict)
		}
		if clusterOperationKindSupportsSupersession(kind) {
			var supersedingID string
			err := tx.QueryRowContext(ctx, `
				SELECT newer.id
				  FROM engine.cluster_operations current
				  JOIN engine.cluster_operations newer
				    ON newer.kind=current.kind
				   AND newer.state='succeeded'
				   AND COALESCE(newer.finished_at,newer.updated_at) > COALESCE(current.finished_at,current.updated_at)
				 WHERE current.id=$1
				 ORDER BY COALESCE(newer.finished_at,newer.updated_at) DESC
				 LIMIT 1
			`, operationID).Scan(&supersedingID)
			if err == nil {
				return nil, fmt.Errorf("%w: operation was superseded by successful operation %s", errClusterConflict, supersedingID)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
		}
		payload := parseClusterJSON(payloadJSON)
		if len(off) > 0 {
			op := clusterControllerOperation{ID: operationID, Kind: kind, State: state, CurrentStep: currentStep, TargetNodeID: targetNodeID, Attempt: attempt, Payload: payload}
			if len(off) != 1 || !bindRemovalShutdown(op, off[0]) {
				return nil, fmt.Errorf("%w: expected an incomplete planned removal at its original verification step", errClusterConflict)
			}
		}
		if kind == "node_remove" && payload["emergency"] == true {
			// An admission can reuse the old logical node row. An earlier
			// removal request cannot carry forward to that new membership.
			var retired bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS (
                SELECT 1 FROM engine.cluster_operations old JOIN engine.cluster_operations done ON done.id<>old.id
                WHERE old.id=$1 AND done.kind='node_remove' AND done.state='succeeded'
                AND CASE WHEN done.payload_json::jsonb ? 'removal_node_ids'
                    THEN (done.payload_json::jsonb->'removal_node_ids') ? $2
                    ELSE done.target_node_id=$2 OR done.payload_json::jsonb->>'paired_node_id'=$2 END
                AND coalesce((SELECT min(id) FROM engine.cluster_operation_events WHERE operation_id=done.id AND event_type='operation_succeeded') >
                             (SELECT min(id) FROM engine.cluster_operation_events WHERE operation_id=old.id AND event_type='operation_queued'),
                             coalesce(done.finished_at,done.updated_at)>=old.created_at))`, operationID, targetNodeID).Scan(&retired)
			if err != nil {
				return nil, err
			}
			if retired {
				return nil, fmt.Errorf("%w: the original removal target has already left the cluster", errClusterConflict)
			}
		}
		if kind == "node_remove" || kind == "node_maintenance" {
			if err := bindPoweredOffRepair(ctx, tx, clusterMutation{Kind: kind, TargetNodeID: targetNodeID, Payload: payload}, true); err != nil {
				return nil, err
			}
		}
		if kind == "membership_admit" {
			var ids []string
			for _, rawID := range anySlice(payload["admission_ids"]) {
				ids = append(ids, cleanText(rawID))
			}
			joinConfig, err := clusterAdmissionJoinConfig(ctx, tx, ids)
			if err != nil {
				return nil, err
			}
			payload["join_config"] = joinConfig
			payload["k3s_version"] = joinConfig["k3s_version"]
			for _, rawID := range anySlice(payload["admission_ids"]) {
				result, err := tx.ExecContext(ctx, `UPDATE engine.cluster_admissions SET state='Approved',updated_at=$1 WHERE id=$2 AND cluster_id=(SELECT cluster_id FROM engine.cluster_state WHERE id=1 AND enabled=1) AND state IN ('Approved','Recovery Required')`, now, cleanText(rawID))
				if err != nil {
					return nil, err
				}
				count, err := result.RowsAffected()
				if err != nil || count != 1 {
					return nil, fmt.Errorf("%w: admission identity is no longer reserved for retry", errClusterConflict)
				}
			}
		}
		if kind == "membership_admit" && state == "cancelled" {
			// Old cancellation overwrote the checkpoint with "cancelled".
			// Re-run convergent admission steps for the same reserved cohort.
			delete(payload, "retry_resume_step")
		} else if currentStep != "preflight" {
			payload["retry_resume_step"] = currentStep
		}
		retryResumeStep = cleanText(payload["retry_resume_step"])
		nextState, step, message = "queued", "preflight", "Cluster operation queued for retry."
		attempt++
		if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET state=$1, current_step=$2, payload_json=$3, error_text=NULL, finished_at=NULL, attempt=$4, updated_at=$5 WHERE id=$6`, nextState, step, marshalClusterJSON(payload), attempt, now, operationID); err != nil {
			return nil, err
		}
		result, err := tx.ExecContext(ctx, `UPDATE engine.cluster_state SET active_operation_id=$1,hmr_state=CASE WHEN $3='hmr_start' THEN 'activating' WHEN $3='hmr_exit' THEN 'restoring' ELSE hmr_state END,updated_at=$2 WHERE id=1 AND COALESCE(active_operation_id,'') IN ('',$1)`, operationID, now, kind)
		if err != nil {
			return nil, err
		}
		locked, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		if locked != 1 {
			return nil, fmt.Errorf("%w: another cluster operation is active", errClusterConflict)
		}
	} else {
		if kind == "node_maintenance" && currentStep != clusterAutomaticRecoveryStep && parseClusterJSON(payloadJSON)[clusterAutomaticRecoveryField] != nil {
			return nil, fmt.Errorf("%w: an automatic maintenance action owns this drain", errClusterConflict)
		}
		if kind == clusterExistingIdentityKind {
			if state != "waiting" || (currentStep != clusterExistingIdentityReserved && currentStep != clusterExistingIdentityConfirmed) {
				return nil, fmt.Errorf("%w: identity recovery cancellation requires untouched reservation", errClusterConflict)
			}
			if currentStep == clusterExistingIdentityConfirmed && cancelClusterExistingIdentityConfirmation(ctx, tx, operationID) != nil {
				return nil, errClusterConflict
			}
		}
		if kind == "membership_admit" {
			return nil, fmt.Errorf("%w: approved admission may already have joined; retry recovery instead of cancelling membership", errClusterConflict)
		}
		if state != "queued" && state != "waiting" && !(kind == "ssh_onboarding" && state == "running") {
			return nil, fmt.Errorf("%w: running or completed operation cannot be cancelled", errClusterConflict)
		}
		if kind == "ssh_onboarding" {
			if currentStep == clusterSSHInspectionOperationStep && parseClusterJSON(payloadJSON)["prerequisite_phase"] == "running" {
				var dispatch bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM engine.cluster_onboarding_targets WHERE operation_id=$1 AND current_step IN ('prerequisite_started','prerequisite_unknown'))`, operationID).Scan(&dispatch); err != nil {
					return nil, err
				}
				if dispatch {
					res, err := tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET error_text=$2,updated_at=$3 WHERE id=$1 AND COALESCE(error_text,'')<>$2`, operationID, clusterSSHPrerequisiteStopReason, now)
					if err != nil {
						return nil, err
					}
					if n, err := res.RowsAffected(); err != nil {
						return nil, err
					} else if n == 1 {
						details := map[string]any{"attempt": attempt}
						if insertClusterEvent(ctx, tx, operationID, "", "", "ssh_prerequisites_stop_requested", state, clusterSSHPrerequisiteStopReason, details, now) != nil || insertClusterAudit(ctx, tx, actor, "operation_cancel", operationID, state, details, now) != nil {
							return nil, errClusterUnavailable
						}
					}
					if tx.Commit() != nil {
						return nil, errClusterUnavailable
					}
					return map[string]any{"operation_id": operationID, "kind": kind, "state": state, "current_step": currentStep, "attempt": attempt, "stop_requested": true}, nil
				}
			}
			if q, e := pairReport(payloadJSON); e == nil && q.Ready && state == "running" && currentStep == clusterSSHPreparationOperationStep {
				var entered, completed bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type=$2), (payload_json::jsonb ? 'ssh_preparation')
                    FROM engine.cluster_operations WHERE id=$1`, operationID, sshPreparationAllocated).Scan(&entered, &completed); err != nil {
					return nil, err
				}
				if completed {
					return nil, errClusterConflict
				}
				if entered {
					// Keep the operation and both targets in custody. Cancellation
					// revokes every new grant, including a queued recovery pass.
					const message = clusterSSHPairStopReason
					res, err := tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET error_text=$2,updated_at=$3 WHERE id=$1 AND coalesce(error_text,'')<>$2`, operationID, message, now)
					if err != nil {
						return nil, err
					}
					n, err := res.RowsAffected()
					if err != nil {
						return nil, err
					}
					if n == 1 {
						if err = insertClusterEvent(ctx, tx, operationID, "", "", "ssh_pair_stop_requested", state, message, map[string]any{"attempt": attempt}, now); err != nil {
							return nil, err
						}
						if err = insertClusterAudit(ctx, tx, actor, "operation_cancel", operationID, state, map[string]any{"kind": kind, "attempt": attempt}, now); err != nil {
							return nil, err
						}
					}
					if err = tx.Commit(); err != nil {
						return nil, err
					}
					return map[string]any{"operation_id": operationID, "kind": kind, "state": state, "current_step": currentStep, "attempt": attempt, "stop_requested": true}, nil
				}
				if _, err := tx.ExecContext(ctx, `DELETE FROM engine.cluster_onboarding_credentials WHERE target_id IN (SELECT id FROM engine.cluster_onboarding_targets WHERE operation_id=$1)`, operationID); err != nil {
					return nil, err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_onboarding_targets SET state='cancelled',credential_state='required',lease_holder='',lease_expires_at=0,lease_generation=lease_generation+1,updated_at=$2 WHERE operation_id=$1`, operationID, now); err != nil {
					return nil, err
				}
			} else if err := cancelClusterSSHInspectionTargets(ctx, tx, operationID, currentStep); err != nil {
				return nil, err
			}
		}
		nextState, step, message = "cancelled", "cancelled", "Cluster operation cancelled at safe boundary."
		if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET state=$1, current_step=$2, finished_at=$3, updated_at=$3 WHERE id=$4`, nextState, step, now, operationID); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_state SET active_operation_id=NULL, updated_at=$1 WHERE id=1 AND active_operation_id=$2`, now, operationID); err != nil {
			return nil, err
		}
		if kind == "hmr_start" || kind == "hmr_exit" {
			// Queued retries may have already changed placement. Cancellation
			// stops further work; only verified production restore clears isolation.
			if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_state SET hmr_state='restore_failed',status='HMR Non-HA',updated_at=$1 WHERE id=1`, now); err != nil {
				return nil, err
			}
		}
	}
	var clusterID string
	_ = tx.QueryRowContext(ctx, `SELECT cluster_id FROM engine.cluster_state WHERE id=1`).Scan(&clusterID)
	details := map[string]any{"attempt": attempt}
	if action == "retry" && retryResumeStep != "" {
		details["resume_step"] = retryResumeStep
	}
	if len(off) == 1 {
		details["shutdown_reference"] = off[0]
		message = "Administrator confirmed external power off. Verifying the original removal fence and local shutdown request."
	}
	if err := insertClusterEvent(ctx, tx, operationID, "", clusterID, "operation_"+action, nextState, message, details, now); err != nil {
		return nil, err
	}
	details["kind"] = kind
	if err := insertClusterAudit(ctx, tx, actor, "operation_"+action, operationID, nextState, details, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return map[string]any{"operation_id": operationID, "kind": kind, "state": nextState, "current_step": step, "attempt": attempt}, nil
}

func queryClusterRows(ctx context.Context, conn *sql.Conn, query string, scan func(*sql.Rows) (map[string]any, error), args ...any) ([]map[string]any, error) {
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func collectClusterLeaders(nodes []map[string]any) map[string]any {
	leaders := map[string]any{"etcd_leader": nil, "cluster_vip_owner": nil, "control_vip_owner": nil, "edge_vip_owner": nil, "postgres_primary": nil, "scheduler_leader": nil, "wireguard_owner": nil}
	for _, node := range nodes {
		roles, _ := node["roles"].(map[string]any)
		for _, role := range []string{"etcd_leader", "control_vip_owner", "edge_vip_owner", "postgres_primary", "scheduler_leader", "wireguard_owner"} {
			if coerceClusterBool(roles[role]) {
				leaders[role] = node["id"]
			}
		}
	}
	leaders["cluster_vip_owner"] = firstNonNil(leaders["control_vip_owner"], leaders["edge_vip_owner"])
	return leaders
}

func insertClusterEvent(ctx context.Context, tx *sql.Tx, operationID, admissionID, clusterID, eventType, state, message string, details map[string]any, now int64) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO engine.cluster_operation_events(operation_id, admission_id, cluster_id, event_type, state, message, details_json, created_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8)
	`, nullClusterString(operationID), nullClusterString(admissionID), nullClusterString(clusterID), eventType, state, message, marshalClusterJSON(details), now)
	return err
}

func insertClusterAudit(ctx context.Context, tx *sql.Tx, actor, action, targetID, result string, details map[string]any, now int64) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO engine.cluster_audit_events(actor, action, target_id, result, details_json, created_at)
		VALUES($1,$2,$3,$4,$5,$6)
	`, actor, action, nullClusterString(targetID), result, marshalClusterJSON(details), now)
	return err
}

func insertClusterOutbox(ctx context.Context, tx *sql.Tx, name string, payload map[string]any, now int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO engine.realtime_outbox(event_name, payload_json, created_at) VALUES($1,$2,$3)`, name, marshalClusterJSON(payload), now)
	return err
}

func marshalClusterJSON(value any) string {
	if value == nil {
		return "{}"
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

func parseClusterJSON(value string) map[string]any {
	result := map[string]any{}
	_ = json.Unmarshal([]byte(firstText(strings.TrimSpace(value), "{}")), &result)
	return result
}

func nullClusterString(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return strings.TrimSpace(value)
}

func nilIfEmpty(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

func nilIfZero(value int64) any {
	if value == 0 {
		return nil
	}
	return value
}

func coerceClusterBool(value any) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	case int:
		return typed != 0
	case int64:
		return typed != 0
	case float64:
		return typed != 0
	case string:
		return parseTruthy(typed)
	default:
		return false
	}
}

func sortedClusterStrings(values []string) []string {
	out := append([]string(nil), values...)
	sort.Strings(out)
	return out
}

var _ clusterStore = (*postgresOperatorStore)(nil)
