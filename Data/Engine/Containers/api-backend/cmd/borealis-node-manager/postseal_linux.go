package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	cb "borealis/api-backend/internal/clusterbootstrap"
)

// The manager authenticates the action Job before invoking the one private
// child. It does not open or convey the host kubeconfig, a SQL URI or a
// caller-selected action. Pending control is serialized; no waiting queue of
// grants can build up while a slow child is being reconciled.
func (m *manager) attachInitialControl() {
	if !cb.PrivateInitialization || m.installed == nil || m.repoRoot != defaultRepoRoot || os.Geteuid() != 0 || cb.IsPairExecutor() {
		return
	}
	slot := make(chan struct{}, 1)
	var recipes cb.FirstSourceProof
	m.bootstrap = &cb.InitialManager{Node: m.nodeName, Control: func(ctx context.Context, q cb.InitialRequest, who cb.InitialCaller, id string, peer func(context.Context) error) (cb.InitialAnswer, error) {
		select {
		case slot <- struct{}{}:
			defer func() { <-slot }()
		default:
			return cb.InitialAnswer{}, cb.ErrMutationBusy
		}
		start := time.Now()
		a, err := m.sealedControl(ctx, q, who, id, peer, &recipes)
		if err == nil {
			m.recordInitialProgress(q, a)
		}
		log.Printf("initial controller node=%s deployment=%s action=%s nonce=%s elapsed=%s stage=%s confirmed=%t", m.nodeName, q.Deployment, q.Action, q.Nonce, time.Since(start), a.Stage, err == nil)
		return a, err
	}}
}

func (m *manager) sealedControl(ctx context.Context, q cb.InitialRequest, who cb.InitialCaller, id string, peer func(context.Context) error, recipes *cb.FirstSourceProof) (cb.InitialAnswer, error) {
	var none cb.InitialAnswer
	p, _, err := m.installedReceipt(ctx, cb.VoterRequest{})
	if err != nil || !p.Reached(cb.BootstrapSeal) || q.Deployment != p.ControllerUID || peer == nil || peer(ctx) != nil {
		return none, cb.ErrSessionAuthority
	}
	f, err := os.Open(cb.FirstHostInventory)
	if err != nil {
		return none, cb.ErrSessionAuthority
	}
	defer f.Close()
	intent := p.Identity.Intent
	a, err := cb.ReadFirstAllocation(f, strings.TrimPrefix(intent.ProfileDigest, "sha256:"))
	if err != nil || a.Seed != intent.Seed || a.Release != intent.Release || a.Node != m.nodeName || q.Node != a.Node ||
		verifyServingDevelopmentHelper("/proc/self/exe", preparedManagerBinary, defaultRevisionPath, a.ManagerSHA256, a.Seed.SourceSHA) != nil {
		return none, cb.ErrSessionAuthority
	}
	boot, err := verifyInitialMachine(a.Node, a.Seed.MachineID)
	if err != nil {
		return none, cb.ErrSessionAuthority
	}
	h := firstHost{allocation: f, origin: a, intent: intent, boot: boot}
	// Recheck the small local recipe set against the bound bundle. The
	// pre-seal import and archive verification must not run again.
	c, raw, err := cb.ReadDevelopmentCatalog(cb.FirstHostCatalog, a.Release, a.Seed.SourceSHA, "bunny-lab-io/Borealis")
	if err != nil || fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) != intent.ManifestDigest {
		return none, cb.ErrPreparationConfig
	}
	manifest, err := readBootstrapManifest(cb.FirstHostCatalog, c)
	if err != nil || manifest.ManagerSHA256() != a.ManagerSHA256 {
		return none, cb.ErrPreparationConfig
	}
	pins, err := recipes.Verify(ctx, c, cb.FirstHostCatalog, manifest)
	if err != nil {
		return none, err
	}
	archive, err := c.FirstPostgres(cb.FirstHostCatalog, a.PlanSHA256, pins)
	if err != nil {
		return none, err
	}
	call := cb.PostSealCall{Sample: cb.FirstHostSample{Ubuntu: a.Ubuntu, Intent: intent, Archive: archive, Sequence: p.Sequence}, Request: q, Caller: who, Peer: id}
	s := &call.Sample
	if h.check(ctx) != nil || h.sampleVoter(ctx, p, s) != nil || observeInitialSignal(ctx, p, &s.Signal) != nil || !call.Matches(p, time.Now()) || peer(ctx) != nil {
		return none, cb.ErrSessionAuthority
	}
	return h.launchSealed(ctx, p, call, peer)
}

func (h *firstHost) launchSealed(ctx context.Context, p cb.InitialReceipt, c cb.PostSealCall, peer func(context.Context) error) (cb.InitialAnswer, error) {
	var none cb.InitialAnswer
	data, err := json.Marshal(c)
	if err != nil || len(data) > 1<<20 || !c.Matches(p, time.Now()) || peer(ctx) != nil {
		return none, cb.ErrSessionAuthority
	}
	// Verify the actual executable before spawning, then the child verifies
	// its own inode, digest and manager PID. Never search PATH for a helper.
	exe, err := openBootstrapPublicFile(cb.FirstHostProgram, 128<<20)
	if err != nil {
		return none, cb.ErrSessionAuthority
	}
	digest, err := hashBootstrapExecutable(ctx, exe)
	exe.Close()
	if err != nil || digest != h.origin.InstallerSHA256 {
		return none, cb.ErrSessionAuthority
	}
	cmd := exec.CommandContext(ctx, cb.FirstHostProgram, cb.PostSealMode)
	cmd.ExtraFiles = []*os.File{h.allocation}
	closeCheck, err := firstCheckLink(ctx, cmd, func(check context.Context, light bool) bool {
		if !c.Request.Valid(time.Now()) || h.check(check) != nil || peer(check) != nil {
			return false
		}
		if light {
			return true
		}
		var observed cb.FirstHostSample
		s := c.Sample
		return h.sampleVoter(check, p, &observed) == nil && observed.Node == s.Node && observed.Member == s.Member && observed.VoterID == s.VoterID && observed.ClusterCA == s.ClusterCA && observed.NodeUID == s.NodeUID && observed.KubeUID == s.KubeUID && peer(check) == nil
	})
	if err != nil {
		return none, err
	}
	defer closeCheck()
	cmd.Dir = defaultRepoRoot
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C", voterCatalogEnv + "=" + cb.FirstHostCatalog}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	cmd.WaitDelay = time.Second
	cmd.Stdin = bytes.NewReader(data)
	cmd.Stderr = io.Discard
	var output bootstrapContainerdOutput
	cmd.Stdout = &output
	if cmd.Run() != nil || output.failed || ctx.Err() != nil || peer(ctx) != nil {
		return none, cb.ErrMutationUnknown
	}
	return cb.ParseInitialAnswer(output.buffer.Bytes(), c.Request, c.Caller)
}
