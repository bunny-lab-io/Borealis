package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestClusterSSHSourceBrokerPostgresAuthorityAndPrivateTransfer(t *testing.T) {
	t.Run("handler cancellation scope", testClusterSSHSourceBrokerPostgresHandlerLifecycle)
	t.Run("worker storage failure history", func(t *testing.T) {
		f := newSSHPreparationAuthorityFixtureForTopology(t, false)
		expired, cancel := context.WithCancel(f.ctx)
		cancel()
		f.c.store.recordSSHWorkerStorageFailure(expired, f.lease, "final storage inventory")
		stale := f.lease
		stale.Generation--
		f.c.store.recordSSHWorkerStorageFailure(expired, stale, "final target capacity")
		var n int
		var message string
		if err := f.c.store.db.QueryRowContext(f.ctx, `SELECT count(*),COALESCE(max(message),'') FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='ssh_worker_storage_blocked'`, f.op.ID).Scan(&n, &message); err != nil || n != 1 || message != "Preparation worker storage check stopped during final storage inventory." {
			t.Fatalf("worker history mismatch: count=%d message=%q err=%v", n, message, err)
		}
	})
	t.Run("qualification source failure history", func(t *testing.T) {
		f := newSSHQualificationFixture(t, false)
		work, err := f.c.store.claimClusterSSHQualification(f.ctx, f.op.ID, newClusterUUID())
		if err != nil || len(work.Claims) != 2 {
			t.Fatal("paired qualification claim", err)
		}
		lease := work.Claims[0].Lease
		const phase = "source network observation: authority after Job completion"
		f.c.store.recordSSHWorkerStorageFailure(f.ctx, lease, phase)
		lease.Generation--
		f.c.store.recordSSHWorkerStorageFailure(f.ctx, lease, phase)
		var n int
		if err := f.c.store.db.QueryRowContext(f.ctx, `SELECT count(*) FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='ssh_worker_storage_blocked' AND state='waiting' AND message=$2`, f.op.ID, "Host readiness check stopped during "+phase+".").Scan(&n); err != nil || n != 1 {
			t.Fatalf("qualification history: %d %v", n, err)
		}
	})
	runSSHBrokerPostgresCases(t, []string{
		"expansion",
		"replacement",
		"qualification",
		"qualification storage read failed",
		"absent CNPG config",
		"controller changed",
		"worker expired",
		"credential removed",
		"Aegis locked",
		"Secret UID changed",
		"Secret revision changed",
		"excluded Secret data changed",
		"storage revision changed",
		"storage placement changed during Job",
	})
}

func TestClusterSSHSourceBrokerPostgresLonghornPlacement(t *testing.T) {
	runSSHBrokerPostgresCases(t, []string{
		"instance memory bounds changed during Job",
		"instance CPU percentage changed during Job",
		"instance policy changed during Job",
		"instance owner changed during Job",
		"instance CPU input changed during Job",
		"plugin main bounds changed during Job",
		"plugin registrar bounds changed during Job",
		"plugin liveness bounds changed during Job",
		"plugin placement changed during Job",
		"driver main bounds changed during Job",
		"driver wait bounds changed during Job",
		"driver replicas changed during Job",
		"driver placement changed during Job",
		"UI resource bounds changed during Job",
		"UI replicas changed during Job",
		"UI placement changed during Job",
		"manager resource bounds changed during Job",
		"prepull resource bounds changed during Job",
		"manager placement changed during Job",
	})
}

func TestClusterSSHSourceBrokerPostgresCSIControllers(t *testing.T) {
	runSSHBrokerPostgresCases(t, []string{
		"snapshotter bounds changed during Job",
		"snapshotter replicas changed during Job",
		"snapshotter placement changed during Job",
		"resizer bounds changed during Job",
		"resizer replicas changed during Job",
		"resizer placement changed during Job",
		"provisioner bounds changed during Job",
		"provisioner replicas changed during Job",
		"provisioner placement changed during Job",
		"attacher bounds changed during Job",
		"attacher replicas changed during Job",
		"attacher placement changed during Job",
		"Longhorn CSI changed during Job",
		"Longhorn provisioner runtime changed during Job",
		"Longhorn provisioner owner changed during Job",
		"Longhorn resizer runtime changed during Job",
		"Longhorn resizer owner changed during Job",
		"Longhorn snapshotter runtime changed during Job",
		"Longhorn snapshotter owner changed during Job",
		"Longhorn csi-attacher startup changed during Job",
		"Longhorn csi-provisioner startup changed during Job",
		"Longhorn csi-resizer startup changed during Job",
		"Longhorn csi-snapshotter startup changed during Job",
		"Longhorn csi-attacher socket changed during Job",
		"Longhorn csi-provisioner socket changed during Job",
		"Longhorn csi-resizer socket changed during Job",
		"Longhorn csi-snapshotter socket changed during Job",
		"Longhorn attacher runtime changed during Job",
		"Longhorn attacher owner changed during Job",
	})
}

func TestClusterSSHSourceBrokerPostgresSystemWorkloads(t *testing.T) {
	runSSHBrokerPostgresCases(t, []string{
		"kube-vip resource bounds changed during Job",
		"kube-vip placement changed during Job",
		"cainjector resource bounds changed during Job",
		"cainjector replicas changed during Job",
		"webhook resource bounds changed during Job",
		"webhook replicas changed during Job",
		"cert-manager resource bounds changed during Job",
		"cert-manager replicas changed during Job",
		"snapshot resource bounds changed during Job",
		"snapshot replicas changed during Job",
		"upgrade resource bounds changed during Job",
		"upgrade replicas changed during Job",
		"CNPG resource bounds changed during Job",
		"CNPG replicas changed during Job",
		"cert-manager runtime changed during Job",
		"cert-manager owner changed during Job",
		"snapshot runtime changed during Job",
		"snapshot owner changed during Job",
		"CNPG runtime changed during Job",
		"CNPG owner changed during Job",
		"upgrade runtime changed during Job",
		"upgrade owner changed during Job",
		"cert-manager solver changed during Job",
		"CNPG configuration changed during Job",
		"kube-vip runtime changed during Job",
		"kube-vip Pod replaced during Job",
		"kube-vip image changed during Job",
		"kube-vip interface mismatch",
		"snapshot image changed during Job",
		"upgrade kubectl changed during Job",
	})
}

