package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

const removalClaimReceipt = "borealis.io/removed-replica"

// Only the original managed instance names have mutation RBAC. A CNPG serial
// is not a node ordinal. Prove placement from the bound volume independently.
func removableInstance(name string) bool {
	return textInSet(name, "borealis-postgres-1", "borealis-postgres-2", "borealis-postgres-3")
}

type removedReplica struct {
	cluster, pod, claim clusterSSHStorageIdentity
	detached            bool
}

func replicaRemovalSize(pg map[string]any) bool {
	spec := nestedMap(pg, "spec")
	// CNPG skips the non-reporting Pod wait in a maintenance window.
	return nestedMap(spec, "nodeMaintenanceWindow")["inProgress"] != true && (sourceJSONEqual(spec["instances"], 3) || sourceJSONEqual(spec["instances"], 2))
}

// A rejected conditional patch has no effects. Transport errors are uncertain.
// Never refresh a stale precondition twice in the same cleanup.
func refreshReplicaScale(err error, rejectedRevision string) bool {
	return rejectedRevision == "" && (kubernetesAPIErrorHasStatus(err, http.StatusUnprocessableEntity) || kubernetesAPIErrorHasStatus(err, http.StatusConflict))
}

func (v removedReplica) scalePatch() []map[string]any {
	if !v.detached {
		return nil
	}
	return []map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": v.cluster.UID},
		{"op": "test", "path": "/metadata/resourceVersion", "value": v.cluster.Revision},
		{"op": "test", "path": "/spec/instances", "value": 3},
		{"op": "replace", "path": "/spec/instances", "value": 2},
	}
}

func inactiveReplica(pg, pod, claim map[string]any, operation string) (removedReplica, error) {
	var out removedReplica
	cluster, ok := clusterSSHStorageMetadata(pg, "postgresql.cnpg.io/v1", "Cluster", "borealis")
	status := nestedMap(pg, "status")
	name := cleanText(nestedMap(pod, "metadata")["name"])
	primary := cleanText(status["currentPrimary"])
	reported := nestedMap(status, "instancesReportedState")
	if !ok || cluster.Name != "borealis-postgres" || nestedMap(nestedMap(pg, "metadata"), "labels")["app.kubernetes.io/part-of"] != "borealis" ||
		!managedFailoverQuorum(pg) || !replicaRemovalSize(pg) || !sourceJSONEqual(status["readyInstances"], 2) ||
		!removableInstance(name) || !clusterSSHStorageInstanceRE.MatchString(primary) || primary == name || status["targetPrimary"] != primary || len(reported) != 2 || reported[name] != nil || nestedMap(reported, primary)["isPrimary"] != true ||
		!clusterSSHStorageStrings(nestedMap(status, "instancesStatus")["failed"], name) {
		return out, errors.New("failed replica or stable surviving primary unverified")
	}
	p, pok := clusterSSHStorageMetadata(pod, "v1", "Pod", "borealis")
	c, cok := clusterSSHStorageMetadata(claim, "v1", "PersistentVolumeClaim", "borealis")
	if !pok || !cok || c.Name != name || !clusterSSHStorageOwner(pod, cluster) {
		return out, errors.New("replica identity or Pod owner mismatch")
	}
	for _, obj := range []map[string]any{pod, claim} {
		labels := nestedMap(nestedMap(obj, "metadata"), "labels")
		if labels["cnpg.io/cluster"] != cluster.Name || labels["cnpg.io/instanceName"] != name || labels["app.kubernetes.io/managed-by"] != "cloudnative-pg" {
			return out, errors.New("unmanaged replica resource")
		}
	}
	spec, state := nestedMap(pod, "spec"), nestedMap(pod, "status")
	pending := false
	for _, raw := range anySlice(state["conditions"]) {
		cond, _ := raw.(map[string]any)
		if cond["type"] == "PodScheduled" && cond["status"] == "False" && cond["reason"] == "Unschedulable" {
			pending = true
		}
	}
	data := 0
	for _, raw := range anySlice(spec["volumes"]) {
		v, _ := raw.(map[string]any)
		if v["persistentVolumeClaim"] != nil {
			if v["name"] != "pgdata" || nestedMap(v, "persistentVolumeClaim")["claimName"] != name {
				return out, errors.New("unexpected replica volume")
			}
			data++
		}
	}
	if data != 1 || !pending || state["phase"] != "Pending" || !clusterSSHStorageEmptyText(spec["nodeName"]) || !clusterSSHStorageEmptyText(state["hostIP"]) || !clusterSSHStorageEmptyText(state["podIP"]) || !clusterSSHStorageEmptyList(state["containerStatuses"]) || !clusterSSHStorageEmptyList(state["initContainerStatuses"]) {
		return out, errors.New("replica Pod inactivity unverified")
	}
	meta := nestedMap(claim, "metadata")
	labels, annotations := nestedMap(meta, "labels"), nestedMap(meta, "annotations")
	if labels["cnpg.io/pvcRole"] != "PG_DATA" || labels["cnpg.io/instanceRole"] != "replica" || labels["role"] != "replica" {
		return out, errors.New("claim is not a managed replica data volume")
	}
	out = removedReplica{cluster, p, c, false}
	if sourceJSONEqual(status["instances"], 3) && clusterSSHStorageOwner(claim, cluster) && annotations["cnpg.io/pvcStatus"] == "ready" && annotations[removalClaimReceipt] == nil {
		return out, nil
	}
	if clusterSSHStorageEmptyList(meta["ownerReferences"]) && annotations["cnpg.io/pvcStatus"] == "detached" && annotations[removalClaimReceipt] == out.receipt(operation) {
		// CNPG can exclude a detached claim from the instance count before
		// removing its failed Pod. Only the original receipt can bridge that gap.
		if !sourceJSONEqual(status["instances"], 3) && !sourceJSONEqual(status["instances"], 2) {
			return removedReplica{}, errors.New("unexpected instance count after replica detach")
		}
		out.detached = true
		return out, nil
	}
	return removedReplica{}, errors.New("claim owner or interrupted detach receipt mismatch")
}

