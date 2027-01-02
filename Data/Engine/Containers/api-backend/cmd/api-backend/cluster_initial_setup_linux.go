package main

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Restricted callers get a handler, never access to the host lock or an
// installer client. Verify the actual pending lease without acquiring one.
// API readiness cannot depend on its own Ready condition or an unlocked key.
func (h protectedFirstBootHost) restrictedSetup(auth *authService) (http.Handler, error) {
	if auth == nil || auth.aegis == nil || auth.bootstrapGate == nil || auth.devMode != nil || h.custody.Read == nil || h.custody.Authorize == nil || h.custody.Clock == nil ||
		!h.custody.Intent.Valid() || h.controller.manifestDigest != h.custody.Intent.ManifestDigest ||
		!vipScopeUUID(h.controller.deploymentUID) {
		return nil, errBootstrapPassive
	}
	store, ok := auth.store.(*postgresOperatorStore)
	if !ok || store == nil || store.db == nil {
		return nil, errBootstrapPassive
	}
	return initialSetupGateway(auth, func(ctx context.Context) bool { return h.setupCurrent(ctx, store.db) }), nil
}

func (h protectedFirstBootHost) setupCurrent(ctx context.Context, db *sql.DB) bool {
	ctx, cancel := context.WithTimeout(ctx, clusterControllerLeaseAcquireTimeout)
	defer cancel()
	return h.custody.locked(ctx, false, func(j *clusterbootstrap.InitialJournal, p initialReceipt) error {
		if !p.reached(initialClaim) || p.ControllerUID != h.controller.deploymentUID || j.Check(ctx) != nil {
			return errBootstrapPassive
		}
		r, id, err := h.custody.Read(ctx, controller)
		r.Actor = controller
		m := h.controller.member
		role := r.Roles["api-backend"]
		if err != nil || !p.observed(r, id) || p.attach(&r) != nil || !initialLeaseEligible(r, true, p.ControllerUID) || !initialWireGuardMounted(p.Identity.WireGuard) ||
			r.NodeName != m.Name || id.NodeUID != m.UID || id.VoterID != m.VoterID || !r.SetupInputs.available(r.NodeName) ||
			role.Read != observationPresent || !role.Owned || role.UID == "" || r.Owner.Holder == "" ||
			h.custody.Authorize(ctx, controller, r) != nil {
			return errBootstrapPassive
		}
		exp, err := initialMemberLease(ctx, db, p.Binding.Seed, h.custody.Intent.Release, m, r.Owner.Holder, p.Storage.SystemID, false)
		if err != nil || !h.custody.Clock().Before(exp) {
			return errBootstrapPassive
		}
		return j.Check(ctx)
	}) == nil
}

// No schema work, key creation, unrestricted gateway or background services.
// The authenticated caller retains the process identity lock and owns the
// setup-only pool. A transition to ordinary serving requires a new admission.
func runProtectedInitialSetup(ctx context.Context, cfg gatewayConfig, h protectedFirstBootHost, auth *authService) error {
	if ctx.Err() != nil || processIdentityConsumer == nil || cfg.ShutdownTimeout <= 0 || !aegisClusterFanoutEnabled() ||
		auth == nil || auth.verifier == nil || len(auth.verifier.secret) == 0 || clusterbootstrap.IsPairExecutor() {
		return errBootstrapPassive
	}
	gateway, err := h.restrictedSetup(auth)
	if err != nil {
		return err
	}
	store := auth.store.(*postgresOperatorStore)
	if !h.setupCurrent(ctx, store.db) {
		return errBootstrapPassive
	}
	return serveClaimedSetup(ctx, cfg, auth, gateway, func(c context.Context) bool { return h.setupCurrent(c, store.db) }, nil)
}

// A nil handoff channel means this caller owns only the restricted session.
// Otherwise drain the setup listeners before ordinary serving may start.
func serveClaimedSetup(ctx context.Context, cfg gatewayConfig, auth *authService, gateway http.Handler, current func(context.Context) bool, handoff <-chan struct{}) error {
	if gateway == nil || current == nil || !current(ctx) || processIdentityConsumer == nil || cfg.ShutdownTimeout <= 0 || !aegisClusterFanoutEnabled() || clusterbootstrap.IsPairExecutor() {
		return errBootstrapPassive
	}
	peer, peerDone, err := startScopedAegisServer(auth, current)
	if err != nil || peer == nil {
		return errors.Join(errBootstrapPassive, err)
	}
	server := &http.Server{
		Addr: net.JoinHostPort(cfg.ListenHost, cfg.ListenPort), Handler: gateway, BaseContext: func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 15 * time.Second, ReadTimeout: 2 * time.Minute, WriteTimeout: 2 * time.Minute, IdleTimeout: 2 * time.Minute,
	}
	exited := make(chan error, 1)
	go func() { exited <- server.ListenAndServe() }()
	select {
	case <-ctx.Done():
	case <-handoff:
	case err = <-exited:
	case err = <-peerDone:
	}
	stop, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	// Stop accepting API requests first, retaining the local mTLS peer
	// until the last setup or unlock request has drained.
	for _, s := range []*http.Server{server, peer} {
		if stopErr := s.Shutdown(stop); stopErr != nil {
			err = errors.Join(err, stopErr, s.Close())
		}
	}
	return err
}
