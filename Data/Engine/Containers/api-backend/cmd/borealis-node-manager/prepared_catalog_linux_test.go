//go:build borealis_c2

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	cb "borealis/api-backend/internal/clusterbootstrap"
)

// Public metadata only, same release on both sides. Never starts a service.
func TestPreparedMemberCatalog(t *testing.T) {
	src := os.Getenv("BOREALIS_TEST_MEMBER_CATALOG")
	if src == "" || os.Geteuid() != 0 {
		t.Skip("isolated root and verified public catalog required")
	}
	release := os.Getenv("BOREALIS_TEST_INITIAL_RELEASE")
	c, raw, err := cb.ReadDevelopmentCatalog(src, release, os.Getenv("BOREALIS_TEST_INITIAL_SOURCE"), "bunny-lab-io/Borealis")
	if err != nil {
		t.Fatal(err)
	}
	m, err := readBootstrapManifest(src, c)
	if err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		raw, err := os.ReadFile(filepath.Join(src, release, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	proof := cb.MemberCatalog{Source: c.Expected(), Manifest: string(raw), Bootstrap: read("bootstrap/" + cb.ManifestName), Images: read("image/" + cb.ImageInventoryName)}
	local := t.TempDir()
	root, err := os.OpenRoot(local)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	ok := func() error { return nil }
	publish := func(p cb.MemberCatalog, create bool) error {
		return preparedCatalog(context.Background(), root, p, m.ManagerSHA256(), actionRuntimeID, create, ok)
	}
	tampered := proof
	tampered.Images += " "
	if publish(tampered, true) == nil || publish(proof, false) == nil || !bootstrapDockerPathAbsent(root, "var") {
		t.Fatal("changed metadata mutated destination")
	}
	if err := publish(proof, true); err != nil {
		t.Fatal(err)
	}
	if publish(proof, true) == nil || publish(proof, false) != nil {
		t.Fatal("fresh activation reused existing files or exact recovery failed")
	}
	dest := filepath.Join(local, voterCatalogPath)
	checked, _, err := cb.ReadDevelopmentCatalog(dest, release, c.Expected().SourceSHA, c.Expected().Repository)
	if err != nil || checked.Expected() != c.Expected() {
		t.Fatal("catalog", err)
	}
	if mm, err := readBootstrapManifest(dest, checked); err != nil || mm.ManagerSHA256() != m.ManagerSHA256() {
		t.Fatal("manager", err)
	}
	if _, err := checked.ReadImageInventory(dest); err != nil {
		t.Fatal("images", err)
	}
	if err := os.WriteFile(filepath.Join(dest, release, "extra"), []byte("foreign"), 0600); err != nil || publish(proof, false) == nil {
		t.Fatal("foreign metadata accepted")
	}
	if source := os.Getenv("BOREALIS_TEST_MEMBER_MANAGER"); source != "" {
		bin, err := os.Open(source)
		if err != nil {
			t.Fatal(err)
		}
		defer bin.Close()
		st, err := bin.Stat()
		if err != nil {
			t.Fatal(err)
		}
		pin := &bootstrapExecutablePin{file: bin, info: st, digest: m.ManagerSHA256(), catalog: &proof}
		defer pin.installed.close()
		dir := t.TempDir()
		for _, d := range []string{"usr/local/sbin", "etc/systemd/system", "run"} {
			if err := os.MkdirAll(filepath.Join(dir, d), 0755); err != nil {
				t.Fatal(err)
			}
		}
		host, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer host.Close()
		check := func(create bool) error {
			return preparedManagerFiles(t.Context(), host, pin, "[Service]\n", c.Expected().SourceSHA, actionRuntimeID, create, ok)
		}
		if err := check(true); err != nil {
			t.Fatal(err)
		}
		if err := check(false); err != nil {
			t.Fatal(err)
		}
		if preparedManagerConfiguration(host, actionRuntimeID, false) || !preparedManagerConfiguration(host, actionRuntimeID, true) {
			t.Fatal("unexpected catalog opt-in")
		}
		token := filepath.Join(dir, defaultSecretPath)
		before, err := os.Stat(token)
		if err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(dir, preparedCatalogMarker().path)
		if err := os.Chmod(marker, 0644); err != nil || !errors.Is(check(false), errBootstrapSource) || check(true) == nil {
			t.Fatal("foreign metadata adopted")
		}
		after, err := os.Stat(token)
		if err != nil || !os.SameFile(before, after) {
			t.Fatal("manager identity replaced")
		}
	}

}
