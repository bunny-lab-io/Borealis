package main

import (
	"context"
	"net/http"
	"os"
	"sync/atomic"
	"time"
)

var apiDraining atomic.Bool

func apiStartupHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "phase": "started"})
	}
}

func apiLivenessHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		// Liveness intentionally excludes PostgreSQL, Kubernetes, and network peers.
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "phase": "live"})
	}
}

func apiReadinessHandler(auth *authService) http.HandlerFunc {
	return func(w http.ResponseWriter, request *http.Request) {
		if reason := apiReadinessProblem(request.Context(), auth); reason != "" {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "reason": reason})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "phase": "ready"})
	}
}

func apiReadinessProblem(ctx context.Context, auth *authService) string {
	_, drainFileErr := os.Stat("/tmp/borealis-draining")
	if apiDraining.Load() || drainFileErr == nil {
		return "draining"
	}
	store, ok := auth.store.(*postgresOperatorStore)
	if !ok || store == nil || store.db == nil {
		return "database_store_unavailable"
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := store.db.PingContext(ctx); err != nil {
		return "database_unavailable"
	}
	return ""
}
