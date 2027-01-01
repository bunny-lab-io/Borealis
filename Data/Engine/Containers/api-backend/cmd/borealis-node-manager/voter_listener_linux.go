package main

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
	"golang.org/x/sys/unix"
)

// Never share the action socket, its directory or its bearer credential.
// Serialize ownership before handling stale sockets after a manager crash.
func voterListener() (*net.UnixListener, func(), error) {
	dir := clusterbootstrap.VoterDirectory
	if !clusterbootstrap.PrivateInitialization || clusterbootstrap.IsPairExecutor() || os.Geteuid() != 0 || os.Getegid() != 0 || bootstrapSourceSafeDirectory(filepath.Dir(dir)) != nil {
		return nil, nil, clusterbootstrap.ErrSessionAuthority
	}
	return openVoterListener(dir, actionRuntimeID)
}

func openVoterListener(dir string, gid int) (*net.UnixListener, func(), error) {
	deny := clusterbootstrap.ErrSessionAuthority
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, nil, deny
	}
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, nil, deny
	}
	leaf := os.NewFile(uintptr(fd), dir)
	reject := func() (*net.UnixListener, func(), error) { leaf.Close(); return nil, nil, deny }
	var d unix.Stat_t
	if unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB) != nil || unix.Fstat(fd, &d) != nil || int(d.Uid) != os.Geteuid() ||
		int(d.Gid) != gid && int(d.Gid) != os.Getegid() || d.Mode != unix.S_IFDIR|0700 && d.Mode != unix.S_IFDIR|0750 {
		return reject()
	}
	name := filepath.Base(clusterbootstrap.VoterSocket)
	path := filepath.Join(dir, name)
	// A projected directory must never contain other files or follow a link.
	entries, err := leaf.ReadDir(2)
	if err != nil && !errors.Is(err, io.EOF) || len(entries) > 1 || len(entries) == 1 && entries[0].Name() != name {
		return reject()
	}
	if len(entries) == 1 {
		var s unix.Stat_t
		if unix.Fstatat(fd, name, &s, unix.AT_SYMLINK_NOFOLLOW) != nil || s.Mode&unix.S_IFMT != unix.S_IFSOCK || int(s.Uid) != os.Geteuid() || s.Nlink != 1 {
			return reject()
		}
		// An active or uncertain listener is never a stale inode.
		other, err := net.DialTimeout("unix", path, 250*time.Millisecond)
		if err == nil {
			other.Close()
			return reject()
		}
		if !errors.Is(err, unix.ECONNREFUSED) || unix.Unlinkat(fd, name, 0) != nil {
			return reject()
		}
	}
	if leaf.Chown(os.Geteuid(), gid) != nil || leaf.Chmod(0750) != nil {
		return reject()
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return reject()
	}
	// group access is a transport prerequisite, never caller authorization.
	if os.Chmod(path, 0660) != nil || os.Chown(path, os.Geteuid(), gid) != nil {
		l.Close()
		return reject()
	}
	return l, func() { l.Close(); leaf.Close() }, nil
}

func (m *manager) serveVoters(ctx context.Context, l *net.UnixListener) error {
	// No persistent client sessions, one outstanding sample at a time. The
	// accepted connection is pinned through observation and bounded to five seconds.
	for {
		c, err := l.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		m.answerVoter(ctx, c)
		c.Close()
	}
}

func (m *manager) answerVoter(ctx context.Context, c *net.UnixConn) {
	ctx = initialPeerContext(ctx, c)
	_ = clusterbootstrap.ServeVoterObservation(ctx, c, func(call context.Context, q clusterbootstrap.VoterRequest) (clusterbootstrap.VoterObservation, error) {
		var none clusterbootstrap.VoterObservation
		id, check, release, err := initialPeer(call, clusterbootstrap.InitialCaller{Pod: q.ControllerPod})
		if release != nil {
			defer release()
		}
		if err != nil || check == nil || release == nil || q.Container != id || q.Node != m.nodeName || check(call) != nil {
			return none, clusterbootstrap.ErrSessionAuthority
		}
		if q.Joined != nil {
			return m.readJoinedVoter(call, q, check)
		}
		host, err := m.voterHost(call, q)
		if err != nil || !host.matches(q) || check(call) != nil {
			return none, clusterbootstrap.ErrSessionAuthority
		}
		o, err := readNativeVoter(call, host, q, check)
		if err != nil || check(call) != nil {
			return none, clusterbootstrap.ErrSessionAuthority
		}
		m.recordCompletedStartup(q)
		return o, nil
	})
}
