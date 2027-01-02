//go:build borealis_c2

package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Use the real action client in a child process with its own socket and
// existing manager header. No Engine, K3s session or production token.
func TestInitialDeliveryTransport(t *testing.T) {
	if os.Getenv("BOREALIS_TEST_NATIVE_CHILD") == "isolated" {
		client([]string{"--verb", clusterbootstrap.InitialWorkloadVerb, "--initial-workload", os.Getenv("BOREALIS_TEST_NATIVE_REQUEST")})
		return
	}
	root := t.TempDir()
	recipe := initialFixtureRecipe(t, "api-backend", nil)
	d := clusterbootstrap.InitialDelivery{Nonce: "80000000-0000-4000-8000-000000000000", ControllerPod: "90000000-0000-4000-8000-000000000000", System: 1<<63 + 7,
		Epoch: 1, Expires: time.Now().Add(22 * time.Second).UnixMilli(), Workload: recipe.Expected}
	sock := filepath.Join(root, "m.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	token := strings.Repeat("t", 48)
	key := filepath.Join(root, "token")
	var calls atomic.Int32
	var current, created atomic.Bool
	current.Store(true)
	executor := clusterbootstrap.InitialWorkloadExecutor{Resolve: func(context.Context, clusterbootstrap.InitialWorkload) (clusterbootstrap.InitialRecipe, error) {
		return recipe, nil
	},
		Observe: func(context.Context, clusterbootstrap.InitialRecipe) (bool, string, error) {
			if created.Load() {
				return false, "30000000-0000-4000-8000-000000000001", nil
			}
			return true, "", nil
		}}
	executor.Submit = func(_ context.Context, r clusterbootstrap.InitialWorkload, digest string) (string, error) {
		if r != recipe.Expected || digest != recipe.Digest {
			return "", clusterbootstrap.ErrSessionAuthority
		}
		calls.Add(1)
		created.Store(true)
		return "", context.DeadlineExceeded
	}
	m := manager{nodeName: d.Workload.Node, secret: []byte(token), initial: &initialDeliveryAuthority{executor: executor, own: func(ctx context.Context, q clusterbootstrap.InitialDelivery, apply func(func(context.Context) error) error) error {
		if q != d {
			return clusterbootstrap.ErrSessionAuthority
		}
		return apply(func(ctx context.Context) error {
			if !current.Load() {
				return clusterbootstrap.ErrSessionAuthority
			}
			return ctx.Err()
		})
	}}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/action", m.authorized(m.handleAction))
	server := http.Server{Handler: mux}
	exited := make(chan error, 1)
	go func() { exited <- server.Serve(l) }()
	defer func() { server.Close(); <-exited }()
	child, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run := func(q clusterbootstrap.InitialDelivery, token string, want bool) {
		t.Helper()
		if err := os.WriteFile(key, []byte(token), 0600); err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(q)
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, child, "-test.run=^TestInitialDeliveryTransport$")
		cmd.Env = []string{"BOREALIS_TEST_NATIVE_CHILD=isolated", "BOREALIS_TEST_NATIVE_REQUEST=" + string(data), "BOREALIS_NODE_MANAGER_SOCKET=" + sock, "BOREALIS_NODE_MANAGER_SECRET_PATH=" + key, "GORACE=atexit_sleep_ms=0"}
		err := cmd.Run()
		if ctx.Err() != nil || (err == nil) != want {
			t.Fatalf("command success wanted=%v, err=%v", want, err)
		}
	}
	run(d, strings.Repeat("z", 48), false)
	bad := d
	bad.Workload.Generation++
	run(bad, token, false)
	bad = d
	bad.Expires = time.Now().UnixMilli()
	run(bad, token, false)
	if calls.Load() != 0 {
		t.Fatal("unguarded creation")
	}
	run(d, token, true)
	run(d, token, true)
	current.Store(false)
	run(d, token, false)
	if calls.Load() != 1 {
		t.Fatal("replayed native effect", calls.Load())
	}
}
