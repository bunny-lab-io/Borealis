package main

import (
	"context"
	"net"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	cb "borealis/api-backend/internal/clusterbootstrap"
)

func TestPostSealLink(t *testing.T) {
	if os.Getenv("BOREALIS_TEST_POSTSEAL_FD") == "isolated" {
		link := os.NewFile(4, "child")
		defer link.Close()
		c, err := net.FileConn(link)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		// A pinned peer may observe. A full recheck must see the voter.
		if cb.CheckPostSealParent(t.Context(), c, false) != nil || cb.CheckPostSealParent(t.Context(), c, true) != nil {
			t.Fatal("challenge")
		}
		if cb.CheckPostSealParent(t.Context(), c, true) == nil || cb.CheckPostSealParent(t.Context(), c, false) == nil {
			t.Fatal("revived lost authority")
		}
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPostSealLink$")
	cmd.Env = append(os.Environ(), "BOREALIS_TEST_POSTSEAL_FD=isolated")
	input, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	cmd.ExtraFiles = []*os.File{input}
	var count atomic.Int32
	closeCheck, err := firstCheckLink(ctx, cmd, func(_ context.Context, light bool) bool {
		n := count.Add(1)
		return n == 1 && light || n == 2 && !light
	})
	if err != nil {
		t.Fatal(err)
	}
	defer closeCheck()
	if result, err := cmd.CombinedOutput(); err != nil || count.Load() != 3 {
		t.Fatalf("challenge count=%d: %v %s", count.Load(), err, result)
	}
}

func TestPostSealRequiresInstalledCustody(t *testing.T) {
	for _, m := range []*manager{{repoRoot: defaultRepoRoot}, {repoRoot: t.TempDir(), installed: &installedInitialHost{}}} {
		m.attachInitialControl()
		if m.bootstrap != nil {
			t.Fatal("post-seal authority without installed root")
		}
	}
}
