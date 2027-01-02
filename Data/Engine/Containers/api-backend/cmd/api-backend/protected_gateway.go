package main

import (
	"context"
	"net/http"
	"time"
)

type protectedRequestGrantKey struct{}

// SQL checks the current control lease, database lineage, open receipt,
// active operation and current sample. Ping checks none of that. This
// short-lived decision is never a grant to replay an effect asynchronously.
func verifyProtectedEffect(ctx context.Context, auth *authService) error {
	_, err := verifyProtectedSend(ctx, auth, nil)
	return err
}

// Verify the actual destination under the same protected transaction as
// the send decision. A reconnect or replacement cannot inherit this send.
func verifyProtectedSend(ctx context.Context, auth *authService, route *agentWorkerRoute) (bool, error) {
	if auth == nil {
		return false, errExpansionHeld
	}
	var binding protectedDriver
	var bound bool
	store, ok := auth.store.(*postgresOperatorStore)
	if ok && store != nil && store.db != nil {
		binding, bound = store.db.Driver().(protectedDriver)
	}
	admitted, fromRequest := ctx.Value(protectedRequestGrantKey{}).(expansionGrant)
	if !bound {
		if protectedBuild || fromRequest {
			return false, errExpansionHeld
		}
		return false, nil
	}
	if binding.runtime == nil || ctx.Err() != nil {
		return true, errExpansionHeld
	}
	entry := binding.runtime.latest.Load()
	if entry == nil || fromRequest && !entry.grant.coversGrant(admitted, time.Now()) {
		return true, errExpansionHeld
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return true, err
	}
	defer rollbackQuietly(tx)
	if route != nil {
		if route.SiteID <= 0 || route.podUID == "" || !clusterWorkerRoutesEnabled() {
			return true, errExpansionHeld
		}
		current, err := servingWorkerRoute(ctx, tx, &route.SiteID)
		if err != nil || current == nil || *current != *route {
			return true, errExpansionHeld
		}
	}
	if err = tx.Commit(); err != nil {
		return true, err
	}
	current, now := binding.runtime.latest.Load(), time.Now()
	if ctx.Err() != nil || current == nil || !current.grant.coversGrant(entry.grant, now) || fromRequest && !current.grant.coversGrant(admitted, now) {
		return true, errExpansionHeld
	}
	return true, nil
}

type scopedInstaller struct {
	receiver aegisClusterKeyInstaller
	auth     *authService
	setup    func(context.Context) bool
}

func (i scopedInstaller) installClusterKey(ctx context.Context, key []byte) error {
	if i.receiver == nil || ctx.Err() != nil {
		return errExpansionHeld
	}
	if i.setup != nil {
		if !i.setup(ctx) {
			return errBootstrapPassive
		}
	} else if err := verifyProtectedEffect(ctx, i.auth); err != nil {
		return err
	}
	return i.receiver.installClusterKey(ctx, key)
}

// This is only entry admission. Database calls, work reservations, real
// dispatch and Worker stream input independently check current authority.
func runtimeAdmission(cfg gatewayConfig, auth *authService, next http.Handler) http.Handler {
	if cfg.protected == nil && !protectedBuild {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cfg.protected != nil && auth != nil && r.Context().Err() == nil {
			if r.Method == http.MethodGet && textInSet(r.URL.Path, "/health", "/live", "/startup") && r.URL.RawPath == "" {
				next.ServeHTTP(w, r)
				return
			}
			if store, ok := auth.store.(*postgresOperatorStore); ok && store != nil && store.db != nil {
				d, bound := store.db.Driver().(protectedDriver)
				if bound && d.runtime != nil && d.runtime == cfg.protected.runtime {
					// Settlement has separate bearer, Pod, assignment, digest and queue checks.
					if r.Method == "POST" && r.URL.Path == "/api/internal/job-scheduler/agent-result" && r.URL.RawPath == "" && r.URL.RawQuery == "" {
						if _, err := cfg.protected.observedGrant(true); err == nil {
							schedulerAgentResultHandler(auth)(w, r.WithContext(settlementContext(r.Context())))
							return
						}
					}
					if grant, err := cfg.protected.currentRuntimeGrant(); err == nil {
						request := r.WithContext(context.WithValue(r.Context(), protectedRequestGrantKey{}, grant))
						if verifyProtectedEffect(request.Context(), auth) == nil {
							next.ServeHTTP(w, request)
							return
						}
					} else if r.Method == http.MethodGet && r.URL.Path == "/ready" && r.URL.RawPath == "" && r.URL.RawQuery == "" && !r.URL.ForceQuery && cfg.resumeProbe(r.Context(), auth) {
						writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "restricted", "admitted": false})
						return
					}
				}
			}
		}
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "operation_authority_unavailable"})
	})
}

// A replacement controller needs a Ready API endpoint to issue an ordinary
// grant. The existing authenticated resume proof can restore that endpoint,
// never dispatch to the application mux or report ordinary serving health.
func (cfg gatewayConfig) resumeProbe(ctx context.Context, auth *authService) bool {
	last := &cfg.protected.runtime.passive
	p := last.Load()
	if p == nil || !p.Resume || p.Maintenance != nil || p.Origin != cfg.protected.origin || p.WireGuard != cfg.initialWireGuard ||
		!p.pendingValid() || apiReadinessProblem(ctx, auth) != "" {
		return false
	}
	key := protectedAPIKey.Load()
	return key != nil && key.a == auth.aegis && key.wire == p.WireGuard && key.unlocked() &&
		!apiDraining.Load() && ctx.Err() == nil && last.Load() == p && time.Now().Before(p.Until)
}
