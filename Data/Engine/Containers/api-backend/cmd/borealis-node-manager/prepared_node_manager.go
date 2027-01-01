package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
	"golang.org/x/sys/unix"
)

const (
	preparedManagerBinary     = "/usr/local/sbin/borealis-node-manager"
	preparedManagerUnit       = "/etc/systemd/system/" + defaultServiceName
	preparedManagerUnitSource = "Data/Engine/K3s/cluster/node-manager.service"
	preparedManagerCgroup     = "/system.slice/" + defaultServiceName
)

type preparedManagerCommand func(context.Context, bootstrapHostCommand) error

// Only the activation transaction supplies a command runner. Progress inspection and
// receipt reconciliation can prove the same files, unit and serving process.
func ensurePreparedNodeManager(ctx context.Context, revision string, check func(context.Context) error, command preparedManagerCommand) error {
	if command == nil {
		return bootstrapSourceStage("manager_authority")
	}
	_, err := preparedNodeManager(ctx, revision, check, command)
	return err
}

func verifyPreparedNodeManager(ctx context.Context, revision string, check func(context.Context) error) error {
	_, err := preparedNodeManagerPID(ctx, revision, check)
	return err
}

func preparedNodeManagerPID(ctx context.Context, revision string, check func(context.Context) error) (int, error) {
	return preparedNodeManager(ctx, revision, check, nil)
}

