package main

import (
	"encoding/json"
	"sort"
	"time"
)

// Isolated C1 decision and request builders. No startup, admission or live
// Kubernetes transport is wired here. SQL renewal cannot advance by observation.
type expansionProof struct {
	operation               operationOwner
	uid, version            string
	system, timeline, flush uint64
	marker                  string
}

type expansionRead struct {
	owner                                                    operationOwner
	uid, version                                             string
	primary, marker                                          string
	system, timeline, replay                                 uint64
	instances                                                int
	closed, drained, backup, quorum, authority, sqlAvailable bool
	requiredSync, policyEffective, synchronizedCanary        bool
	// Values are distinct verified member IDs with verified storage.
	ready      [3]string
	wal        expansionWAL
	checkpoint bool
}

func expansionStep(p expansionProof, r expansionRead) string {
	if p.uid == "" || p.uid != r.uid || p.operation.ID == "" || p.operation.Attempt < 1 || p.operation.Generation < 1 ||
		!r.closed || !r.drained || !r.quorum || p.marker == "" || p.flush == 0 || p.system == 0 || p.timeline == 0 {
		return "hold"
	}
	if !r.sqlAvailable || !r.authority || r.owner != p.operation {
		return "observe"
	}
	if p.system != r.system || p.timeline != r.timeline || p.marker != r.marker || r.replay < p.flush || r.primary == "" {
		return "hold"
	}
	if r.instances == 1 && !r.requiredSync {
		if !r.backup || p.version == "" || r.version != p.version {
			return "hold"
		}
		return "conditional count and sync patch"
	}
	if r.instances != 3 || !r.requiredSync {
		return "hold"
	}
	seen := map[string]bool{}
	for _, id := range r.ready {
		if id == "" || seen[id] {
			return "observe"
		}
		seen[id] = true
	}
	if !seen[r.primary] || !r.policyEffective {
		return "observe"
	}
	if !r.synchronizedCanary {
		return "reconcile canary"
	}
	return "conditional reopen"
}

const (
	expansionClosureKey = "engine.borealis.io/write-closure"
	expansionReceiptKey = "engine.borealis.io/expansion-effect"
)

// Only the annotation on the bound BorealisCluster can veto across failover.
// SQL carries a subordinate drain receipt. Neither record is an execution lease.
type expansionFence struct {
	Installation, Projection, Database, Operation string
	System, Epoch                                 uint64
	Closed                                        bool
}

func (f expansionFence) transition(operation string, close bool) expansionFence {
	f.Operation, f.Closed = operation, close
	f.Epoch++
	if !close {
		f.Epoch++
	}
	return f
}

type expansionReplica struct {
	member, storage                 string
	system, timeline, replay        uint64
	acknowledged, history           string
	fencedOldPrimary, provenHistory bool
}

func (r expansionReplica) covers(p expansionProof) bool {
	return p.system != 0 && p.timeline != 0 && p.flush != 0 && p.marker != "" &&
		r.system == p.system && r.replay >= p.flush && r.acknowledged == p.marker &&
		r.fencedOldPrimary && (r.timeline == p.timeline || (r.timeline > p.timeline && r.provenHistory))
}

// Primary observation comes from the current writable server, independently
// of the operator publication. History identifies the verified timeline
// ancestry: timeline numbers alone can be reused by divergent branches.
type expansionPrimary struct {
	member, storage, history string
	system, timeline         uint64
}

type expansionLineup struct {
	primary    expansionPrimary
	placements [3]struct{ member, storage string }
}

// Bind the witness and grant to stable facts, not sample order or advancing LSN.
func (g expansionGate) lineup() expansionLineup {
	l := expansionLineup{primary: g.primary}
	for i, r := range g.replicas {
		l.placements[i].member, l.placements[i].storage = r.member, r.storage
	}
	sort.Slice(l.placements[:], func(i, j int) bool { return l.placements[i].member < l.placements[j].member })
	return l
}

// A new observation per decision, taken under the current controller lease.
// Bind a takeover to a revalidated operation and settle outstanding effects
// independently of election. The grant must come from an existing authority.
type expansionGate struct {
	quorum, sql                                           expansionFence
	reclosed, canaryFence                                 expansionFence // exact settled re-close and epoch of its fresh canary
	actor                                                 initialActor
	owner                                                 operationOwner
	until                                                 time.Time
	votes, lease, sqlCommits, drained, protected, settled bool
	primary                                               expansionPrimary
	canary                                                expansionLineup
	replicas                                              [3]expansionReplica
	addresses                                             [3]string // trusted Pod addresses in the same order, for the active protected transition
	pending                                               *expansionMutation
	current                                               *expansionGrant // independent, locked execution-authority observation
}

