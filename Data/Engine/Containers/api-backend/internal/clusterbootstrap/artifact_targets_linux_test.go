package clusterbootstrap

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func artifactTargetsFixture(t *testing.T) (prejoinArtifactTargets, prejoinArtifactPlan, string) {
	t.Helper()
	a, _, _ := preparationArtifactsFixture(t)
	a.mu.Lock()
	plan, err := a.publicationPlan(context.Background(), func(context.Context) error { return nil })
	a.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	system, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { system.Close() })
	source, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { source.Close() })
	for _, path := range []string{"var/lib", "usr/local/bin"} {
		if system.MkdirAll(path, 0700) != nil {
			t.Fatal("system fixture")
		}
	}
	if source.MkdirAll("Engine/Deploy", 0700) != nil {
		t.Fatal("source fixture")
	}
	return prejoinArtifactTargets{system, source}, plan, mutationDigest("complete fixture intent")
}

func TestPreparationArtifactTargets(t *testing.T) {
	ctx := context.Background()
	check := func(context.Context) error { return nil }
	t.Run("complete", func(t *testing.T) {
		targets, plan, input := artifactTargetsFixture(t)
		if targets.system.Mkdir("var/lib/rancher", 0750) != nil {
			t.Fatal("existing rancher")
		}
		before, _ := targets.system.Stat("var/lib/rancher")
		sourceChecks := 0
		if err := targets.publishWithSource(ctx, plan, input, check, check, func(context.Context) error {
			sourceChecks++
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if sourceChecks != 8 {
			t.Fatalf("checkout content checks = %d, want two plan boundaries and three per checkout write", sourceChecks)
		}
		after, _ := targets.system.Stat("var/lib/rancher")
		if !os.SameFile(before, after) || before.Mode() != after.Mode() {
			t.Fatal("existing parent changed")
		}
		if targets.prove(ctx, plan, input, check) != nil {
			t.Fatal("complete proof failed")
		}
		cache := "var/lib/rancher/k3s/agent/images/.cache.json"
		if info, err := targets.system.Lstat(cache); err != nil || !ValidK3sImportCache(info, false) {
			t.Fatal("native import cache was not created empty", err)
		}
		if err := targets.system.WriteFile(cache, []byte(`{"fixture":"native import metadata"}`), 0600); err != nil {
			t.Fatal(err)
		}
		if targets.prove(ctx, plan, input, check) == nil || targets.proveRunning(ctx, plan, input, check) != nil {
			t.Fatal("populated native cache must be accepted only after K3s starts")
		}
		if err := targets.system.Link(cache, "foreign-link"); err != nil {
			t.Fatal(err)
		}
		if targets.proveRunning(ctx, plan, input, check) == nil {
			t.Fatal("linked native cache accepted")
		}
		if targets.fresh(ctx, plan, input, check) == nil || targets.publish(ctx, plan, input, check) == nil {
			t.Fatal("existing effects admitted fresh")
		}
		for _, file := range plan.files {
			root, path := targets.destination(file)
			if filepath.Dir(path) == "var/lib/rancher/k3s/agent/images" {
				info, err := root.Stat(path)
				if err != nil || info.ModTime().Nanosecond() != 0 {
					t.Fatal("archive timestamp was not rounded before publication", path)
				}
			}
			if provePrejoinArtifactFile(ctx, root, path, file) != nil {
				t.Fatal("missing complete artifact", path)
			}
		}
	})
	t.Run("inert archives under custody and quiescence before executable", func(t *testing.T) {
		targets, plan, input := artifactTargetsFixture(t)
		archiveCount := len(plan.files) - 3
		first, last := plan.files[0], plan.files[archiveCount-1]
		checkQuiescence := func(context.Context) error {
			if !artifactPathAbsent(targets.system, first.path) {
				// A full observation here must see every inert archive and must
				// still be able to fence the executable before scratch creation.
				if artifactPathAbsent(targets.system, last.path) {
					t.Fatal("consumer census ran between inert archives")
				}
				return ErrSessionAuthority
			}
			return nil
		}
		err := targets.publishWithSource(ctx, plan, input, check, checkQuiescence, check)
		var failure *ArtifactPublicationFailure
		if !errors.As(err, &failure) || failure.ordinal != archiveCount+1 {
			t.Fatalf("lost executable boundary: %v", err)
		}
		binary := plan.files[archiveCount]
		if binary.path != "usr/local/bin/k3s" || !artifactPathAbsent(targets.system, binary.path) ||
			!artifactPathAbsent(targets.system, filepath.Join(filepath.Dir(binary.path), prejoinArtifactPending(input, binary.path))) {
			t.Fatal("executable escaped rejected quiescence")
		}
	})
	t.Run("complete checkout scratch before installer rename", func(t *testing.T) {
		targets, plan, input := artifactTargetsFixture(t)
		index := len(plan.files) - 2
		file := plan.files[index]
		if file.path != prejoinK3sInstaller {
			t.Fatal("expected source installer")
		}
		root, path := targets.destination(file)
		pending := filepath.Join(filepath.Dir(path), prejoinArtifactPending(input, file.path))
		source := func(context.Context) error {
			if !artifactPathAbsent(root, pending) {
				return ErrPreparationConfig
			}
			return nil
		}
		err := targets.publishWithSource(ctx, plan, input, check, check, source)
		var failure *ArtifactPublicationFailure
		if !errors.As(err, &failure) || failure.ordinal != index+1 || failure.check != "source" || !errors.Is(err, ErrImageArchive) {
			t.Fatalf("missing exact publication failure: %v", err)
		}
		if !artifactPathAbsent(root, path) || provePrejoinArtifactFile(ctx, root, pending, file) != nil {
			t.Fatal("incomplete publication lost its complete scratch or published a final file")
		}
		for _, prior := range plan.files[:index] {
			r, n := targets.destination(prior)
			if provePrejoinArtifactFile(ctx, r, n, prior) != nil {
				t.Fatal("earlier file lost")
			}
		}
		if targets.prove(ctx, plan, input, check) == nil {
			t.Fatal("incomplete target accepted as applied")
		}
	})
	for _, mode := range []string{"existing tree", "existing binary", "source collision", "foreign scratch", "source scratch", "unsafe parent", "lost authority"} {
		t.Run("fresh/"+mode, func(t *testing.T) {
			targets, plan, input := artifactTargetsFixture(t)
			current := check
			switch mode {
			case "existing tree":
				targets.system.MkdirAll("var/lib/rancher/k3s", 0700)
			case "existing binary":
				targets.system.WriteFile("usr/local/bin/k3s", []byte("foreign"), 0755)
			case "source collision":
				targets.source.WriteFile("Engine/Deploy/k3s-install.sh", []byte("foreign"), 0600)
			case "foreign scratch":
				targets.system.WriteFile("usr/local/bin/.borealis-artifact-foreign", nil, 0600)
			case "source scratch":
				targets.source.WriteFile("Engine/Deploy/.borealis-artifact-foreign", nil, 0600)
			case "unsafe parent":
				targets.system.Chmod("var/lib", 0777)
			case "lost authority":
				current = func(context.Context) error { return ErrSessionAuthority }
			}
			if targets.fresh(ctx, plan, input, current) == nil || targets.publish(ctx, plan, input, current) == nil {
				t.Fatal("unsafe fresh state accepted")
			}
			if mode != "existing tree" && !artifactPathAbsent(targets.system, "var/lib/rancher/k3s") {
				t.Fatal("rejected admission created runtime paths")
			}
		})
	}
	for _, mode := range []string{"extra archive", "extra token", "changed archive", "unsafe binary", "extra scratch", "missing installer", "lost authority"} {
		t.Run("proof/"+mode, func(t *testing.T) {
			targets, plan, input := artifactTargetsFixture(t)
			if err := targets.publish(ctx, plan, input, check); err != nil {
				t.Fatal(err)
			}
			current := check
			switch mode {
			case "extra archive":
				targets.system.WriteFile("var/lib/rancher/k3s/agent/images/foreign.tar", nil, 0600)
			case "extra token":
				targets.system.WriteFile("var/lib/rancher/k3s/token", nil, 0600)
			case "changed archive":
				targets.system.WriteFile(plan.files[0].path, []byte("changed"), 0600)
			case "unsafe binary":
				targets.system.Chmod("usr/local/bin/k3s", 0777)
			case "extra scratch":
				targets.source.WriteFile("Engine/Deploy/.borealis-artifact-foreign", nil, 0600)
			case "missing installer":
				targets.source.Remove("Engine/Deploy/k3s-install.sh")
			case "lost authority":
				current = func(context.Context) error { return ErrSessionAuthority }
			}
			if targets.prove(ctx, plan, input, current) == nil {
				t.Fatal("incomplete or unsafe state proved complete")
			}
		})
	}
	t.Run("interrupted bytes retained fenced", func(t *testing.T) {
		targets, plan, input := artifactTargetsFixture(t)
		file := &plan.files[0]
		file.write = func(_ context.Context, out io.Writer, _ func(context.Context) error) error {
			out.Write([]byte("partial"))
			return ErrSessionAuthority
		}
		if targets.publish(ctx, plan, input, check) == nil {
			t.Fatal("interruption accepted")
		}
		pending := filepath.Join(filepath.Dir(file.path), prejoinArtifactPending(input, file.path))
		if _, err := targets.system.Lstat(pending); err != nil {
			t.Fatal("interruption evidence removed", err)
		}
		if !artifactPathAbsent(targets.system, file.path) || targets.prove(ctx, plan, input, check) == nil || targets.fresh(ctx, plan, input, check) == nil {
			t.Fatal("partial effects admitted")
		}
	})
}

func TestArchiveReservationBoundaries(t *testing.T) {
	ctx := context.Background()
	check := func(context.Context) error { return nil }
	for _, mode := range []string{"wrong size", "wrong mode", "linked", "foreign scratch", "wrong ordinal", "two reservations", "lost authority", "replaced", "changed"} {
		t.Run(mode, func(t *testing.T) {
			targets, plan, input := artifactTargetsFixture(t)
			if err := targets.directories(ctx, check); err != nil {
				t.Fatal(err)
			}
			f := plan.files[0]
			if mode == "wrong ordinal" {
				f = plan.files[1]
			}
			scratch := filepath.Join(filepath.Dir(f.path), prejoinArtifactPending(input, f.path))
			if mode == "foreign scratch" {
				scratch += "x"
			}
			zero := make([]byte, f.size)
			put := func(path string, b []byte) {
				t.Helper()
				if err := targets.system.WriteFile(path, b, 0600); err != nil {
					t.Fatal(err)
				}
			}
			put(scratch, zero)
			current := check
			switch mode {
			case "wrong size":
				put(scratch, zero[:len(zero)-1])
			case "wrong mode":
				if err := targets.system.Chmod(scratch, 0644); err != nil {
					t.Fatal(err)
				}
			case "linked":
				if err := targets.system.Link(scratch, "other"); err != nil {
					t.Fatal(err)
				}
			case "two reservations":
				put(filepath.Join(filepath.Dir(f.path), prejoinArtifactPending(input, plan.files[1].path)), zero)
			case "lost authority":
				current = func(context.Context) error { return ErrSessionAuthority }
			}
			prefix, err := targets.archivePrefix(ctx, plan, input, current)
			if mode == "replaced" || mode == "changed" {
				if err != nil || prefix.reserved == nil {
					t.Fatal("missing retained reservation", err)
				}
				if mode == "replaced" {
					if err := targets.system.Rename(scratch, "old"); err != nil {
						t.Fatal(err)
					}
				} else {
					zero[len(zero)-1] = 1
				}
				put(scratch, zero)
				err = targets.publishSuffix(ctx, plan, input, current, check, check, prefix)
			}
			if err == nil || !artifactPathAbsent(targets.system, f.path) || artifactPathAbsent(targets.system, scratch) {
				t.Fatal("unsafe continuation", err)
			}
		})
	}
}
