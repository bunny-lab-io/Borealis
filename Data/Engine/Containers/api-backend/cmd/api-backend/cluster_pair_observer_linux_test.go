package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestColdPreparedVotersPostgres(t *testing.T) {
	s := newExpansionTrial()
	s.origin.Epoch = 1
	f, source, prepared, ids := preparedAdmissionWithOrigin(t, false, &s.origin, true)
	m := source.Source.Members[0]
	a := initialAuthority{Origin: s.origin, Namespace: source.Source.KubeSystemUID, VoterName: m.Name + "-12345678", Member: topologyMember{NodeID: m.NodeID, UID: m.NodeUID, MachineID: m.MachineID, Address: m.Address, Name: m.Name, VoterID: 1}}
	h := coldRuntime{a: a, db: f.c.store.db}
	reads := 0
	h.k = &kubernetesAPIClient{baseURL: "https://kube.test", httpClient: &http.Client{Transport: bootstrapRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet {
			t.Fatal("unexpected mutation")
		}
		reads++
		data := sshMembershipNativeFixture(source, ids, req.URL.Path)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(expansionWire(data)))}, nil
	})}}
	e := topologyEvidence{Operation: f.op, State: clusterControllerState{BaselineSHA: source.Baseline.SourceSHA, BaselineRelease: source.Baseline.Release}}
	peers, err := h.preparedVoters(f.ctx, &e, prepared.payload)
	if err != nil || len(peers) != 3 || len(e.Voters) != 3 || len(e.Enrolled) != 0 || e.Quorum {
		t.Fatal("prepared roster became custody or unavailable", err, reads)
	}
	t.Logf("verified original approval and three joined Node identities in %d read-only requests", reads)
	e.Voters = nil
	e.Operation.Attempt++
	before := reads
	if _, err = h.preparedVoters(f.ctx, &e, prepared.payload); err == nil || reads != before {
		t.Fatal("wrong attempt reached node discovery")
	}
}