type expansionGrant struct {
	owner  operationOwner
	fence  expansionFence
	until  time.Time
	lineup expansionLineup
	// Process-local continuity only. A revocation followed by an identical
	// fresh observation must not revive a transaction admitted earlier.
	scope *byte
}

func (g expansionGate) controls(p expansionProof, from expansionFence, now time.Time) bool {
	return g.actor == controller && g.votes && g.sqlCommits && g.lease && !now.IsZero() && now.Before(g.until) &&
		g.owner == p.operation && g.owner.Holder != "" && g.owner.Generation > 0 && g.owner.Attempt > 0 &&
		clusterUUIDRE.MatchString(g.owner.ID) && clusterUUIDRE.MatchString(from.Operation) && from.Operation != g.owner.ID &&
		clusterUUIDRE.MatchString(from.Installation) && clusterUUIDRE.MatchString(from.Projection) &&
		clusterUUIDRE.MatchString(from.Database) && from.Database == p.uid && from.System != 0 && from.System == p.system &&
		!from.Closed && from.Epoch != 0 && from.Epoch+3 > from.Epoch
}

// After an aligned three-member transition, require the pinned operator's
// current publication to name exactly the observed primary and both distinct
// standbys. A matching spec alone proves neither reload nor WAL continuity.
func expansionPublication(db, publication map[string]any, f expansionFence, primary string, replicas [3]expansionReplica) bool {
	names, ok := publishedExpansionStandbys(db, publication, f, primary, 3)
	if !ok {
		return false
	}
	names[primary] = true
	for _, replica := range replicas {
		if !names[replica.member] {
			return false
		}
		delete(names, replica.member)
	}
	return len(names) == 0
}

// The pinned publication lists potentially synchronous senders. During
// ordinary operation it may already have excluded one unavailable member.
// Its names must still match the effective policy on the current primary.
func publishedExpansionStandbys(db, publication map[string]any, f expansionFence, primary string, ready int) (map[string]bool, bool) {
	id, ok := expansionTarget(db, f, true)
	observed, valid := clusterSSHStorageMetadata(publication, "postgresql.cnpg.io/v1", "FailoverQuorum", "borealis")
	if !ok || !valid || observed.Name != id.Name || nestedMap(publication, "metadata")["namespace"] != "borealis" || !clusterSSHStorageOwner(publication, id) ||
		!managedFailoverQuorum(db) || !sourceJSONEqual(nestedMap(db, "spec")["instances"], 3) {
		return nil, false
	}
	state := nestedMap(db, "status")
	if primary == "" || state["currentPrimary"] != primary || state["targetPrimary"] != primary ||
		(ready != 2 && ready != 3) || !sourceJSONEqual(state["readyInstances"], ready) {
		return nil, false
	}
	status := nestedMap(publication, "status")
	standbys, ok := status["standbyNames"].([]any)
	if !ok || len(standbys) < ready-1 || len(standbys) > 2 || status["primary"] != primary || !sourceJSONEqual(status["standbyNumber"], 1) ||
		(status["method"] != "any" && status["method"] != "ANY") {
		return nil, false
	}
	names := make(map[string]bool, len(standbys))
	for _, raw := range standbys {
		name, ok := raw.(string)
		if !ok || name == "" || name == primary || names[name] {
			return nil, false
		}
		names[name] = true
	}
	return names, true
}

// A matching open receipt alone must never authorize a post-expansion write.
// Validate again inside the shared transaction lock, including after handoff.
func (g expansionGate) permits(p expansionProof, from expansionFence, grant expansionGrant, now time.Time) bool {
	return g.current != nil && *g.current == grant && now.Before(grant.until) && grant.owner == g.owner && grant.fence == g.quorum && !grant.fence.Closed &&
		grant.lineup == g.canary && g.next(p, from, now) == "complete"
}

// Each protective re-close starts a new drain from the last open fence.
// The installer origin and the one CNPG policy mutation never advance.
// Derive only adjacent epochs of the same operation. This calculation is
// shape validation, never proof of the intervening effect or a grant.
func (origin expansionFence) cycle(id string, observed expansionFence) (expansionFence, bool) {
	if observed == origin {
		return origin, true
	}
	if observed.Epoch <= origin.Epoch || observed.Operation != id || id == origin.Operation {
		return expansionFence{}, false
	}
	delta := observed.Epoch - origin.Epoch
	if observed.Closed != (delta%2 == 1) {
		return expansionFence{}, false
	}
	base := origin
	if delta > 2 {
		base.Operation = id
		base.Epoch += ((delta - 1) / 2) * 2
	}
	return base, base.Epoch+3 > base.Epoch && observed == base.transition(id, observed.Closed)
}

