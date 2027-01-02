package clusterbootstrap

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

var (
	ErrMutationJournal    = errors.New("bootstrap mutation journal unavailable or inconsistent")
	ErrMutationBusy       = errors.New("another bootstrap executor holds the host mutation lock")
	ErrMutationUnknown    = errors.New("bootstrap mutation outcome requires read-only reconciliation")
	ErrMutationApplied    = errors.New("bootstrap mutation already recorded; verify current target state before continuing")
	ErrMutationFreshClaim = errors.New("retry of a proven absent mutation requires a new worker claim")
)

const mutationJournalName = "mutation.json"
const maxMutationJournalBytes = 32 << 10

type mutationRecord struct {
	Binding      SessionBinding   `json:"binding"`
	Executor     ExecutorIdentity `json:"executor"`
	InputSHA256  string           `json:"input_sha256"`
	ResultSHA256 string           `json:"result_sha256"`
	State        string           `json:"state"`
}

type mutationPastAttempt struct {
	Step   string         `json:"step"`
	Record mutationRecord `json:"record"`
}

type mutationState struct {
	Version int                       `json:"version"`
	Owner   SessionBinding            `json:"owner"`
	Source  Expected                  `json:"source"`
	Steps   map[string]mutationRecord `json:"steps"`
	History []mutationPastAttempt     `json:"history"`
}

// MutationJournal is a private, host-wide serialization and intent ledger.
// It does not select commands, approve takeover, or grant operation authority.
// Caller supplies a pre-existing private root and verifies live controller/
// target authority and actual host identity through Check at every boundary.
// The journal independently verifies actual supervision and prior executor
// quiescence; the lock alone does not prove this after process loss.
// The bootstrap CLI must not expose mutations until its fixed dispatcher and
// domain-specific reconciliation contracts are implemented.
type MutationJournal struct {
	mu        sync.Mutex
	root      *os.Root
	lock      *os.File
	state     mutationState
	check     func(context.Context) error
	failed    bool
	executor  ExecutorIdentity
	quiescent func(context.Context, ExecutorIdentity) error
}

func stableMutationBinding(b SessionBinding) SessionBinding {
	b.HolderID, b.Generation, b.OperationAttempt = "", 0, 0
	return b
}

func validMutationStep(step string) bool {
	switch step {
	case "stage_source", "prepare_runtime_identity", "prepare_identity_root", "install_identity", "prepare_host", "stage_images", "install_k3s", "configure_k3s", "start_k3s", "verify_images", "activate_identity", "join_cluster":
		return true
	}
	return false
}

func (s mutationState) valid() bool {
	if s.Version != 2 && s.Version != 3 && s.Version != 4 || s.Owner.Validate() != nil || s.Source.Validate() != nil || s.Steps == nil || s.History == nil || len(s.Steps) > 11 || len(s.History) > 16 {
		return false
	}
	pending := 0
	for step, r := range s.Steps {
		if !validMutationStep(step) || !r.Executor.valid() || r.Binding.Validate() != nil || stableMutationBinding(r.Binding) != stableMutationBinding(s.Owner) ||
			r.Binding.Generation > s.Owner.Generation || r.Binding.OperationAttempt > s.Owner.OperationAttempt || !digestPattern.MatchString(r.InputSHA256) {
			return false
		}
		switch r.State {
		case "intent":
			if r.ResultSHA256 != "" {
				return false
			}
			pending++
		case "applied", "not_applied":
			if !digestPattern.MatchString(r.ResultSHA256) {
				return false
			}
		default:
			return false
		}
	}
	continued, hostContinued := false, false
	for _, prior := range s.History {
		r := prior.Record
		if !validMutationStep(prior.Step) {
			return false
		}
		if r.State == "continued" {
			current, exists := s.Steps[prior.Step]
			partial := ""
			switch prior.Step {
			case "prepare_runtime_identity":
				partial = runtimeIdentityGroupOnlyDigest(r.InputSHA256)
			case "install_identity":
				if s.Version != 4 {
					return false
				}
				partial, hostContinued = identityPrefixDigest(r.InputSHA256), true
			case "stage_images":
				if s.Version != 4 {
					return false
				}
				partial, hostContinued = artifactPrefixDigest(r.InputSHA256), true
			case "prepare_host":
				if s.Version != 4 {
					return false
				}
				partial, hostContinued = prejoinHostConfiguredDigest(r.InputSHA256), true
				if r.ResultSHA256 == prejoinHostFirewallDigest(r.InputSHA256) || r.ResultSHA256 == prejoinHostFreshDigest(r.InputSHA256) || r.ResultSHA256 == prejoinHostRepositoryDigest(r.InputSHA256) {
					partial = r.ResultSHA256
				}
			}
			if s.Version < 3 || partial == "" || r.ResultSHA256 != partial ||
				!exists || current.InputSHA256 != r.InputSHA256 || current.Binding.Generation <= r.Binding.Generation || current.Binding.OperationAttempt < r.Binding.OperationAttempt || current.State == "not_applied" {
				return false
			}
			continued = true
		} else if r.State != "not_applied" {
			return false
		}
		if !r.Executor.valid() || r.Binding.Validate() != nil || stableMutationBinding(r.Binding) != stableMutationBinding(s.Owner) ||
			r.Binding.Generation >= s.Owner.Generation || r.Binding.OperationAttempt > s.Owner.OperationAttempt || !digestPattern.MatchString(r.InputSHA256) || !digestPattern.MatchString(r.ResultSHA256) {
			return false
		}
	}
	return pending <= 1 && (s.Version >= 3) == continued && (s.Version == 4) == hostContinued
}

