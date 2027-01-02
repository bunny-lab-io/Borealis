package main

import (
	"fmt"
	"testing"
)

func TestDailyBackupReview(t *testing.T) {
	const uid = "cnpg-uid"
	proofs := map[string]dailyProof{}
	var rows []map[string]any
	for n := 1; n <= 15; n++ {
		id := fmt.Sprint(n)
		meta := map[string]any{"name": "daily-" + id, "namespace": "borealis", "uid": id, "resourceVersion": "v" + id,
			"creationTimestamp": fmt.Sprintf("2026-12-%02dT02:15:00Z", n),
			"ownerReferences":   []any{map[string]any{"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster", "name": "borealis-postgres", "uid": uid}},
			"labels":            map[string]any{"cnpg.io/scheduled-backup": "borealis-postgres-daily", "cnpg.io/cluster": "borealis-postgres"}}
		rows = append(rows, map[string]any{"metadata": meta, "status": map[string]any{"phase": "completed"},
			"spec": map[string]any{"method": "volumeSnapshot", "cluster": map[string]any{"name": "borealis-postgres"}}})
		proofs[id] = dailyProof{uid, "schedule", id, "v" + id, "snap" + id, true, true}
	}
	rows = append(rows, map[string]any{"metadata": map[string]any{"name": "prechange"}})
	review := func(want int, fail bool) {
		t.Helper()
		got, err := reviewDailyRetention(rows, true, uid, "schedule", proofs, 14)
		if (err != nil) != fail || len(got) != want || (want == 1 && (got[0].Name != "daily-1" || got[0].Proof != proofs["1"])) {
			t.Fatal(got, err)
		}
	}
	review(1, false)
	old := proofs["2"]
	for _, edit := range []func(*dailyProof){
		func(p *dailyProof) { p.BackupUID = "other" }, func(p *dailyProof) { p.ScheduleUID = "other" },
		func(p *dailyProof) { p.Version = "changed" }, func(p *dailyProof) { p.SnapshotUID = "snap1" },
	} {
		p := old
		edit(&p)
		proofs["2"] = p
		review(0, true)
	}
	for _, edit := range []func(*dailyProof){func(p *dailyProof) { p.Unheld = false }, func(p *dailyProof) { p.Recoverable = false }} {
		p := old
		edit(&p)
		proofs["2"] = p
		review(0, false)
	}
	proofs["2"] = old
	if _, err := reviewDailyRetention(rows, false, uid, "schedule", proofs, 1); err == nil {
		t.Fatal("partial list")
	}
	for i := 2; i <= 15; i++ {
		p := proofs[fmt.Sprint(i)]
		p.Recoverable = false
		proofs[p.BackupUID] = p
	}
	if got, err := reviewDailyRetention(rows, true, uid, "schedule", proofs, 1); err != nil || len(got) != 0 {
		t.Fatal("last copy", err, got)
	}
	rows[0]["metadata"].(map[string]any)["ownerReferences"] = []any{map[string]any{"kind": "ScheduledBackup"}}
	review(0, true)
}
