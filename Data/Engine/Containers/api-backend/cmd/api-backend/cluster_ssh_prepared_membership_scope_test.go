package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A rejected membership proof cancels the other observers. A truncated
// transport before a complete POST cannot create a fixture Job. Malformed
// complete requests are still errors, including after cancellation.
func membershipFixtureJob(r *http.Request) (map[string]any, error) {
	raw, err := io.ReadAll(r.Body)
	// A canceled TLS upload can report either a premature EOF or a
	// wrapped closed connection. Require independent proof of truncation.
	if r.Context().Err() == context.Canceled && r.ContentLength > int64(len(raw)) &&
		(errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed)) {
		return nil, context.Canceled
	}
	if err != nil {
		return nil, fmt.Errorf("reading job: %v", err)
	}
	var job map[string]any
	if err = json.Unmarshal(raw, &job); err != nil {
		return nil, err
	}
	if job == nil {
		return nil, errors.New("missing job")
	}
	return job, nil
}

func TestMembershipFixtureCanceledUpload(t *testing.T) {
	closed := &net.OpError{Op: "read", Net: "tcp", Err: net.ErrClosed}
	for _, tc := range []struct {
		name, body                string
		cause                     error
		length                    int64
		cancel, accepted, aborted bool
	}{
		{"canceled partial", "{", io.ErrUnexpectedEOF, 2, true, false, true},
		{"truncated", "{", io.ErrUnexpectedEOF, 2, false, false, false},
		{"canceled short read", "{", closed, 2, true, false, true},
		{"still active", "{", closed, 2, false, false, false},
		{"full length", "{", closed, 1, true, false, false},
		{"unknown length", "{", closed, -1, true, false, false},
		{"unrelated failure", "{", io.ErrNoProgress, 2, true, false, false},
		{"malformed canceled", "{", nil, 1, true, false, false},
		{"complete before cancellation", "{}", nil, 2, true, true, false},
		{"ordinary", "{}", nil, 2, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancel {
				cancel()
			}
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", strings.NewReader(tc.body))
			req.ContentLength = tc.length
			if tc.cause != nil {
				req.Body = io.NopCloser(io.MultiReader(req.Body, membershipInterruptedBody{tc.cause}))
			}
			job, err := membershipFixtureJob(req)
			if (err == nil) != tc.accepted || (job != nil) != tc.accepted || (err == context.Canceled) != tc.aborted {
				t.Fatalf("unexpected job status: %v", err)
			}
		})
	}
}

type membershipInterruptedBody struct{ cause error }

func (b membershipInterruptedBody) Read([]byte) (int, error) { return 0, b.cause }

// Shared fixed HTTPS producer for pure and real-SQL scope tests. Each collection
// still executes the production six-Job collector and its native receipt parser.
type preparedMembershipScopeNative struct {
	runner     *kubernetesClusterStepRunner
	posts      atomic.Int32
	active     atomic.Int32
	closes     atomic.Int32
	phase      atomic.Int32
	before     func(context.Context) error
	closeHook  func(context.Context, int) error
	podPending func(int) bool
}

func newPreparedMembershipScopeNative(t *testing.T, a clusterSSHPreparationAuthority, authority clusterSSHPreparedAuthority, targets map[string]string, mode string) *preparedMembershipScopeNative {
	return newPreparedMembershipNativeForProof(t, a, authority, targets, mode, clusterbootstrap.MembershipLocalEtcdProofVersion)
}

