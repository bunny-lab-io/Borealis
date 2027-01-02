package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func removalReplicaFixture() (map[string]any, map[string]any, map[string]any) {
	const name = "borealis-postgres-3"
	pg := sshStorageObject("postgresql.cnpg.io/v1", "Cluster", "borealis", "borealis-postgres")
	clusterSSHStorageMap(pg, "metadata")["labels"] = map[string]any{"app.kubernetes.io/part-of": "borealis"}
	pg["spec"] = map[string]any{"instances": 2, "postgresql": map[string]any{"synchronous": requiredCNPGSynchronousPolicy()}}
	pg["status"] = map[string]any{"instances": 3, "readyInstances": 2, "currentPrimary": "borealis-postgres-1", "targetPrimary": "borealis-postgres-1", "instancesReportedState": map[string]any{"borealis-postgres-1": map[string]any{"isPrimary": true}, "borealis-postgres-2": map[string]any{"isPrimary": false}}, "instancesStatus": map[string]any{"failed": []any{name}}}
	pod := sshStorageObject("v1", "Pod", "borealis", name)
	pvc := sshStorageObject("v1", "PersistentVolumeClaim", "borealis", name)
	for _, o := range []map[string]any{pod, pvc} {
		meta := clusterSSHStorageMap(o, "metadata")
		meta["ownerReferences"] = []any{map[string]any{"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster", "name": "borealis-postgres", "uid": clusterSSHStorageMap(pg, "metadata")["uid"], "controller": true}}
		meta["labels"] = map[string]any{"cnpg.io/cluster": "borealis-postgres", "cnpg.io/instanceName": name, "app.kubernetes.io/managed-by": "cloudnative-pg"}
	}
	pod["spec"] = map[string]any{"volumes": []any{map[string]any{"name": "pgdata", "persistentVolumeClaim": map[string]any{"claimName": name}}}}
	pod["status"] = map[string]any{"phase": "Pending", "conditions": []any{map[string]any{"type": "PodScheduled", "status": "False", "reason": "Unschedulable"}}}
	labels := clusterSSHStorageMap(clusterSSHStorageMap(pvc, "metadata"), "labels")
	labels["cnpg.io/instanceRole"] = "replica"
	labels["cnpg.io/pvcRole"] = "PG_DATA"
	labels["role"] = "replica"
	clusterSSHStorageMap(pvc, "metadata")["annotations"] = map[string]any{"cnpg.io/pvcStatus": "ready"}
	return pg, pod, pvc
}

func TestRemovedReplicaRejectsUnsafeCleanup(t *testing.T) {
	for _, which := range []string{"primary", "promotion", "active", "assigned", "reported", "container", "not-pending", "claim-owner", "pod-owner", "wrong-volume", "foreign-namespace", "not-replica", "unmanaged", "deleting", "quorum", "unexpected-failure"} {
		t.Run(which, func(t *testing.T) {
			pg, pod, pvc := removalReplicaFixture()
			status := clusterSSHStorageMap(pg, "status")
			meta := clusterSSHStorageMap(pvc, "metadata")
			switch which {
			case "primary":
				status["currentPrimary"] = "borealis-postgres-3"
			case "promotion":
				status["targetPrimary"] = "borealis-postgres-3"
			case "active":
				clusterSSHStorageMap(pod, "status")["phase"] = "Running"
			case "assigned":
				clusterSSHStorageMap(pod, "spec")["nodeName"] = "some-node"
			case "reported":
				clusterSSHStorageMap(status, "instancesReportedState")["borealis-postgres-3"] = map[string]any{"isPrimary": false}
			case "container":
				clusterSSHStorageMap(pod, "status")["containerStatuses"] = []any{map[string]any{}}
			case "not-pending":
				delete(clusterSSHStorageMap(pod, "status"), "conditions")
			case "claim-owner":
				meta["ownerReferences"].([]any)[0].(map[string]any)["uid"] = newClusterUUID()
			case "pod-owner":
				delete(clusterSSHStorageMap(pod, "metadata"), "ownerReferences")
			case "wrong-volume":
				clusterSSHStorageMap(pod, "spec")["volumes"] = []any{}
			case "foreign-namespace":
				meta["namespace"] = "default"
			case "not-replica":
				clusterSSHStorageMap(meta, "labels")["cnpg.io/instanceRole"] = "primary"
			case "unmanaged":
				delete(clusterSSHStorageMap(meta, "labels"), "app.kubernetes.io/managed-by")
			case "deleting":
				meta["deletionTimestamp"] = "now"
			case "quorum":
				delete(clusterSSHStorageMap(pg, "spec"), "postgresql")
			case "unexpected-failure":
				clusterSSHStorageMap(status, "instancesStatus")["failed"] = []any{"other"}
			}
			if _, err := inactiveReplica(pg, pod, pvc, newClusterUUID()); err == nil {
				t.Fatal("unsafe retirement accepted")
			}
		})
	}
}

