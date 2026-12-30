package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
