//go:build borealis_c2

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

func TestInitialManagerRejectsBearerWithoutKernelPeer(t *testing.T) {
	q := clusterbootstrap.InitialRequest{Container: strings.Repeat("a", 64), Nonce: "10000000-0000-4000-8000-000000000001", Deployment: "10000000-0000-4000-8000-000000000002", ControllerPod: "10000000-0000-4000-8000-000000000003", Action: clusterbootstrap.ObserveInitial, Node: "borealis-node-01", Holder: "borealis-cluster-controller-borealis-node-01-749d5cddf-9v3cg", Binding: "sha256:" + strings.Repeat("a", 64), Expires: time.Now().Add(10 * time.Second).UnixMilli()}
	who := clusterbootstrap.InitialCaller{Job: "10000000-0000-4000-8000-000000000004", Pod: "10000000-0000-4000-8000-000000000005"}
	m := manager{nodeName: q.Node, secret: []byte(strings.Repeat("x", 32)), bootstrap: &clusterbootstrap.InitialManager{Node: q.Node, Control: func(context.Context, clusterbootstrap.InitialRequest, clusterbootstrap.InitialCaller, string, func(context.Context) error) (clusterbootstrap.InitialAnswer, error) {
		t.Fatal("token alone dispatched bootstrap")
		return clusterbootstrap.InitialAnswer{}, clusterbootstrap.ErrSessionAuthority
	}}}
	for _, tc := range []struct {
		token  string
		status int
	}{{string(m.secret), 422}, {strings.Repeat("y", 32), 401}} {
		hit := false
		c := &http.Client{Transport: initialCallTransport(func(r *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			m.authorized(m.handleAction)(w, r)
			hit = true
			if w.Code != tc.status {
				t.Fatal("unexpected RPC result", w.Code)
			}
			return w.Result(), nil
		})}
		if _, err := clusterbootstrap.RequestInitial(context.Background(), c, tc.token, q, who); err == nil || !hit {
			t.Fatal("unexpected accept or invalid test request", err)
		}
	}
}

type initialCallTransport func(*http.Request) (*http.Response, error)

func (t initialCallTransport) RoundTrip(r *http.Request) (*http.Response, error) { return t(r) }
