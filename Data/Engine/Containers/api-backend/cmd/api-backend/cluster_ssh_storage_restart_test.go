package main

import (
	"context"
	"net/url"
	"testing"
)

func TestClusterSSHInfrastructureAfterRestart(t *testing.T) {
	const node = "borealis-node-01"
	for _, path := range []string{
		clusterSSHCertManagerPodsPath("cert-manager", node), clusterSSHCertManagerPodsPath("cert-manager-cainjector", node),
		clusterSSHCertManagerPodsPath("cert-manager-webhook", node), clusterSSHCNPGPodsPath(node), clusterSSHKubeVIPPodsPath(node),
		clusterSSHLonghornPluginPodsPath(node), clusterSSHLonghornManagerPodsPath(node), clusterSSHInstancePodsPath(node),
		clusterSSHLonghornAttacherPodsPath(node), clusterSSHLonghornDriverPodsPath(node), clusterSSHLonghornUIPodsPath(node),
		clusterSSHLonghornProvisioner.podsPath(node), clusterSSHLonghornResizer.podsPath(node), clusterSSHLonghornSnapshotter.podsPath(node),
		clusterSSHSnapshotPodsPath(node), clusterSSHSystemUpgradePodsPath(node),
	} {
		u, err := url.Parse(path)
		if err != nil {
			t.Fatal(err)
		}
		// Kubernetes must filter before enforcing the bounded list limit. Running-only
		// selectors would hide pending replacements and uncertain observations.
		if u.Query().Get("fieldSelector") != "status.phase!=Succeeded,status.phase!=Failed,spec.nodeName="+node || u.Query().Get("limit") == "" || u.Query().Get("labelSelector") == "" {
			t.Errorf("wrong inventory scope %q", path)
		}
	}
	u, _ := url.Parse(clusterSSHSiteWorkerPodsPath(node))
	if u.Query().Get("fieldSelector") != "spec.nodeName="+node {
		t.Fatal("worker ownership census changed")
	}
	for _, phase := range []string{"Pending", "Unknown", "Failed", "Succeeded"} {
		f := newSSHStorageFixture(t, false)
		path := clusterSSHCertManagerPodsPath("cert-manager", f.a.Source.Members[0].Name)
		obj := f.objects[path]["items"].([]any)[0].(map[string]any)
		clusterSSHStorageMap(obj, "status")["phase"] = phase
		if _, err := observeClusterSSHStorage(context.Background(), f.a.Source, f.get); err == nil {
			t.Fatalf("accepted %s cert-manager in live inventory", phase)
		}
	}
}