// The initial host and the joining host serialize on the same lock. Passive
// observation must not create a lock file, even on an uninitialized host.
func lockMutationRoot(path string, create bool) (*os.Root, *os.File, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, nil, ErrMutationJournal
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil || abs != real {
		return nil, nil, ErrMutationJournal
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return nil, nil, ErrMutationJournal
	}
	info, err := root.Stat(".")
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		root.Close()
		return nil, nil, ErrMutationJournal
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() {
		root.Close()
		return nil, nil, ErrMutationJournal
	}
	var lock *os.File
	if create {
		lock, err = root.OpenFile("mutation.lock", os.O_RDWR|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	}
	if create && err == nil {
		// Establish exact permissions only for a file this call created. Never
		// repair permissions on an existing foreign/unsafe lock file.
		if lock.Chmod(0o600) != nil {
			lock.Close()
			root.Close()
			return nil, nil, ErrMutationJournal
		}
	} else if !create || errors.Is(err, os.ErrExist) {
		lock, err = root.OpenFile("mutation.lock", os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	}
	if err != nil {
		root.Close()
		return nil, nil, ErrMutationJournal
	}
	if !mutationFileValid(lock, 0) {
		lock.Close()
		root.Close()
		return nil, nil, ErrMutationJournal
	}
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		lock.Close()
		root.Close()
		return nil, nil, ErrMutationBusy
	}
	return root, lock, nil
}

func mutationFileValid(file *os.File, maxSize int64) bool {
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Size() > maxSize {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink == 1 && int(stat.Uid) == os.Geteuid()
}

// OpenMutationJournal never creates the root or follows symlinks. Production
// caller must supply its fixed root-owned mode0700 host journal directory.
// Tests use an isolated directory owned by the test process.
func OpenMutationJournal(ctx context.Context, path string, owner SessionBinding, source Expected, nonce string, check func(context.Context) error) (*MutationJournal, error) {
	return openMutationJournal(ctx, path, owner, source, check, func(ctx context.Context) (ExecutorIdentity, error) {
		return currentExecutor(ctx, nonce)
	}, observeExecutorQuiescent)
}

// Artifact sessions use their fixed longer runtime ceiling, while retaining
// identical watchdog, lease, exclusion and stopped-producer checks.
func OpenArtifactMutationJournal(ctx context.Context, path string, owner SessionBinding, source Expected, nonce string, check func(context.Context) error) (*MutationJournal, error) {
	return openMutationJournal(ctx, path, owner, source, check, func(ctx context.Context) (ExecutorIdentity, error) {
		return currentExecutorFor(ctx, nonce, true)
	}, observeExecutorQuiescent)
}

// Injectable observers stay package-private for isolated portable fixtures.
// Production always verifies actual supervision and kernel/manager quiescence.
func openMutationJournal(ctx context.Context, path string, owner SessionBinding, source Expected, check func(context.Context) error,
	current func(context.Context) (ExecutorIdentity, error), quiescent func(context.Context, ExecutorIdentity) error) (*MutationJournal, error) {
	if owner.Validate() != nil || source.Validate() != nil || check == nil || ctx.Err() != nil || check(ctx) != nil || ctx.Err() != nil {
		return nil, ErrSessionAuthority
	}
	if current == nil || quiescent == nil {
		return nil, ErrExecutorContainment
	}
	executor, err := current(ctx)
	if err != nil || !executor.valid() || ctx.Err() != nil {
		return nil, ErrExecutorContainment
	}
	checked := func(ctx context.Context) error {
		if ctx.Err() != nil || check(ctx) != nil || ctx.Err() != nil {
			return ErrSessionAuthority
		}
		actual, err := current(ctx)
		if err != nil || actual != executor || ctx.Err() != nil {
			return ErrExecutorContainment
		}
		return nil
	}
	root, lock, err := lockMutationRoot(path, true)
	if err != nil {
		return nil, err
	}
	j := &MutationJournal{root: root, lock: lock, check: checked, executor: executor, quiescent: quiescent}
	fail := func(err error) (*MutationJournal, error) { j.Close(); return nil, err }
	file, err := root.OpenFile(mutationJournalName, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		j.state = mutationState{Version: 2, Owner: owner, Source: source, Steps: map[string]mutationRecord{}, History: []mutationPastAttempt{}}
	} else {
		if err != nil {
			return fail(ErrMutationJournal)
		}
		if !mutationFileValid(file, maxMutationJournalBytes) {
			file.Close()
			return fail(ErrMutationJournal)
		}
		raw, readErr := io.ReadAll(io.LimitReader(file, maxMutationJournalBytes+1))
		closeErr := file.Close()
		if readErr != nil || closeErr != nil || len(raw) > maxMutationJournalBytes || json.Unmarshal(raw, &j.state) != nil || !j.state.valid() {
			return fail(ErrMutationJournal)
		}
		canonical, err := json.Marshal(j.state)
		if err != nil || string(canonical) != string(raw) {
			return fail(ErrMutationJournal)
		}
		old := j.state.Owner
		if j.state.Source != source || stableMutationBinding(old) != stableMutationBinding(owner) || owner.Generation < old.Generation || owner.OperationAttempt < old.OperationAttempt ||
			(owner.Generation == old.Generation && (owner.HolderID != old.HolderID || owner.OperationAttempt != old.OperationAttempt)) {
			return fail(ErrSessionAuthority)
		}
		j.state.Owner = owner
	}
	if err := j.persist(ctx); err != nil {
		return fail(err)
	}
	return j, nil
}

func (j *MutationJournal) authority(ctx context.Context) error {
	if j == nil || j.root == nil || j.failed || ctx.Err() != nil || j.check(ctx) != nil || ctx.Err() != nil {
		return ErrSessionAuthority
	}
	return nil
}

// persist uses a unique private temporary file, fsync, atomic rename and root
// directory fsync. An interrupted temporary is inert retained evidence; it
// cannot block the next owner or be mistaken for committed intent.
func (j *MutationJournal) persist(ctx context.Context) error {
	if j.authority(ctx) != nil {
		return ErrSessionAuthority
	}
	if !j.state.valid() {
		j.failed = true
		return ErrMutationJournal
	}
	raw, err := json.Marshal(j.state)
	if err != nil || len(raw) > maxMutationJournalBytes {
		j.failed = true
		return ErrMutationJournal
	}
	if err := publishJournalFile(ctx, j.root, mutationJournalName, raw, false, j.authority); err != nil {
		j.failed = true
		return err
	}
	return nil
}

// Only publish fixed, package-owned names inside a locked private root.
func publishJournalFile(ctx context.Context, root *os.Root, destination string, raw []byte, createOnly bool, check func(context.Context) error) error {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return ErrMutationJournal
	}
	temporary := "mutation-next-" + hex.EncodeToString(nonce[:])
	file, err := root.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return ErrMutationJournal
	}
	defer root.Remove(temporary)
	if file.Chmod(0o600) != nil {
		file.Close()
		return ErrMutationJournal
	}
	_, writeErr := file.Write(raw)
	syncErr := file.Sync()
	closeErr := file.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		return ErrMutationJournal
	}
	if check(ctx) != nil {
		return ErrSessionAuthority
	}
	if createOnly {
		dir, err := root.Open(".")
		if err != nil {
			return ErrMutationJournal
		}
		moveErr := unix.Renameat2(int(dir.Fd()), temporary, int(dir.Fd()), destination, unix.RENAME_NOREPLACE)
		closeErr := dir.Close()
		if moveErr != nil || closeErr != nil {
			return ErrMutationJournal
		}
	} else if root.Rename(temporary, destination) != nil {
		return ErrMutationJournal
	}
	directory, err := root.Open(".")
	if err != nil {
		return ErrMutationJournal
	}
	syncErr = directory.Sync()
	closeErr = directory.Close()
	if syncErr != nil || closeErr != nil {
		return ErrMutationJournal
	}
	return nil
}

