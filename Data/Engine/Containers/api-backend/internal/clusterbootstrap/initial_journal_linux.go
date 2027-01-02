package clusterbootstrap

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// InitialJournal holds the native mutation lock for one decision. Initial
// ownership has no joining SSH session. Keep its bounded, create-only records
// distinct from the joining journal, under the same filesystem protections.
type InitialJournal struct {
	root     *os.Root
	lock     *os.File
	path     string
	sequence int
}

const maxInitialReceipts = 32

func initialName(n int) string { return fmt.Sprintf("initial-%02d.json", n) }

// WithInitialJournal never creates its root. The native executor supplies
// a fixed protected host path, never a caller-selected directory. Only the
// first authorized installer may establish the lock. The caller must join
// all callbacks and settle outstanding effects before relinquishing custody.
func WithInitialJournal(ctx context.Context, path string, create bool, run func(*InitialJournal, int) error) (result error) {
	if ctx.Err() != nil || run == nil || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return ErrMutationJournal
	}
	root, lock, err := lockMutationRoot(path, create)
	if err != nil {
		return err
	}
	defer func() {
		a, b := lock.Close(), root.Close()
		if a != nil || b != nil || ctx.Err() != nil {
			result = errors.Join(result, ErrMutationJournal)
		}
	}()
	j := &InitialJournal{root: root, lock: lock, path: path}
	if j.Check(ctx) != nil {
		return ErrMutationJournal
	}
	dir, err := root.Open(".")
	if err != nil {
		return ErrMutationJournal
	}
	// Ignore interrupted, unpublished temporaries. Reject gaps and unrelated
	// ownership instead of adopting an apparently empty or earlier checkpoint.
	entries, readErr := dir.ReadDir(256)
	closeErr := dir.Close()
	if (readErr != nil && !errors.Is(readErr, io.EOF)) || len(entries) >= 256 || closeErr != nil {
		return ErrMutationJournal
	}
	names := make(map[string]bool)
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() {
			return ErrMutationJournal
		}
		if suffix, temp := strings.CutPrefix(name, "mutation-next-"); temp {
			if _, err := hex.DecodeString(suffix); len(suffix) != 32 || err != nil {
				return ErrMutationJournal
			}
			continue
		}
		if name == "mutation.lock" {
			continue
		}
		names[name] = true
	}
	if len(names) > maxInitialReceipts {
		return ErrMutationJournal
	}
	for i := 1; i <= len(names); i++ {
		if !names[initialName(i)] {
			return ErrMutationJournal
		}
	}
	j.sequence = len(names)
	return run(j, j.sequence)
}

// Record reads an already published slot under custody. No follow, adoption
// or repair of untrusted records, including a stale intent or controller seal.
func (j *InitialJournal) Record(n int) ([]byte, error) {
	if n < 1 || n > j.sequence {
		return nil, ErrMutationJournal
	}
	f, err := j.root.OpenFile(initialName(n), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, ErrMutationJournal
	}
	if !mutationFileValid(f, maxMutationJournalBytes) {
		f.Close()
		return nil, ErrMutationJournal
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, maxMutationJournalBytes+1))
	closeErr := f.Close()
	if readErr != nil || closeErr != nil || len(raw) == 0 || len(raw) > maxMutationJournalBytes {
		return nil, ErrMutationJournal
	}
	return raw, nil
}

// Check rejects displaced lock files and directory substitution immediately
// before a conditional write, including use after the owning callback exits.
func (j *InitialJournal) Check(ctx context.Context) error {
	if ctx.Err() != nil || !mutationFileValid(j.lock, 0) {
		return ErrMutationJournal
	}
	path, err := filepath.EvalSymlinks(j.path)
	info, statErr := os.Stat(j.path)
	root, rootErr := j.root.Stat(".")
	lock, lockErr := j.root.Lstat("mutation.lock")
	held, heldErr := j.lock.Stat()
	if err != nil || path != j.path || statErr != nil || rootErr != nil || lockErr != nil || heldErr != nil || !os.SameFile(root, info) || info.Mode().Perm() != 0700 || !os.SameFile(lock, held) {
		return ErrMutationJournal
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(owner.Uid) != os.Geteuid() {
		return ErrMutationJournal
	}
	return nil
}

// Advance commits one immutable receipt. A lost directory sync result leaves
// the outcome uncertain. Re-open and read back before any further effect.
func (j *InitialJournal) Advance(ctx context.Context, raw []byte, check func(context.Context) error) error {
	if j.sequence >= maxInitialReceipts || len(raw) == 0 || len(raw) > maxMutationJournalBytes || check == nil || j.Check(ctx) != nil {
		return ErrMutationJournal
	}
	guard := func(ctx context.Context) error {
		if check(ctx) != nil || j.Check(ctx) != nil {
			return ErrSessionAuthority
		}
		return nil
	}
	if err := publishJournalFile(ctx, j.root, initialName(j.sequence+1), raw, true, guard); err != nil {
		return err
	}
	j.sequence++
	return nil
}
