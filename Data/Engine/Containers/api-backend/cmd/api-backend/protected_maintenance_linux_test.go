package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Restart the broker process between samples. A replacement can vouch for
// the same Pod's health, even with a runtime sample already in memory,
// but may only deliver execution authority on the ordinary path.
func TestProtectedMaintenanceBrokerRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	t.Setenv("BOREALIS_OPERATOR_SECRET", strings.Repeat("isolated", 8))
	dst, p := testLaunchObservation(t)
	dst.runtime.revoke()
	var last atomic.Pointer[protectedLaunchProof]
	var earlier protectedObservation
	for _, mode := range []string{"maintenance", "maintenance", "normal"} {
		c, closeChild := startObservationChild(t, ctx, p, mode)
		o, err := c.protectedObservation(ctx, p.Role)
		closeChild()
		if err != nil || !p.sameProcess(o.Launch) || earlier.Request.Challenge == o.Request.Challenge {
			t.Fatal("fresh controller observation", mode, err)
		}
		if mode == "normal" {
			if err := o.adopt(dst, dst.runtime.latest.Load(), time.Now()); err != nil {
				t.Fatal("ordinary handoff", err)
			}
			if _, err := dst.currentRuntimeGrant(); err != nil {
				t.Fatal(err)
			}
			return
		}
		m := o.Launch.Maintenance
		if m == nil || o.Launch.Setup || o.Launch.Pending != nil || o.Owner != (operationOwner{}) || o.Fence != (expansionFence{}) || o.Size != 0 || o.Continuity != "" || o.Address != "" || o.Settlement {
			t.Fatal("maintenance leaked ordinary admission")
		}
		// Cross-revision maintenance must retain the predecessor field set.
		raw, err := json.Marshal(o)
		if err != nil || bytes.Contains(raw, []byte(`"Access":`)) {
			t.Fatal("changed maintenance wire contract", err)
		}
		if earlier.Launch.Maintenance != nil && *m != *earlier.Launch.Maintenance {
			t.Fatal("operation changed on restart")
		}
		if o.adopt(dst, dst.runtime.latest.Load(), time.Now()) == nil {
			t.Fatal("adopted maintenance")
		}
		// Reject a mixed observation even when the ordinary grant is valid.
		src, _ := testLaunchObservation(t)
		mixed := o
		mixed.bind(src.runtime.latest.Load())
		if !mixed.Request.valid(mixed.Launch, time.Now()) || mixed.adopt(dst, dst.runtime.latest.Load(), time.Now()) == nil {
			t.Fatal("adopted maintenance + runtime")
		}
		if _, err := dst.currentRuntimeGrant(); err == nil {
			t.Fatal("maintenance writer")
		}
		for _, bad := range []func(*maintenanceProof){
			func(x *maintenanceProof) { x.Attempt = 0 }, func(x *maintenanceProof) { x.Operation = p.PodUID },
			func(x *maintenanceProof) { x.SourceSHA = p.Revision }, func(x *maintenanceProof) { x.Target = x.Predecessor },
			func(x *maintenanceProof) { x.Backup = "" },
		} {
			changed := *m
			bad(&changed)
			q := o.Launch
			q.Maintenance = &changed
			if o.Request.valid(q, time.Now()) {
				t.Fatal("invalid maintenance identity")
			}
		}
		earlier = o
		last.Store(&o.Launch)
		assertMaintenanceHealth(t, &last)
	}
}

