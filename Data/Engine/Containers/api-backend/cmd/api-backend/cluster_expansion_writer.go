package main

import (
	"context"
	"database/sql"
	"encoding/json"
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
	selectProof func(context.Context, string, int64) (expansionWriter, error)
	witness     func(context.Context, *sql.Tx, expansionObservation) (expansionRead, error)
	proof       expansionProof
	origin      expansionFence
	runtime     *expansionRuntime
	localCheck  func(context.Context, *sql.Tx) error
	observe     func(context.Context, *sql.Tx) (expansionObservation, error)
}

const expansionPublicationPath = "/apis/postgresql.cnpg.io/v1/namespaces/borealis/failoverquorums/borealis-postgres"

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
		if err := read(expansionPublicationPath, &o.publication); err != nil {
			return expansionObservation{}, err
		}
	}
	if err := read(expansionProjection, &o.cluster); err != nil {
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
	if w.observe == nil {
		return nil, errExpansionHeld
	}
	return w.lockInstallation(ctx, db, drain)
}

// A consumer holds an authenticated observation and verifies the live
// receipt on its own transaction. It never receives Kubernetes credentials.
func (w expansionWriter) lockInstallation(ctx context.Context, db *sql.DB, drain bool) (*sql.Tx, error) {
	if db == nil || !clusterUUIDRE.MatchString(w.origin.Installation) {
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

// The controller and application adapters share one SQL authority read.
// Renewal cannot race an admitted transaction holding these row locks.
type expansionSQL struct {
	now                                 time.Time
	receipt, policy, address, admission string
	updated, expires, active, desired   int64
	idle                                bool
}

func readExpansionSQL(ctx context.Context, tx *sql.Tx, origin expansionFence, primary expansionPrimary, holder string) (expansionSQL, error) {
	return readExpansionSQLOptions(ctx, tx, origin, primary, holder, sql.TxOptions{})
}

// Only read-only application scopes may omit the row locks. They cannot
// reserve dispatch or issue grants. At stricter writable isolation FOR SHARE
// refuses a stale snapshot (40001) if a protected row changed before locking.
func readExpansionSQLOptions(ctx context.Context, tx *sql.Tx, origin expansionFence, primary expansionPrimary, holder string, opts sql.TxOptions) (expansionSQL, error) {
	var row expansionSQL
	var isolation string
	switch opts.Isolation {
	case sql.LevelDefault, sql.LevelReadCommitted:
		isolation = "read committed"
	case sql.LevelRepeatableRead:
		isolation = "repeatable read"
	case sql.LevelSerializable:
		isolation = "serializable"
	default:
		return row, errExpansionHeld
	}
	lock := " FOR SHARE OF s,l NOWAIT"
	if opts.ReadOnly {
		lock = ""
	}
	if tx == nil || !clusterUUIDRE.MatchString(origin.Installation) || holder == "" || primary.system == 0 ||
		primary.system != origin.System || primary.timeline == 0 || primary.timeline > 1<<32-1 || primary.member == "" || primary.storage == "" || primary.history == "" {
		return row, errExpansionHeld
	}
	err := tx.QueryRowContext(ctx, `SELECT s.config_json::jsonb->>'expansion_drain',clock_timestamp(),
 l.updated_at,l.expires_at,s.active_size,s.desired_size,s.active_operation_id IS NULL,
 current_setting('synchronous_standby_names'),COALESCE(host(inet_server_addr()),''),
 CASE WHEN s.active_size=3 THEN COALESCE(s.config_json::jsonb->>'current_admission_operation_id','') ELSE '' END
 FROM engine.cluster_state s CROSS JOIN engine.cluster_application_leases l
 WHERE s.id=1 AND s.enabled=1 AND s.cluster_id=$1 AND s.hmr_state='inactive'
 AND l.name=$2 AND l.holder=$3 AND l.expires_at>extract(epoch FROM clock_timestamp())
 AND NOT pg_is_in_recovery() AND current_setting('synchronous_commit')='on'
 AND current_setting('transaction_read_only')::boolean=$6 AND current_setting('transaction_isolation')=$7
 AND (SELECT system_identifier::text FROM pg_catalog.pg_control_system())=$4
 AND left(pg_catalog.pg_walfile_name(pg_catalog.pg_current_wal_flush_lsn()),8)=$5`+lock, origin.Installation, clusterControllerLeaseName, holder, strconv.FormatUint(origin.System, 10), fmt.Sprintf("%08X", primary.timeline), opts.ReadOnly, isolation).
		Scan(&row.receipt, &row.now, &row.updated, &row.expires, &row.active, &row.desired, &row.idle, &row.policy, &row.address, &row.admission)
	if err != nil || ctx.Err() != nil {
		return expansionSQL{}, errors.Join(errExpansionHeld, err, ctx.Err())
	}
	return row, nil
}

func (w expansionWriter) check(ctx context.Context, tx *sql.Tx) (expansionGate, time.Time, error) {
	o, err := w.observe(ctx, tx)
	if err != nil {
		return expansionGate{}, time.Time{}, errors.Join(errExpansionHeld, err)
	}
	return w.checkObservation(ctx, tx, o)
}

// Reuse the three target observations at this decision boundary. An operation
// generation is supplied by the existing execution owner, never reconstructed
// from lease updated_at, a Kubernetes revision or a completed operation.
func (w expansionWriter) checkObservation(ctx context.Context, tx *sql.Tx, o expansionObservation) (expansionGate, time.Time, error) {
	return w.checkPairObservation(ctx, tx, o, w.proof.operation.Holder)
}

// A fenced successor may observe or invalidate the previous executor's
// reserved send before the holder mapping can transfer. SQL execution still
// requires the current holder, independently of the immutable approval.
func (w expansionWriter) checkPairObservation(ctx context.Context, tx *sql.Tx, o expansionObservation, executor string) (expansionGate, time.Time, error) {
	g := o.gate
	veto, ok := readExpansionClosure(o.cluster, o.database, w.origin)
	if !ok || g.primary.system != w.origin.System || g.primary.timeline == 0 || g.primary.timeline > 1<<32-1 || g.primary.member == "" || g.primary.history == "" {
		return expansionGate{}, time.Time{}, errExpansionHeld
	}
	g.quorum = veto
	row, err := readExpansionSQL(ctx, tx, w.origin, g.primary, w.proof.operation.Holder)
	now, recorded := row.now, row.receipt
	if err != nil || !g.controls(w.proof, w.origin, now) {
		return expansionGate{}, time.Time{}, errors.Join(errExpansionHeld, err)
	}
	base, ok := w.origin.cycle(g.owner.ID, veto)
	if !ok {
		return expansionGate{}, time.Time{}, errExpansionHeld
	}
	g.reclosed = expansionFence{}
	// A just-applied re-close must be observable while its SQL intent is
	// still pending. Only a settled readback can enable the next drain.
	if base != w.origin && g.pending == nil && recordedExpansionCycle(ctx, tx, w.origin, g.owner.ID, veto) {
		g.reclosed = base.transition(g.owner.ID, true)
	}
	g.sql = expansionFence{}
	for _, receipt := range []expansionFence{base, base.transition(g.owner.ID, true), base.transition(g.owner.ID, false)} {
		if recorded == expansionWire(receipt) {
			g.sql = receipt
			break
		}
	}
	if g.sql == (expansionFence{}) {
		return expansionGate{}, time.Time{}, errExpansionHeld
	}
	g.protected = g.protected && expansionPublication(o.database, o.publication, w.origin, g.primary.member, g.replicas)
	if w.runtime != nil {
		var approval, payload string
		err = tx.QueryRowContext(ctx, `SELECT o.payload_json::jsonb#>>'{ssh_preparation_authorization,controller_holder}',o.payload_json FROM engine.cluster_operations o
  JOIN engine.cluster_state s ON s.active_operation_id=o.id
  WHERE s.id=1 AND s.cluster_id=$1 AND o.id=$2 AND o.attempt=$3 AND o.kind='ssh_onboarding'
  AND o.state='running' AND o.current_step IN ('apply_membership','verify_quorum','activate_member_boot')
  AND octet_length(o.payload_json)<=262144
  FOR SHARE OF o NOWAIT`, w.origin.Installation, g.owner.ID, g.owner.Attempt).Scan(&approval, &payload)
		if err != nil || executor == "" || approval == "" || pairExecutionHolder(approval, payload) != executor || row.idle || g.until.Unix() > row.expires {
			return expansionGate{}, time.Time{}, errors.Join(errExpansionHeld, err)
		}
		if g.protected {
			senders, e := readExpansionSenders(ctx, tx)
			if e != nil {
				return expansionGate{}, time.Time{}, errors.Join(errExpansionHeld, e)
			}
			g.protected = alignedExpansionSenders(g, row, senders, w.proof.flush) &&
				(g.canary == (expansionLineup{}) || g.canaryFence == base.transition(g.owner.ID, true)) && w.verifyWAL(ctx, tx, o, true)
		}
	}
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
		if w.runtime != nil {
			if err := w.runtimeCheck(ctx, tx, grant); err != nil {
				return err
			}
		} else {
			g, now, e := w.check(ctx, tx)
			if e != nil || !g.permits(w.proof, w.origin, grant, now) {
				return errors.Join(errExpansionHeld, e)
			}
		}
		if w.localCheck != nil {
			if err := w.localCheck(ctx, tx); err != nil {
				return err
			}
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
	if w.runtime != nil {
		w.runtime.revoke()
	}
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
	if err := settledExpansionEffects(ctx, tx, w.origin.Installation); err != nil {
		return err
	}
	next := g.quorum
	if reopen {
		next.Closed = false
		next.Epoch++
	}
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
	w.localCheck = func(ctx context.Context, tx *sql.Tx) error { return requireSchedulerWork(ctx, tx, item) }
	return w.write(ctx, m.ownershipPool(), grant, func(ctx context.Context, tx *sql.Tx) error {
		return reserveSchedulerDispatchTx(ctx, tx, item, resultID)
	})
}

// Only the protected controller has Kubernetes observation access. Its
// provider must return verified current custody, quorum, operation generation,
// placement, effect and witness evidence, never derive authority from an open
// veto. Standalone runtime has no previous expansion operation to manufacture.
func protectedExpansionWriter(k *kubernetesAPIClient, origin expansionFence, proof expansionProof, read func(context.Context, *sql.Tx) (expansionGate, error)) (expansionWriter, error) {
	if k == nil || k.httpClient == nil || read == nil || !vipScopeUUID(origin.Installation) || !vipScopeUUID(origin.Projection) ||
		!vipScopeUUID(origin.Database) || !vipScopeUUID(origin.Operation) || origin.Database == origin.Projection ||
		origin.System == 0 || origin.Closed || origin.Epoch == 0 || origin.Epoch+3 <= origin.Epoch {
		return expansionWriter{}, errExpansionHeld
	}
	p := proof.operation
	if proof != (expansionProof{}) && (!vipScopeUUID(p.ID) || p.ID == origin.Operation || p.Holder == "" || p.Attempt <= 0 ||
		p.Generation <= 0 || proof.system != origin.System || proof.uid != origin.Database ||
		// Before drainage there is no final WAL position to assert.
		(proof != (expansionProof{operation: p, uid: origin.Database, system: origin.System}) &&
			(proof.timeline == 0 || proof.flush == 0 || proof.marker == "" || proof.version == ""))) {
		return expansionWriter{}, errExpansionHeld
	}
	w := expansionWriter{origin: origin, proof: proof, runtime: new(expansionRuntime)}
	w.observe = func(ctx context.Context, tx *sql.Tx) (expansionObservation, error) {
		if tx == nil {
			return expansionObservation{}, errExpansionHeld
		}
		g, err := read(ctx, tx)
		if err != nil || g.owner.Holder == "" || g.owner.Generation < 1 || g.actor != controller || !g.votes || !g.lease ||
			!g.sqlCommits || !time.Now().Before(g.until) || (g.owner.ID != "" && g.owner != p) ||
			(g.owner.ID == "" && (g.owner.Attempt != 0 || g.current != nil || g.pending != nil)) {
			return expansionObservation{}, errors.Join(errExpansionHeld, err)
		}
		return k.expansionTargets(ctx, g)
	}
	return w, nil
}

func alignedExpansionSenders(g expansionGate, row expansionSQL, senders []expansionSender, flush uint64) bool {
	eligible, seen := map[string]bool{}, map[string]bool{}
	ready := map[string]string{}
	for i, r := range g.replicas {
		address := g.addresses[i]
		if address == "" || seen[address] || !clusterSSHStorageInstanceRE.MatchString(r.member) {
			return false
		}
		seen[address] = true
		if r.member == g.primary.member {
			if address != row.address {
				return false
			}
		} else {
			eligible[r.member] = true
			ready[r.member] = address
		}
	}
	return len(ready) == 2 && synchronousExpansion(row.policy, g.primary.member, eligible, ready, ready, senders, flush, 0)
}

// An advanced epoch is not a receipt. Only an applied, target-bound re-close
// under this operation's current attempt can authorize another drain. A lost
// reply is reconciled first through the normal pending-intent path.
func recordedExpansionCycle(ctx context.Context, reader clusterSSHParentReader, origin expansionFence, id string, observed expansionFence) bool {
	base, ok := origin.cycle(id, observed)
	if !ok || base == origin {
		return ok
	}
	var raw string
	var attempt int64
	if err := reader.QueryRowContext(ctx, `SELECT e.details_json::jsonb->>'intent',o.attempt
 FROM engine.cluster_operation_events e JOIN engine.cluster_operations o ON o.id=e.operation_id
 WHERE e.cluster_id=$1 AND o.id=$2 AND e.event_type='expansion_mutation' AND e.state='applied'
 AND e.details_json::jsonb->>'target'=$3
 AND (e.details_json::jsonb->>'intent')::jsonb->>'Action'='reclose quorum'
 ORDER BY e.id DESC LIMIT 1`, origin.Installation, id, origin.Projection).Scan(&raw, &attempt); err != nil {
		return false
	}
	var m expansionMutation
	return len(raw) <= 4096 && json.Unmarshal([]byte(raw), &m) == nil && raw == expansionWire(m) && m.boundTo(origin) &&
		m.Action == "reclose quorum" && m.closure() == base.transition(id, true) && m.Before != "" && m.Target.UID == origin.Projection &&
		m.Target.Name == "borealis" && m.Target.Revision != "" && m.Owner.ID == id && attempt > 0 && m.Owner.Attempt == attempt &&
		m.Owner.Holder != "" && m.Owner.Generation > 0
}
