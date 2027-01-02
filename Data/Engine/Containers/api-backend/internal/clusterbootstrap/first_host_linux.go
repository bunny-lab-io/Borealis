package clusterbootstrap

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// The API child and its parent are pinned together. Only these numeric
// diagnostics cross the process boundary. They never imply settlement.
type FirstHostCheck int

const (
	FirstKubeClient FirstHostCheck = 90 + iota
	FirstCatalog
	FirstRender
	FirstDatabaseRecipe
	FirstMember
	FirstController
	FirstQuiescence
	FirstArtifacts
	FirstLabels
	FirstDependencies
	FirstWireGuard
	FirstSigning
	FirstDeadline
	FirstJournal
	FirstEffect
	FirstPrimaryStatus
	FirstDatabasePlacement
	FirstDatabaseImage
	FirstDatabaseStorage
	FirstSQLRoute
	FirstSQLJob
	FirstSQLAdmission
	FirstReconcile
)

func (c FirstHostCheck) Error() string {
	names := [...]string{
		"pinned K3s client identity", "authenticated image inventory", "permanent workload rendering",
		"initial database recipe", "installation and voter identity", "controller ownership",
		"workload quiescence", "artifact volume binding", "Node identity, readiness and labels",
		"pinned resource creation or readback", "WireGuard identity", "initial signing custody",
		"child deadline", "journal consistency", "external effect settlement",
		"CNPG primary identity and status", "CNPG Pod placement and readiness",
		"PostgreSQL image identity", "CNPG claim and volume binding",
		"initializer writable route and credential provenance", "initializer Job observation",
		"initializer Job admission", "initial custody reconciliation",
	}
	if i := int(c - FirstKubeClient); i >= 0 && i < len(names) {
		return names[i]
	}
	return "unclassified first-host check"
}

const (
	FirstHostInventory = "/etc/borealis/first-host.json"
	FirstHostJournal   = "/etc/borealis/initial-bootstrap"
	FirstHostCatalog   = "/var/lib/borealis-artifacts/candidates"
	FirstHostProgram   = "/opt/Borealis/Data/Engine/Containers/api-backend/dist/api-backend"
)

// Supplied by the trusted provisioning owner, independently of the media.
// This private profile allocates only new local K3s and Longhorn roots on
// the identified filesystem. It cannot adopt a previous or remote store.
type FirstHostAllocation struct {
	Seed                                                  InstallationSeed
	Release, PlanSHA256, ManagerSHA256, InstallerSHA256   string
	Node, Address, Ubuntu, Filesystem, AllocationID, FQDN string
	Storage, Predecessor, ExternalCustody                 string
	Attempt                                               int
}

func (a FirstHostAllocation) Valid() bool {
	if len(a.FQDN) > 253 || !strings.Contains(a.FQDN, ".") {
		return false
	}
	if _, err := netip.ParseAddr(a.FQDN); err == nil {
		return false
	}
	for _, label := range strings.Split(a.FQDN, ".") {
		if !sessionHostname.MatchString(label) {
			return false
		}
	}
	ip, err := netip.ParseAddr(a.Address)
	ids := []string{a.Seed.ClusterID, a.Seed.OriginalNodeID, a.Seed.OperationID, a.AllocationID}
	slices.Sort(ids)
	for i, id := range ids {
		if !nonzeroPreparationUUID(id) || (i > 0 && id == ids[i-1]) {
			return false
		}
	}
	digests := []string{a.PlanSHA256, a.ManagerSHA256, a.InstallerSHA256, strings.TrimPrefix(a.Release, "dev-")}
	for _, h := range digests {
		if !digestPattern.MatchString(h) || strings.Trim(h, "0") == "" {
			return false
		}
	}
	return a.Seed.Valid() && strings.Trim(a.Seed.SourceSHA, "0") != "" && a.Seed.Generation == 1 && a.Attempt == 1 && sessionMachineID.MatchString(a.Seed.MachineID) &&
		strings.Trim(a.Seed.MachineID, "0") != "" && strings.HasPrefix(a.Release, "dev-") && sessionHostname.MatchString(a.Node) &&
		err == nil && ip.Is4() && ip.IsPrivate() && ip.String() == a.Address && a.Storage == "new-local-k3s-and-longhorn" &&
		a.Predecessor == "none" && a.ExternalCustody == "none" && len(a.Filesystem) == 16 && strings.Trim(a.Filesystem, "0123456789abcdef") == "" && strings.Trim(a.Filesystem, "0") != "" && (a.Ubuntu == "24.04" || a.Ubuntu == "26.04")
}