func (v removedReplica) receipt(op string) string {
	return op + "/" + v.cluster.UID + "/" + v.pod.UID + "/" + v.claim.UID
}

func (v removedReplica) detachPatch(op string) []map[string]any {
	return []map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": v.claim.UID},
		{"op": "test", "path": "/metadata/resourceVersion", "value": v.claim.Revision},
		{"op": "remove", "path": "/metadata/ownerReferences"},
		{"op": "replace", "path": "/metadata/annotations/cnpg.io~1pvcStatus", "value": "detached"},
		{"op": "add", "path": "/metadata/annotations/borealis.io~1removed-replica", "value": v.receipt(op)},
	}
}

func (r *kubernetesClusterStepRunner) replicaVolume(ctx context.Context, claim map[string]any, node string, removed bool) (clusterSSHStorageVolume, error) {
	var empty clusterSSHStorageVolume
	spec := nestedMap(claim, "spec")
	name := cleanText(spec["volumeName"])
	if !clusterSSHStorageName(name) || name != "pvc-"+cleanText(nestedMap(claim, "metadata")["uid"]) || spec["storageClassName"] != "borealis-longhorn-local" {
		return empty, errors.New("unexpected local replica claim")
	}
	pv, err := r.removalObject(ctx, clusterSSHStoragePVPrefix+name)
	if err != nil {
		return empty, err
	}
	vol, err := r.removalObject(ctx, clusterSSHStorageVolumePrefix+name)
	if err != nil {
		return empty, err
	}
	ps, vs, vt := nestedMap(pv, "spec"), nestedMap(vol, "spec"), nestedMap(vol, "status")
	if ps["persistentVolumeReclaimPolicy"] != "Retain" || !clusterSSHPostgresVolumeAffinity(ps["nodeAffinity"], node) || vs["dataLocality"] != "strict-local" || !sourceJSONEqual(vs["numberOfReplicas"], 1) {
		return empty, errors.New("replica retention or permanent placement unverified")
	}
	if removed {
		if vt["state"] != "detached" || vt["currentNodeID"] != "" || vs["nodeID"] != "" || !clusterSSHStorageEmptyText(vt["pendingNodeID"]) || !textInSet(cleanText(vt["robustness"]), "unknown", "faulted", "healthy") {
			return empty, errors.New("failed replica storage is not detached")
		}
	} else if vt["state"] != "attached" || vt["robustness"] != "healthy" || vt["currentNodeID"] != node || vs["nodeID"] != node {
		return empty, errors.New("surviving replica storage unhealthy")
	}
	return inspectClusterVolumeBinding(claim, pv, vol)
}

