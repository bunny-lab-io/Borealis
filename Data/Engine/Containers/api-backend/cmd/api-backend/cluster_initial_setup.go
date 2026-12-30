package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"net/http"
	"slices"
)

// The permanent Deployments use their normal node predicates during setup.
// A scheduling label is never evidence of SQL membership or dispatch authority.
var setupRoles = clusterbootstrap.SetupRoles()

type initialSetupInputs struct {
	Labels                                                          map[string]string
	NodeReady, Schedulable, ServicesBound, RuntimeMounted           bool
	AgentStorageBound, EdgeTrust, AegisPeerTrust, WireGuardKeyBound bool
}

// These are verified projections of the current Node, Service selectors,
// bound Agent PVC and required mounted identities, never credentials. They
// must exist before startup, independently of API Ready and SQL membership.
func (s initialSetupInputs) available(name string) bool {
	labels := s.Labels
	return s.NodeReady && s.Schedulable && s.ServicesBound && s.RuntimeMounted &&
		s.AgentStorageBound && s.EdgeTrust && s.AegisPeerTrust && s.WireGuardKeyBound && name != "" && labels["kubernetes.io/hostname"] == name &&
		labels["borealis.io/engine-node"] == "true" && labels["borealis.io/application-state"] == "active" &&
		labels["borealis.io/edge-eligible"] == "true"
}

// Choose one create-only effect. An existing Deployment repairs its own Pods.
// Reconcile all observations before selecting another role after a lost reply.
func nextInitialRole(r initialRead, step bootstrapAction) string {
	if !r.SetupInputs.available(r.NodeName) {
		return ""
	}
	roles := setupRoles[:]
	switch step {
	case initialSetup:
	case initialRoles:
		if !r.Setup || !r.Unlocked || !r.Keys || r.SetupInputs.Labels["borealis.io/scheduler-eligible"] != "true" {
			return ""
		}
		for _, role := range setupRoles {
			observed := r.Roles[role]
			if observed.Read != observationPresent || !observed.Owned || !observed.Ready || observed.UID == "" {
				return ""
			}
		}
		roles = permanentRoles[:]
	default:
		return ""
	}
	for _, name := range roles {
		if step == initialRoles && slices.Contains(setupRoles[:], name) {
			continue
		}
		if r.Roles[name] == (initialRole{Read: observationAbsent}) {
			return name
		}
	}
	return ""
}

// Construct only the API needed to complete setup. No fallback proxy,
// application runtime, scheduler or background loops are started here.
func initialSetupGateway(auth *authService, current func(context.Context) bool) http.Handler {
	mux := http.NewServeMux()
	registerAPIProbes(mux, auth)
	registerAuthRoutes(mux, auth, nil)
	return initialSetupOnly(withRequestHeaders(withPublicInputValidation(mux)), current)
}

// Keep the existing handlers and all original gateway checks. The restricted
// entry point adds a veto, never a new authentication or unlock mechanism.
// Only setup may be exposed until the ordinary serving path is authorized.
func initialSetupOnly(gateway http.Handler, current func(context.Context) bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gateway != nil && r.Method == "GET" && r.URL.RawPath == "" && (r.URL.Path == "/startup" || r.URL.Path == "/live") {
			gateway.ServeHTTP(w, r)
			return
		}
		if gateway != nil && current != nil && r.Context().Err() == nil && r.URL.RawPath == "" {
			switch r.Method + " " + r.URL.Path {
			case "GET /ready", "GET /api/bootstrap/state", "POST /api/bootstrap/aegis/setup", "POST /api/bootstrap/aegis/unlock",
				"POST /api/bootstrap/admin/setup", "POST /api/bootstrap/admin/mfa/verify":
				if current(r.Context()) && r.Context().Err() == nil {
					if r.Method == "POST" && textInSet(r.URL.Path, "/api/bootstrap/aegis/setup", "/api/bootstrap/aegis/unlock") {
						r = r.WithContext(context.WithValue(r.Context(), pendingFanoutKey{}, current))
					}
					gateway.ServeHTTP(w, r)
					return
				}
			}
		}
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "reason": "initial_setup_only"})
	})
}

// Only the two restricted setup requests carry this recheck through the
// existing self-fanout. It has no effect on ordinary API or SQL admission.
type pendingFanoutKey struct{}

func verifyKeyFanout(ctx context.Context, auth *authService) error {
	if current, ok := ctx.Value(pendingFanoutKey{}).(func(context.Context) bool); ok {
		if ctx.Err() != nil || current == nil || !current(ctx) {
			return errBootstrapPassive
		}
		return ctx.Err()
	}
	return verifyProtectedEffect(ctx, auth)
}