// Apply runs only a fixed caller-owned mutation, synchronously while holding
// the host lock. Mutate must honor context and join all subprocesses before
// returning. Pass supplied lock file in each subprocess ExtraFiles. Never
// detach work or close this journal around an active child.
// Any error after durable intent remains outcome_unknown, even if launch was
// not acknowledged. Later calls cannot blindly replay it or skip past it.
func (j *MutationJournal) Apply(ctx context.Context, step, inputSHA256 string, mutate func(context.Context, *os.File) (string, error)) (string, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.applyLocked(ctx, step, inputSHA256, mutate)
}

// Caller holds mu for the complete transaction and any domain finalization.
func (j *MutationJournal) applyLocked(ctx context.Context, step, inputSHA256 string, mutate func(context.Context, *os.File) (string, error)) (string, error) {
	if j.authority(ctx) != nil {
		return "", ErrSessionAuthority
	}
	if !validMutationStep(step) || !digestPattern.MatchString(inputSHA256) || mutate == nil {
		return "", ErrMutationJournal
	}
	if previous, ok := j.state.Steps[step]; ok {
		if previous.InputSHA256 != inputSHA256 {
			return "", ErrMutationJournal
		}
		if previous.State == "applied" {
			return "", ErrMutationApplied
		}
		if previous.State != "not_applied" {
			return "", ErrMutationUnknown
		}
		if j.state.Owner.Generation <= previous.Binding.Generation {
			return "", ErrMutationFreshClaim
		}
		if len(j.state.History) >= 16 {
			return "", ErrMutationJournal
		}
	}
	for previousStep, previous := range j.state.Steps {
		if previousStep != step && previous.State != "applied" {
			return "", ErrMutationUnknown
		}
	}
	if err := j.priorExecutorsQuiescent(ctx); err != nil {
		return "", err
	}
	if previous, ok := j.state.Steps[step]; ok {
		j.state.History = append(j.state.History, mutationPastAttempt{Step: step, Record: previous})
	}
	j.state.Steps[step] = mutationRecord{Binding: j.state.Owner, Executor: j.executor, InputSHA256: inputSHA256, State: "intent"}
	if err := j.persist(ctx); err != nil {
		j.failed = true
		return "", err
	}
	return j.executeIntentLocked(ctx, step, mutate)
}

