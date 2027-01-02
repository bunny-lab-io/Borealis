package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Public original bindings only. No job, running controller, credential,
// lease or current release belongs in this irreversible record.
type initialAuthority struct {
	initialIntent
	Member                                  topologyMember
	Storage                                 firstDatabase
	VoterName, APIServiceUID, WebServiceUID string
	Origin                                  expansionFence
	Deployment, Namespace, ClusterDigest    string
	WireGuard                               initialWireGuardBinding
	Images                                  map[string]string
	Bound                                   string
}

const initialCompletionKey = "borealis.io/initial-completion"

func initialDigest(v any) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(expansionWire(v))))
}

func (a initialAuthority) valid() bool {
	return a.validWithIdentity(initialDevelopmentIdentity(a.initialIntent))
}

func (a initialAuthority) validWithIdentity(identity string) bool {
	m, s, f := a.Member, a.Seed, a.Origin
	if !a.initialIntent.Valid() || !initialReleaseBound(a.initialIntent, identity) ||
		m.NodeID != s.OriginalNodeID || m.MachineID != s.MachineID || m.VoterID == 0 || !clusterSSHStorageName(m.Name) ||
		len(validateClusterIP("node", m.Address)) != 0 || !a.WireGuard.Bound() || f.Installation != s.ClusterID || f.Operation != s.OperationID ||
		!clusterbootstrap.ValidK3sMemberName(a.VoterName, m.Name) || a.Storage.NodeID != m.NodeID || a.Storage.ClusterUID != f.Database || a.Storage.SystemID != f.System || a.Storage.VolumeHandle == "" ||
		f.System == 0 || f.Epoch != 1 || f.Closed || !clusterBootstrapDigestPattern.MatchString(a.Bound) ||
		!clusterBootstrapDigestPattern.MatchString(a.ClusterDigest) || len(a.Images) != len(permanentRoles) {
		return false
	}
	seen := map[string]bool{}
	for _, id := range []string{s.ClusterID, s.OperationID, m.NodeID, m.UID, a.Deployment, a.Namespace, a.WireGuard.UID, a.APIServiceUID, a.WebServiceUID, a.Storage.ClaimUID, a.Storage.PVUID, a.Storage.VolumeUID, f.Projection, f.Database} {
		if !vipScopeUUID(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	for _, role := range permanentRoles {
		if !(clusterbootstrap.InitialWorkload{Role: role}).ValidImage(a.Images[role]) {
			return false
		}
	}
	return true
}

func (a initialAuthority) matches(p initialReceipt) bool {
	if !p.reached(initialBindController) || !p.valid(a.initialIntent) || !a.valid() {
		return false
	}
	p.Sequence = 1 + slices.Index(initialOrder, initialBindController)
	return p.ControllerUID == a.Deployment && p.Identity.NodeUID == a.Member.UID && p.Identity.VoterID == a.Member.VoterID &&
		p.Identity.WireGuard == a.WireGuard && p.Storage == a.Storage && p.Binding.KubeSystemUID == a.Namespace &&
		p.Binding.DatabaseUID == a.Origin.Database && p.Binding.ProjectionUID == a.Origin.Projection && initialDigest(p) == a.Bound
}

// The original host publishes once under the same journal lock, never as a
// reaction to a missing record after sealing. A lost commit is reconciled from
// the existing row. The pending row is only a locator for native observation.
func saveInitialAuthority(ctx context.Context, db *sql.DB, a initialAuthority, check func(context.Context) error) error {
	if db == nil || !a.valid() || check == nil || check(ctx) != nil {
		return errBootstrapPassive
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := saveInitialAuthorityTx(ctx, tx, a, check); err != nil {
		return err
	}
	return commitExpansion(tx)
}

func saveInitialAuthorityTx(ctx context.Context, tx *sql.Tx, a initialAuthority, check func(context.Context) error) error {
	if !initialRWMatches(ctx, tx, a.Origin.System) || lockInitialMembership(ctx, tx) != nil {
		return errBootstrapPassive
	}
	state, err := observeInitialMember(ctx, tx, a.Seed, a.Member, a.Release)
	if err != nil || state != observationPresent {
		return errors.Join(errBootstrapPassive, err)
	}
	var raw sql.NullString
	var present bool
	err = tx.QueryRowContext(ctx, `SELECT config_json::jsonb ? 'initial_origin',config_json::jsonb->>'initial_origin'
      FROM engine.cluster_state WHERE id=1 AND NOT(config_json::jsonb ? 'initial_completion')
      AND config_json::jsonb->>'expansion_drain'=$1 AND NOT EXISTS(SELECT FROM engine.cluster_application_leases) FOR UPDATE NOWAIT`, expansionWire(a.Origin)).Scan(&present, &raw)
	if err != nil {
		return err
	}
	if present {
		if !raw.Valid || raw.String != expansionWire(a) {
			return errBootstrapPassive
		}
		return check(ctx)
	}
	if check(ctx) != nil {
		return errBootstrapPassive
	}
	if err = tx.QueryRowContext(ctx, `UPDATE engine.cluster_state SET config_json=jsonb_set(config_json::jsonb,
      '{initial_origin}',to_jsonb($1::text))::text WHERE id=1 AND enabled=0 AND NOT(config_json::jsonb ? 'initial_origin')
      RETURNING config_json::jsonb->>'initial_origin'`, expansionWire(a)).Scan(&raw); err != nil || raw.String != expansionWire(a) || check(ctx) != nil {
		return errors.Join(errBootstrapPassive, err)
	}
	return ctx.Err()
}

func readInitialAuthority(ctx context.Context, db *sql.DB, installation string) (initialAuthority, bool, error) {
	var a initialAuthority
	var raw, system string
	var enabled, completed bool
	if db == nil || !vipScopeUUID(installation) {
		return a, false, errBootstrapPassive
	}
	err := db.QueryRowContext(ctx, `SELECT enabled=1, config_json::jsonb->>'initial_origin',
      config_json::jsonb ? 'initial_completion',system_identifier::text
      FROM engine.cluster_state CROSS JOIN pg_catalog.pg_control_system()
      WHERE id=1 AND cluster_id=$1 AND current_database()='borealis' AND current_user='borealis' AND NOT pg_is_in_recovery()
      AND current_setting('transaction_read_only')='off' AND current_setting('synchronous_commit')='on'
      AND pg_has_role(current_user,'pg_read_all_stats','MEMBER')
      AND (enabled=1 OR (enabled=0 AND status='Initializing' AND active_size=1 AND desired_size=1
       AND active_operation_id IS NULL AND hmr_state='inactive' AND NOT EXISTS(SELECT FROM engine.cluster_operations)))`, installation).Scan(&enabled, &raw, &completed, &system)
	if err != nil || completed != enabled || len(raw) > 16384 || json.Unmarshal([]byte(raw), &a) != nil || expansionWire(a) != raw ||
		!a.valid() || a.Seed.ClusterID != installation || strconv.FormatUint(a.Origin.System, 10) != system {
		return initialAuthority{}, false, errors.Join(errBootstrapPassive, err)
	}
	return a, enabled, nil
}

// A second, create-only binding on the existing UID-bound projection
// corroborates the SQL receipt. Neither source on its own grants execution.
func (a initialAuthority) projection(ctx context.Context, k *kubernetesAPIClient) (map[string]any, clusterSSHStorageIdentity, error) {
	var obj clusterNativeObservationObject
	if k == nil || k.httpClient == nil || k.clusterSSHPrivateJSON(ctx, http.MethodGet, expansionProjection, nil, &obj) != nil {
		return nil, clusterSSHStorageIdentity{}, errBootstrapPassive
	}
	return a.projectionIdentity(obj)
}

func (a initialAuthority) projectionIdentity(obj map[string]any) (map[string]any, clusterSSHStorageIdentity, error) {
	id, ok := expansionTarget(obj, a.Origin, false)
	annotations := nestedMap(nestedMap(obj, "metadata"), "annotations")
	owner := (initialNativePlan{clusterDigest: a.ClusterDigest}).owner(a.initialIntent, a.Namespace)
	if !ok || !clusterNativeObservationFieldNames(annotations, initialOwnerAnnotation, initialCompletionKey, expansionClosureKey) ||
		annotations[initialOwnerAnnotation] != owner {
		return nil, id, errBootstrapPassive
	}
	return annotations, id, nil
}

func (a initialAuthority) completed(ctx context.Context, k *kubernetesAPIClient, db *sql.DB) error {
	var digest string
	err := db.QueryRowContext(ctx, `SELECT config_json::jsonb->>'initial_completion' FROM engine.cluster_state
      WHERE id=1 AND enabled=1 AND cluster_id=$1 AND config_json::jsonb->>'initial_origin'=$2
      AND NOT pg_is_in_recovery() AND (SELECT system_identifier::text FROM pg_catalog.pg_control_system())=$3`, a.Seed.ClusterID, expansionWire(a), strconv.FormatUint(a.Origin.System, 10)).Scan(&digest)
	if err != nil || !clusterBootstrapDigestPattern.MatchString(digest) {
		return errors.Join(errBootstrapPassive, err)
	}
	return a.completedProjection(ctx, k, digest)
}

func (a initialAuthority) completedProjection(ctx context.Context, k *kubernetesAPIClient, digest string) error {
	if !clusterBootstrapDigestPattern.MatchString(digest) {
		return errBootstrapPassive
	}
	ann, _, err := a.projection(ctx, k)
	if err != nil || ann[initialCompletionKey] != initialDigest([]any{a, digest}) {
		return errors.Join(errBootstrapPassive, err)
	}
	return ctx.Err()
}

// Never permit a generic projection patch here. Bind the observed object
// version, UID and the single proposed digest to this one request. A lost
// response is accepted only on an independent exact read-back.
func (a initialAuthority) corroborate(ctx context.Context, k *kubernetesAPIClient, ready string, check func(context.Context) error) error {
	if !a.valid() || check == nil || !clusterBootstrapDigestPattern.MatchString(ready) || check(ctx) != nil {
		return errBootstrapPassive
	}
	expected := initialDigest([]any{a, ready})
	read := func() (clusterSSHStorageIdentity, bool, error) {
		ann, id, err := a.projection(ctx, k)
		value, exists := ann[initialCompletionKey]
		if err != nil || id.Revision == "" || ann[expansionClosureKey] != expansionWire(a.Origin) || exists && value != expected {
			return id, false, errors.Join(errBootstrapPassive, err)
		}
		if _, ok := ann[expansionReceiptKey]; ok {
			return id, false, errBootstrapPassive
		}
		return id, exists, nil
	}
	id, exists, err := read()
	if err != nil {
		return err
	}
	if exists {
		return check(ctx)
	}
	patch := map[string]any{"metadata": map[string]any{"uid": id.UID, "resourceVersion": id.Revision, "annotations": map[string]string{initialCompletionKey: expected}}}
	permit := &protectedControlRequest{origin: a.Origin, route: expansionProjection, body: expansionWire(patch)}
	if check(ctx) != nil {
		return errBootstrapPassive
	}
	var result clusterNativeObservationObject
	send := k.clusterSSHPrivateJSON(context.WithValue(ctx, protectedControlKey{}, permit), http.MethodPatch, expansionProjection, patch, &result)
	after, present, err := read()
	if err != nil || !present || after.Revision == id.Revision || check(ctx) != nil {
		return errors.Join(errBootstrapPassive, send, err)
	}
	return nil
}

func (a initialAuthority) persistCompletion(ctx context.Context, tx *sql.Tx, ready, identity string) error {
	if !a.validWithIdentity(identity) || !clusterBootstrapDigestPattern.MatchString(ready) {
		return errBootstrapPassive
	}
	var digest string
	err := tx.QueryRowContext(ctx, `UPDATE engine.cluster_state SET config_json=jsonb_set(config_json::jsonb,'{initial_completion}',to_jsonb($1::text))::text
      WHERE id=1 AND enabled=0 AND status='Initializing' AND cluster_id=$2 AND config_json::jsonb->>'initial_origin'=$3
      AND NOT(config_json::jsonb ? 'initial_completion') AND config_json::jsonb->>'expansion_drain'=$4
      RETURNING config_json::jsonb->>'initial_completion'`, ready, a.Seed.ClusterID, expansionWire(a), expansionWire(a.Origin)).Scan(&digest)
	if err != nil || digest != ready {
		return errors.Join(errBootstrapPassive, err)
	}
	return ctx.Err()
}
