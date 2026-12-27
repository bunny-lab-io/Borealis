package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

type releaseFixture struct {
	v                  replicaCustody
	pg, claim, pv, vol map[string]any
}

func releaseTestData(t *testing.T) releaseFixture {
	t.Helper()
	f := retainedStorageFixture(t)
	pg, claim, pv, vol := f.objects[clusterSSHStoragePostgresPath], f.claim(3), f.pv(3), f.volume(3)
	clusterSSHStorageMap(pg, "spec")["postgresql"] = map[string]any{"synchronous": requiredCNPGSynchronousPolicy()}
	pg["status"] = map[string]any{"instanceNames": []any{"borealis-postgres-1", "borealis-postgres-2"}, "instances": 2, "readyInstances": 2, "currentPrimary": "borealis-postgres-1", "targetPrimary": "borealis-postgres-1", "systemID": "1234", "instancesReportedState": map[string]any{"borealis-postgres-1": map[string]any{"isPrimary": true}, "borealis-postgres-2": map[string]any{"isPrimary": false}}}
	meta := clusterSSHStorageMap(claim, "metadata")
	meta["finalizers"] = []any{"kubernetes.io/pvc-protection"}
	clusterSSHStorageMap(meta, "labels")["app.kubernetes.io/managed-by"] = "cloudnative-pg"
	parts := strings.Split(cleanText(clusterSSHStorageMap(meta, "annotations")[removalClaimReceipt]), "/")
	for _, entry := range []*map[string]any{&pg, &claim, &pv, &vol} {
		raw, err := json.Marshal(*entry)
		if err != nil {
			t.Fatal(err)
		}
		*entry, err = decodeClusterSSHStorageObject(raw)
		if err != nil {
			t.Fatal(err)
		}
	}
	v, err := inspectClusterVolumeBinding(claim, pv, vol)
	if err != nil {
		t.Fatal(err)
	}
	return releaseFixture{replicaCustody{Removal: parts[0], NodeID: newClusterUUID(), Node: "removed-engine", OwnerUID: parts[1], PodUID: parts[2], SystemID: "1234", Volume: v, Attempt: 1, BackupUID: newClusterUUID()}, pg, claim, pv, vol}
}

func TestReplacementRetainedClaimRelease(t *testing.T) {
	f := releaseTestData(t)
	o, err := f.v.deleteOptions(f.pg, f.claim, f.pv, f.vol)
	if err != nil {
		t.Fatal(err)
	}
	p := o["preconditions"].(map[string]string)
	if p["uid"] != f.v.Volume.ClaimUID || p["resourceVersion"] != clusterSSHStorageMap(f.claim, "metadata")["resourceVersion"] || len(o) != 3 {
		t.Fatal("missing exact delete preconditions")
	}
	for name, damage := range map[string]func(releaseFixture){
		"recreated":             func(f releaseFixture) { clusterSSHStorageMap(f.claim, "metadata")["uid"] = newClusterUUID() },
		"wrong cluster":         func(f releaseFixture) { clusterSSHStorageMap(f.pg, "metadata")["uid"] = newClusterUUID() },
		"wrong PV":              func(f releaseFixture) { clusterSSHStorageMap(f.pv, "metadata")["uid"] = newClusterUUID() },
		"wrong volume":          func(f releaseFixture) { clusterSSHStorageMap(f.vol, "metadata")["uid"] = newClusterUUID() },
		"Delete reclaim policy": func(f releaseFixture) { clusterSSHStorageMap(f.pv, "spec")["persistentVolumeReclaimPolicy"] = "Delete" },
		"attached":              func(f releaseFixture) { clusterSSHStorageMap(f.vol, "status")["state"] = "attached" },
		"pending":               func(f releaseFixture) { clusterSSHStorageMap(f.vol, "status")["pendingNodeID"] = "other" },
		"no protection":         func(f releaseFixture) { delete(clusterSSHStorageMap(f.claim, "metadata"), "finalizers") },
		"no fence": func(f releaseFixture) {
			delete(clusterSSHStorageMap(clusterSSHStorageMap(f.claim, "metadata"), "annotations"), removalClaimReceipt)
		},
		"primary": func(f releaseFixture) { clusterSSHStorageMap(f.pg, "status")["currentPrimary"] = f.v.Volume.Claim },
		"in use": func(f releaseFixture) {
			clusterSSHStorageMap(f.pg, "status")["instanceNames"] = []any{"borealis-postgres-1", f.v.Volume.Claim}
		},
		"not synchronous": func(f releaseFixture) { delete(clusterSSHStorageMap(f.pg, "spec"), "postgresql") },
		"already scaling": func(f releaseFixture) { clusterSSHStorageMap(f.pg, "spec")["instances"] = 3 },
	} {
		t.Run(name, func(t *testing.T) {
			f := releaseTestData(t)
			damage(f)
			if _, err := f.v.deleteOptions(f.pg, f.claim, f.pv, f.vol); err == nil {
				t.Fatal("unsafe retirement accepted")
			}
		})
	}
	clusterSSHStorageMap(f.pv, "status")["phase"] = "Released"
	if err := f.v.preserved(f.pv, f.vol, true); err != nil {
		t.Fatal(err)
	}
	delete(clusterSSHStorageMap(f.pv, "spec"), "claimRef")
	if err := f.v.preserved(f.pv, f.vol, true); err == nil {
		t.Fatal("lost original PV custody")
	}
}

