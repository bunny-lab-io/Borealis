package main

import (
	"context"
	"database/sql"
	"testing"
)

// Scoped to the same positive singleton fixture and rolled back by the test.
func exerciseSSHExpansionApproval(t *testing.T, ctx context.Context, tx *sql.Tx, f expansionFence) {
	t.Helper()
	op := newClusterUUID()
	if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_state SET active_operation_id=$1,
 config_json=(config_json::jsonb||'{"custom":{"id":18446744073709551614}}')::text
 WHERE id=1 AND cluster_id=$2`, op, f.Installation); err != nil {
		t.Fatal(err)
	}
	old, err := readClusterSSHQueueSource(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	stable, err := old.approvalSource(2)
	if err != nil {
		t.Fatal(err)
	}
	work := clusterSSHQualificationWork{Source: stable}
	update := func(value string) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_state SET config_json=jsonb_set(config_json::jsonb,
 '{expansion_drain}',to_jsonb($1::text),false)::text WHERE id=1`, value); err != nil {
			t.Fatal(err)
		}
	}
	for _, item := range []expansionFence{f, f.transition(op, true), f.transition(op, false)} {
		update(expansionWire(item))
		if err := verifyClusterSSHSourceBinding(ctx, tx, work, 2, &f); err != nil {
			t.Fatal("authorized projection", err)
		}
		if err := checkClusterSSHSourceBinding(ctx, tx, work, 2); (err == nil) != (item == f) {
			t.Fatal("unprotected lock behavior changed")
		}
		if err := verifyClusterSSHSourceBinding(ctx, tx, work, 1, &f); err == nil {
			t.Fatal("v1 approval")
		}
	}
	for _, bad := range []string{"", expansionWire(f) + " ", expansionWire(f.transition(newClusterUUID(), true))} {
		update(bad)
		if err := verifyClusterSSHSourceBinding(ctx, tx, work, 2, &f); err == nil {
			t.Fatal("unapproved receipt")
		}
	}
	update(expansionWire(f.transition(op, true)))
	if _, err := readClusterSSHExpansionSource(ctx, tx, f, newClusterUUID()); err == nil {
		t.Fatal("foreign operation")
	}
	other := f
	other.System++
	if _, err := readClusterSSHExpansionSource(ctx, tx, other, op); err == nil {
		t.Fatal("foreign system")
	}
	if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_state SET config_json=jsonb_set(config_json::jsonb,
 '{custom,id}','18446744073709551615',false)::text WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if err := verifyClusterSSHSourceBinding(ctx, tx, work, 2, &f); err == nil {
		t.Fatal("operator metadata drift hidden")
	}
}
