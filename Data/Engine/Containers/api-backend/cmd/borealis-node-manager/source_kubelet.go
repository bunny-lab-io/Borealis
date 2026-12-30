package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// Only fixed read-only service metadata and procfs are consumed. No process
// arguments, environment or configuration contents are read. CSI connection
// reads kernel credentials only; no application payload is sent or received.
func sourceKubelet(ctx context.Context) (clusterbootstrap.SourceKubelet, error) {
	return readSourceKubelet(ctx, checkSourceKubeletExecutable)
}

func readLocalK3sService(ctx context.Context) ([]byte, error) {
	return sourceLinkCommand(ctx, "/usr/bin/systemctl", "show", "k3s.service", "--property=Id,MainPID,InvocationID,ActiveState,SubState", "--no-pager")
}

func readSourceKubelet(ctx context.Context, executableCheck func(context.Context, *os.File) error) (clusterbootstrap.SourceKubelet, error) {
	return observeSourceKubelet(ctx, "/proc", readLocalK3sService, executableCheck, captureSourceCSIListener)
}

type sourceKubeletService struct {
	pid        uint64
	invocation string
}

func parseSourceKubeletService(raw []byte) (sourceKubeletService, error) {
	fail := func() (sourceKubeletService, error) {
		return sourceKubeletService{}, clusterbootstrap.ErrPreparationConfig
	}
	if len(raw) == 0 || len(raw) > 4096 {
		return fail()
	}
	values := map[string]string{}
	for _, line := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return fail()
		}
		if _, exists := values[k]; exists {
			return fail()
		}
		values[k] = v
	}
	pid, err := strconv.ParseUint(values["MainPID"], 10, 31)
	invocation := values["InvocationID"]
	if err != nil || pid < 2 || strconv.FormatUint(pid, 10) != values["MainPID"] || len(values) != 5 || values["Id"] != "k3s.service" || values["ActiveState"] != "active" || values["SubState"] != "running" || !validServiceInvocation(invocation) {
		return fail()
	}
	return sourceKubeletService{pid, invocation}, nil
}

func validServiceInvocation(invocation string) bool {
	if len(invocation) != 32 || invocation == strings.Repeat("0", 32) {
		return false
	}
	for _, b := range []byte(invocation) {
		if !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f') {
			return false
		}
	}
	return true
}

func sourceKubeletRead(root *os.Root, name string, limit int64) ([]byte, error) {
	file, err := root.Open(name)
	if err != nil {
		return nil, clusterbootstrap.ErrPreparationConfig
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, clusterbootstrap.ErrPreparationConfig
	}
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || len(raw) == 0 || int64(len(raw)) > limit {
		return nil, clusterbootstrap.ErrPreparationConfig
	}
	return raw, nil
}
func sourceKubeletStart(raw []byte, pid uint64) (uint64, error) {
	left, _, ok := strings.Cut(string(raw), " ")
	end := strings.LastIndexByte(string(raw), ')')
	if !ok || left != strconv.FormatUint(pid, 10) || end < len(left)+2 || !strings.HasPrefix(string(raw), left+" (") {
		return 0, clusterbootstrap.ErrPreparationConfig
	}
	fields := strings.Fields(string(raw[end+1:]))
	if len(fields) < 20 || len(fields[0]) != 1 || !strings.Contains("RSDI", fields[0]) {
		return 0, clusterbootstrap.ErrPreparationConfig
	}
	start, err := strconv.ParseUint(fields[19], 10, 53)
	if err != nil || start == 0 || strconv.FormatUint(start, 10) != fields[19] {
		return 0, clusterbootstrap.ErrPreparationConfig
	}
	return start, nil
}
func sourceKubeletRootUID(raw []byte) bool {
	count := 0
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "Uid:") {
			count++
			f := strings.Fields(line)
			if len(f) != 5 || strings.Join(f[1:], " ") != "0 0 0 0" {
				return false
			}
		}
	}
	return count == 1
}

// Linux unix_seq_show writes seven whitespace-delimited fields followed by the
// unescaped pathname. Preserve spaces inside path; never infer a default root.
// CRI CreateListener binds a decimal temporary name and renames the socket
// into place. Linux retains the original bind name in the Unix socket table.
func sourceListenerRoot(socket, suffix string) (string, bool) {
	// The pinned Longhorn plugin binds this Linux pathname with two leading slashes.
	if suffix == "/csi.sock" && socket == "//csi/csi.sock" {
		return "/csi", true
	}
	if root, ok := strings.CutSuffix(socket, suffix); ok {
		return root, true
	}
	if suffix != clusterbootstrap.KubeletPodResourcesSuffix {
		return "", false
	}
	dir, base := filepath.Split(socket)
	number, err := strconv.ParseUint(base, 10, 32)
	if err != nil || strconv.FormatUint(number, 10) != base {
		return "", false
	}
	return strings.CutSuffix(dir, "/pod-resources/")
}