func TestColdExpandedPlacements(t *testing.T) {
	a := newSSHStorageFixture(t, true).a
	a.Source.Members = append(a.Source.Members, clusterSSHSourceMember{NodeID: newClusterUUID(), Name: "third-engine", NodeUID: newClusterUUID(), MachineID: "third", Address: "10.0.0.3", BootID: newClusterUUID()})
	f := newSSHStorageFixtureForAuthority(t, a)
	db := f.objects[clusterSSHStoragePostgresPath]
	clusterSSHStorageMap(db, "spec")["instances"] = 3
	for path, obj := range f.objects {
		if !strings.HasPrefix(path, clusterSSHStoragePVPrefix) && !strings.HasPrefix(path, clusterSSHStorageVolumePrefix) && path != clusterSSHStorageClaimsPath && path != clusterSSHStoragePostgresPath && path != clusterSSHStoragePodsPath {
			continue
		}
		canonical, err := decodeClusterSSHStorageObject([]byte(expansionWire(obj)))
		if err != nil {
			t.Fatal(err)
		}
		f.objects[path] = canonical
	}
	db = f.objects[clusterSSHStoragePostgresPath]
	uid := clusterSSHStorageText(clusterSSHStorageMap(db, "metadata"), "uid")
	one := a.Source.Members[0]
	h := coldRuntime{a: initialAuthority{Origin: expansionFence{Database: uid, System: 42}, Member: topologyMember{NodeID: one.NodeID, Name: one.Name}}}
	for i, n := range a.Source.Members {
		claim := f.claim(i + 1)
		pv, vol := f.pv(i+1), f.volume(i+1)
		name := clusterSSHStorageText(clusterSSHStorageMap(claim, "metadata"), "name")
		f.objects[clusterSSHStorageClaimsPath+"/"+name] = claim
		ps := clusterSSHStorageMap(pv, "spec")
		ps["persistentVolumeReclaimPolicy"] = "Retain"
		ps["nodeAffinity"] = map[string]any{"required": map[string]any{"nodeSelectorTerms": []any{map[string]any{"matchExpressions": []any{map[string]any{"key": "kubernetes.io/hostname", "operator": "In", "values": []any{n.Name}}}}}}}
		clusterSSHStorageMap(f.pod(i), "status")["podIP"] = fmt.Sprintf("10.22.0.%d", i+1)
		if i == 0 {
			v, err := inspectClusterVolumeBinding(claim, pv, vol)
			if err != nil {
				t.Fatal(err)
			}
			h.a.Storage = firstDatabase{ClusterUID: uid, NodeID: one.NodeID, ClaimUID: v.ClaimUID, PVUID: v.PVUID, VolumeHandle: v.PV, VolumeUID: v.VolumeUID, SystemID: 42}
		}
	}
	admission, step := "", ""
	apply := func() error {
		s := coldPrimary{admission: admission, pairStep: step}
		s.primary.member = "borealis-postgres-1"
		s.addresses[0] = "10.22.0.1"
		_, err := h.expandedPlacements(context.Background(), func(path string) (map[string]any, error) { return f.objects[path], nil }, db, a.Source.Members, &s)
		return err
	}
	if err := apply(); err != nil {
		t.Fatal("complete cohort", err)
	}
	status := clusterSSHStorageMap(db, "status")
	ready := func(i int, state string) {
		for _, c := range anySlice(clusterSSHStorageMap(f.pod(i), "status")["conditions"]) {
			if obj := c.(map[string]any); obj["type"] == "Ready" {
				obj["status"] = state
				return
			}
		}
		t.Fatal("fixture Ready condition")
	}
	status["readyInstances"] = json.Number("2")
	ready(2, "False")
	if apply() == nil {
		t.Fatal("two instances established expansion")
	}
	admission, step = newClusterUUID(), clusterActivateMemberBoot
	if apply() == nil {
		t.Fatal("two instances finished pending activation")
	}
	step = ""
	if err := apply(); err != nil {
		t.Fatal("settled two replicas", err)
	}
	// A failed readiness probe also clears the container Ready bit.
	// Continue to require a running, started container with exact image
	// identity on the unavailable standby and a ready sender on the other.
	other := sshPostgresContainer(f.pod(1), true)
	down := sshPostgresContainer(f.pod(2), true)
	down["ready"] = false
	if err := apply(); err != nil {
		t.Fatal("admitted standby failed readiness probe", err)
	}
	other["ready"] = false
	if apply() == nil {
		t.Fatal("unready synchronous peer")
	}
	other["ready"] = true
	for _, field := range []string{"started", "state", "imageID", "ready"} {
		original := down[field]
		delete(down, field)
		if apply() == nil {
			t.Fatal("missing standby evidence", field)
		}
		down[field] = original
	}
	down["ready"] = true
	ready(2, "True")
	if apply() == nil {
		t.Fatal("stale ready count")
	}
	ready(0, "Unknown")
	if apply() == nil {
		t.Fatal("unknown primary")
	}
	ready(0, "True")
	status["readyInstances"] = json.Number("3")
	if err := apply(); err != nil {
		t.Fatal("returning standby", err)
	}
	metadata := clusterSSHStorageMap(f.volume(1), "metadata")
	first := metadata["uid"]
	metadata["uid"] = newClusterUUID()
	if apply() == nil {
		t.Fatal("substituted primary storage")
	}
	metadata["uid"] = first
	clusterSSHStorageMap(f.volume(2), "status")["currentNodeID"] = "third-engine"
	if apply() == nil {
		t.Fatal("standby storage on different host")
	}
}

type testRenewal struct {
	sent        int
	lost        bool
	beforeReply func()
}

func (r *testRenewal) ExecContext(_ context.Context, stmt string, args ...any) (sql.Result, error) {
	if len(args) != 19 || !strings.Contains(stmt, "current_setting('synchronous_commit')='on'") || !strings.Contains(stmt, "current_setting('synchronous_standby_names')=$18") || !strings.Contains(stmt, "'expansion_drain'=$19") {
		return nil, errors.New("unbound lease")
	}
	r.sent++
	if r.beforeReply != nil {
		r.beforeReply()
	}
	if r.lost {
		return nil, errExpansionCommit
	}
	return oneCanaryRow{}, nil
}

type oneCanaryRow struct{}

func (oneCanaryRow) LastInsertId() (int64, error) { return 0, nil }
func (oneCanaryRow) RowsAffected() (int64, error) { return 1, nil }