func (r *kubernetesClusterStepRunner) removalObject(ctx context.Context, path string) (map[string]any, error) {
	var raw json.RawMessage
	if err := r.kube.getJSON(ctx, path, &raw); err != nil {
		return nil, err
	}
	return decodeClusterSSHStorageObject(raw)
}

func (r *kubernetesClusterStepRunner) verifyReplicaSurvivors(ctx context.Context, op clusterControllerOperation, nodes []clusterControllerNode, pg map[string]any, target string, owner clusterSSHStorageIdentity) error {
	healthy, err := r.memberRemovalStateHealthy(ctx, op, target, nodes)
	if err != nil {
		return err
	}
	if !healthy {
		return errors.New("removed node still present or surviving voters not ready")
	}
	standby, err := r.survivingReplica(ctx, nodes, pg, target, owner)
	if err != nil {
		return err
	}
	status := nestedMap(pg, "status")
	var valid bool
	err = r.db.QueryRowContext(ctx, `SELECT NOT pg_is_in_recovery() AND (SELECT system_identifier::text FROM pg_catalog.pg_control_system())=$10 AND current_setting('synchronous_commit')='on'
 AND (SELECT count(*)=1 AND bool_and(application_name=$1 AND state='streaming' AND sync_state IN ('quorum','sync') AND flush_lsn IS NOT NULL) FROM pg_stat_replication)
 AND EXISTS (SELECT 1 FROM engine.cluster_operation_events WHERE operation_id=$2 AND event_type='operation_step_passed' AND details_json::jsonb->>'step'=$3)
 AND EXISTS (SELECT 1 FROM engine.cluster_state c JOIN engine.cluster_operations o ON o.id=c.active_operation_id
 JOIN engine.cluster_nodes n ON n.id=o.target_node_id JOIN engine.cluster_application_leases l ON l.name=$4 AND l.holder=$5
 WHERE c.id=1 AND c.enabled=1 AND c.active_size=3 AND c.desired_size=3 AND o.id=$2 AND o.kind='node_remove' AND o.state='running'
 AND o.attempt=$6 AND o.current_step='scale_postgres_membership' AND o.payload_json::jsonb=$7::jsonb
 AND n.id=$8 AND n.node_name=$9 AND n.membership_state='Active' AND l.expires_at>floor(extract(epoch FROM clock_timestamp()))::bigint+5)`,
		standby, op.ID, "node:"+op.TargetNodeID+":verify_member_removed", clusterControllerLeaseName, r.controllerHolder, op.Attempt, marshalClusterJSON(op.Payload), op.TargetNodeID, target, cleanText(status["systemID"])).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid {
		return errors.New("removal authority, permanent fence evidence or synchronous standby unverified")
	}
	return nil
}