func newPreparedMembershipNativeForProof(t *testing.T, a clusterSSHPreparationAuthority, authority clusterSSHPreparedAuthority, targets map[string]string, mode string, required uint8) *preparedMembershipScopeNative {
	t.Helper()
	n := &preparedMembershipScopeNative{}
	get := func(_ context.Context, path string, out any) error {
		raw, _ := json.Marshal(sshMembershipNativeFixture(a, targets, path))
		return json.Unmarshal(raw, out)
	}
	nodes, _, err := readClusterSSHPreparedMembershipNodes(context.Background(), get, authority)
	if err != nil {
		t.Fatal(err)
	}
	networks := map[string]clusterbootstrap.SourceNetwork{}
	for _, expected := range nodes {
		node := expected.Node
		networks[node.Hostname] = sshSourceNetworkFixture(clusterSSHSourceMember{NodeUID: node.NodeUID, Name: node.Hostname, Address: node.Address, MachineID: node.MachineID, BootID: node.BootID}, authority.version)
	}
	var mu sync.Mutex
	jobs := cohortMembershipTestJobs{}
	var firstJobs, firstPods [6]string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.before != nil && n.before(r.Context()) != nil {
			t.Error("SQL connection retained during native IO")
			w.WriteHeader(500)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodGet && (r.URL.Path == "/api/v1/namespaces/kube-system" || r.URL.Path == "/api/v1/nodes") {
			raw, _ := json.Marshal(sshMembershipNativeFixture(a, targets, r.URL.Path))
			if n.phase.Load() > 0 && mode == "Node drift" && r.URL.Path == "/api/v1/nodes" {
				raw = []byte(strings.ReplaceAll(string(raw), nodes[0].Node.NodeUID, "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"))
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(raw)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/apis/batch/v1/namespaces/borealis/jobs" {
			job, err := membershipFixtureJob(r)
			if err == context.Canceled {
				return
			}
			if err != nil {
				t.Errorf("invalid Job: %v", err)
				w.WriteHeader(500)
				return
			}
			post := int(n.posts.Add(1))
			slot := jobs.position(t, job, nodes)
			if slot == 0 {
				w.WriteHeader(500)
				return
			}
			position := slot - 1
			if post > 6 && (mode == "native read failure" || mode == "ignored input failure") {
				w.WriteHeader(502)
				return
			}
			jobUID := newClusterUUID()
			podUID := newClusterUUID()
			if post <= 6 {
				if firstJobs[position] != "" {
					t.Error("duplicate host proof")
				}
				firstJobs[position], firstPods[position] = jobUID, podUID
			} else {
				if mode == "Job replay" || mode == "network Job replay" && position%2 == 0 {
					jobUID = firstJobs[position]
				}
				if mode == "cross-kind Job replay" && position == 0 {
					jobUID = firstJobs[1]
				}
				if mode == "cross-kind Pod replay" && position == 0 {
					podUID = firstPods[1]
				}
				if mode == "Pod replay" || mode == "network Pod replay" && position%2 == 0 {
					podUID = firstPods[position]
				}
			}
			sourceActionMap(job, "metadata")["uid"] = jobUID
			jobs.record(job, podUID, 6*((post-1)/6)+slot)
			job["status"] = map[string]any{"succeeded": 1, "conditions": []any{map[string]any{"type": "Complete", "status": "True"}}}
			w.WriteHeader(201)
			_ = json.NewEncoder(w).Encode(job)
			return
		}
		job, podUID, post := jobs.lookup(r)
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/apis/batch/v1/namespaces/borealis/jobs/") && job != nil {
			_ = json.NewEncoder(w).Encode(job)
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/namespaces/borealis/pods" || job == nil {
			t.Error("unexpected native path")
			w.WriteHeader(500)
			return
		}
		if n.podPending != nil && n.podPending(post) {
			_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": "v1", "kind": "PodList", "items": []any{}, "metadata": map[string]any{}})
			return
		}
		spec := sourceActionMap(sourceActionMap(sourceActionMap(job, "spec"), "template"), "spec")
		network := networks[spec["nodeName"].(string)]
		if post > 6 && mode == "process drift" {
			network.Kubelet.StartTicks++
		}
		pod := sourceActionPod(t, job, network, podUID)
		if post%2 == 0 {
			container := anySlice(spec["containers"])[0].(map[string]any)
			request, err := clusterbootstrap.DecodeMembershipObservationRequest(clusterStringSlice(container["args"])[1])
			if err != nil || !request.RequireListenerProof || request.RequiredListenerProofVersion != required || request.Network != network {
				t.Error("scope lost current listener capability", err)
				w.WriteHeader(500)
				return
			}
			value := sshCohortMembershipResultFixture(request)
			if required == clusterbootstrap.MembershipQuorumProofVersion {
				value.ListenerProofVersion = required
				value.Quorum = &clusterbootstrap.MembershipQuorumRead{ClusterID: 100, MemberID: value.Membership.LocalID}
				if mode == "foreign etcd cluster" && post == 4 {
					value.Quorum.ClusterID++
				}
			}
			if post > 6 && mode == "member drift" {
				for i, member := range value.Membership.Members {
					if member.Address == a.Source.Members[0].Address {
						value.Membership.Members[i].ID--
						if value.Membership.LocalID == member.ID {
							value.Membership.LocalID--
						}
					}
				}
				if value.Quorum != nil {
					value.Quorum.MemberID = value.Membership.LocalID
				}
			}
			pod = sshCohortMembershipPod(t, job, request, value, podUID)
			if post > 6 && mode == "old capability" {
				stripCohortMembershipListenerProof(t, pod)
			}
			if mode == "listener-only producer" || mode == "final listener-only producer" && post > 6 {
				replaceCohortMembershipProof(t, pod, clusterbootstrap.MembershipListenerProofVersion, 0)
			}
			if mode == "listener-only receipt" || mode == "final listener-only receipt" && post > 6 {
				replaceCohortMembershipProof(t, pod, clusterbootstrap.MembershipLocalEtcdProofVersion, 2)
			}

		}
		w.Header().Set("X-Scope-Post", fmt.Sprint(post))
		_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": "v1", "kind": "PodList", "items": []any{pod}, "metadata": map[string]any{}})
	}))
	t.Cleanup(server.Close)
	client := server.Client()
	base := client.Transport
	transport := &cohortMembershipTransport{roundTrip: func(r *http.Request) (*http.Response, error) {
		response, err := base.RoundTrip(r)
		if response != nil && response.Body != nil {
			n.active.Add(1)
			post := 0
			_, _ = fmt.Sscan(response.Header.Get("X-Scope-Post"), &post)
			response.Body = &cohortMembershipBody{response.Body, func() error {
				defer n.active.Add(-1)
				n.closes.Add(1)
				if n.closeHook != nil {
					return n.closeHook(r.Context(), post)
				}
				return nil
			}}
		}
		return response, err
	}}
	client.Transport = transport
	n.runner = &kubernetesClusterStepRunner{kube: &kubernetesAPIClient{baseURL: server.URL, token: "synthetic-scope", httpClient: client}, namespace: "borealis", controllerHolder: a.Lease.ControllerHolder, actionImage: "registry.example/api@sha256:" + strings.Repeat("a", 64), jobPollInterval: time.Millisecond}
	t.Cleanup(func() {
		if n.active.Load() != 0 || transport.idleCalls.Load() != 0 {
			t.Error("scope escaped cleanup or closed shared transport", n.active.Load(), transport.idleCalls.Load())
		}
	})
	return n
}