func TestColdPairRenewalAndReplay(t *testing.T) {
	s := newExpansionTrial()
	s.testedReplicas()
	r := runtimeFixtureFor(s, 3, 3)
	db := r.o.database
	g := r.o.gate
	m := expansionMutation{Target: clusterSSHStorageIdentity{"borealis-postgres", trialDB, "db-15"}, Owner: s.g.owner, From: s.origin, Action: "protect replicas", Before: "committed",
		WAL: expansionWAL{Primary: g.primary.member, Storage: newClusterUUID(), Timeline: 1, History: "00000001", Flush: 0xF0}}
	if !s.deliver(t, db, m.patch(false)) {
		t.Fatal("policy")
	}
	g.primary.timeline, g.primary.history, g.primary.storage = 1, m.WAL.History, m.WAL.Storage
	g.replicas[0] = expansionReplica{member: m.WAL.Primary, storage: m.WAL.Storage, history: m.WAL.History, system: g.primary.system, timeline: 1, replay: 0x100, fencedOldPrimary: true}
	for i, member := range r.m {
		g.addresses[i] = member.address
	}
	for i := range r.senders {
		v := sql.NullString{String: "0/100", Valid: true}
		r.senders[i].sent, r.senders[i].written, r.senders[i].flush, r.senders[i].replay = v, v, v, v
	}
	sample := coldPrimary{expansionGate: g}
	w := expansionWriter{origin: s.origin, proof: s.p}
	r.senders[0].replay.String = "0/EF"
	if sample.bindReplay(w, r.o, r.sql.policy, r.senders) {
		t.Fatal("receipt alone proved replay")
	}
	r.senders[0].replay.String = "0/F0"
	if !sample.bindReplay(w, r.o, r.sql.policy, r.senders) {
		t.Fatal("covered acknowledged boundary")
	}
	// A degraded placement may count one explicitly eligible physical
	// sender only after completed admission. Never reuse a stale replay.
	degraded := sample
	degraded.unavailable = g.replicas[2].member
	degraded.admission, degraded.admittedAttempt = m.Owner.ID, m.Owner.Attempt
	status, publication := clusterSSHStorageMap(db, "status"), clusterSSHStorageMap(r.o.publication, "status")
	status["readyInstances"] = json.Number("2")
	only := "ANY 1 (" + g.replicas[1].member + ")"
	if degraded.bindReplay(w, r.o, only, r.senders[:1]) {
		t.Fatal("unavailable replica still eligible")
	}
	publication["standbyNames"] = []any{g.replicas[1].member}
	if !degraded.bindReplay(w, r.o, only, r.senders[:1]) || degraded.replicas[2].timeline != 0 || degraded.replicas[2].replay != 0 {
		t.Fatal("one synchronous standby, stale replay")
	}
	if degraded.bindReplay(w, r.o, r.sql.policy, r.senders[:1]) {
		t.Fatal("effective policy drift")
	}
	degraded.pairStep = clusterActivateMemberBoot
	if degraded.bindReplay(w, r.o, only, r.senders[:1]) {
		t.Fatal("unsettled operation")
	}
	degraded.pairStep = ""
	r.senders[0].sync = "async"
	if degraded.bindReplay(w, r.o, only, r.senders[:1]) {
		t.Fatal("async sender")
	}
	r.senders[0].sync = "quorum"
	t.Run("settled renewal across delayed replay", func(t *testing.T) {
		exerciseSettledRenewal(t, s, r, degraded, m, only)
	})
	status["readyInstances"] = json.Number("3")
	publication["standbyNames"] = []any{g.replicas[1].member, g.replicas[2].member}
	old := sample
	old.primary.timeline++
	if old.bindReplay(w, r.o, r.sql.policy, r.senders) {
		t.Fatal("promotion without ancestry")
	}
	proof := renewalProof{owner: m.Owner, lineup: sample.lineup(), addresses: g.addresses, fence: s.origin.transition(m.Owner.ID, true), policy: r.sql.policy, stamp: expansionWire(m)}
	var slot atomic.Pointer[renewalCanary]
	future := time.Now().Add(8 * time.Second)
	ack := &renewalCanary{renewalProof: proof, drain: proof.fence, record: &slot, until: future}
	route := controllerLeaseRoute{origin: s.origin, address: g.addresses[0], timeline: 1, until: future, predecessor: proof.owner, expires: future.Unix(), canary: ack}
	lease := &testRenewal{}
	ctx := context.Background()
	if ok, _ := route.acquire(ctx, lease, "expired"); ok || lease.sent != 0 {
		t.Fatal("foreign holder submitted")
	}
	lease.lost = true
	if ok, _ := route.acquire(ctx, lease, proof.owner.Holder); ok || slot.Load() != nil {
		t.Fatal("lost response armed canary")
	}
	t.Run("first renewal invalidated before reply", func(t *testing.T) {
		b := coldRuntime{}
		stale := route
		stale.canary = &renewalCanary{renewalProof: proof, drain: proof.fence, record: &b.canary, until: future}
		stale.canary.replayedUntil(time.Now(), 0x100, sample.replicas)
		l := &testRenewal{beforeReply: b.discardRenewal}
		if _, err := stale.acquire(ctx, l, proof.owner.Holder); err != nil || l.sent != 1 {
			t.Fatal("lease acknowledgement", err)
		}
		if a := b.canary.Load(); a != nil && !a.acknowledged.IsZero() {
			t.Fatal("delayed first reply revived an invalidated proof")
		}
	})
	before := time.Now()
	lease.lost = false
	if ok, err := route.acquire(ctx, lease, proof.owner.Holder); !ok || err != nil {
		t.Fatal(err)
	}
	covered := func(proof renewalProof, now, lease time.Time, flush uint64, replicas [3]expansionReplica) bool {
		read := &renewalCanary{renewalProof: proof, drain: ack.drain, until: lease, record: &slot}
		return !read.replayedUntil(now, flush, replicas).IsZero()
	}
	next := future.Add(time.Minute)
	if covered(proof, before, next, 0xF0, sample.replicas) || covered(proof, time.Now(), future, 0xF0, sample.replicas) {
		t.Fatal("no acknowledged renewal readback")
	}
	if covered(proof, time.Now(), next, 0x101, sample.replicas) {
		t.Fatal("canary not replayed")
	}
	sample.replicas[2].replay = 0x101
	if !covered(proof, time.Now(), next, 0x102, sample.replicas) {
		t.Fatal("lost original horizon")
	}
	for _, drift := range []func(*renewalProof){
		func(p *renewalProof) { p.unavailable = "borealis-postgres-3" }, func(p *renewalProof) { p.owner.Generation++ }, func(p *renewalProof) { p.fence.Epoch += 2 }, func(p *renewalProof) { p.lineup.primary.timeline++ }, func(p *renewalProof) { p.addresses[1] = "10.10.0.1" }, func(p *renewalProof) { p.stamp = "" }, func(p *renewalProof) { p.policy = "" }} {
		x := proof
		drift(&x)
		if covered(x, time.Now(), next, 0x200, sample.replicas) {
			t.Fatal("proof survived drift")
		}
	}
	if covered(proof, future, next, 0x102, sample.replicas) {
		t.Fatal("expired proof")
	}
}

