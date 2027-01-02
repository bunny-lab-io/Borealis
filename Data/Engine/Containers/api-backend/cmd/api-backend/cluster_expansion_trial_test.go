package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const trialProjectionPath = "/apis/engine.borealis.io/v1alpha1/namespaces/borealis/borealisclusters/borealis"

// Two independently versioned objects. Only this in-memory boundary can
// receive a trial request. Keep all Kubernetes and SQL credentials out.
type expansionTrial struct {
	p                 expansionProof
	origin            expansionFence
	g                 expansionGate
	now               time.Time
	cr, db, published map[string]any
	effects           map[string]int
}

func newExpansionTrial() *expansionTrial {
	now := time.Unix(100, 0)
	owner := operationOwner{trialOperation, "controller-a", 1, 9}
	p := expansionProof{owner, trialDB, "db-15", 1<<63 + 2, 11, 1<<60 + 1, "ack-17/ack-18/ack-19"}
	f := trialOrigin(p)
	return &expansionTrial{p: p, origin: f, now: now, effects: map[string]int{},
		g: expansionGate{quorum: f, sql: f, owner: owner, actor: controller, until: now.Add(time.Minute), lease: true, votes: true, sqlCommits: true, settled: true},
		cr: map[string]any{"kind": "BorealisCluster", "apiVersion": "engine.borealis.io/v1alpha1",
			"metadata": map[string]any{"namespace": "borealis", "name": "borealis", "uid": trialCR, "resourceVersion": "cr-2", "annotations": map[string]any{expansionClosureKey: expansionWire(f)}}},
		db: map[string]any{"kind": "Cluster", "apiVersion": "postgresql.cnpg.io/v1",
			"metadata": map[string]any{"namespace": "borealis", "name": "borealis-postgres", "uid": trialDB, "resourceVersion": p.version},
			"spec":     map[string]any{"instances": 1, "postgresql": map[string]any{"parameters": map[string]any{"wal_level": "replica"}}}},
	}
}

func mergeTrialPatch(obj, patch map[string]any) {
	for k, v := range patch {
		if child, ok := v.(map[string]any); ok {
			nested, _ := obj[k].(map[string]any)
			if nested == nil {
				nested = map[string]any{}
				obj[k] = nested
			}
			mergeTrialPatch(nested, child)
		} else if v == nil {
			delete(obj, k)
		} else {
			obj[k] = v
		}
	}
}

// Simulate HTTP 409 using *only* this request's own UID and version. The
// target has no access to SQL lease state or to another resource's version.
func (s *expansionTrial) deliver(t *testing.T, obj, patch map[string]any) bool {
	t.Helper()
	var body map[string]any
	if patch == nil || json.Unmarshal([]byte(expansionWire(patch)), &body) != nil {
		t.Fatal("missing request")
	}
	meta := clusterSSHStorageMap(obj, "metadata")
	pre := clusterSSHStorageMap(body, "metadata")
	if pre["uid"] == nil || pre["resourceVersion"] == nil {
		t.Fatal("unguarded request")
	}
	if pre["uid"] != meta["uid"] || pre["resourceVersion"] != meta["resourceVersion"] {
		return false
	}
	mergeTrialPatch(obj, body)
	meta["resourceVersion"] = fmt.Sprint(meta["resourceVersion"], "+")
	key := expansionAnnotation(obj, expansionReceiptKey)
	if strings.HasPrefix(key, "invalidated:") {
		t.Logf("C1 invalidated uid=%s before=%s after=%s generation=%d", pre["uid"], pre["resourceVersion"], meta["resourceVersion"], s.g.owner.Generation)
		return true
	}
	var m expansionMutation
	if json.Unmarshal([]byte(key), &m) != nil || m.outcome(obj) != "applied" {
		t.Fatal("missing exact effect proof")
	}
	s.effects[m.Action]++
	t.Logf("C1 applied action=%q target=%s uid=%s before=%s after=%s holder=%s generation=%d", m.Action, m.Target.Name, m.Target.UID, m.Target.Revision, meta["resourceVersion"], m.Owner.Holder, m.Owner.Generation)
	return true
}

