package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"strconv"
	"time"
)

// Match candidate_deployment_name in reconcile-node-workloads.py. Node
// names may contain "-candidate" themselves. Substring checks are unsafe.
func maintenanceCandidateName(role, node string) string {
	name := nodeWorkloadDeploymentName(role, node) + "-candidate"
	if len(name) <= 63 {
		return name
	}
	sum := sha256.Sum256([]byte(role + ":" + node + ":candidate"))
	return fmt.Sprintf("%.44s-candidate-%x", role, sum[:4])
}
func maintenanceCandidateLabels(l map[string]any, role, node string) bool {
	return l["app.kubernetes.io/name"] == role+"-candidate" && l["borealis.io/engine-node"] == node &&
		l["borealis.io/node-workload"] == "true" && l["borealis.io/update-candidate"] == "true" && l["borealis.io/traffic-state"] == "candidate"
}

// Candidate health is never permission to run background work. Inspect the
// selected Pod and both live templates, rejecting duplicate values.
func maintenancePassiveRole(role string, objects ...map[string]any) bool {
	key, value := "", "false"
	switch role {
	case initialControllerRole:
		key = "BOREALIS_CLUSTER_CONTROLLER_ELIGIBLE"
	case "job-scheduler":
		key = "BOREALIS_SCHEDULER_LEADERSHIP_ELIGIBLE"
	case "api-backend":
		key, value = "BOREALIS_API_BACKGROUND_LOOPS", "0"
	case "borealis-operator":
		return true // The maintenance process exposes only probes.
	default:
		return false
	}
	for _, obj := range objects {
		cs := anySlice(nestedMap(obj, "spec")["containers"])
		if len(cs) != 1 {
			return false
		}
		c, _ := cs[0].(map[string]any)
		found := false
		for _, raw := range anySlice(c["env"]) {
			kv, _ := raw.(map[string]any)
			if kv["name"] == key {
				if found || kv["value"] != value || kv["valueFrom"] != nil {
					return false
				}
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func (p initialControllerPlan) maintenancePlacement(get initialGet, role, revision string, target protectedLaunchTarget) (string, error) {
	if !textInSet(role, initialControllerRole, "api-backend", "job-scheduler", "borealis-operator") || target.Node != p.member.Name || !clusterSSHStorageName(target.PodName) || !vipScopeUUID(target.PodUID) || !clusterControllerSHARegex.MatchString(revision) {
		return "", errBootstrapPassive
	}
	path := "/api/v1/namespaces/borealis/pods/" + target.PodName
	pod, err := get(path)
	pid, ok := clusterSSHStorageMetadata(pod, "v1", "Pod", "borealis")
	if err != nil || !ok || pid.Name != target.PodName || pid.UID != target.PodUID {
		return "", errBootstrapPassive
	}
	if !maintenanceCandidateLabels(nestedMap(nestedMap(pod, "metadata"), "labels"), role, target.Node) {
		if role == initialControllerRole {
			return "", errBootstrapPassive
		}
		return p.launchPlacement(func(q string) (map[string]any, error) {
			if q == path {
				return pod, nil
			}
			return get(q)
		}, role, revision, target)
	}
	name := maintenanceCandidateName(role, target.Node)
	dep, err := get(maintenanceAPIOwnerPrefix + "deployments/" + name)
	did, ok := clusterSSHStorageMetadata(dep, "apps/v1", "Deployment", "borealis")
	if err != nil || !ok || did.Name != name {
		return "", errBootstrapPassive
	}
	if selected, err := p.selectedRole(get, role, revision, dep, pod, false, true, true); err != nil || !selected {
		return "", errBootstrapPassive
	}
	c, _ := anySlice(nestedMap(pod, "status")["containerStatuses"])[0].(map[string]any)
	live := nestedMap(c, "state")
	if _, err := time.Parse(time.RFC3339Nano, clusterSSHStorageText(nestedMap(live, "running"), "startedAt")); err != nil || len(live) != 1 {
		return "", errBootstrapPassive
	}
	return did.UID, nil
}

// The candidate is not a controller owner. It may answer health probes only.
// It has no startup claim, grant, admission, dispatch, mutation or lease path.
// The selected replacement starts independently and performs the full update
// checkpoint with its own live authority before operational work.
func (p initialControllerPlan) passiveCandidate(ctx context.Context, k *kubernetesAPIClient, t protectedLaunchTarget, update privateUpdate) (*initialControllerStartup, error) {
	verify := func(call context.Context) error {
		uid, err := p.maintenancePlacement(initialKubeReader(call, k), initialControllerRole, update.sha, t)
		if err != nil || uid != p.deploymentUID || clusterControllerEligible() {
			return errBootstrapPassive
		}
		return call.Err()
	}
	if err := verify(ctx); err != nil {
		return nil, err
	}
	s := &initialControllerStartup{kube: k, deploymentUID: p.deploymentUID}
	s.remote = func(ctx context.Context) (controllerStage, error) {
		u := update
		op, err := u.read(ctx)
		if err != nil || u.id != update.id || u.attempt != update.attempt || u.sha != update.sha || u.release != update.release || u.node != update.node ||
			u.source != update.source || !u.maintenanceStep() || verify(ctx) != nil {
			return controllerStage{}, errBootstrapPassive
		}
		r := kubernetesClusterStepRunner{kube: k, namespace: "borealis"}
		if err := r.recheckRecoveryPoint(ctx, op); err != nil {
			return controllerStage{}, err
		}
		tx, err := u.startup.pendingDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return controllerStage{}, err
		}
		defer tx.Rollback()
		var active bool
		if u.bound(ctx, tx, op) != nil || tx.QueryRowContext(ctx, `SELECT NOT pg_is_in_recovery() AND system_identifier::text=$1 AND EXISTS(
SELECT FROM engine.cluster_application_leases WHERE name=$2 AND holder<>$3 AND holder<>'' AND expires_at>extract(epoch FROM clock_timestamp()))
FROM pg_catalog.pg_control_system()`, strconv.FormatUint(p.origin.System, 10), clusterControllerLeaseName, t.PodName).Scan(&active) != nil || !active {
			return controllerStage{}, errBootstrapPassive
		}
		return controllerStage{sealed: true, claimed: true}, ctx.Err()
	}
	return s, ctx.Err()
}