func TestColdPairServiceRoutes(t *testing.T) {
	exercisePlacementObjects(t, []string{"all"}, func(t *testing.T, _ string, p initialControllerPlan, _ initialRead, objects map[string]map[string]any, _ map[string]protectedLaunchTarget) {
		const path = "/apis/discovery.k8s.io/v1/namespaces/borealis/endpointslices"
		nodes := []string{"first", "second", "third"}
		pods := engineRoles{}
		var last map[string]any
		for _, raw := range anySlice(objects[path]["items"]) {
			obj := raw.(map[string]any)
			role := nestedMap(nestedMap(obj, "metadata"), "labels")["kubernetes.io/service-name"].(string)
			ep := anySlice(obj["endpoints"])[0].(map[string]any)
			items := []any{}
			for i, node := range nodes {
				if pods[node] == nil {
					pods[node] = map[string]map[string]any{}
				}
				ip := fmt.Sprintf("10.22.%d.%d", len(items), len(pods[node])+1)
				meta := map[string]any{"name": fmt.Sprintf("%s-%d", role, i), "uid": newClusterUUID(), "namespace": "borealis", "kind": "Pod"}
				pods[node][role] = map[string]any{"metadata": meta, "status": map[string]any{"podIP": ip}}
				last = map[string]any{"addresses": []any{ip}, "targetRef": copyMap(meta), "conditions": ep["conditions"], "nodeName": node}
				items = append(items, last)
			}
			obj["endpoints"] = items
		}
		get := func(q string) (map[string]any, error) { return objects[strings.SplitN(q, "?", 2)[0]], nil }
		if ok, err := p.setupFleetRoutes(get, pods, ""); !ok || err != nil {
			t.Fatal("complete routes", err)
		}
		if ok, _ := p.setupFleetRoutes(get, pods, nodes[2]); ok {
			t.Fatal("unavailable member still routed")
		}
		for _, raw := range anySlice(objects[path]["items"]) {
			endpoints := anySlice(raw.(map[string]any)["endpoints"])
			endpoints[2].(map[string]any)["conditions"] = map[string]any{"ready": false, "serving": false, "terminating": false}
		}
		if ok, _ := p.setupFleetRoutes(get, pods, nodes[2]); !ok {
			t.Fatal("both live endpoints verified while unavailable member excluded")
		}
		if ok, _ := p.setupFleetRoutes(get, pods, ""); ok {
			t.Fatal("unavailable endpoint during admission")
		}
		for _, raw := range anySlice(objects[path]["items"]) {
			endpoints := anySlice(raw.(map[string]any)["endpoints"])
			endpoints[2].(map[string]any)["conditions"] = endpoints[1].(map[string]any)["conditions"]
		}
		last["nodeName"] = nodes[0]
		if ok, _ := p.setupFleetRoutes(get, pods, ""); ok {
			t.Fatal("duplicate node")
		}
		last["nodeName"] = nodes[2]
		last["targetRef"].(map[string]any)["uid"] = newClusterUUID()
		if ok, _ := p.setupFleetRoutes(get, pods, ""); ok {
			t.Fatal("foreign peer endpoint")
		}
	})
}

