package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"time"
)

// Correlate the protected broker's last authenticated unlocked API with
// the single Pod selected by the verified Deployment and both setup routes.
func setupWitness(target protectedLaunchTarget, ip string, wire initialWireGuardBinding) string {
	if !wire.Bound() || !vipScopeUUID(target.PodUID) || !clusterSSHStorageName(target.PodName) || !recoveryApplicationIP(ip) {
		return ""
	}
	return initialDigest([]any{target, ip, wire})
}

// This credential-free direct probe is only corroboration. The peer must
// independently hold a current setup grant to serve this fixed endpoint.
func postSealState(ctx context.Context, ip string) (unlocked, known bool) {
	if !protectedBuild || !recoveryApplicationIP(ip) {
		return false, false
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(ip, "5001")+"/api/bootstrap/state", nil)
	if err != nil {
		return false, false
	}
	response, err := newRecoveryPodHTTPClient(3 * time.Second).Do(request)
	if err != nil {
		return false, false
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1025))
	if response.StatusCode != http.StatusOK || err != nil || ctx.Err() != nil {
		return false, false
	}
	return observedSetupState(body)
}

func observedSetupState(body []byte) (unlocked, known bool) {
	var state clusterNativeObservationObject
	if len(body) > 1024 || json.Unmarshal(body, &state) != nil || len(state) != 3 {
		return false, false
	}
	switch clusterSSHStorageText(state, "phase") {
	case bootstrapPhaseAdminSetupRequired, bootstrapPhaseAdminRecoveryRequired, bootstrapPhaseLoginRequired:
		ok := state["configured"] == true && state["locked"] == false
		return ok, ok
	case bootstrapPhaseAegisSetupRequired:
		return false, state["configured"] == false && state["locked"] == false
	case bootstrapPhaseAegisUnlockRequired:
		return false, state["configured"] == true && state["locked"] == true
	}
	return false, false
}

func (p initialControllerPlan) postSealSetup(ctx context.Context, get initialGet, r *initialRead) error {
	if !protectedBuild || p.member.Name != r.NodeName || !r.WireGuard.Bound() {
		return errBootstrapPassive
	}
	r.SetupInputs.WireGuardKeyBound = true // custody independently compares this exact binding with the journal
	r.Unlocked, r.Keys, r.Scheduler, r.Edge, r.Hosting, r.WorkerInventory = false, false, false, false, false, false
	r.Serving = nil
	if !r.SetupInputs.available(r.NodeName) || !r.Setup {
		return ctx.Err()
	}
	unlocked, known := postSealState(ctx, r.apiPodIP)
	// Neither a transient API failure nor a missing broker report means
	// the operator needs to unlock again. Keep the restricted API eligible.
	if !known || unlocked && (p.apiWitness == "" || p.apiWitness != r.apiWitness) {
		r.Setup = false
		return ctx.Err()
	}
	if !unlocked {
		return ctx.Err()
	}
	r.Unlocked, r.Keys = true, true
	r.Scheduler = r.Roles["job-scheduler"].Ready && r.SetupInputs.Labels["borealis.io/scheduler-eligible"] == "true"
	r.Edge, r.Hosting = r.Roles["traefik-edge"].Ready, r.Roles["borealis-operator"].Ready
	if !r.Scheduler || !r.Hosting || !r.Edge {
		return ctx.Err()
	}
	// A fresh restricted installation can have neither dispatched Site work
	// nor a serving Worker. Corroborate an empty Pod inventory with the SQL
	// demand and route census under the tenure and completion transactions.
	obj, err := get("/api/v1/namespaces/borealis/pods?labelSelector=app.kubernetes.io%2Fname%3Dsite-worker&limit=256")
	items, ok := clusterSSHTypedListItems(obj, "v1", "Pod", clusterSSHSiteWorkerLimit)
	if err != nil || !ok || len(items) != 0 {
		return errBootstrapPassive
	}
	r.WorkerInventory, r.Serving = true, map[string]int64{}
	return ctx.Err()
}

// Same credential-free probes as InspectHealth. These verify the local
// Agent ingress path and tunnel deployment, never a real Agent session.
func (p initialControllerPlan) postSealProbes(ctx context.Context, r initialRead) (map[string]any, error) {
	if !protectedBuild || initialRoleStep(r) != initialReady || p.apiWitness == "" || p.apiWitness != r.apiWitness ||
		!r.Bootstrap.Live.matches(r.Bootstrap.First, r.Bootstrap.Receipt) || !r.WireGuard.Bound() ||
		!recoveryApplicationIP(p.member.Address) || !recoveryApplicationIP(r.apiServiceIP) ||
		r.apiPodIP == r.apiServiceIP {
		return nil, errBootstrapPassive
	}
	if unlocked, known := postSealState(ctx, r.apiPodIP); !known || !unlocked {
		return nil, errBootstrapPassive
	}
	probe := newRecoveryApplicationProbe()
	for _, path := range []string{"/startup", "/live", "/ready"} {
		if err := probe(ctx, r.apiPodIP, 5001, path); err != nil {
			return nil, err
		}
	}
	if err := probe(ctx, r.apiServiceIP, 5001, "/ready"); err != nil {
		return nil, err
	}
	dialer := net.Dialer{Timeout: 3 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(p.member.Address, "443"))
	if err != nil {
		return nil, err
	}
	if err = conn.Close(); err != nil {
		return nil, err
	}
	return map[string]any{"startup": "passed", "liveness": "passed", "readiness": "passed", "direct_endpoint": "passed", "service": "passed", "database": "passed", "scheduler": "passed", "agent_path": "passed", "wireguard": "passed"}, ctx.Err()
}
