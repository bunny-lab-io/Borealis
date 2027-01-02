package main

import (
	"testing"
	"time"
)

func TestAutomaticReturnSoakRequiresContinuousObservation(t *testing.T) {
	for _, change := range []string{"no change", "new pod", "new owner", "new attempt", "new incident", "gap", "clock regression", "restart"} {
		t.Run(change, func(t *testing.T) {
			var w automaticReturnSoak
			now := time.Unix(800, 0)
			id, owner, pod, attempt := "a", "owner", "pod", int64(1)
			for elapsed := time.Duration(0); elapsed < clusterAutomaticHealthyTime; elapsed += 5 * time.Second {
				start, done := w.observe(id, owner, pod, attempt, now.Add(elapsed))
				if start != (elapsed == 0) || done {
					t.Fatal("unexpected early health credit", elapsed, start, done)
				}
			}
			at := now.Add(clusterAutomaticHealthyTime)
			switch change {
			case "new pod":
				pod += "2"
			case "new owner":
				owner += "2"
			case "new attempt":
				attempt++
			case "new incident":
				id += "2"
			case "gap":
				at = at.Add(clusterControllerLeaseRenewalGrace)
			case "clock regression":
				at = now
			case "restart":
				w = automaticReturnSoak{}
			}
			start, done := w.observe(id, owner, pod, attempt, at)
			if done != (change == "no change") || start == done {
				t.Fatal("incorrect final observation", start, done)
			}
		})
	}
}

func exerciseAutomaticExit(t *testing.T, f automaticRecoveryPostgresFixture, r clusterAutomaticRecoveryRecord, owner string) {
	t.Helper()
	c := f.c.controller
	s, err := readAutomaticMaintenance(f.ctx, c.store.db, c.holder, r.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	c.now = func() time.Time { return now }
	if err := c.observeAutomaticReturn(f.ctx, s, owner); err != nil {
		t.Fatal(err)
	}
	// Deterministic samples use the same transaction and clock as the controller.
	for elapsed := 5 * time.Second; elapsed <= clusterAutomaticHealthyTime; elapsed += 5 * time.Second {
		now = now.Add(5 * time.Second)
		if err := c.observeAutomaticReturn(f.ctx, s, owner); err != nil {
			t.Fatal(elapsed, err)
		}
	}
	var restores, events int
	err = c.store.db.QueryRowContext(f.ctx, `SELECT count(*) FROM engine.cluster_operations o JOIN engine.cluster_state c ON c.active_operation_id=o.id
		WHERE o.kind='node_maintenance' AND o.target_node_id=$1 AND o.state='queued' AND o.payload_json::jsonb->>'action'='exit'
		AND o.payload_json::jsonb->>'supersedes_automatic_incident'=$2 AND o.payload_json::jsonb->>'maintenance_role_uid'=$3`, r.NodeID, r.OperationID, r.NodeUID).Scan(&restores)
	if err != nil || restores != 1 {
		t.Fatal("exclusive restore missing", restores, err)
	}
	err = c.store.db.QueryRowContext(f.ctx, `SELECT count(*) FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='original_return_soak_completed'`, r.OperationID).Scan(&events)
	if err != nil || events != 1 {
		t.Fatal("completion evidence missing", events, err)
	}
	if err := c.observeAutomaticReturn(f.ctx, s, owner); err == nil {
		t.Fatal("stale incident retained restore authority")
	}
}