func TestColdPairRecoverySource(t *testing.T) {
	ctx := context.Background()
	op, objects, point, _ := recoveryFixture(t)
	reads := 0
	b := coldRuntime{k: &kubernetesAPIClient{baseURL: "https://kube.test", httpClient: &http.Client{Transport: bootstrapRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet {
			t.Fatal("recheck attempted mutation")
		}
		reads++
		obj, ok := objects[req.URL.RequestURI()]
		status := http.StatusOK
		if !ok {
			status = http.StatusNotFound
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(expansionWire(obj)))}, nil
	})}}}
	op.Kind, op.State, op.CurrentStep = "ssh_onboarding", "running", "apply_membership"
	runner := kubernetesClusterStepRunner{kube: b.k, namespace: "borealis"}
	backup := objects[recoveryBackups+clusterActionJobName(op.ID, "attempt:1:snapshot")]
	request := sha256HexText("pair request")
	clusterSSHStorageMap(backup, "metadata")["annotations"] = map[string]any{pairSnapshotAnnotation: request}
	receipt, err := runner.proveRecoveryPoint(ctx, op, backup, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	op.Payload[snapshotReceiptKey] = receipt
	b.a.Member.NodeID = newClusterUUID()
	b.a.Origin.System = 42
	b.a.Origin.Database = receipt["cluster_uid"].(string)
	d := firstDatabase{SystemID: 42, NodeID: b.a.Member.NodeID, ClusterUID: b.a.Origin.Database, ClaimUID: receipt["claim_uid"].(string), PVUID: receipt["pv_uid"].(string), VolumeUID: receipt["volume_uid"].(string)}
	d.VolumeHandle = "pvc-" + d.ClaimUID
	b.a.Storage = d
	if err := b.checkPairBacking(ctx, op, request); err != nil {
		t.Fatal(err)
	}
	before := reads
	for _, change := range []func(*firstDatabase){
		func(s *firstDatabase) { s.ClusterUID = newClusterUUID() },
		func(s *firstDatabase) { s.ClaimUID = newClusterUUID(); s.VolumeHandle = "pvc-" + s.ClaimUID },
		func(s *firstDatabase) { s.PVUID = newClusterUUID() },
		func(s *firstDatabase) { s.VolumeUID = newClusterUUID() },
		func(s *firstDatabase) { s.SystemID++ },
		func(s *firstDatabase) { s.NodeID = newClusterUUID() },
	} {
		b.a.Storage = d
		change(&b.a.Storage)
		if b.checkPairBacking(ctx, op, request) == nil || reads != before {
			t.Fatal("foreign source reached backing read")
		}
	}
	b.a.Storage = d
	for _, step := range []string{"preflight", "pre_change_snapshot"} {
		op.CurrentStep = step
		if b.checkPairBacking(ctx, op, request) == nil || reads != before {
			t.Fatal("phase substituted for proof")
		}
	}
	op.CurrentStep = "verify_quorum"
	receipt["attempt"] = 1.5
	if b.checkPairBacking(ctx, op, request) == nil || reads != before {
		t.Fatal("coerced attempt")
	}
	receipt["attempt"] = op.Attempt
	delete(objects, recoveryLonghorn+"snapshots/"+point)
	if b.checkPairBacking(ctx, op, request) == nil || reads == before {
		t.Fatal("stale receipt survived loss of backing")
	}
}