// Every field, including the original attempt, is committed by the profile
// digest in journal slot one. Reject duplicate keys and ambiguous encodings.
func ReadFirstAllocation(f *os.File, digest string) (FirstHostAllocation, error) {
	var a FirstHostAllocation
	if !PrivateInitialization || os.Geteuid() != 0 || f == nil {
		return a, ErrSessionAuthority
	}
	st, err := f.Stat()
	path, e := filepath.EvalSymlinks(FirstHostInventory)
	current, cerr := os.Lstat(FirstHostInventory)
	if err != nil || e != nil || cerr != nil || path != FirstHostInventory || !os.SameFile(st, current) || st.Mode() != 0600 || st.Size() > 4096 || st.Size() < 1 ||
		st.Sys().(*syscall.Stat_t).Uid != 0 || st.Sys().(*syscall.Stat_t).Nlink != 1 {
		return a, ErrSessionAuthority
	}
	raw := make([]byte, st.Size())
	if _, err = f.ReadAt(raw, 0); err != nil {
		return a, ErrSessionAuthority
	}
	return parseFirstAllocation(raw, digest)
}

func parseFirstAllocation(raw []byte, digest string) (FirstHostAllocation, error) {
	var a FirstHostAllocation
	if developmentHash(raw) != digest || json.Unmarshal(raw, &a) != nil || !a.Valid() {
		return FirstHostAllocation{}, ErrSessionAuthority
	}
	encoded, _ := json.Marshal(a)
	if !bytes.Equal(append(encoded, '\n'), raw) {
		return FirstHostAllocation{}, ErrSessionAuthority
	}
	return a, nil
}

// Only a fixed installer child can consume a sample. The descriptor is
// inherited from the exclusive installer and contains no credentials.
type FirstHostSample struct {
	Node                      K3sJoinedNodeIdentity
	Member                    string
	Members                   json.RawMessage
	Ubuntu, Signal, ClusterCA string
	KubeUID, NodeUID          string
	VoterID                   uint64
	Archive                   InitialPostgresArchive
	Consumed                  ExternalImageProof
	Sequence                  int
	Intent                    InitialIntent
}

// The child additionally takes the ordinary journal lock and revalidates
// live ownership at the effect. The inventory lock spans child lifetimes.
func RefreshFirstHostSignal(ctx context.Context, s FirstHostSample) error {
	return refreshFirst(ctx, s, 's')
}
func RefreshFirstHostSample(ctx context.Context, s FirstHostSample) error {
	return refreshFirst(ctx, s, 'v')
}

// FD 4 is one private socketpair for one launch under the inventory lock.
// No endpoint, credential, manifest or argument is accepted on this channel.
// On timeout no later call can use a delayed affirmative response.
func refreshFirst(ctx context.Context, s FirstHostSample, op byte) error {
	if RecheckFirstHostSample(ctx, s) != nil {
		return ErrSessionAuthority
	}
	fd, err := syscall.Dup(4)
	if err != nil {
		return ErrSessionAuthority
	}
	f := os.NewFile(uintptr(fd), "first-host-check")
	conn, err := net.FileConn(f)
	f.Close()
	if err != nil {
		return ErrSessionAuthority
	}
	defer conn.Close()
	if firstExchange(ctx, conn, op) != nil {
		return ErrSessionAuthority
	}
	return RecheckFirstHostSample(ctx, s)
}