func parseSourceUnixListener(raw []byte, owned map[uint64]string, suffix string) (string, uint64, error) {
	binding, inode, err := findSourceUnixBinding(raw, owned, suffix)
	root, _ := sourceListenerRoot(binding, suffix)
	return root, inode, err
}

func findSourceUnixBinding(raw []byte, owned map[uint64]string, suffix string) (string, uint64, error) {
	fail := func() (string, uint64, error) { return "", 0, clusterbootstrap.ErrPreparationConfig }
	if len(raw) == 0 || len(raw) > 1<<20 {
		return fail()
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) > 16385 || strings.Join(strings.Fields(lines[0]), " ") != "Num RefCount Protocol Flags Type St Inode Path" {
		return fail()
	}
	foundBinding := ""
	var foundInode uint64
	for _, line := range lines[1:] {
		fields := make([]string, 7)
		rest := line
		for i := range fields {
			rest = strings.TrimLeft(rest, " \t")
			j := strings.IndexAny(rest, " \t")
			if j < 0 {
				fields[i] = rest
				rest = ""
			} else {
				fields[i] = rest[:j]
				rest = rest[j:]
			}
			if fields[i] == "" {
				return fail()
			}
		}
		inode, err := strconv.ParseUint(fields[6], 10, 64)
		if err != nil {
			return fail()
		}
		if _, ok := owned[inode]; !ok {
			continue
		}
		socket := strings.TrimLeft(rest, " \t")
		root, ok := sourceListenerRoot(socket, suffix)
		if !ok {
			continue
		}
		// Accepted stream connections inherit the server address. They cannot
		// establish listener ownership or make the single listener ambiguous.
		if fields[2] == "00000000" && fields[3] == "00000000" && fields[4] == "0001" && fields[5] == "03" {
			continue
		}
		if foundBinding != "" || fields[2] != "00000000" || fields[3] != "00010000" || fields[4] != "0001" || fields[5] != "01" {
			return fail()
		}
		// Validate all path rules through the same public contract as consumers.
		if !clusterbootstrap.ValidSourceKubeletRoot(root) {
			return fail()
		}
		foundBinding, foundInode = socket, inode
	}
	if foundBinding == "" {
		return fail()
	}
	return foundBinding, foundInode, nil
}

// Forward only recognized CSI diagnostics; filesystem errors can contain private paths.
func sourceCSIFailure(err error) clusterbootstrap.MembershipFailure {
	failure, ok := err.(clusterbootstrap.MembershipFailure)
	if ok && strings.HasPrefix(string(failure), "membership_csi_") && failure.ExitCode() != 1 {
		return failure
	}
	return ""
}

func rejectSourceKubelet(read, check string) (clusterbootstrap.SourceKubelet, error) {
	log.Printf("source kubelet observation rejected read=%s check=%s", read, check)
	return clusterbootstrap.SourceKubelet{}, clusterbootstrap.ErrPreparationConfig
}

func observeSourceKubelet(ctx context.Context, proc string, serviceRead func(context.Context) ([]byte, error), executableCheck func(context.Context, *os.File) error, listenerCapture sourceCSIListenerCapture) (clusterbootstrap.SourceKubelet, error) {
	if serviceRead == nil || executableCheck == nil || listenerCapture == nil || ctx.Err() != nil {
		return rejectSourceKubelet("initial", "scope")
	}
	raw, err := serviceRead(ctx)
	if err != nil {
		return rejectSourceKubelet("initial", "service_read")
	}
	service, err := parseSourceKubeletService(raw)
	if err != nil {
		return rejectSourceKubelet("initial", "service_state")
	}
	before, err := sourceKubeletProcess(ctx, proc, service, executableCheck, listenerCapture, "initial")
	if err != nil {
		return clusterbootstrap.SourceKubelet{}, err
	}
	afterRaw, err := serviceRead(ctx)
	if err != nil {
		return rejectSourceKubelet("repeat", "service_read")
	}
	afterService, err := parseSourceKubeletService(afterRaw)
	if err != nil {
		return rejectSourceKubelet("repeat", "service_state")
	}
	if afterService != service {
		return rejectSourceKubelet("repeat", "service_identity_changed")
	}
	after, err := sourceKubeletProcess(ctx, proc, service, executableCheck, listenerCapture, "repeat")
	if err != nil {
		return clusterbootstrap.SourceKubelet{}, err
	}
	if after != before {
		return rejectSourceKubelet("repeat", "process_identity_changed")
	}
	if ctx.Err() != nil {
		return rejectSourceKubelet("repeat", "scope")
	}
	return before, nil
}