// Caller has just persisted the exact current executor's intent under mu.
// Ordinary application and the narrowly scoped account continuation share the
// same inherited-lock and durable completion boundary.
func (j *MutationJournal) executeIntentLocked(ctx context.Context, step string, mutate func(context.Context, *os.File) (string, error)) (string, error) {
	if j.authority(ctx) != nil {
		return "", ErrMutationUnknown
	}
	intent, exists := j.state.Steps[step]
	if !exists || intent.State != "intent" || intent.Binding != j.state.Owner || intent.Executor != j.executor || mutate == nil {
		return "", ErrMutationUnknown
	}
	// Pass a duplicate open-file description to every subprocess via ExtraFiles.
	// It retains the same flock if the parent dies. The fixed dispatcher must
	// also prove its process group/cgroup quiescent before absence reconciliation.
	syscall.ForkLock.RLock()
	descriptor, err := syscall.Dup(int(j.lock.Fd()))
	if err == nil {
		syscall.CloseOnExec(descriptor)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return "", ErrMutationUnknown
	}
	childLock := os.NewFile(uintptr(descriptor), "bootstrap-mutation-lock")
	defer childLock.Close()
	result, err := mutate(ctx, childLock)
	if err != nil || !digestPattern.MatchString(result) || j.authority(ctx) != nil {
		return "", ErrMutationUnknown
	}
	record := j.state.Steps[step]
	record.ResultSHA256, record.State = result, "applied"
	j.state.Steps[step] = record
	if j.persist(ctx) != nil {
		j.failed = true
		return "", ErrMutationUnknown
	}
	return result, nil
}

