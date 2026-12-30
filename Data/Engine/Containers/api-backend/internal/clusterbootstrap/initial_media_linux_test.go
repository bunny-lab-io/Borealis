//go:build borealis_c2

package clusterbootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The optional retained generation supplies actual catalog and operand bytes.
// The regular test uses tiny object controls without manufacturing authority.
func TestInitialMediaPlan(t *testing.T) {
	if path := os.Getenv("BOREALIS_TEST_INITIAL_PLAN"); path != "" {
		c, _, err := ReadDevelopmentCatalog(path, os.Getenv("BOREALIS_TEST_INITIAL_RELEASE"), os.Getenv("BOREALIS_TEST_INITIAL_SOURCE"), "bunny-lab-io/Borealis")
		if err != nil {
			t.Fatal(err)
		}
		if err := c.VerifyFirstBoot(context.Background(), path, os.Getenv("BOREALIS_TEST_INITIAL_PLAN_SHA256")); err != nil {
			t.Fatal(err)
		}
	}
	c := &DevelopmentCatalog{expected: Expected{Repository: "org/Borealis", Release: "dev-" + strings.Repeat("b", 64), SourceSHA: strings.Repeat("d", 40)}, sourceTree: strings.Repeat("e", 40),
		assets: map[string]DevelopmentAsset{ImageInventoryName: {SHA256: developmentHash([]byte("catalog")), Bytes: 7}}}
	makePlan := func() []byte {
		doc := map[string]string{"repository": c.expected.Repository, "tree": c.SourceTree(), "revision": c.expected.SourceSHA, "channel": "development", "release": c.expected.Release}
		var suites [][]any
		for _, suite := range []string{"noble", "resolute"} {
			p, d, err := HostPackagePlanForSuite(suite)
			if err != nil {
				t.Fatal(err)
			}
			suites = append(suites, []any{suite, d, len(p.Packages)})
		}
		obj := func(v string) initialMediaObject {
			return initialMediaObject{developmentHash([]byte(v)), int64(len(v))}
		}
		m := map[string]initialMediaObject{ImageInventoryName: obj("catalog"), initialQuorumOverlay: obj("role"), postgresArchiveName: obj("operand")}
		raw, err := json.Marshal(map[string]any{"root": doc, "overlay": m[initialQuorumOverlay].SHA256, "objects": m, "suites": suites})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	raw := makePlan()
	inputs, err := c.initialMedia(raw)
	if err != nil || len(inputs) != 2 {
		t.Fatal("supplied inputs", err)
	}
	for _, bad := range []string{c.sourceTree, c.expected.SourceSHA, c.expected.Release, developmentHash([]byte("catalog")), developmentHash([]byte("role")), initialQuorumOverlay, postgresArchiveName, "noble", "resolute"} {
		wrong := bytes.Replace(raw, []byte(bad), []byte("other"), 1)
		if bytes.Equal(wrong, raw) {
			t.Fatal("missing control", bad)
		}
		if _, err := c.initialMedia(wrong); err == nil {
			t.Fatal("accepted changed identity", bad)
		}
	}
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for name, content := range map[string]string{initialQuorumOverlay: "role", postgresArchiveName: "operand"} {
		file := filepath.Base(name)
		check := func(want bool) {
			t.Helper()
			if err := inputs[name].verify(context.Background(), root, file); (err == nil) != want {
				t.Fatal(file, want, err)
			}
		}
		check(false)
		write := func(body string) {
			t.Helper()
			if err := root.WriteFile(file, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
		write(content)
		check(true)
		write(strings.Repeat("_", len(content)))
		check(false)
		write(content + "x")
		check(false)
		if err := root.Rename(file, "old-"+file); err != nil {
			t.Fatal(err)
		}
		if err := root.Symlink("old-"+file, file); err != nil {
			t.Fatal(err)
		}
		check(false)
	}
}