func firstExchange(ctx context.Context, c net.Conn, op byte) error {
	end := time.Now().Add(30 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(end) {
		end = d
	}
	if ctx.Err() != nil || c.SetDeadline(end) != nil {
		return ErrSessionAuthority
	}
	var q, reply [17]byte
	q[0] = op
	rand.Read(q[1:])
	if n, err := c.Write(q[:]); err != nil || n != len(q) {
		return ErrSessionAuthority
	}
	if _, err := io.ReadFull(c, reply[:]); err != nil || q != reply {
		return ErrSessionAuthority
	}
	return ctx.Err()
}

func CheckFirstHostSample(ctx context.Context, s FirstHostSample) error {
	if err := checkFirstSample(ctx, s, true); err != nil {
		return err
	}
	syscall.CloseOnExec(3)
	syscall.CloseOnExec(4)
	return nil
}
func RecheckFirstHostSample(ctx context.Context, s FirstHostSample) error {
	return checkFirstSample(ctx, s, false)
}
func checkFirstSample(ctx context.Context, s FirstHostSample, full bool) error {
	if !PrivateInitialization || ctx.Err() != nil || !s.Intent.Valid() || s.Sequence < 2 || s.Sequence > slices.Index(initialOrder, BootstrapSeal) {
		return ErrSessionAuthority
	}
	if _, err := os.Lstat(filepath.Join(FirstHostJournal, initialName(slices.Index(initialOrder, BootstrapSeal)+1))); !os.IsNotExist(err) {
		return ErrSessionAuthority
	}
	fd, err := syscall.Dup(3)
	if err != nil {
		return ErrSessionAuthority
	}
	f := os.NewFile(uintptr(fd), "first-host-inventory")
	defer f.Close()
	a, err := ReadFirstAllocation(f, strings.TrimPrefix(s.Intent.ProfileDigest, "sha256:"))
	if err != nil || a.Seed != s.Intent.Seed || a.Release != s.Intent.Release || a.Node != s.Node.Hostname || a.Address != s.Node.Address ||
		a.Ubuntu != s.Ubuntu || a.Seed.MachineID != s.Node.MachineID || syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return ErrSessionAuthority
	}
	if full {
		return CheckFirstHostExecutable(FirstHostProgram, a.InstallerSHA256)
	}
	proc, err := os.Stat("/proc/self/exe")
	installed, cerr := os.Lstat(FirstHostProgram)
	if err != nil || cerr != nil || !os.SameFile(proc, installed) {
		return ErrSessionAuthority
	}
	return ctx.Err()
}

func CheckFirstHostExecutable(path, expected string) error {
	f, err := os.Open("/proc/self/exe")
	if err != nil {
		return ErrSessionAuthority
	}
	defer f.Close()
	running, err := f.Stat()
	intended, e := os.Lstat(path)
	if err != nil || e != nil || !os.SameFile(running, intended) || !intended.Mode().IsRegular() || intended.Mode().Perm()&0022 != 0 ||
		intended.Size() > 128<<20 || intended.Sys().(*syscall.Stat_t).Uid != 0 {
		return ErrSessionAuthority
	}
	hash := sha256.New()
	if _, err = io.Copy(hash, f); err != nil || hex.EncodeToString(hash.Sum(nil)) != expected {
		return ErrSessionAuthority
	}
	return nil
}

// Keep path selection inside the authenticated plan verifier.
func (c *DevelopmentCatalog) FirstPostgres(parent, planSHA string, pins []byte) (InitialPostgresArchive, error) {
	var none InitialPostgresArchive
	root, err := os.OpenRoot(parent)
	if err != nil {
		return none, ErrImageArchive
	}
	defer root.Close()
	raw, err := readCandidateFile(root, "first-boot.json", 64<<10)
	if err != nil || developmentHash(raw) != planSHA {
		return none, ErrImageArchive
	}
	objects, err := c.initialMedia(raw)
	var lock struct {
		Postgres struct{ Image, AMD64, Config string }
	}
	if err != nil || json.Unmarshal(pins, &lock) != nil {
		return none, ErrImageArchive
	}
	_, idx, ok := strings.Cut(lock.Postgres.Image, "@")
	obj := objects[postgresArchiveName]
	p := InitialPostgresArchive{PostgresImageRepository + "@" + idx, lock.Postgres.AMD64, lock.Postgres.Config, obj.SHA256, obj.Size}
	if !ok || !p.Valid() {
		return none, ErrImageArchive
	}
	return p, nil
}

func FirstStorageID(st *syscall.Statfs_t) string {
	return fmt.Sprintf("%08x%08x", uint32(st.Fsid.X__val[0]), uint32(st.Fsid.X__val[1]))
}