func (j *MutationJournal) priorExecutorsQuiescent(ctx context.Context) error {
	// Earlier successful callbacks in this same executor are synchronous and
	// must have joined their children. Every distinct prior executor, including
	// retained absence history, must independently be observed stopped.
	seen := map[ExecutorIdentity]bool{j.executor: true}
	prior := make([]mutationRecord, 0, len(j.state.Steps)+len(j.state.History))
	for _, record := range j.state.Steps {
		prior = append(prior, record)
	}
	for _, attempt := range j.state.History {
		prior = append(prior, attempt.Record)
	}
	for _, record := range prior {
		if !seen[record.Executor] {
			if j.quiescent(ctx, record.Executor) != nil || j.authority(ctx) != nil {
				return ErrMutationUnknown
			}
			seen[record.Executor] = true
		}
	}
	return nil
}

// Reconcile runs a read-only proof callback against actual target state while
// holding current authority and host lock. It may settle an uncertain intent,
// but cannot rewrite a definitive result. It never invokes a mutation callback.
func (j *MutationJournal) Reconcile(ctx context.Context, step, inputSHA256 string, prove func(context.Context) (string, error)) (string, error) {
	return j.reconcile(ctx, step, inputSHA256, prove, "applied")
}

// ReconcileAbsent requires a read-only proof that the exact requested effect
// did not occur. Only a later worker generation may retry; prior intent and
// absence proof remain in bounded history. A failed proof never enables replay.
func (j *MutationJournal) ReconcileAbsent(ctx context.Context, step, inputSHA256 string, prove func(context.Context) (string, error)) (string, error) {
	return j.reconcile(ctx, step, inputSHA256, prove, "not_applied")
}

func (j *MutationJournal) reconcile(ctx context.Context, step, inputSHA256 string, prove func(context.Context) (string, error), resolution string) (string, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.reconcileLocked(ctx, step, inputSHA256, prove, resolution)
}

// Caller holds mu for the complete proof and outcome persistence.
func (j *MutationJournal) reconcileLocked(ctx context.Context, step, inputSHA256 string, prove func(context.Context) (string, error), resolution string) (string, error) {
	if j.authority(ctx) != nil {
		return "", ErrSessionAuthority
	}
	record, ok := j.state.Steps[step]
	if !ok || record.InputSHA256 != inputSHA256 || prove == nil {
		return "", ErrMutationJournal
	}
	if record.State != "intent" && record.State != resolution {
		return "", ErrMutationJournal
	}
	// A running receiver cannot prove its own whole cgroup quiescent, even
	// after its main callback returned. Reconnect with a fresh executor first.
	if record.Executor == j.executor || j.quiescent(ctx, record.Executor) != nil || j.authority(ctx) != nil {
		return "", ErrMutationUnknown
	}
	result, err := prove(ctx)
	if err != nil || !digestPattern.MatchString(result) || j.quiescent(ctx, record.Executor) != nil || j.authority(ctx) != nil {
		return "", ErrMutationUnknown
	}
	if record.State != "intent" {
		if record.State != resolution || record.ResultSHA256 != result {
			return "", ErrMutationJournal
		}
		return result, nil
	}
	record.State, record.ResultSHA256 = resolution, result
	j.state.Steps[step] = record
	if j.persist(ctx) != nil {
		j.failed = true
		return "", ErrMutationUnknown
	}
	return result, nil
}

// Close blocks until an active mutation, reconciliation or domain release has
// returned. It does not erase outcomes or independently authorize cleanup.
func (j *MutationJournal) Close() error {
	if j == nil {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	var err error
	if j.lock != nil {
		err = j.lock.Close()
		j.lock = nil
	}
	if j.root != nil {
		err = errors.Join(err, j.root.Close())
		j.root = nil
	}
	return err
}
