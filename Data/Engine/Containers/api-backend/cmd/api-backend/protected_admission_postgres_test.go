package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// The v2 authorization must be minted after the seed is present. Never
// manufacture a replacement digest or adjust an already approved payload.
func seedProtectedPairOrigin(t *testing.T, f sshPreparationAuthorityFixture, origin *expansionFence) {
	t.Helper()
	if err := f.c.store.db.QueryRowContext(f.ctx, `SELECT cluster_id,system_identifier::text
 FROM engine.cluster_state CROSS JOIN pg_catalog.pg_control_system() WHERE id=1`).Scan(&origin.Installation, &origin.System); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE engine.cluster_state SET config_json=jsonb_set(config_json::jsonb,'{expansion_drain}',to_jsonb($1::text))::text
 WHERE id=1 AND NOT(config_json::jsonb ? 'expansion_drain')`, expansionWire(*origin))
}

// Real PostgreSQL locks and approval, synthetic controller evidence and
// conditional HTTP targets. Only the close may be sent. Recreate the
// controller adapter after each tick, including the ambiguous response.
func exerciseProtectedPairAdmission(t *testing.T) {
	s := newExpansionTrial()
	s.origin.Epoch = 1
	f, _, prepared, _ := preparedAdmissionWithOrigin(t, false, &s.origin, true)
	schedulerOwnershipFixture(t)
	db, ctx := f.c.store.db, f.ctx
	if prepared.authorization.Version != 2 {
		t.Fatal("legacy fixture")
	}
	observer, err := sql.Open("postgres", os.Getenv("BOREALIS_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	var expiry int64
	if err := db.QueryRowContext(ctx, `SELECT expires_at,timeline_id FROM engine.cluster_application_leases
 CROSS JOIN pg_catalog.pg_control_checkpoint() WHERE name=$1 AND holder=$2`, clusterControllerLeaseName, f.c.holder).Scan(&expiry, &s.p.timeline); err != nil {
		t.Fatal(err)
	}
	s.p.system = s.origin.System
	s.p.operation = operationOwner{ID: f.op.ID, Holder: f.c.holder, Attempt: f.op.Attempt, Generation: prepared.receipt.Targets[0].Generation}
	s.g.owner, s.g.until = s.p.operation, time.Unix(expiry, 0)
	s.g.primary = expansionPrimary{"borealis-postgres-1", "pv-1", "synthetic-primary", s.origin.System, s.p.timeline}
	meta := clusterSSHStorageMap(s.cr, "metadata")
	meta["generation"] = json.Number("1")
	clusterSSHStorageMap(meta, "annotations")[expansionClosureKey] = expansionWire(s.origin)
	closed := s.origin.transition(f.op.ID, true)
	var sent int
	kube := &kubernetesAPIClient{baseURL: "https://kube.test", httpClient: &http.Client{Transport: bootstrapRoundTripper(func(req *http.Request) (*http.Response, error) {
		obj := map[string]map[string]any{clusterSSHStoragePostgresPath: s.db, expansionProjection: s.cr}[req.URL.Path]
		if obj == nil {
			t.Fatal("unknown target", req.URL.Path)
		}
		if req.Method == http.MethodGet {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(expansionWire(obj)))}, nil
		}
		var patch map[string]any
		if req.Method != http.MethodPatch || req.URL.Path != expansionProjection || sent != 0 || json.NewDecoder(req.Body).Decode(&patch) != nil {
			t.Fatal("unexpected mutation")
		}
		// The send must follow the committed reservation on a different
		// connection and release all operation locks before network I/O.
		var intent string
		if err := observer.QueryRowContext(ctx, `SELECT details_json::jsonb->>'intent' FROM engine.cluster_operation_events
 WHERE operation_id=$1 AND event_type='expansion_mutation' AND state='pending'`, f.op.ID).Scan(&intent); err != nil ||
			intent != expansionAnnotation(patch, expansionReceiptKey) || db.Stats().InUse != 0 || !s.deliver(t, obj, patch) || expansionAnnotation(obj, expansionClosureKey) != expansionWire(closed) {
			t.Fatal("uncommitted or mismatched close", err)
		}
		sent++
		return nil, io.ErrUnexpectedEOF
	})}}
	adapter := func() *clusterController {
		t.Helper()
		w, err := protectedExpansionWriter(kube, s.origin, s.p, func(context.Context, *sql.Tx) (expansionGate, error) { return s.g, nil })
		if err != nil {
			t.Fatal(err)
		}
		c := clusterController{holder: f.c.holder, store: f.c.store, startup: &initialControllerStartup{pendingDB: db}, runner: &kubernetesClusterStepRunner{kube: kube, protected: &w}}
		w.witness = func(context.Context, *sql.Tx, expansionObservation) (expansionRead, error) {
			t.Fatal("requested unapproved policy change")
			return expansionRead{}, errExpansionHeld
		}
		return &c
	}
	if _, err := adapter().advanceProtectedPair(ctx); err == nil || sent != 0 {
		t.Fatal("unreserved admission")
	}
	if err := f.c.reserveClusterSSHPreparedAdmissionRun(ctx, f.op, prepared, preparedAdmissionReservationObservation(t, f, prepared)); err != nil {
		t.Fatal(err)
	}
	prior, err := observer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer prior.Rollback()
	var held bool
	if err := prior.QueryRowContext(ctx, expansionShared, s.origin.Installation).Scan(&held); err != nil || !held {
		t.Fatal(err)
	}
	if _, err := adapter().advanceProtectedPair(ctx); !errors.Is(err, errExpansionHeld) || sent != 0 {
		t.Fatal("ignored open transaction", err)
	}
	if err := prior.Rollback(); err != nil {
		t.Fatal(err)
	}
	if step, err := adapter().advanceProtectedPair(ctx); !step || !errors.Is(err, errExpansionCommit) || sent != 1 {
		t.Fatal("missing lost response", step, err, sent)
	}
	for _, expected := range []string{"applied", "drain and record SQL", "observe"} {
		if step, err := adapter().advanceProtectedPair(ctx); !step || err != nil {
			t.Fatal("restart", expected, step, err)
		}
	}
	var events, receipt string
	if err := observer.QueryRowContext(ctx, `SELECT config_json::jsonb->>'expansion_drain',
 (SELECT string_agg(state,',' ORDER BY id) FROM engine.cluster_operation_events WHERE operation_id=$1 AND event_type='expansion_mutation')
 FROM engine.cluster_state WHERE id=1 AND active_operation_id=$1`, f.op.ID).Scan(&receipt, &events); err != nil || receipt != expansionWire(closed) || events != "pending,applied" || sent != 1 {
		t.Fatal("unreconciled admission", err, events, sent)
	}
}
