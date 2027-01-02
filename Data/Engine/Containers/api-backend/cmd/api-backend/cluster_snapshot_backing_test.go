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
)

// Reproduce the RC12 AlreadyExists response with both CSI Ready flags still set.
// All UIDs and backing objects are disposable fixtures.
func recoveryFixture(t *testing.T) (clusterControllerOperation, map[string]map[string]any, string, string) {
	t.Helper()
	return recoveryFixtureFor(t, newClusterUUID())
}

func recoveryFixtureFor(t *testing.T, id string) (clusterControllerOperation, map[string]map[string]any, string, string) {
	t.Helper()
	f := newSSHStorageFixture(t, false)
	o := f.objects
	op := clusterControllerOperation{ID: id, Attempt: 1, Kind: "engine_update", CurrentStep: "pre_change_snapshot", Payload: map[string]any{}}
	name := clusterActionJobName(op.ID, "attempt:1:snapshot")
	src := "borealis-postgres-1"
	m := func(x map[string]any) map[string]any { return clusterSSHStorageMap(x, "metadata") }
	pg := o[clusterSSHStoragePostgresPath]
	clusterSSHStorageMap(pg, "status")["instancesReportedState"] = map[string]any{src: map[string]any{"isPrimary": true}}
	b := sshStorageObject("postgresql.cnpg.io/v1", "Backup", "borealis", name)
	m(b)["labels"] = map[string]any{"borealis.io/operation-id": op.ID}
	b["spec"] = map[string]any{"method": "volumeSnapshot", "cluster": map[string]any{"name": "borealis-postgres"}}
	b["status"] = map[string]any{"phase": "completed", "method": "volumeSnapshot", "backupId": name, "instanceID": map[string]any{"podName": src}, "snapshotBackupStatus": map[string]any{"elements": []any{map[string]any{"type": "PG_DATA", "name": name}}}}
	o[recoveryBackups+name] = b
	s := sshStorageObject("snapshot.storage.k8s.io/v1", "VolumeSnapshot", "borealis", name)
	uid := m(s)["uid"].(string)
	m(s)["ownerReferences"] = []any{map[string]any{"kind": "Backup", "apiVersion": b["apiVersion"], "controller": true, "name": name, "uid": m(b)["uid"]}}
	class := "borealis-longhorn-snapshot"
	content := "snapcontent-" + uid
	point := "snapshot-" + uid
	s["spec"] = map[string]any{"source": map[string]any{"persistentVolumeClaimName": src}, "volumeSnapshotClassName": class}
	s["status"] = map[string]any{"readyToUse": true, "boundVolumeSnapshotContentName": content}
	o[recoverySnapshots+name] = s
	claim := f.claim(1)
	vol := f.volume(1)
	volume := m(vol)["name"].(string)
	m(claim)["uid"] = strings.TrimPrefix(volume, "pvc-")
	clusterSSHStorageMap(clusterSSHStorageMap(f.pv(1), "spec"), "claimRef")["uid"] = m(claim)["uid"]
	o[clusterSSHStorageClaimsPath+"/"+src] = claim
	c := sshStorageObject("snapshot.storage.k8s.io/v1", "VolumeSnapshotContent", "", content)
	c["spec"] = map[string]any{"driver": clusterLonghornCSIDriver, "source": map[string]any{"volumeHandle": volume}, "volumeSnapshotClassName": class, "volumeSnapshotRef": map[string]any{"name": name, "kind": s["kind"], "apiVersion": s["apiVersion"], "namespace": "borealis", "uid": uid}}
	c["status"] = map[string]any{"readyToUse": true, "snapshotHandle": "snap://" + volume + "/" + point}
	o[recoveryContents+content] = c
	engine := volume + "-e-0"
	replica := sshStorageReplica(f, 1, 0)
	spec := clusterSSHStorageMap(replica, "spec")
	spec["active"], spec["engineName"], spec["healthyAt"], spec["failedAt"] = true, engine, "2026-12-29T02:29:00Z", ""
	clusterSSHStorageMap(replica, "status")["currentState"] = "running"
	l := sshStorageObject("longhorn.io/v1beta2", "Snapshot", "longhorn-system", point)
	m(l)["ownerReferences"] = m(replica)["ownerReferences"]
	l["spec"] = map[string]any{"volume": volume}
	l["status"] = map[string]any{"readyToUse": true, "markRemoved": false}
	o[recoveryLonghorn+"snapshots/"+point] = l
	e := sshStorageObject("longhorn.io/v1beta2", "Engine", "longhorn-system", engine)
	m(e)["ownerReferences"] = m(replica)["ownerReferences"]
	e["spec"] = map[string]any{"active": true, "volumeName": volume}
	e["status"] = map[string]any{"currentState": "running", "snapshotsError": "", "snapshots": map[string]any{"volume-head": map[string]any{"name": "volume-head"}, point: map[string]any{"name": point, "removed": false}}}
	o[recoveryLonghorn+"engines/"+engine] = e
	return op, o, point, engine
}

