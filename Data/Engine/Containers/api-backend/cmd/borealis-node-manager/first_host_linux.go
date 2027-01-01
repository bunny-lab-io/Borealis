package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	cb "borealis/api-backend/internal/clusterbootstrap"
)

const firstManager = "/opt/Borealis/Data/Engine/Containers/api-backend/dist/borealis-node-manager"
const firstScript = "/opt/Borealis/Data/Engine/K3s/cluster/protected/first-host.sh"

type firstHost struct {
	allocation *os.File
	origin     cb.FirstHostAllocation
	intent     cb.InitialIntent
	inputs     *cb.FirstHostInputs
	boot       string
}

func initializeFirstHost(args []string) error {
	if !cb.PrivateInitialization || len(args) != 1 || os.Geteuid() != 0 || os.Getegid() != 0 || cb.IsPairExecutor() ||
		!sha256First(args[0]) || bootstrapSourceSafeDirectory("/etc/borealis") != nil {
		return cb.ErrSessionAuthority
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Minute)
	defer cancel()
	f, err := os.OpenFile(cb.FirstHostInventory, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return cb.ErrSessionAuthority
	}
	defer f.Close()
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return fmt.Errorf("%w: %w", errFirstPending, cb.ErrMutationBusy)
		}
		return cb.ErrSessionAuthority
	}
	a, err := cb.ReadFirstAllocation(f, args[0])
	if err != nil || cb.CheckFirstHostExecutable(firstManager, a.ManagerSHA256) != nil {
		return errors.New("allocation or installer identity rejected")
	}
	start := time.Now()
	c, raw, err := cb.ReadDevelopmentCatalog(cb.FirstHostCatalog, a.Release, a.Seed.SourceSHA, "bunny-lab-io/Borealis")
	if err != nil {
		return cb.ErrPreparationConfig
	}
	manifest, err := readBootstrapManifest(cb.FirstHostCatalog, c)
	if err != nil || manifest.ManagerSHA256() != a.ManagerSHA256 {
		return cb.ErrPreparationConfig
	}
	h := firstHost{allocation: f, origin: a, intent: cb.InitialIntent{Seed: a.Seed, Release: a.Release, ManifestDigest: fmt.Sprintf("sha256:%x", sha256.Sum256(raw)), ProfileDigest: "sha256:" + args[0], SchemaDigest: cb.InitialSchemaDigest()}}
	if !h.intent.Valid() {
		return cb.ErrPreparationConfig
	}
	h.boot, err = verifyInitialMachine(a.Node, a.Seed.MachineID)
	if err != nil {
		return cb.ErrSessionAuthority
	}
	before, err := os.Stat(cb.FirstHostProgram)
	if err != nil || !before.Mode().IsRegular() || before.Mode()&0022 != 0 {
		return errors.New("fixed bootstrap executable unavailable")
	}
	helper, err := openBootstrapPublicFile(cb.FirstHostProgram, 128<<20)
	if err != nil {
		return cb.ErrPreparationConfig
	}
	defer helper.Close()
	digest, err := hashBootstrapExecutable(ctx, helper)
	if err != nil || digest != a.InstallerSHA256 {
		return errors.New("bootstrap executable identity rejected")
	}
	h.inputs, err = c.FirstInputs(ctx, manifest, a.PlanSHA256)
	if err != nil {
		return fmt.Errorf("catalog or source verification: %w", err)
	}
	log.Printf("first host operation=%s node=%s attempt=1 generation=1 media verified elapsed=%s", a.Seed.OperationID, a.Node, time.Since(start))
	if err = h.check(ctx); err != nil {
		return err
	}
	if err = h.begin(ctx); err == nil {
		err = h.advance(ctx)
	}
	if err == cb.ErrMutationBusy {
		return fmt.Errorf("%w: %w", errFirstPending, err)
	}
	return err
}

func sha256First(d string) bool {
	return len(d) == 64 && strings.Trim(d, "0123456789abcdef") == ""
}