func (s *expansionTrial) observe() (expansionGate, expansionRead) {
	q, ok := readExpansionClosure(s.cr, s.db, s.origin)
	if !ok {
		return expansionGate{}, expansionRead{}
	}
	s.g.quorum = q
	fresh := s.g
	fresh.protected = fresh.protected && expansionPublication(s.db, s.published, s.origin, fresh.primary.member, fresh.replicas)
	r := expansionRead{owner: s.g.owner, uid: s.p.uid, version: s.p.version, primary: "a", marker: s.p.marker,
		system: s.p.system, timeline: s.p.timeline, replay: s.p.flush, instances: 1, closed: q.Closed, drained: s.g.drained,
		backup: true, quorum: s.g.votes, authority: s.g.lease, sqlAvailable: s.g.sqlCommits}
	return fresh, r
}

func (s *expansionTrial) plan() (expansionMutation, bool) {
	g, r := s.observe()
	return g.plan(s.p, s.origin, r, s.cr, s.db, s.now)
}

func (s *expansionTrial) firstSubmission() map[string]any {
	g, r := s.observe()
	return g.firstSubmission(s.p, s.origin, r, s.cr, s.db, s.now)
}

func (s *expansionTrial) write(grant expansionGrant) bool {
	q, ok := readExpansionClosure(s.cr, s.db, s.origin)
	s.g.quorum = q
	if !ok || !expansionPublication(s.db, s.published, s.origin, s.g.primary.member, s.g.replicas) || !s.g.permits(s.p, s.origin, grant, s.now) {
		return false
	}
	s.effects["write"]++
	return true
}

func (s *expansionTrial) grant() expansionGrant {
	return expansionGrant{owner: s.g.owner, fence: s.origin.transition(trialOperation, false), until: s.g.until, lineup: s.g.lineup()}
}

func (s *expansionTrial) takeover() {
	s.now = s.g.until
	s.g.owner.Generation++
	s.g.owner.Holder = "controller-b"
	s.g.until = s.now.Add(time.Minute)
	s.p.operation = s.g.owner
}

func (s *expansionTrial) testedReplicas() {
	s.g.protected = true // independent effective reload observation
	s.g.primary = expansionPrimary{"a", "pv-a", "history-11", s.p.system, s.p.timeline}
	s.db["status"] = map[string]any{"currentPrimary": "a", "targetPrimary": "a", "readyInstances": 3}
	s.published = map[string]any{
		"kind": "FailoverQuorum", "apiVersion": "postgresql.cnpg.io/v1",
		"metadata": map[string]any{"namespace": "borealis", "name": "borealis-postgres", "uid": "88888888-8888-4888-8888-888888888888", "resourceVersion": "q-7",
			"ownerReferences": []any{map[string]any{"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster", "name": "borealis-postgres", "uid": trialDB, "controller": true}}},
		"status": map[string]any{"primary": "a", "method": "any", "standbyNumber": 1, "standbyNames": []any{"c", "b"}},
	}
	for i, id := range []string{"a", "b", "c"} {
		s.g.replicas[i] = expansionReplica{id, "pv-" + id, s.p.system, s.p.timeline, s.p.flush, s.p.marker, "history-11", true, false}
	}
}

