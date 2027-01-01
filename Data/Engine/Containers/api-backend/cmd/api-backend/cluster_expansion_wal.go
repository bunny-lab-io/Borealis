package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// The checkpoint uses the same UID-bound effect slot, target CAS and SQL
// intent log as the other protected requests. Before the one count/policy
// mutation it lives on the closed BorealisCluster. The policy effect carries
// the same horizon on the CNPG object, so an opening stamp, loss of the
// founding controller, or absence of its host journal cannot erase it.
// From binds the installation, both object UIDs and database system. Owner
// identifies the original operation, attempt and sender, not a new grant.
const checkpointWAL = "checkpoint WAL"

type expansionWAL struct {
	Primary, Storage, History string
	Timeline, Flush           uint64
}

func (m expansionMutation) validWALAction() bool {
	if m.Action == checkpointWAL || m.Action == "protect replicas" {
		return m.WAL.valid()
	}
	return m.WAL == (expansionWAL{})
}

// Genesis has no parent. A promoted timeline must carry independently
// observed parent/fork points, not just a higher timeline number. Each
// ancestor is encoded as its WAL filename prefix and PostgreSQL fork LSN,
// e.g. 00000001@0/FF,00000002. A missing history cannot prove coverage.
func walLineage(history string, timeline uint64, end uint64) bool {
	if len(history) < 8 || len(history) > 1024 || timeline == 0 || timeline > 1<<32-1 || end == 0 {
		return false
	}
	var prev, fork uint64
	for {
		head, rest, parent := strings.Cut(history, ",")
		prefix, point, at := strings.Cut(head, "@")
		id, err := strconv.ParseUint(prefix, 16, 32)
		if err != nil || prefix != fmt.Sprintf("%08X", id) || id <= prev || (prev == 0 && id != 1) || parent != at {
			return false
		}
		if !parent {
			return id == timeline
		}
		lsn, ok := recoveryDatabaseWAL(sql.NullString{String: point, Valid: true})
		if !ok || lsn < fork || lsn > end || point != fmt.Sprintf("%X/%X", lsn>>32, uint32(lsn)) {
			return false
		}
		prev, fork, history = id, lsn, rest
	}
}

func (a expansionWAL) valid() bool {
	return clusterSSHStorageInstanceRE.MatchString(a.Primary) && vipScopeUUID(a.Storage) && walLineage(a.History, a.Timeline, a.Flush)
}

func (a expansionWAL) covers(r expansionReplica) bool {
	if r.replay < a.Flush || !r.fencedOldPrimary {
		return false
	}
	if r.timeline == a.Timeline {
		return r.history == a.History
	}
	fork, ok := strings.CutPrefix(r.history, a.History+"@")
	point, _, parent := strings.Cut(fork, ",")
	at, valid := recoveryDatabaseWAL(sql.NullString{String: point, Valid: true})
	return ok && parent && valid && r.provenHistory && at >= a.Flush && walLineage(r.history, r.timeline, r.replay)
}

func (w expansionWriter) acknowledged(a expansionWAL, revision string) expansionProof {
	p := w.proof
	p.timeline, p.flush, p.version = a.Timeline, a.Flush, revision
	// The synchronous drain commit is the final marker. Advancing the
	// owner or resourceVersion does not change the original closed epoch.
	p.marker = sha256HexText(expansionWire([]any{w.origin.transition(p.operation.ID, true), p.operation.Attempt, a}))
	return p
}

func (w expansionWriter) walReceipt(obj map[string]any, action string) (expansionMutation, bool) {
	raw := expansionAnnotation(obj, expansionReceiptKey)
	var m expansionMutation
	p := w.proof.operation
	ok := len(raw) <= 4096 && json.Unmarshal([]byte(raw), &m) == nil && m.Action == action &&
		m.From == w.origin && m.Owner.ID == p.ID && m.Owner.Attempt == p.Attempt && m.Owner.Attempt > 0 &&
		m.Owner.Generation > 0 && m.Owner.Holder != "" && m.Before != "" && m.validWALAction() && m.outcome(obj) == "applied"
	return m, ok
}