// The provisioning inventory is the positive allocation authority. Kernel
// observations corroborate placement; vacancy checks only veto conflicts.
func (h *firstHost) check(ctx context.Context) error {
	a := h.origin
	now, err := cb.ReadFirstAllocation(h.allocation, strings.TrimPrefix(h.intent.ProfileDigest, "sha256:"))
	if ctx.Err() != nil || err != nil || now != a || verifyBootstrapMachineAndBoot("/etc/machine-id", a.Seed.MachineID, h.boot) != nil {
		return cb.ErrSessionAuthority
	}
	for _, dir := range []string{"/var/lib", "/var/lib/rancher", "/var/lib/rancher/k3s", "/var/lib/rancher/k3s/agent/images", "/var/lib/rancher/k3s/server", "/var/lib/longhorn"} {
		if _, err := os.Lstat(dir); os.IsNotExist(err) && dir != "/var/lib" {
			continue
		}
		var st syscall.Statfs_t
		if bootstrapSourceSafeDirectory(dir) != nil || syscall.Statfs(dir, &st) != nil || cb.FirstStorageID(&st) != a.Filesystem {
			return errors.New("storage allocation changed")
		}
	}
	return nil
}

func (h *firstHost) vacant(ctx context.Context) error {
	for _, path := range []string{"/etc/rancher/k3s", "/var/lib/rancher/k3s", "/var/lib/kubelet", "/var/lib/longhorn", "/etc/kubernetes", "/var/lib/postgresql",
		"/usr/local/bin/k3s", preparedManagerBinary, defaultRevisionPath, defaultSecretPath, defaultRepoRoot + "/Engine/Deploy", defaultRepoRoot + "/Engine/Services", "/etc/borealis/development-catalog.env"} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			return errors.New("existing or inaccessible predecessor state")
		}
	}
	if observeBootstrapAbsentUnits(ctx, []string{"k3s.service", "k3s-agent.service", defaultServiceName}) != nil {
		return errors.New("cannot establish prior service disposition")
	}
	return h.inputs.Reserve("/var/lib")
}

func (h *firstHost) begin(ctx context.Context) error {
	release, err := os.ReadFile("/usr/lib/os-release")
	if err != nil || !supportedUbuntuRelease(release) || !strings.Contains("\n"+string(release)+"\n", "\nVERSION_ID=\""+h.origin.Ubuntu+"\"\n") || !hostHasIPv4(h.origin.Address) {
		return errors.New("unsupported or mismatched original Ubuntu host or address")
	}
	if err = os.Mkdir(initialJournalPath, 0700); err != nil && !os.IsExist(err) {
		return cb.ErrMutationJournal
	}
	if bootstrapSourceSafeDirectory(initialJournalPath) != nil {
		return cb.ErrMutationJournal
	}
	return cb.WithInitialReceipt(ctx, initialJournalPath, true, h.intent, func(j *cb.InitialJournal, p cb.InitialReceipt) error {
		if p.Sequence != 0 {
			return h.check(ctx)
		}
		if err := h.vacant(ctx); err != nil {
			return err
		}
		p = cb.InitialReceipt{Version: 1, Origin: cb.FreshInstallProof{Intent: h.intent.Seed, MachineID: h.origin.Seed.MachineID, VerifiedSHA: h.origin.Seed.SourceSHA,
			SupportedHost: true, VerifiedMedia: true, CapacityReserved: true, NewStorage: true, NoPredecessor: true, NoExternalCustody: true, NoExistingServer: true},
			Identity: cb.InitialIdentity{Intent: h.intent}, Binding: cb.BootstrapDecision{Seed: h.intent.Seed}}
		return h.record(ctx, j, p, cb.InitialPersist)
	})
}

func (h *firstHost) record(ctx context.Context, j *cb.InitialJournal, p cb.InitialReceipt, step cb.BootstrapAction) error {
	order := cb.InitialOrder()
	if p.Sequence >= len(order) || step != order[p.Sequence] || p.Reached(cb.BootstrapSeal) {
		return cb.ErrSessionAuthority
	}
	p.Sequence++
	if !p.Valid(h.intent) {
		return cb.ErrMutationJournal
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return cb.ErrMutationJournal
	}
	return j.Advance(ctx, raw, h.check)
}

