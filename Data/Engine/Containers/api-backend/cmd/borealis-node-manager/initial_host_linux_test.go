package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"crypto/sha256"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInitialMachineRefusesForeignCustody(t *testing.T) {
	name, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{strings.ToLower(name), strings.ToLower(name) + "-other"} {
		if boot, err := verifyInitialMachine(host, "not-the-machine"); err == nil || boot != "" {
			t.Fatal("foreign receipt trusted at startup")
		}
	}
}

func TestInitialHostDirectoryBoundary(t *testing.T) {
	path := strings.TrimPrefix(initialJournalPath, "/")
	parent := filepath.Dir(path)
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check := func(want bool) {
		t.Helper()
		if (installedFirstHost(root) != nil) != want {
			t.Fatal("wrong custody directory result", want)
		}
	}
	check(false)
	must(root.MkdirAll(parent, 0750))
	for _, name := range []string{defaultSecretPath, defaultRevisionPath} {
		must(root.WriteFile(strings.TrimPrefix(name, "/"), []byte("fixture"), 0600))
	}
	check(false)
	if err := proveBootstrapHostDirectory(root, parent, map[string]bool{filepath.Base(defaultSecretPath): false, filepath.Base(defaultRevisionPath): false}); err != nil {
		t.Fatal("prejoin inventory changed", err)
	}
	must(root.Mkdir(path, 0700))
	check(true)
	must(root.Chmod(path, 0750))
	check(false)
	must(root.Chmod(path, 0700))
	must(root.Chmod(parent, 0777))
	check(false)
	must(root.Chmod(parent, 0750))
	must(root.Rename(path, path+"-old"))
	must(root.Symlink(filepath.Base(path)+"-old", path))
	check(false)
}

// Hold the active publication until the promotion returns. Only the
// authenticated managed update may use the staged file during that interval.
func TestInitialHostPromotionReadback(t *testing.T) {
	m := manager{repoRoot: t.TempDir()}
	deploy, config := filepath.Join(m.repoRoot, "Engine", "Deploy"), t.TempDir()
	if err := os.MkdirAll(deploy, 0700); err != nil {
		t.Fatal(err)
	}
	old := clusterbootstrap.InitialIntent{Release: "dev-" + strings.Repeat("b", 64), Seed: clusterbootstrap.InstallationSeed{SourceSHA: strings.Repeat("a", 40)}}
	target, revision := "dev-"+strings.Repeat("c", 64), strings.Repeat("d", 40)
	active, staged := filepath.Join(deploy, "image-manifest.json"), filepath.Join(config, "image-manifest-"+target+".json")
	q := clusterbootstrap.VoterRequest{Release: old.Release}
	q.Revision = old.Seed.SourceSHA
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check := func(want string, oldController bool) {
		t.Helper()
		pin, raw, err := m.voterGeneration(old, q, revision, config)
		if want == "" {
			if err == nil {
				t.Fatal("unverified generation")
			}
			return
		}
		if err != nil || string(raw) != want || pin.manifest != sha256.Sum256(raw) || pin.release != target || pin.oldController != oldController || pin.intent != old {
			t.Fatal("wrong projected generation", pin.oldController, err)
		}
	}
	must(os.WriteFile(active, []byte("prior"), 0600))
	must(os.WriteFile(staged, []byte("candidate"), 0600))
	check("", false) // No update binding, manager has changed.
	q.TargetRelease, q.TargetSHA = target, revision
	check("", false)
	q.Operation, q.Attempt = "10000000-0000-4000-8000-000000000001", 1
	check("candidate", true)
	must(promoteDevelopmentGeneration(t.Context(), deploy, staged, func() error {
		q.Release, q.Revision = target, revision
		check("candidate", false)
		q.TargetRelease, q.TargetSHA = "", ""
		// Without the current update selection only the prior bytes are
		// visible, which the target's exact inventory must reject.
		check("prior", false)
		return nil
	}))
	q.Operation, q.Attempt = "", 0
	check("candidate", false)
	must(os.Remove(active))
	check("", false)
	must(os.Symlink(staged, active))
	check("", false)
}
