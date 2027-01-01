package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"

	cb "borealis/api-backend/internal/clusterbootstrap"
)

const firstProgressHeader = "Borealis-Bootstrap-Progress"

var errFirstPending = errors.New("private first-host initialization pending")

// A diagnostic from this manager lifetime only. Neither it nor the final
// journal slot issues a grant or attests current application availability.
type firstProgress struct {
	Receipt     string
	UnlockUntil int64
	Completed   bool
}

// Record only successful, bound control responses. A passive observation
// of Ready can precede both SQL settlement and the projection readback.
func (m *manager) recordInitialProgress(q cb.InitialRequest, a cb.InitialAnswer) {
	h := m.installed
	if h == nil || q.Node != m.nodeName || q.Action != cb.CompleteInitial || a.Challenge != q.Challenge() || !q.Valid(time.Now()) {
		return
	}
	p := firstProgress{Receipt: a.Receipt, Completed: a.Stage == cb.ReadyInitial && !a.AwaitingUnlock}
	if (a.Stage == cb.ClaimedInitial || a.Stage == cb.FinalizingInitial) && a.AwaitingUnlock {
		p.UnlockUntil = q.Expires
	}
	h.noteProgress(p)
}

// A new manager starts with an empty diagnostic cache. Only the normal
// controller requests this singleton proof after it has read back both SQL
// completion and the projection. Acquisition-only traffic never qualifies.
func (m *manager) recordCompletedStartup(q cb.VoterRequest) {
	if m.installed != nil && q.Node == m.nodeName && len(q.Peers) == 0 && q.Operation == "" && !q.Acquisition && q.Valid(time.Now()) {
		m.installed.noteProgress(firstProgress{Receipt: q.Completion, Completed: true})
	}
}

func (h *installedInitialHost) noteProgress(p firstProgress) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.progress.Completed {
		h.progress = p
	}
}

// No token is sent to the installer. The diagnostic is confined to the
// verified local installer executable running as root on the Unix socket.
// Unprivileged health probes and action clients cannot request it.
func (m *manager) writeInitialProgress(w http.ResponseWriter, r *http.Request) {
	p := initialConnection(r.Context())
	if p != nil {
		defer p.close()
		if m.installed != nil && p.cred.Uid == 0 && p.cred.Gid == 0 && p.alive(r.Context()) {
			source, _ := os.Lstat(firstManager)
			exe, _ := os.Stat("/proc/" + strconv.Itoa(int(p.cred.Pid)) + "/exe")
			if sourceKubeletExecutableUnchanged(source, exe) {
				m.installed.mu.Lock()
				status := m.installed.progress
				m.installed.mu.Unlock()
				if p.alive(r.Context()) {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(status)
					return
				}
			}
		}
	}
	w.WriteHeader(http.StatusForbidden)
}