// No SQL credentials, arbitrary arguments, inherited shell configuration or
// kubeconfig enter the manager. The short-lived installer and the API helper
// each have one fixed role under the same lock, never a serving entry point.
func (h *firstHost) run(ctx context.Context, phase string, sample *cb.FirstHostSample) error {
	if err := h.check(ctx); err != nil {
		return err
	}
	var cmd *exec.Cmd
	switch phase {
	case "server", "dependencies", "readback":
		cmd = exec.CommandContext(ctx, "/bin/bash", firstScript, phase)
	case "reconcile":
		cmd = exec.CommandContext(ctx, cb.FirstHostProgram, "--protected-first-host")
		raw, err := json.Marshal(sample)
		if err != nil || sample == nil {
			return cb.ErrPreparationConfig
		}
		cmd.Stdin = bytes.NewReader(raw)
	default:
		return cb.ErrSessionAuthority
	}
	cmd.Dir = defaultRepoRoot
	cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/root", "LC_ALL=C",
		voterCatalogEnv + "=" + cb.FirstHostCatalog, "BOREALIS_ENGINE_NODE_NAME=" + h.origin.Node, "BOREALIS_ENGINE_SOURCE_SHA=" + h.origin.Seed.SourceSHA,
		"BOREALIS_PUBLIC_HOSTNAME=" + h.origin.FQDN, "BOREALIS_CLUSTER_SNAPSHOT_CANDIDATE=" + h.origin.Release, "BOREALIS_FIRST_HOST_ALLOCATION=" + strings.TrimPrefix(h.intent.ProfileDigest, "sha256:")}
	cmd.ExtraFiles = []*os.File{h.allocation}
	if phase == "reconcile" {
		p, err := cb.InspectInitialReceipt(ctx, initialJournalPath)
		if err != nil || p.Sequence != sample.Sequence || !p.Valid(h.intent) || p.Reached(cb.BootstrapSeal) {
			return cb.ErrMutationJournal
		}
		closeCheck, err := firstCheckLink(ctx, cmd, func(call context.Context, signal bool) bool {
			if h.check(call) != nil {
				return false
			}
			if signal {
				var observed string
				return initialSignalEvidence(call, p, &observed) == nil && observed == sample.Signal
			}
			var live cb.FirstHostSample
			return h.sampleVoter(call, p, &live) == nil && live.Node == sample.Node && live.Member == sample.Member &&
				live.NodeUID == sample.NodeUID && live.VoterID == sample.VoterID && live.ClusterCA == sample.ClusterCA && live.KubeUID == sample.KubeUID
		})
		if err != nil {
			return err
		}
		defer closeCheck()
	}
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	cmd.WaitDelay = 2 * time.Second
	start := time.Now()
	log.Printf("first host node=%s operation=%s attempt=1 generation=1 phase=%s start", h.origin.Node, h.origin.Seed.OperationID, phase)
	err := cmd.Run()
	log.Printf("first host node=%s operation=%s attempt=1 generation=1 phase=%s elapsed=%s exit=%v", h.origin.Node, h.origin.Seed.OperationID, phase, time.Since(start), err)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// The trusted shell reserves these codes for exhausted read-only
		// watches. Keep the checkpoint. Do not retry the surrounding apply.
		if cmd.ProcessState != nil && (phase == "dependencies" || phase == "readback") {
			steps := [...]string{"cert-manager webhook", "issuer certificates", "artifact claim", "CNPG operator", "Longhorn manager", "snapshot controller"}
			if i := cmd.ProcessState.ExitCode() - 80; i >= 0 && i < len(steps) {
				return fmt.Errorf("%w: %s awaiting %s after %s, reconcile the existing allocation", errFirstPending, phase, steps[i], time.Since(start))
			}
		}
		if phase == "reconcile" && cmd.ProcessState != nil {
			code := cmd.ProcessState.ExitCode()
			if code == 75 {
				return errFirstWait
			}
			return fmt.Errorf("reconcile checkpoint=%d check=%q result uncertain after %s (%w)", sample.Sequence, cb.FirstHostCheck(code).Error(), time.Since(start), err)
		}
		return fmt.Errorf("%s result uncertain after %s (%w)", phase, time.Since(start), err)
	}
	return h.check(ctx)
}

