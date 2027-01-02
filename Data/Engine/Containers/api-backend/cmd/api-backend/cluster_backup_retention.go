package main

import (
	"errors"
	"sort"
	"time"
)

// Non-mutating review of a single complete observation. Each proof is from
// an independent schedule attribution, hold inventory and backing read.
// A label, successful historical job or matching name cannot supply it.
type dailyProof struct {
	ClusterUID, ScheduleUID, BackupUID, Version, SnapshotUID string
	Unheld, Recoverable                                      bool
}
type dailyCandidate struct {
	Name    string
	Proof   dailyProof
	Created time.Time
}

func reviewDailyRetention(items []map[string]any, complete bool, clusterUID, scheduleUID string,
	proofs map[string]dailyProof, retain int) ([]dailyCandidate, error) {
	const cluster = "borealis-postgres"
	const schedule = "borealis-postgres-daily"
	if !complete || clusterUID == "" || scheduleUID == "" || retain < 1 {
		return nil, errors.New("incomplete daily backup scope")
	}
	var verified []dailyCandidate
	names, uids, snapshots := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, b := range items {
		m := nestedMap(b, "metadata")
		labels := nestedMap(m, "labels")
		if labels["cnpg.io/scheduled-backup"] != schedule {
			continue
		}
		spec := nestedMap(b, "spec")
		owners := anySlice(m["ownerReferences"])
		if m["namespace"] != "borealis" || labels["cnpg.io/cluster"] != cluster || len(owners) != 1 ||
			spec["method"] != "volumeSnapshot" || nestedMap(spec, "cluster")["name"] != cluster {
			return nil, errors.New("ambiguous scheduled backup")
		}
		owner, _ := owners[0].(map[string]any)
		if owner["apiVersion"] != "postgresql.cnpg.io/v1" || owner["kind"] != "Cluster" || owner["name"] != cluster || owner["uid"] != clusterUID {
			return nil, errors.New("daily backup owner changed")
		}
		name, _ := m["name"].(string)
		uid, _ := m["uid"].(string)
		version, _ := m["resourceVersion"].(string)
		created, err := time.Parse(time.RFC3339Nano, cleanText(m["creationTimestamp"]))
		if err != nil || name == "" || uid == "" || version == "" || names[name] || uids[uid] {
			return nil, errors.New("invalid daily backup identity")
		}
		names[name], uids[uid] = true, true
		if m["deletionTimestamp"] != nil || nestedMap(b, "status")["phase"] != "completed" {
			continue
		}
		p, ok := proofs[uid]
		if !ok || p.ClusterUID != clusterUID || p.ScheduleUID != scheduleUID || p.BackupUID != uid || p.Version != version ||
			p.SnapshotUID == "" || snapshots[p.SnapshotUID] {
			return nil, errors.New("refresh daily backup provenance and custody")
		}
		snapshots[p.SnapshotUID] = true
		if p.Unheld && p.Recoverable {
			verified = append(verified, dailyCandidate{name, p, created})
		}
	}
	sort.Slice(verified, func(i, j int) bool {
		if verified[i].Created.Equal(verified[j].Created) {
			return verified[i].Proof.BackupUID < verified[j].Proof.BackupUID
		}
		return verified[i].Created.After(verified[j].Created)
	})
	if len(verified) <= retain {
		return nil, nil
	}
	// Review only. No deletion or stored authorization. A future executor must
	// refresh the inventory and use exact UID and resourceVersion preconditions.
	return verified[retain:], nil
}
