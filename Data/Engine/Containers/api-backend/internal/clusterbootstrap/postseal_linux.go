package clusterbootstrap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"time"
)

const PostSealMode = "--protected-post-seal"

// One authenticated call. The host, never the workload, supplies the
// installation sample and the kernel-observed container.
type PostSealCall struct {
	Sample  FirstHostSample
	Request InitialRequest
	Caller  InitialCaller
	Peer    string
}

func (c PostSealCall) Matches(p InitialReceipt, now time.Time) bool {
	s, q := c.Sample, c.Request
	return PrivateInitialization && !IsPairExecutor() && q.Valid(now) && q.caller(c.Caller) && digestPattern.MatchString(c.Peer) &&
		p.Valid(s.Intent) && p.Reached(BootstrapSeal) && p.Sequence == s.Sequence && p.ControllerUID == q.Deployment &&
		s.Node.Hostname == q.Node && s.Node.MachineID == p.Binding.Seed.MachineID && s.KubeUID == p.Binding.KubeSystemUID &&
		s.ClusterCA == p.Identity.ClusterCADigest && s.NodeUID == p.Identity.NodeUID && s.VoterID == p.Identity.VoterID &&
		InitialSignalVerified(s.Ubuntu, s.Signal) && s.Archive.Valid() &&
		(q.Action == ObserveInitial || q.Action == ClaimInitial && !p.Reached(InitialClaim) || q.Action == CompleteInitial && p.Reached(InitialClaim))
}

// The child can ask for a peer recheck or for a fresh local voter
// observation only. An inherited connection dies with its pinned manager.
// This is independent of the installer's inventory lock and pre-seal mode.
func (c PostSealCall) Parent(ctx context.Context, inventory *os.File, link *os.File) (net.Conn, error) {
	if os.Geteuid() != 0 || os.Getegid() != 0 || inventory == nil || link == nil || !PrivateInitialization || ctx.Err() != nil {
		return nil, ErrSessionAuthority
	}
	s := c.Sample
	a, err := ReadFirstAllocation(inventory, strings.TrimPrefix(s.Intent.ProfileDigest, "sha256:"))
	if err != nil || a.Seed != s.Intent.Seed || a.Release != s.Intent.Release || a.Ubuntu != s.Ubuntu || a.Node != s.Node.Hostname || a.Address != s.Node.Address ||
		CheckFirstHostExecutable(FirstHostProgram, a.InstallerSHA256) != nil {
		return nil, ErrSessionAuthority
	}
	peer, err := syscall.GetsockoptUcred(int(link.Fd()), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	if err != nil || peer.Pid < 2 || int(peer.Pid) != os.Getppid() || peer.Uid != 0 || peer.Gid != 0 {
		return nil, ErrSessionAuthority
	}
	parent, err := os.Open(fmt.Sprintf("/proc/%d/exe", peer.Pid))
	if err != nil {
		return nil, ErrSessionAuthority
	}
	defer parent.Close()
	st, e := parent.Stat()
	installed, ee := os.Lstat("/usr/local/sbin/borealis-node-manager")
	if e != nil || ee != nil || !installed.Mode().IsRegular() || installed.Mode().Perm()&0022 != 0 || installed.Sys().(*syscall.Stat_t).Uid != 0 || !os.SameFile(st, installed) || st.Size() > 128<<20 {
		return nil, ErrSessionAuthority
	}
	h := sha256.New()
	if _, err := io.Copy(h, contextReader{ctx, parent}); err != nil || hex.EncodeToString(h.Sum(nil)) != a.ManagerSHA256 {
		return nil, ErrSessionAuthority
	}
	return net.FileConn(link)
}

func CheckPostSealParent(ctx context.Context, conn net.Conn, voter bool) error {
	op := byte('s')
	if voter {
		op = 'v'
	}
	if firstExchange(ctx, conn, op) != nil {
		return ErrSessionAuthority
	}
	return ctx.Err()
}
