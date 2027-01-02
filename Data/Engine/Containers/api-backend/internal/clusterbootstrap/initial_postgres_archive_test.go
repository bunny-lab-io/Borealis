package clusterbootstrap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"strings"
	"testing"
)

func initialPostgresFixture(t *testing.T) (InitialPostgresArchive, *os.File) {
	t.Helper()
	// The outer alias carries the index digest, independently of archive order.
	_, index := externalFixture(t, "gzip")
	raw, p := externalFixtureReference(t, "gzip", PostgresImageRepository+"@"+index.IndexDigest)
	sum := sha256.Sum256(raw)
	expected := InitialPostgresArchive{p.Reference, p.ManifestDigest, p.ConfigDigest, hex.EncodeToString(sum[:]), int64(len(raw))}
	f, err := os.CreateTemp(t.TempDir(), "operand")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if _, err := f.Write(raw); err != nil {
		t.Fatal(err)
	}
	return expected, f
}

func TestInitialPostgresArchiveBinding(t *testing.T) {
	expected, f := initialPostgresFixture(t)
	ctx := context.Background()
	proof, err := InspectPostgresImageArchive(ctx, f, expected.ArchiveBytes, expected.Reference)
	if err != nil || !expected.Matches(proof) {
		t.Fatalf("native index proof failed: %v", err)
	}
	for _, field := range []string{"reference", "manifest", "config", "whole", "size"} {
		bad := expected
		switch field {
		case "reference":
			bad.Reference = PostgresImageRepository + "@" + expected.ManifestDigest
		case "manifest":
			bad.ManifestDigest = "sha256:" + strings.Repeat("a", 64)
		case "config":
			bad.ConfigDigest = expected.ManifestDigest
		case "whole":
			bad.ArchiveSHA256 = strings.Repeat("b", 64)
		case "size":
			bad.ArchiveBytes++
		}
		if bad.Matches(proof) {
			t.Fatal("mismatched binding accepted", field)
		}
	}
	check := func(context.Context) error { return nil }
	for _, fault := range []string{"alias", "size", "authority"} {
		bad := expected
		switch fault {
		case "alias":
			bad.Reference = "ghcr.io/cloudnative-pg/postgresql:latest"
		case "size":
			bad.ArchiveBytes--
		case "authority":
			check = func(context.Context) error { return ErrSessionAuthority }
		}
		if image, err := bad.Stage(ctx, t.TempDir(), f, check); err != ErrImageArchive || image != nil {
			t.Fatal("invalid initial input reached staging", fault)
		}
	}
}

func TestInitialPostgresArchiveStagingRoundTrip(t *testing.T) {
	expected, f := initialPostgresFixture(t)
	ctx := context.Background()
	parent := t.TempDir()
	current := func(context.Context) error { return nil }
	sender, err := expected.Stage(ctx, parent, f, current)
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	if _, err := sender.StorageDemand(ctx, current); err != nil {
		t.Fatal(err)
	}
	var wire bytes.Buffer
	if err := sender.WriteImage(ctx, &wire, current); err != nil {
		t.Fatal(err)
	}
	incoming, err := ReceivePostgresImage(ctx, parent, expected.Reference, &wire, current)
	if err != nil {
		t.Fatal(err)
	}
	defer incoming.Close()
	if !expected.Matches(incoming.Proof()) || wire.Len() != 0 {
		t.Fatal("received archive identity changed")
	}
	if incoming.WriteImage(ctx, io.Discard, func(context.Context) error { return ErrSessionAuthority }) == nil {
		t.Fatal("staged archive renewed authority")
	}
	if incoming.Close() != nil || sender.Close() != nil {
		t.Fatal("archive cleanup failed")
	}
	bad := expected
	bad.ManifestDigest = "sha256:" + strings.Repeat("b", 64)
	if image, err := bad.Stage(ctx, parent, f, current); err == nil || image != nil {
		t.Fatal("wrong platform pin accepted")
	}
	if _, err := f.WriteAt([]byte("x"), 0); err != nil {
		t.Fatal(err)
	}
	if image, err := expected.Stage(ctx, parent, f, current); err == nil || image != nil {
		t.Fatal("corrupt cache accepted")
	}
	if entries, err := os.ReadDir(parent); err != nil || len(entries) != 0 {
		t.Fatal("scratch retained")
	}
}
