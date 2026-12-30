package main

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	cb "borealis/api-backend/internal/clusterbootstrap"
)

func TestFirstPendingObservationRequiresCustody(t *testing.T) {
	for _, test := range []struct {
		err               error
		registering, wait bool
	}{
		{errBootstrapStartupReadTimeout, false, true},
		{errBootstrapStartupAPIUnavailable, false, true},
		{errBootstrapNodeNotRegistered, true, true},
		{errBootstrapNodeNotRegistered, false, false},
		{cb.ErrPreparationConfig, true, false},
		{context.Canceled, true, false},
	} {
		var pending firstReadPending
		failure := pending.readFailure(test.err, test.registering)
		if (failure == nil) != test.wait || (pending.outcome(failure) == errFirstWait) != test.wait {
			t.Fatalf("wrong wait disposition for %+v", test)
		}
		if pending.outcome(errBootstrapSource) != errBootstrapSource {
			t.Fatal("wait obscured custody loss")
		}
	}
	var fresh firstReadPending
	if fresh.outcome(nil) != nil {
		t.Fatal("new probe inherited stale wait")
	}
}

func TestFirstChecksFailClosed(t *testing.T) {
	for _, tc := range []struct {
		op   byte
		live bool
	}{{'v', true}, {'s', true}, {'s', false}, {'x', true}} {
		a, b := net.Pipe()
		a.SetDeadline(time.Now().Add(time.Second * 2))
		done := make(chan bool, 1)
		go func() {
			called := false
			serveFirstChecks(t.Context(), b, func(ctx context.Context, sig bool) bool {
				called = true
				return sig == (tc.op == 's') && tc.live
			})
			b.Close()
			done <- called
		}()
		q := [17]byte{tc.op, 1}
		if _, err := a.Write(q[:]); err != nil {
			t.Fatal(err)
		}
		var reply [17]byte
		_, err := io.ReadFull(a, reply[:])
		a.Close()
		known := tc.op != 'x'
		if <-done != known || (err == nil) != (tc.live && known) || err == nil && reply != q {
			t.Fatal("stale or unauthorized check", tc)
		}
	}
}
