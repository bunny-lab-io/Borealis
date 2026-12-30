package main

import (
	"context"
	"database/sql"
	"errors"
)

// A projection, receipt or SQL lease is never a transaction witness. The
// existing controller boundaries supply current ownership, replication,
// lineage and independent acknowledged data for the selected operation.
type protectedExpansionEvidence struct {
	gate    func(context.Context, *sql.Tx) (expansionGate, error)
	witness func(context.Context, *sql.Tx, expansionObservation) (expansionRead, error)
	proof   func(context.Context, string, int64) (expansionProof, error)
}

func (p protectedExpansionEvidence) writer(k *kubernetesAPIClient, origin expansionFence) (expansionWriter, error) {
	w, err := protectedExpansionWriter(k, origin, expansionProof{}, p.gate)
	if err != nil {
		return expansionWriter{}, err
	}
	if p.proof != nil {
		w.witness = p.witness
	}
	w.selectProof = func(ctx context.Context, id string, attempt int64) (expansionWriter, error) {
		if p.proof == nil || p.witness == nil || !vipScopeUUID(id) || id == origin.Operation || attempt <= 0 || ctx.Err() != nil {
			return expansionWriter{}, errExpansionHeld
		}
		proof, err := p.proof(ctx, id, attempt)
		if err != nil || proof.operation.ID != id || proof.operation.Attempt != attempt || ctx.Err() != nil {
			return expansionWriter{}, errors.Join(errExpansionHeld, err)
		}
		// The observer captures the owner at construction. Never update a
		// shared writer's proof in place while holders or operations change.
		selected, err := protectedExpansionWriter(k, origin, proof, p.gate)
		if err != nil {
			return expansionWriter{}, err
		}
		selected.runtime = w.runtime
		selected.witness = p.witness
		return selected, nil
	}
	return w, nil
}

// The admitted pair, not whichever administrative job happens to be current,
// identifies the historical protected transition on a recovered controller.
func (w expansionWriter) recoveredPair(ctx context.Context, db *sql.DB, e topologyEvidence) (expansionWriter, error) {
	id, _ := e.State.Config["current_admission_operation_id"].(string)
	if w.selectProof == nil || db == nil || !vipScopeUUID(id) || id == w.origin.Operation || e.State.ClusterID != w.origin.Installation ||
		e.State.ActiveSize != 3 || e.State.DesiredSize != 3 || e.State.ActiveOperation != "" {
		return expansionWriter{}, errExpansionHeld
	}
	var attempt int64
	err := db.QueryRowContext(ctx, `SELECT o.attempt FROM engine.cluster_state s JOIN engine.cluster_operations o ON o.id=$1
 WHERE s.id=1 AND s.cluster_id=$2 AND s.active_size=3 AND s.desired_size=3 AND s.active_operation_id IS NULL
 AND s.config_json::jsonb->>'current_admission_operation_id'=o.id AND o.kind='ssh_onboarding' AND o.state='succeeded'
 AND o.current_step='complete' AND o.finished_at IS NOT NULL AND COALESCE(o.error_text,'')=''`, id, w.origin.Installation).Scan(&attempt)
	if err != nil {
		return expansionWriter{}, errors.Join(errExpansionHeld, err)
	}
	return w.selectProof(ctx, id, attempt)
}
