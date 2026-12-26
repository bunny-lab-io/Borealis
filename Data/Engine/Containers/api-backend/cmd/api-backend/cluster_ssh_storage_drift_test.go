package main

import (
	"context"
	"crypto/sha256"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestPairStorageTrace(t *testing.T) {
	f := newSSHStorageFixture(t, false)
	read := func() (clusterSSHStorageObservation, storageTrace) {
		t.Helper()
		trace := make(storageTrace)
		got, rejected := collectClusterSSHStorageTrace(context.Background(), f.a.Source, f.get, trace)
		if rejected != "" || len(got.receipts) != len(trace) {
			t.Fatalf("inventory: %s receipts=%d trace=%d", rejected, len(got.receipts), len(trace))
		}
		return got, trace
	}
	var window storageTraceWindow
	lease := f.a.Lease
	first, a := read()
	if window.compare(lease, a) != "" {
		t.Fatal("initial comparison")
	}
	list := f.objects[clusterSSHStorageClaimsPath]
	slices.Reverse(list["items"].([]any))
	clusterSSHStorageMap(list, "metadata")["resourceVersion"] = "400"
	second, b := read()
	if !reflect.DeepEqual(first, second) || window.compare(lease, b) != "" {
		t.Fatal("collection ordering or revision treated as drift")
	}
	meta := clusterSSHStorageMap(f.objects[clusterSSHStoragePostgresPath], "metadata")
	meta["resourceVersion"] = "481"
	meta["annotations"] = map[string]any{"sensitive.example/key": "private-value"}
	third, c := read()
	diff := window.compare(lease, c)
	if second.Requirements.observation == third.Requirements.observation || !strings.Contains(diff, "Cluster/") || !strings.Contains(diff, "metadata.resourceVersion") || !strings.Contains(diff, "metadata.annotations") || strings.Contains(diff, "private") || strings.Contains(diff, "sensitive") || strings.Contains(diff, "481") {
		t.Fatalf("unexpected diagnostic %q", diff)
	}
	lease.Generation++
	if window.compare(lease, a) != "" {
		t.Fatal("crossed generation")
	}
}

func TestPairStorageTraceBoundaries(t *testing.T) {
	var w storageTraceWindow
	var l clusterSSHTargetLease
	makeTrace := func(s string) storageTrace {
		tr := make(storageTrace)
		tr.add("private-path", sha256.Sum256([]byte(s)), "private-category", []map[string]any{{"metadata": map[string]any{"uid": s, "ownerReferences": s}, "spec": map[string]any{"nodeID": s, "size": s}, "status": map[string]any{"robustness": s}, "data": s}})
		return tr
	}
	a, b := makeTrace("private-1"), makeTrace("private-2")
	w.compare(l, a)
	diff := w.compare(l, b)
	for _, want := range []string{"Other/", "metadata.uid", "metadata.ownerReferences", "spec.nodeID", "spec.size", "status.robustness"} {
		if !strings.Contains(diff, want) || strings.Contains(diff, "private") {
			t.Fatalf("bad field projection %q", diff)
		}
	}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() { defer wg.Done(); w.compare(clusterSSHTargetLease{Generation: int64(i)}, b) }()
	}
	wg.Wait()
	if len(w.last) > 2 {
		t.Fatal("unbounded history")
	}
}