func TestColdAdmittedVoterIdentity(t *testing.T) {
	e := topologyFixture(3, time.Now())
	e.KubeSystemUID = newClusterUUID()
	e.SourceVoter = e.Voters[0]
	e.joined.ID, e.joined.Name, e.joined.Admission = e.Voters[1].ID, e.Voters[1].Name, newClusterUUID()
	e.State.Config = map[string]any{"current_admission_operation_id": e.joined.Admission}
	b := coldRuntime{a: initialAuthority{Member: e.Enrolled[0], Deployment: newClusterUUID(), Namespace: e.KubeSystemUID}}
	p := e.Enrolled[1]
	b.controller.member = topologyMember{NodeID: p.NodeID, Name: p.Name, Address: p.Address}
	b.controller.deploymentUID = newClusterUUID()
	e.Nodes = e.Nodes[1:]
	if m, name, ok := b.voterIdentity(&e); !ok || m != p || name != e.joined.Name {
		t.Fatal("nonfounder could not prove own voter")
	}
	for _, change := range []func(*topologyEvidence){
		func(x *topologyEvidence) { x.joined.ID++ },
		func(x *topologyEvidence) { x.joined.Admission = newClusterUUID() },
		func(x *topologyEvidence) { x.Operation.ID = newClusterUUID() },
		func(x *topologyEvidence) { x.KubeSystemUID = newClusterUUID() },
		func(x *topologyEvidence) { x.Nodes = x.Nodes[1:] },
		func(x *topologyEvidence) { x.Voters = x.Voters[1:] },
		func(x *topologyEvidence) { x.SourceVoter.ID++ },
	} {
		s := e
		change(&s)
		if _, _, ok := b.voterIdentity(&s); ok {
			t.Fatal("unbound surviving voter")
		}
	}
	b.controller.deploymentUID = b.a.Deployment
	if _, _, ok := b.voterIdentity(&e); ok {
		t.Fatal("founder Deployment reused")
	}
}

// Keep the real lease and sample checks connected. The SQL executor returns
// a synthetic affected-row count. The two Kubernetes objects are fixtures.
func exerciseSettledRenewal(t *testing.T, s *expansionTrial, r runtimeFixture, primary coldPrimary, m expansionMutation, policy string) {
	open := expansionMutation{Target: clusterSSHStorageIdentity{"borealis", trialCR, "cr-2"}, Owner: m.Owner, From: s.origin, Action: "open quorum", Before: "prepared"}
	if !s.deliver(t, r.o.cluster, open.patch(false)) {
		t.Fatal("open fixture")
	}
	r.sql.policy, r.sql.receipt = policy, expansionWire(open.closure())
	r.e.Database.ReadyNodes = r.e.Database.ReadyNodes[:2]
	r.e.Database.Timeline = primary.primary.timeline
	r.senders = r.senders[:1]
	w := expansionWriter{origin: s.origin, proof: s.p}
	w.readPolicyWAL(r.o)
	proof := renewalProof{owner: r.e.CurrentOwner, unavailable: primary.unavailable, lineup: primary.lineup(), addresses: primary.addresses, policy: policy, fence: s.origin.transition(m.Owner.ID, true), stamp: expansionWire(m)}
	var store atomic.Pointer[renewalCanary]
	first := time.Now().Add(10 * time.Second).Truncate(time.Second)
	end := first
	next := func(flush, replay uint64, submit bool) time.Time {
		t.Helper()
		now := time.Now()
		read := &renewalCanary{renewalProof: proof, drain: open.closure(), record: &store, until: end}
		primary.replicas[0].replay = flush
		sender := &r.senders[0]
		sender.sent.String = fmt.Sprintf("0/%X", flush)
		sender.written, sender.flush = sender.sent, sender.sent
		sender.replay.String = fmt.Sprintf("0/%X", replay)
		if !primary.bindReplay(w, r.o, policy, r.senders) {
			t.Fatal("unbound replay")
		}
		until := read.replayedUntil(now, flush, primary.replicas)
		if submit {
			route := controllerLeaseRoute{origin: s.origin, address: proof.addresses[0], timeline: 1, until: end, predecessor: proof.owner, expires: end.Unix(), canary: read}
			if yes, err := route.acquire(context.Background(), &testRenewal{}, proof.owner.Holder); !yes || err != nil {
				t.Fatal("lease", err)
			}
			end = end.Add(time.Second)
			return until
		}
		r.e.renewal, r.e.ObservedAt, r.e.LeaseUntil = read, now, end
		r.sql.updated, r.sql.expires, r.sql.now = now.Unix(), end.Unix(), now
		r.o.gate = primary.expansionGate
		r.o.gate.until, r.e.ValidUntil = end, end
		r.o.gate.canary = expansionLineup{}
		if !until.IsZero() {
			r.e.ValidUntil = until
			r.o.gate.canary, r.o.gate.canaryFence = proof.lineup, proof.fence
		}
		sample, ok := r.sample(w)
		if ok == until.IsZero() {
			t.Fatal("grant disagrees with replay", ok, until)
		}
		if ok {
			if _, err := sample.verifiedGrant(s.origin, false); err != nil || sample.until.After(until) {
				t.Fatal("unbounded runtime grant", err)
			}
			// The final locked read may still cover the expansion marker
			// while losing the newer post-acknowledgement replay point.
			saved := sender.replay
			sender.replay.String = "0/F0"
			if _, accepted := r.sample(w); accepted {
				t.Error("grant survived regression to the historical WAL marker")
			}
			sender.replay = saved
		}
		return until
	}
	if !next(256, 255, true).IsZero() || !next(257, 256, false).IsZero() {
		t.Fatal("premature canary")
	}
	// A lease-only read can see proof A, then acknowledge B before the
	// first full serving read. The survivor is always one sample behind.
	if !next(258, 257, true).Equal(first) || !next(259, 258, false).Equal(first) {
		t.Fatal("discarded or extended first proof")
	}
	if !next(260, 259, true).Equal(first.Add(time.Second)) || !next(261, 260, false).Equal(first.Add(time.Second)) {
		t.Fatal("failed to advance to second proof")
	}
	if !next(262, 256, false).IsZero() {
		t.Fatal("regressed replay")
	}
	primary.replicas[1].replay = 259 // covers only the retained horizon
	for _, at := range []time.Time{first.Add(time.Second), end} {
		q := &renewalCanary{renewalProof: proof, drain: open.closure(), record: &store, until: end}
		if !q.replayedUntil(at, 263, primary.replicas).IsZero() {
			t.Fatal("expired fallback")
		}
	}
	proof.owner.Generation++
	if !next(264, 264, false).IsZero() {
		t.Fatal("stale owner")
	}
}

