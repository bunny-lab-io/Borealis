//go:build borealis_c2

package main

import (
	cb "borealis/api-backend/internal/clusterbootstrap"
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestFirstProgressReadback(t *testing.T) {
	h, q, p := sealedVoterFixture(t)
	m := &manager{nodeName: h.Node, installed: &installedInitialHost{}}
	req := q.InitialRequest
	req.Action, req.Revision = cb.CompleteInitial, ""
	check := func(want error, part string) {
		t.Helper()
		state, err := m.installed.progress.handoff(p)
		if err != want || !strings.Contains(state, part) {
			t.Fatalf("unexpected handoff %q %v", state, err)
		}
	}
	p.Sequence -= 2
	check(errFirstPending, "sealed")
	p.Sequence++
	check(errFirstPending, "claimed")
	claimed, _ := json.Marshal(p)
	a := cb.InitialAnswer{Stage: cb.ClaimedInitial, AwaitingUnlock: true, Receipt: fmt.Sprintf("sha256:%x", sha256.Sum256(claimed)), Challenge: req.Challenge()}
	m.recordInitialProgress(req, a)
	state, err := m.installed.progress.handoff(p)
	if !errors.Is(err, errFirstPending) || !strings.Contains(err.Error(), "Aegis") || !strings.Contains(state, "restricted setup") {
		t.Fatal("missing actionable setup prompt", state, err)
	}
	m.installed.progress.UnlockUntil = time.Now().UnixMilli()
	check(errFirstPending, "claimed")
	// InitialReady can precede both the SQL commit and the projection.
	p.Sequence++
	m.recordInitialProgress(req, a)
	check(errFirstPending, "SQL")
	a.Stage, a.Receipt = cb.FinalizingInitial, q.Completion
	m.recordInitialProgress(req, a)
	if _, err := m.installed.progress.handoff(p); !errors.Is(err, errFirstPending) || !strings.Contains(err.Error(), "Aegis") {
		t.Fatal("final slot concealed lost unlock", err)
	}
	a.AwaitingUnlock = false
	m.recordInitialProgress(req, a)
	check(errFirstPending, "SQL")
	a.Stage = cb.ReadyInitial
	a.Challenge = "stale"
	m.recordInitialProgress(req, a)
	check(errFirstPending, "SQL")
	a.Challenge = req.Challenge()
	m.recordInitialProgress(req, a)
	check(nil, "handoff confirmed")
	p.Storage.SystemID++
	check(cb.ErrSessionAuthority, "rejected")
	p.Storage.SystemID--
	// Restart clears diagnostics. Only normal authenticated startup can
	// corroborate lost completion without replaying an installer action.
	m.installed = &installedInitialHost{}
	check(errFirstPending, "SQL")
	for _, change := range []func(*cb.VoterRequest){
		func(v *cb.VoterRequest) { v.Acquisition = true; v.LeaseUntil = time.Now().UnixMilli() - 1 },
		func(v *cb.VoterRequest) { v.Expires = time.Now().UnixMilli() - 1 },
		func(v *cb.VoterRequest) { v.Node = "other" },
		func(v *cb.VoterRequest) { v.Peers = []string{"10.1.0.1", "10.1.0.2", v.Address} },
		func(v *cb.VoterRequest) { v.Operation = h.Installation; v.Attempt = 1 },
	} {
		bad := q
		change(&bad)
		m.recordCompletedStartup(bad)
		check(errFirstPending, "SQL")
	}
	m.recordCompletedStartup(q)
	check(nil, "handoff confirmed")
}

func TestFirstServiceState(t *testing.T) {
	running := "Id=" + defaultServiceName + "\nLoadState=loaded\nUnitFileState=enabled\nFragmentPath=" + preparedManagerUnit + "\nDropInPaths=\nActiveState=active\nSubState=running\nMainPID=1234\nControlGroup=" + preparedManagerCgroup + "\nControlPID=0\nJob=\nNeedDaemonReload=no\n"
	if pid, err := firstServicePID([]byte(running)); pid != 1234 || err != nil {
		t.Fatal(pid, err)
	}
	for _, change := range []struct {
		from, to string
		want     error
	}{
		{"ActiveState=active", "ActiveState=activating", errFirstPending},
		{"ActiveState=active", "ActiveState=deactivating", errFirstPending},
		{"Job=", "Job=12", errFirstPending},
		{"NeedDaemonReload=no", "NeedDaemonReload=yes", cb.ErrSessionAuthority},
		{"DropInPaths=", "DropInPaths=/foreign", cb.ErrSessionAuthority},
		{"MainPID=1234", "MainPID=0", cb.ErrSessionAuthority},
	} {
		if pid, err := firstServicePID([]byte(strings.Replace(running, change.from, change.to, 1))); pid != 0 || err != change.want {
			t.Fatal(change, pid, err)
		}
	}
	if _, err := firstServicePID([]byte(strings.Replace(running, "ActiveState=active", "ActiveState=failed", 1))); err == nil || errors.Is(err, errFirstPending) || !strings.Contains(err.Error(), "systemd") {
		t.Fatal("silent service failure", err)
	}
}

func TestFirstProgressProtocol(t *testing.T) {
	status := firstProgress{Receipt: "fixture", Completed: true}
	m := &manager{installed: &installedInitialHost{progress: status}}
	deny := httptest.NewRecorder()
	m.writeInitialProgress(deny, httptest.NewRequest("GET", "/healthz", nil))
	if deny.Code != http.StatusForbidden || deny.Body.Len() != 0 {
		t.Fatal("progress leaked without the pinned installer")
	}
	raw, _ := json.Marshal(status)
	for _, body := range []string{string(raw) + "\n", "", "{\"ok\":true}\n", string(raw) + "\n{}\n"} {
		c, s := net.Pipe()
		go func() {
			defer s.Close()
			req, err := http.ReadRequest(bufio.NewReader(s))
			if err != nil || req.Method != "GET" || req.URL.Path != "/healthz" || req.Header.Get(firstProgressHeader) != "1" || req.Header.Get("Authorization") != "" {
				return
			}
			if body != "" {
				fmt.Fprintf(s, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
			}
		}()
		got, err := readFirstProgress(t.Context(), c)
		c.Close()
		switch body {
		case string(raw) + "\n":
			if err != nil || got != status {
				t.Fatal("lost valid status", err)
			}
		case "":
			if err != errFirstPending {
				t.Fatal("restart was terminal", err)
			}
		default:
			if err != cb.ErrSessionAuthority {
				t.Fatal("accepted unbound diagnostic", err)
			}
		}
	}
}
