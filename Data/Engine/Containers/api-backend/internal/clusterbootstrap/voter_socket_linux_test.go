//go:build borealis_c2

package clusterbootstrap

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func voterFixture(now time.Time) (VoterRequest, VoterObservation) {
	id := func(i int) string { return fmt.Sprintf("10000000-0000-4000-8000-%012d", i) }
	const holder = "borealis-cluster-controller-engine-1-ffbdbb-8tzd2"
	req := InitialRequest{Action: ObserveInitial, Nonce: id(1), ControllerPod: id(2), Deployment: id(3),
		Node: "engine-1", Holder: holder, Binding: "sha256:" + strings.Repeat("b", 64), Revision: strings.Repeat("c", 40),
		Container: strings.Repeat("a", 64), Expires: now.Add(15 * time.Second).UnixMilli()}
	q := VoterRequest{Release: "dev-" + strings.Repeat("e", 64), InitialRequest: req, Installation: id(4), Namespace: id(5), NodeUID: id(6), ReplicaSet: id(7),
		Completion: "sha256:" + strings.Repeat("d", 64), Address: "10.4.2.1", Owner: holder, Generation: 4, LeaseUntil: now.Add(12 * time.Second).UnixMilli()}
	return q, VoterObservation{Boot: id(8), Roster: K3sMembership{Voting: true, LocalID: 14, Members: []K3sEtcdMember{{ID: 14, Address: q.Address, Name: "engine-1-1234abcd"}}}}
}

func TestVoterAcquisitionNeverImpliesTenure(t *testing.T) {
	now := time.Now()
	q, a := voterFixture(now)
	if !q.Valid(now) || q.InitialRequest.Valid(now) || !a.matches(q) {
		t.Fatal("observation must be separate from native actions")
	}
	q.Owner = "borealis-cluster-controller-previous"
	if q.Valid(now) {
		t.Fatal("competing holder")
	}
	q.Acquisition = true
	if q.Valid(now) {
		t.Fatal("acquisition before expiry")
	}
	q.LeaseUntil = now.UnixMilli()
	if !q.Valid(now) {
		t.Fatal("acquisition after expiry")
	}
	q.Operation = "10000000-0000-4000-8000-000000000010"
	q.Attempt = 2
	q.Peers = []string{q.Address, "10.4.2.2", "10.4.2.3"}
	if !q.Valid(now) || a.matches(q) {
		t.Fatal("partial cohort")
	}
	a.Roster.Members = append(a.Roster.Members, K3sEtcdMember{ID: 15, Address: q.Peers[1], Name: "engine-2-1234abcd"}, K3sEtcdMember{ID: 16, Address: q.Peers[2], Name: "engine-3-1234abcd"})
	if !a.matches(q) {
		t.Fatal("full cohort")
	}
	a.Roster.Members[2].Learner = true
	if a.matches(q) {
		t.Fatal("learner")
	}
	a.Roster.Members[2].Learner = false
	a.Roster.Members[2].ID = 15
	if a.matches(q) {
		t.Fatal("duplicate member")
	}
	for _, change := range []func(*VoterRequest){
		func(r *VoterRequest) { r.Action = ClaimInitial },
		func(r *VoterRequest) { r.Action = CompleteInitial },
		func(r *VoterRequest) { r.Expires = now.UnixMilli() },
		func(r *VoterRequest) { r.Generation = 0 },
		func(r *VoterRequest) { r.Release = "" },
		func(r *VoterRequest) { r.TargetRelease = r.Release },
		func(r *VoterRequest) { r.TargetSHA = r.Revision },
		func(r *VoterRequest) { r.TargetRelease, r.TargetSHA = r.Release, strings.Repeat("e", 40) },
		func(r *VoterRequest) { r.Release = "dev-" + r.Revision },
		func(r *VoterRequest) { r.Release = r.Release[4:] },
		func(r *VoterRequest) { r.Owner = "" },
		func(r *VoterRequest) { r.Holder += "/actions" },
		func(r *VoterRequest) { r.Completion = "" },
		func(r *VoterRequest) { r.ReplicaSet = r.ControllerPod },
		func(r *VoterRequest) { r.Attempt = 0 },
		func(r *VoterRequest) { r.Peers = []string{"10.4.2.2", r.Address, "10.4.2.3"} },
		func(r *VoterRequest) { r.Peers = []string{r.Address, r.Address, "10.4.2.3"} },
	} {
		bad := q
		change(&bad)
		if bad.Valid(now) {
			t.Fatal("accepted invalid observation")
		}
	}
}