// A starts from a cold single primary. B delays a previously submitted
// request until after expiry, or loses its response after actual commit.
// C withholds one placement. No trial selects a production expansion order.
func TestExpansionConditionalRequests(t *testing.T) {
	for _, action := range []string{"close quorum", "protect replicas", "open quorum"} {
		for _, mode := range []string{"lost response", "delayed wins", "successor fences"} {
			t.Run(action+"/"+mode, func(t *testing.T) {
				s := newExpansionTrial()
				prior := s.grant()
				for _, stage := range []string{"close quorum", "protect replicas", "open quorum"} {
					m, ok := s.plan()
					if !ok || m.Action != stage {
						t.Fatalf("missing %q conditional request", stage)
					}
					target, other := s.cr, s.db
					if stage == "protect replicas" {
						target, other = s.db, s.cr
					}
					// Persist the exact outstanding effect first. Serialize to private test
					// scratch and restart without the original in-memory request object.
					file := filepath.Join(t.TempDir(), "pending")
					if err := os.WriteFile(file, []byte(expansionWire(m)), 0600); err != nil {
						t.Fatal(err)
					}
					data, err := os.ReadFile(file)
					if err != nil {
						t.Fatal(err)
					}
					s.g.pending = new(expansionMutation)
					if err := json.Unmarshal(data, s.g.pending); err != nil || *s.g.pending != m {
						t.Fatal("intent readback")
					}
					body := s.firstSubmission()
					if body == nil {
						t.Fatal("current owner could not submit")
					}
					if action == stage && mode != "lost response" {
						s.now = s.g.until
						if s.firstSubmission() != nil {
							t.Fatal("expired sender submitted")
						}
						s.takeover()
						t.Logf("C1 takeover holder=%s generation=%d", s.g.owner.Holder, s.g.owner.Generation)
						// A change on the other object cannot invalidate the queued CAS.
						clusterSSHStorageMap(other, "metadata")["resourceVersion"] = "unrelated-change"
						if s.firstSubmission() != nil || s.g.invalidate(s.p, s.origin, other, s.now) != nil {
							t.Fatal("wrong resource fenced")
						}
						if _, ok = s.plan(); ok || s.write(s.grant()) {
							t.Fatal("new effect before predecessor settlement")
						}
						invalidate := s.g.invalidate(s.p, s.origin, target, s.now)
						if invalidate == nil {
							t.Fatal("successor cannot fence")
						}
						if mode == "successor fences" {
							if !s.deliver(t, target, invalidate) || s.deliver(t, target, body) || m.outcome(target) != "invalidated" {
								t.Fatal("old request remained eligible")
							}
							if _, ok = s.plan(); ok {
								t.Fatal("retry before readback")
							}
							s.g.pending = nil
							s.p.version = clusterSSHStorageText(clusterSSHStorageMap(s.db, "metadata"), "resourceVersion")
							m, ok = s.plan()
							if !ok || m.Action != stage {
								t.Fatal("cannot recover after verified rejection")
							}
							s.g.pending = &m
							body = s.firstSubmission()
						} else {
							if !s.deliver(t, target, body) || s.deliver(t, target, invalidate) {
								t.Fatal("late request must win this ordering")
							}
						}
					}
					if (action != stage || mode != "delayed wins") && !s.deliver(t, target, body) {
						t.Fatal("expected conditional mutation")
					}
					// Discard acknowledgement and make a fresh observation. Matching open
					// records cannot settle the operation or grant authority on their own.
					if s.write(s.grant()) || s.write(prior) {
						t.Fatal("wrote with unresolved effect")
					}
					if _, ok = s.plan(); ok {
						t.Fatal("duplicate proposal after response loss")
					}
					if s.g.pending.outcome(target) != "applied" || s.deliver(t, target, body) {
						t.Fatal("lost response replayed or not reconciled")
					}
					s.g.pending = nil
					s.p.version = clusterSSHStorageText(clusterSSHStorageMap(s.db, "metadata"), "resourceVersion")
					s.g.quorum, ok = readExpansionClosure(s.cr, s.db, s.origin)
					if !ok {
						t.Fatal("lost closure")
					}
					switch stage {
					case "close quorum":
						if s.g.next(s.p, s.origin, s.now) != "drain and record SQL" {
							t.Fatal("missing drain")
						}
						s.g.sql = s.g.quorum
						s.g.drained = true
					case "protect replicas":
						s.g.sqlCommits = false
						if _, ok = s.plan(); ok || s.write(s.grant()) {
							t.Fatal("SQL blocked")
						}
						s.g.sqlCommits = true
						s.testedReplicas()
						s.g.canary = s.g.lineup()
						missing := s.g.replicas[2]
						s.g.replicas[2] = expansionReplica{}
						if s.g.next(s.p, s.origin, s.now) != "hold" {
							t.Fatal("allowed missing placement")
						}
						s.g.replicas[2] = missing
						if s.g.next(s.p, s.origin, s.now) != "prepare SQL for reopen" {
							t.Fatal("did not resume after placement")
						}
						s.g.sql = s.origin.transition(trialOperation, false)
					}
				}
				current := s.grant()
				if s.write(current) {
					t.Fatal("open records issued a grant")
				}
				s.g.current = &current
				if prior.owner != s.g.owner && s.write(expansionGrant{owner: prior.owner, fence: prior.fence, until: s.g.until, lineup: current.lineup}) {
					t.Fatal("stale grant survived")
				}
				if !s.write(current) {
					t.Fatal("fresh owner unable to resume")
				}
				if _, ok := s.plan(); ok {
					t.Fatal("completed effect repeated")
				}
				for _, key := range []string{"close quorum", "protect replicas", "open quorum", "write"} {
					if s.effects[key] != 1 {
						t.Fatal("incorrect effects", s.effects)
					}
				}
				t.Logf("C1 admitted generation=%d epoch=%d writes=%d", current.owner.Generation, current.fence.Epoch, s.effects["write"])
			})
		}
	}
}

