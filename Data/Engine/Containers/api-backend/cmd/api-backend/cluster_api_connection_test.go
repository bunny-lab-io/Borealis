package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestClusterAPIReselectsAfterGatewayFailure(t *testing.T) {
	t.Setenv("BOREALIS_CLUSTER_EDGE_VIP", "192.0.2.10")
	var calls, dials atomic.Int32
	isolated := httptest.NewServer(withRequestHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		bootstrapStateHandler(nil)(w, r)
	})))
	defer isolated.Close()
	healthy := httptest.NewServer(withRequestHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		writeJSON(w, http.StatusOK, map[string]any{"phase": "login_required"})
	})))
	defer healthy.Close()
	tr := &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		target := healthy
		if dials.Add(1) == 1 {
			target = isolated
		}
		return (&net.Dialer{}).DialContext(ctx, network, target.Listener.Addr().String())
	}}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}
	for i, want := range []int{502, 200, 200} {
		resp, err := client.Get("http://api-backend/api/bootstrap/state")
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != want || int(calls.Load()) != i+1 {
			t.Fatalf("request %d status=%d calls=%d read=%v", i, resp.StatusCode, calls.Load(), err)
		}
	}
	if dials.Load() != 2 {
		t.Fatal("healthy connection was not reused")
	}
}

func TestStandaloneGatewayFailureKeepsConnectionPolicy(t *testing.T) {
	t.Setenv("BOREALIS_CLUSTER_EDGE_VIP", "")
	w := httptest.NewRecorder()
	bootstrapStateHandler(nil)(w, httptest.NewRequest(http.MethodGet, "/api/bootstrap/state", nil))
	if w.Code != 502 || w.Header().Get("Connection") != "" {
		t.Fatal(w.Code, w.Header())
	}
}