// Append one challenge channel after the allocation FD. Neither mode
// has a command or path-bearing back channel. Parent loss ends authority.
func firstCheckLink(ctx context.Context, cmd *exec.Cmd, current func(context.Context, bool) bool) (func(), error) {
	if len(cmd.ExtraFiles) != 1 || current == nil {
		return nil, cb.ErrSessionAuthority
	}
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	reader := os.NewFile(uintptr(fds[0]), "first-host-parent")
	child := os.NewFile(uintptr(fds[1]), "first-host-child")
	conn, err := net.FileConn(reader)
	reader.Close()
	if err != nil {
		child.Close()
		return nil, err
	}
	childCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer conn.Close()
		serveFirstChecks(childCtx, conn, current)
	}()
	cmd.ExtraFiles = append(cmd.ExtraFiles, child)
	return func() { child.Close(); cancel(); conn.Close(); <-done }, nil
}

func serveFirstChecks(ctx context.Context, c net.Conn, current func(context.Context, bool) bool) {
	var q [17]byte
	for {
		if _, err := io.ReadFull(c, q[:]); err != nil || q[0] != 'v' && q[0] != 's' || ctx.Err() != nil {
			return
		}
		check, end := context.WithTimeout(ctx, 30*time.Second)
		ok := current(check, q[0] == 's') && check.Err() == nil
		end()
		if !ok {
			return
		}
		if n, err := c.Write(q[:]); err != nil || n != len(q) {
			return
		}
	}
}

var errFirstWait = errors.New("waiting for independent first-host readback")

func (h *firstHost) advance(ctx context.Context) error {
	var serverPrepared, targetsVerified, dependenciesVerified bool
	var last int
	delay := time.Second
	for {
		p, err := cb.InspectInitialReceipt(ctx, initialJournalPath)
		if err == cb.ErrMutationBusy {
			return err
		}
		if err != nil || !p.Valid(h.intent) || p.Sequence < last {
			return cb.ErrMutationJournal
		}
		if err = h.check(ctx); err != nil {
			return err
		}
		if last != p.Sequence {
			log.Printf("first host node=%s operation=%s attempt=1 generation=1 checkpoint=%d pending=%q", h.origin.Node, h.origin.Seed.OperationID, p.Sequence, p.PendingExternal())
			last = p.Sequence
			delay = time.Second
		}
		if p.Reached(cb.BootstrapSeal) {
			// Starting the already installed unit is idempotent; never run its
			// installer or alter its registration on this side of the seal.
			return h.startService(ctx, p)
		}
		sample := cb.FirstHostSample{Intent: h.intent, Sequence: p.Sequence, Ubuntu: h.origin.Ubuntu, Archive: h.inputs.Archive}
		switch {
		case !p.Reached(cb.InitialServer):
			err = h.checkpoint(ctx, p, cb.InitialServer, nil)
		case !p.Reached(cb.InitialBindServer):
			if !serverPrepared {
				err = h.prepare(ctx, p)
				serverPrepared = err == nil
				if err != nil {
					return err
				}
			}
			if err = h.sample(ctx, p, &sample); err == nil {
				err = h.checkpoint(ctx, p, cb.InitialBindServer, &sample)
			}
		case !p.Reached(cb.InitialDependencies):
			if err = h.sample(ctx, p, &sample); err == nil {
				err = h.consumed(ctx)
				if err == nil {
					targetsVerified = true
					err = h.checkpoint(ctx, p, cb.InitialDependencies, nil)
				}
			}
		default:
			if err = h.sample(ctx, p, &sample); err != nil {
				break
			}
			if !targetsVerified {
				if err = h.consumed(ctx); err != nil {
					break
				}
				targetsVerified = true
			}
			if !dependenciesVerified {
				if _, stat := os.Lstat(defaultRevisionPath); p.Sequence == 4 && os.IsNotExist(stat) {
					if err = h.run(ctx, "dependencies", nil); err != nil {
						break
					}
				}
				if err = h.run(ctx, "readback", nil); err != nil {
					break
				}
				dependenciesVerified = true
			}
			sample.Consumed = h.inputs.Operand
			err = h.run(ctx, "reconcile", &sample)
		}
		if err != nil && !errors.Is(err, errFirstWait) {
			return err
		}
		after, e := cb.InspectInitialReceipt(ctx, initialJournalPath)
		if e != nil || !after.Valid(h.intent) || after.Sequence < p.Sequence || after.Sequence > p.Sequence+1 {
			return cb.ErrMutationUnknown
		}
		if after.Sequence == p.Sequence {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
			delay = min(delay*2, 15*time.Second)
		}
	}
}

