package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func sshStorageSnapshotFixture(t *testing.T, a clusterSSHPreparationAuthority) clusterSSHStorageSnapshot {
	t.Helper()
	f := newSSHStorageFixtureForAuthority(t, a)
	value, err := observeClusterSSHStorage(context.Background(), a.Source, f.get)
	if err != nil {
		t.Fatal(err)
	}
	r := value.Requirements
	observation := r.observation
	r.observation = ""
	snapshot := clusterSSHStorageSnapshot{Requirements: r, Observation: observation}
	if !validClusterSSHStorageSnapshot(snapshot, a.Source) {
		t.Fatal("invalid storage fixture")
	}
	return snapshot
}

func TestClusterSSHStorageBrokerProjection(t *testing.T) {
	for _, replacement := range []bool{false, true} {
		f := newSSHStorageFixture(t, replacement)
		value := sshStorageSnapshotFixture(t, f.a)
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		var decoded clusterSSHStorageSnapshot
		if json.Unmarshal(raw, &decoded) != nil || !reflect.DeepEqual(decoded, value) || !validClusterSSHStorageSnapshot(decoded, f.a.Source) {
			t.Fatal("projection round trip failed")
		}
		cases := map[string]func(*clusterSSHStorageSnapshot){
			"missing volume desired image": func(v *clusterSSHStorageSnapshot) { v.Requirements.Volumes[0].EngineImage = "" },
			"missing volume current image": func(v *clusterSSHStorageSnapshot) { v.Requirements.Volumes[0].CurrentEngineImage = "" },
			"volume image upgrade": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.Volumes[0].CurrentEngineImage = "docker.io/longhornio/longhorn-engine@" + sshLonghornDriverPin("longhorn-engine").ManifestDigest
			},
			"unreviewed detached image": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.Volumes[len(v.Requirements.Volumes)-1].EngineImage = "docker.io/longhornio/longhorn-engine:v1.11.0"
				v.Requirements.Volumes[len(v.Requirements.Volumes)-1].CurrentEngineImage = "docker.io/longhornio/longhorn-engine:v1.11.0"
			},
			"missing receipt":             func(v *clusterSSHStorageSnapshot) { v.Observation = "" },
			"bad receipt":                 func(v *clusterSSHStorageSnapshot) { v.Observation = strings.Repeat("z", 64) },
			"private provenance imported": func(v *clusterSSHStorageSnapshot) { v.Requirements.observation = v.Observation },
			"missing bootstrap image": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.PostgresImage.Bootstrap = clusterSSHSourceExternalImage{}
			},
			"foreign bootstrap image": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.PostgresImage.Bootstrap.Resolved = sshPostgresResolvedFixture
			},
			"missing kube-vip runtime": func(v *clusterSSHStorageSnapshot) { v.Requirements.KubeVIP.Resolved = "" },
			"wrong kube-vip runtime": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.KubeVIP.Resolved = sshSnapshotControllerPin().Reference
			},
			"missing kube-vip": func(v *clusterSSHStorageSnapshot) { v.Requirements.KubeVIP = clusterSSHKubeVIPConfiguration{} },
			"wrong kube-vip role": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.KubeVIP.Image = sshSnapshotControllerPin().Reference
			},
			"wrong kube-vip address":     func(v *clusterSSHStorageSnapshot) { v.Requirements.KubeVIP.Address = "192.168.90.99" },
			"missing kube-vip interface": func(v *clusterSSHStorageSnapshot) { v.Requirements.KubeVIP.Interface = "" },
			"missing CNPG operator":      func(v *clusterSSHStorageSnapshot) { v.Requirements.CNPGOperatorImage = "" },
			"wrong CNPG role": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.CNPGOperatorImage = v.Requirements.SnapshotControllerImage
			},
			"unreviewed CNPG operator": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.CNPGOperatorImage = clusterSSHCNPGRepository + ":other"
			},
			"missing snapshot controller": func(v *clusterSSHStorageSnapshot) { v.Requirements.SnapshotControllerImage = "" },
			"wrong snapshot role": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.SnapshotControllerImage = v.Requirements.SystemUpgradeImages.Controller
			},
			"unreviewed snapshot image": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.SnapshotControllerImage = clusterSSHSnapshotControllerRepository + ":other"
			},
			"missing upgrade images": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.SystemUpgradeImages = clusterSSHSystemUpgradeImages{}
			},
			"wrong upgrade role": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.SystemUpgradeImages.Kubectl = v.Requirements.SystemUpgradeImages.Controller
			},
			"unreviewed upgrade image": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.SystemUpgradeImages.Kubectl = "rancher/kubectl:other"
			},
			"missing UI runtime": func(v *clusterSSHStorageSnapshot) { v.Requirements.LonghornUIResolved = "" },
			"wrong UI runtime": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.LonghornUIResolved = v.Requirements.LonghornManagerImages.ManagerResolved
			},
			"tag UI runtime": func(v *clusterSSHStorageSnapshot) { v.Requirements.LonghornUIResolved = v.Requirements.LonghornUIImage },
			"missing attacher": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.LonghornAttacherImage = clusterSSHSourceExternalImage{}
			},
			"missing attacher runtime": func(v *clusterSSHStorageSnapshot) { v.Requirements.LonghornAttacherImage.Resolved = "" },
			"wrong attacher role": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.LonghornAttacherImage.Resolved = v.Requirements.LonghornUIResolved
			},
			"attacher driver disagreement": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.LonghornAttacherImage.Configured = v.Requirements.LonghornAttacherImage.Resolved
			},
			"missing driver runtime": func(v *clusterSSHStorageSnapshot) { v.Requirements.LonghornDriverImages.Resolved = "" },
			"missing driver init":    func(v *clusterSSHStorageSnapshot) { v.Requirements.LonghornDriverImages.InitResolved = "" },
			"tag driver init": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.LonghornDriverImages.InitResolved = v.Requirements.LonghornDriverImages.Manager
			},
			"foreign driver runtime": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.LonghornDriverImages.Resolved = v.Requirements.LonghornUIResolved
			},
			"missing Longhorn UI": func(v *clusterSSHStorageSnapshot) { v.Requirements.LonghornUIImage = "" },
			"unreviewed Longhorn UI": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.LonghornUIImage = "docker.io/longhornio/longhorn-ui:other"
			},
			"wrong UI role": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.LonghornUIImage = sshLonghornDriverPin("longhorn-manager").Reference
			},
			"missing manager runtime": func(v *clusterSSHStorageSnapshot) { v.Requirements.LonghornManagerImages.ManagerResolved = "" },
			"missing share runtime":   func(v *clusterSSHStorageSnapshot) { v.Requirements.LonghornManagerImages.ShareResolved = "" },
			"swapped runtime roles": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.LonghornManagerImages.ShareResolved = v.Requirements.LonghornManagerImages.ManagerResolved
			},
			"tag runtime": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.LonghornManagerImages.ManagerResolved = v.Requirements.LonghornManagerImages.Manager
			},
			"missing Longhorn manager": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.LonghornManagerImages = clusterSSHLonghornManagerImages{}
			},
			"wrong manager role": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.LonghornManagerImages.Share = v.Requirements.LonghornManagerImages.Engine
			},
			"manager driver disagreement": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.LonghornManagerImages.Manager = "docker.io/longhornio/longhorn-manager@" + sshLonghornDriverPin("longhorn-manager").ManifestDigest
			},
			"missing Longhorn driver": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.LonghornDriverImages = clusterSSHLonghornDriverImages{}
			},
			"wrong Longhorn role": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.LonghornDriverImages.Resizer = v.Requirements.LonghornDriverImages.Manager
			},
			"unreviewed Longhorn driver": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.LonghornDriverImages.Attacher = "docker.io/longhornio/csi-attacher:other"
			},
			"missing cert-manager": func(v *clusterSSHStorageSnapshot) { v.Requirements.CertManagerImages = clusterSSHCertManagerImages{} },
			"wrong cert-manager role": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.CertManagerImages.Solver = v.Requirements.CertManagerImages.Controller
			},
			"unreviewed cert-manager": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.CertManagerImages.Webhook = "quay.io/jetstack/cert-manager-webhook:other"
			},
			"missing PG image": func(v *clusterSSHStorageSnapshot) { v.Requirements.PostgresImage = clusterSSHPostgresImage{} },
			"invalid PG digest": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.PostgresImage.Resolved = sshPostgresConfiguredFixture
			},
			"no artifact capacity": func(v *clusterSSHStorageSnapshot) { v.Requirements.ArtifactReplicaBytes = 0 },
			"PG overflow":          func(v *clusterSSHStorageSnapshot) { v.Requirements.PostgresInstanceBytes = uint64(math.MaxInt64) + 1 },
			"wrong instances":      func(v *clusterSSHStorageSnapshot) { v.Requirements.ConfiguredPostgresInstances = 4 },
			"no volumes":           func(v *clusterSSHStorageSnapshot) { v.Requirements.Volumes = nil },
			"unknown role":         func(v *clusterSSHStorageSnapshot) { v.Requirements.Volumes[0].Role = "free" },
			"artifact renamed":     func(v *clusterSSHStorageSnapshot) { v.Requirements.Volumes[0].Claim = "aaa" },
			"artifact size":        func(v *clusterSSHStorageSnapshot) { v.Requirements.Volumes[0].Bytes++ },
			"artifact location":    func(v *clusterSSHStorageSnapshot) { v.Requirements.Volumes[0].Node = f.a.Source.Members[0].Name },
			"artifact detached":    func(v *clusterSSHStorageSnapshot) { v.Requirements.Volumes[0].State = "detached" },
			"PG location":          func(v *clusterSSHStorageSnapshot) { v.Requirements.Volumes[1].Node = "foreign" },
			"PG capacity":          func(v *clusterSSHStorageSnapshot) { v.Requirements.Volumes[1].Bytes++ },
			"PG nonlocal":          func(v *clusterSSHStorageSnapshot) { v.Requirements.Volumes[1].DataLocality = "disabled" },
			"PG unready":           func(v *clusterSSHStorageSnapshot) { v.Requirements.Volumes[1].Robustness = "degraded" },
			"wrong class":          func(v *clusterSSHStorageSnapshot) { v.Requirements.Volumes[1].StorageClass = "" },
			"claimed free":         func(v *clusterSSHStorageSnapshot) { v.Requirements.Volumes[len(v.Requirements.Volumes)-1].Bytes = 0 },
			"zero UID": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.Volumes[0].PVUID = "00000000-0000-0000-0000-000000000000"
			},
			"bad UID":      func(v *clusterSSHStorageSnapshot) { v.Requirements.Volumes[0].ClaimUID = "other" },
			"duplicate PV": func(v *clusterSSHStorageSnapshot) { v.Requirements.Volumes[1].PV = v.Requirements.Volumes[0].PV },
			"duplicate volume UID": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.Volumes[1].VolumeUID = v.Requirements.Volumes[0].VolumeUID
			},
			"reordered": func(v *clusterSSHStorageSnapshot) { slices.Reverse(v.Requirements.Volumes) },
			"duplicated": func(v *clusterSSHStorageSnapshot) {
				v.Requirements.Volumes = append(v.Requirements.Volumes, v.Requirements.Volumes[0])
			},
		}
		for name, change := range cases {
			t.Run(name, func(t *testing.T) {
				next := value
				next.Requirements.Volumes = slices.Clone(value.Requirements.Volumes)
				next.Requirements.ReplicaImages = slices.Clone(value.Requirements.ReplicaImages)
				change(&next)
				if validClusterSSHStorageSnapshot(next, f.a.Source) {
					t.Fatal("invalid storage accepted")
				}
			})
		}
		if replacement {
			changed := value
			changed.Requirements.Volumes = slices.Clone(value.Requirements.Volumes)
			changed.Requirements.Volumes[2].StorageClass = "other"
			if validClusterSSHStorageSnapshot(changed, f.a.Source) {
				t.Fatal("inconsistent PG class accepted")
			}
		}
		// The encrypted decoder also requires all exact canonical field names/types.
		requestCipher, _ := clusterSSHSourceBrokerCipher(sshBrokerTestSecret, "response")
		for _, bad := range []string{
			strings.Replace(string(raw), `"observation_sha256":`, `"Observation_sha256":`, 1),
			strings.Replace(string(raw), `"artifact_replica_bytes":4294967296`, `"artifact_replica_bytes":4294967296,"artifact_replica_bytes":4294967296`, 1),
			strings.Replace(string(raw), `"replicas":1`, `"replicas":1.0`, 1),
		} {
			wire := requestCipher.Seal(nil, nil, []byte(bad), []byte(clusterSSHSourceBrokerPath))
			var out clusterSSHStorageSnapshot
			if openClusterSSHSourceBroker(requestCipher, wire, &out) != clusterbootstrap.ErrPreparationConfig {
				t.Fatal("ambiguous encrypted storage accepted")
			}
		}
	}
}

