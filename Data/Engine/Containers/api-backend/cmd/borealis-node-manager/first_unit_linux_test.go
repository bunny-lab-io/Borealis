package main

import (
	"os"
	"testing"
)

func TestFirstUnitInterruptedScratch(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	file := bootstrapHostFile{path: "k3s.service", mode: 0644, data: []byte("unit")}
	const op = "4095088b-6526-47af-bccc-16a8a7137bda"
	// Preserve a completed scratch inode to emulate death just before rename.
	var retained string
	err = publishFirstUnit(root, file, op, func() error {
		entries, err := os.ReadDir(dir)
		if err == nil && len(entries) == 1 && entries[0].Name() != file.path {
			retained = entries[0].Name()
			if err := root.Link(retained, "retained"); err != nil {
				return err
			}
			return errBootstrapSource
		}
		return err
	})
	if err == nil || retained == "" || root.Rename("retained", retained) != nil {
		t.Fatal("expected interrupted scratch")
	}
	check := func() error { return nil }
	if err := publishFirstUnit(root, file, op, check); err != nil {
		t.Fatal(err)
	}
	if err := proveBootstrapHostFile(root, file); err != nil {
		t.Fatal(err)
	}
	before, err := root.Lstat(retained)
	if err != nil || publishFirstUnit(root, file, op, check) == nil {
		t.Fatal("replaced existing unit")
	}
	after, err := root.Lstat(retained)
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("modified retained scratch")
	}
}