func (h *firstHost) checkpoint(ctx context.Context, p cb.InitialReceipt, a cb.BootstrapAction, s *cb.FirstHostSample) error {
	return cb.WithInitialReceipt(ctx, initialJournalPath, false, h.intent, func(j *cb.InitialJournal, r cb.InitialReceipt) error {
		if r != p {
			return cb.ErrMutationJournal
		}
		if a == cb.InitialServer {
			if err := h.vacant(ctx); err != nil {
				return err
			}
		}
		if a == cb.InitialBindServer {
			if s == nil || s.Sequence != r.Sequence {
				return cb.ErrSessionAuthority
			}
			r.Binding.KubeSystemUID = s.KubeUID
			r.Identity.NodeUID, r.Identity.ClusterCADigest, r.Identity.VoterID = s.NodeUID, s.ClusterCA, s.VoterID
		}
		return h.record(ctx, j, r, a)
	})
}

func (h *firstHost) prepare(ctx context.Context, p cb.InitialReceipt) error {
	return cb.WithInitialReceipt(ctx, initialJournalPath, false, h.intent, func(j *cb.InitialJournal, r cb.InitialReceipt) error {
		if r != p || r.PendingExternal() != cb.InitialServer {
			return cb.ErrMutationJournal
		}
		check := func(c context.Context) error {
			if j.Check(c) != nil {
				return cb.ErrMutationJournal
			}
			return h.check(c)
		}
		if check(ctx) != nil {
			return cb.ErrSessionAuthority
		}
		// K3s install.sh disables or removes an existing unit even when
		// SKIP_START is set. Publish the same fixed server definition used
		// by native preparation, then reconcile the exact installed unit.
		root, err := os.OpenRoot("/")
		if err != nil {
			return errBootstrapSource
		}
		defer root.Close()
		unit := "etc/systemd/system/k3s.service"
		if _, e := root.Lstat(unit); os.IsNotExist(e) {
			if _, e := root.Lstat("var/lib/rancher/k3s/server"); !os.IsNotExist(e) {
				return cb.ErrMutationUnknown
			}
			if err := h.preparePackages(ctx, check); err != nil {
				return fmt.Errorf("offline first-server prerequisites: %w", err)
			}
			if err := os.MkdirAll("/var/lib/rancher/k3s/agent/images", 0755); err != nil {
				return err
			}
			if err := h.inputs.Stage(ctx, check); err != nil {
				return err
			}
		} else if e != nil {
			return cb.ErrMutationUnknown
		}
		for _, file := range []bootstrapHostFile{
			{path: unit + ".env", mode: 0600, data: []byte{}},
			{path: unit, mode: 0644, data: []byte(cb.PrejoinK3sServiceUnit)},
		} {
			if _, err := root.Lstat(file.path); os.IsNotExist(err) {
				if err := publishFirstUnit(root, file, h.origin.Seed.OperationID, func() error { return check(ctx) }); err != nil {
					return err
				}
			}
			if proveBootstrapHostFileGroup(root, file, 0) != nil {
				return cb.ErrMutationUnknown
			}
		}
		return h.run(ctx, "server", nil)
	})
}