func (r *kubernetesClusterStepRunner) retireInactiveReplica(ctx context.Context, op clusterControllerOperation, nodes []clusterControllerNode, name string) error {
	targets, err := clusterRemovalNodes(op, nodes)
	if err != nil || r.namespace != "borealis" || r.db == nil || r.controllerHolder == "" || !vipScopeUUID(op.ID) || len(nodes) != 3 || len(targets) != 1 || targets[0].ID != op.TargetNodeID || op.CurrentStep != "scale_postgres_membership" || !sourceJSONEqual(op.Payload["target_size"], 2) || !removableInstance(name) || !confirmedSingleEmergencyRemoval(clusterMutation{Kind: op.Kind, TargetNodeID: op.TargetNodeID, Payload: op.Payload}) {
		return errClusterConflict
	}
	target := targets[0].Name
	podPath := "/api/v1/namespaces/borealis/pods/" + name
	claimPath := clusterSSHStorageClaimsPath + "/" + name
	// Re-observe after backup and after the conditional detach. Never retry a
	// DELETE by name. A successor can only consume the original UID receipt.
	var original removedReplica
	var initialVolume clusterSSHStorageVolume
	var backupUID string
	scaled := false
	var rejectedRevision string
	// Backup, detach, scale, delete and at most one superseded scale request.
	for stage := 0; stage < 5; stage++ {
		pg, err := r.removalObject(ctx, clusterSSHStoragePostgresPath)
		if err != nil {
			return err
		}
		pod, err := r.removalObject(ctx, podPath)
		if err != nil {
			return err
		}
		claim, err := r.removalObject(ctx, claimPath)
		if err != nil {
			return err
		}
		v, err := inactiveReplica(pg, pod, claim, op.ID)
		if err != nil {
			return err
		}
		if v.pod.Name != name || stage > 0 && original.receipt(op.ID) != v.receipt(op.ID) {
			return errors.New("replica identity changed during removal")
		}
		if rejectedRevision != "" && v.cluster.Revision == rejectedRevision {
			return errors.New("conditional database scale-down rejected at unchanged cluster revision")
		}
		volume, err := r.replicaVolume(ctx, claim, target, true)
		if err != nil {
			return fmt.Errorf("retained replica %s: %w", name, err)
		}
		if stage > 0 {
			if !sameReplicaBinding(initialVolume, volume) {
				return errors.New("retired PV or Longhorn identity changed")
			}
			backupName := clusterActionJobName(op.ID, fmt.Sprintf("attempt:%d:snapshot", op.Attempt))
			backup, err := r.removalObject(ctx, "/apis/postgresql.cnpg.io/v1/namespaces/borealis/backups/"+backupName)
			if err != nil {
				return err
			}
			id := cleanText(nestedMap(backup, "metadata")["uid"])
			if _, err = r.proveRecoveryPoint(ctx, op, backup, pg, nil, nil); err != nil {
				return fmt.Errorf("survivor recovery point: %w", err)
			}
			if backupUID != "" && backupUID != id {
				return errors.New("completed survivor recovery snapshot unverified")
			}
			backupUID = id
		}
		if err = r.verifyReplicaSurvivors(ctx, op, nodes, pg, target, v.cluster); err != nil {
			return err
		}
		if stage == 0 {
			original = v
			initialVolume = volume
			if err = r.createCNPGBackup(ctx, op); err != nil {
				return err
			}
			continue
		}
		if stage == 1 {
			// Capture the verified binding before detachment. Never infer custody
			// from the reused replica name during a subsequent replacement.
			evidence := replicaCustody{Removal: op.ID, Node: target, NodeID: op.TargetNodeID, Attempt: op.Attempt, OwnerUID: v.cluster.UID, PodUID: v.pod.UID, SystemID: cleanText(nestedMap(pg, "status")["systemID"]), BackupUID: backupUID, Volume: volume}
			if err := r.rememberReplicaCustody(ctx, op, evidence); err != nil {
				return err
			}
		}
		if !v.detached {
			if stage != 1 || original.detached {
				return errors.New("replica claim detach was not preserved")
			}
			if err = r.kube.doJSON(ctx, http.MethodPatch, claimPath, v.detachPatch(op.ID), "application/json-patch+json", nil, 5*time.Second); err != nil {
				return err
			}
			continue
		}
		// Keep the unschedulable Pod in place until CNPG has the new
		// desired size. Its missing status prevents native scale-down,
		// and deleting it earlier could create a third replacement.
		if sourceJSONEqual(nestedMap(pg, "spec")["instances"], 3) {
			if scaled {
				return errors.New("replica scale-down was not preserved")
			}
			if err = r.kube.doJSON(ctx, http.MethodPatch, clusterSSHStoragePostgresPath, v.scalePatch(), "application/json-patch+json", nil, 5*time.Second); err != nil {
				// A failed JSON Patch test can be HTTP 422. Do not replay the
				// patch. Read the new state and repeat all authority and survivor
				// checks before issuing a fresh conditional request.
				if refreshReplicaScale(err, rejectedRevision) {
					rejectedRevision = v.cluster.Revision
					continue
				}
				return fmt.Errorf("conditional database scale-down: %w", err)
			}
			scaled = true
			continue
		}
		options := map[string]any{"apiVersion": "v1", "kind": "DeleteOptions", "preconditions": map[string]string{"uid": v.pod.UID, "resourceVersion": v.pod.Revision}}
		return r.kube.doJSON(ctx, http.MethodDelete, podPath, options, "application/json", nil, 5*time.Second)
	}
	return errClusterConflict
}