func TestRemovedReplicaResumesOnlyExactInterruptedDetach(t *testing.T) {
	pg, pod, pvc := removalReplicaFixture()
	op := newClusterUUID()
	v, err := inactiveReplica(pg, pod, pvc, op)
	if err != nil || v.detached {
		t.Fatalf("unexpected initial disposition: %v", err)
	}
	patch := v.detachPatch(op)
	if len(patch) != 5 || patch[0]["op"] != "test" || patch[0]["value"] != v.claim.UID || patch[1]["op"] != "test" || patch[1]["value"] != v.claim.Revision {
		t.Fatal("missing detach preconditions")
	}
	wire, _ := json.Marshal(patch)
	if strings.Contains(string(wire), "/spec") || strings.Contains(string(wire), "finalizers") {
		t.Fatal("unsafe claim mutation")
	}
	meta := clusterSSHStorageMap(pvc, "metadata")
	delete(meta, "ownerReferences")
	annotations := clusterSSHStorageMap(meta, "annotations")
	annotations["cnpg.io/pvcStatus"] = "detached"
	if _, err = inactiveReplica(pg, pod, pvc, op); err == nil {
		t.Fatal("adopted unrelated detach")
	}
	// The controller has stopped counting the detached PVC, but the
	// original unscheduled Pod still appears in instancesStatus.failed.
	clusterSSHStorageMap(pg, "status")["instances"] = 2
	annotations[removalClaimReceipt] = patch[4]["value"]
	meta["resourceVersion"] = "2"
	if resumed, err := inactiveReplica(pg, pod, pvc, op); err != nil || !resumed.detached {
		t.Fatalf("did not resume after lost acknowledgment: %v", err)
	}
	if _, err = inactiveReplica(pg, pod, pvc, newClusterUUID()); err == nil {
		t.Fatal("accepted different operation")
	}
	for _, o := range []map[string]any{pod, pvc, pg} {
		m := clusterSSHStorageMap(o, "metadata")
		old := m["uid"]
		m["uid"] = newClusterUUID()
		if _, err = inactiveReplica(pg, pod, pvc, op); err == nil {
			t.Fatal("accepted substituted resource")
		}
		m["uid"] = old
	}
}