// Ordinary reconciliation can create a missing projection, but must neither
// write the private annotations nor turn its SQL-derived status into authority.
func TestExpansionProjectionSeparation(t *testing.T) {
	for _, missing := range []bool{false, true} {
		s := newExpansionTrial()
		f := s.origin.transition(trialOperation, true)
		if missing {
			s.cr = nil
		} else {
			clusterSSHStorageMap(clusterSSHStorageMap(s.cr, "metadata"), "annotations")[expansionClosureKey] = expansionWire(f)
		}
		var writes []string
		transport := bootstrapRoundTripper(func(req *http.Request) (*http.Response, error) {
			path := req.URL.Path
			status := 200
			if req.Method == http.MethodGet {
				if path != trialProjectionPath {
					t.Fatal(path)
				}
				if s.cr == nil {
					status = 404
				}
			} else {
				writes = append(writes, req.Method+" "+path)
				var patch map[string]any
				if err := json.NewDecoder(req.Body).Decode(&patch); err != nil {
					t.Fatal(err)
				}
				if req.Method == http.MethodPost {
					if s.cr != nil || nestedMap(patch, "metadata")["annotations"] != nil {
						t.Fatal("projection invented ownership")
					}
					s.cr = patch
					meta := clusterSSHStorageMap(s.cr, "metadata")
					meta["uid"], meta["resourceVersion"] = "77777777-7777-4777-8777-777777777777", "fresh"
				} else {
					key := "spec"
					if path == trialProjectionPath+"/status" {
						key = "status"
					}
					if len(patch) != 1 || patch[key] == nil || req.Header.Get("Content-Type") != "application/merge-patch+json" {
						t.Fatal("unexpected projection mutation")
					}
					mergeTrialPatch(s.cr, patch)
				}
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(expansionWire(s.cr)))}, nil
		})
		r := kubernetesClusterStepRunner{namespace: "borealis", kube: &kubernetesAPIClient{baseURL: "https://kubernetes.fixture", httpClient: &http.Client{Transport: transport}}}
		state := clusterControllerState{ClusterID: trialInstallation, Enabled: true, Status: "Healthy", ActiveSize: 1, DesiredSize: 1, ControlPlaneVIP: "10.20.30.10", Config: map[string]any{expansionClosureKey: expansionWire(s.origin)}}
		if err := r.reconcileClusterResource(context.Background(), state, 123); err != nil {
			t.Fatal(err)
		}
		want := []string{"PATCH " + trialProjectionPath, "PATCH " + trialProjectionPath + "/status"}
		if missing {
			want[0] = "POST " + strings.TrimSuffix(trialProjectionPath, "/borealis")
		}
		got, ok := readExpansionClosure(s.cr, s.db, s.origin)
		if !slices.Equal(writes, want) || missing && ok || !missing && (!ok || got != f) {
			t.Fatal("authority changed", writes, got, ok)
		}
		if missing {
			// A copied annotation on a replacement UID is equally inadmissible.
			clusterSSHStorageMap(s.cr, "metadata")["annotations"] = map[string]any{expansionClosureKey: expansionWire(s.origin)}
		} else {
			clusterSSHStorageMap(clusterSSHStorageMap(s.cr, "metadata"), "annotations")[expansionClosureKey] = expansionWire(s.origin) + "{}"
		}
		if _, ok = readExpansionClosure(s.cr, s.db, s.origin); ok {
			t.Fatal("invalid closure accepted")
		}
	}
}

