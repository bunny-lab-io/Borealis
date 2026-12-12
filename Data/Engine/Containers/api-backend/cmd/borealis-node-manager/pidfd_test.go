package main

import (
	"context"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestPidfdAlive(t *testing.T) {
	type result struct {
		n       int
		err     error
		revents int16
		cancel  bool
	}
	alive := result{}
	interrupted := result{n: -1, err: unix.EINTR}
	exited := result{n: 1, revents: unix.POLLIN}
	for _, tc := range []struct {
		name  string
		polls []result
		want  bool
	}{
		{"alive", []result{alive}, true},
		{"signal then alive", []result{interrupted, alive}, true},
		{"second interruption", []result{interrupted, interrupted}, false},
		{"exited", []result{exited}, false},
		{"exited after signal", []result{interrupted, exited}, false},
		{"invalid descriptor", []result{{n: 1, revents: unix.POLLNVAL}}, false},
		{"other syscall error", []result{{n: -1, err: unix.EBADF}}, false},
		{"interruption with pending event", []result{{n: -1, err: unix.EINTR, revents: unix.POLLHUP}}, false},
		{"canceled at signal", []result{{n: -1, err: unix.EINTR, cancel: true}}, false},
		{"canceled at final poll", []result{interrupted, {cancel: true}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			poll := func(fds []unix.PollFd, timeout int) (int, error) {
				if calls >= len(tc.polls) || timeout != 0 || len(fds) != 1 || fds[0] != (unix.PollFd{Fd: 17, Events: unix.POLLIN}) {
					t.Fatalf("unexpected poll %d: timeout %d, descriptors %v", calls+1, timeout, fds)
				}
				r := tc.polls[calls]
				calls++
				fds[0].Revents = r.revents
				if r.cancel {
					cancel()
				}
				return r.n, r.err
			}
			if got := pidfdAlive(ctx, 17, poll); got != tc.want || calls != len(tc.polls) {
				t.Fatalf("alive = %v, polls = %d", got, calls)
			}
		})
	}
	noPoll := func([]unix.PollFd, int) (int, error) {
		t.Fatal("polled without a live context and descriptor")
		return 0, nil
	}
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if pidfdAlive(expired, 17, noPoll) || pidfdAlive(context.Background(), -1, noPoll) {
		t.Fatal("accepted expired context or invalid descriptor")
	}
}