func TestClusterSSHPreparedMembershipScope(t *testing.T) {
	for _, mode := range []string{"pair", "replacement", "explicit refresh", "consumer copy", "native read failure", "Node drift", "member drift", "process drift", "old capability", "listener-only producer", "listener-only receipt", "final listener-only producer", "final listener-only receipt", "Job replay", "Pod replay", "network Job replay", "network Pod replay", "cross-kind Job replay", "cross-kind Pod replay", "payload drift", "receipt alias", "source alias", "credential alias", "clock backwards", "controller drift", "image drift", "endpoint drift", "token drift", "consumer error", "ignored input failure", "ignored authority failure", "canceled caller", "final close error"} {
		t.Run(mode, func(t *testing.T) {
			a, authority, targets := sshMembershipAuthorityFixture(t, mode == "replacement")
			authority.payload, authority.baseline, authority.queue.ClusterID = `{"settled":"scope"}`, a.Baseline, a.Source.ClusterID
			authority.authorization.Targets = []clusterSSHPreparationAuthorizedTarget{{TargetID: a.Lease.TargetID, CredentialSHA256: strings.Repeat("a", 64)}}
			op := clusterControllerOperation{ID: a.Lease.OperationID, Kind: "ssh_onboarding", State: "running", CurrentStep: clusterSSHPreparationOperationStep, Attempt: a.Lease.OperationAttempt}
			n := newPreparedMembershipScopeNative(t, a, authority, targets, mode)
			var mu sync.Mutex
			read := func(ctx context.Context) (clusterSSHPreparedAuthority, int64, error) {
				mu.Lock()
				defer mu.Unlock()
				now := int64(100)
				// Mutate runner metadata inside the serialized authority read so
				// the regression tests drift without introducing a fixture race.
				if n.phase.Load() > 0 && mode == "controller drift" {
					n.runner.controllerHolder = "other"
				}
				if n.phase.Load() > 0 && mode == "endpoint drift" {
					n.runner.kube.baseURL += "/changed"
				}
				if n.phase.Load() > 0 && mode == "token drift" {
					n.runner.kube.token = "other"
				}
				if n.phase.Load() > 0 && mode == "image drift" {
					n.runner.actionImage = "registry.example/api@sha256:" + strings.Repeat("b", 64)
				}
				if n.phase.Load() > 0 && mode == "clock backwards" {
					now--
				}
				if ctx.Err() != nil {
					return clusterSSHPreparedAuthority{}, 0, ctx.Err()
				}
				return authority, now, nil
			}
			if mode == "final close error" {
				n.closeHook = func(_ context.Context, post int) error {
					if post == 12 {
						return errors.New("private cleanup error")
					}
					return nil
				}
			}
			var escaped clusterSSHPreparedMembershipChecks
			consumed := false
			consume := func(ctx context.Context, value clusterSSHPreparedCohortMembershipObservation, checks clusterSSHPreparedMembershipChecks) error {
				consumed = true
				escaped = checks
				if n.posts.Load() != 6 || len(value.Views) != 3 {
					t.Error("redundant initial collection or missing proof")
				}
				if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 60*time.Second {
					t.Error("scope deadline enlarged")
				}
				for _, view := range value.Views {
					if view.Observation.ListenerProofVersion != clusterbootstrap.MembershipLocalEtcdProofVersion {
						t.Error("consumer received weaker listener proof")
					}
				}
				n.phase.Store(1)
				mu.Lock()
				switch mode {
				case "payload drift", "ignored authority failure":
					authority.payload += "changed"
				case "receipt alias":
					authority.receipt.Targets[0].Prejoin.Receipt.Steps[0].InputSHA256 = strings.Repeat("f", 64)
				case "source alias":
					authority.proof.Source.Members[0].SSHFingerprint = "changed"
				case "credential alias":
					authority.authorization.Targets[0].CredentialSHA256 = strings.Repeat("b", 64)
				}
				mu.Unlock()
				if mode == "receipt alias" || mode == "source alias" || mode == "credential alias" {
					if checks.Authority(ctx) == nil {
						t.Error("nested authority alias accepted")
					}
					return errClusterConflict
				}
				if mode == "consumer copy" {
					value.Prepared.Nodes["foreign"] = clusterbootstrap.K3sJoinedNode{}
					value.Views[0].Observation.Membership.Members[0].ID++
					value.Views[0].Observation.Observer.NodeUID = "changed"
				}
				if mode == "consumer error" {
					return errors.New("private consumer error")
				}
				if mode == "controller drift" || mode == "image drift" || mode == "endpoint drift" || mode == "token drift" {
					return checks.Authority(ctx)
				}
				if mode == "ignored authority failure" {
					_ = checks.Authority(context.Background())
					mu.Lock()
					authority.payload = `{"settled":"scope"}`
					mu.Unlock()
					return nil
				}
				if mode == "ignored input failure" {
					if checks.Inputs(context.Background()) == nil {
						t.Error("failed native refresh accepted")
					}
					if checks.Authority(context.Background()) == nil {
						t.Error("failed refresh revived")
					}
					return nil
				}
				if mode == "canceled caller" {
					c, stop := context.WithCancel(context.Background())
					stop()
					_ = checks.Inputs(c)
					if checks.Authority(context.Background()) == nil {
						t.Error("failed scope revived")
					}
					return nil
				}
				if mode == "explicit refresh" || mode == "consumer copy" {
					return checks.Inputs(context.Background())
				}
				return nil
			}
			err := withClusterSSHPreparedMembershipScope(context.Background(), op, a.Lease.ControllerHolder, n.runner, read, consume)
			valid := mode == "pair" || mode == "replacement" || mode == "explicit refresh" || mode == "consumer copy"
			wantConsumed := mode != "listener-only producer" && mode != "listener-only receipt"
			if consumed != wantConsumed || (err == nil) != valid || err != nil && err != errClusterConflict {
				t.Fatal("wrong scoped result", err, consumed)
			}
			if !wantConsumed && (n.posts.Load() < 2 || n.posts.Load() > 6) {
				t.Fatal("old capability rejection missed initial membership producer", n.posts.Load())
			}
			if (mode == "final listener-only producer" || mode == "final listener-only receipt") && (n.posts.Load() < 8 || n.posts.Load() > 12) {
				t.Fatal("old capability rejection missed final membership producer", n.posts.Load())
			}

			if valid {
				want := int32(12)
				if mode == "explicit refresh" || mode == "consumer copy" {
					want = 18
				}
				if n.posts.Load() != want {
					t.Fatal("incorrect collection count", n.posts.Load(), want)
				}
			}
			before := n.posts.Load()
			if consumed && (escaped.Inputs(context.Background()) == nil || escaped.Authority(context.Background()) == nil || n.posts.Load() != before) {
				t.Fatal("escaped callbacks revived closed evidence")
			}
		})
	}
}