func sourceKubeletProcess(ctx context.Context, proc string, service sourceKubeletService, executableCheck func(context.Context, *os.File) error, listenerCapture sourceCSIListenerCapture, read string) (clusterbootstrap.SourceKubelet, error) {
	fail := func(check string) (clusterbootstrap.SourceKubelet, error) {
		return rejectSourceKubelet(read, check)
	}
	failCSI := func(check string, err error) (clusterbootstrap.SourceKubelet, error) {
		if failure := sourceCSIFailure(err); failure != "" && ctx.Err() == nil {
			log.Printf("source kubelet observation rejected read=%s check=%s predicate=%s", read, check, failure)
			return clusterbootstrap.SourceKubelet{}, failure
		}
		return fail(check)
	}
	if ctx.Err() != nil {
		return fail("scope")
	}
	pidPath := filepath.Join(proc, strconv.FormatUint(service.pid, 10))
	process, err := os.OpenRoot(pidPath)
	if err != nil {
		return fail("process_open")
	}
	defer process.Close()
	stat, err := sourceKubeletRead(process, "stat", 4096)
	if err != nil {
		return fail("process_stat_read")
	}
	start, err := sourceKubeletStart(stat, service.pid)
	if err != nil {
		return fail("process_start")
	}
	status, err := sourceKubeletRead(process, "status", 64<<10)
	if err != nil || !sourceKubeletRootUID(status) {
		return fail("process_uid")
	}
	// The manager has its own protected mount namespace. Bind the observed K3s
	// process directly to PID1's root/mount/network, without entering a namespace.
	sameHost := func() ([4]uint64, error) {
		ns := map[string]uint64{}
		for _, name := range []string{"root", "ns/net", "ns/mnt"} {
			a, err := os.Stat(filepath.Join(pidPath, name))
			b, other := os.Stat(filepath.Join(proc, "1", name))
			if err != nil || other != nil || !os.SameFile(a, b) {
				return [4]uint64{}, clusterbootstrap.ErrPreparationConfig
			}
			info, ok := a.Sys().(*syscall.Stat_t)
			if !ok || info.Ino == 0 {
				return [4]uint64{}, clusterbootstrap.ErrPreparationConfig
			}
			ns[name] = info.Ino
			if name == "root" {
				ns["rootdev"] = uint64(info.Dev)
			}
		}
		return [4]uint64{ns["ns/net"], ns["ns/mnt"], ns["rootdev"], ns["root"]}, nil
	}
	host, err := sameHost()
	if err != nil {
		return fail("host_namespace")
	}
	// Follow only the fixed kernel procfs executable link; keep its descriptor
	// through all process/listener rechecks so pathname replacement cannot stand
	// in for the bytes that were authenticated.
	executable, err := os.Open(filepath.Join(pidPath, "exe"))
	if err != nil {
		return fail("executable_open")
	}
	defer executable.Close()
	exe, err := executable.Stat()
	if err != nil || !sourceKubeletExecutableUnchanged(exe, exe) || executableCheck == nil || executableCheck(ctx, executable) != nil {
		return fail("executable_proof")
	}
	exestat := exe.Sys().(*syscall.Stat_t)
	fdDir, err := process.Open("fd")
	if err != nil {
		return fail("descriptors_open")
	}
	entries, readErr := fdDir.ReadDir(16385)
	fdDir.Close()
	if readErr != nil && readErr != io.EOF || len(entries) > 16384 {
		return fail("descriptor_inventory")
	}
	owned := map[uint64]string{}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return fail("scope")
		}
		name := entry.Name()
		if _, err := strconv.ParseUint(name, 10, 31); err != nil {
			return fail("descriptor_name")
		}
		target, err := process.Readlink("fd/" + name)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fail("descriptor_read")
		}
		number, ok := strings.CutPrefix(target, "socket:[")
		if !ok {
			continue
		}
		number, ok = strings.CutSuffix(number, "]")
		if !ok {
			return fail("socket_descriptor")
		}
		inode, err := strconv.ParseUint(number, 10, 64)
		if err != nil || inode == 0 {
			return fail("socket_descriptor")
		}
		owned[inode] = name
	}
	table, err := sourceKubeletRead(process, "net/unix", 1<<20)
	if err != nil {
		return fail("unix_listener_table_read")
	}
	binding, inode, err := findSourceUnixBinding(table, owned, clusterbootstrap.KubeletPodResourcesSuffix)
	root, _ := sourceListenerRoot(binding, clusterbootstrap.KubeletPodResourcesSuffix)
	if err != nil {
		return fail("pod_resources_listener")
	}
	hostRoot := filepath.Join(pidPath, "root")
	canonical := root + clusterbootstrap.KubeletPodResourcesSuffix
	var recheckPodResources func() bool
	if binding != canonical {
		endpoint, err := captureSourceSocketPath(ctx, hostRoot, canonical)
		if err != nil {
			return fail("pod_resources_path")
		}
		defer endpoint.close()
		peer, err := connectSourceCSIPeer(ctx, endpoint)
		if err != nil {
			return fail("pod_resources_connect")
		}
		defer peer.close()
		if uint64(peer.cred.Pid) != service.pid || peer.cred.Uid != 0 || !peer.matchesBinding(binding) {
			return fail("pod_resources_peer")
		}
		// Recheck the held endpoint after all other observations.
		recheckPodResources = func() bool {
			return peer.alive(ctx) && endpoint.recheckSocket(ctx, hostRoot, canonical) == nil
		}
	}
	csi, err := captureSourceCSIPath(ctx, hostRoot, root)
	if err != nil {
		return fail("csi_path")
	}
	defer csi.close()
	if csi.nodes[0].Device != host[2] || csi.nodes[0].Inode != host[3] {
		return fail("csi_host_root")
	}
	listener, err := listenerCapture(ctx, proc, csi)
	if err != nil {
		return failCSI("csi_listener_capture", err)
	}
	defer listener.close()
	// Recheck the owning descriptor and kernel socket inode, not filesystem inode.
	fdName := "fd/" + owned[inode]
	target, err := process.Readlink(fdName)
	if err != nil || target != "socket:["+strconv.FormatUint(inode, 10)+"]" {
		return fail("pod_resources_descriptor")
	}
	afterTable, err := sourceKubeletRead(process, "net/unix", 1<<20)
	if err != nil {
		return fail("unix_listener_table_recheck")
	}
	afterBinding, afterInode, err := findSourceUnixBinding(afterTable, owned, clusterbootstrap.KubeletPodResourcesSuffix)
	if err != nil || afterBinding != binding || afterInode != inode {
		return fail("pod_resources_listener_recheck")
	}
	afterStat, err := sourceKubeletRead(process, "stat", 4096)
	if err != nil {
		return fail("process_stat_recheck")
	}
	afterStart, err := sourceKubeletStart(afterStat, service.pid)
	if err != nil || afterStart != start {
		return fail("process_start_recheck")
	}
	afterStatus, err := sourceKubeletRead(process, "status", 64<<10)
	if err != nil || !sourceKubeletRootUID(afterStatus) {
		return fail("process_uid_recheck")
	}
	afterHost, err := sameHost()
	if err != nil || afterHost != host {
		return fail("host_namespace_recheck")
	}
	afterExe, err := os.Stat(filepath.Join(pidPath, "exe"))
	heldExe, heldErr := executable.Stat()
	if err != nil || heldErr != nil || !sourceKubeletExecutableUnchanged(exe, afterExe) || !sourceKubeletExecutableUnchanged(exe, heldExe) {
		return fail("executable_recheck")
	}
	target, err = process.Readlink(fdName)
	if err != nil || target != "socket:["+strconv.FormatUint(inode, 10)+"]" || ctx.Err() != nil {
		return fail("pod_resources_descriptor_recheck")
	}
	if csi.recheck(ctx, filepath.Join(pidPath, "root"), root) != nil {
		return fail("csi_path_recheck")
	}
	if err := listener.recheck(ctx); err != nil {
		return failCSI("csi_listener_recheck", err)
	}
	if recheckPodResources != nil && !recheckPodResources() {
		return fail("pod_resources_peer_recheck")
	}
	socket := csi.projection(root)
	socket.Listener = listener.value
	result := clusterbootstrap.SourceKubelet{CSISocket: socket, ExecutableSHA256: clusterbootstrap.K3sPins().ServerExecutable.SHA256, Root: root, PID: service.pid, StartTicks: start, Invocation: service.invocation, ListenerInode: inode, NetworkNamespace: host[0], MountNamespace: host[1], HostRootDevice: host[2], HostRootInode: host[3], ExecutableDevice: uint64(exestat.Dev), ExecutableInode: exestat.Ino}
	if result.Validate() != nil {
		return fail("projection")
	}
	return result, nil
}