func TestClusterSSHStorageBrokerControllerComposition(t *testing.T) {
	for _, mode := range []string{"expansion", "replacement", "census changed during Job", "census changed during final storage", "census missing", "worker policy changed during Job", "kube-vip interface mismatch", "storage changed during Job", "storage changed during Secret", "cancel during storage", "changed receipt on reread"} {
		t.Run(mode, func(t *testing.T) {
			f := newSSHStorageFixture(t, mode == "replacement")
			if mode == "kube-vip interface mismatch" {
				sshKubeVIPEnv(f, "vip_interface")["value"] = "ens19"
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var job map[string]any
			jobs := 0
			kubernetes := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				f.mu.Lock()
				defer f.mu.Unlock()
				if r.Header.Get("Authorization") != "Bearer synthetic-private-token" {
					t.Error("missing Kubernetes authentication")
				}
				if r.Method == http.MethodGet {
					path := r.URL.RequestURI()
					if object, ok := f.objects[path]; ok {
						f.calls[path]++
						if mode == "cancel during storage" && path == clusterSSHStoragePostgresPath {
							cancel()
						}
						_ = json.NewEncoder(w).Encode(object)
						return
					}
					if path == clusterSSHRuntimeSecretPath {
						if mode == "storage changed during Secret" {
							clusterSSHStorageMap(f.volume(0), "metadata")["resourceVersion"] = "2"
						}
						_ = json.NewEncoder(w).Encode(sshPreparationSecretFixture())
						return
					}
				}
				if r.Method == http.MethodPost && r.URL.Path == "/apis/batch/v1/namespaces/borealis/jobs" {
					jobs++
					job = nil
					if json.NewDecoder(r.Body).Decode(&job) != nil {
						t.Error("invalid source Job")
						w.WriteHeader(500)
						return
					}
					clusterSSHStorageMap(job, "metadata")["uid"] = newClusterUUID()
					job["status"] = map[string]any{"succeeded": 1, "conditions": []any{map[string]any{"type": "Complete", "status": "True"}}}
					if mode == "worker policy changed during Job" {
						clusterSSHStorageMap(f.objects[clusterSSHWorkerSecretPath], "data")["BOREALIS_SITE_WORKER_RESOURCE_PROFILE"] = "bGFyZ2U="
					}
					if mode == "storage changed during Job" {
						clusterSSHStorageMap(f.volume(1), "status")["currentNodeID"] = "foreign"
					}
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(job)
					return
				}
				if r.Method == http.MethodGet && job != nil {
					if strings.HasPrefix(r.URL.Path, "/apis/batch/") {
						_ = json.NewEncoder(w).Encode(job)
						return
					}
					if r.URL.Path == "/api/v1/namespaces/borealis/pods" {
						node := clusterSSHStorageMap(clusterSSHStorageMap(clusterSSHStorageMap(job, "spec"), "template"), "spec")["nodeName"]
						for _, member := range f.a.Source.Members {
							if member.Name == node {
								network := sshSourceNetworkFixture(member, f.a.K3sVersion)
								// The source action requires the same Pod identity across rereads.
								podUID := "77777777-7777-4777-8777-777777777777"
								_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": "v1", "kind": "PodList", "metadata": map[string]any{}, "items": []any{sourceActionPod(t, job, network, podUID)}})
								return
							}
						}
					}
				}
				t.Error("unexpected Kubernetes request")
				w.WriteHeader(500)
			}))
			defer kubernetes.Close()
			runner := &kubernetesClusterStepRunner{namespace: "borealis", controllerHolder: f.a.Lease.ControllerHolder, actionImage: "registry.example/api@sha256:" + strings.Repeat("a", 64), jobPollInterval: time.Millisecond,
				kube: &kubernetesAPIClient{baseURL: kubernetes.URL, token: "synthetic-private-token", httpClient: kubernetes.Client()}}
			broker := newClusterSSHSourceBroker(nil, nil, f.a.Lease.ControllerHolder, sshBrokerTestSecret)
			broker.read = func(ctx context.Context, _ clusterSSHSourceBrokerRequest) (clusterSSHPreparationSnapshot, error) {
				return runner.readSSHStoragePreparationSnapshot(ctx, f.authority, func(_ context.Context, window int64) ([]int64, error) {
					f.mu.Lock()
					defer f.mu.Unlock()
					if window != 300 {
						t.Error("scheduler window lost")
					}
					if mode == "census missing" {
						return nil, nil
					}
					if (mode == "census changed during Job" && jobs > 0) || (mode == "census changed during final storage" && f.calls[clusterSSHStoragePostgresPath] >= 3) {
						return []int64{1, 2}, nil
					}
					return []int64{1}, nil
				})
			}
			server := httptest.NewServer(http.HandlerFunc(broker.handle))
			defer server.Close()
			client := sshBrokerClient(t, server.URL)
			client.httpClient.Timeout = 8 * time.Second
			sealed := sealedClusterSSHCredentials{binding: f.a.Cohort.Targets[0].Binding, generation: "synthetic-generation", ciphertext: aegisEnvelopePrefix + "synthetic-ciphertext"}
			read := client.snapshotRead(f.authority, f.a.Lease, f.a.Baseline, sealed)
			value, err := read(ctx)
			good := mode == "expansion" || mode == "replacement" || mode == "changed receipt on reread"
			if good {
				if err != nil || !validClusterSSHStorageSnapshot(value.Storage, f.a.Source) {
					t.Fatalf("source/storage broker composition failed %v", err)
				}
				if f.calls[clusterSSHStoragePostgresPath] != 3 || jobs != 2*len(f.a.Source.Members) {
					t.Fatal("fresh full source/storage observations missing")
				}
				if mode == "changed receipt on reread" {
					f.mu.Lock()
					clusterSSHStorageMap(f.volume(0), "metadata")["resourceVersion"] = "2"
					f.mu.Unlock()
				}
				next, err := read(ctx)
				if mode == "changed receipt on reread" {
					if err != nil || next.Storage.Observation == value.Storage.Observation || !reflect.DeepEqual(next.Storage.Requirements, value.Storage.Requirements) {
						t.Fatal("metadata-only revision did not return a fresh equivalent observation", err)
					}
				} else if err != nil || !reflect.DeepEqual(value.Storage, next.Storage) || jobs != 4*len(f.a.Source.Members) {
					t.Fatal("fresh equivalent broker read failed")
				}
			} else if err != clusterbootstrap.ErrPreparationConfig || value.Settings != nil || value.Storage.Requirements.Volumes != nil {
				t.Fatal("unsafe storage response consumed")
			}
		})
	}
}