func preparedNodeManager(ctx context.Context, revision string, check func(context.Context) error, command preparedManagerCommand) (int, error) {
	boundary := func() error {
		if ctx.Err() != nil || check == nil || check(ctx) != nil || ctx.Err() != nil {
			return bootstrapSourceStage("manager_authority")
		}
		return nil
	}
	if os.Geteuid() != 0 || os.Getegid() != 0 || !shaPattern.MatchString(revision) || boundary() != nil {
		return 0, bootstrapSourceStage("manager_authority")
	}
	pin, ok := ctx.Value(bootstrapExecutablePinKey{}).(*bootstrapExecutablePin)
	if !ok || pin == nil || pin.file == nil || pin.info == nil {
		return 0, bootstrapSourceStage("manager_executable")
	}
	before, err := pin.file.Stat()
	if err != nil || !sourceKubeletExecutableUnchanged(pin.info, before) {
		return 0, bootstrapSourceStage("manager_executable")
	}
	head, err := runGit(ctx, defaultRepoRoot, "rev-parse", "--verify", "HEAD")
	if err != nil || strings.TrimSpace(head) != revision {
		return 0, bootstrapSourceStage("manager_revision")
	}
	unit, err := runGit(ctx, defaultRepoRoot, "cat-file", "blob", revision+":"+preparedManagerUnitSource)
	if err != nil || len(unit) == 0 || len(unit) > 64<<10 {
		return 0, bootstrapSourceStage("manager_unit_source")
	}
	root, err := os.OpenRoot("/")
	if err != nil {
		return 0, bootstrapSourceStage("manager_host_paths")
	}
	defer root.Close()
	state, err := observePreparedManagerUnit(ctx)
	if err != nil {
		return 0, err
	}
	create := command != nil && state.absent
	if !create && state.pid < 2 {
		return 0, bootstrapSourceStage("manager_service")
	}
	if err := preparedManagerFiles(ctx, root, pin, unit, revision, actionRuntimeID, create, boundary); err != nil {
		return 0, err
	}
	if create {
		if boundary() != nil || command(ctx, bootstrapHostReloadUnits) != nil {
			return 0, bootstrapSourceStage("manager_reload")
		}
		state, err = observePreparedManagerUnit(ctx)
		if err != nil || state.absent || state.enabled || state.reload || state.pid != 0 {
			return 0, bootstrapSourceStage("manager_reload")
		}
		if boundary() != nil || command(ctx, bootstrapHostEnablePreparedManager) != nil {
			return 0, bootstrapSourceStage("manager_start")
		}
		state, err = observePreparedManagerUnit(ctx)
		if err != nil {
			return 0, err
		}
	}
	if state.pid < 2 || !state.enabled || state.reload {
		return 0, bootstrapSourceStage("manager_service")
	}
	pid := state.pid
	// Type=simple start may return while the process is opening its socket.
	wait, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for {
		if err := boundary(); err != nil {
			return 0, err
		}
		if err := provePreparedManagerSocket(wait, root, pid); err == nil {
			after, statErr := pin.file.Stat()
			running, procErr := os.Stat(fmt.Sprintf("/proc/%d/exe", pid))
			if statErr != nil || procErr != nil || !sourceKubeletExecutableUnchanged(pin.installed.initial, running) || !sourceKubeletExecutableUnchanged(pin.info, after) {
				return 0, bootstrapSourceStage("manager_executable")
			}
			return pid, boundary()
		} else if err != errPreparedManagerStarting && !(create && errors.Is(err, os.ErrNotExist)) {
			return 0, bootstrapSourceStage("manager_socket")
		}
		select {
		case <-wait.Done():
			return 0, bootstrapSourceStage("manager_socket")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func preparedManagerFiles(ctx context.Context, root *os.Root, pin *bootstrapExecutablePin, unit, revision string, tokenGID int, create bool, boundary func() error) error {
	const config = "etc/borealis"
	const dropIn = "etc/systemd/system/k3s.service.d"
	binary := strings.TrimPrefix(preparedManagerBinary, "/")
	token := strings.TrimPrefix(defaultSecretPath, "/")
	files := []bootstrapHostFile{
		{strings.TrimPrefix(defaultRevisionPath, "/"), 0600, []byte(revision + "\n"), ".borealis-manager-revision.pending"},
		{strings.TrimPrefix(preparedManagerUnit, "/"), 0644, []byte(unit), ".borealis-manager-unit.pending"},
	}
	for _, dir := range []string{"usr/local/sbin", "etc/systemd/system", config, dropIn, "run/borealis"} {
		if bootstrapHostParents(ctx, root, dir, func() error { return ctx.Err() }, false) != nil {
			return bootstrapSourceStage("manager_host_paths")
		}
	}
	if st, err := root.Lstat(dropIn); !create || !errors.Is(err, os.ErrNotExist) {
		if err != nil || st.Mode() != os.ModeDir|0755 || proveBootstrapHostDirectory(root, dropIn, nil) != nil {
			return bootstrapSourceStage("manager_fence_directory")
		}
	}
	if create {
		// Installation owns only a genuinely fresh target. Interrupted files,
		// environment overrides and foreign sockets are never repaired or adopted.
		for _, path := range []string{config, binary, files[1].path, strings.TrimPrefix(defaultSocketPath, "/")} {
			if !bootstrapDockerPathAbsent(root, path) {
				return bootstrapSourceStage("manager_file_conflict")
			}
		}
		if pin.catalog != nil && preparedCatalog(ctx, root, *pin.catalog, pin.digest, tokenGID, true, boundary) != nil {
			return bootstrapSourceStage("manager_catalog")
		}
		if boundary() != nil || bootstrapHostParents(ctx, root, config, boundary, true) != nil || bootstrapHostParents(ctx, root, dropIn, boundary, true) != nil {
			return bootstrapSourceStage("manager_host_paths")
		}
		// The executor already holds and hashed this immutable inode. Read from
		// offset zero without disturbing its descriptor. Publication proves bytes.
		data, err := io.ReadAll(io.NewSectionReader(pin.file, 0, pin.info.Size()))
		st, statErr := pin.file.Stat()
		if err != nil || statErr != nil || int64(len(data)) != pin.info.Size() || !sourceKubeletExecutableUnchanged(pin.info, st) {
			return bootstrapSourceStage("manager_executable")
		}
		for _, f := range append(files, bootstrapHostFile{binary, 0750, data, ".borealis-manager-bin.pending"}) {
			if publishBootstrapHostFile(root, f, boundary) != nil {
				return bootstrapSourceStage("manager_publish")
			}
		}
		if clusterbootstrap.PrivateInitialization {
			voter := strings.TrimPrefix(clusterbootstrap.VoterDirectory, "/")
			if !preparedGroupDirectory(root, voter, tokenGID, true, boundary) {
				return bootstrapSourceStage("manager_voter_directory")
			}
		}
		if pin.catalog != nil && publishBootstrapHostFile(root, preparedCatalogMarker(), boundary) != nil {
			return bootstrapSourceStage("manager_catalog")
		}
		if err := publishPreparedManagerToken(root, token, tokenGID, boundary); err != nil {
			return err
		}
	} else {
		dir, err := root.Lstat(config)
		// Before the transfer arrives the host observer independently checks the
		// expected profile. After transfer, bind the exact authenticated bytes too.
		catalog := pin.catalog != nil || clusterbootstrap.PrivateInitialization && !bootstrapDockerPathAbsent(root, preparedCatalogMarker().path)
		if pin.catalog != nil && preparedCatalog(ctx, root, *pin.catalog, pin.digest, tokenGID, false, boundary) != nil {
			return bootstrapSourceStage("manager_catalog")
		}
		if err != nil || dir.Mode() != os.ModeDir|0750 || !preparedManagerConfiguration(root, tokenGID, catalog) {
			return bootstrapSourceStage("manager_configuration")
		}
		for _, f := range files {
			if proveBootstrapHostFile(root, f) != nil {
				return bootstrapSourceStage("manager_file_conflict")
			}
		}
		if !preparedManagerTokenMatches(root, token, tokenGID) {
			return bootstrapSourceStage("manager_token")
		}
	}
	if bootstrapArtifactFileMetadata(root, binary, 0750, pin.info.Size(), true) != nil {
		return bootstrapSourceStage("manager_executable")
	}
	f, err := root.OpenFile(binary, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return bootstrapSourceStage("manager_executable")
	}
	defer f.Close()
	if pin.installed.verify(ctx, f, func(ctx context.Context, f *os.File) error {
		digest, err := hashBootstrapExecutable(ctx, f)
		if err != nil || digest != pin.digest {
			return errBootstrapSource
		}
		return nil
	}) != nil {
		return bootstrapSourceStage("manager_executable")
	}
	return boundary()
}

func preparedManagerTokenMatches(root *os.Root, path string, gid int) bool {
	f, err := root.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Mode() != 0640 || st.Size() != 65 {
		return false
	}
	owner, ok := st.Sys().(*syscall.Stat_t)
	if !ok || owner.Uid != 0 || int(owner.Gid) != gid || owner.Nlink != 1 {
		return false
	}
	var raw [66]byte
	defer clear(raw[:])
	n, err := io.ReadFull(f, raw[:])
	if err != io.ErrUnexpectedEOF || n != 65 || raw[64] != '\n' {
		return false
	}
	for _, b := range raw[:64] {
		if !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f') {
			return false
		}
	}
	named, err := root.Lstat(path)
	return err == nil && os.SameFile(st, named)
}

func newNodeManagerToken() ([]byte, error) {
	var secret [32]byte
	defer clear(secret[:])
	if _, err := rand.Read(secret[:]); err != nil {
		return nil, err
	}
	raw := make([]byte, 65)
	hex.Encode(raw[:64], secret[:])
	raw[64] = '\n'
	return raw, nil
}

func publishPreparedManagerToken(root *os.Root, path string, gid int, boundary func() error) error {
	raw, err := newNodeManagerToken()
	if err != nil {
		return bootstrapSourceStage("manager_token")
	}
	defer clear(raw)
	token := bootstrapHostFile{path, 0640, raw, ".borealis-manager-token.pending"}
	if publishBootstrapHostFileGroup(root, token, gid, boundary) != nil {
		return bootstrapSourceStage("manager_token")
	}
	return nil
}

type preparedManagerState struct {
	absent, enabled, reload bool
	pid                     int
}

const preparedManagerProperties = "Id,LoadState,UnitFileState,FragmentPath,DropInPaths,ActiveState,SubState,MainPID,ControlGroup,ControlPID,Job,NeedDaemonReload"

func observePreparedManagerUnit(ctx context.Context) (preparedManagerState, error) {
	raw, err := run(ctx, "", "/usr/bin/systemctl", "show", "--no-pager", "--property="+preparedManagerProperties, "--", defaultServiceName)
	if err != nil {
		return preparedManagerState{}, bootstrapSourceStage("manager_service")
	}
	return parsePreparedManagerUnit(raw)
}

func parsePreparedManagerUnit(raw string) (preparedManagerState, error) {
	fail := bootstrapSourceStage("manager_service")
	var s preparedManagerState
	props, err := bootstrapUnitProperties([]byte(raw), preparedManagerProperties)
	if err != nil {
		return s, fail
	}
	if props["Id"] != defaultServiceName || props["DropInPaths"] != "" || props["ControlPID"] != "0" || props["Job"] != "" {
		return s, fail
	}
	s.reload = props["NeedDaemonReload"] == "yes"
	if !s.reload && props["NeedDaemonReload"] != "no" {
		return s, fail
	}
	s.absent = props["LoadState"] == "not-found"
	if s.absent {
		if props["FragmentPath"] != "" || props["UnitFileState"] != "" {
			return s, fail
		}
	} else {
		if props["LoadState"] != "loaded" || props["FragmentPath"] != preparedManagerUnit {
			return s, fail
		}
		s.enabled = props["UnitFileState"] == "enabled"
		if !s.enabled && props["UnitFileState"] != "disabled" {
			return s, fail
		}
	}
	switch props["ActiveState"] {
	case "inactive":
		if props["SubState"] != "dead" || props["MainPID"] != "0" {
			return s, fail
		}
	case "active":
		pid, err := strconv.Atoi(props["MainPID"])
		if err != nil || pid < 2 || s.absent || props["SubState"] != "running" || props["ControlGroup"] != preparedManagerCgroup {
			return s, fail
		}
		s.pid = pid
	default:
		return s, fail
	}
	return s, nil
}

var errPreparedManagerStarting = bootstrapSourceStage("manager_starting")

func provePreparedManagerSocket(ctx context.Context, root *os.Root, pid int) error {
	st, err := root.Lstat(strings.TrimPrefix(defaultSocketPath, "/"))
	if err != nil {
		return err
	}
	owner, ok := st.Sys().(*syscall.Stat_t)
	if !ok || st.Mode().Type() != os.ModeSocket || owner.Uid != 0 {
		return bootstrapSourceStage("manager_socket")
	}
	// serve binds, chmods and chowns in order. Wait only for its root-owned socket.
	if st.Mode().Perm() != 0660 || owner.Gid != actionRuntimeID {
		return errPreparedManagerStarting
	}
	installed, err := root.Lstat(strings.TrimPrefix(preparedManagerBinary, "/"))
	running, procErr := os.Stat(fmt.Sprintf("/proc/%d/exe", pid))
	cgroup, groupErr := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil || procErr != nil || !os.SameFile(installed, running) || groupErr != nil || !strings.Contains("\n"+string(cgroup), "\n0::"+preparedManagerCgroup+"\n") {
		return bootstrapSourceStage("manager_process")
	}
	// The manager may briefly spawn kubectl to report its first etcd leadership
	// observation. Identity quiescence allows only the verified manager itself.
	members, err := os.ReadFile("/sys/fs/cgroup" + preparedManagerCgroup + "/cgroup.procs")
	if err != nil {
		return bootstrapSourceStage("manager_process")
	}
	if strings.TrimSpace(string(members)) != strconv.Itoa(pid) {
		return errPreparedManagerStarting
	}
	return provePreparedManagerListener(ctx, defaultSocketPath, pid, actionRuntimeID)
}

func provePreparedManagerListener(ctx context.Context, path string, pid, gid int) error {
	socket, err := captureSourceSocketPath(ctx, "/", path)
	if err != nil {
		return bootstrapSourceStage("manager_socket")
	}
	defer socket.close()
	leaf := socket.nodes[len(socket.nodes)-1]
	if leaf.Mode != unix.S_IFSOCK|0660 || leaf.UID != 0 || int(leaf.GID) != gid {
		return bootstrapSourceStage("manager_socket")
	}
	peer, err := connectSourceCSIPeer(ctx, socket)
	if err != nil {
		return bootstrapSourceStage("manager_socket")
	}
	defer peer.close()
	if int(peer.cred.Pid) != pid || peer.cred.Uid != 0 || peer.cred.Gid != 0 || !peer.matchesBinding(path) || socket.recheckSocket(ctx, "/", path) != nil || !peer.alive(ctx) {
		return bootstrapSourceStage("manager_socket")
	}
	return nil
}
