package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func recoveryArtifactOriginFixture(t *testing.T) (map[string]map[string]any, clusterRecoveryArtifactReference) {
	t.Helper()
	f := newSSHStorageFixture(t, false)
	ns := sshStorageObject("v1", "Namespace", "", "borealis")
	f.objects["/api/v1/namespaces/borealis"] = ns
	cluster := sshStorageObject("engine.borealis.io/v1alpha1", "BorealisCluster", "borealis", "borealis")
	f.objects["/apis/engine.borealis.io/v1alpha1/namespaces/borealis/borealisclusters/borealis"] = cluster
	claims, ok := clusterSSHStorageList(f.objects[clusterSSHStorageClaimsPath], "PersistentVolumeClaim", "borealis", 16)
	if !ok {
		t.Fatal("invalid storage fixture")
	}
	var claim map[string]any
	for _, item := range claims {
		if clusterSSHStorageMap(item, "metadata")["name"] == clusterSharedArtifactPVCName {
			claim = item
		}
	}
	f.objects[clusterSSHStorageClaimsPath+"/"+clusterSharedArtifactPVCName] = claim
	name := cleanText(clusterSSHStorageMap(claim, "spec")["volumeName"])
	pv, volume := f.objects[clusterSSHStoragePVPrefix+name], f.objects[clusterSSHStorageVolumePrefix+name]
	uid := func(o map[string]any) string { return cleanText(clusterSSHStorageMap(o, "metadata")["uid"]) }
	ref := clusterRecoveryArtifactReference{NamespaceUID: uid(ns), PVCUID: uid(claim), PVName: name, PVUID: uid(pv),
		LonghornName: name, LonghornUID: uid(volume), ArtifactID: "engine-0123456789abcdef1234", ManifestSize: 412, ManifestSHA256: strings.Repeat("a", 64)}
	body, _ := json.Marshal(ref)
	annotations := map[string]any{"borealis.io/recovery-artifact": string(body)}
	clusterSSHStorageMap(cluster, "metadata")["annotations"] = annotations
	return f.objects, ref
}

func TestClusterRecoveryArtifactConversionAndAdmission(t *testing.T) {
	for _, required := range []bool{false, true} {
		op := clusterControllerOperation{Payload: map[string]any{}}
		if required {
			op.Payload[requireConversionRecoveryArtifact] = true
		}
		if slices.Contains(clusterNodeActionArgs(op, "EnrollCluster"), "--require-recovery-artifact") != required {
			t.Fatalf("conversion requirement changed for job, required=%v", required)
		}
	}
	objects, ref := recoveryArtifactOriginFixture(t)
	read := func(path string) (map[string]any, error) {
		var result clusterNativeObservationObject
		wire, err := json.Marshal(objects[path])
		if err != nil {
			return nil, err
		}
		err = json.Unmarshal(wire, &result)
		return result, err
	}
	if actual, reason := readConversionRecoveryArtifact(read); reason != "" || actual == nil || *actual != ref {
		t.Fatalf("original conversion reference = %v (%s)", actual, reason)
	}
	for _, path := range []string{"/api/v1/namespaces/borealis", clusterSSHStorageClaimsPath + "/" + clusterSharedArtifactPVCName, clusterSSHStoragePVPrefix + ref.PVName, clusterSSHStorageVolumePrefix + ref.LonghornName} {
		object := objects[path]
		before := clusterSSHStorageMap(object, "metadata")["uid"]
		clusterSSHStorageMap(object, "metadata")["uid"] = newClusterUUID()
		if actual, reason := readConversionRecoveryArtifact(read); actual != nil || reason == "" {
			t.Fatal("accepted replacement at original name")
		}
		clusterSSHStorageMap(object, "metadata")["uid"] = before
	}
	delete(clusterSSHStorageMap(clusterSSHStorageMap(objects["/apis/engine.borealis.io/v1alpha1/namespaces/borealis/borealisclusters/borealis"], "metadata"), "annotations"), "borealis.io/recovery-artifact")
	if actual, reason := readConversionRecoveryArtifact(read); actual != nil || reason == "" {
		t.Fatal("inferred content without original publisher evidence")
	}
	details := map[string]any{}
	recordAdmittedRecoveryArtifact(marshalClusterJSON(map[string]any{recoveryArtifactOriginKey: ref}), details)
	if details["recovery_artifact_status"] != "required" || details["recovery_artifact"] != ref {
		t.Fatalf("admission lost original source: %v", details)
	}
	for _, cfg := range []string{`{"recovery_artifact_origin":null}`, `{"recovery_artifact_origin":{}}`, `{"recovery_artifact_origin":false}`} {
		details = map[string]any{}
		recordAdmittedRecoveryArtifact(cfg, details)
		if details["recovery_artifact_status"] != "required" || details["recovery_artifact"] != nil {
			t.Fatalf("unknown evidence bypassed or proved recovery: %v", details)
		}
	}
	details = map[string]any{}
	recordAdmittedRecoveryArtifact(`{"k3s_version":"v1"}`, details)
	if len(details) != 0 {
		t.Fatalf("changed an earlier cohort's contract: %v", details)
	}
}