func TestClusterSSHPreparedMembershipScopeJoinsEscapedCheck(t *testing.T) {
	a, authority, targets := sshMembershipAuthorityFixture(t, false)
	authority.payload, authority.baseline, authority.queue.ClusterID = `{"settled":"scope"}`, a.Baseline, a.Source.ClusterID
	op := clusterControllerOperation{ID: a.Lease.OperationID, Kind: "ssh_onboarding", State: "running", CurrentStep: clusterSSHPreparationOperationStep, Attempt: a.Lease.OperationAttempt}
	n := newPreparedMembershipScopeNative(t, a, authority, targets, "")
	entered, release := make(chan struct{}), make(chan struct{})
	var unblock sync.Once
	t.Cleanup(func() { unblock.Do(func() { close(release) }) })
	n.closeHook = func(ctx context.Context, post int) error {
		if post == 8 {
			close(entered)
			<-release
		}
		return nil
	}
	read := func(ctx context.Context) (clusterSSHPreparedAuthority, int64, error) {
		return authority, 100, ctx.Err()
	}
	checkDone, scopeDone := make(chan error, 1), make(chan error, 1)
	go func() {
		scopeDone <- withClusterSSHPreparedMembershipScope(context.Background(), op, a.Lease.ControllerHolder, n.runner, read, func(_ context.Context, _ clusterSSHPreparedCohortMembershipObservation, checks clusterSSHPreparedMembershipChecks) error {
			go func() { checkDone <- checks.Inputs(context.Background()) }()
			select {
			case <-entered:
				return nil
			case <-time.After(5 * time.Second):
				return errors.New("check never reached cleanup")
			}
		})
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("owned HTTP cleanup not entered")
	}
	select {
	case <-scopeDone:
		t.Fatal("scope escaped active body cleanup")
	case <-time.After(20 * time.Millisecond):
	}
	unblock.Do(func() { close(release) })
	for _, done := range []chan error{checkDone, scopeDone} {
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("unjoined escaped check succeeded")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("scope did not join cleanup")
		}
	}
	if n.posts.Load() < 8 || n.posts.Load() > 12 {
		t.Fatal("failed escaped check allowed final collection", n.posts.Load())
	}
}

