package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const removalRuntime = "/run/k3s/containerd/io.containerd.runtime.v2.task/k8s.io"

var removalContainerID = regexp.MustCompile(`^[0-9a-f]{64}$`)
var removalShim = regexp.MustCompile(`^/var/lib/rancher/k3s/data/[0-9a-f]{64}/bin/containerd-shim-runc-v2$`)

type removalTask struct {
	ID      string
	Sandbox bool
	PID     int
	Start   uint64
}

// Consider only OCI init tasks belonging to the embedded K3s runtime.
// A process name, a PID file or membership of kubepods alone proves nothing.
func identifyRemovalTask(id string, pid int, annotations map[string]string, cgroup, shim string, argv []byte) (removalTask, error) {
	task := removalTask{ID: id, PID: pid}
	uid := annotations["io.kubernetes.cri.sandbox-uid"]
	sandbox := annotations["io.kubernetes.cri.sandbox-id"]
	kind := annotations["io.kubernetes.cri.container-type"]
	task.Sandbox = kind == "sandbox"
	if pid < 2 || !removalContainerID.MatchString(id) || !removalContainerID.MatchString(sandbox) || !clusterUUIDPattern.MatchString(uid) ||
		(!task.Sandbox && kind != "container") || task.Sandbox != (sandbox == id) || !removalShim.MatchString(shim) {
		return task, errors.New("unverified K3s task or sandbox identity")
	}
	want := strings.Join([]string{shim, "-namespace", "k8s.io", "-id", sandbox, "-address", "/run/k3s/containerd/containerd.sock", ""}, "\x00")
	if !bytes.Equal(argv, []byte(want)) || !strings.HasPrefix(cgroup, "0::/kubepods.slice/") ||
		!strings.HasSuffix(cgroup, "-pod"+strings.ReplaceAll(uid, "-", "_")+".slice/cri-containerd-"+id+".scope\n") {
		return task, errors.New("K3s shim or pod cgroup mismatch")
	}
	return task, nil
}

func readRemovalTask(id string) (removalTask, error) {
	var task removalTask
	if !removalContainerID.MatchString(id) {
		return task, errors.New("unexpected K3s task directory")
	}
	dir := filepath.Join(removalRuntime, id)
	raw, err := readFenceEvidence(filepath.Join(dir, "init.pid"), 0644)
	pid, e := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 31)
	if err != nil || e != nil || pid < 2 {
		return task, errors.New("K3s init PID unavailable")
	}
	path := filepath.Join(dir, "config.json")
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{Flags: unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK, Resolve: unix.RESOLVE_NO_SYMLINKS})
	if err != nil {
		return task, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	var config struct{ Annotations map[string]string }
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Uid != 0 || st.Nlink != 1 || st.Mode != unix.S_IFREG|0644 || st.Size > 2<<20 || json.NewDecoder(io.LimitReader(f, 2<<20)).Decode(&config) != nil {
		return task, errors.New("unsafe K3s runtime descriptor")
	}
	root := fmt.Sprintf("/proc/%d/", pid)
	stat, err := os.ReadFile(root + "stat")
	ticks, e := sourceKubeletStart(stat, uint64(pid))
	fields := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
	if err != nil || e != nil || len(fields) < 2 {
		return task, errors.New("K3s task start identity unavailable")
	}
	parent, err := strconv.ParseUint(fields[1], 10, 31)
	if err != nil || parent < 2 {
		return task, errors.New("K3s shim parent unavailable")
	}
	parentRoot := fmt.Sprintf("/proc/%d/", parent)
	exe, err := os.Readlink(parentRoot + "exe")
	if err != nil {
		return task, err
	}
	args, err := os.ReadFile(parentRoot + "cmdline")
	if err != nil {
		return task, err
	}
	group, err := os.ReadFile(root + "cgroup")
	if err != nil {
		return task, err
	}
	task, err = identifyRemovalTask(id, int(pid), config.Annotations, string(group), exe, args)
	task.Start = ticks
	return task, err
}

func remainingRemovalTasks() ([]removalTask, error) {
	entries, err := os.ReadDir(removalRuntime)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	var tasks []removalTask
	for _, entry := range entries {
		if !entry.IsDir() {
			return nil, errors.New("unrecognized K3s task entry")
		}
		task, err := readRemovalTask(entry.Name())
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	return tasks, nil
}

func stopRemovedTasks(ctx context.Context, m removalMarker) error {
	// Stop application containers before pause tasks. Never use CRI StopContainer
	// (which can escalate to SIGKILL), target a process group or stop the shim.
	tasks, err := remainingRemovalTasks()
	if err != nil {
		return err
	}
	for _, sandbox := range []bool{false, true} {
		if err := localRetirementFence(ctx, m); err != nil {
			return err
		}
		if err := m.Witness.survivorReady(ctx, m); err != nil {
			return err
		}
		if err := stopTaskPhase(ctx, tasks, sandbox); err != nil {
			return err
		}
		log.Printf("local retirement operation=%s node=%s sandbox=%t phase complete", m.OperationID, m.NodeName, sandbox)
	}
	events, err := os.ReadFile("/sys/fs/cgroup/kubepods.slice/cgroup.events")
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || !strings.Contains("\n"+string(events), "\npopulated 0\n") {
		return errors.New("pod cgroup still populated after retirement")
	}
	return nil
}

// A stopped containerd can leave stale OCI directories. Observe exit on
// the original descriptors, never by following a recycled PID or removing files.
func stopTaskPhase(ctx context.Context, tasks []removalTask, sandbox bool) error {
	var pinned []unix.PollFd
	defer func() {
		for _, p := range pinned {
			unix.Close(int(p.Fd))
		}
	}()
	for _, task := range tasks {
		if task.Sandbox != sandbox {
			continue
		}
		fd, err := unix.PidfdOpen(task.PID, 0)
		if err != nil {
			return err
		}
		pinned = append(pinned, unix.PollFd{Fd: int32(fd), Events: unix.POLLIN})
		live, check := readRemovalTask(task.ID)
		if check != nil || live != task || !pidfdAlive(ctx, fd, unix.Poll) {
			return errors.New("K3s task changed before graceful retirement")
		}
	}
	for _, p := range pinned {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := unix.PidfdSendSignal(int(p.Fd), unix.SIGTERM, nil, 0); err != nil {
			return fmt.Errorf("graceful K3s workload exit: %w", err)
		}
	}
	deadline := time.Now().Add(60 * time.Second)
	for i := range pinned {
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			if time.Now().After(deadline) {
				return errors.New("K3s workloads did not exit cleanly; keep Engine fenced")
			}
			n, err := unix.Poll(pinned[i:i+1], 250)
			if err == unix.EINTR {
				continue
			}
			if err != nil {
				return err
			}
			if n == 0 {
				continue
			}
			if pinned[i].Revents&unix.POLLIN == 0 {
				return errors.New("K3s workload exit unconfirmed")
			}
			break
		}
	}
	return nil
}