func (m expansionMutation) boundTo(origin expansionFence) bool {
	if m.From == origin {
		return true
	}
	if m.From.Closed || (m.Action != "open quorum" && m.Action != "reclose quorum") || m.From.Epoch+3 <= m.From.Epoch {
		return false
	}
	_, ok := origin.cycle(m.Owner.ID, m.From)
	return ok
}

func (g expansionGate) next(p expansionProof, from expansionFence, now time.Time) string {
	if !g.controls(p, from, now) || !g.settled || g.pending != nil {
		return "observe"
	}
	base, ok := from.cycle(p.operation.ID, g.quorum)
	if !ok {
		return "hold"
	}
	closed, next := base.transition(p.operation.ID, true), base.transition(p.operation.ID, false)
	if base != from && g.reclosed != closed {
		return "hold"
	}
	switch {
	case g.quorum == from && g.sql == from:
		return "close quorum"
	case g.quorum == next && g.sql == next: // Recheck replication and committed witness below.
	case g.quorum != closed:
		return "hold"
	case g.sql == base:
		return "drain and record SQL"
	case g.sql != closed && g.sql != next:
		return "hold"
	}
	if !g.drained || !g.protected || g.canary == (expansionLineup{}) || (base != from && g.canaryFence != closed) {
		return "observe"
	}
	primary := g.primary
	if primary.history == "" || primary.system != p.system || g.canary != g.lineup() {
		return "hold"
	}
	found := false
	members, volumes := map[string]bool{}, map[string]bool{}
	for _, replica := range g.replicas {
		if replica.timeline != primary.timeline || replica.history != primary.history {
			return "hold"
		}
		if replica.member == primary.member && replica.storage == primary.storage {
			found = true
		}
		if replica.member == "" || replica.storage == "" || members[replica.member] || volumes[replica.storage] || !replica.covers(p) {
			return "hold"
		}
		members[replica.member], volumes[replica.storage] = true, true
	}
	if !found {
		return "hold"
	}
	if g.sql == closed {
		return "prepare SQL for reopen"
	}
	if g.quorum == next {
		return "complete"
	}
	return "open quorum"
}

// Intent is written before transmission. Never move a version between the
// two objects or replay a previous operation against a recreated object.
type expansionMutation struct {
	Target clusterSSHStorageIdentity
	Owner  operationOwner
	From   expansionFence
	Action string
	Before string       // bounded digest of the observed pre-effect fields, never a grant
	WAL    expansionWAL `json:",omitzero"`
}

// Status writes and unrelated annotations routinely advance resourceVersion.
// Bind the previous receipt without recursively embedding it. A generation
// change or a different owned value is not benign drift.
func expansionBefore(obj map[string]any) string {
	meta := clusterSSHStorageMap(obj, "metadata")
	generation, ok := clusterSSHStorageInteger(meta["generation"])
	if !ok || generation < 1 {
		return ""
	}
	annotations, ok := meta["annotations"].(map[string]any)
	if !ok && meta["annotations"] != nil {
		return ""
	}
	fields := []any{generation}
	for _, key := range []string{expansionReceiptKey, expansionClosureKey, "alpha.cnpg.io/failoverQuorum"} {
		value, present := annotations[key]
		if _, valid := value.(string); present && !valid {
			return ""
		}
		fields = append(fields, value)
	}
	spec := clusterSSHStorageMap(obj, "spec")
	sync, present := clusterSSHStorageMap(spec, "postgresql")["synchronous"]
	return sha256HexText(expansionWire(append(fields, spec["instances"], present, sync)))
}

func expansionTarget(obj map[string]any, f expansionFence, policy bool) (clusterSSHStorageIdentity, bool) {
	version, kind, name, uid := "engine.borealis.io/v1alpha1", "BorealisCluster", "borealis", f.Projection
	if policy {
		version, kind, name, uid = "postgresql.cnpg.io/v1", "Cluster", "borealis-postgres", f.Database
	}
	id, ok := clusterSSHStorageMetadata(obj, version, kind, "borealis")
	return id, ok && nestedMap(obj, "metadata")["namespace"] == "borealis" && id.Name == name && id.UID == uid
}