func TestClusterSSHSourceBrokerPostgresApplicationWorkloads(t *testing.T) {
	runSSHBrokerPostgresCases(t, []string{
		"worker census changed during Job",
		"worker policy changed during Job",
		"worker resources changed during Job",
		"worker identity changed during Job",
		"worker set changed during Job",
		"postgres resources changed during Job",
		"application resources changed during Job",
		"bootstrap image changed during Job",
	})
}

func TestClusterSSHSourceBrokerPostgresStorageRuntime(t *testing.T) {
	runSSHBrokerPostgresCases(t, []string{
		"native CSI peer changed during Job",
		"native CSI socket changed during Job",
		"native CSI ancestry changed during Job",
		"native executable digest changed during Job",
		"native kubelet root mismatch",
		"native kubelet process changed during Job",
		"Longhorn replica images changed during Job",
		"Longhorn volume images changed during Job",
		"Longhorn manager runtime changed during Job",
		"Longhorn share runtime changed during Job",
		"Longhorn manager Pod replaced during Job",
		"Longhorn driver runtime changed during Job",
		"Longhorn driver init changed during Job",
		"Longhorn driver owner changed during Job",
		"Longhorn UI runtime changed during Job",
		"Longhorn UI owner changed during Job",
		"Longhorn UI changed during Job",
		"Longhorn manager setting changed during Job",
	})
}

