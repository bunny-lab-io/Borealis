//go:build borealis_c2

package clusterbootstrap

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestInitialAuthorityAudience(t *testing.T) {
	const (
		job = "10000000-0000-4000-8000-000000000001"
		pod = "10000000-0000-4000-8000-000000000002"
	)
	now := time.Now()
	q := InitialRequest{Action: ClaimInitial, Node: "engine-1", Nonce: "10000000-0000-4000-8000-000000000003",
		ControllerPod: "10000000-0000-4000-8000-000000000004", Deployment: "10000000-0000-4000-8000-000000000005",
		Holder: "borealis-cluster-controller-engine-1-ffbdbb-8tzd2", Binding: "sha256:" + strings.Repeat("b", 64), Container: strings.Repeat("a", 64), Expires: now.Add(15 * time.Second).UnixMilli()}
	who := InitialCaller{Job: job, Pod: pod}
	calls, closed := 0, 0
	m := InitialManager{Node: q.Node, Peer: func(ctx context.Context, w InitialCaller) (string, func(context.Context) error, func(), error) {
		return strings.Repeat("f", 64), func(call context.Context) error { return call.Err() }, func() { closed++ }, nil
	}, Control: func(ctx context.Context, r InitialRequest, w InitialCaller, id string, check func(context.Context) error) (InitialAnswer, error) {
		calls++
		if r != q || w != who || id != strings.Repeat("f", 64) {
			return InitialAnswer{}, ErrSessionAuthority
		}
		return InitialAnswer{Caller: w, Challenge: r.Challenge(), Stage: ClaimedInitial, Receipt: "sha256:" + strings.Repeat("c", 64)}, check(ctx)
	}}
	raw := initialWireRequest(q, who)
	ctx := context.Background()
	a, err := m.Accept(ctx, raw)
	if err != nil || a.Stage != ClaimedInitial || calls != 1 || closed != 1 {
		t.Fatal("bound request", err)
	}
	for _, mutate := range []func(*InitialRequest, *InitialCaller){
		func(q *InitialRequest, _ *InitialCaller) { q.Expires = now.UnixMilli() },
		func(q *InitialRequest, _ *InitialCaller) { q.Expires = now.Add(time.Minute).UnixMilli() },
		func(q *InitialRequest, _ *InitialCaller) { q.Action = "execute" },
		func(q *InitialRequest, _ *InitialCaller) { q.Node = "another" },
		func(q *InitialRequest, _ *InitialCaller) { q.Container = "" },
		func(q *InitialRequest, w *InitialCaller) { w.Pod = q.ControllerPod },
		func(q *InitialRequest, w *InitialCaller) { w.Job = q.Nonce },
		func(q *InitialRequest, w *InitialCaller) { w.Job = q.Deployment },
		func(_ *InitialRequest, w *InitialCaller) { w.Pod = w.Job },
	} {
		r, w := q, who
		mutate(&r, &w)
		if _, err := m.Accept(ctx, initialWireRequest(r, w)); err == nil || calls != 1 {
			t.Fatal("bad request reached authority")
		}
	}
	if _, err := m.Accept(ctx, append(raw, ' ')); err == nil || calls != 1 {
		t.Fatal("non-canonical request accepted")
	}
	reply, _ := json.Marshal(a)
	if _, err := ParseInitialAnswer(reply, q, who); err != nil {
		t.Fatal(err)
	}
	wait := a
	wait.AwaitingUnlock = true
	wait.Setup = map[string]string{"api-backend": "10000000-0000-4000-8000-000000000006"}
	if wait.valid(q, who) {
		t.Fatal("claim carried a setup wait")
	}
	complete := q
	complete.Action = CompleteInitial
	wait.Challenge = complete.Challenge()
	if !wait.valid(complete, who) {
		t.Fatal("restricted API unavailable during wait")
	}
	wait.Stage = FinalizingInitial
	if !wait.valid(complete, who) {
		t.Fatal("interrupted completion denied a restricted restart")
	}
	observe := q
	observe.Action = ObserveInitial
	read := a
	read.Challenge, read.Stage = observe.Challenge(), ReadyInitial
	if read.valid(observe, who) {
		t.Fatal("passive response reported SQL completion")
	}
	read.Stage = FinalizingInitial
	if !read.valid(observe, who) {
		t.Fatal("passive finalizing response rejected")
	}
	complete.APIWitness = "sha256:" + strings.Repeat("d", 64)
	observe.APIWitness = complete.APIWitness
	if !complete.Valid(now) || observe.Valid(now) || wait.valid(complete, who) {
		t.Fatal("unlock observation audience not bound")
	}
	complete.APIWitness = ""
	wait.Setup["job-scheduler"] = "10000000-0000-4000-8000-000000000007"
	if wait.valid(complete, who) {
		t.Fatal("protected work during setup wait")
	}
	for _, edit := range []func(*InitialRequest){
		func(r *InitialRequest) { r.Container = strings.Repeat("e", 64) },
		func(r *InitialRequest) { r.Action = CompleteInitial },
		func(r *InitialRequest) { r.Binding = "sha256:" + strings.Repeat("9", 64) },
		func(r *InitialRequest) { r.Holder += "-replacement" },
	} {
		r := q
		edit(&r)
		if _, err := ParseInitialAnswer(reply, r, who); err == nil {
			t.Fatal("answer replayed for changed audience or request")
		}
	}
}
