package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"golang.org/x/sys/unix"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"
)

func initialControllerClient(args []string) error {
	if len(args) != 2 {
		return clusterbootstrap.ErrSessionAuthority
	}
	r, err := clusterbootstrap.DecodeInitialRequest(args[1], time.Now())
	if err != nil || r.Nonce != args[0] {
		return clusterbootstrap.ErrSessionAuthority
	}
	return nativeReceiptClient(func(ctx context.Context, c *http.Client, token string) ([]byte, error) {
		return clusterbootstrap.RequestInitial(ctx, c, token, r, clusterbootstrap.InitialCaller{Job: os.Getenv("BOREALIS_SOURCE_JOB_UID"), Pod: os.Getenv("BOREALIS_SOURCE_POD_UID")})
	})
}

type initialPeerKey struct{}

func initialPeerContext(ctx context.Context, conn net.Conn) context.Context {
	return context.WithValue(ctx, initialPeerKey{}, conn)
}

// Pin the peer on the accepted Unix connection before interpreting its
// credentials. Each protocol independently restricts its caller.
func initialConnection(ctx context.Context) *sourceCSIPeer {
	conn, ok := ctx.Value(initialPeerKey{}).(*net.UnixConn)
	if !ok || conn == nil || ctx.Err() != nil {
		return nil
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return nil
	}
	p := &sourceCSIPeer{pidfd: -1}
	var peerErr error
	err = raw.Control(func(fd uintptr) {
		var cred *unix.Ucred
		cred, peerErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		if peerErr != nil {
			return
		}
		p.cred = *cred
		p.pidfd, peerErr = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_PEERPIDFD)
	})
	if err != nil || peerErr != nil || p.cred.Pid < 2 || !p.alive(ctx) {
		p.close()
		return nil
	}
	return p
}

// The shared manager credential alone does not establish an initial Job.
// Bind the live Unix peer to its container and Pod and retain the kernel
// process reference through the native observation and any mutation.
func initialPeer(ctx context.Context, caller clusterbootstrap.InitialCaller) (string, func(context.Context) error, func(), error) {
	fail := func() (string, func(context.Context) error, func(), error) {
		return "", nil, nil, clusterbootstrap.ErrSessionAuthority
	}
	p := initialConnection(ctx)
	if p == nil {
		return fail()
	}
	if p.cred.Uid != actionRuntimeID || p.cred.Gid != actionRuntimeID {
		p.close()
		return fail()
	}
	path := "/proc/" + strconv.Itoa(int(p.cred.Pid)) + "/cgroup"
	read := func() string {
		raw, err := os.ReadFile(path)
		if err != nil || len(raw) > 4096 {
			return ""
		}
		pod, id, err := parseSourceCSICgroup(raw)
		if err != nil || pod != caller.Pod {
			return ""
		}
		return id
	}
	id := read()
	if id == "" || !p.alive(ctx) {
		p.close()
		return fail()
	}
	return id, func(call context.Context) error {
		if call.Err() != nil || ctx.Err() != nil || !p.alive(call) || read() != id || !p.alive(call) {
			return clusterbootstrap.ErrSessionAuthority
		}
		return nil
	}, p.close, nil
}