func assertMaintenanceHealth(t *testing.T, last *atomic.Pointer[protectedLaunchProof]) {
	t.Helper()
	serve := maintenanceHealth(last)
	check := func(method, path string, status int) {
		t.Helper()
		w := httptest.NewRecorder()
		serve(w, httptest.NewRequest(method, path, nil))
		if w.Code != status {
			t.Fatalf("%s %s returned %d", method, path, w.Code)
		}
		if status == 200 {
			var data map[string]any
			if json.Unmarshal(w.Body.Bytes(), &data) != nil || data["mode"] != "maintenance" || data["ok"] != true || data["admitted"] != false {
				t.Fatal("misrepresented readiness")
			}
		}
	}
	for _, path := range []string{"/ready", "/startup", "/live", "/health"} {
		check(http.MethodGet, path, 200)
	}
	check(http.MethodPost, "/health", 503)
	const path = "/api/agent/heartbeat"
	check(http.MethodPost, path, 401)
	check(http.MethodGet, path, 503)
	check(http.MethodPut, path, 503)
	check(http.MethodPost, path+"?query=x", 503)
	check(http.MethodPost, "/api/agent/%68eartbeat", 503)
	check(http.MethodPost, path+"/", 503)
	check(http.MethodGet, "/api/server", 503)
	expired := *last.Load()
	expired.Until = time.Now()
	last.Store(&expired)
	check(http.MethodPost, path, 503)
	check(http.MethodGet, "/ready", 503)
	last.Store(nil)
	check(http.MethodPost, path, 503)
	check(http.MethodGet, "/health", 503)
}

func TestProtectedMaintenanceSteps(t *testing.T) {
	u := privateUpdate{node: newClusterUUID(), state: "running"}
	for _, step := range []string{"redeploy_revision", "inspect_candidate_health", "minimum_candidate_soak", "promote_candidate", "inspect_health", "minimum_ready_soak", "restore_roles", "inspect_role_health", "minimum_role_soak", "exit_drain"} {
		u.step = "node:" + u.node + ":" + step
		if !u.maintenanceStep() {
			t.Fatal("unreachable health probe", step)
		}
	}
	for _, step := range []string{"pre_change_snapshot", "node:" + u.node + ":transfer_roles", "node:" + u.node + ":stage_revision_images", "expand_schema", "node:" + newClusterUUID() + ":redeploy_revision"} {
		u.step = step
		if u.maintenanceStep() {
			t.Fatal("premature observation", step)
		}
	}
	u.step = "verify_cluster"
	if !u.maintenanceStep() {
		t.Fatal("verification blocked")
	}
	u.state = "succeeded"
	if u.maintenanceStep() {
		t.Fatal("settled maintenance")
	}
}

func TestProtectedMaintenancePreDrainRestart(t *testing.T) {
	w, p := testLaunchObservation(t)
	p.Resume = true
	m := maintenanceProof{Operation: newClusterUUID(), Attempt: 1, SourceSHA: p.Revision, Predecessor: "dev-" + strings.Repeat("b", 64), Target: "dev-" + strings.Repeat("c", 64), PreDrainTargetSHA: strings.Repeat("c", 40)}
	p.Maintenance = &m
	target := protectedLaunchTarget{"api", p.PodUID, "borealis-node-01"}
	if !p.matches(p.Role, target, time.Now()) {
		t.Fatal("refused pre-drain restart")
	}
	for _, change := range []func(*protectedLaunchProof){
		func(q *protectedLaunchProof) { q.Role = "job-scheduler" },
		func(q *protectedLaunchProof) { q.Resume = false },
		func(q *protectedLaunchProof) { q.Revision = m.PreDrainTargetSHA },
		func(q *protectedLaunchProof) { q.Maintenance.PreDrainTargetSHA = q.Revision },
		func(q *protectedLaunchProof) { q.Maintenance.PreDrainTargetSHA = "" },
	} {
		q, c := p, m
		q.Maintenance = &c
		change(&q)
		if q.matches(q.Role, target, time.Now()) {
			t.Fatal("ambiguous source proof")
		}
	}
	reply := p
	_, refresh, normal := setupObserver(p, w, func(context.Context, string) (protectedObservation, error) {
		return protectedObservation{Launch: reply}, nil
	})
	for _, step := range []struct {
		digest string
		ok     bool
	}{{"", true}, {initialDigest("one"), true}, {"", false}, {initialDigest("two"), false}, {initialDigest("one"), true}} {
		next := m
		next.Backup = step.digest
		reply.Maintenance = &next
		if _, err := refresh(context.Background()); (err == nil) != step.ok {
			t.Fatal("backup transition", step, err)
		}
		select {
		case <-normal:
			t.Fatal("ordinary grant")
		default:
		}
	}
}