func expansionWire(value any) string {
	b, _ := json.Marshal(value) // fixed records with strings, integers and booleans only
	return string(b)
}

func expansionAnnotation(obj map[string]any, key string) string {
	value, _ := nestedMap(nestedMap(obj, "metadata"), "annotations")[key].(string)
	return value
}

// Derive both conditional requests from fresh target-specific observations.
// The approved experiment combines count and policy. Never approve a later
// count-only request merely because this proposal returned an error.
func (g expansionGate) plan(p expansionProof, from expansionFence, r expansionRead, cr, db map[string]any, now time.Time) (expansionMutation, bool) {
	var none expansionMutation
	projection, ok := expansionTarget(cr, from, false)
	database, dbOK := expansionTarget(db, from, true)
	if !ok || !dbOK || !g.controls(p, from, now) || !g.settled || g.pending != nil ||
		expansionAnnotation(cr, expansionClosureKey) != expansionWire(g.quorum) {
		return none, false
	}
	step := g.next(p, from, now)
	target := projection
	spec := nestedMap(db, "spec")
	// An in-flight open can land after authority changed. Once its exact
	// effect is settled, close at a new epoch under current authority if
	// the observed protection no longer supports admission. Never roll back
	// to an old epoch or grant while a re-close itself is uncertain.
	base, valid := from.cycle(g.owner.ID, g.quorum)
	if !valid || (base != from && g.reclosed != base.transition(g.owner.ID, true)) {
		return none, false
	}
	if g.quorum == base.transition(g.owner.ID, false) && g.sql == g.quorum &&
		(step != "complete" || !sourceJSONEqual(spec["instances"], 3) || !managedFailoverQuorum(db)) {
		return expansionMutation{Target: target, Owner: g.owner, From: base, Action: "reclose quorum", Before: expansionBefore(cr)}, true
	}
	switch step {
	case "close quorum":
	case "open quorum":
		if !sourceJSONEqual(spec["instances"], 3) || !managedFailoverQuorum(db) {
			return none, false
		}
	case "observe":
		if g.protected || g.canary != (expansionLineup{}) || !g.drained || g.quorum != from.transition(p.operation.ID, true) || g.sql != g.quorum ||
			!sourceJSONEqual(spec["instances"], 1) || database.Revision != r.version || expansionStep(p, r) != "conditional count and sync patch" {
			return none, false
		}
		if _, overridden := nestedMap(nestedMap(db, "metadata"), "annotations")["alpha.cnpg.io/failoverQuorum"]; overridden {
			return none, false
		}
		if _, present := nestedMap(spec, "postgresql")["synchronous"]; present {
			return none, false
		}
		if r.checkpoint {
			step = checkpointWAL
		} else {
			step, target = "protect replicas", database
		}
	default:
		return none, false
	}
	subject := cr
	if step == "protect replicas" {
		subject = db
	}
	request := expansionMutation{Target: target, Owner: g.owner, From: base, Action: step, Before: expansionBefore(subject)}
	if step == checkpointWAL || step == "protect replicas" {
		request.WAL = r.wal
	}
	return request, true
}

// Only the first sender may use an intent just durably reserved under the
// existing owner. Revalidate the exact decision at dispatch, including that
// resource's UID and version. Recovery handles pending effects by readback
// or fencing instead of using this path as an automatic retry.
func (g expansionGate) firstSubmission(p expansionProof, from expansionFence, r expansionRead, cr, db map[string]any, now time.Time) map[string]any {
	reserved := g.pending
	if reserved == nil || reserved.Owner != g.owner {
		return nil
	}
	g.pending = nil // local copy excludes only the request being checked
	fresh, ok := g.plan(p, from, r, cr, db, now)
	if !ok || fresh != *reserved {
		return nil
	}
	return fresh.patch(false)
}

// Distinguish a missing annotation or replacement object from an open grant.
// Canonical, bounded wire data detects unknown fields and duplicate keys.
// The one proof covers both object identities and this installation.
func readExpansionClosure(cr, db map[string]any, origin expansionFence) (expansionFence, bool) {
	var f expansionFence
	raw := expansionAnnotation(cr, expansionClosureKey)
	if len(raw) > 2048 || json.Unmarshal([]byte(raw), &f) != nil || expansionWire(f) != raw ||
		f.Installation != origin.Installation || f.Projection != origin.Projection || f.Database != origin.Database || f.System != origin.System ||
		f.Epoch < origin.Epoch || !clusterUUIDRE.MatchString(f.Operation) {
		return expansionFence{}, false
	}
	_, ok := expansionTarget(cr, origin, false)
	_, dbOK := expansionTarget(db, origin, true)
	if !ok || !dbOK {
		return expansionFence{}, false
	}
	return f, true
}