func TestReplacementReferences(t *testing.T) {
	f := releaseTestData(t)
	spec := map[string]any{"containers": []any{map[string]any{"name": "join"}}, "volumes": []any{map[string]any{"persistentVolumeClaim": map[string]any{"claimName": f.v.Volume.Claim}}}}
	pod := map[string]any{"spec": spec, "status": map[string]any{"phase": "Pending"}}
	for kind, item := range map[string]map[string]any{
		"Pod": pod, "Job": {"spec": map[string]any{"template": pod}}, "Deployment": {"spec": map[string]any{"template": pod}},
		"VolumeAttachment":      {"spec": map[string]any{"source": map[string]any{"persistentVolumeName": f.v.Volume.PV}}},
		"PersistentVolumeClaim": {"spec": map[string]any{"dataSource": map[string]any{"kind": "PersistentVolumeClaim", "name": f.v.Volume.Claim}}},
		"VolumeSnapshot":        {"spec": map[string]any{"source": map[string]any{"persistentVolumeClaimName": f.v.Volume.Claim}}},
	} {
		if !f.v.referenced(kind, item) {
			t.Fatalf("%s with pending reference allowed", kind)
		}
	}
	delete(spec, "volumes")
	if f.v.referenced("Pod", pod) {
		t.Fatal("unrelated pod blocked release")
	}
	a := sshStorageObject("longhorn.io/v1beta2", "VolumeAttachment", "longhorn-system", f.v.Volume.PV)
	clusterSSHStorageMap(a, "metadata")["ownerReferences"] = []any{map[string]any{"apiVersion": "longhorn.io/v1beta2", "kind": "Volume", "name": f.v.Volume.PV, "uid": f.v.Volume.VolumeUID}}
	a["spec"] = map[string]any{"volume": f.v.Volume.PV, "attachmentTickets": map[string]any{}}
	a["status"] = map[string]any{"attachmentTicketStatuses": map[string]any{}}
	if !f.v.noTickets(a) {
		t.Fatal("empty verified ticket set rejected")
	}
	clusterSSHStorageMap(a, "spec")["attachmentTickets"] = map[string]any{"csi": map[string]any{}}
	if f.v.noTickets(a) {
		t.Fatal("active ticket accepted")
	}
	for version, kind := range map[string]string{"batch/v1": "Job", "apps/v1": "Deployment", "storage.k8s.io/v1": "VolumeAttachment"} {
		list := map[string]any{"apiVersion": version, "kind": kind + "List", "metadata": map[string]any{"resourceVersion": "123"}, "items": []any{pod}}
		if _, ok := clusterSSHTypedListItems(list, version, kind, 512); !ok {
			t.Fatal("native list without item TypeMeta rejected", kind)
		}
		list["items"] = []any{map[string]any{"kind": "Wrong"}}
		if _, ok := clusterSSHTypedListItems(list, version, kind, 512); ok {
			t.Fatal("wrong type accepted")
		}
	}
}