func (w expansionWriter) recordedWAL(o expansionObservation, policy expansionMutation) bool {
	m, ok := w.walReceipt(o.cluster, checkpointWAL)
	return ok && m.WAL == policy.WAL && m.Owner.Generation <= policy.Owner.Generation && w.proof == w.acknowledged(m.WAL, policy.Target.Revision)
}

// The same exclusive lock, active prepared pair and positive settlement
// checks precede both intent creation and first submission. A separate
// transaction has already committed the SQL drain. Reading flush here covers
// that commit and all preceding acknowledged writes. Subsequent control
// writes can advance WAL, but cannot move the stored horizon forward.
func (w *expansionWriter) checkpointRead(ctx context.Context, tx *sql.Tx, g expansionGate, o expansionObservation, first *expansionMutation) (expansionRead, error) {
	var none expansionRead
	id, ok := expansionTarget(o.database, w.origin, true)
	status := nestedMap(o.database, "status")
	p := g.primary
	if !ok || w.witness == nil || g.current != nil || !g.settled || !g.drained || g.protected ||
		g.quorum != w.origin.transition(g.owner.ID, true) || g.sql != g.quorum ||
		status["currentPrimary"] != p.member || status["targetPrimary"] != p.member || !sourceJSONEqual(status["readyInstances"], 1) ||
		!sourceJSONEqual(status["instances"], 1) || status["systemID"] != strconv.FormatUint(w.origin.System, 10) ||
		g.replicas[0].member != p.member || g.replicas[0].storage != p.storage || !g.replicas[0].fencedOldPrimary || g.addresses[0] == "" {
		return none, errExpansionHeld
	}
	var at sql.NullString
	var stamped, state string
	err := tx.QueryRowContext(ctx, `SELECT pg_catalog.pg_current_wal_flush_lsn()::text,details_json::jsonb->>'intent',state
 FROM engine.cluster_operation_events
 WHERE cluster_id=$1 AND operation_id=$2 AND event_type='expansion_mutation' AND details_json::jsonb->>'target'=$3
 AND state IN ('applied','invalidated') AND current_setting('fsync')='on' AND current_setting('synchronous_standby_names')=''
 AND host(inet_server_addr())=$4 ORDER BY id DESC LIMIT 1`, w.origin.Installation, g.owner.ID, w.origin.Projection, g.addresses[0]).Scan(&at, &stamped, &state)
	horizon, valid := recoveryDatabaseWAL(at)
	var previous expansionMutation
	if err != nil || !valid || len(stamped) > 4096 || json.Unmarshal([]byte(stamped), &previous) != nil || expansionWire(previous) != stamped ||
		previous.From != w.origin || previous.Owner.ID != g.owner.ID || previous.Owner.Attempt != g.owner.Attempt ||
		previous.Owner.Holder == "" || previous.Owner.Generation < 1 || previous.Owner.Generation > g.owner.Generation ||
		previous.Before == "" || previous.outcome(o.cluster) != state || !previous.validWALAction() {
		return none, errors.Join(errExpansionHeld, err)
	}
	a := expansionWAL{Primary: p.member, Storage: p.storage, Timeline: p.timeline, History: p.history, Flush: horizon}
	checkpoint := previous.Action == "close quorum" && state == "applied" || previous.Action == checkpointWAL && state == "invalidated"
	if previous.Action == checkpointWAL {
		// An invalidation fences only a lost request. Do not recapture
		// history under a new primary in order to retry that checkpoint.
		a.Flush = previous.WAL.Flush
		if a != previous.WAL {
			return none, errExpansionHeld
		}
	} else if !checkpoint {
		return none, errExpansionHeld
	} else if first != nil {
		a.Flush = first.WAL.Flush
	}
	if !a.valid() || a.Flush > horizon {
		return none, errExpansionHeld
	}
	// Verify backup and current primary observations independently of the
	// committed marker. A caller-supplied LSN cannot select the horizon.
	o.gate = g // The SQL drain and current closure were verified under this lock.
	r, err := w.witness(ctx, tx, o)
	if err != nil || r.primary != p.member || r.replay < a.Flush || r.version != id.Revision ||
		r.system != p.system || r.timeline != p.timeline || r.owner != g.owner || r.uid != id.UID || !r.backup {
		return none, errors.Join(errExpansionHeld, err)
	}
	w.proof = w.acknowledged(a, id.Revision)
	if r.marker != "" && r.marker != w.proof.marker {
		return none, errExpansionHeld
	}
	r.marker, r.wal, r.checkpoint = w.proof.marker, a, checkpoint
	return r, nil
}