// The installer only observes after starting the previously registered
// manager. Its bounded wait never cancels controller takeover or gives the
// installer a second attempt at any sealed effect.
func (h *firstHost) startService(parent context.Context, p cb.InitialReceipt) error {
	pinned, err := os.Lstat(preparedManagerBinary)
	if err != nil || !p.Valid(h.intent) || !p.Reached(cb.BootstrapSeal) || h.check(parent) != nil ||
		verifyServingDevelopmentHelper(preparedManagerBinary, preparedManagerBinary, defaultRevisionPath, h.origin.ManagerSHA256, h.origin.Seed.SourceSHA) != nil {
		return cb.ErrSessionAuthority
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	started := false
	last, delay := "", time.Second
	for {
		state, err := h.observeService(ctx, &p, pinned, &started)
		if state != last || err != errFirstPending {
			log.Printf("first host node=%s operation=%s attempt=1 generation=%d checkpoint=%d handoff=%q elapsed=%s", h.origin.Node, h.origin.Seed.OperationID, h.origin.Seed.Generation, p.Sequence, state, time.Since(start))
			last, delay = state, time.Second
		}
		if err != errFirstPending {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: observer stopped (%v), last observation %s, installer remains sealed", errFirstPending, ctx.Err(), state)
		case <-time.After(delay):
			delay = min(2*delay, 5*time.Second)
		}
	}
}

func (h *firstHost) observeService(ctx context.Context, p *cb.InitialReceipt, pinned os.FileInfo, started *bool) (string, error) {
	cmd := exec.CommandContext(ctx, "/usr/bin/systemctl", "show", "--no-pager", "--all", "--property="+preparedManagerProperties, "--", defaultServiceName)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	raw, err := cmd.Output()
	if err != nil {
		return "systemd observation unavailable", errFirstPending
	}
	pid, err := firstServicePID(raw)
	if err == errFirstPending {
		return "manager changing state", err
	}
	if err != nil {
		return "manager failed or service registration rejected", err
	}
	installed, _ := os.Lstat(preparedManagerBinary)
	if !sourceKubeletExecutableUnchanged(pinned, installed) {
		return "installed executable changed", cb.ErrSessionAuthority
	}
	if pid == 0 {
		if *started || p.Reached(cb.InitialClaim) {
			return "manager inactive after startup, no resubmission", errFirstPending
		}
		// A re-entering installer can race a completed takeover. Check
		// the seal again and never start a manager for a runtime owner.
		current, e := cb.InspectInitialReceipt(ctx, initialJournalPath)
		if e == cb.ErrMutationBusy {
			return "manager checkpoint in progress", errFirstPending
		}
		if e == nil && current.Reached(cb.InitialClaim) {
			*started = true
			return "controller custody in progress", errFirstPending
		}
		if e != nil || *p != current || h.check(ctx) != nil {
			return "installation identity changed", cb.ErrSessionAuthority
		}
		*started = true
		cmd = exec.CommandContext(ctx, "/usr/bin/systemctl", "start", "--no-block", "--", defaultServiceName)
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
		if cmd.Run() != nil {
			return "start acknowledgement uncertain, reconciling", errFirstPending
		}
		return "manager start submitted", errFirstPending
	}
	*started = true
	status, err := firstServiceProgress(ctx, pid, pinned)
	if err != nil {
		return "manager progress unavailable", err
	}
	current, err := cb.InspectInitialReceipt(ctx, initialJournalPath)
	if err == cb.ErrMutationBusy || ctx.Err() != nil {
		return "controller checkpoint in progress", errFirstPending
	}
	if err != nil || !current.Valid(h.intent) || current.Sequence < p.Sequence {
		return "invalid handoff journal", cb.ErrMutationJournal
	}
	p.Sequence = current.Sequence
	if *p != current {
		return "sealed binding changed", cb.ErrSessionAuthority
	}
	state, err := status.handoff(*p)
	if err != errFirstPending && h.check(ctx) != nil {
		return "installation identity changed", cb.ErrSessionAuthority
	}
	return state, err
}

func (s firstProgress) handoff(p cb.InitialReceipt) (string, error) {
	if s.Completed || s.UnlockUntil > time.Now().UnixMilli() {
		raw, err := json.Marshal(p)
		matches := err == nil && s.Receipt == fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
		if s.Completed {
			if !matches || !p.Reached(cb.InitialReady) || s.UnlockUntil != 0 {
				return "completion binding rejected", cb.ErrSessionAuthority
			}
			return "controller handoff confirmed, operational health requires current evidence", nil
		}
		// A just-advanced slot supersedes an earlier unlock prompt. The
		// final slot can itself need unlock before SQL can settle.
		if matches && p.Reached(cb.InitialClaim) {
			return "restricted setup available", fmt.Errorf("%w: awaiting authorized Aegis initialization or unlock in restricted setup, controller continues automatically", errFirstPending)
		}
	}
	switch p.NativeStage() {
	case cb.SealedInitial:
		return "sealed, awaiting controller claim", errFirstPending
	case cb.ClaimedInitial:
		return "controller claimed, reconciling workloads", errFirstPending
	case cb.ReadyInitial:
		return "awaiting SQL and projection completion confirmation", errFirstPending
	}
	return "missing seal", cb.ErrSessionAuthority
}

func firstServicePID(raw []byte) (int, error) {
	if s, err := parsePreparedManagerUnit(string(raw)); err == nil && s.enabled && !s.reload && !s.absent {
		return s.pid, nil
	}
	props, err := bootstrapUnitProperties(raw, preparedManagerProperties)
	if err != nil || props["Id"] != defaultServiceName || props["LoadState"] != "loaded" || props["UnitFileState"] != "enabled" ||
		props["FragmentPath"] != preparedManagerUnit || props["DropInPaths"] != "" || props["NeedDaemonReload"] != "no" {
		return 0, cb.ErrSessionAuthority
	}
	if props["Job"] != "" || props["ActiveState"] == "activating" || props["ActiveState"] == "deactivating" {
		return 0, errFirstPending
	}
	if props["ActiveState"] == "failed" {
		return 0, errors.New("installed manager failed, inspect systemd service diagnostics")
	}
	return 0, cb.ErrSessionAuthority
}

func firstServiceProgress(ctx context.Context, pid int, pinned os.FileInfo) (firstProgress, error) {
	var none firstProgress
	socket, err := captureSourceSocketPath(ctx, "/", defaultSocketPath)
	if err != nil {
		return none, errFirstPending
	}
	defer socket.close()
	leaf := socket.nodes[len(socket.nodes)-1]
	if leaf.Mode != syscall.S_IFSOCK|0660 || leaf.UID != 0 || leaf.GID != actionRuntimeID {
		return none, errFirstPending
	}
	peer, err := connectSourceCSIPeer(ctx, socket)
	if err != nil {
		return none, errFirstPending
	}
	defer peer.close()
	if !peer.matchesBinding(defaultSocketPath) || peer.cred.Uid != 0 || peer.cred.Gid != 0 {
		return none, cb.ErrSessionAuthority
	}
	if int(peer.cred.Pid) != pid {
		return none, errFirstPending
	}
	out, err := readFirstProgress(ctx, peer.conn)
	exe, _ := os.Stat("/proc/" + strconv.Itoa(pid) + "/exe")
	if !peer.alive(ctx) || socket.recheckSocket(ctx, "/", defaultSocketPath) != nil {
		return none, errFirstPending
	}
	if !sourceKubeletExecutableUnchanged(pinned, exe) {
		return none, cb.ErrSessionAuthority
	}
	return out, err
}

func readFirstProgress(ctx context.Context, c net.Conn) (firstProgress, error) {
	var none, out firstProgress
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/healthz", nil)
	if err != nil || c.SetDeadline(deadline) != nil {
		return none, errFirstPending
	}
	req.Header.Set(firstProgressHeader, "1")
	req.Close = true
	if req.Write(c) != nil {
		return none, errFirstPending
	}
	response, err := http.ReadResponse(bufio.NewReader(io.LimitReader(c, 8<<10)), req)
	if err != nil {
		return none, errFirstPending
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 1024))
	if err != nil || ctx.Err() != nil {
		return none, errFirstPending
	}
	if response.StatusCode != http.StatusOK || json.Unmarshal(raw, &out) != nil {
		return none, cb.ErrSessionAuthority
	}
	encoded, _ := json.Marshal(out)
	if !bytes.Equal(raw, append(encoded, '\n')) {
		return none, cb.ErrSessionAuthority
	}
	return out, nil
}
