package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const edgeShellProtocol = "borealis-shell-v1"

func edgeShellHandler(auth *authService, signer *agentJWTSigner, vpn *vpnTunnelService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !clusterWorkerRoutesEnabled() || !clusterWireGuardAPI(auth) || vpn == nil || !vpn.persistent {
			http.NotFound(w, r)
			return
		}
		var listener *wireGuardRuntime
		if protectedWireGuard(auth) {
			var err error
			listener, err = vpn.protectedPeerRuntime()
			if err != nil || vpn.auth != auth {
				http.Error(w, "unavailable", 503)
				return
			}
		}
		if r.URL.RawQuery != "" || r.Header.Get("Origin") != "" || !strings.EqualFold(r.Header.Get("Upgrade"), edgeShellProtocol) || !strings.EqualFold(r.Header.Get("Connection"), "upgrade") || r.Header.Get("Content-Type") != "application/json" {
			writeJSON(w, 400, map[string]any{"error": "invalid_shell_request"})
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 20<<10))
		fields, bad := schedulerAdmissionMetadata(string(raw))
		var req edgeShellRequest
		if err != nil || bad != nil || len(fields) != 4 || fields["pod_uid"] == nil || fields["job_id"] == nil || fields["token"] == nil || fields["approval"] == nil || json.Unmarshal(raw, &req) != nil {
			writeJSON(w, 400, map[string]any{"error": "invalid_shell_request"})
			return
		}
		g, err := req.grant(signer)
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		review := workerIdentityReview{Token: token, Site: g.site, PodUID: req.Pod}
		expiry := review.tokenExpiry(time.Now().Unix())
		if err != nil || !ok || expiry == 0 || len(r.Header.Values("Authorization")) != 1 {
			writeJSON(w, 403, map[string]any{"error": "shell_identity_required"})
			return
		}
		ctx, cancel := context.WithDeadline(r.Context(), time.Unix(expiry, 0))
		defer cancel()
		start, stop := context.WithTimeout(ctx, 6*time.Second)
		defer stop()
		if verifyResultReporter(start, review) != nil {
			writeJSON(w, 403, map[string]any{"error": "worker_identity_unverified"})
			return
		}
		port := parseIntDefault(os.Getenv("BOREALIS_WIREGUARD_SHELL_PORT"), 47002)
		db := vpnDB(auth)
		if db == nil {
			http.Error(w, "unavailable", 503)
			return
		}
		p, err := g.peer(start, db, vpn, port, "open")
		if err != nil || !edgeShellPeerPresent(start, p, listener) {
			http.Error(w, "shell peer unavailable", 409)
			return
		}
		address, _ := parseWireGuardHostRouteAddr(p.virtualIP)
		agent, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(start, "tcp4", net.JoinHostPort(address.String(), strconv.Itoa(port)))
		if err != nil {
			http.Error(w, "shell unavailable", 503)
			return
		}
		defer agent.Close()
		allowed := func(phase string) bool {
			check, done := context.WithTimeout(ctx, 2*time.Second)
			defer done()
			if phase == "review" && verifyResultReporter(check, review) != nil {
				return false
			}
			now, err := g.peer(check, db, vpn, port, phase)
			return err == nil && now == p && edgeShellPeerPresent(check, p, listener) && check.Err() == nil
		}
		if !allowed("open") {
			http.Error(w, "shell assignment changed", 409)
			return
		}
		worker, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			http.Error(w, "upgrade unavailable", 503)
			return
		}
		defer worker.Close()
		if worker.SetDeadline(time.Unix(expiry, 0)) != nil {
			return
		}
		if _, err = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + edgeShellProtocol + "\r\n\r\n"); err != nil || rw.Flush() != nil {
			return
		}
		streamEdgeShell(ctx, worker, rw.Reader, agent, req, allowed)
	}
}

// An idle session also loses access after withdrawal. Check every input before
// delivery, and close both sockets on loss of placement, peer or edge ownership.
func streamEdgeShell(ctx context.Context, worker net.Conn, input io.Reader, agent net.Conn, req edgeShellRequest, allowed func(string) bool) {
	done := make(chan struct{}, 2)
	go func() {
		defer func() { done <- struct{}{} }()
		_, _ = io.Copy(worker, agent)
	}()
	go func() {
		defer func() { done <- struct{}{} }()
		scan := bufio.NewScanner(input)
		scan.Buffer(make([]byte, 4096), 1<<20)
		session := ""
		bound := false
		for scan.Scan() {
			line := scan.Bytes()
			phase := "bind"
			if bound {
				phase = "stdin"
			}
			if !req.validFrame(line, &session, &bound) || ctx.Err() != nil || !allowed(phase) {
				return
			}
			if _, err := agent.Write(append(bytes.Clone(line), '\n')); err != nil {
				return
			}
		}
	}()
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	pending := 2
	active := true
	for active {
		select {
		case <-done:
			pending--
			active = false
		case <-ctx.Done():
			active = false
		case <-ticker.C:
			active = allowed("review")
		}
	}
	worker.Close()
	agent.Close()
	for ; pending > 0; pending-- {
		<-done
	}
}

func (r edgeShellRequest) validFrame(raw []byte, session *string, bound *bool) bool {
	fields, err := schedulerAdmissionMetadata(string(raw))
	if err != nil {
		return false
	}
	var sid, kind string
	if json.Unmarshal(fields["session_id"], &sid) != nil || !schedulerWorkerOperationToken.MatchString(sid) || *session != "" && sid != *session || json.Unmarshal(fields["type"], &kind) != nil {
		return false
	}
	*session = sid
	switch kind {
	case "ping", "close":
		return true
	case "worker_operation_bind":
		expected := mustJSON(map[string]any{"worker_operation": map[string]any{"version": 1, "token": r.Token}})
		if *bound || string(fields["job_id"]) != strconv.FormatInt(r.Job, 10) || !sameClusterSSHStoredJSON(fields["context"], []byte(expected), 0) {
			return false
		}
		*bound = true
		return true
	case "stdin":
		return *bound
	}
	return false
}