func protectedTrial() *expansionTrial {
	s := newExpansionTrial()
	s.g.quorum = s.origin.transition(trialOperation, false)
	s.g.sql = s.g.quorum
	clusterSSHStorageMap(clusterSSHStorageMap(s.cr, "metadata"), "annotations")[expansionClosureKey] = expansionWire(s.g.quorum)
	spec := clusterSSHStorageMap(s.db, "spec")
	spec["instances"] = 3
	clusterSSHStorageMap(spec, "postgresql")["synchronous"] = requiredCNPGSynchronousPolicy()
	s.g.drained = true
	s.testedReplicas()
	s.g.canary = s.g.lineup()
	grant := s.grant()
	s.g.current = &grant
	return s
}

// Trial D. Elevate no replica here. Exercise the writer boundary both before
// and after independently verified promotion lineage and replay observations.
func TestExpansionReopenRejectsStaleGrant(t *testing.T) {
	for name, edit := range map[string]func(*expansionTrial){
		"unobserved grant":      func(s *expansionTrial) { s.g.current = nil },
		"superseded grant":      func(s *expansionTrial) { s.g.current.owner.Generation++ },
		"reduced count":         func(s *expansionTrial) { clusterSSHStorageMap(s.db, "spec")["instances"] = 1 },
		"observed quorum reset": func(s *expansionTrial) { delete(s.published, "status") },
		"wrong quorum owner":    func(s *expansionTrial) { delete(clusterSSHStorageMap(s.published, "metadata"), "ownerReferences") },
		"stale primary":         func(s *expansionTrial) { clusterSSHStorageMap(s.published, "status")["primary"] = "c" },
		"wrong standby":         func(s *expansionTrial) { clusterSSHStorageMap(s.published, "status")["standbyNames"] = []any{"b", "d"} },
		"wrong actor":           func(s *expansionTrial) { s.g.actor = installer },
		"lease expired":         func(s *expansionTrial) { s.now = s.g.until },
		"renewal blocked":       func(s *expansionTrial) { s.g.sqlCommits = false },
		"lost current lease":    func(s *expansionTrial) { s.g.lease = false },
		"current owner changed": func(s *expansionTrial) { s.takeover() },
		"effect unresolved":     func(s *expansionTrial) { s.g.settled = false },
		"pending policy":        func(s *expansionTrial) { s.g.pending = &expansionMutation{} },
		"missing voter":         func(s *expansionTrial) { s.g.votes = false },
		"quorum reset":          func(s *expansionTrial) { s.g.protected = false },
		"canary lost":           func(s *expansionTrial) { s.g.canary = expansionLineup{} },
		"database UID":          func(s *expansionTrial) { clusterSSHStorageMap(s.db, "metadata")["uid"] = trialCR },
		"policy reverted": func(s *expansionTrial) {
			delete(clusterSSHStorageMap(clusterSSHStorageMap(s.db, "spec"), "postgresql"), "synchronous")
		},
		"database system":          func(s *expansionTrial) { s.p.system++ },
		"replay behind":            func(s *expansionTrial) { s.g.replicas[1].replay-- },
		"missing earlier marker":   func(s *expansionTrial) { s.g.replicas[0].acknowledged = "ack-17/ack-19" },
		"old primary unfenced":     func(s *expansionTrial) { s.g.replicas[1].fencedOldPrimary = false },
		"primary mismatch":         func(s *expansionTrial) { clusterSSHStorageMap(s.db, "status")["currentPrimary"] = "b" },
		"primary switching":        func(s *expansionTrial) { clusterSSHStorageMap(s.db, "status")["targetPrimary"] = "c" },
		"incomplete readiness":     func(s *expansionTrial) { clusterSSHStorageMap(s.db, "status")["readyInstances"] = 2 },
		"primary storage mismatch": func(s *expansionTrial) { s.g.primary.storage = "pv-c"; s.g.canary = s.g.lineup() },
		"sibling history":          func(s *expansionTrial) { s.g.replicas[1].history = "history-other" },
		"one advanced replica":     func(s *expansionTrial) { s.g.replicas[1].timeline++; s.g.replicas[1].provenHistory = true },
		"unproven promotion":       func(s *expansionTrial) { s.g.replicas[1].timeline++; s.g.replicas[1].replay++ },
	} {
		t.Run(name, func(t *testing.T) {
			s := protectedTrial()
			grant := s.grant()
			edit(s)
			if s.write(grant) || s.effects["write"] != 0 {
				t.Fatal("stale admission")
			}
		})
	}
	s := protectedTrial()
	prior := s.grant()
	// All members prove the same descendant branch, the old writer is
	// fenced, and the independent current primary agrees with CNPG.
	s.g.primary = expansionPrimary{"b", "pv-b", "history-12", s.p.system, s.p.timeline + 1}
	s.db["status"] = map[string]any{"currentPrimary": "b", "targetPrimary": "b", "readyInstances": 3}
	status := clusterSSHStorageMap(s.published, "status")
	status["primary"], status["standbyNames"] = "b", []any{"a", "c"}
	for i := range s.g.replicas {
		replica := &s.g.replicas[i]
		replica.timeline++
		replica.history, replica.provenHistory = "history-12", true
	}
	if s.g.next(s.p, s.origin, s.now) != "hold" || s.write(prior) {
		t.Fatal("reused old canary after promotion")
	}
	s.g.canary = s.g.lineup()
	fresh := s.grant()
	if s.write(prior) || s.write(fresh) {
		t.Fatal("promotion inherited or issued authority")
	}
	s.g.current = &fresh
	expired := fresh
	expired.until = s.now
	// Query order and normal WAL advancement do not revoke a valid grant.
	s.g.replicas[0], s.g.replicas[2] = s.g.replicas[2], s.g.replicas[0]
	s.g.replicas[1].replay++
	if s.write(expired) || s.write(prior) || !s.write(fresh) || s.effects["write"] != 1 {
		t.Fatal("recovery or expiry")
	}
}