// An ordinary controller restart can remove every process's grant before
// the fleet passes its probes. Exercise the real authenticated broker and
// placement readback with synthetic topology and Kubernetes observations.
func exercisePairedPassiveRestart(t *testing.T, db *sql.DB, a initialAuthority, owner operationOwner) {
	secret := strings.Repeat("isolated", 8)
	t.Setenv("BOREALIS_OPERATOR_SECRET", secret)
	seal, err := clusterSSHSourceBrokerCipher(secret, "request")
	if err != nil {
		t.Fatal(err)
	}
	open, err := clusterSSHSourceBrokerCipher(secret, "response")
	if err != nil {
		t.Fatal(err)
	}
	exercisePlacementObjects(t, []string{"all"}, func(t *testing.T, _ string, plan initialControllerPlan, _ initialRead, objects map[string]map[string]any, roles map[string]protectedLaunchTarget) {
		k := &kubernetesAPIClient{baseURL: "https://kube.test", httpClient: &http.Client{Transport: bootstrapRoundTripper(func(r *http.Request) (*http.Response, error) {
			data := objects[r.URL.Path]
			if r.Method != http.MethodGet || data == nil {
				t.Fatal("unexpected read", r.URL.Path)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(expansionWire(data)))}, nil
		})}}
		for _, ready := range []int{3, 2} {
			s := newExpansionTrial()
			s.origin = a.Origin
			s.g.owner.Generation, s.g.owner.Holder = owner.Generation, owner.Holder
			s.p.system, s.p.timeline = a.Origin.System, 1
			s.testedReplicas()
			s.g.sql = s.origin.transition(s.p.operation.ID, false)
			f := runtimeFixtureFor(s, 3, ready)
			e := f.e
			e.WorkloadsReady, e.EdgeReady, e.KeysVerified, e.Unlocked = false, false, false, false
			e.State.Config = map[string]any{"current_admission_operation_id": s.p.operation.ID}
			e.Enrolled[0] = plan.member
			e.Nodes[0] = clusterSSHSourceMember{NodeID: plan.member.NodeID, NodeUID: plan.member.UID, Name: plan.member.Name, Address: plan.member.Address, MachineID: plan.member.MachineID}
			e.Voters[0].Name, e.Voters[0].ID, e.Voters[0].Address = plan.member.Name+"-abcdef01", plan.member.VoterID, plan.member.Address
			e.Nodes = e.Nodes[:ready]
			w := &expansionWriter{origin: s.origin, runtime: new(expansionRuntime)}
			w.runtime.revoke()
			plan.origin = s.origin
			host := protectedFirstBootHost{controller: plan, launchState: new(initialLaunchState)}
			host.custody.Intent.Seed = e.Seed
			wg := a.WireGuard
			host.launchState.completed.Store(&wg)
			runner := &kubernetesClusterStepRunner{kube: k, protected: w, namespace: "borealis", controllerHolder: owner.Holder}
			startup := &initialControllerStartup{holder: owner.Holder, pendingDB: db, launch: host.launch, apiStatus: &coldAPIStatus{node: plan.member.Name},
				resume: func(context.Context) (topologyEvidence, error) { return e, nil }}
			c := &clusterController{holder: owner.Holder, startup: startup, runner: runner}
			probe := func(role, report string, want bool) {
				t.Helper()
				target := roles[role]
				q := protectedObservationRequest{Target: target, Role: role, Challenge: newClusterUUID(), Installation: e.State.ClusterID, Revision: e.ServingSHA, Expires: time.Now().Add(2 * time.Second).UnixMilli(), KeyReported: report != "" && report != "missing report"}
				if report != "" && report != "locked" {
					q.Wire = wg
				}
				raw, err := sealInternalObservation(seal, protectedControllerPath, q)
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest("POST", protectedControllerPath, bytes.NewReader(raw))
				req.Header.Set("Content-Type", "application/octet-stream")
				if report != "foreign address" {
					req.RemoteAddr = nestedMap(objects["/api/v1/namespaces/borealis/pods/"+target.PodName], "status")["podIP"].(string) + ":1234"
				}
				rw := httptest.NewRecorder()
				c.serveProtectedObservation(rw, req)
				if !want {
					if rw.Code != 503 {
						t.Fatal("invalid probe", role, rw.Code)
					}
					return
				}
				var reply protectedObservation
				if rw.Code != 200 || openInternalObservation(open, protectedControllerPath, rw.Body.Bytes(), &reply) != nil || reply.Request != q || !reply.Launch.Resume || reply.Launch.Setup || reply.Owner != (operationOwner{}) || reply.Size != 0 || reply.adopt(w, w.runtime.latest.Load(), time.Now()) == nil {
					t.Fatal("missing or operational probe", ready, role, rw.Code)
				}
				if _, err := w.observedGrant(true); err == nil {
					t.Fatal("probe issued a grant")
				}
			}
			var record atomic.Pointer[renewalCanary]
			now := time.Now()
			end := now.Add(4 * time.Second)
			proof := e.renewal.renewalProof
			proof.stamp = "observed-policy"
			prev := &renewalCanary{renewalProof: proof, drain: s.g.sql, record: &record, until: end}
			route := controllerLeaseRoute{origin: s.origin, address: proof.addresses[0], timeline: proof.lineup.primary.timeline, until: end, predecessor: proof.owner, expires: end.Unix(), canary: prev}
			if ok, err := route.acquire(context.Background(), &testRenewal{}, c.holder); !ok || err != nil {
				t.Fatal("renewal", err)
			}
			read := func(replay uint64) {
				e.LeaseUntil = end.Add(time.Second)
				e.ObservedAt, e.ValidUntil = time.Now(), e.LeaseUntil
				e.renewal = &renewalCanary{renewalProof: proof, drain: s.g.sql, record: &record, until: e.LeaseUntil}
				primary := coldPrimary{admission: s.p.operation.ID, expansionGate: f.o.gate}
				for i := 1; i < ready; i++ {
					primary.replicas[i].replay = replay
				}
				primary.bindRenewal(&e, f.o.cluster, 256)
			}
			read(255)
			probe("job-scheduler", "", false)
			read(256)
			probe("job-scheduler", "", true)
			probe("borealis-operator", "", true)
			probe("api-backend", "unlocked", true)
			probe("api-backend", "", false)
			probe("api-backend", "foreign address", false)
			probe("api-backend", "locked", false)
			probe("api-backend", "missing report", false)
			valid := e
			for _, change := range []func(){
				func() { e.Nodes = e.Nodes[1:] },
				func() { e.LeaseUntil = e.LeaseUntil.Add(time.Second) },
				func() { e.ValidUntil = e.LeaseUntil },
				func() { e.CurrentOwner.Generation++ },
				func() { e.LeaseUntil = time.Now() },
				func() { e.Quorum = false },
				func() { e.Database.Synchronous = false },
				func() { e.Database.ReadyNodes = e.Database.ReadyNodes[:1] },
				func() { e.State.Config = nil },
				func() { e.State.ActiveOperation = newClusterUUID() },
			} {
				change()
				probe("job-scheduler", "", false)
				e = valid
			}
			spec := clusterSSHStorageMap(f.o.cluster, "spec")
			spec["clusterVIP"] = "10.99.0.1"
			read(256)
			probe("job-scheduler", "", false)
			spec["clusterVIP"] = e.State.EdgeVIP
			read(256)
			probe("job-scheduler", "", true)
			e.renewal.replayedUntil(time.Now(), 0, [3]expansionReplica{})
			if e.renewal.probeReady {
				t.Fatal("stale replay evidence retained")
			}
			read(256)
			record.Store(&renewalCanary{})
			probe("job-scheduler", "", false)
		}
	})
}
