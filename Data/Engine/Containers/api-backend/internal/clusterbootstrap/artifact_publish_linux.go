package clusterbootstrap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// Only the journaled artifact transaction may call this after its fresh target
// preflight under both fences. Parent directories must already exist. The
// authority callback accepts the current writer's inert partial archive only;
// partial bytes never satisfy fresh admission or complete reconciliation.
// ArtifactPublicationFailure contains only a one-based index into the bound
// 37-file plan and a fixed native checkpoint. No filenames or child output.
type ArtifactPublicationFailure struct {
	ordinal int
	check   artifactPublicationCheck
}

func (e *ArtifactPublicationFailure) Error() string {
	return fmt.Sprintf("artifact_%02d_%s", e.ordinal, e.check)
}

func (e *ArtifactPublicationFailure) Unwrap() error { return ErrImageArchive }

type artifactPublicationCheck string

func (check artifactPublicationCheck) Error() string { return string(check) }

// A remote process cannot supply arbitrary stderr text to the operation log.
func ValidArtifactPublicationCode(code string) bool {
	if len(code) < 13 || !strings.HasPrefix(code, "artifact_") || code[11] != '_' {
		return false
	}
	n, err := strconv.Atoi(code[9:11])
	if err != nil || n < 1 || n > 37 || fmt.Sprintf("%02d", n) != code[9:11] {
		return false
	}
	switch code[12:] {
	case "input", "parents", "custody", "source", "scratch_open", "reserve", "copy", "sync", "staged_digest", "rename", "final_digest", "close":
		return true
	}
	return false
}

func publishPrejoinArtifactFile(ctx context.Context, root *os.Root, file prejoinArtifactFile, input string, check func(context.Context) error) (result error) {
	return publishPrejoinArtifactFileAt(ctx, root, file, file.path, input, check)
}

func publishPrejoinArtifactFileAt(ctx context.Context, root *os.Root, file prejoinArtifactFile, destination, input string, check func(context.Context) error) (result error) {
	return publishPrejoinArtifactFileGuarded(ctx, root, file, destination, input, check, check, check)
}

