package clusterbootstrap

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"testing"
)

func TestFirstImageInterruption(t *testing.T) {
	const name = "verified.tar"
	const body = "verified media"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	ctx := t.Context()
	stage := func(r *os.Root, check func(context.Context) error) error {
		return stageFirstImage(ctx, r, name, int64(len(body)), digest, func() (*os.File, error) { return r.Open("source") }, check)
	}
	if crash := os.Getenv("BOREALIS_TEST_FIRST_LINK"); crash != "" {
		r, err := os.OpenRoot(".")
		if err != nil {
			t.Fatal(err)
		}
		seen := 0
		err = stage(r, func(context.Context) error {
			seen++
			_, err := r.Lstat(name)
			if (crash == "before" && seen == 2 && os.IsNotExist(err)) || (crash == "after" && err == nil) {
				os.Exit(74)
			}
			return nil
		})
		t.Fatalf("publication missed interruption %v", err)
	}
	for _, phase := range []string{"before", "after"} {
		t.Run(phase, func(t *testing.T) {
			dir := t.TempDir()
			r, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if err := r.WriteFile("source", []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestFirstImageInterruption$")
			cmd.Env = append(os.Environ(), "BOREALIS_TEST_FIRST_LINK="+phase)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 74 {
				t.Fatalf("crash: %v %s", err, out)
			}
			old, err := r.Lstat(name)
			if phase == "after" {
				if err != nil || r.Remove("source") != nil {
					t.Fatal("published image absent")
				}
			} else if !os.IsNotExist(err) {
				t.Fatal("early publication")
			}
			check := func(context.Context) error { return nil }
			if err := stage(r, check); err != nil {
				t.Fatal(err)
			}
			post, err := r.Lstat(name)
			if err != nil || (old != nil && !os.SameFile(old, post)) || post.ModTime().Nanosecond() != 0 || verifyPublishedImageFile(ctx, r, name, int64(len(body)), digest) != nil {
				t.Fatal("publication not durable")
			}
			entries, err := os.ReadDir(dir)
			for _, e := range entries {
				if e.Name() != name && e.Name() != "source" {
					t.Fatal("abandoned reservation")
				}
			}
			if err != nil || r.WriteFile(name, []byte("other content!"), 0600) != nil || stage(r, check) == nil {
				t.Fatal("accepted conflicting image")
			}
		})
	}
}