func replicaRecoveryBackup(backup, pg map[string]any, op, name string) bool {
	id, ok := clusterSSHStorageMetadata(backup, "postgresql.cnpg.io/v1", "Backup", "borealis")
	spec, status := nestedMap(backup, "spec"), nestedMap(backup, "status")
	instance := cleanText(nestedMap(status, "instanceID")["podName"])
	elements := anySlice(nestedMap(status, "snapshotBackupStatus")["elements"])
	if !ok || id.Name != name || nestedMap(nestedMap(backup, "metadata"), "labels")["borealis.io/operation-id"] != op ||
		nestedMap(spec, "cluster")["name"] != "borealis-postgres" || spec["method"] != "volumeSnapshot" ||
		status["phase"] != "completed" || status["method"] != "volumeSnapshot" || status["backupId"] != name ||
		nestedMap(nestedMap(pg, "status"), "instancesReportedState")[instance] == nil || len(elements) != 1 {
		return false
	}
	e, _ := elements[0].(map[string]any)
	return e["name"] == name && e["type"] == "PG_DATA"
}

func (r *kubernetesClusterStepRunner) survivingReplica(ctx context.Context, nodes []clusterControllerNode, pg map[string]any, target string, owner clusterSSHStorageIdentity) (string, error) {
	status := nestedMap(pg, "status")
	remaining := map[string]bool{}
	for _, n := range nodes {
		if n.Name != target {
			remaining[n.Name] = true
		}
	}
	if len(remaining) != 2 {
		return "", errors.New("expected two distinct survivors")
	}
	standby := ""
	reported := nestedMap(status, "instancesReportedState")
	primary := cleanText(status["currentPrimary"])
	if len(reported) != 2 || primary == "" || status["targetPrimary"] != primary || nestedMap(reported, primary)["isPrimary"] != true {
		return "", errors.New("stable surviving database primary unverified")
	}
	for name, raw := range reported {
		if !clusterSSHStorageInstanceRE.MatchString(name) {
			return "", errors.New("unrecognized surviving instance")
		}
		report, _ := raw.(map[string]any)
		if name != status["currentPrimary"] {
			if report["isPrimary"] != false {
				return "", errors.New("ambiguous surviving database roles")
			}
			standby = name
		}
		pod, err := r.removalObject(ctx, "/api/v1/namespaces/borealis/pods/"+name)
		if err != nil {
			return "", err
		}
		node := cleanText(nestedMap(pod, "spec")["nodeName"])
		id, ok := clusterSSHStorageMetadata(pod, "v1", "Pod", "borealis")
		if !ok || id.Name != name || !remaining[node] || !clusterSSHStorageOwner(pod, owner) || !nodeConditionTrue(pod, "Ready") || nestedMap(pod, "status")["phase"] != "Running" {
			return "", errors.New("surviving database Pod placement or readiness unverified")
		}
		delete(remaining, node)
		claim, err := r.removalObject(ctx, clusterSSHStorageClaimsPath+"/"+name)
		if err != nil {
			return "", err
		}
		if nestedMap(claim, "metadata")["name"] != name || !clusterSSHStorageOwner(claim, owner) {
			return "", errors.New("surviving replica claim owner mismatch")
		}
		if _, err = r.replicaVolume(ctx, claim, node, false); err != nil {
			return "", fmt.Errorf("survivor %s: %w", name, err)
		}
	}
	if standby == "" || len(remaining) != 0 {
		return "", errors.New("incomplete surviving replica set")
	}
	return standby, nil
}