// Full source-content proof belongs at publication boundaries. Per-chunk checks
// retain current authority/custody and pinned parents without rehashing the
// entire source archive/tree for every block of a multi-gigabyte artifact.
func publishPrejoinArtifactFileGuarded(ctx context.Context, root *os.Root, file prejoinArtifactFile, destination, input string, current, check, sourceProof func(context.Context) error) (result error) {
	stage := artifactPublicationCheck("input")
	defer func() {
		if result != nil {
			result = errors.Join(result, stage)
		}
	}()
	if !digestPattern.MatchString(input) || file.write == nil || file.size < 1 || file.size > MaxImageArchiveBytes || !digestPattern.MatchString(file.digest) || file.mode != 0600 && file.mode != 0755 || imageBoundary(ctx, check) != nil {
		return ErrImageArchive
	}
	stage = "parents"
	parents, err := prejoinArtifactParents(root, destination)
	if err != nil {
		return ErrImageArchive
	}
	boundary := func(ctx context.Context) error {
		if imageBoundary(ctx, current) != nil {
			stage = "custody"
			return ErrSessionAuthority
		}
		current, err := prejoinArtifactParents(root, destination)
		if err != nil || !reflect.DeepEqual(parents, current) {
			stage = "parents"
			return ErrImageArchive
		}
		return nil
	}
	// One live custody check on each side of the source read. The right-hand
	// check pins the destination parents immediately before the filesystem effect.
	verifySource := func() error {
		stage = "custody"
		if imageBoundary(ctx, check) != nil || boundary(ctx) != nil {
			return ErrSessionAuthority
		}
		if sourceProof == nil {
			return nil
		}
		stage = "source"
		if sourceProof(ctx) != nil {
			return ErrImageArchive
		}
		stage = "custody"
		if imageBoundary(ctx, check) != nil || boundary(ctx) != nil {
			return ErrSessionAuthority
		}
		return nil
	}
	write := file.write
	// Source custody admits only complete installer/manifest scratch. These
	// two bounded files authenticate into memory before creating visible scratch,
	// so guarded streaming never needs to tolerate partial source-tree contents.
	if file.path == prejoinK3sInstaller || file.path == prejoinImageManifest {
		limit := int64(MaxImageInventoryBytes)
		if file.path == prejoinK3sInstaller {
			limit = 128 << 10
		}
		if file.size > limit {
			return ErrImageArchive
		}
		var buffer bytes.Buffer
		bounded := &artifactBoundedWriter{output: &buffer, remaining: file.size}
		if file.write(ctx, bounded, boundary) != nil || bounded.remaining != 0 {
			return ErrImageArchive
		}
		digest := sha256.Sum256(buffer.Bytes())
		if hex.EncodeToString(digest[:]) != file.digest {
			return ErrImageArchive
		}
		write = func(_ context.Context, out io.Writer, _ func(context.Context) error) error {
			_, err := io.Copy(out, bytes.NewReader(buffer.Bytes()))
			return err
		}
	}
	parentPath := filepath.Dir(destination)
	pending := prejoinArtifactPending(input, file.path)
	for _, path := range []string{destination, filepath.Join(parentPath, pending)} {
		if _, err := root.Lstat(path); !os.IsNotExist(err) {
			return ErrImageArchive
		}
	}
	parent, err := root.OpenRoot(parentPath)
	if err != nil {
		return ErrImageArchive
	}
	defer func() {
		if parent.Close() != nil {
			if result == nil {
				stage = "close"
			}
			result = ErrImageArchive
		}
	}()
	directory, err := parent.OpenFile(".", os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return ErrImageArchive
	}
	defer func() {
		if directory.Close() != nil {
			if result == nil {
				stage = "close"
			}
			result = ErrImageArchive
		}
	}()
	if verifySource() != nil {
		return ErrImageArchive
	}
	stage = "scratch_open"
	f, err := parent.OpenFile(pending, os.O_CREATE|os.O_EXCL|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return ErrImageArchive
	}
	defer func() {
		if f.Close() != nil {
			if result == nil {
				stage = "close"
			}
			result = ErrImageArchive
		}
	}()
	// Retain partial evidence on failure. No cleanup can erase an uncertain
	// durable intent or a complete retained file belonging to another producer.
	stage = "reserve"
	if reserveImageFile(f, file.size) != nil {
		return ErrImageArchive
	}
	h := sha256.New()
	bounded := &artifactBoundedWriter{output: io.MultiWriter(f, h), remaining: file.size}
	stage = "copy"
	if write(ctx, bounded, boundary) != nil || bounded.remaining != 0 || hex.EncodeToString(h.Sum(nil)) != file.digest {
		return ErrImageArchive
	}
	stage = "sync"
	if filepath.Dir(destination) == "var/lib/rancher/k3s/agent/images" && stampImportArchive(f) != nil {
		return ErrImageArchive
	}
	if f.Chmod(file.mode) != nil || f.Sync() != nil || boundary(ctx) != nil {
		return ErrImageArchive
	}
	stage = "staged_digest"
	staged, err := f.Stat()
	named, namedErr := parent.Lstat(pending)
	if err != nil || namedErr != nil || !os.SameFile(staged, named) || provePrejoinArtifactFile(ctx, root, filepath.Join(parentPath, pending), file) != nil {
		return ErrImageArchive
	}
	if verifySource() != nil {
		return ErrImageArchive
	}
	stage = "rename"
	if unix.Renameat2(int(directory.Fd()), pending, int(directory.Fd()), filepath.Base(destination), unix.RENAME_NOREPLACE) != nil || directory.Sync() != nil || boundary(ctx) != nil {
		return ErrImageArchive
	}
	stage = "final_digest"
	if provePrejoinArtifactFile(ctx, root, destination, file) != nil || verifySource() != nil {
		return ErrImageArchive
	}
	return nil
}

type artifactBoundedWriter struct {
	output    io.Writer
	remaining int64
}

func (w *artifactBoundedWriter) Write(raw []byte) (int, error) {
	if int64(len(raw)) > w.remaining {
		return 0, ErrImageArchive
	}
	n, err := w.output.Write(raw)
	w.remaining -= int64(n)
	return n, err
}