func TestClusterSSHPreparedMembershipScopeRejectsEntry(t *testing.T) {
	if (*clusterController)(nil).withClusterSSHPreparedMembership(context.Background(), clusterControllerOperation{}, nil) != errClusterConflict {
		t.Fatal("nil controller accepted")
	}
	if withClusterSSHPreparedMembershipScope(context.Background(), clusterControllerOperation{}, "", nil, nil, nil) != errClusterConflict {
		t.Fatal("invalid scope accepted")
	}
}

func TestClusterSSHPreparedMembershipScopeSharedDeadline(t *testing.T) {
	a, authority, targets := sshMembershipAuthorityFixture(t, false)
	authority.payload, authority.baseline, authority.queue.ClusterID = `{"settled":"scope"}`, a.Baseline, a.Source.ClusterID
	op := clusterControllerOperation{ID: a.Lease.OperationID, Kind: "ssh_onboarding", State: "running", CurrentStep: clusterSSHPreparationOperationStep, Attempt: a.Lease.OperationAttempt}
	n := newPreparedMembershipScopeNative(t, a, authority, targets, "")
	parent, stop := context.WithTimeout(context.Background(), 2*time.Second)
	defer stop()
	deadline, _ := parent.Deadline()
	n.closeHook = func(ctx context.Context, post int) error {
		if got, ok := ctx.Deadline(); !ok || got.After(deadline) {
			t.Error("native round extended parent ceiling")
		}
		if post == 8 {
			<-ctx.Done()
		}
		return nil
	}
	var escaped clusterSSHPreparedMembershipChecks
	err := withClusterSSHPreparedMembershipScope(parent, op, a.Lease.ControllerHolder, n.runner, func(ctx context.Context) (clusterSSHPreparedAuthority, int64, error) {
		return authority, 100, ctx.Err()
	}, func(ctx context.Context, _ clusterSSHPreparedCohortMembershipObservation, checks clusterSSHPreparedMembershipChecks) error {
		escaped = checks
		if got, ok := ctx.Deadline(); !ok || got != deadline {
			t.Error("scope reset parent deadline")
		}
		// Background cannot extend explicit refresh beyond the original scope.
		return checks.Inputs(context.Background())
	})
	if err != errClusterConflict || n.posts.Load() < 8 || n.posts.Load() > 12 || parent.Err() == nil || escaped.Authority == nil || escaped.Authority(context.Background()) == nil {
		t.Fatal("expired refresh revived evidence", err, n.posts.Load())
	}
}

