package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestManagedReleasePromotionReconcilesWireGuardRouteImage(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "Data/Engine/K3s/cluster")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	// Capture the arguments at the actual managed release subprocess boundary.
	if err := os.WriteFile(filepath.Join(dir, "reconcile-node-workloads.py"), []byte("import sys\nprint(' '.join(sys.argv[1:]))\n"), 0644); err != nil {
		t.Fatal(err)
	}
	m := manager{repoRoot: root, nodeName: "engine-01"}
	result, err := m.promoteCandidate(context.Background(), strings.Repeat("a", 40), "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result["output"].(string), "--reconcile-route-image") {
		t.Fatal("published release skipped WireGuard route reconciliation")
	}
}