func TestRemovedReplicaNeedsCompletedSurvivorBackup(t *testing.T) {
	pg, _, _ := removalReplicaFixture()
	op := newClusterUUID()
	const name = "cluster-backup"
	backup := sshStorageObject("postgresql.cnpg.io/v1", "Backup", "borealis", name)
	clusterSSHStorageMap(backup, "metadata")["labels"] = map[string]any{"borealis.io/operation-id": op}
	backup["spec"] = map[string]any{"method": "volumeSnapshot", "cluster": map[string]any{"name": "borealis-postgres"}}
	status := map[string]any{"phase": "completed", "method": "volumeSnapshot", "backupId": name, "instanceID": map[string]any{"podName": "borealis-postgres-2"}, "snapshotBackupStatus": map[string]any{"elements": []any{map[string]any{"name": name, "type": "PG_DATA"}}}}
	backup["status"] = status
	if !replicaRecoveryBackup(backup, pg, op, name) || replicaRecoveryBackup(backup, pg, newClusterUUID(), name) {
		t.Fatal("backup not bound to operation")
	}
	for k, v := range map[string]any{"phase": "failed", "instanceID": map[string]any{"podName": "borealis-postgres-3"}, "snapshotBackupStatus": nil, "backupId": "other"} {
		old := status[k]
		status[k] = v
		if replicaRecoveryBackup(backup, pg, op, name) {
			t.Fatalf("accepted invalid %s", k)
		}
		status[k] = old
	}
}

// CNPG still counted the old Pod as Ready after Node deletion. A size
// patch at this point selected the live, higher-serial standby for deletion.
func TestEmergencyRemovalWaitsForInactiveReplicaBeforeScale(t *testing.T) {
	for _, phase := range []string{"stale-ready", "between-pods", "no-standby"} {
		t.Run(phase, func(t *testing.T) {
			pg, _, _ := removalReplicaFixture()
			clusterSSHStorageMap(pg, "spec")["instances"] = 3
			status := clusterSSHStorageMap(pg, "status")
			delete(status, "instancesStatus")
			switch phase {
			case "stale-ready":
				status["readyInstances"] = 3
			case "between-pods":
				status["instances"] = 2
			case "no-standby":
				status["readyInstances"] = 1
			}
			var writes, reads atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method != http.MethodGet {
					writes.Add(1)
				} else {
					reads.Add(1)
				}
				json.NewEncoder(w).Encode(pg)
			}))
			defer server.Close()
			runner := &kubernetesClusterStepRunner{kube: &kubernetesAPIClient{baseURL: server.URL, token: "test", httpClient: server.Client()}, namespace: "borealis"}
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			op := clusterControllerOperation{Kind: "node_remove", CurrentStep: "scale_postgres_membership", Payload: map[string]any{"emergency": true, "target_size": 2}}
			err := runner.scaleCNPGMembership(ctx, 2, op, nil)
			if writes.Load() != 0 || reads.Load() == 0 || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("unsafe scale or premature completion writes=%d reads=%d err=%v", writes.Load(), reads.Load(), err)
			}
		})
	}
}

func TestRemovedReplicaScaleRequiresRetainedClaim(t *testing.T) {
	pg, pod, claim := removalReplicaFixture()
	op := newClusterUUID()
	spec := clusterSSHStorageMap(pg, "spec")
	spec["instances"] = 3
	v, err := inactiveReplica(pg, pod, claim, op)
	if err != nil || v.scalePatch() != nil {
		t.Fatalf("expected unscaled, managed replica: %v", err)
	}
	meta := clusterSSHStorageMap(claim, "metadata")
	delete(meta, "ownerReferences")
	annotations := clusterSSHStorageMap(meta, "annotations")
	annotations["cnpg.io/pvcStatus"] = "detached"
	annotations[removalClaimReceipt] = v.receipt(op)
	retained, err := inactiveReplica(pg, pod, claim, op)
	if err != nil {
		t.Fatal(err)
	}
	patch := retained.scalePatch()
	if len(patch) != 4 || patch[0]["path"] != "/metadata/uid" || patch[0]["value"] != v.cluster.UID || patch[1]["path"] != "/metadata/resourceVersion" || patch[1]["value"] != v.cluster.Revision || patch[2]["path"] != "/spec/instances" || patch[2]["value"] != 3 || patch[3]["op"] != "replace" || patch[3]["path"] != "/spec/instances" || patch[3]["value"] != 2 {
		t.Fatal("scale is not limited to original cluster and count")
	}
	for _, p := range patch[:3] {
		if p["op"] != "test" {
			t.Fatal("missing scale precondition")
		}
	}
	spec["nodeMaintenanceWindow"] = map[string]any{"inProgress": true, "reusePVC": true}
	if _, err = inactiveReplica(pg, pod, claim, op); err == nil {
		t.Fatal("accepted maintenance override")
	}
	delete(spec, "nodeMaintenanceWindow")
	spec["instances"] = 2
	if resumed, err := inactiveReplica(pg, pod, claim, op); err != nil || !resumed.detached {
		t.Fatal("cannot recover after scale acknowledgement loss")
	}
}