func voterTestListener(t *testing.T) (*net.UnixListener, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "voter-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Remove(dir); err != nil {
			t.Error(err)
		}
	})
	path := filepath.Join(dir, "observe.sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l, path
}

func launchSample(l *net.UnixListener, ctx context.Context, serve func(*net.UnixConn) error) <-chan error {
	done := make(chan error, 1)
	go func() {
		c, err := l.AcceptUnix()
		if err == nil {
			deadline, _ := ctx.Deadline()
			c.SetDeadline(deadline)
			err = serve(c)
			c.Close()
		}
		done <- err
	}()
	return done
}

func TestVoterSocketChallengeAndReconnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	l, path := voterTestListener(t)
	q, sample := voterFixture(time.Now())
	observe := func(ctx context.Context, r VoterRequest) (VoterObservation, error) {
		if !r.Valid(time.Now()) || r.Installation != q.Installation {
			return VoterObservation{}, ErrSessionAuthority
		}
		return sample, ctx.Err()
	}
	answer := func(c *net.UnixConn) error { return ServeVoterObservation(ctx, c, observe) }
	dial := func() *net.UnixConn {
		c, err := net.DialUnix("unix", nil, l.Addr().(*net.UnixAddr))
		if err != nil {
			t.Fatal(err)
		}
		deadline, _ := ctx.Deadline()
		c.SetDeadline(deadline)
		return c
	}
	const count = 24
	trustedServer := os.Geteuid() == 0 && os.Getegid() == 0
	start := time.Now()
	for i := 0; i < count; i++ {
		q.Nonce = fmt.Sprintf("10000000-0000-4000-8000-%012d", 100+i)
		done := launchSample(l, ctx, answer)
		var got VoterObservation
		var err error
		if trustedServer {
			got, err = observeVotersAt(ctx, q, path)
		} else {
			c := dial()
			got, err = exchangeVoter(ctx, c, q)
			c.Close()
		}
		serverErr := <-done
		if err != nil || serverErr != nil || got.Boot != sample.Boot {
			t.Fatalf("sample %d: exchange %v server %v", i, err, serverErr)
		}
	}
	t.Logf("isolated UDS exchanges=%d mean=%s authenticated-root-server=%t (no Kubernetes, host checks or SQL)", count, time.Since(start)/count, trustedServer)
	if !trustedServer {
		done := launchSample(l, ctx, answer)
		if _, err := observeVotersAt(ctx, q, path); err == nil || <-done == nil {
			t.Fatal("accepted non-root server")
		}
	}
	f := voterFrame{Request: q}
	var previous []byte
	for _, mode := range []string{"valid", "replay", "claim", "extra"} {
		done := launchSample(l, ctx, answer)
		c := dial()
		if _, err := io.ReadFull(c, f.Challenge[:]); err != nil {
			t.Fatal(err)
		}
		if mode == "claim" {
			f.Request.Action = ClaimInitial
		} else {
			f.Request = q
		}
		raw, _ := json.Marshal(f)
		switch mode {
		case "valid":
			previous = raw
		case "replay":
			raw = previous
		case "extra":
			raw = append(raw, '{', '}')
		}
		if _, err := c.Write(raw); err != nil || c.CloseWrite() != nil {
			t.Fatal("write frame", err)
		}
		b, err := io.ReadAll(c)
		c.Close()
		if err != nil || (mode == "valid") != (len(b) > 0) || (<-done == nil) != (mode == "valid") {
			t.Fatal(mode, "unexpected exchange", err)
		}
	}
	done := launchSample(l, ctx, func(c *net.UnixConn) error {
		var f voterFrame
		if _, err := c.Write(f.Challenge[:]); err != nil {
			return err
		}
		if _, err := readVoterFrame(c, &f); err != nil {
			return err
		}
		f.Request.Generation--
		old, _ := json.Marshal(f)
		data, _ := json.Marshal(voterReply{sha256.Sum256(old), sample})
		_, err := c.Write(data)
		return err
	})
	c := dial()
	_, err := exchangeVoter(ctx, c, q)
	c.Close()
	if e := <-done; e != nil || err == nil {
		t.Fatal("stale response accepted or fixture failed", e, err)
	}
	l.Close()
	if _, err := observeVotersAt(ctx, q, path); err == nil {
		t.Fatal("unavailable socket accepted")
	}
}