func TestReplacementReconcileLostClaimAck(t *testing.T) {
	for _, mode := range []string{"released", "name reused", "claim reference cleared", "Longhorn substituted", "PV deleted", "missing permission"} {
		t.Run(mode, func(t *testing.T) {
			f := releaseTestData(t)
			clusterSSHStorageMap(f.pv, "status")["phase"] = "Released"
			var writes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method != http.MethodGet {
					writes.Add(1)
					w.WriteHeader(403)
					return
				}
				switch req.URL.Path {
				case clusterSSHStorageClaimsPath + "/" + f.v.Volume.Claim:
					if mode == "name reused" {
						clusterSSHStorageMap(f.claim, "metadata")["uid"] = newClusterUUID()
						_ = json.NewEncoder(w).Encode(f.claim)
					} else if mode == "missing permission" {
						w.WriteHeader(403)
					} else {
						w.WriteHeader(404)
					}
				case clusterSSHStoragePVPrefix + f.v.Volume.PV:
					if mode == "PV deleted" {
						w.WriteHeader(404)
						return
					}
					if mode == "claim reference cleared" {
						delete(clusterSSHStorageMap(f.pv, "spec"), "claimRef")
					}
					_ = json.NewEncoder(w).Encode(f.pv)
				case clusterSSHStorageVolumePrefix + f.v.Volume.PV:
					if mode == "Longhorn substituted" {
						clusterSSHStorageMap(f.vol, "metadata")["uid"] = newClusterUUID()
					}
					_ = json.NewEncoder(w).Encode(f.vol)
				default:
					t.Errorf("unexpected path %s", req.URL.Path)
					w.WriteHeader(400)
				}
			}))
			defer server.Close()
			runner := &kubernetesClusterStepRunner{kube: &kubernetesAPIClient{baseURL: server.URL, httpClient: server.Client()}}
			err := runner.awaitReplicaRelease(context.Background(), f.v)
			if (mode == "released") != (err == nil) || writes.Load() != 0 {
				t.Fatalf("unexpected outcome %v or %d writes", err, writes.Load())
			}
		})
	}
}

func TestReplacementBackupMustResolveToReadySurvivorSnapshot(t *testing.T) {
	f := releaseTestData(t)
	name := clusterActionJobName(f.v.Removal, "attempt:1:snapshot")
	b := sshStorageObject("postgresql.cnpg.io/v1", "Backup", "borealis", name)
	meta := clusterSSHStorageMap(b, "metadata")
	meta["uid"], meta["labels"] = f.v.BackupUID, map[string]any{"borealis.io/operation-id": f.v.Removal}
	b["spec"] = map[string]any{"method": "volumeSnapshot", "cluster": map[string]any{"name": "borealis-postgres"}}
	b["status"] = map[string]any{"phase": "completed", "method": "volumeSnapshot", "backupId": name, "instanceID": map[string]any{"podName": "borealis-postgres-2"}, "snapshotBackupStatus": map[string]any{"elements": []any{map[string]any{"type": "PG_DATA", "name": name}}}}
	s := sshStorageObject("snapshot.storage.k8s.io/v1", "VolumeSnapshot", "borealis", name)
	ref := map[string]any{"kind": "Backup", "apiVersion": "postgresql.cnpg.io/v1", "controller": true, "name": name, "uid": f.v.BackupUID}
	clusterSSHStorageMap(s, "metadata")["ownerReferences"] = []any{ref}
	s["spec"] = map[string]any{"source": map[string]any{"persistentVolumeClaimName": "borealis-postgres-2"}}
	status := map[string]any{"readyToUse": true, "boundVolumeSnapshotContentName": "snapcontent-" + newClusterUUID()}
	s["status"] = status
	if !f.v.backupReady(f.pg, b, s) {
		t.Fatal("valid survivor snapshot rejected")
	}
	status["readyToUse"] = false
	if f.v.backupReady(f.pg, b, s) {
		t.Fatal("pending snapshot accepted")
	}
	status["readyToUse"] = true
	ref["uid"] = newClusterUUID()
	if f.v.backupReady(f.pg, b, s) {
		t.Fatal("replacement Backup adopted")
	}
}