// Only the no-replace final name is authoritative. Do not adopt,
// truncate or collide with scratch left by a killed installer.
func publishFirstUnit(root *os.Root, file bootstrapHostFile, operation string, check func() error) error {
	file.pending = ".first-host-" + operation + "-" + rand.Text()
	return publishBootstrapHostFile(root, file, check)
}

// Keep first-host prerequisites narrower than joining host preparation. Take
// only absent firewall and NFS packages and their immediate pinned dependencies
// on supported base images. APT must still establish the complete dependency
// solution, with no removals, upgrades, external downloads or extra installs.
func firstServerPackages(suite string, raw []byte) (*bootstrapHostPackagePlan, error) {
	p, err := newBootstrapHostPackagePlan(suite, "/var/lib", bootstrapHostInstallBase, raw)
	if err != nil {
		return nil, err
	}
	installed := func(name string) bool {
		return p.before[name+":amd64"].State == "install ok installed" || p.before[name+":all"].State == "install ok installed"
	}
	for _, name := range []string{"ca-certificates", "curl", "kmod", "open-iscsi", "python3"} {
		if !installed(name) {
			return nil, fmt.Errorf("missing base prerequisite %s: %w", name, cb.ErrPreparationConfig)
		}
	}
	firewall, nfs := !installed("iptables"), !installed("nfs-common")
	selected := p.selected[:0]
	for _, pin := range p.selected {
		switch pin.Name {
		case "iptables", "libip4tc2", "libip6tc2", "libxtables12", "netbase", "libmnl0", "libnetfilter-conntrack3", "libnfnetlink0", "libnftnl11":
			if firewall {
				selected = append(selected, pin)
			}
		case "nfs-common", "keyutils", "libevent-core-2.1-7t64", "libnfsidmap1", "libtirpc3t64", "libwrap0", "rpcbind", "ucf":
			if nfs {
				selected = append(selected, pin)
			}
		}
	}
	p.initial, p.selected = true, selected
	return p, nil
}

func (h *firstHost) preparePackages(ctx context.Context, check func(context.Context) error) (result error) {
	suite, err := cb.HostPackageSuiteForVersion(h.origin.Ubuntu)
	if err != nil {
		return err
	}
	read := func(ctx context.Context) ([]byte, error) { return readBootstrapDockerProbe(ctx, "packages") }
	raw, err := read(ctx)
	if err != nil {
		return err
	}
	p, err := firstServerPackages(suite, raw)
	if err != nil || !p.needsInstall() {
		return err
	}
	packages, err := h.inputs.StagePackages(ctx, suite, check)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, packages.Close()) }()
	observe := bootstrapHostStepObserver(func(step bootstrapSourceStage, status string, elapsed time.Duration) {
		log.Printf("first host operation=%s node=%s attempt=1 generation=1 pre-server suite=%s absent=%d stage=%s status=%s elapsed=%s", h.origin.Seed.OperationID, h.origin.Node, suite, len(p.selected), step, status, elapsed)
	})
	ctx = context.WithValue(ctx, bootstrapHostStepObserverKey{}, observe)
	return packages.WithArchives(ctx, check, func(ctx context.Context, directory string, _ []cb.HostPackagePin) error {
		p.directory = directory
		return withBootstrapAPTCacheMetadata(ctx, directory, check, func(ctx context.Context, _ string) error {
			if err := h.inputs.Reserve("/var/lib"); err != nil {
				return err
			}
			return applyBootstrapPackagePlan(ctx, p, func() error { return check(ctx) }, read, func(ctx context.Context, spec bootstrapHostCommandSpec, simulate bool) ([]byte, error) {
				call, cancel := context.WithTimeout(ctx, spec.timeout)
				defer cancel()
				output := &bootstrapDockerOutput{}
				var sink io.Writer = io.Discard
				if simulate {
					sink = output
				}
				err := executeBootstrapLockedCommand(call, spec, sink, h.allocation)
				return output.Bytes(), err
			})
		})
	})
}
