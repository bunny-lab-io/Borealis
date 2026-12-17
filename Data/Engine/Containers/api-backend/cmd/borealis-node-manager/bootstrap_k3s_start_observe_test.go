package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBootstrapK3sStartupMembership(t *testing.T) {
	for _, mode := range []string{"voting", "registers later", "delayed node response", "unavailable node", "unavailable membership", "membership replaced after 500", "node 500", "version 500", "several unavailable rounds", "outlives first round", "denied after delay", "untrusted server", "outage outlasts scope", "lost execution authority", "incomplete status", "not ready", "replaced registration", "forbidden", "disappears", "cancel while absent", "learner", "promoted", "member replaced", "member disappeared", "voter demoted", "wrong name", "name changed", "name mode", "foreign peer", "redirect"} {
		t.Run(mode, func(t *testing.T) {
			expected := bootstrapHostFilesFixture()
			root, source, join, serverCert, roots := bootstrapJoinedTLSFixture(t, expected, expected.Target.Hostname)
			name := expected.Target.Hostname + "-0123abcd"
			path := "var/lib/rancher/k3s/server/db/etcd/name"
			if root.MkdirAll("var/lib/rancher/k3s/server/db/etcd", 0700) != nil || root.WriteFile(path, []byte(name), 0600) != nil {
				t.Fatal("name fixture")
			}
			if mode == "wrong name" {
				if root.WriteFile(path, []byte("foreign-0123abcd"), 0600) != nil {
					t.Fatal("name mutation")
				}
			}
			if mode == "name mode" {
				if root.Chmod(path, 0644) != nil {
					t.Fatal("mode mutation")
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "outage outlasts scope" {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 550*time.Millisecond)
				defer stop()
			}
			var mu sync.Mutex
			var stages []string
			var lost atomic.Bool
			ctx = context.WithValue(ctx, bootstrapHostStepObserverKey{}, bootstrapHostStepObserver(func(stage bootstrapSourceStage, status string, elapsed time.Duration) {
				stages = append(stages, string(stage)+"."+status)
				if mode == "lost execution authority" && status == "waiting" {
					lost.Store(true)
				}
			}))
			calls, memberships, nodeGets := 0, 0, 0
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				calls++
				if r.Method != "GET" || r.Host != "127.0.0.1:6443" || r.Header.Get("Authorization") != "" {
					t.Error("unbound membership transport")
				}
				if mode == "redirect" {
					http.Redirect(w, r, "https://foreign.invalid/", 302)
					return
				}
				if mode == "name changed" && calls == 3 {
					if root.WriteFile(path, []byte(expected.Target.Hostname+"-99999999"), 0600) != nil {
						t.Error("name change")
					}
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/version":
					if mode == "version 500" && calls == 2 {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					json.NewEncoder(w).Encode(map[string]any{"gitVersion": expected.K3sVersion})
				case "/api/v1/nodes/" + expected.Target.Hostname:
					nodeGets++
					switch {
					case (mode == "delayed node response" || mode == "denied after delay" || mode == "lost execution authority") && nodeGets == 1 || mode == "outlives first round" && nodeGets <= 4:
						<-r.Context().Done()
						return
					case mode == "unavailable node" && nodeGets == 1 || mode == "several unavailable rounds" && nodeGets <= 3 || mode == "outage outlasts scope":
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					case mode == "node 500" && nodeGets == 1:
						w.WriteHeader(http.StatusInternalServerError)
						return
					case mode == "forbidden" || mode == "denied after delay":
						w.WriteHeader(http.StatusForbidden)
						return
					case mode == "cancel while absent":
						cancel()
						w.WriteHeader(http.StatusNotFound)
						return
					case mode == "registers later" && nodeGets == 1, mode == "disappears" && nodeGets == 2:
						w.WriteHeader(http.StatusNotFound)
						return
					}
					doc := bootstrapJoinedNodeDocument(expected)
					if (mode == "incomplete status" || mode == "replaced registration") && nodeGets == 1 {
						delete(doc, "status")
					}
					if mode == "replaced registration" && nodeGets > 1 {
						doc["metadata"].(map[string]any)["uid"] = "abababab-abab-4bab-8bab-abababababab"
					}
					if mode == "not ready" && nodeGets <= 2 {
						doc["status"].(map[string]any)["conditions"] = []any{map[string]any{"type": "Ready", "status": "False"}}
					}
					json.NewEncoder(w).Encode(doc)
				case "/db/info":
					memberships++
					if (mode == "unavailable membership" || mode == "membership replaced after 500") && memberships == 2 {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					members := []any{}
					for i, address := range expected.PeerAddresses {
						n := "peer-0123abc" + string(rune('a'+i))
						id := uint64(i + 1)
						learner := false
						if address == expected.Target.Address {
							n = name
							learner = mode == "learner" || mode == "promoted" && memberships == 1 || mode == "voter demoted" && memberships == 2
							if mode == "member replaced" && memberships == 2 || mode == "membership replaced after 500" && memberships == 3 {
								id += 100
							}
							if mode == "foreign peer" {
								address = "192.168.50.99"
							}
						} else if mode == "member disappeared" && memberships == 2 {
							continue
						}
						members = append(members, map[string]any{"ID": id, "name": n, "peerURLs": []string{"https://" + address + ":2380"}, "clientURLs": []string{"https://" + address + ":2379"}, "isLearner": learner})
					}
					json.NewEncoder(w).Encode(map[string]any{"members": members})
				default:
					t.Error("unapproved path")
					http.NotFound(w, r)
				}
			}))
			server.TLS = &tls.Config{Certificates: []tls.Certificate{serverCert}, ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert, MinVersion: tls.VersionTLS12}
			server.StartTLS()
			defer server.Close()
			factory := func(config *tls.Config) *http.Client {
				if mode == "untrusted server" {
					config = config.Clone()
					config.RootCAs = x509.NewCertPool()
				}
				client := newBootstrapJoinedNodeClient(config)
				if mode == "delayed node response" || mode == "denied after delay" || mode == "lost execution authority" {
					client.Timeout = 180 * time.Millisecond
				}
				client.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
					if address != "127.0.0.1:6443" {
						t.Error("unapproved dial")
					}
					return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
				}
				return client
			}
			proof, err := observeBootstrapK3sStartupAt(ctx, root, expected, source, join, func(context.Context) error {
				if lost.Load() {
					return errBootstrapSource
				}
				return nil
			}, factory)
			valid := mode == "unavailable membership" || mode == "delayed node response" || mode == "incomplete status" || mode == "not ready" || mode == "unavailable node" || mode == "several unavailable rounds" || mode == "outlives first round" || mode == "registers later" || mode == "voting" || mode == "learner" || mode == "promoted"
			mu.Lock()
			defer mu.Unlock()
			if (err == nil) != valid {
				t.Fatalf("startup membership: want success=%t, err=%v, stages=%v, requests=%d, membership reads=%d, node reads=%d",
					valid, err, stages, calls, memberships, nodeGets)
			}
			wantCalls, wantMembers := 6, 2
			if mode == "delayed node response" || mode == "unavailable node" {
				wantCalls, wantMembers = 9, 3
			}
			if mode == "outlives first round" {
				wantCalls, wantMembers = 18, 6
			}
			if mode == "several unavailable rounds" {
				wantCalls, wantMembers = 15, 5
			}
			if mode == "not ready" || mode == "unavailable membership" {
				wantCalls, wantMembers = 12, 4
			}
			if mode == "registers later" || mode == "incomplete status" {
				wantCalls, wantMembers = 9, 3
			}
			if mode == "untrusted server" && calls != 0 || mode == "outage outlasts scope" && nodeGets != 1 || mode == "lost execution authority" && nodeGets != 1 || mode == "denied after delay" && nodeGets != 2 || mode == "replaced registration" && nodeGets != 2 {
				t.Fatalf("unexpected node gets: %d", nodeGets)
			}
			if mode == "delayed node response" || mode == "denied after delay" || mode == "lost execution authority" {
				if len(stages) == 0 || stages[0] != "startup.node.response_timeout.waiting" {
					t.Fatalf("missing safe transport diagnostic: %v", stages)
				}
				if mode == "lost execution authority" && !slices.Contains(stages, "startup.client_custody.failed") {
					t.Fatalf("missing authority diagnostic: %v", stages)
				}
			}
			if mode == "unavailable membership" || mode == "membership replaced after 500" {
				if !slices.Contains(stages, "startup.membership.http_unavailable.waiting") {
					t.Fatal("missing membership observation diagnostic", stages)
				}
			}
			if mode == "version 500" && calls != 2 || mode == "node 500" && nodeGets != 1 || mode == "membership replaced after 500" && memberships != 3 {
				t.Fatal("unexpected retry after failed proof", calls, nodeGets, memberships)
			}
			if mode == "forbidden" && nodeGets != 1 || mode == "disappears" && nodeGets != 2 {
				t.Fatal("unexpected retry after definitive rejection")
			}
			if valid && (calls != wantCalls || memberships != wantMembers || !proof.Node.Ready || proof.Membership.Voting == (mode == "learner")) {
				t.Fatal("missing independent proof/learner conflated")
			}
			if !valid && (proof.Node.NodeUID != "" || proof.Membership.Members != nil) {
				t.Fatal("partial observation escaped")
			}
			if (mode == "wrong name" || mode == "name mode") && calls != 0 {
				t.Fatal("foreign private file reached network")
			}
		})
	}
}
