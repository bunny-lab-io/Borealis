package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"borealis/api-backend/internal/engineidentity"
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

type sourceJoinRead func(context.Context, clusterbootstrap.PreparationExpected, engineidentity.Binding,
	func(context.Context) error, func(context.Context, *clusterbootstrap.K3sJoinMaterial, func(context.Context) error) error) error

// This endpoint exists only on the authenticated local Unix socket. It does not
// return a generic action result. Request is public; response is a private frame
// which the fixed non-root Job must encrypt before sending its callback.
func (m *manager) handleSourceJoinMaterial(w http.ResponseWriter, r *http.Request) {
	observe := func(ctx context.Context) (clusterbootstrap.SourceNetwork, error) {
		result, err := m.inspectSourceNetwork(ctx)
		network, ok := result["source_network"].(clusterbootstrap.SourceNetwork)
		if err != nil || !ok {
			return clusterbootstrap.SourceNetwork{}, clusterbootstrap.ErrK3sJoinMaterial
		}
		return network, nil
	}
	identity := func(request clusterbootstrap.K3sJoinSourceRequest) error {
		if m.nodeName != request.Network.Hostname {
			return clusterbootstrap.ErrK3sJoinMaterial
		}
		for path, expected := range map[string]string{"/etc/machine-id": request.Network.MachineID, "/proc/sys/kernel/random/boot_id": request.Network.BootID} {
			raw, err := os.ReadFile(path)
			if err != nil || len(raw) > 64 || strings.TrimSpace(string(raw)) != expected {
				return clusterbootstrap.ErrK3sJoinMaterial
			}
		}
		return nil
	}
	serveSourceJoinMaterial(w, r, observe, identity, withSourceK3sJoinMaterial)
}

func serveSourceJoinMaterial(w http.ResponseWriter, r *http.Request, observe func(context.Context) (clusterbootstrap.SourceNetwork, error),
	identity func(clusterbootstrap.K3sJoinSourceRequest) error, read sourceJoinRead) {
	fail := func() { http.Error(w, "source join material unavailable", http.StatusConflict) }
	if r.Method != http.MethodPost || r.URL.Path != clusterbootstrap.K3sJoinSourceSocketPath || r.URL.RawQuery != "" || r.URL.ForceQuery ||
		r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Content-Encoding") != "" || observe == nil || identity == nil || read == nil {
		fail()
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 35*time.Second)
	defer cancel()
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(5 * time.Second))
	raw, err := io.ReadAll(io.LimitReader(r.Body, clusterbootstrap.MaxK3sJoinSourceRequestBytes+1))
	if err != nil {
		fail()
		return
	}
	request, err := clusterbootstrap.ParseK3sJoinSourceRequest(raw, time.Now())
	if err != nil {
		fail()
		return
	}
	check := func(ctx context.Context) error {
		if ctx.Err() != nil || request.Validate(time.Now()) != nil || identity(request) != nil {
			return clusterbootstrap.ErrK3sJoinMaterial
		}
		return nil
	}
	// A fresh, claim-bound request pins the service running now. A supervisor
	// can legitimately restart on this boot between staging and joining. Never
	// transfer a private read in progress to another invocation.
	if check(ctx) != nil {
		fail()
		return
	}
	pinned, err := observe(ctx)
	if err != nil || check(ctx) != nil || !sourceJoinInvocation(request.Network, pinned) {
		log.Printf("source join request=%s stage=before_export status=rejected check=source_binding", request.ID)
		fail()
		return
	}
	if pinned != request.Network {
		log.Printf("source join request=%s stage=before_export status=verified observation=same_boot_successor", request.ID)
	}
	// Allocate final bound once so buffer growth cannot leave abandoned copies.
	storage := make([]byte, clusterbootstrap.MaxK3sJoinTokenBytes+clusterbootstrap.MaxK3sJoinCABytes+1024)
	defer clear(storage)
	output := bytes.NewBuffer(storage[:0])
	err = read(ctx, request.Expected, request.Source, check, func(ctx context.Context, material *clusterbootstrap.K3sJoinMaterial, refresh func(context.Context) error) error {
		return material.WriteJoinMaterial(ctx, request.Expected, request.Source, output, refresh)
	})
	if err != nil || output.Len() == 0 || output.Len() > len(storage) || check(ctx) != nil {
		fail()
		return
	}
	after, err := observe(ctx)
	if err != nil || after != pinned || check(ctx) != nil {
		log.Printf("source join request=%s stage=after_export status=rejected check=source_binding", request.ID)
		fail()
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(output.Bytes())
}

// Both observations require complete native validation. Only the five
// process attributes used by pairRestartDigest may move, and only together
// with a newer start and a different service invocation. Boot, executable,
// network, host root, and the complete CSI binding remain exact.
func sourceJoinInvocation(approved, current clusterbootstrap.SourceNetwork) bool {
	// ParseK3sJoinSourceRequest validated the original.
	if current == approved {
		return true
	}
	old, k := approved.Kubelet, current.Kubelet
	if current.Validate() != nil || k.Invocation == old.Invocation || k.StartTicks <= old.StartTicks {
		return false
	}
	k.PID, k.StartTicks, k.Invocation, k.ListenerInode, k.MountNamespace = old.PID, old.StartTicks, old.Invocation, old.ListenerInode, old.MountNamespace
	current.Kubelet = k
	return current == approved
}
