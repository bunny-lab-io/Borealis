package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// Internal C2 transaction boundary. Only for the protected expansion window.
// The installed entry points do not select this adapter. Observe must load the
// locked operation/grant and actual primary, replication and target evidence
// anew. No snapshot retained by the caller constitutes execution authority.
type expansionWriter struct {
	proof   expansionProof
	origin  expansionFence
	observe func(context.Context, *sql.Tx) (expansionObservation, error)
}

type expansionObservation struct {
	gate                           expansionGate
	cluster, database, publication map[string]any
}

// Read each target under its own identity. Read the veto last. The
// pre-expansion drain has no FailoverQuorum to depend on. Access is never
// inferred from the Cluster GET, and a denied publication cannot admit work.
func (k *kubernetesAPIClient) expansionTargets(ctx context.Context, g expansionGate) (expansionObservation, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	o := expansionObservation{gate: g}
	read := func(path string, dst *map[string]any) error {
		var obj clusterNativeObservationObject
		if err := k.clusterSSHPrivateJSON(ctx, http.MethodGet, path, nil, &obj); err != nil {
			return err
		}
		meta := clusterSSHStorageMap(obj, "metadata")
		if ctx.Err() != nil || !clusterNativeObservationFieldNames(meta, "annotations", "ownerReferences") ||
			!clusterNativeObservationFieldNames(clusterSSHStorageMap(meta, "annotations"), expansionClosureKey, expansionReceiptKey) {
			return errExpansionHeld
		}
		*dst = obj
		return nil
	}
	if err := read(clusterSSHStoragePostgresPath, &o.database); err != nil {
		return expansionObservation{}, err
	}
	if g.protected {
		if err := read("/apis/postgresql.cnpg.io/v1/namespaces/borealis/failoverquorums/borealis-postgres", &o.publication); err != nil {
			return expansionObservation{}, err
		}
	}
	if err := read("/apis/engine.borealis.io/v1alpha1/namespaces/borealis/borealisclusters/borealis", &o.cluster); err != nil {
		return expansionObservation{}, err
	}
	return o, nil
}

var (
	errExpansionHeld   = errors.New("expansion write admission unproved")
	errExpansionCommit = errors.New("expansion commit uncertain: reconcile by effect identity")
)

const (
	expansionShared    = "SELECT pg_try_advisory_xact_lock_shared(hashtextextended($1,0))"
	expansionExclusive = "SELECT pg_try_advisory_xact_lock(hashtextextended($1,0))"
)