func TestPairExecutionObservationBudget(t *testing.T) {
	f := newSSHStorageFixture(t, false)
	observe := func(execution bool) (clusterSSHStorageSnapshot, int) {
		fixture := newSSHStorageFixtureForAuthority(t, f.a)
		seen := map[string]bool{}
		requests := 0
		value, reason := collectClusterSSHStorageFor(t.Context(), f.a.Source, func(ctx context.Context, path string, out any) error {
			if execution && strings.HasSuffix(path, "-percentage") || execution && strings.HasSuffix(path, "-percentage-for-default-disk") {
				t.Fatal("capacity settings rediscovered", path)
			}
			if seen[path] {
				t.Fatalf("repeated resource observation %s", path)
			}
			seen[path] = true
			requests++
			return fixture.get(ctx, path, out)
		}, nil, execution)
		if reason != "" {
			t.Fatal(reason)
		}
		r := value.Requirements
		digest := r.observation
		r.observation = ""
		return clusterSSHStorageSnapshot{r, digest}, requests
	}
	full, before := observe(false)
	current, after := observe(true)
	t.Logf("Kubernetes requests per storage observation: qualification=%d execution=%d", before, after)
	if !validClusterSSHStorageSnapshot(full, f.a.Source) || !validClusterSSHServingStorage(current, f.a.Source) || validClusterSSHStorageSnapshot(current, f.a.Source) || after >= before || len(current.Requirements.Applications) != 0 || len(current.Requirements.SiteWorkers) != 0 {
		t.Fatal("execution must retain serving safety without taking a new sizing census")
	}
	if current.Requirements.Policy.valid(current.Requirements.Volumes) || !full.Requirements.Policy.valid(full.Requirements.Volumes) {
		t.Fatal("execution must not certify capacity")
	}
	current.Requirements.Volumes[0].VolumeUID = ""
	if validClusterSSHServingStorage(current, f.a.Source) {
		t.Fatal("lost serving volume identity accepted")
	}
}

func TestStoragePlanProgressAndCustody(t *testing.T) {
	f := newSSHStorageFixture(t, false)
	original := sshStorageSnapshotFixture(t, f.a).Requirements
	next := original
	next.Volumes = slices.Clone(original.Volumes)
	next.ReplicaImages = slices.Clone(original.ReplicaImages)
	next.ReplicaImages[0].UID = newClusterUUID()
	next.ReplicaImages[0].State = "starting"
	if !clusterSSHStorageReplicaImagesValid(next.ReplicaImages, next.Volumes) || storagePlanDifference(original, next) != "" {
		t.Fatal("valid replica turnover invalidated qualification")
	}
	next.Volumes[0].VolumeUID = newClusterUUID()
	if storagePlanDifference(original, next) != "Volumes[0].Binding" {
		t.Fatal("lost volume binding")
	}
	next.Volumes[0] = original.Volumes[0]
	next.Policy.DefaultPath += "/different"
	if storagePlanDifference(original, next) != "Policy" {
		t.Fatal("lost approved destination")
	}
}
