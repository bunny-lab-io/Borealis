package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	cb "borealis/api-backend/internal/clusterbootstrap"
)

// The pinned native observers collapse callback errors to a custody
// failure. Carry only known waits across their final identity checks.
// Failed checks take precedence over every temporary observation.
type firstReadPending bool

func (pending *firstReadPending) readFailure(err error, registering bool) error {
	if err == errBootstrapStartupAPIUnavailable || err == errBootstrapStartupReadTimeout ||
		(registering && err == errBootstrapNodeNotRegistered) {
		*pending = true
		return nil
	}
	return errBootstrapSource
}

func (pending firstReadPending) outcome(err error) error {
	if err == nil && pending {
		return errFirstWait
	}
	return err
}

// Read native identity through the existing local kubelet TLS observer.
// An in-memory sample lives for one installer step. This is not a lease.
func (h *firstHost) sample(parent context.Context, p cb.InitialReceipt, s *cb.FirstHostSample) error {
	ctx, cancel := context.WithTimeout(parent, 90*time.Second)
	defer cancel()
	if h.check(ctx) != nil || !p.Valid(h.intent) || p.Reached(cb.BootstrapSeal) {
		return cb.ErrSessionAuthority
	}
	if err := initialSignalEvidence(ctx, p, &s.Signal); err != nil || !cb.InitialSignalVerified(s.Ubuntu, s.Signal) {
		return errors.New("cannot verify running K3s and pinned signal profile")
	}
	return h.sampleVoter(ctx, p, s)
}

func (h *firstHost) sampleVoter(ctx context.Context, p cb.InitialReceipt, s *cb.FirstHostSample) error {
	node := h.origin.Node
	s.Node = cb.K3sJoinedNodeIdentity{Hostname: node, MachineID: h.intent.Seed.MachineID, BootID: h.boot, Address: h.origin.Address, K3sVersion: cb.K3sPins().Version}
	root, err := os.OpenRoot("/")
	if err != nil {
		return errBootstrapSource
	}
	defer root.Close()
	var pending firstReadPending
	err = withBootstrapK3sObservationFiles(ctx, root, node, true, h.check, func(files []bootstrapHostFile, refresh func(context.Context) error, member string) error {
		config, err := bootstrapNodeTLS(files, node)
		if err != nil {
			return errBootstrapSource
		}
		defer clearBootstrapNodeTLS(config)
		client := newBootstrapJoinedNodeClient(config)
		defer client.CloseIdleConnections()
		raw, err := sourceNetworkHTTPGetForNode(ctx, client, "https://127.0.0.1:6443", "/api/v1/nodes/"+node, true)
		if err != nil {
			return pending.readFailure(err, !p.Reached(cb.InitialBindServer))
		}
		roster, err := sourceNetworkHTTPGetForNode(ctx, client, "https://127.0.0.1:6443", "/db/info", true)
		if err != nil {
			return pending.readFailure(err, false)
		}
		n, v, err := cb.ObserveInitialVoter(raw, roster, s.Node, member)
		if err != nil {
			return errBootstrapSource
		}
		s.Member, s.Members, s.VoterID, s.NodeUID = member, roster, v.ID, n.NodeUID
		s.ClusterCA = fmt.Sprintf("sha256:%x", sha256.Sum256(files[0].data))
		return refresh(ctx)
	})
	if err := pending.outcome(err); err != nil {
		return err
	}
	if p.Reached(cb.InitialBindServer) {
		if p.Identity.NodeUID != s.NodeUID || p.Identity.ClusterCADigest != s.ClusterCA || p.Identity.VoterID != s.VoterID {
			return cb.ErrSessionAuthority
		}
		s.KubeUID = p.Binding.KubeSystemUID // corroborated by the installer client before every mutation
	} else {
		// One fixed read during installation only. No host kubeconfig is
		// supplied to the normal manager, controller or SQL initializer.
		cmd := exec.CommandContext(ctx, "/usr/local/bin/k3s", "kubectl", "get", "namespace", "kube-system", "-o", "jsonpath={.metadata.uid}")
		cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/root"}
		cmd.Stderr = io.Discard
		var out bootstrapContainerdOutput
		cmd.Stdout = &out
		if cmd.Run() != nil || out.failed {
			return errFirstWait
		}
		s.KubeUID = strings.TrimSpace(out.buffer.String())
		if !clusterUUIDPattern.MatchString(s.KubeUID) || s.KubeUID == s.NodeUID {
			return cb.ErrSessionAuthority
		}
	}
	return h.check(ctx)
}

// Reuse the pinned K3s executable, containerd peer and import parser.
// No write or read of the K3s administrator credential is needed here.
func (h *firstHost) consumed(parent context.Context) error {
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	var pending firstReadPending
	err := withPinnedK3sProcess(ctx, "/proc", readFirstK3s, checkSourceKubeletExecutable, h.check,
		func(check func(context.Context) error, exe *os.File, pid uint64) error {
			return withBootstrapContainerdEndpoint(ctx, "/", "/proc", pid, exe, check, connectSourceCSIPeer, func(socket *os.File, current func(context.Context) error) error {
				if current(ctx) != nil {
					return errBootstrapSource
				}
				var out bootstrapContainerdOutput
				if executeBootstrapContainerdCheck(ctx, bootstrapContainerdCheckPlan(), h.allocation, h.allocation, exe, socket, &out) != nil || out.failed || current(ctx) != nil {
					return errBootstrapSource
				}
				ready, err := cb.InitialImagesReady(out.buffer.Bytes(), h.inputs.Targets)
				if err != nil {
					return errBootstrapSource
				}
				pending = firstReadPending(!ready)
				return current(ctx)
			})
		})
	return pending.outcome(err)
}
