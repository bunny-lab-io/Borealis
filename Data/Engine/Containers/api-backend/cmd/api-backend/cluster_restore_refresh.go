package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"
)

const restoreRefreshKind = "restore_refresh"
const restoreAnnotation = "borealis.io/restore-operation"

func restoreServices() []string {
	return []string{"api-backend", "wireguard-tunnel", "traefik-edge", "job-scheduler"}
}

// Serialize the import with membership and deployment changes. Never import
// a refresh plan from backup data. Only the current active members participate.
func reserveRestoreRefresh(ctx context.Context, tx *sql.Tx) (string, error) {
	var size int
	if err := tx.QueryRowContext(ctx, `SELECT active_size FROM engine.cluster_state WHERE id=1 AND enabled=1 AND status='Healthy'
 AND active_size=desired_size AND active_size IN (1,3) AND active_operation_id IS NULL FOR UPDATE`).Scan(&size); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", backupUserError(http.StatusConflict, "restore_cluster_busy", "Wait for a healthy cluster with no active operation before restoring.")
		}
		return "", err
	}
	nodes, err := readClusterActiveNodes(ctx, tx, true)
	if err != nil {
		return "", err
	}
	if len(nodes) != size {
		return "", errClusterConflict
	}
	members := map[string]any{}
	for _, node := range nodes {
		members[node.ID] = node.Name
	}
	op, err := queueClusterOperation(ctx, tx, "backup-restore", clusterMutation{Kind: restoreRefreshKind, Payload: map[string]any{"members": members}})
	if err != nil {
		return "", err
	}
	return cleanText(op["operation_id"]), nil
}

// The SQL import commits before publication of the staged files. A crash
// between them must never trigger a rollout against incomplete key material.
func (s *postgresOperatorStore) publishRestoreRefresh(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE engine.cluster_operations SET payload_json=(payload_json::jsonb || '{"files_ready":true}'::jsonb)::text
 WHERE id=$1 AND kind='restore_refresh' AND state='queued' AND current_step='preflight'
 AND EXISTS (SELECT 1 FROM engine.cluster_state WHERE id=1 AND active_operation_id=$1)`, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errClusterConflict
	}
	return nil
}

func restoreSteps(op clusterControllerOperation, nodes []clusterControllerNode) ([]clusterControllerStep, error) {
	members := nestedMap(op.Payload, "members")
	if op.Payload["files_ready"] != true {
		return nil, errors.New("restore file publication unconfirmed; check the import before restarting services")
	}
	if len(nodes) != len(members) || (len(nodes) != 1 && len(nodes) != 3) {
		return nil, errors.New("restore membership changed")
	}
	steps := []clusterControllerStep{{Name: "preflight"}}
	for _, node := range nodes {
		if node.ApplicationState != "active" || members[node.ID] != node.Name || !clusterUUIDRE.MatchString(node.ID) || !borealisOperatorKubernetesObjectNameAllowed(node.Name) {
			return nil, errors.New("restore target identity or application state changed")
		}
		for _, service := range restoreServices() {
			steps = append(steps, clusterControllerStep{Name: "node:" + node.ID + ":refresh_" + service, NodeID: node.ID})
		}
	}
	return steps, nil
}

func restoreDeployment(item map[string]any, service, node string) (string, string, error) {
	meta := nestedMap(item, "metadata")
	spec := nestedMap(item, "spec")
	template := nestedMap(nestedMap(spec, "template"), "metadata")
	uid := cleanText(meta["uid"])
	if uid == "" || cleanText(meta["resourceVersion"]) == "" || coerceInt64(meta["generation"]) < 1 || meta["deletionTimestamp"] != nil || meta["name"] != nodeWorkloadDeploymentName(service, node) || coerceInt64(spec["replicas"]) != 1 {
		return "", "", errors.New("expected one active managed deployment replica")
	}
	for _, m := range []map[string]any{meta, template} {
		l := nestedMap(m, "labels")
		if l["app.kubernetes.io/part-of"] != "borealis" || l["app.kubernetes.io/managed-by"] != "Engine.sh" || l["borealis.io/service-key"] != service || l["borealis.io/engine-node"] != node || l["borealis.io/node-workload"] != "true" || l["borealis.io/traffic-state"] != "active" || l["borealis.io/update-candidate"] != "false" {
			return "", "", errors.New("restore deployment ownership or serving labels changed")
		}
	}
	return uid, cleanText(nestedMap(template, "annotations")[restoreAnnotation]), nil
}

func (r *kubernetesClusterStepRunner) refreshRestoredService(ctx context.Context, op clusterControllerOperation, step clusterControllerStep) error {
	if step.Name == "preflight" {
		return nil
	}
	node := cleanText(nestedMap(op.Payload, "members")[step.NodeID])
	for _, service := range restoreServices() {
		if step.Name != "node:"+step.NodeID+":refresh_"+service {
			continue
		}
		path := "/apis/apps/v1/namespaces/" + r.namespace + "/deployments/" + nodeWorkloadDeploymentName(service, node)
		var item map[string]any
		if err := r.kube.getJSON(ctx, path, &item); err != nil {
			return fmt.Errorf("cannot inspect %s deployment on %s before restore refresh", service, node)
		}
		uid, marker, err := restoreDeployment(item, service, node)
		if err != nil {
			return err
		}
		var patchErr error
		if marker != op.ID {
			var owned bool
			if err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM engine.cluster_state s JOIN engine.cluster_operations o ON o.id=s.active_operation_id
 JOIN engine.cluster_application_leases l ON l.name=$1 WHERE s.id=1 AND o.id=$2 AND o.kind='restore_refresh' AND o.state='running'
 AND o.current_step=$3 AND o.attempt=$4 AND l.holder=$5 AND l.expires_at>extract(epoch FROM statement_timestamp()))`, clusterControllerLeaseName, op.ID, step.Name, op.Attempt, r.controllerHolder).Scan(&owned); err != nil {
				return err
			}
			if !owned {
				return errClusterControllerLeaseLost
			}
			patch := map[string]any{"metadata": map[string]any{"uid": uid, "resourceVersion": nestedMap(item, "metadata")["resourceVersion"]},
				"spec": map[string]any{"template": map[string]any{"metadata": map[string]any{"annotations": map[string]string{restoreAnnotation: op.ID}}}}}
			// A lost PATCH response can still mean the rollout started. Read
			// the operation marker on the same UID before deciding the outcome.
			patchErr = r.kube.doJSON(ctx, http.MethodPatch, path, patch, "application/merge-patch+json", nil, 30*time.Second)
		}
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			var current map[string]any
			if err := r.kube.getJSON(ctx, path, &current); err == nil {
				currentUID, currentMarker, err := restoreDeployment(current, service, node)
				if err != nil {
					return err
				}
				if currentUID == uid && currentMarker != op.ID && patchErr != nil {
					var apiErr *kubernetesAPIError
					if errors.As(patchErr, &apiErr) {
						return fmt.Errorf("%s on %s refresh unconfirmed after PATCH HTTP %d", service, node, apiErr.StatusCode)
					}
					return fmt.Errorf("%s on %s refresh unconfirmed after PATCH transport failure", service, node)
				}
				if currentUID != uid || currentMarker != op.ID {
					return fmt.Errorf("%s restore deployment or refresh marker changed", service)
				}
				if kubernetesWorkloadRolloutReady(current) && coerceInt64(nestedMap(current, "status")["replicas"]) == 1 {
					return nil
				}
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("%s rollout on %s unverified: %w", service, node, ctx.Err())
			case <-ticker.C:
			}
		}
	}
	return errors.New("unknown restore refresh step")
}
