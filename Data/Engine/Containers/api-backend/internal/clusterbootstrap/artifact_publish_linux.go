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
	case "input", "parents", "custody", "source", "scratch_open", "archive_prefix", "retained_file", "reservation_nonzero", "reserve", "copy", "sync", "staged_digest", "rename", "final_digest", "close":
		return true
	}
	return false
}

func publishPrejoinArtifactFile(ctx context.Context, root *os.Root, file prejoinArtifactFile, input string, check func(context.Context) error) (result error) {
	return publishPrejoinArtifactFileAt(ctx, root, file, file.path, input, check)
}

func publishPrejoinArtifactFileAt(ctx context.Context, root *os.Root, file prejoinArtifactFile, destination, input string, check func(context.Context) error) (result error) {
	return publishPrejoinArtifactFileGuarded(ctx, root, file, destination, input, check, check, check, nil)
}

// Full source-content proof belongs at publication boundaries. Per-chunk checks
// retain current authority/custody and pinned parents without rehashing the
// entire source archive/tree for every block of a multi-gigabyte artifact.
func publishPrejoinArtifactFileGuarded(ctx context.Context, root *os.Root, file prejoinArtifactFile, destination, input string, current, check, sourceProof func(context.Context) error, reserved os.FileInfo) (result error) {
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
	if !artifactPathAbsent(root, destination) || reserved == nil && !artifactPathAbsent(root, filepath.Join(parentPath, pending)) {
		return ErrImageArchive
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
	complete := false
	flags := os.O_CREATE | os.O_EXCL | os.O_RDWR | syscall.O_NOFOLLOW
	if reserved != nil {
		if destination != file.path || !artifactPathAbsent(root, destination) {
			return ErrImageArchive
		}
		info, verified, err := inspectArchiveScratch(ctx, parent, pending, file, boundary)
		if err != nil || !sameReservation(info, reserved) || boundary(ctx) != nil {
			return ErrImageArchive
		}
		complete = verified
		flags = os.O_RDWR | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	}
	f, err := parent.OpenFile(pending, flags, 0600)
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
	if reserved != nil {
		held, err := f.Stat()
		if err != nil || !sameReservation(held, reserved) || boundary(ctx) != nil {
			return ErrImageArchive
		}
	}
	// A fenced producer may have finished copying before losing authority.
	// Never rewrite a complete inode. Sync and prove it under the new fence
	// before the same no-replace publication used by a fresh writer.
	if !complete {
		if reserveImageFile(f, file.size) != nil {
			return ErrImageArchive
		}
		h := sha256.New()
		bounded := &artifactBoundedWriter{output: io.MultiWriter(f, h), remaining: file.size}
		stage = "copy"
		if write(ctx, bounded, boundary) != nil || bounded.remaining != 0 || hex.EncodeToString(h.Sum(nil)) != file.digest {
			return ErrImageArchive
		}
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

// The old producer must already be fenced. Size alone proves nothing because
// fallocate reserves the full archive before the first stream write.
func inspectArchiveScratch(ctx context.Context, root *os.Root, path string, file prejoinArtifactFile, check func(context.Context) error) (os.FileInfo, bool, error) {
	if filepath.Dir(file.path) != "var/lib/rancher/k3s/agent/images" || file.mode != 0600 || file.size < 1 || file.size > MaxImageArchiveBytes || imageBoundary(ctx, check) != nil {
		return nil, false, ErrImageArchive
	}
	info, err := root.Lstat(path)
	if err != nil || checkPrejoinArtifactFile(ctx, root, path, file, false) != nil {
		return nil, false, ErrImageArchive
	}
	f, err := root.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false, ErrImageArchive
	}
	defer f.Close()
	held, err := f.Stat()
	if err != nil || !sameReservation(info, held) {
		return nil, false, ErrImageArchive
	}
	h := sha256.New()
	empty := true
	var buf, zeros [32768]byte
	for left := file.size; left > 0; {
		b := buf[:min(left, int64(len(buf)))]
		if _, err := io.ReadFull(contextReader{ctx, f}, b); err != nil {
			return nil, false, ErrImageArchive
		}
		empty = empty && bytes.Equal(b, zeros[:len(b)])
		h.Write(b)
		left -= int64(len(b))
	}
	complete := hex.EncodeToString(h.Sum(nil)) == file.digest
	if !empty && !complete {
		return nil, false, errors.Join(ErrImageArchive, artifactPublicationCheck("reservation_nonzero"))
	}
	after, err := root.Lstat(path)
	if err != nil || !sameReservation(info, after) || imageBoundary(ctx, check) != nil {
		return nil, false, ErrImageArchive
	}
	return info, complete, nil
}
func sameReservation(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b) && a.Mode() == b.Mode() && a.Size() == b.Size() && a.Sys().(*syscall.Stat_t).Ctim == b.Sys().(*syscall.Stat_t).Ctim
}
