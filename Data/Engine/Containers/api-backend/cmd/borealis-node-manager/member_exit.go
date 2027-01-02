package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const removalEtcdDir = "/var/lib/rancher/k3s/server/db/etcd"
const restartFence = "[Service]\nRestart=no\n"

type removalInvocation struct {
	PID        uint64 `json:"main_pid"`
	Invocation string `json:"invocation_id"`
	Start      uint64 `json:"start_ticks"`
}

type removalMarker struct {
	Witness removalWitness `json:"witness"`
	memberRemovalIdentity
	Service  removalInvocation `json:"original_service"`
	Disabled bool              `json:"service_disabled"`
}

func originalService(ctx context.Context, command memberRemovalRun) (removalInvocation, error) {
	raw, err := command(ctx, "", "systemctl", "show", "k3s.service", "--property=Id,MainPID,InvocationID,ActiveState,SubState", "--no-pager")
	svc, parseErr := parseSourceKubeletService([]byte(raw))
	if err != nil || parseErr != nil {
		return removalInvocation{}, errors.New("cannot establish active k3s.service invocation")
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", svc.pid))
	ticks, tickErr := sourceKubeletStart(stat, svc.pid)
	if err != nil || tickErr != nil {
		return removalInvocation{}, errors.New("cannot establish k3s.service start identity")
	}
	return removalInvocation{svc.pid, svc.invocation, ticks}, nil
}

// The manager runs as root. Reject links, unexpected owners, special files
// and relaxed modes even when the final component has the expected name.
func readFenceEvidence(path string, mode uint32) ([]byte, error) {
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{Flags: unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK, Resolve: unix.RESOLVE_NO_SYMLINKS})
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Uid != uint32(os.Geteuid()) || st.Nlink != 1 || st.Mode != unix.S_IFREG|mode || st.Size > 16384 {
		return nil, errors.New("unsafe removal evidence file")
	}
	return io.ReadAll(io.LimitReader(f, 16385))
}

func verifyNativeRemoval(dir, member string, removed bool) error {
	name, err := readFenceEvidence(filepath.Join(dir, "name"), 0600)
	if err != nil || strings.TrimSuffix(string(name), "\n") != member {
		return errors.New("local etcd name differs from fenced member")
	}
	path := filepath.Join(dir, "tombstone")
	if !removed {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return errors.New("expected no prior etcd tombstone")
		}
		return nil
	}
	// Embedded K3s writes this empty file on ErrMemberRemoved. A missing
	// Node, expired lease, failed health probe or network outage is insufficient.
	tombstone, err := readFenceEvidence(path, 0600)
	if err != nil || len(tombstone) != 0 {
		return errors.New("permanent etcd removal unconfirmed")
	}
	return nil
}

func verifyRestartFence(ctx context.Context, command memberRemovalRun, dropIn string) error {
	data, err := readFenceEvidence(dropIn, 0644)
	if err != nil || string(data) != restartFence {
		return errors.New("removal restart drop-in missing or changed")
	}
	for _, check := range []struct{ key, want string }{{"Restart", "no"}, {"UnitFileState", "disabled"}} {
		out, err := command(ctx, "", "systemctl", "show", "--property="+check.key, "--value", "k3s.service")
		if err != nil || strings.TrimSpace(out) != check.want {
			return fmt.Errorf("k3s.service expected %s=%s", check.key, check.want)
		}
	}
	return nil
}

func loadRemovalMarker(path, node string) (removalMarker, error) {
	var marker removalMarker
	raw, err := readFenceEvidence(path, 0600)
	if err != nil {
		return marker, err
	}
	var params map[string]any
	if json.Unmarshal(raw, &marker) != nil || json.Unmarshal(raw, &params) != nil || !marker.Disabled {
		return marker, errors.New("incomplete local removal fence")
	}
	identity, err := removalIdentity(params, node)
	if err != nil || identity != marker.memberRemovalIdentity {
		return marker, errors.New("invalid local removal identity")
	}
	return marker, nil
}

// No RPC accepts a signal or process identifier. Pin the task before
// re-observing systemd and procfs so PID reuse cannot redirect SIGTERM.
func requestRemovedServiceExit(ctx context.Context, marker removalMarker, command memberRemovalRun, markerPath, dropIn, dir string) error {
	live, err := originalService(ctx, command)
	if err != nil || live != marker.Service {
		return errors.New("original active K3s invocation unavailable or replaced")
	}
	fd, err := unix.PidfdOpen(int(live.PID), 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := verifyRestartFence(ctx, command, dropIn); err != nil {
		return err
	}
	if err := verifyNativeRemoval(dir, marker.EtcdMemberName, true); err != nil {
		return err
	}
	current, err := loadRemovalMarker(markerPath, marker.NodeName)
	if err != nil || current != marker {
		return errors.New("durable removal fence changed")
	}
	live, err = originalService(ctx, command)
	if err != nil || live != marker.Service || !pidfdAlive(ctx, fd, unix.Poll) {
		return errors.New("original K3s invocation no longer confirmed")
	}
	if err := unix.PidfdSendSignal(fd, unix.SIGTERM, nil, 0); err != nil {
		return err
	}
	log.Printf("local removal operation=%s target=%s graceful K3s exit requested pid=%d", marker.OperationID, marker.NodeName, live.PID)
	polls := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	deadline := time.Now().Add(30 * time.Second)
	for ctx.Err() == nil && time.Now().Before(deadline) {
		n, err := unix.Poll(polls, 250)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return fmt.Errorf("observe original K3s exit: %w", err)
		}
		if n == 1 && polls[0].Revents&unix.POLLIN != 0 {
			return nil
		}
		if n != 0 {
			break
		}
	}
	return errors.New("SIGTERM sent but K3s exit unconfirmed; inspect the removed Engine")
}

func (m *manager) monitorRemoval(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-m.removalArmed:
	}
	marker, err := loadRemovalMarker(memberFencePath, m.nodeName)
	if err != nil {
		log.Printf("local removal monitor unavailable: %v", err)
		return
	}
	if !marker.Witness.valid() {
		return
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil || strings.TrimSpace(string(boot)) != marker.Witness.Boot {
		return
	}
	start := time.Now()
	log.Printf("local removal operation=%s target=%s waiting for permanent etcd removal", marker.OperationID, m.nodeName)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if _, err := os.Lstat(filepath.Join(removalEtcdDir, "tombstone")); !errors.Is(err, os.ErrNotExist) {
			m.memberLifecycle.Lock()
			check, cancel := context.WithTimeout(ctx, 40*time.Second)
			err = requestRemovedServiceExit(check, marker, run, memberFencePath, memberFenceDropIn, removalEtcdDir)
			cancel()
			m.memberLifecycle.Unlock()
			log.Printf("local removal operation=%s target=%s original K3s exit confirmed=%t elapsed=%s error=%v", marker.OperationID, m.nodeName, err == nil, time.Since(start), err)
			retireRemovedWorkloads(ctx, marker)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