// A late open is an effect to reconcile, never a grant. Trial D resets
// effective quorum between the original request and its eventual delivery.
func TestExpansionDelayedOpenLosesProtection(t *testing.T) {
	s := protectedTrial()
	prior := s.grant()
	closed := s.origin.transition(trialOperation, true)
	clusterSSHStorageMap(clusterSSHStorageMap(s.cr, "metadata"), "annotations")[expansionClosureKey] = expansionWire(closed)
	m, ok := s.plan()
	if !ok || m.Action != "open quorum" {
		t.Fatal("missing open proposal")
	}
	s.g.pending = &m
	body := s.firstSubmission()
	s.takeover()
	delete(s.published, "status")
	if !s.deliver(t, s.cr, body) || s.write(prior) || m.outcome(s.cr) != "applied" {
		t.Fatal("late open")
	}
	if _, ok = s.plan(); ok {
		t.Fatal("proposal before settlement")
	}
	s.g.pending = nil
	fresh := s.grant()
	s.g.current = &fresh
	if s.write(fresh) {
		t.Fatal("unprotected write after renewal")
	}
	revoke, ok := s.plan()
	if !ok || revoke.Action != "reclose quorum" || revoke.Owner != s.g.owner || !s.deliver(t, s.cr, revoke.patch(false)) {
		t.Fatal("protective closure missing")
	}
	actual, ok := readExpansionClosure(s.cr, s.db, s.origin)
	if !ok || !actual.Closed || actual.Epoch != closed.Epoch+2 || s.deliver(t, s.cr, m.patch(false)) {
		t.Fatal("closure epoch not fenced")
	}
	s.testedReplicas()
	if s.write(fresh) || s.effects["write"] != 0 {
		t.Fatal("stale grant revived")
	}
}

