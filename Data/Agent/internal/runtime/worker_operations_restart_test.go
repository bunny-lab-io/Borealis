package agentruntime

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Exit without running cleanup or sharing an in-memory outbox with recovery.
func TestWorkerOperationProcessLoss(t *testing.T) {
	ctx := context.Background()
	if path := os.Getenv("BOREALIS_TEST_OPERATION_CHILD"); path != "" {
		c, server, _ := workerOperationTestFixture(t)
		worker := workerOperationTestConnection(t, path, server, c.outbox)
		if os.Getenv("BOREALIS_TEST_OPERATION_STAGE") == "granted" {
			_, _, tracked, execute, err := worker.begin(ctx, "quick_job_run", workerOperationTestPayload())
			if err != nil || !tracked || !execute || server.preflights != 1 {
				t.Fatal("expected durable grant", err)
			}
			os.Exit(41)
		}
		server.dropTerminal = true
		handler := worker.scripts(context.Background(), func(_ context.Context, payload any) (any, error) {
			if workerOperationTestRecord(t, path)["state"] != "granted" {
				t.Fatal("effect before grant")
			}
			marker, err := os.OpenFile(path+".effect", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			if err := marker.Close(); err != nil {
				t.Fatal(err)
			}
			body := payload.(map[string]any)
			return nil, worker.Emit("quick_job_result", map[string]any{"job_id": body["job_id"], "context": body["context"], "status": "Success", "stdout": "once"})
		}, "fixture")
		_, _ = handler(ctx, workerOperationTestPayload())
		if len(server.receipts) != 1 || len(server.committed) != 1 {
			t.Fatal("expected one committed receipt with lost acknowledgement")
		}
		if err := os.WriteFile(path+".receipt", []byte(server.receipts[0]), 0600); err != nil {
			t.Fatal(err)
		}
		os.Exit(41)
	}
	for _, stage := range []string{"granted", "terminal"} {
		t.Run(stage, func(t *testing.T) {
			c, server, path := workerOperationTestFixture(t)
			cmd := exec.Command(os.Args[0], "-test.run=^TestWorkerOperationProcessLoss$")
			// The child deliberately skips testing cleanup. Keep its temporary
			// files under the parent test directory on both Linux and Windows.
			dir := filepath.Dir(path)
			cmd.Env = append(os.Environ(), "BOREALIS_TEST_OPERATION_CHILD="+path,
				"BOREALIS_TEST_OPERATION_STAGE="+stage, "TMPDIR="+dir, "TMP="+dir, "TEMP="+dir)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 41 {
				t.Fatalf("child failed: %v %s", err, out)
			}
			if workerOperationTestRecord(t, path)["state"] != stage {
				t.Fatal("lost durable state", stage)
			}
			var prior []byte
			if stage == "terminal" {
				if _, err := os.Stat(path + ".effect"); err != nil {
					t.Fatal(err)
				}
				prior, err = os.ReadFile(path + ".receipt")
				if err != nil {
					t.Fatal(err)
				}
				server.committed[strings.Repeat("a", 32)] = string(prior)
			}
			for range 3 {
				next := workerOperationTestConnection(t, path, server, c.outbox)
				next.replay(ctx)
				_, err := next.scripts(context.Background(), func(context.Context, any) (any, error) { t.Fatal("duplicate execution"); return nil, nil }, "fixture")(ctx, workerOperationTestPayload())
				// After pruning a committed receipt the server can safely deny a fresh preflight.
				if err != nil || len(server.grants) != 0 || (stage == "granted" && server.preflights != 0) {
					t.Fatal("unexpected grant, uncertain replay or error", err)
				}
				if stage == "granted" {
					if len(server.receipts) != 0 || workerOperationTestRecord(t, path)["state"] != "granted" {
						t.Fatal("lost uncertainty")
					}
				} else if len(server.receipts) != 1 || server.receipts[0] != string(prior) {
					t.Fatal("expected exact receipt replay once")
				}
				next.close()
			}
		})
	}
}