func TestClusterSSHPreparedMembershipConcurrentHosts(t *testing.T) {
	for _, mode := range []string{"two sequential rounds", "failure cancels and joins siblings"} {
		t.Run(mode, func(t *testing.T) {
			a, authority, targets := sshMembershipAuthorityFixture(t, false)
			authority.payload, authority.baseline, authority.queue.ClusterID = "concurrency", a.Baseline, a.Source.ClusterID
			op := clusterControllerOperation{ID: a.Lease.OperationID, Kind: "ssh_onboarding", State: "running", CurrentStep: clusterSSHPreparationOperationStep, Attempt: a.Lease.OperationAttempt}
			n := newPreparedMembershipNativeForProof(t, a, authority, targets, "", clusterbootstrap.MembershipQuorumProofVersion)
			round := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
			var networks [2]atomic.Int32
			var consumed atomic.Bool
			siblingCanceled := make(chan struct{}, 2)
			release := make(chan struct{})
			defer close(release)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			n.closeHook = func(child context.Context, slot int) error {
				if slot == 0 || slot%2 == 0 {
					return nil
				}
				r := (slot - 1) / 6
				if r > 1 || (r == 1) != consumed.Load() {
					t.Error("overlapping or unexpected full proof round")
					return errClusterConflict
				}
				if networks[r].Add(1) == 3 {
					close(round[r])
				}
				select {
				case <-round[r]:
				case <-child.Done():
					return child.Err()
				}
				if mode == "failure cancels and joins siblings" {
					if slot == 1 {
						return errors.New("failed network response cleanup")
					}
					<-child.Done()
					siblingCanceled <- struct{}{}
					<-release
				}
				return nil
			}
			done := make(chan error, 1)
			go func() {
				_, err := withClusterSSHPreparedMembershipScopeForProof(ctx, op, a.Lease.ControllerHolder, n.runner,
					func(c context.Context) (clusterSSHPreparedAuthority, int64, error) { return authority, 100, c.Err() },
					clusterbootstrap.MembershipQuorumProofVersion,
					func(_ context.Context, observation clusterSSHPreparedCohortMembershipObservation, _ clusterSSHPreparedMembershipChecks) error {
						if n.posts.Load() != 6 || len(observation.Views) != 3 || networks[0].Load() != 3 {
							t.Error("consumer observed incomplete cohort")
						}
						consumed.Store(true)
						return nil
					})
				done <- err
			}()
			if mode == "failure cancels and joins siblings" {
				for range 2 {
					select {
					case <-siblingCanceled:
					case <-ctx.Done():
						t.Fatal("failed worker did not promptly cancel both remaining native reads")
					}
				}
				select {
				case <-done:
					t.Fatal("collector returned before both canceled sibling responses closed")
				default:
				}
				for range 2 {
					release <- struct{}{}
				}
			}
			select {
			case err := <-done:
				if mode == "two sequential rounds" {
					if err != nil || !consumed.Load() || n.posts.Load() != 12 || networks[1].Load() != 3 {
						t.Fatal("missing complete before/after proof", err, n.posts.Load())
					}
				} else if err != errClusterConflict || consumed.Load() || n.active.Load() != 0 || n.posts.Load() != 3 {
					t.Fatal("sibling failure released evidence or allowed further Jobs", err, n.posts.Load())
				}
			case <-ctx.Done():
				t.Fatal("proof work outlived test deadline")
			}
		})
	}
}
