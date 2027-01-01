package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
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
	apply := func() error {
		var s coldPrimary
		s.primary.member = "borealis-postgres-1"
		s.addresses[0] = "10.22.0.1"
		_, err := h.expandedPlacements(context.Background(), func(path string) (map[string]any, error) { return f.objects[path], nil }, db, a.Source.Members, &s)
		return err
	}
	if err := apply(); err != nil {
		t.Fatal("complete cohort", err)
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
	sent int
	lost bool
}

func (r *testRenewal) ExecContext(_ context.Context, stmt string, args ...any) (sql.Result, error) {
	if len(args) != 19 || !strings.Contains(stmt, "current_setting('synchronous_commit')='on'") || !strings.Contains(stmt, "current_setting('synchronous_standby_names')=$18") || !strings.Contains(stmt, "'expansion_drain'=$19") {
		return nil, errors.New("unbound lease")
	}
	r.sent++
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
	s.published = map[string]any{}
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
	before := time.Now()
	lease.lost = false
	if ok, err := route.acquire(ctx, lease, proof.owner.Holder); !ok || err != nil {
		t.Fatal(err)
	}
	post := slot.Load()
	next := future.Add(time.Minute)
	if post.covers(proof, before, next, 0xF0, sample.replicas) || post.covers(proof, time.Now(), future, 0xF0, sample.replicas) {
		t.Fatal("no acknowledged renewal readback")
	}
	if post.covers(proof, time.Now(), next, 0x101, sample.replicas) {
		t.Fatal("canary not replayed")
	}
	sample.replicas[2].replay = 0x101
	if !post.covers(proof, time.Now(), next, 0x102, sample.replicas) {
		t.Fatal("lost original horizon")
	}
	for _, drift := range []func(*renewalProof){
		func(p *renewalProof) { p.owner.Generation++ }, func(p *renewalProof) { p.fence.Epoch += 2 }, func(p *renewalProof) { p.lineup.primary.timeline++ }, func(p *renewalProof) { p.addresses[1] = "10.10.0.1" }, func(p *renewalProof) { p.stamp = "" }, func(p *renewalProof) { p.policy = "" }} {
		x := proof
		drift(&x)
		if post.covers(x, time.Now(), next, 0x200, sample.replicas) {
			t.Fatal("proof survived drift")
		}
	}
	if post.covers(proof, future, next, 0x102, sample.replicas) {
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
		if ok, err := p.setupFleetRoutes(get, pods); !ok || err != nil {
			t.Fatal("complete routes", err)
		}
		last["nodeName"] = nodes[0]
		if ok, _ := p.setupFleetRoutes(get, pods); ok {
			t.Fatal("duplicate node")
		}
		last["nodeName"] = nodes[2]
		last["targetRef"].(map[string]any)["uid"] = newClusterUUID()
		if ok, _ := p.setupFleetRoutes(get, pods); ok {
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
	if err := b.checkRecovery(ctx, op); err != nil {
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
		if b.checkRecovery(ctx, op) == nil || reads != before {
			t.Fatal("foreign source reached backing read")
		}
	}
	b.a.Storage = d
	for _, step := range []string{"preflight", "pre_change_snapshot"} {
		op.CurrentStep = step
		if b.checkRecovery(ctx, op) == nil || reads != before {
			t.Fatal("phase substituted for proof")
		}
	}
	op.CurrentStep = "verify_quorum"
	receipt["attempt"] = 1.5
	if b.checkRecovery(ctx, op) == nil || reads != before {
		t.Fatal("coerced attempt")
	}
	receipt["attempt"] = op.Attempt
	delete(objects, recoveryLonghorn+"snapshots/"+point)
	if b.checkRecovery(ctx, op) == nil || reads == before {
		t.Fatal("stale receipt survived loss of backing")
	}
}
