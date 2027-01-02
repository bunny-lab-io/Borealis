package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"time"
)

func sameMaintenance(a, b *maintenanceProof) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// Enabled installations have no setup privileges. The underlying connection
// is read-only even inside the scoped Aegis handler.
func (p protectedLaunchProof) checkResume(ctx context.Context, tx *sql.Tx) error {
	if tx == nil || !p.Resume || !p.pendingValid() {
		return errBootstrapPassive
	}
	owner, until, err := readTenure(ctx, tx, p.Origin)
	if err != nil || owner.Holder != p.Holder || owner.Generation != p.Generation || p.Until.After(until) {
		return errors.Join(errBootstrapPassive, err)
	}
	var source, sha, target, raw, baseline, state, step string
	err = tx.QueryRowContext(ctx, `SELECT s.baseline_release,coalesce(o.state,''),coalesce(o.current_step,''),s.baseline_sha,coalesce(o.target_sha,''),coalesce(o.target_release,''),coalesce((o.payload_json::jsonb->'verified_recovery_point')::text,'')
 FROM engine.cluster_state s JOIN engine.cluster_nodes n ON n.id=$3 AND n.membership_state='Active'
 LEFT JOIN engine.cluster_operations o ON o.id=s.active_operation_id AND o.kind='engine_update' AND o.state IN ('queued','running') AND o.finished_at IS NULL
 WHERE s.id=1 AND s.enabled=1 AND s.active_size=1 AND s.desired_size=1 AND s.hmr_state='inactive' AND s.cluster_id=$1
 AND s.config_json::jsonb->>'expansion_drain'=$2 AND s.config_json::jsonb ? 'initial_completion'
 AND coalesce(s.active_operation_id,'')=$4 AND (s.active_operation_id IS NULL OR o.attempt=$5)
 AND current_setting('transaction_read_only')='on' AND current_setting('synchronous_commit')='on' AND NOT pg_is_in_recovery()
 AND current_database()='borealis' AND current_user='borealis'
 AND (SELECT system_identifier::text FROM pg_catalog.pg_control_system())=$6 AND clock_timestamp()<$7`,
		p.Origin.Installation, expansionWire(p.Origin), p.NodeID, owner.ID, owner.Attempt, strconv.FormatUint(p.Origin.System, 10), p.Until).Scan(&baseline, &state, &step, &source, &sha, &target, &raw)
	if err != nil || !time.Now().Before(p.Until) {
		return errors.Join(errBootstrapPassive, err)
	}
	if m := p.Maintenance; m != nil {
		if owner.ID != m.Operation || owner.Attempt != m.Attempt || source != m.SourceSHA || baseline != m.Predecessor || target != m.Target {
			return errBootstrapPassive
		}
		if m.PreDrainTargetSHA != "" {
			u := privateUpdate{node: p.NodeID, step: step, state: state, id: m.Operation, source: privatePredecessor{Release: baseline, SHA: source}, writer: expansionWriter{origin: p.Origin}}
			if !u.preDrain() || p.Role != "api-backend" || source != p.Revision || sha == source || sha != m.PreDrainTargetSHA || u.activePredecessor(ctx, tx) != nil {
				return errBootstrapPassive
			}
			if raw == "" && m.Backup == "" && textInSet(step, "preflight", "pre_change_snapshot") {
				return ctx.Err()
			}
		} else if sha != p.Revision || state != "running" {
			return errBootstrapPassive
		}
		if raw == "" || initialDigest(parseClusterJSON(raw)) != m.Backup {
			return errBootstrapPassive
		}
	} else if owner.ID != "" || source != p.Revision {
		return errBootstrapPassive
	}
	return ctx.Err()
}

// Reuse the existing unlock validation, phase and authenticated fanout.
// No first-run administrator creation, rotation, migration or dispatch.
func resumeGateway(auth *authService, a *goAegisService, observe pendingSetupProof) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/bootstrap/state", bootstrapStateHandler(auth))
	mux.HandleFunc("POST /api/bootstrap/aegis/unlock", bootstrapAegisLifecycleHandler(auth, bootstrapPhaseAegisUnlockRequired, func(ctx context.Context, cipher string) (map[string]any, error) {
		key, err := a.deriveAndVerify(ctx, cipher)
		if err != nil {
			return nil, err
		}
		defer clear(key)
		if _, err = observe(ctx); err != nil {
			return nil, err
		}
		return nil, a.installClusterKey(ctx, key)
	}))
	gateway := withRequestHeaders(withPublicInputValidation(mux))
	current := func(ctx context.Context) bool {
		p, err := observe(ctx)
		return err == nil && p.Resume && p.pendingValid()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !current(r.Context()) || r.URL.RawQuery != "" || r.URL.RawPath != "" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /ready", "GET /startup", "GET /live", "GET /health":
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "restricted", "admitted": false})
		case "POST /api/agent/heartbeat":
			w.WriteHeader(http.StatusUnauthorized)
		case "GET /api/bootstrap/state", "POST /api/bootstrap/aegis/unlock":
			gateway.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), pendingFanoutKey{}, current)))
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
}
