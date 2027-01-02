package agentruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bunny-lab-io/borealis/go-agent/internal/scripts"
)

// Exercise the actual child process and the original journal across route loss.
func TestGrantedScriptRouteLoss(t *testing.T) {
	for _, stage := range []string{"before_launch", "running", "shutdown", "timeout", "legacy"} {
		t.Run(stage, func(t *testing.T) {
			service, shutdown := context.WithCancel(context.Background())
			defer shutdown()
			route, disconnect := context.WithCancel(service)
			defer disconnect()
			c, s, path := workerOperationTestFixture(t)
			s.dropTerminal = stage == "running"
			p := workerOperationTestPayload()
			if stage == "legacy" {
				delete(p, "context")
			}
			dir := t.TempDir()
			t.Setenv("TMPDIR", dir)
			started := filepath.Join(dir, "started")
			release := filepath.Join(dir, "release")
			done := make(chan scripts.Result, 1)
			handler := c.scripts(service, func(ctx context.Context, payload any) (any, error) {
				if stage == "before_launch" {
					disconnect()
				}
				limit := 8
				if stage == "timeout" {
					limit = 1
				}
				result := scripts.Run(ctx, "bash", []byte("set -eu\nmkdir \"$STARTED\"\nwhile [ ! -e \"$RELEASE\" ]; do sleep .02; done\necho finished\n"), map[string]string{"STARTED": started, "RELEASE": release}, limit)
				if stage != "legacy" {
					status := "Failed"
					if result.ReturnCode == 0 {
						status = "Completed"
					}
					_ = c.Emit("quick_job_result", map[string]any{"job_id": 17, "context": payload.(map[string]any)["context"], "status": status, "stdout": result.Stdout, "stderr": result.Stderr})
				}
				done <- result
				return nil, nil
			}, "fixture")
			go func() { _, _ = handler(route, p) }()
			if stage != "before_launch" {
				deadline := time.Now().Add(4 * time.Second)
				for {
					if _, err := os.Stat(started); err == nil {
						break
					}
					select {
					case r := <-done:
						t.Fatalf("early exit: %+v", r)
					default:
					}
					if time.Now().After(deadline) {
						t.Fatal("script never started")
					}
					time.Sleep(10 * time.Millisecond)
				}
				disconnect()
				c.close()
				if stage == "shutdown" {
					shutdown()
				}
				if stage == "running" {
					select {
					case r := <-done:
						t.Fatalf("route loss stopped granted script: %+v", r)
					case <-time.After(150 * time.Millisecond):
					}
					if err := os.WriteFile(release, nil, 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			select {
			case r := <-done:
				if stage == "running" {
					if r.ReturnCode != 0 || r.Stdout != "finished\n" {
						t.Fatalf("missing completion: %+v", r)
					}
				} else if r.ReturnCode == 0 {
					t.Fatal("cancellation lost")
				}
				if stage == "timeout" && !strings.Contains(r.Stderr, "timed out") {
					t.Fatal(r)
				}
				if stage == "before_launch" {
					if _, err := os.Stat(started); !os.IsNotExist(err) {
						t.Fatal("stale launch")
					}
				}
				if stage != "legacy" && (len(s.grants) != 1 || len(s.receipts) != 1) {
					t.Fatal("expected one grant and receipt")
				}
				if stage == "running" {
					server := &workerOperationTestServer{grants: s.grants, committed: s.committed}
					replacement := workerOperationTestConnection(t, path, server, c.outbox)
					replacement.replay(service)
					if len(server.receipts) != 1 || server.receipts[0] != s.receipts[0] || !strings.Contains(server.receipts[0], `"status":"Completed"`) {
						t.Fatal("receipt changed after reconnect")
					}
					workerOperationTestPending(t, replacement, 0)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("missing result")
			}
		})
	}
}