func TestReplacementReleaseReadbackAfterInterruption(t *testing.T) {
	for _, mode := range []string{"claim read interrupted", "temporary PV outage", "authority expired"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f := releaseTestData(t)
			clusterSSHStorageMap(f.pv, "status")["phase"] = "Released"
			reads, checks := 0, 0
			transport := &clusterSSHMembershipHTTP{transport: bootstrapRoundTripper(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet {
					t.Fatalf("unexpected mutation %s", req.Method)
				}
				payload := map[string]any{}
				code := http.StatusOK
				switch req.URL.Path {
				case clusterSSHStorageClaimsPath + "/" + f.v.Volume.Claim:
					reads++
					if reads == 1 && mode != "temporary PV outage" {
						return nil, io.EOF
					}
					code = http.StatusNotFound
				case clusterSSHStoragePVPrefix + f.v.Volume.PV:
					if mode == "temporary PV outage" && reads == 1 {
						code = http.StatusServiceUnavailable
					}
					payload = f.pv
				case clusterSSHStorageVolumePrefix + f.v.Volume.PV:
					payload = f.vol
				default:
					t.Fatalf("unexpected read %s", req.URL.Path)
				}
				b, err := json.Marshal(payload)
				if err != nil {
					t.Fatal(err)
				}
				return &http.Response{StatusCode: code, Body: io.NopCloser(bytes.NewReader(b))}, nil
			})}
			r := &kubernetesClusterStepRunner{kube: &kubernetesAPIClient{baseURL: "https://fixture.invalid", httpClient: &http.Client{Transport: transport}}}
			bound := &clusterSSHPreparedAdmissionRuntime{check: func(context.Context) error {
				checks++
				if mode == "authority expired" {
					return errClusterConflict
				}
				return nil
			}}
			ctx := context.WithValue(context.Background(), clusterSSHPreparedAdmissionRuntimeKey{}, bound)
			err := r.awaitReplicaRelease(ctx, f.v)
			if mode == "authority expired" {
				if err != errClusterConflict || reads != 1 {
					t.Fatal("stale controller continued", err, reads)
				}
			} else if err != nil || reads != 2 {
				t.Fatal("failed to reconcile", err, reads)
			}
			if checks != 1 || !transport.clean() {
				t.Fatal("authority or response custody lost", checks)
			}
		})
	}
}

func TestReplacementReleaseReportsCustodyBoundary(t *testing.T) {
	var message string
	ctx := context.WithValue(context.Background(), clusterSSHPreparationObserverKey{}, func(line string) { message = line })
	r := &kubernetesClusterStepRunner{}
	_, err := r.prepareReplicaSlot(ctx, clusterControllerOperation{ID: "private-input"}, nil)
	if err == nil || !strings.HasPrefix(message, "check=admission_retired_claim stage=permanent_removal_custody reason=") || strings.Contains(message, "private-input") {
		t.Fatal("unsafe or missing custody diagnostic", message)
	}
}

func TestReplacementReusesOnlyTheName(t *testing.T) {
	old, fresh := releaseTestData(t), releaseTestData(t)
	clusterSSHStorageMap(old.pv, "status")["phase"] = "Released"
	meta := clusterSSHStorageMap(fresh.claim, "metadata")
	meta["ownerReferences"] = []any{map[string]any{"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster", "name": "borealis-postgres", "uid": old.v.OwnerUID, "controller": true}}
	meta["annotations"] = map[string]any{"cnpg.io/pvcStatus": "ready"}
	clusterSSHStorageMap(fresh.vol, "spec")["nodeID"] = old.v.Node
	st := clusterSSHStorageMap(fresh.vol, "status")
	st["currentNodeID"], st["state"], st["robustness"] = old.v.Node, "attached", "healthy"
	objects := map[string]map[string]any{
		clusterSSHStorageClaimsPath + "/" + old.v.Volume.Claim: fresh.claim,
		clusterSSHStoragePVPrefix + old.v.Volume.PV:            old.pv,
		clusterSSHStorageVolumePrefix + old.v.Volume.PV:        old.vol,
		clusterSSHStoragePVPrefix + fresh.v.Volume.PV:          fresh.pv,
		clusterSSHStorageVolumePrefix + fresh.v.Volume.PV:      fresh.vol,
	}
	transport := bootstrapRoundTripper(func(req *http.Request) (*http.Response, error) {
		object := objects[req.URL.Path]
		if req.Method != http.MethodGet || object == nil {
			t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
		}
		b, err := json.Marshal(object)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(b))}, nil
	})
	r := &kubernetesClusterStepRunner{kube: &kubernetesAPIClient{baseURL: "https://fixture.invalid", httpClient: &http.Client{Transport: transport}}}
	verify := func() error { return r.verifyReplacementStorage(context.Background(), old.v, old.v.Node) }
	if err := verify(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		obj  map[string]any
		uid  string
	}{
		{"claim", fresh.claim, old.v.Volume.ClaimUID}, {"PV", fresh.pv, old.v.Volume.PVUID}, {"Longhorn", fresh.vol, old.v.Volume.VolumeUID},
	} {
		m := clusterSSHStorageMap(tc.obj, "metadata")
		original := m["uid"]
		m["uid"] = tc.uid
		if verify() == nil {
			t.Fatalf("reused retired %s identity", tc.name)
		}
		m["uid"] = original
	}
	// A rebuilt host can have a new name while Longhorn retains the old
	// disk registration. A reused CNPG serial does not transfer placement.
	const replacement = "replacement-engine"
	checkNewHost := func() error { return r.verifyReplacementStorage(context.Background(), old.v, replacement) }
	if checkNewHost() == nil {
		t.Fatal("accepted the retired host for a different replacement")
	}
	clusterSSHStorageMap(fresh.vol, "spec")["nodeID"] = replacement
	st["currentNodeID"] = replacement
	if checkNewHost() == nil {
		t.Fatal("accepted a fresh Longhorn attachment with retired PV affinity")
	}
	spec := clusterSSHStorageMap(fresh.pv, "spec")
	spec["nodeAffinity"] = map[string]any{"required": map[string]any{"nodeSelectorTerms": []any{map[string]any{
		"matchExpressions": []any{map[string]any{"key": "kubernetes.io/hostname", "operator": "In", "values": []any{replacement}}},
	}}}}
	if err := checkNewHost(); err != nil {
		t.Fatal(err)
	}
	if !clusterSSHPostgresVolumeAffinity(clusterSSHStorageMap(old.pv, "spec")["nodeAffinity"], old.v.Node) {
		t.Fatal("retired PV affinity changed")
	}
	clusterSSHStorageMap(old.pv, "spec")["persistentVolumeReclaimPolicy"] = "Delete"
	if checkNewHost() == nil {
		t.Fatal("old storage protection was lost")
	}
}