func TestRemovedReplicaDetachedCountTransition(t *testing.T) {
	pg, pod, claim := removalReplicaFixture()
	op := newClusterUUID()
	status := clusterSSHStorageMap(pg, "status")
	spec := clusterSSHStorageMap(pg, "spec")
	spec["instances"] = 3
	initial, err := inactiveReplica(pg, pod, claim, op)
	if err != nil {
		t.Fatal(err)
	}
	status["instances"] = 2
	if _, err = inactiveReplica(pg, pod, claim, op); err == nil {
		t.Fatal("two instances without detach receipt")
	}
	meta := clusterSSHStorageMap(claim, "metadata")
	delete(meta, "ownerReferences")
	annotations := clusterSSHStorageMap(meta, "annotations")
	annotations["cnpg.io/pvcStatus"] = "detached"
	annotations[removalClaimReceipt] = initial.receipt(op)
	clusterSSHStorageMap(pg, "metadata")["resourceVersion"] = "next"
	v, err := inactiveReplica(pg, pod, claim, op)
	if err != nil || !v.detached || v.scalePatch()[1]["value"] != "next" {
		t.Fatalf("failed to refresh detached replica: %v", err)
	}
	spec["instances"] = 2
	if _, err = inactiveReplica(pg, pod, claim, op); err != nil {
		t.Fatal(err)
	}
	status["instances"] = 1
	if _, err = inactiveReplica(pg, pod, claim, op); err == nil {
		t.Fatal("accepted missing survivor")
	}
}

func TestRemovedReplicaConditionalScaleBudget(t *testing.T) {
	for _, code := range []int{403, 404, 409, 422, 429, 500} {
		err := &kubernetesAPIError{StatusCode: code}
		if refreshReplicaScale(err, "") != (code == 409 || code == 422) || refreshReplicaScale(err, "already-refreshed") {
			t.Fatalf("incorrect refresh policy for %d", code)
		}
	}
	if refreshReplicaScale(context.DeadlineExceeded, "") {
		t.Fatal("replayed uncertain request")
	}
}

// A failed Pod can outlive both the PVC detach and scale acknowledgement.
// The runner must route both observations through guarded cleanup, even
// after restart. Missing removal authority must prevent all writes.
func TestEmergencyRemovalDoesNotSettleOnCountAlone(t *testing.T) {
	for _, desired := range []int{3, 2} {
		pg, _, _ := removalReplicaFixture()
		clusterSSHStorageMap(pg, "status")["instances"] = 2
		clusterSSHStorageMap(pg, "spec")["instances"] = desired
		var writes atomic.Int64
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method != http.MethodGet {
				writes.Add(1)
			}
			json.NewEncoder(w).Encode(pg)
		}))
		runner := &kubernetesClusterStepRunner{kube: &kubernetesAPIClient{baseURL: server.URL, token: "test", httpClient: server.Client()}, namespace: "borealis"}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		op := clusterControllerOperation{Kind: "node_remove", CurrentStep: "scale_postgres_membership", Payload: map[string]any{"emergency": true, "target_size": 2}}
		err := runner.scaleCNPGMembership(ctx, 2, op, nil)
		cancel()
		server.Close()
		if writes.Load() != 0 || !errors.Is(err, errClusterConflict) || !strings.Contains(err.Error(), "preserve removed Engine database claim") {
			t.Fatalf("desired %d: expected guarded cleanup, writes=%d err=%v", desired, writes.Load(), err)
		}
	}
}
