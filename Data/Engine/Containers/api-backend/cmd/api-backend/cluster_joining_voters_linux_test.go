package main

import (
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Use the exact approved backup and both real fenced worker claims.
// Kubernetes objects and the supervisor response are isolated fixtures.
func checkJoiningVoters(t *testing.T, f sshPreparationAuthorityFixture, origin expansionFence, e topologyEvidence, work clusterSSHPreparationWork) {
	t.Helper()
	db, ctx := f.c.store.db, f.ctx
	a := clusterSSHPreparationAuthority{Cohort: work.Proof.Cohort, Source: work.Proof.Source, K3sVersion: clusterbootstrap.K3sPins().Version}
	m := e.Enrolled[0]
	source := clusterbootstrap.K3sEtcdMember{ID: m.VoterID, Name: m.Name + "-12345678", Address: m.Address}
	h := coldRuntime{a: initialAuthority{Origin: origin, Namespace: e.KubeSystemUID, Member: m, VoterName: source.Name, Storage: e.Database.initial}, db: db, controller: initialControllerPlan{member: m}}
	e.Operation, e.SourceVoter, e.Voters = f.op, source, []clusterbootstrap.K3sEtcdMember{source}
	e.KeysVerified, e.RecoveryVerified = true, true // neither can elevate a pending roster
	uids := map[string]string{}
	var onNodes func()
	h.k = &kubernetesAPIClient{baseURL: "https://kube.test", httpClient: &http.Client{Transport: bootstrapRoundTripper(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || db.Stats().InUse != 0 {
			t.Fatal("mutation or retained connection")
		}
		if r.URL.Path == "/api/v1/nodes" && onNodes != nil {
			onNodes()
			onNodes = nil
		}
		obj := sshMembershipNativeFixture(a, uids, r.URL.Path)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(expansionWire(obj)))}, nil
	})}}
	read := func() *joiningVoters {
		t.Helper()
		e.joining = nil
		if err := h.joiningVoters(ctx, &e, work.Payload); err != nil || e.joining == nil || len(e.joining.nodes) != len(uids)+1 {
			t.Fatal("current preparation", len(uids), err)
		}
		p := e.joining
		v := coldVoter{}
		for i, item := range p.nodes {
			peer := clusterbootstrap.K3sEtcdMember{ID: ^uint64(i), Name: item.MemberName, Address: item.Node.Address}
			if item.MemberName == source.Name {
				peer = source
			}
			v.roster = append(v.roster, peer)
		}
		e.Voters = v.roster
		if got := projectTopology(e, time.Now()); got.CanResume || got.RuntimeCandidate || got.Eligible || got.Phase != topologyTransition || got.Votes != len(p.nodes) {
			t.Fatal("pending roster escaped lease path", got)
		}
		return e.joining
	}
	check := func(p *joiningVoters, want bool, drift string) {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		actual := fixtureControllerLease{tx: tx, joiningVoters: len(p.nodes)}
		route, ok := controllerRoute(e, []expansionMember{{m.NodeID, "borealis-postgres-1", "10.42.0.3"}}, origin, time.Now())
		if !ok || route.joining != p {
			t.Fatal("joining lease did not reach protected route")
		}
		if err = tx.QueryRowContext(ctx, "SELECT current_database(),current_user,host(inet_server_addr()),timeline_id FROM pg_catalog.pg_control_checkpoint()").Scan(&actual.database, &actual.role, &route.address, &route.timeline); err != nil {
			t.Fatal(err)
		}
		if drift != "" {
			if _, err = tx.ExecContext(ctx, drift, f.op.ID); err != nil {
				t.Fatal(err)
			}
		}
		if ok, err := route.acquire(ctx, actual, f.c.holder); err != nil || ok != want {
			t.Fatalf("tenure for %d voters, want %v got %v: %v", len(p.nodes), want, ok, err)
		}
	}
	p := read()
	check(p, true, "") // The original voter can retain the lease before allocation.
	check(p, false, `UPDATE engine.cluster_operations SET current_step='other' WHERE id=$1`)
	first, second := work.Claims[0].Lease.TargetID, work.Claims[1].Lease.TargetID
	uids[first] = newClusterUUID()
	// An allocation committed during the Node read cannot authorize that
	// observation. Only a fresh sample can cover the joining voter.
	onNodes = func() {
		if err := f.c.store.openSSHPreparationAllocation(ctx, work.Claims); err != nil {
			t.Fatal(err)
		}
	}
	e.joining = nil
	if err := h.joiningVoters(ctx, &e, work.Payload); !errors.Is(err, errBootstrapPassive) || e.joining != nil || onNodes != nil {
		t.Fatal("accepted observation begun before worker allocation", err)
	}
	p = read()
	check(p, true, "")
	p.allocation++
	check(p, false, "") // Another event cannot certify this observation.
	p.allocation--
	check(p, false, `UPDATE engine.cluster_operations SET payload_json=payload_json||' ' WHERE id=$1`)
	check(p, false, `UPDATE engine.cluster_onboarding_targets SET lease_generation=lease_generation+1 WHERE operation_id=$1`)
	for _, n := range []int{2, 3} {
		if n == 3 {
			uids[second] = newClusterUUID()
			p = read()
			check(p, true, "")
		}
		obj := sshMembershipNativeFixture(a, uids, "/api/v1/nodes")
		list, ok := clusterSSHTypedListItems(obj, "v1", "Node", 4)
		if !ok {
			t.Fatal("node list")
		}
		for _, o := range list {
			status := clusterSSHStorageMap(o, "status")
			status["conditions"] = append(anySlice(status["conditions"]), map[string]any{"type": "EtcdIsVoter", "status": "True"})
		}
		v := coldVoter{boot: a.Source.Members[0].BootID}
		v.roster = e.Voters
		if !p.current(list, &v, source) || p.matches(v.roster[:n-1], source) {
			t.Fatal("intermediate roster", n)
		}
		changed := slices.Clone(v.roster)
		changed[1].ID = changed[0].ID
		if p.matches(changed, source) {
			t.Fatal("duplicate ID")
		}
		changed = slices.Clone(v.roster)
		changed[1].Learner = true
		if p.matches(changed, source) {
			t.Fatal("learner")
		}
		info := clusterSSHStorageMap(clusterSSHStorageMap(list[1], "status"), "nodeInfo")
		boot := info["bootID"]
		info["bootID"] = newClusterUUID()
		if p.current(list, &v, source) {
			t.Fatal("target boot changed")
		}
		info["bootID"] = boot
		clusterSSHStorageMap(clusterSSHStorageMap(list[1], "metadata"), "labels")["borealis.io/application-state"] = "active"
		if p.current(list, &v, source) {
			t.Fatal("target already serving")
		}
	}
	if err := f.c.store.recordSSHPreparationReadOnlyReturn(ctx, work.Claims[0].Lease); err != nil {
		t.Fatal(err)
	}
	check(p, false, "")
	e.Operation.Attempt++
	if h.joiningVoters(ctx, &e, work.Payload) == nil {
		t.Fatal("wrong attempt")
	}
	t.Log("verified sequential one, two and three voter observations and fenced lease SQL")
}