func TestExpansionConditionalRequestRefusals(t *testing.T) {
	for name, corrupt := range map[string]func(*expansionTrial){
		"stale holder":          func(s *expansionTrial) { s.g.owner.Generation++ },
		"wrong namespace":       func(s *expansionTrial) { delete(clusterSSHStorageMap(s.db, "metadata"), "namespace") },
		"unknown closure":       func(s *expansionTrial) { delete(clusterSSHStorageMap(s.cr, "metadata"), "annotations") },
		"wrong prior operation": func(s *expansionTrial) { s.origin.Operation = trialOperation },
		"prior outstanding":     func(s *expansionTrial) { s.g.settled = false },
		"unleased installer":    func(s *expansionTrial) { s.g.actor = installer },
		"db version changed":    func(s *expansionTrial) { clusterSSHStorageMap(s.db, "metadata")["resourceVersion"] = "other" },
		"unsupported policy": func(s *expansionTrial) {
			clusterSSHStorageMap(clusterSSHStorageMap(s.db, "spec"), "postgresql")["synchronous"] = map[string]any{"method": "first"}
		},
		"legacy override": func(s *expansionTrial) {
			clusterSSHStorageMap(s.db, "metadata")["annotations"] = map[string]any{"alpha.cnpg.io/failoverQuorum": "false"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newExpansionTrial()
			m, ok := s.plan()
			if !ok || !s.deliver(t, s.cr, m.patch(false)) {
				t.Fatal("cannot close")
			}
			s.g.sql = m.closure()
			s.g.drained = true
			corrupt(s)
			if _, ok := s.plan(); ok {
				t.Fatal("unsafe policy request")
			}
		})
	}
	s := newExpansionTrial()
	m, ok := s.plan()
	if !ok {
		t.Fatal("no proposal")
	}
	s.g.pending = &m
	s.takeover()
	// A concurrent projection update consumes that exact version. Its
	// response does not prove the old effect was applied or invalidated.
	clusterSSHStorageMap(s.cr, "metadata")["resourceVersion"] = "drift"
	if s.g.invalidate(s.p, s.origin, s.cr, s.now) != nil || s.deliver(t, s.cr, m.patch(false)) || m.outcome(s.cr) != "unresolved" {
		t.Fatal("metadata classified as receipt")
	}
	if _, ok = s.plan(); ok {
		t.Fatal("ambiguous request repeated")
	}
}

// The earlier metadata-only negative has no generation evidence. These
// targets include that evidence and still require a real conditional fence.
func TestExpansionSuccessorFencesAfterStatusChurn(t *testing.T) {
	for _, policy := range []bool{false, true} {
		t.Run(fmt.Sprintf("policy=%t", policy), func(t *testing.T) {
			s := newExpansionTrial()
			target := s.cr
			if policy {
				first, ok := s.plan()
				if !ok || !s.deliver(t, s.cr, first.patch(false)) {
					t.Fatal("initial closure")
				}
				s.g.quorum, s.g.sql, s.g.drained = first.closure(), first.closure(), true
				target = s.db
			}
			meta := clusterSSHStorageMap(target, "metadata")
			meta["generation"] = json.Number("41")
			m, ok := s.plan()
			if !ok || m.Before == "" || (m.Action == "protect replicas") != policy {
				t.Fatal("missing target preimage")
			}
			s.g.pending = &m
			delayed := s.firstSubmission()
			s.takeover()
			meta["resourceVersion"] = "status-change"
			target["status"] = map[string]any{"phase": "observing"}
			meta["labels"] = map[string]any{"trace": "unrelated"}
			if m.outcome(target) != "unresolved" || s.firstSubmission() != nil {
				t.Fatal("drift must never count as a receipt")
			}
			for _, change := range []map[string]any{
				{"metadata": map[string]any{"generation": 42}},
				{"metadata": map[string]any{"annotations": map[string]any{expansionReceiptKey: "other"}}},
				{"metadata": map[string]any{"annotations": map[string]any{expansionClosureKey: "other"}}},
				{"metadata": map[string]any{"annotations": map[string]any{"alpha.cnpg.io/failoverQuorum": "false"}}},
				{"spec": map[string]any{"instances": 2}},
				{"spec": map[string]any{"postgresql": map[string]any{"synchronous": requiredCNPGSynchronousPolicy()}}},
			} {
				altered := make(map[string]any)
				mergeTrialPatch(altered, target)
				mergeTrialPatch(altered, change)
				if s.g.invalidate(s.p, s.origin, altered, s.now) != nil {
					t.Fatal("foreign effect treated as harmless drift")
				}
			}
			if s.g.invalidate(s.p, s.origin, target, s.g.until) != nil {
				t.Fatal("expired successor")
			}
			fence := s.g.invalidate(s.p, s.origin, target, s.now)
			meta["resourceVersion"] = "second-change"
			if s.deliver(t, target, fence) || s.deliver(t, target, delayed) || m.outcome(target) != "unresolved" {
				t.Fatal("stale request landed")
			}
			fence = s.g.invalidate(s.p, s.origin, target, s.now)
			if !s.deliver(t, target, fence) || s.deliver(t, target, delayed) || m.outcome(target) != "invalidated" || s.effects[m.Action] != 0 {
				t.Fatal("incorrect settlement or duplicate execution")
			}
			if _, ok := s.plan(); ok || s.g.invalidate(s.p, s.origin, target, s.now) != nil {
				t.Fatal("intent must be reconciled before progress")
			}
			s.g.pending = nil
			s.p.version = clusterSSHStorageText(clusterSSHStorageMap(s.db, "metadata"), "resourceVersion")
			replanned, ok := s.plan()
			if !ok || replanned.Target.Revision == m.Target.Revision || !s.deliver(t, target, replanned.patch(false)) || s.effects[m.Action] != 1 {
				t.Fatal("reconciled work stranded")
			}
			s.g.pending = &replanned
			s.takeover()
			meta["resourceVersion"] = "post-effect-status"
			if replanned.outcome(target) != "applied" || s.g.invalidate(s.p, s.origin, target, s.now) != nil {
				t.Fatal("prior success overwritten")
			}
		})
	}
}