func TestReplacementRejectsIncompleteAttachmentEvidence(t *testing.T) {
	f := releaseTestData(t)
	for _, kind := range []string{"VolumeAttachment", "VolumeSnapshot", "Pod", "Deployment", "Job", "PersistentVolumeClaim"} {
		if !f.v.referenced(kind, map[string]any{}) {
			t.Fatalf("empty %s permitted", kind)
		}
	}
	for _, source := range []any{nil, map[string]any{}, map[string]any{"persistentVolumeName": 123}, map[string]any{"persistentVolumeName": f.v.Volume.PV}} {
		if !f.v.referenced("VolumeAttachment", map[string]any{"spec": map[string]any{"source": source}, "status": map[string]any{"attached": false}}) {
			t.Fatal("incomplete or outstanding CSI request permitted")
		}
	}
	if f.v.referenced("VolumeAttachment", map[string]any{"spec": map[string]any{"source": map[string]any{"persistentVolumeName": "pvc-" + newClusterUUID()}}}) {
		t.Fatal("unrelated volume blocked release")
	}
}

func TestReplacementReleaseUsesApprovedMemberID(t *testing.T) {
	// Adjacent etcd IDs can have the same float64 projection. Only the exact
	// approved payload belongs in the release transaction.
	const original = `{"ssh_preparation":{"targets":[{"prejoin":{"receipt":{"member_id":18446744073709551614}}}]}}`
	op := clusterControllerOperation{ID: newClusterUUID(), Kind: "ssh_onboarding", CurrentStep: "apply_membership", Attempt: 1, Payload: parseClusterJSON(original)}
	projected := op
	projected.Payload = map[string]any{"admission_ids": []string{newClusterUUID()}}
	ctx := context.Background()
	if _, _, err := replicaReleaseAuthority(ctx, op); err == nil {
		t.Fatal("unbound SSH operation authorized")
	}
	for _, receipt := range []string{original, strings.Replace(original, "614", "613", 1)} {
		checked := false
		bound := &clusterSSHPreparedAdmissionRuntime{operation: op, authority: clusterSSHPreparedAuthority{payload: receipt},
			check: func(context.Context) error { checked = true; return nil }}
		current := context.WithValue(ctx, clusterSSHPreparedAdmissionRuntimeKey{}, bound)
		got, payload, err := replicaReleaseAuthority(current, projected)
		if err != nil || !checked || payload != receipt || got.ID != op.ID || got.Attempt != op.Attempt {
			t.Fatal("did not bind the exact prepared payload under current authority")
		}
		bound.check = func(context.Context) error { return errClusterConflict }
		if _, _, err := replicaReleaseAuthority(current, projected); err == nil {
			t.Fatal("stale authority accepted")
		}
		bound.check = func(context.Context) error { return nil }
		bound.operation.ID = newClusterUUID()
		if _, _, err := replicaReleaseAuthority(current, projected); err == nil {
			t.Fatal("another operation accepted")
		}
	}
}
