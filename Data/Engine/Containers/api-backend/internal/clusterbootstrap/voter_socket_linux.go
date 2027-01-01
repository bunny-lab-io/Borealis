package clusterbootstrap

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Only this child directory is mounted into the controller. The systemd
// runtime directory containing the action socket may be recreated on restart.
const VoterDirectory = "/etc/borealis/voter"
const VoterSocket = VoterDirectory + "/observe.sock"

// One challenge-bound sample. The manager can corroborate the installation,
// caller and current voters but cannot grant SQL tenure. The controller must
// re-read the tenure before use. Acquisition can reach only that lease CAS.
type VoterRequest struct {
	InitialRequest
	Installation, Namespace, NodeUID, ReplicaSet, Completion, Address string
	Operation, Owner, Release, TargetRelease, TargetSHA               string
	Attempt, Generation, LeaseUntil                                   int64
	Acquisition                                                       bool
	Peers                                                             []string
	Joined                                                            *VoterPreparation `json:",omitempty"`
}

type VoterObservation struct {
	Boot   string
	Roster K3sMembership
}

func (q VoterRequest) Valid(now time.Time) bool {
	r := q.InitialRequest
	r.Revision = ""
	if !r.Valid(now) || r.Action != ObserveInitial || !shaPattern.MatchString(q.Revision) ||
		!strings.HasPrefix(q.Release, "dev-") || !digestPattern.MatchString(q.Release[4:]) ||
		!strings.HasPrefix(q.Completion, "sha256:") || !digestPattern.MatchString(q.Completion[7:]) ||
		!voterPodName(q.Holder) || !voterPodName(q.Owner) ||
		q.Generation < 1 || q.LeaseUntil <= 0 || q.Acquisition != (now.UnixMilli() >= q.LeaseUntil) ||
		!q.Acquisition && q.Owner != q.Holder ||
		q.Operation == "" && q.Attempt != 0 || q.Operation != "" && (!nonzeroPreparationUUID(q.Operation) || q.Attempt < 1) {
		return false
	}
	if q.TargetRelease != "" || q.TargetSHA != "" {
		if q.Operation == "" || !strings.HasPrefix(q.TargetRelease, "dev-") || !digestPattern.MatchString(q.TargetRelease[4:]) || !shaPattern.MatchString(q.TargetSHA) ||
			(q.TargetRelease == q.Release) != (q.TargetSHA == q.Revision) {
			return false
		}
	}
	seen := map[string]bool{}
	for _, id := range []string{q.Installation, q.Namespace, q.NodeUID, q.Deployment, q.ReplicaSet, q.ControllerPod, q.Nonce} {
		if !nonzeroPreparationUUID(id) || seen[id] || id == q.Operation {
			return false
		}
		seen[id] = true
	}
	if j := q.Joined; j != nil && (q.Operation != "" || len(q.Peers) != 3 || !nonzeroPreparationUUID(j.Admission) || j.Attempt < 1 ||
		!digestPattern.MatchString(j.Digest) || !digestPattern.MatchString(j.Manifest) || !nonzeroPreparationUUID(j.Boot) ||
		j.ID == 0 || !ValidK3sMemberName(j.Name, q.Node)) {
		return false
	}
	peers := q.Peers
	if len(peers) == 0 {
		peers = []string{q.Address}
	} else if !slices.IsSorted(peers) || !slices.Contains(peers, q.Address) {
		return false
	} else if len(peers) != 3 && !(len(peers) == 2 && q.Operation != "" && q.Joined == nil && q.TargetSHA == "") {
		// Only a founder observing an active operation may encounter two
		// voters. The controller must still bind the exact preparation.
		return false
	}
	for i, s := range peers {
		ip, err := netip.ParseAddr(s)
		if err != nil || !ip.Is4() || !ip.IsPrivate() || ip.String() != s || i > 0 && peers[i-1] == s {
			return false
		}
	}
	return true
}

func voterPodName(s string) bool {
	if !strings.HasPrefix(s, "borealis-cluster-controller-") || len(s) > 253 || strings.HasSuffix(s, "-") {
		return false
	}
	for _, c := range s {
		if c != '-' && !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'z') {
			return false
		}
	}
	return true
}

func (o VoterObservation) matches(q VoterRequest) bool {
	peers := q.Peers
	if len(peers) == 0 {
		peers = []string{q.Address}
	}
	r := o.Roster
	if q.Joined != nil && r.LocalID != q.Joined.ID {
		return false
	}
	if !nonzeroPreparationUUID(o.Boot) || !r.Voting || len(r.Members) != len(peers) {
		return false
	}
	for i, m := range r.Members {
		j := strings.LastIndexByte(m.Name, '-')
		if m.Learner || m.ID == 0 || q.Joined != nil && m.ID == r.LocalID && m.Name != q.Joined.Name || m.Address != peers[i] || j < 1 || !ValidK3sMemberName(m.Name, m.Name[:j]) ||
			(m.Address == q.Address) != (m.ID == r.LocalID) || (m.Address == q.Address) != (m.Name[:j] == q.Node) {
			return false
		}
		for _, earlier := range r.Members[:i] {
			if earlier.ID == m.ID || earlier.Name == m.Name {
				return false
			}
		}
	}
	return true
}