func TestExpansionWriterTargetReads(t *testing.T) {
	const fq = "/apis/postgresql.cnpg.io/v1/namespaces/borealis/failoverquorums/borealis-postgres"
	s := protectedTrial()
	paths := []string{clusterSSHStoragePostgresPath, fq, trialProjectionPath}
	objects := map[string]any{paths[0]: s.db, paths[1]: s.published, paths[2]: s.cr}
	for _, denied := range append([]string{""}, paths...) {
		for _, before := range []bool{true, false} {
			var seen []string
			k := &kubernetesAPIClient{baseURL: "https://kubernetes.fixture", httpClient: &http.Client{Transport: bootstrapRoundTripper(func(r *http.Request) (*http.Response, error) {
				p := r.URL.Path
				if r.Method != http.MethodGet || r.URL.RawQuery != "" || objects[p] == nil {
					t.Fatal(r.Method, p)
				}
				seen = append(seen, p)
				status := http.StatusOK
				if p == denied {
					status = http.StatusForbidden
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(expansionWire(objects[p])))}, nil
			})}}
			g := s.g
			g.protected = !before
			o, err := k.expansionTargets(context.Background(), g)
			want := paths
			if before {
				want = []string{paths[0], paths[2]}
			}
			if i := slices.Index(want, denied); i >= 0 {
				if err == nil || !slices.Equal(seen, want[:i+1]) || o.cluster != nil || o.publication != nil || o.database != nil {
					t.Fatal("partial evidence escaped", seen)
				}
				continue
			}
			f, ok := readExpansionClosure(o.cluster, o.database, s.origin)
			if err != nil || !slices.Equal(seen, want) || !ok || f != s.g.quorum || expansionPublication(o.database, o.publication, s.origin, g.primary.member, g.replicas) == before {
				t.Fatal("wrong scope or target", err, seen)
			}
		}
	}
}

func TestExpansionWriterRejectsAmbiguousTargets(t *testing.T) {
	s := protectedTrial()
	cr := expansionWire(s.cr)
	for _, malformed := range []string{
		strings.Replace(cr, `"annotations":{`, `"annotations":{"engine.borealis.io/write-closure":"disputed",`, 1),
		strings.Replace(cr, `"metadata":{`, `"metadata":{"DeletionTimestamp":"2026-12-30T01:02:03Z",`, 1),
		strings.Replace(cr, `"annotations":`, `"Annotations":`, 1),
		strings.Replace(cr, `"metadata":`, `"metadata":{},"metadata":`, 1),
	} {
		k := &kubernetesAPIClient{baseURL: "https://kubernetes.fixture", httpClient: &http.Client{Transport: bootstrapRoundTripper(func(r *http.Request) (*http.Response, error) {
			body := expansionWire(s.db)
			if r.URL.Path == trialProjectionPath {
				body = malformed
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}}
		if _, err := k.expansionTargets(context.Background(), expansionGate{}); err == nil {
			t.Fatal("ambiguous closure observation accepted")
		}
	}
}