// Both locks use the installation, never the attempt, member, timeline or
// holder. Bound the entire transaction to one lease renewal interval. A separate
// READ COMMITTED statement must follow lock acquisition.
func (w expansionWriter) begin(ctx context.Context, db *sql.DB, drain bool) (*sql.Tx, error) {
	if db == nil || w.observe == nil || !clusterUUIDRE.MatchString(w.origin.Installation) {
		return nil, errExpansionHeld
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	q := expansionShared
	if drain {
		q = expansionExclusive
	}
	var locked bool
	if err = tx.QueryRowContext(ctx, q, w.origin.Installation).Scan(&locked); err != nil || !locked {
		_ = tx.Rollback()
		return nil, errors.Join(errExpansionHeld, err)
	}
	return tx, nil
}

func (w expansionWriter) check(ctx context.Context, tx *sql.Tx) (expansionGate, time.Time, error) {
	o, err := w.observe(ctx, tx)
	if err != nil {
		return expansionGate{}, time.Time{}, errors.Join(errExpansionHeld, err)
	}
	g := o.gate
	veto, ok := readExpansionClosure(o.cluster, o.database, w.origin)
	if !ok || g.primary.system != w.origin.System || g.primary.timeline == 0 || g.primary.timeline > 1<<32-1 || g.primary.member == "" || g.primary.history == "" {
		return expansionGate{}, time.Time{}, errExpansionHeld
	}
	g.quorum = veto
	// Read the SQL receipt, identity and current lease on this connection.
	// The lease cannot be transferred out from under an admitted transaction.
	// No read can renew the lease. A missing receipt is never "initially open".
	var recorded string
	var now time.Time
	err = tx.QueryRowContext(ctx, `SELECT s.config_json::jsonb->>'expansion_drain',clock_timestamp()
 FROM engine.cluster_state s CROSS JOIN engine.cluster_application_leases l
 WHERE s.id=1 AND s.enabled=1 AND s.cluster_id=$1 AND s.hmr_state='inactive'
 AND l.name=$2 AND l.holder=$3 AND l.expires_at>extract(epoch FROM clock_timestamp())
 AND NOT pg_is_in_recovery() AND current_setting('synchronous_commit')='on'
 AND (SELECT system_identifier::text FROM pg_catalog.pg_control_system())=$4
 AND left(pg_catalog.pg_walfile_name(pg_catalog.pg_current_wal_flush_lsn()),8)=$5
 FOR SHARE OF s,l NOWAIT`, w.origin.Installation, clusterControllerLeaseName, w.proof.operation.Holder, strconv.FormatUint(w.origin.System, 10), fmt.Sprintf("%08X", g.primary.timeline)).Scan(&recorded, &now)
	if err != nil || ctx.Err() != nil || !g.controls(w.proof, w.origin, now) {
		return expansionGate{}, time.Time{}, errors.Join(errExpansionHeld, err, ctx.Err())
	}
	g.sql = expansionFence{}
	for _, receipt := range []expansionFence{w.origin, w.origin.transition(g.owner.ID, true), w.origin.transition(g.owner.ID, false)} {
		if recorded == expansionWire(receipt) {
			g.sql = receipt
			break
		}
	}
	if g.sql == (expansionFence{}) {
		return expansionGate{}, time.Time{}, errExpansionHeld
	}
	g.protected = g.protected && expansionPublication(o.database, o.publication, w.origin, g.primary.member, g.replicas)
	return g, now, nil
}

// Accept only short, transaction-local work. For external effects this can
// reserve dispatch, never emit it. Actual emission still requires the existing
// target's grant, one-shot claim and receipt checks. Never retry a failed Commit.
func (w expansionWriter) write(ctx context.Context, db *sql.DB, grant expansionGrant, apply func(context.Context, *sql.Tx) error) error {
	if apply == nil {
		return errExpansionHeld
	}
	ctx, cancel := context.WithTimeout(ctx, clusterControllerLeaseAcquireTimeout)
	defer cancel()
	tx, err := w.begin(ctx, db, false)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i := 0; i < 2; i++ {
		g, now, e := w.check(ctx, tx)
		if e != nil || !g.permits(w.proof, w.origin, grant, now) {
			return errors.Join(errExpansionHeld, e)
		}
		if i == 0 {
			if err = apply(ctx, tx); err != nil {
				return err
			}
		}
	}
	return commitExpansion(tx)
}

// Record drain only AFTER the UID-bound veto closes and prior external work
// settles. Prepare SQL for reopening only under that same closed veto. The
// quorum transition is a separate conditional operation. Never regenerate a
// receipt from absence or overwrite unrelated state.
func (w expansionWriter) receipt(ctx context.Context, db *sql.DB, reopen bool) error {
	ctx, cancel := context.WithTimeout(ctx, clusterControllerLeaseAcquireTimeout)
	defer cancel()
	tx, err := w.begin(ctx, db, true)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	g, now, err := w.check(ctx, tx)
	if err != nil {
		return err
	}
	step := "drain and record SQL"
	if reopen {
		step = "prepare SQL for reopen"
	}
	if g.next(w.proof, w.origin, now) != step || g.current != nil {
		return errExpansionHeld
	}
	next := w.origin.transition(g.owner.ID, !reopen)
	change, err := tx.ExecContext(ctx, `UPDATE engine.cluster_state
 SET config_json=jsonb_set(config_json::jsonb,'{expansion_drain}',to_jsonb($3::text),false)::text
 WHERE id=1 AND cluster_id=$1 AND config_json::jsonb->>'expansion_drain'=$2`, w.origin.Installation, expansionWire(g.sql), expansionWire(next))
	if err != nil {
		return err
	}
	n, err := change.RowsAffected()
	if n != 1 || err != nil {
		return errors.Join(errExpansionHeld, err)
	}
	after, at, err := w.check(ctx, tx)
	if err != nil || after.current != nil || after.sql != next || after.quorum != g.quorum || !after.settled || after.pending != nil ||
		(reopen && (after.next(w.proof, w.origin, at) != "open quorum" || after.canary != g.canary)) {
		return errors.Join(errExpansionHeld, err)
	}
	return commitExpansion(tx)
}

func commitExpansion(tx *sql.Tx) error {
	if err := tx.Commit(); err != nil {
		return errors.Join(errExpansionCommit, err)
	}
	return nil
}

// The protected scheduler must satisfy both ownership domains on the same
// connection. A successful reservation is not permission to emit after an
// interruption. An uncertain record excludes replay and holds subsequent drain.
func (w expansionWriter) reserveDispatch(ctx context.Context, m *goSchedulerManager, grant expansionGrant, resultID string) error {
	item, ok := ctx.Value(schedulerWorkContextKey{}).(schedulerWorkItem)
	if !ok || m == nil || m.store == nil || m.store.db == nil || w.observe == nil {
		return errSchedulerOwnershipLost
	}
	read := w.observe
	w.observe = func(ctx context.Context, tx *sql.Tx) (expansionObservation, error) {
		obs, err := read(ctx, tx)
		if err != nil {
			return expansionObservation{}, err
		}
		return obs, requireSchedulerWork(ctx, tx, item)
	}
	return w.write(ctx, m.ownershipPool(), grant, func(ctx context.Context, tx *sql.Tx) error {
		return reserveSchedulerDispatchTx(ctx, tx, item, resultID)
	})
}
