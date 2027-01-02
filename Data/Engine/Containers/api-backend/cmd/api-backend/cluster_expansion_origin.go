package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"
)

const expansionProjection = "/apis/engine.borealis.io/v1alpha1/namespaces/borealis/borealisclusters/borealis"

// Derive the expected initial identity from the protected host receipt.
// Neither a SQL nor a Kubernetes absence can establish this binding.
func initialExpansionOrigin(r initialRead) (expansionFence, error) {
	b := r.Bootstrap.Receipt
	if !b.Seed.Valid() || !vipScopeUUID(b.DatabaseUID) ||
		!vipScopeUUID(b.ProjectionUID) || b.ProjectionUID == b.DatabaseUID || r.Bootstrap.First.SystemID == 0 {
		return expansionFence{}, errExpansionHeld
	}
	return expansionFence{Installation: b.Seed.ClusterID, Projection: b.ProjectionUID, Database: b.DatabaseUID,
		Operation: b.Seed.OperationID, Epoch: 1, System: r.Bootstrap.First.SystemID}, nil
}

// Called before the first controller exists, under the original verified host
// lock. The inactive, claimed-by-no-one SQL seed goes first. It cannot grant
// execution. On interruption compare both records before attempting any CAS.
func prepareInitialClosure(ctx context.Context, kube *kubernetesAPIClient, persist func(context.Context, expansionFence, bool) error, r initialRead, owner string, check func(context.Context) error) error {
	f, err := initialExpansionOrigin(r)
	if err != nil || r.Actor != installer || initialStep(r, time.Now()) != initialController || kube == nil || persist == nil || owner == "" || check == nil {
		return errExpansionHeld
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	read := func() (clusterSSHStorageIdentity, bool, error) {
		var obj clusterNativeObservationObject
		if err := kube.clusterSSHPrivateJSON(ctx, http.MethodGet, expansionProjection, nil, &obj); err != nil {
			return clusterSSHStorageIdentity{}, false, err
		}
		return initialExpansionProjection(obj, f, r.Bootstrap.Receipt.Seed.SourceSHA, owner)
	}
	id, exists, err := read()
	if err != nil || check(ctx) != nil {
		return errors.Join(errExpansionHeld, err)
	}
	if err := persist(ctx, f, exists); err != nil {
		return err
	}
	if exists {
		return check(ctx)
	}
	if err := check(ctx); err != nil {
		return err
	}
	// A delayed create can no longer apply after the successful CAS changes
	// this exact resourceVersion, including when the first response was lost.
	patch := map[string]any{"metadata": map[string]any{"uid": id.UID, "resourceVersion": id.Revision,
		"annotations": map[string]string{expansionClosureKey: expansionWire(f)}}}
	var result clusterNativeObservationObject
	send := kube.clusterSSHPrivateJSON(ctx, http.MethodPatch, expansionProjection, patch, &result)
	after, ok, err := read()
	if err != nil || !ok || after.Revision == id.Revision {
		return errors.Join(errExpansionHeld, err, send)
	}
	return check(ctx)
}

func initialExpansionProjection(obj map[string]any, f expansionFence, sha, owner string) (clusterSSHStorageIdentity, bool, error) {
	id, valid := expansionTarget(obj, f, false)
	meta, spec := nestedMap(obj, "metadata"), nestedMap(obj, "spec")
	ann := nestedMap(meta, "annotations")
	value, exists := ann[expansionClosureKey]
	_, effect := ann[expansionReceiptKey]
	if !valid || !clusterNativeObservationFieldNames(meta, "annotations") ||
		!clusterNativeObservationFieldNames(ann, initialOwnerAnnotation, expansionClosureKey, expansionReceiptKey) ||
		owner == "" || ann[initialOwnerAnnotation] != owner || effect || (exists && value != expansionWire(f)) ||
		spec["baselineSHA"] != sha || spec["accessMode"] != "Direct" || spec["clusterVIP"] != nil ||
		!sourceJSONEqual(spec["activeSize"], 1) || !sourceJSONEqual(spec["desiredSize"], 1) {
		return id, false, errExpansionHeld
	}
	return id, exists, nil
}

func seedExpansionReceipt(ctx context.Context, tx *sql.Tx, f expansionFence, seed installationSeed, published bool) error {
	var missing bool
	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT NOT(config_json::jsonb ? 'expansion_drain'),COALESCE(config_json::jsonb->>'expansion_drain','')
 FROM engine.cluster_state WHERE id=1 AND cluster_id=$1 AND baseline_sha=$2 AND enabled=0 AND status='Initializing'
 AND active_size=1 AND desired_size=1 AND active_operation_id IS NULL AND hmr_state='inactive'
 AND NOT EXISTS(SELECT FROM engine.cluster_operations)
 AND NOT EXISTS(SELECT FROM engine.cluster_application_leases)
 AND (SELECT count(*)=1 AND bool_and(id=$3 AND membership_state='Pending Quorum' AND application_state='standby') FROM engine.cluster_nodes)
 FOR UPDATE NOWAIT`, f.Installation, seed.SourceSHA, seed.OriginalNodeID).Scan(&missing, &raw); err != nil {
		return errors.Join(errExpansionHeld, err)
	}
	if !missing && raw == expansionWire(f) {
		return nil
	}
	if !missing || published {
		return errExpansionHeld
	}
	if err := tx.QueryRowContext(ctx, `UPDATE engine.cluster_state SET config_json=jsonb_set(config_json::jsonb,'{expansion_drain}',to_jsonb($1::text),true)::text
 WHERE id=1 AND NOT(config_json::jsonb ? 'expansion_drain') RETURNING config_json::jsonb->>'expansion_drain'`, expansionWire(f)).Scan(&raw); err != nil || raw != expansionWire(f) {
		return errors.Join(errExpansionHeld, err)
	}
	return nil
}

// Read-only check for the sealed handoff. A lost field here is never seeded
// again. Controller leases may already exist during claim recovery.
func verifyInitialProjection(ctx context.Context, kube *kubernetesAPIClient, r initialRead, owner string) error {
	f, err := initialExpansionOrigin(r)
	if err != nil || kube == nil {
		return errExpansionHeld
	}
	ctx, cancel := context.WithTimeout(ctx, clusterControllerLeaseAcquireTimeout)
	defer cancel()
	var obj clusterNativeObservationObject
	if err := kube.clusterSSHPrivateJSON(ctx, http.MethodGet, expansionProjection, nil, &obj); err != nil {
		return err
	}
	_, ok, err := initialExpansionProjection(obj, f, r.Bootstrap.Receipt.Seed.SourceSHA, owner)
	if err != nil || !ok {
		return errExpansionHeld
	}
	return ctx.Err()
}

func verifyInitialClosure(ctx context.Context, kube *kubernetesAPIClient, db *sql.DB, r initialRead, owner string) error {
	f, err := initialExpansionOrigin(r)
	if err != nil || kube == nil || db == nil {
		return errExpansionHeld
	}
	ctx, cancel := context.WithTimeout(ctx, clusterControllerLeaseAcquireTimeout)
	defer cancel()
	if err := verifyInitialProjection(ctx, kube, r, owner); err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if !initialRWMatches(ctx, tx, f.System) {
		return errExpansionHeld
	}
	var matches bool
	if err := tx.QueryRowContext(ctx, `SELECT config_json::jsonb->>'expansion_drain'=$2 FROM engine.cluster_state
 WHERE id=1 AND cluster_id=$1 AND enabled=0 AND status='Initializing' AND active_size=1 AND desired_size=1
 AND active_operation_id IS NULL AND hmr_state='inactive'`, f.Installation, expansionWire(f)).Scan(&matches); err != nil || !matches {
		return errors.Join(errExpansionHeld, err)
	}
	return tx.Rollback()
}