// A new connection for each proof survives listener replacement. The
// server-generated challenge is never reused, even across manager restarts.
// One bounded canonical request per connection, no other verbs or paths.
type voterFrame struct {
	Challenge [32]byte
	Request   VoterRequest
}
type voterReply struct {
	Binding [32]byte
	Sample  VoterObservation
}

func readVoterFrame(c *net.UnixConn, v any) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(c, 4097))
	if err != nil || len(raw) > 4096 || json.Unmarshal(raw, v) != nil {
		return nil, ErrSessionAuthority
	}
	canon, err := json.Marshal(v)
	if err != nil || !bytes.Equal(canon, raw) {
		return nil, ErrSessionAuthority
	}
	return raw, nil
}

func ServeVoterObservation(ctx context.Context, c *net.UnixConn, observe func(context.Context, VoterRequest) (VoterObservation, error)) error {
	if !PrivateInitialization || IsPairExecutor() || c == nil || observe == nil || ctx.Err() != nil {
		return ErrSessionAuthority
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if c.SetDeadline(deadline) != nil {
		return ErrSessionAuthority
	}
	var challenge [32]byte
	rand.Read(challenge[:])
	if _, err := c.Write(challenge[:]); err != nil {
		return ErrSessionAuthority
	}
	var f voterFrame
	raw, err := readVoterFrame(c, &f)
	if err != nil || f.Challenge != challenge || !f.Request.Valid(time.Now()) || ctx.Err() != nil {
		return ErrSessionAuthority
	}
	ctx, stop := context.WithDeadline(ctx, time.UnixMilli(f.Request.Expires))
	defer stop()
	o, err := observe(ctx, f.Request)
	if err != nil || ctx.Err() != nil || !f.Request.Valid(time.Now()) || !o.matches(f.Request) {
		return ErrSessionAuthority
	}
	reply, err := json.Marshal(voterReply{sha256.Sum256(raw), o})
	if err != nil || len(reply) > 4096 {
		return ErrSessionAuthority
	}
	if _, err := c.Write(reply); err != nil {
		return ErrSessionAuthority
	}
	return c.CloseWrite()
}

func ObserveVoters(ctx context.Context, q VoterRequest) (VoterObservation, error) {
	return observeVotersAt(ctx, q, VoterSocket)
}

func observeVotersAt(ctx context.Context, q VoterRequest, path string) (VoterObservation, error) {
	var none VoterObservation
	if !PrivateInitialization || IsPairExecutor() || ctx.Err() != nil || !q.Valid(time.Now()) {
		return none, ErrSessionAuthority
	}
	ctx, cancel := context.WithDeadline(ctx, time.UnixMilli(q.Expires))
	defer cancel()
	ctx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return none, ErrSessionAuthority
	}
	defer c.Close()
	conn := c.(*net.UnixConn)
	sc, err := conn.SyscallConn()
	if err != nil {
		return none, ErrSessionAuthority
	}
	var cred *unix.Ucred
	var peerErr error
	if sc.Control(func(fd uintptr) { cred, peerErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }) != nil ||
		peerErr != nil || cred == nil || cred.Uid != 0 || cred.Gid != 0 {
		return none, ErrSessionAuthority
	}
	return exchangeVoter(ctx, conn, q)
}
func exchangeVoter(ctx context.Context, c *net.UnixConn, q VoterRequest) (VoterObservation, error) {
	var none VoterObservation
	deadline, ok := ctx.Deadline()
	if !ok || c.SetDeadline(deadline) != nil {
		return none, ErrSessionAuthority
	}
	abort := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer abort()
	f := voterFrame{Request: q}
	if _, err := io.ReadFull(c, f.Challenge[:]); err != nil || ctx.Err() != nil || !q.Valid(time.Now()) {
		return none, ErrSessionAuthority
	}
	raw, err := json.Marshal(f)
	if err != nil || len(raw) > 4096 {
		return none, ErrSessionAuthority
	}
	if _, err = c.Write(raw); err != nil || c.CloseWrite() != nil {
		return none, ErrSessionAuthority
	}
	var a voterReply
	if _, err = readVoterFrame(c, &a); err != nil || ctx.Err() != nil || a.Binding != sha256.Sum256(raw) || !q.Valid(time.Now()) || !a.Sample.matches(q) {
		return none, ErrSessionAuthority
	}
	return a.Sample, nil
}

// Read the current supervisor roster, never manufacture it from the pending
// plan. A settled observer refuses transitional learners and partial cohorts.
func (q VoterRequest) VerifyVoters(node, roster []byte, machine, boot, name string, localID uint64) (VoterObservation, error) {
	var none VoterObservation
	if !q.Valid(time.Now()) || localID == 0 || !ValidK3sMemberName(name, q.Node) {
		return none, ErrSessionAuthority
	}
	n, err := parseK3sJoinedNodeIdentity(node, K3sJoinedNodeIdentity{Hostname: q.Node, Address: q.Address, MachineID: machine, BootID: boot, K3sVersion: K3sPins().Version}, false)
	if err != nil || !n.Ready || n.NodeUID != q.NodeUID {
		return none, ErrSessionAuthority
	}
	addresses := q.Peers
	if len(addresses) == 0 {
		addresses = []string{q.Address}
	}
	r, err := parseMembershipCount(roster, n.Address, addresses, name, len(addresses), len(addresses))
	o := VoterObservation{Boot: n.BootID, Roster: r}
	if err != nil || r.LocalID != localID || !o.matches(q) {
		return none, ErrSessionAuthority
	}
	return o, nil
}