func (m expansionMutation) closure() expansionFence {
	f := m.From.transition(m.Owner.ID, m.Action == "close quorum")
	if m.Action == "reclose quorum" {
		f = f.transition(m.Owner.ID, true)
	}
	return f
}

func (m expansionMutation) patch(invalidate bool) map[string]any {
	stamp := expansionWire(m)
	if invalidate {
		stamp = "invalidated:" + stamp
	}
	ann := map[string]any{expansionReceiptKey: stamp}
	body := map[string]any{"metadata": map[string]any{"uid": m.Target.UID, "resourceVersion": m.Target.Revision, "annotations": ann}}
	if invalidate {
		return body
	}
	switch m.Action {
	case "close quorum", "open quorum", "reclose quorum":
		ann[expansionClosureKey] = expansionWire(m.closure())
	case checkpointWAL:
		if !m.WAL.valid() {
			return nil
		}
	case "protect replicas":
		body["spec"] = map[string]any{"instances": 3, "postgresql": map[string]any{"synchronous": requiredCNPGSynchronousPolicy()}}
	default:
		return nil
	}
	return body
}

// Fencing an uncertain request must advance that exact target by a real
// conditional change. A lease change or the other object's revision cannot
// cancel an in-flight API request. No policy or gate is changed here.
func (g expansionGate) invalidate(p expansionProof, origin expansionFence, obj map[string]any, now time.Time) map[string]any {
	m := g.pending
	if m == nil || !g.settled || !m.boundTo(origin) || !g.controls(p, origin, now) || g.owner.ID != m.Owner.ID || g.owner.Attempt != m.Owner.Attempt ||
		m.Owner.Generation < 1 || g.owner.Generation < m.Owner.Generation || m.Owner.Holder == "" ||
		(m.Action != checkpointWAL && m.Action != "protect replicas" && m.Action != "open quorum" && m.Action != "close quorum" && m.Action != "reclose quorum") {
		return nil
	}
	id, ok := expansionTarget(obj, m.From, m.Action == "protect replicas")
	if !ok || id.Name != m.Target.Name || id.UID != m.Target.UID || m.Target.Revision == "" {
		return nil
	}
	// If the original CAS is still viable, only a fenced successor may
	// invalidate. After unrelated churn the identical live owner can cancel
	// its now-impossible CAS too. It must still publish a conditional fence
	// on that resource and observe the exact receipt before replanning.
	if g.owner.Generation == m.Owner.Generation && (g.owner != m.Owner || id.Revision == m.Target.Revision || !m.validWALAction()) {
		return nil
	}
	if id.Revision != m.Target.Revision && (m.Before == "" || expansionBefore(obj) != m.Before) {
		return nil
	}
	// Fence only. Use the latest CAS precondition but keep the original
	// intent in the stamp. A second race must conflict, and a lost reply
	// still requires an exact readback before another request is allowed.
	body := m.patch(true)
	clusterSSHStorageMap(body, "metadata")["resourceVersion"] = id.Revision
	return body
}

// A lost reply is reconciled by this effect's marker and owned fields. An
// unrelated metadata update cannot prove success or absence. Preserve intent
// on ambiguous results. Recheck safety independently before any new grant.
func (m expansionMutation) outcome(obj map[string]any) string {
	id, ok := expansionTarget(obj, m.From, m.Action == "protect replicas")
	if !ok || id.Name != m.Target.Name || id.UID != m.Target.UID || m.Target.Revision == "" || id.Revision == m.Target.Revision {
		return "unresolved"
	}
	stamp := expansionAnnotation(obj, expansionReceiptKey)
	if stamp == "invalidated:"+expansionWire(m) {
		return "invalidated"
	}
	if stamp != expansionWire(m) {
		return "unresolved"
	}
	switch m.Action {
	case checkpointWAL:
		if m.WAL.valid() && expansionAnnotation(obj, expansionClosureKey) == expansionWire(m.From.transition(m.Owner.ID, true)) {
			return "applied"
		}
	case "protect replicas":
		if sourceJSONEqual(nestedMap(obj, "spec")["instances"], 3) && managedFailoverQuorum(obj) {
			return "applied"
		}
	case "close quorum", "open quorum", "reclose quorum":
		if expansionAnnotation(obj, expansionClosureKey) == expansionWire(m.closure()) {
			return "applied"
		}
	}
	return "unresolved"
}
