package clusterbootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

// VerifyRuntimeManifest checks the exact bounded artifact under the same
// protected file and directory custody required during publication. Callers
// hold the host journal across this check and the deployment using the file.
func (r PrejoinPreparationReceipt) VerifyRuntimeManifest(ctx context.Context, root *os.Root) error {
	if root == nil || !digestPattern.MatchString(r.RuntimeManifestSHA256) {
		return ErrImageArchive
	}
	info, err := root.Lstat(prejoinImageManifest)
	if err != nil || info.Size() > MaxImageInventoryBytes {
		return ErrImageArchive
	}
	return provePrejoinArtifactFile(ctx, root, prejoinImageManifest,
		prejoinArtifactFile{mode: 0600, size: info.Size(), digest: r.RuntimeManifestSHA256})
}

// WithPreparedAdmissionJournal reads the existing complete journal under its
// existing exclusive host lock. It never creates a file, takes over a claim or
// rewrites a journal. Settlement alone cannot authorize an action: callers own
// current operation authority and independent live host/identity observations.
func WithPreparedAdmissionJournal(ctx context.Context, path string, request PreparedAdmissionRequest, consume func(func(context.Context) error) error) (resultErr error) {
	encoded, err := EncodePreparedAdmissionRequest(request)
	if err != nil {
		return ErrMutationJournal
	}
	// Freeze slices/pointers before callbacks can mutate the caller's request.
	request, err = DecodePreparedAdmissionRequest(encoded)
	if err != nil {
		return ErrMutationJournal
	}
	return withSettledPreparation(ctx, path, func(state mutationState, steps [11]PreparationStepReceipt) bool {
		return state.Owner == request.Expected.Target && state.Source == request.Expected.Source && steps == request.Receipt.Steps
	}, consume)
}

// Both actions and passive voter reads pin the original host, exclusive lock
// and applied journal throughout consumption. Neither can create a journal.
func withSettledPreparation(ctx context.Context, path string, matches func(mutationState, [11]PreparationStepReceipt) bool, consume func(func(context.Context) error) error) (resultErr error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || consume == nil || ctx.Err() != nil {
		return ErrMutationJournal
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || real != path {
		return ErrMutationJournal
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return ErrMutationJournal
	}
	defer func() {
		if root.Close() != nil || ctx.Err() != nil {
			resultErr = ErrMutationJournal
		}
	}()
	info, err := root.Stat(".")
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return ErrMutationJournal
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(owner.Uid) != os.Geteuid() {
		return ErrMutationJournal
	}
	lock, err := root.OpenFile("mutation.lock", os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ErrMutationJournal
	}
	defer func() {
		if lock.Close() != nil {
			resultErr = ErrMutationJournal
		}
	}()
	if !mutationFileValid(lock, 0) {
		return ErrMutationJournal
	}
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return ErrMutationBusy
	}
	lockInfo, err := lock.Stat()
	if err != nil {
		return ErrMutationJournal
	}
	var mu sync.Mutex
	closed, failed := false, false
	var original os.FileInfo
	check := func(current context.Context) error {
		mu.Lock()
		defer mu.Unlock()
		fail := func() error { failed = true; return ErrMutationJournal }
		if closed || failed || ctx.Err() != nil || current.Err() != nil {
			return fail()
		}
		real, err := filepath.EvalSymlinks(path)
		now, statErr := os.Stat(path)
		currentLock, lockErr := root.Lstat("mutation.lock")
		if err != nil || real != path || statErr != nil || !os.SameFile(info, now) || now.Mode() != info.Mode() || lockErr != nil || !os.SameFile(lockInfo, currentLock) || !mutationFileValid(lock, 0) {
			return fail()
		}
		currentOwner, ok := now.Sys().(*syscall.Stat_t)
		if !ok || currentOwner.Uid != owner.Uid || currentOwner.Gid != owner.Gid {
			return fail()
		}
		file, err := root.OpenFile(mutationJournalName, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return fail()
		}
		if !mutationFileValid(file, maxMutationJournalBytes) {
			_ = file.Close()
			return fail()
		}
		fileInfo, statErr := file.Stat()
		raw, readErr := io.ReadAll(io.LimitReader(file, maxMutationJournalBytes+1))
		closeErr := file.Close()
		var state mutationState
		if statErr != nil || readErr != nil || closeErr != nil || len(raw) > maxMutationJournalBytes || json.Unmarshal(raw, &state) != nil || !state.valid() {
			return fail()
		}
		canonical, err := json.Marshal(state)
		if err != nil || !bytes.Equal(raw, canonical) || len(state.Steps) != len(preparationSteps) {
			return fail()
		}
		var steps [11]PreparationStepReceipt
		for i, name := range preparationSteps {
			step, ok := state.Steps[name]
			if !ok || step.State != "applied" {
				return fail()
			}
			steps[i] = PreparationStepReceipt{name, step.InputSHA256, step.ResultSHA256}
		}
		if !matches(state, steps) {
			return fail()
		}
		if original != nil && (!os.SameFile(original, fileInfo) || !original.ModTime().Equal(fileInfo.ModTime())) {
			return fail()
		}
		original = fileInfo
		return nil
	}
	defer func() { mu.Lock(); closed = true; mu.Unlock() }()
	if check(ctx) != nil {
		return ErrMutationJournal
	}
	err = consume(check)
	if final := check(ctx); final != nil {
		return errors.Join(err, final)
	}
	return err
}