// Never derive the witness from recovered SQL alone. These reads reuse the
// already observed CNPG target. Admission also verifies the matching durable
// SQL outcome under the operation lock. Warm runtime samples may reuse the
// same verified marker until the existing observation expires.
func (w *expansionWriter) readPolicyWAL(o expansionObservation) {
	if m, ok := w.walReceipt(o.database, "protect replicas"); ok {
		w.proof = w.acknowledged(m.WAL, m.Target.Revision)
	}
}

func (w expansionWriter) verifyWAL(ctx context.Context, tx *sql.Tx, o expansionObservation, readback bool) bool {
	m, ok := w.walReceipt(o.database, "protect replicas")
	if !ok || w.proof != w.acknowledged(m.WAL, m.Target.Revision) {
		return false
	}
	p := o.gate.primary
	if p.timeline == m.WAL.Timeline && (p.member != m.WAL.Primary || p.storage != m.WAL.Storage) {
		return false
	}
	seen := false
	for _, r := range o.gate.replicas {
		if r.timeline == 0 {
			continue
		} // ordinary runtime can have one unavailable standby
		if !m.WAL.covers(r) || !r.covers(w.proof) {
			return false
		}
		if r.member == p.member && r.storage == p.storage && p.system == r.system && p.timeline == r.timeline && p.history == r.history {
			seen = true
		}
	}
	if !seen {
		return false
	}
	if !readback {
		return true
	}
	// After opening, the projection carries the new veto epoch. Its original
	// checkpoint and the surviving CNPG policy stamp must still agree with
	// both applied SQL receipts, in order. Never reconstruct either object
	// from the SQL log or accept a policy whose checkpoint is missing.
	if tx == nil {
		return false
	}
	var raw string
	err := tx.QueryRowContext(ctx, `WITH effects AS (
 SELECT id, details_json::jsonb->>'target' AS target,details_json::jsonb->>'intent' AS intent
 FROM engine.cluster_operation_events WHERE cluster_id=$1 AND operation_id=$2 AND event_type='expansion_mutation'
 AND state='applied' AND pg_catalog.pg_current_wal_flush_lsn()>=$5::pg_lsn
 ), checkpoint AS (
 SELECT id,intent FROM effects WHERE target=$6 AND (intent::jsonb->>'Action')=$7
 )
 SELECT (SELECT intent FROM checkpoint WHERE octet_length(intent)<=4096)
 WHERE (SELECT count(*) FROM effects WHERE target=$4)=1
 AND (SELECT count(*) FROM checkpoint)=1
 AND EXISTS(SELECT FROM effects,checkpoint WHERE effects.target=$4 AND effects.intent=$3 AND effects.id>checkpoint.id)`,
		w.origin.Installation, m.Owner.ID, expansionWire(m), w.origin.Database, fmt.Sprintf("%X/%X", m.WAL.Flush>>32, uint32(m.WAL.Flush)), w.origin.Projection, checkpointWAL).Scan(&raw)
	var first expansionMutation
	return err == nil && json.Unmarshal([]byte(raw), &first) == nil && raw == expansionWire(first) &&
		first.Action == checkpointWAL && first.From == m.From && first.Target.Name == "borealis" && first.Target.UID == w.origin.Projection &&
		first.Target.Revision != "" && first.Before != "" && first.Owner.ID == m.Owner.ID && first.Owner.Attempt == m.Owner.Attempt &&
		first.Owner.Holder != "" && first.Owner.Generation > 0 && first.Owner.Generation <= m.Owner.Generation && first.WAL == m.WAL
}