func runSSHBrokerPostgresCases(t *testing.T, modes []string) {
	t.Helper()
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			f := newSSHPreparationAuthorityFixtureForTopology(t, mode == "replacement")
			qualification := mode == "qualification" || mode == "qualification storage read failed"
			if qualification {
				f.exec(t, `UPDATE engine.cluster_operations SET state='waiting',current_step='qualify_ssh_targets' WHERE id=$1`, f.op.ID)
				f.exec(t, `UPDATE engine.cluster_onboarding_targets SET state='queued',current_step='inspection_complete',lease_holder='',lease_expires_at=0,lease_generation=inspected_generation WHERE operation_id=$1`, f.op.ID)
				work, err := f.c.store.claimClusterSSHQualification(f.ctx, f.op.ID, newClusterUUID())
				if err != nil {
					t.Fatal(err)
				}
				f.lease, f.sealed = work.Claims[0].Lease, work.Claims[0].Sealed
			}
			f.c.store.db.SetMaxOpenConns(1)
			current, err := f.read(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			storage := newSSHStorageFixtureForAuthority(t, current)
			sshSiteWorkerPopulate(t, storage)
			// Schema/seed setup has its own 15-second context. Two fresh reads
			// each retain the production 45-second bound within this test scope.
			exerciseCtx, stopExercise := context.WithTimeout(context.Background(), 2*45*time.Second)
			defer stopExercise()
			f.ctx = exerciseCtx
			if mode == "kube-vip interface mismatch" {
				sshKubeVIPEnv(storage, "vip_interface")["value"] = "ens19"
			}
			before := f.events(t)
			var jobs, secretReads atomic.Int64
			var changed atomic.Bool
			var mu sync.Mutex
			var job map[string]any
			podUID := newClusterUUID()
			kubernetes := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				// The joined authority heartbeat may independently borrow this one
				// connection. A bounded acquisition proves the request released its
				// connection before HTTP, without mistaking a short heartbeat for a leak.
				probeCtx, stop := context.WithTimeout(r.Context(), time.Second)
				connection, probeErr := f.c.store.db.Conn(probeCtx)
				if connection != nil {
					if connection.Close() != nil {
						t.Error("pool probe release")
					}
				}
				stop()
				if probeErr != nil && r.Context().Err() == nil {
					t.Error("database connection unavailable during Kubernetes request")
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				if r.Method == "GET" {
					if mode == "qualification storage read failed" && r.URL.Path == clusterSSHWorkerSecretPath {
						http.Error(w, "private fixture response", http.StatusServiceUnavailable)
						return
					}
					if mode == "absent CNPG config" && clusterSSHCNPGOptionalConfigPath(r.URL.Path) {
						kind := "configmaps"
						if r.URL.Path == clusterSSHCNPGSecretPath {
							kind = "secrets"
						}
						w.WriteHeader(http.StatusNotFound)
						_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": "v1", "kind": "Status", "status": "Failure", "reason": "NotFound", "code": 404, "details": map[string]any{"kind": kind, "name": "cnpg-controller-manager-config"}})
						return
					}
					if object, ok := storage.objects[r.URL.RequestURI()]; ok && r.URL.Path != "/api/v1/nodes" && r.URL.Path != "/api/v1/namespaces/kube-system" {
						if mode == "storage revision changed" && changed.Load() {
							clusterSSHStorageMap(storage.volume(0), "metadata")["resourceVersion"] = "2"
						}
						_ = json.NewEncoder(w).Encode(object)
						return
					}
					switch r.URL.Path {
					case "/api/v1/nodes":
						items := make([]any, 0, len(current.Source.Members))
						for _, member := range current.Source.Members {
							items = append(items, sshSourceKubernetesFixture(member))
						}
						_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
						return
					case "/api/v1/namespaces/kube-system":
						_ = json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]any{"uid": current.Source.KubeSystemUID}})
						return
					case clusterSSHRuntimeSecretPath:
						secretReads.Add(1)
						value := sshPreparationSecretFixture()
						if changed.Load() {
							switch mode {
							case "Secret UID changed":
								value["metadata"].(map[string]any)["uid"] = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
							case "Secret revision changed":
								value["metadata"].(map[string]any)["resourceVersion"] = "changed-revision"
							case "excluded Secret data changed":
								value["data"].(map[string]string)["BOREALIS_REPO_ROOT"] = base64.StdEncoding.EncodeToString([]byte("/changed"))
							}
						}
						_ = json.NewEncoder(w).Encode(value)
						return
					}
				}
				if r.Method == "POST" && r.URL.Path == "/apis/batch/v1/namespaces/borealis/jobs" {
					jobs.Add(1)
					job = nil
					if json.NewDecoder(r.Body).Decode(&job) != nil {
						t.Error("Job decode")
						w.WriteHeader(500)
						return
					}
					job["metadata"].(map[string]any)["uid"] = newClusterUUID()
					job["status"] = map[string]any{"succeeded": 1, "conditions": []any{map[string]any{"type": "Complete", "status": "True"}}}
					switch mode {
					case "cainjector resource bounds changed during Job":
						clusterSSHStorageMap(clusterSSHStorageMap(sshCertManagerContainer(storage, "cert-manager-cainjector"), "resources"), "limits")["memory"] = "128Mi"
					case "cainjector replicas changed during Job":
						clusterSSHStorageMap(storage.objects[clusterSSHCertManagerDeploymentPrefix+"cert-manager-cainjector"], "spec")["replicas"] = 2
					case "webhook resource bounds changed during Job":
						clusterSSHStorageMap(clusterSSHStorageMap(sshCertManagerContainer(storage, "cert-manager-webhook"), "resources"), "limits")["memory"] = "128Mi"
					case "webhook replicas changed during Job":
						clusterSSHStorageMap(storage.objects[clusterSSHCertManagerDeploymentPrefix+"cert-manager-webhook"], "spec")["replicas"] = 2
					case "cert-manager resource bounds changed during Job":
						clusterSSHStorageMap(clusterSSHStorageMap(sshCertManagerContainer(storage, "cert-manager"), "resources"), "limits")["memory"] = "128Mi"
					case "cert-manager replicas changed during Job":
						clusterSSHStorageMap(storage.objects[clusterSSHCertManagerDeploymentPrefix+"cert-manager"], "spec")["replicas"] = 2
					case "snapshot resource bounds changed during Job":
						clusterSSHStorageMap(clusterSSHStorageMap(sshSnapshotControllerContainer(storage), "resources"), "limits")["memory"] = "256Mi"
					case "snapshot replicas changed during Job":
						clusterSSHStorageMap(storage.objects[clusterSSHSnapshotControllerPath], "spec")["replicas"] = 3
					case "upgrade resource bounds changed during Job":
						clusterSSHStorageMap(clusterSSHStorageMap(sshSystemUpgradeSpec(storage)["containers"].([]any)[0].(map[string]any), "resources"), "limits")["memory"] = "256Mi"
					case "upgrade replicas changed during Job":
						clusterSSHStorageMap(storage.objects[clusterSSHSystemUpgradePath], "spec")["replicas"] = 2
					case "CNPG resource bounds changed during Job":
						clusterSSHStorageMap(clusterSSHStorageMap(sshCNPGOperatorContainer(storage), "resources"), "limits")["memory"] = "300Mi"
					case "CNPG replicas changed during Job":
						clusterSSHStorageMap(storage.objects[clusterSSHCNPGOperatorPath], "spec")["replicas"] = 2
					case "worker census changed during Job":
						key := "census-" + newClusterUUID()
						f.exec(t, `INSERT INTO engine.job_scheduler_work_items(dedupe_key,kind,site_id,lane,payload_json,status,available_at,created_at,updated_at) VALUES($1,'test',1000000000,'test','{}','queued',0,0,0)`, key)
						t.Cleanup(func() {
							cleanupCtx, stopCleanup := context.WithTimeout(context.Background(), 10*time.Second)
							defer stopCleanup()
							cleanupFixture := f
							cleanupFixture.ctx = cleanupCtx
							cleanupFixture.exec(t, `DELETE FROM engine.job_scheduler_work_items WHERE dedupe_key=$1`, key)
						})
					case "worker policy changed during Job":
						clusterSSHStorageMap(storage.objects[clusterSSHWorkerSecretPath], "data")["BOREALIS_SITE_WORKER_RESOURCE_PROFILE"] = "bGFyZ2U="
					case "worker resources changed during Job":
						pod := sshSiteWorkerPod(storage, 0)
						for _, group := range []struct{ part, key string }{{"spec", "containers"}, {"spec", "initContainers"}, {"status", "containerStatuses"}, {"status", "initContainerStatuses"}} {
							container := clusterSSHStorageMap(pod, group.part)[group.key].([]any)[0].(map[string]any)
							clusterSSHStorageMap(clusterSSHStorageMap(container, "resources"), "limits")["cpu"] = "1"
						}
					case "worker identity changed during Job":
						clusterSSHStorageMap(sshSiteWorkerPod(storage, 0), "metadata")["uid"] = newClusterUUID()
					case "worker set changed during Job":
						storage.objects[clusterSSHSiteWorkerPodsPath(current.Source.Members[0].Name)]["items"] = []any{}
					case "postgres resources changed during Job":
						clusterSSHStorageMap(clusterSSHStorageMap(clusterSSHStorageMap(storage.objects[clusterSSHStoragePostgresPath], "spec"), "resources"), "limits")["memory"] = "5Gi"
					case "application resources changed during Job":
						container := sshApplicationSpec(storage)["containers"].([]any)[0].(map[string]any)
						clusterSSHStorageMap(clusterSSHStorageMap(container, "resources"), "limits")["memory"] = "256Mi"
					case "CNPG configuration changed during Job":
						clusterSSHStorageMap(storage.objects[clusterSSHCNPGSecretPath], "metadata")["resourceVersion"] = "2"
					case "Longhorn replica images changed during Job":
						r := sshStorageReplica(storage, 0, 0)
						image := "docker.io/longhornio/longhorn-engine@" + sshLonghornDriverPin("longhorn-engine").ManifestDigest
						clusterSSHStorageMap(r, "spec")["image"] = image
						clusterSSHStorageMap(r, "status")["currentImage"] = image
					case "Longhorn volume images changed during Job":
						image := "docker.io/longhornio/longhorn-engine@" + sshLonghornDriverPin("longhorn-engine").ManifestDigest
						clusterSSHStorageMap(storage.volume(0), "spec")["image"] = image
						clusterSSHStorageMap(storage.volume(0), "status")["currentImage"] = image
					case "Longhorn manager runtime changed during Job":
						sshLonghornManagerRuntime(storage, 0)["imageID"] = "docker.io/longhornio/longhorn-manager@" + sshLonghornDriverPin("longhorn-manager").IndexDigest
					case "Longhorn share runtime changed during Job":
						sshLonghornManagerShareRuntime(storage, 0)["imageID"] = "docker.io/longhornio/longhorn-share-manager@" + sshLonghornDriverPin("longhorn-share-manager").IndexDigest
					case "Longhorn manager Pod replaced during Job":
						clusterSSHStorageMap(sshLonghornManagerPod(storage, 0), "metadata")["uid"] = newClusterUUID()
					case "driver main bounds changed during Job":
						clusterSSHStorageMap(clusterSSHStorageMap(sshLonghornDriverContainer(storage), "resources"), "limits")["cpu"] = "91m"
					case "driver wait bounds changed during Job":
						c := sshLonghornDriverSpec(storage)["initContainers"].([]any)[0].(map[string]any)
						clusterSSHStorageMap(clusterSSHStorageMap(c, "resources"), "limits")["cpu"] = "41m"
					case "driver replicas changed during Job":
						clusterSSHStorageMap(storage.objects[clusterSSHLonghornDriverPath], "spec")["replicas"] = 2
					case "driver placement changed during Job":
						sshLonghornDriverSpec(storage)["priorityClassName"] = "other"
					case "plugin main bounds changed during Job":
						clusterSSHStorageMap(clusterSSHStorageMap(sshLonghornPluginResourceSpec(storage)["containers"].([]any)[0].(map[string]any), "resources"), "limits")["cpu"] = "64"
					case "plugin registrar bounds changed during Job":
						clusterSSHStorageMap(clusterSSHStorageMap(sshLonghornPluginResourceSpec(storage)["containers"].([]any)[1].(map[string]any), "resources"), "limits")["cpu"] = "64"
					case "plugin liveness bounds changed during Job":
						clusterSSHStorageMap(clusterSSHStorageMap(sshLonghornPluginResourceSpec(storage)["containers"].([]any)[2].(map[string]any), "resources"), "limits")["cpu"] = "64"
					case "plugin placement changed during Job":
						sshLonghornPluginResourceSpec(storage)["priorityClassName"] = "other"
					case "snapshotter bounds changed during Job":
						clusterSSHStorageMap(clusterSSHStorageMap(sshLonghornSnapshotterContainer(storage), "resources"), "limits")["cpu"] = "241m"
					case "snapshotter replicas changed during Job":
						clusterSSHStorageMap(storage.objects[clusterSSHLonghornSnapshotter.deploymentPath()], "spec")["replicas"] = 4
					case "snapshotter placement changed during Job":
						sshLonghornSnapshotterSpec(storage)["priorityClassName"] = "other"
					case "resizer bounds changed during Job":
						clusterSSHStorageMap(clusterSSHStorageMap(sshLonghornResizerContainer(storage), "resources"), "limits")["cpu"] = "201m"
					case "resizer replicas changed during Job":
						clusterSSHStorageMap(storage.objects[clusterSSHLonghornResizer.deploymentPath()], "spec")["replicas"] = 4
					case "resizer placement changed during Job":
						sshLonghornResizerSpec(storage)["priorityClassName"] = "other"
					case "provisioner bounds changed during Job":
						clusterSSHStorageMap(clusterSSHStorageMap(sshLonghornProvisionerContainer(storage), "resources"), "limits")["cpu"] = "161m"
					case "provisioner replicas changed during Job":
						clusterSSHStorageMap(storage.objects[clusterSSHLonghornProvisioner.deploymentPath()], "spec")["replicas"] = 4
					case "provisioner placement changed during Job":
						sshLonghornProvisionerSpec(storage)["priorityClassName"] = "other"
					case "attacher bounds changed during Job":
						clusterSSHStorageMap(clusterSSHStorageMap(sshLonghornAttacherContainer(storage), "resources"), "limits")["cpu"] = "121m"
					case "attacher replicas changed during Job":
						clusterSSHStorageMap(storage.objects[clusterSSHLonghornAttacherPath], "spec")["replicas"] = 4
					case "attacher placement changed during Job":
						sshLonghornAttacherSpec(storage)["priorityClassName"] = "other"
					case "UI resource bounds changed during Job":
						clusterSSHStorageMap(clusterSSHStorageMap(sshLonghornUIContainer(storage), "resources"), "limits")["cpu"] = "81m"
					case "UI replicas changed during Job":
						clusterSSHStorageMap(storage.objects[clusterSSHLonghornUIPath], "spec")["replicas"] = 3
					case "UI placement changed during Job":
						sshLonghornUISpec(storage)["priorityClassName"] = "other"
					case "manager resource bounds changed during Job", "prepull resource bounds changed during Job":
						index := 0
						if mode == "prepull resource bounds changed during Job" {
							index = 1
						}
						c := sshLonghornManagerSpec(storage)["containers"].([]any)[index].(map[string]any)
						clusterSSHStorageMap(clusterSSHStorageMap(c, "resources"), "limits")["cpu"] = "64"
					case "manager placement changed during Job":
						sshLonghornManagerSpec(storage)["priorityClassName"] = "other"
					case "kube-vip resource bounds changed during Job":
						clusterSSHStorageMap(clusterSSHStorageMap(sshKubeVIPContainer(storage), "resources"), "limits")["cpu"] = "300m"
					case "kube-vip placement changed during Job":
						clusterSSHStorageMap(sshKubeVIPSpec(storage), "nodeSelector")["borealis.io/edge-eligible"] = "false"
					case "kube-vip runtime changed during Job":
						sshKubeVIPRuntime(storage, 0)["imageID"] = sshKubeVIPPin().Reference
					case "kube-vip Pod replaced during Job":
						clusterSSHStorageMap(sshKubeVIPPod(storage, 0), "metadata")["uid"] = newClusterUUID()
					case "kube-vip image changed during Job":
						sshKubeVIPContainer(storage)["image"] = clusterSSHKubeVIPRepository + "@" + sshKubeVIPPin().ManifestDigest
					case "snapshot image changed during Job":
						sshSnapshotControllerContainer(storage)["image"] = clusterSSHSnapshotControllerRepository + "@" + sshSnapshotControllerPin().ManifestDigest
					case "cert-manager runtime changed during Job":
						clusterSSHStorageMap(sshCertManagerRuntimePod(storage, "cert-manager", 0), "status")["containerStatuses"].([]any)[0].(map[string]any)["imageID"] = "quay.io/jetstack/cert-manager-controller@" + sshCertManagerPin("controller").ManifestDigest
					case "cert-manager owner changed during Job":
						clusterSSHStorageMap(sshCertManagerRuntimePod(storage, "cert-manager-webhook", 0), "metadata")["ownerReferences"].([]any)[0].(map[string]any)["uid"] = newClusterUUID()
					case "snapshot runtime changed during Job":
						clusterSSHStorageMap(sshSnapshotRuntimePod(storage, 0), "status")["containerStatuses"].([]any)[0].(map[string]any)["imageID"] = clusterSSHSnapshotControllerRepository + "@" + sshSnapshotControllerPin().ManifestDigest
					case "snapshot owner changed during Job":
						clusterSSHStorageMap(sshSnapshotRuntimePod(storage, 0), "metadata")["ownerReferences"].([]any)[0].(map[string]any)["uid"] = newClusterUUID()
					case "CNPG runtime changed during Job":
						clusterSSHStorageMap(sshCNPGRuntimePod(storage, 0), "status")["containerStatuses"].([]any)[0].(map[string]any)["imageID"] = clusterSSHCNPGRepository + "@" + sshCNPGRuntimePin().ManifestDigest
					case "CNPG owner changed during Job":
						clusterSSHStorageMap(sshCNPGRuntimePod(storage, 0), "metadata")["ownerReferences"].([]any)[0].(map[string]any)["uid"] = newClusterUUID()
					case "upgrade runtime changed during Job":
						clusterSSHStorageMap(sshSystemUpgradePod(storage, 0), "status")["containerStatuses"].([]any)[0].(map[string]any)["imageID"] = "docker.io/rancher/system-upgrade-controller@" + sshSystemUpgradePin("system-upgrade-controller").IndexDigest
					case "upgrade owner changed during Job":
						clusterSSHStorageMap(sshSystemUpgradePod(storage, 0), "metadata")["ownerReferences"].([]any)[0].(map[string]any)["uid"] = newClusterUUID()
					case "upgrade kubectl changed during Job":
						clusterSSHStorageMap(storage.objects[clusterSSHSystemUpgradeConfigPath], "data")["SYSTEM_UPGRADE_JOB_KUBECTL_IMAGE"] = "docker.io/rancher/kubectl@" + sshSystemUpgradePin("kubectl").ManifestDigest
					case "Longhorn driver runtime changed during Job":
						sshLonghornDriverRuntime(storage, 0)["imageID"] = "docker.io/longhornio/longhorn-manager@" + sshLonghornDriverPin("longhorn-manager").IndexDigest
					case "Longhorn driver init changed during Job":
						sshLonghornDriverInitRuntime(storage, 0)["imageID"] = "docker.io/longhornio/longhorn-manager@" + sshLonghornDriverPin("longhorn-manager").IndexDigest
					case "Longhorn driver owner changed during Job":
						clusterSSHStorageMap(storage.objects[clusterSSHLonghornDriverReplicaSetPrefix+"longhorn-driver-deployer-abcdef"], "metadata")["annotations"] = map[string]any{"changed": "receipt"}
					case "Longhorn provisioner runtime changed during Job":
						sshLonghornCSIRuntime(storage, clusterSSHLonghornProvisioner, 0)["imageID"] = clusterSSHLonghornProvisioner.repository() + "@" + sshLonghornDriverPin("csi-provisioner").IndexDigest
					case "Longhorn provisioner owner changed during Job":
						clusterSSHStorageMap(storage.objects[clusterSSHLonghornAttacherReplicaSetPrefix+"csi-provisioner-abcdef"], "metadata")["annotations"] = map[string]any{"changed": "receipt"}
					case "Longhorn resizer runtime changed during Job":
						sshLonghornCSIRuntime(storage, clusterSSHLonghornResizer, 0)["imageID"] = clusterSSHLonghornResizer.repository() + "@" + sshLonghornDriverPin("csi-resizer").IndexDigest
					case "Longhorn resizer owner changed during Job":
						clusterSSHStorageMap(storage.objects[clusterSSHLonghornAttacherReplicaSetPrefix+"csi-resizer-abcdef"], "metadata")["annotations"] = map[string]any{"changed": "receipt"}
					case "Longhorn snapshotter runtime changed during Job":
						sshLonghornCSIRuntime(storage, clusterSSHLonghornSnapshotter, 0)["imageID"] = clusterSSHLonghornSnapshotter.repository() + "@" + sshLonghornDriverPin("csi-snapshotter").IndexDigest
					case "Longhorn snapshotter owner changed during Job":
						clusterSSHStorageMap(storage.objects[clusterSSHLonghornAttacherReplicaSetPrefix+"csi-snapshotter-abcdef"], "metadata")["annotations"] = map[string]any{"changed": "receipt"}
					case "Longhorn csi-attacher startup changed during Job":
						sshLonghornCSIStartupObjects(storage, "csi-attacher")[2]["args"].([]any)[0] = "--v=3"
					case "Longhorn csi-provisioner startup changed during Job":
						sshLonghornCSIStartupObjects(storage, "csi-provisioner")[2]["args"].([]any)[0] = "--v=3"
					case "Longhorn csi-resizer startup changed during Job":
						sshLonghornCSIStartupObjects(storage, "csi-resizer")[2]["args"].([]any)[0] = "--v=3"
					case "Longhorn csi-snapshotter startup changed during Job":
						sshLonghornCSIStartupObjects(storage, "csi-snapshotter")[2]["args"].([]any)[0] = "--v=3"
					case "Longhorn csi-attacher socket changed during Job":
						clusterSSHStorageMap(sshLonghornCSISocketSpecs(storage, "csi-attacher")[2]["volumes"].([]any)[0].(map[string]any), "hostPath")["path"] = "/srv/changed/plugins/driver.longhorn.io"
					case "Longhorn csi-provisioner socket changed during Job":
						clusterSSHStorageMap(sshLonghornCSISocketSpecs(storage, "csi-provisioner")[2]["volumes"].([]any)[0].(map[string]any), "hostPath")["path"] = "/srv/changed/plugins/driver.longhorn.io"
					case "Longhorn csi-resizer socket changed during Job":
						clusterSSHStorageMap(sshLonghornCSISocketSpecs(storage, "csi-resizer")[2]["volumes"].([]any)[0].(map[string]any), "hostPath")["path"] = "/srv/changed/plugins/driver.longhorn.io"
					case "Longhorn csi-snapshotter socket changed during Job":
						clusterSSHStorageMap(sshLonghornCSISocketSpecs(storage, "csi-snapshotter")[2]["volumes"].([]any)[0].(map[string]any), "hostPath")["path"] = "/srv/changed/plugins/driver.longhorn.io"
					case "Longhorn attacher runtime changed during Job":
						sshLonghornAttacherRuntime(storage, 0)["imageID"] = "docker.io/longhornio/csi-attacher@" + sshLonghornDriverPin("csi-attacher").IndexDigest
					case "Longhorn attacher owner changed during Job":
						clusterSSHStorageMap(storage.objects[clusterSSHLonghornAttacherReplicaSetPrefix+"csi-attacher-abcdef"], "metadata")["annotations"] = map[string]any{"changed": "receipt"}
					case "Longhorn UI runtime changed during Job":
						sshLonghornUIRuntime(storage, 0)["imageID"] = "docker.io/longhornio/longhorn-ui@" + sshLonghornDriverPin("longhorn-ui").IndexDigest
					case "Longhorn UI owner changed during Job":
						clusterSSHStorageMap(storage.objects[clusterSSHLonghornUIReplicaSetPrefix+"longhorn-ui-abcdef"], "metadata")["annotations"] = map[string]any{"changed": "receipt"}
					case "Longhorn UI changed during Job":
						sshLonghornUIContainer(storage)["image"] = "docker.io/longhornio/longhorn-ui@" + sshLonghornDriverPin("longhorn-ui").ManifestDigest
					case "instance memory bounds changed during Job":
						items, ok := clusterSSHInstanceExpectedPolicy("64Mi", "1500m", "129Mi")
						if !ok {
							t.Error("invalid instance protection fixture")
						}
						storage.objects[clusterSSHInstancePolicyPath]["spec"] = items[0]["spec"]
						for i := range storage.a.Source.Members {
							container := clusterSSHStorageMap(sshInstancePod(storage, i), "spec")["containers"].([]any)[0].(map[string]any)
							clusterSSHStorageMap(clusterSSHStorageMap(container, "resources"), "limits")["memory"] = "129Mi"
						}
					case "instance CPU percentage changed during Job":
						storage.objects[clusterSSHInstanceCPUPath]["value"] = `{"v1":"13","v2":"12"}`
						for i := range storage.a.Source.Members {
							container := clusterSSHStorageMap(sshInstancePod(storage, i), "spec")["containers"].([]any)[0].(map[string]any)
							clusterSSHStorageMap(clusterSSHStorageMap(container, "resources"), "requests")["cpu"] = "1040m"
						}
					case "instance policy changed during Job":
						clusterSSHStorageMap(storage.objects[clusterSSHInstancePolicyPath], "metadata")["annotations"] = map[string]any{"changed": "frozen policy receipt"}
					case "instance owner changed during Job":
						clusterSSHStorageMap(sshInstanceOwner(storage, 0), "metadata")["annotations"] = map[string]any{"changed": "frozen owner receipt"}
					case "instance CPU input changed during Job":
						clusterSSHStorageMap(storage.objects[clusterSSHInstanceNodePrefix+storage.a.Source.Members[0].Name], "spec")["instanceManagerCPURequest"] = 961
					case "Longhorn manager setting changed during Job":
						sshLonghornManagerSetImage(storage, "support-bundle-kit", "docker.io/longhornio/support-bundle-kit@"+sshLonghornDriverPin("support-bundle-kit").ManifestDigest)
					case "Longhorn CSI changed during Job":
						sshLonghornDriverContainer(storage)["env"].([]any)[3].(map[string]any)["value"] = "docker.io/longhornio/csi-attacher@" + sshLonghornDriverPin("csi-attacher").ManifestDigest
					case "cert-manager solver changed during Job":
						sshCertManagerContainer(storage, "cert-manager")["args"].([]any)[3] = "--acme-http01-solver-image=quay.io/jetstack/cert-manager-acmesolver@" + sshCertManagerPin("acmesolver").ManifestDigest
					case "bootstrap image changed during Job":
						runtime := clusterSSHStorageMap(storage.pod(0), "status")["initContainerStatuses"].([]any)[0].(map[string]any)
						runtime["imageID"] = clusterSSHCNPGRepository + "@sha256:" + strings.Repeat("c", 64)
					case "storage placement changed during Job":
						clusterSSHStorageMap(storage.volume(1), "status")["currentNodeID"] = "foreign"
					case "controller changed":
						f.exec(t, `UPDATE engine.cluster_application_leases SET holder='changed-controller' WHERE name=$1`, clusterControllerLeaseName)
					case "worker expired":
						f.exec(t, `UPDATE engine.cluster_onboarding_targets SET lease_expires_at=0 WHERE id=$1`, f.lease.TargetID)
					case "credential removed":
						f.exec(t, `DELETE FROM engine.cluster_onboarding_credentials WHERE target_id=$1`, f.lease.TargetID)
					case "Aegis locked":
						f.aegis.mu.Lock()
						clear(f.aegis.key)
						f.aegis.key = nil
						f.aegis.mu.Unlock()
					}
					w.WriteHeader(201)
					_ = json.NewEncoder(w).Encode(job)
					return
				}
				if r.Method == "GET" && job != nil {
					if strings.HasPrefix(r.URL.Path, "/apis/batch/") {
						_ = json.NewEncoder(w).Encode(job)
						return
					}
					if r.URL.Path == "/api/v1/namespaces/borealis/pods" {
						node := job["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["nodeName"]
						for _, member := range current.Source.Members {
							if member.Name != node {
								continue
							}
							network := sshSourceNetworkFixture(member, current.K3sVersion)
							if mode == "native kubelet root mismatch" {
								network.Kubelet.Root = "/other/root"
							}
							if mode == "native kubelet process changed during Job" && jobs.Load() > 1 {
								network.Kubelet.StartTicks++
							}
							if jobs.Load() > 1 {
								if mode == "native CSI peer changed during Job" {
									network.Kubelet.CSISocket.Listener.IdentitySHA256 = strings.Repeat("f", 64)
								}
								if mode == "native CSI socket changed during Job" {
									network.Kubelet.CSISocket.SocketInode++
								}
								if mode == "native CSI ancestry changed during Job" {
									network.Kubelet.CSISocket.PathSHA256 = strings.Repeat("d", 64)
								}
							}
							payload, _ := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "PodList", "metadata": map[string]any{}, "items": []any{sourceActionPod(t, job, network, podUID)}})
							if mode == "native executable digest changed during Job" && jobs.Load() > 1 {
								changed := strings.Replace(string(payload), clusterbootstrap.K3sPins().ServerExecutable.SHA256, strings.Repeat("a", 64), 1)
								if changed == string(payload) {
									t.Error("executable receipt mutation did not apply")
								}
								payload = []byte(changed)
							}
							_, _ = w.Write(payload)
							return
						}
					}
				}
				t.Error("unexpected Kubernetes request")
				w.WriteHeader(500)
			}))
			defer kubernetes.Close()
			runner := &kubernetesClusterStepRunner{controllerHolder: f.lease.ControllerHolder, namespace: "borealis", actionImage: "registry.example/api@sha256:" + strings.Repeat("a", 64),
				jobPollInterval: time.Millisecond, kube: &kubernetesAPIClient{baseURL: kubernetes.URL, token: "private-fixture", httpClient: kubernetes.Client()}}
			controller := &clusterController{store: f.c.store, runner: runner, holder: f.c.holder}
			t.Setenv("BOREALIS_OPERATOR_SECRET", sshBrokerTestSecret)
			var activeHandlers atomic.Int64
			handler := controller.healthServer().Handler
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				activeHandlers.Add(1)
				defer activeHandlers.Add(-1)
				handler.ServeHTTP(w, r)
			}))
			defer func() {
				server.Close()
				t.Logf("broker handler joined: active=%d in_use=%d jobs=%d", activeHandlers.Load(), f.c.store.db.Stats().InUse, jobs.Load())
			}()
			client, err := newClusterSSHSourceBrokerClientFromEnv()
			if err != nil {
				t.Fatal(err)
			}
			client.peers = func(context.Context) ([]string, error) { return []string{server.URL}, nil }
			transport := client.httpClient.Transport
			client.httpClient.Transport = bootstrapRoundTripper(func(r *http.Request) (*http.Response, error) {
				started := time.Now()
				response, err := transport.RoundTrip(r)
				var timeout net.Error
				status := 0
				if response != nil {
					status = response.StatusCode
				}
				if err != nil {
					t.Error("broker fixture HTTP transport failed before domain observation completed")
				}
				t.Logf("broker transport: elapsed=%s status=%d error=%t timeout=%t context_deadline=%t context_cancelled=%t jobs=%d handlers=%d in_use=%d", time.Since(started), status, err != nil, errors.As(err, &timeout) && timeout.Timeout(), errors.Is(r.Context().Err(), context.DeadlineExceeded), errors.Is(r.Context().Err(), context.Canceled), jobs.Load(), activeHandlers.Load(), f.c.store.db.Stats().InUse)
				return response, err
			})
			read := client.preparationRead(f.read, f.lease, f.baseline, f.sealed)
			expected, settings, err := read(f.ctx)
			if qualification {
				// The fixture's 128 MiB application limits differ from its inherited
				// profile. A failed private GET must report its earlier check only.
				stage := "active profile"
				if mode == "qualification storage read failed" {
					stage = "storage inventory: worker policy read failed"
				}
				want := "Host readiness check stopped during pair source " + stage + ": " + clusterbootstrap.ErrPreparationConfig.Error() + "."
				var reason string
				if err == nil || f.c.store.db.QueryRowContext(f.ctx, `SELECT message FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='ssh_worker_storage_blocked' ORDER BY created_at DESC LIMIT 1`, f.op.ID).Scan(&reason) != nil || reason != want || jobs.Load() != 1 {
					t.Fatal("pair rejection history", reason, jobs.Load(), err)
				}
				return
			}
			good := mode == "absent CNPG config" || mode == "expansion" || mode == "replacement" || strings.Contains(mode, "Secret") || mode == "storage revision changed"
			if good {
				if err != nil || expected.Target.TargetID != f.lease.TargetID || !reflect.DeepEqual(settings, sshPreparationRuntimeFixture()) {
					t.Fatalf("valid private broker source rejected: err=%v target_matches=%t settings_match=%t jobs=%d", err, expected.Target.TargetID == f.lease.TargetID, reflect.DeepEqual(settings, sshPreparationRuntimeFixture()), jobs.Load())
				}
				changed.Store(true)
				_, next, err := read(f.ctx)
				// A new resourceVersion on the same bound volume is a new
				// sample. Secret custody still binds the exact observation.
				if strings.Contains(mode, "Secret") {
					if err != clusterbootstrap.ErrPreparationConfig || next != nil {
						t.Fatal("source observation drift accepted")
					}
				} else if err != nil || !reflect.DeepEqual(next, settings) || jobs.Load() != int64(4*len(current.Source.Members)) {
					t.Fatalf("fresh source Job not observed per member/read: err=%v settings_match=%t jobs=%d want_jobs=%d", err, reflect.DeepEqual(next, settings), jobs.Load(), 4*len(current.Source.Members))
				}
			} else if err != clusterbootstrap.ErrPreparationConfig || settings != nil {
				t.Fatal("stale authority returned private settings")
			}
			// A client timeout can return while cancellation is still unwinding
			// the controller handler. Complete that scope before inspecting its
			// pool or events; transport failure never proves injected domain drift.
			server.Close()
			kubernetes.Close()
			stopExercise()
			// Final assertions do not borrow an expired setup or exercise scope.
			assertCtx, stopAssertions := context.WithTimeout(context.Background(), 10*time.Second)
			defer stopAssertions()
			assertionFixture := f
			assertionFixture.ctx = assertCtx
			if jobs.Load() == 0 {
				t.Fatal("actual controller source transport was not exercised")
			}
			if textInSet(mode, "controller changed", "worker expired", "credential removed") && secretReads.Load() != 0 {
				t.Fatal("private Secret read after persisted authority loss")
			}
			// Storage drift is found by the final inventory after valid source
			// reads. Its error must discard that response, not pretend DB ownership
			// was lost before the private Secret acquisition.
			if textInSet(mode, "instance memory bounds changed during Job", "instance CPU percentage changed during Job", "instance policy changed during Job", "instance owner changed during Job", "instance CPU input changed during Job", "cainjector resource bounds changed during Job", "cainjector replicas changed during Job", "webhook resource bounds changed during Job", "webhook replicas changed during Job", "cert-manager resource bounds changed during Job", "cert-manager replicas changed during Job", "snapshot resource bounds changed during Job", "snapshot replicas changed during Job", "upgrade resource bounds changed during Job", "upgrade replicas changed during Job", "CNPG resource bounds changed during Job", "CNPG replicas changed during Job", "storage placement changed during Job", "bootstrap image changed during Job", "cert-manager solver changed during Job", "Longhorn CSI changed during Job", "CNPG configuration changed during Job", "Longhorn replica images changed during Job", "Longhorn volume images changed during Job", "Longhorn manager runtime changed during Job", "Longhorn share runtime changed during Job", "Longhorn manager Pod replaced during Job", "kube-vip runtime changed during Job", "kube-vip Pod replaced during Job", "kube-vip image changed during Job", "kube-vip interface mismatch", "snapshot image changed during Job", "upgrade kubectl changed during Job", "Longhorn driver runtime changed during Job", "Longhorn driver init changed during Job", "Longhorn driver owner changed during Job", "Longhorn provisioner runtime changed during Job", "Longhorn provisioner owner changed during Job", "Longhorn resizer runtime changed during Job", "Longhorn resizer owner changed during Job", "Longhorn snapshotter runtime changed during Job", "Longhorn snapshotter owner changed during Job", "Longhorn csi-attacher startup changed during Job", "Longhorn csi-provisioner startup changed during Job", "Longhorn csi-resizer startup changed during Job", "Longhorn csi-snapshotter startup changed during Job", "Longhorn csi-attacher socket changed during Job", "Longhorn csi-provisioner socket changed during Job", "Longhorn csi-resizer socket changed during Job", "Longhorn csi-snapshotter socket changed during Job", "Longhorn attacher runtime changed during Job", "Longhorn attacher owner changed during Job", "Longhorn UI runtime changed during Job", "Longhorn UI owner changed during Job", "Longhorn UI changed during Job", "Longhorn manager setting changed during Job") && secretReads.Load() != 2 {
				t.Fatal("storage drift did not bracket complete source acquisition")
			}
			if f.c.store.db.Stats().InUse != 0 || assertionFixture.events(t) != before {
				t.Fatal("broker retained DB connection or published event")
			}
		})
	}
}