func TestRecoveryPointReconciliation(t *testing.T) {
	for _, test := range []string{"present", "missing", "removed", "unbound", "foreign", "wrong-engine", "ambiguous", "transient", "unknown", "changed", "failed"} {
		t.Run(test, func(t *testing.T) {
			op, objects, point, engine := recoveryFixture(t)
			name := clusterActionJobName(op.ID, "attempt:1:snapshot")
			snapshotPath := recoveryLonghorn + "snapshots/" + point
			enginePath := recoveryLonghorn + "engines/" + engine
			backup := objects[recoveryBackups+name]
			content := objects[recoveryContents+strings.Replace(point, "snapshot-", "snapcontent-", 1)]
			switch test {
			case "missing":
				delete(objects, snapshotPath)
			case "removed":
				clusterSSHStorageMap(clusterSSHStorageMap(clusterSSHStorageMap(objects[enginePath], "status"), "snapshots"), point)["removed"] = true
			case "unbound":
				clusterSSHStorageMap(clusterSSHStorageMap(content, "spec"), "volumeSnapshotRef")["uid"] = newClusterUUID()
			case "foreign":
				clusterSSHStorageMap(clusterSSHStorageMap(backup, "metadata"), "labels")["borealis.io/operation-id"] = newClusterUUID()
			case "wrong-engine":
				clusterSSHStorageMap(objects[enginePath], "spec")["volumeName"] = "another"
			case "failed":
				clusterSSHStorageMap(backup, "status")["phase"] = "failed"
			case "ambiguous":
				list := objects[clusterSSHStorageReplicasPath(strings.TrimSuffix(engine, "-e-0"))]
				list["items"] = append(anySlice(list["items"]), anySlice(list["items"])[0])
			}
			var posts, reads, engineReads atomic.Int32
			h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == "POST" && r.URL.Path == strings.TrimSuffix(recoveryBackups, "/") {
					posts.Add(1)
					w.WriteHeader(409)
					return
				}
				if r.Method != "GET" {
					t.Error("unexpected mutation")
					w.WriteHeader(403)
					return
				}
				if r.URL.Path == recoveryBackups+name {
					reads.Add(1)
				}
				if r.URL.Path == enginePath {
					n := engineReads.Add(1)
					if test == "transient" && n == 1 {
						w.WriteHeader(503)
						return
					}
					if test == "unknown" {
						w.WriteHeader(403)
						return
					}
				}
				item := objects[r.RequestURI]
				if item == nil {
					w.WriteHeader(404)
					return
				}
				_ = json.NewEncoder(w).Encode(item)
			}))
			defer h.Close()
			runner := &kubernetesClusterStepRunner{namespace: "borealis", kube: &kubernetesAPIClient{baseURL: h.URL, httpClient: h.Client()}}
			ctx := context.Background()
			err := runner.createCNPGBackup(ctx, op)
			if posts.Load() != 1 || reads.Load() != 1 {
				t.Fatal("write or backup observation repeated")
			}
			if test != "present" && test != "transient" && test != "changed" {
				if err == nil || op.Payload[snapshotReceiptKey] != nil {
					t.Fatal("unusable backing accepted")
				}
				if test == "missing" && (!strings.Contains(err.Error(), "missing") || errors.Is(err, errBackingPending)) {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			op.Attempt++
			op.CurrentStep = "expand_schema"
			if test == "changed" {
				clusterSSHStorageMap(content, "metadata")["uid"] = newClusterUUID()
			}
			if err := runner.recheckRecoveryPoint(ctx, op); (err != nil) != (test == "changed") {
				t.Fatal("resume", err)
			}
			delete(objects, snapshotPath)
			if err := runner.Run(ctx, op, clusterControllerStep{Name: op.CurrentStep}, nil); err == nil || !strings.Contains(err.Error(), "pre-change recovery check") {
				t.Fatal("lost backing reached schema step", err)
			}
			if posts.Load() != 1 {
				t.Fatal("reissued write")
			}
		})
	}
}

func TestRecoveryPointBoundaries(t *testing.T) {
	for kind, steps := range map[string][]string{"node_remove": {"prepare_postgres_removal"}, "postgres_switchover": {"postgres_role_change"}, "engine_update": {"expand_schema", "finalize_schema", "node:id:promote_candidate"}, "k3s_update": {"node:id:apply_k3s_upgrade"}} {
		for _, step := range steps {
			if !snapshotBoundary(clusterControllerOperation{Kind: kind}, step) {
				t.Fatal(kind, step)
			}
		}
	}
	if snapshotBoundary(clusterControllerOperation{Kind: "postgres_emergency_failover"}, "postgres_role_change") || snapshotBoundary(clusterControllerOperation{Kind: "engine_update"}, "verify_cluster") {
		t.Fatal("unexpected recovery dependency")
	}
}
