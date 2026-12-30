package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Only the private build can enter this path. The process role selects a
// request, never identity. The authenticated broker binds each response to
// the actual Deployment, Pod, release and controller's current admission.
func runPrivateProcess(ctx context.Context, cfg gatewayConfig) error {
	if !protectedBuild || clusterbootstrap.IsPairExecutor() || cfg.protected != nil || ctx.Err() != nil {
		return errBootstrapPassive
	}
	role := processRoleValue()
	if role == initialControllerRole {
		if cfg.bootstrap == nil || !clusterControllerMode() {
			return errBootstrapPassive
		}
		kube, err := newInClusterKubernetesAPIClient()
		if err != nil {
			return err
		}
		return runProtectedInitialController(ctx, cfg, kube)
	}
	if cfg.bootstrap != nil || !textInSet(role, "api-backend", "job-scheduler", "borealis-operator") {
		return errBootstrapPassive
	}
	if apiHealthcheckMode() && role == "api-backend" {
		return runGoAPIHealthcheck(ctx, cfg)
	}
	if borealisOperatorClientHealthcheckMode() && role == "borealis-operator" {
		return runBorealisOperatorClientHealthcheck(ctx, cfg)
	}
	launch, err := readProtectedLaunch(ctx, role)
	if err != nil {
		return err
	}
	if schedulerHealthcheckMode() && role == "job-scheduler" {
		return runGoJobSchedulerHealthcheck(ctx, cfg)
	}
	if explicitHealthcheckArgMode() && !(apiDBHealthcheckMode() && role == "api-backend") {
		return errBootstrapPassive
	}
	if role != "borealis-operator" {
		dir, err := os.Stat(filepath.Dir(cfg.EngineSecretPath))
		if err != nil || !dir.IsDir() || holdProcessIdentityConsumer(cfg) != nil {
			return errBootstrapPassive
		}
	}
	if role == "api-backend" && !launch.WireGuard.mounted() {
		return errBootstrapPassive
	}
	cfg.initialWireGuard = launch.WireGuard
	w := &expansionWriter{origin: launch.Origin, runtime: new(expansionRuntime)}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	cfg.protected = w
	var previous *goAegisService
	if role == "api-backend" && launch.Setup {
		previous, err = runClaimedAPI(ctx, cfg, launch)
		if err != nil || apiDBHealthcheckMode() {
			return err
		}
		defer previous.clearActiveKey()
	}
	done := make(chan error, 1)
	go func() { done <- w.followProtectedController(ctx, role) }()

	if role == "borealis-operator" {
		// During setup only readiness is available. Each later command is
		// independently gated on an ordinary grant and a guarded transaction.
		return runBorealisOperator(ctx, cfg)
	}
	// Runtime samples are renewed by one owned loop. Initial readiness does
	// not require an open SQL grant. Use the process cancellation boundary,
	// rather than exiting and restarting while setup waits for an operator.
	tick := time.NewTicker(clusterControllerLeaseRenewInterval / 4)
	defer tick.Stop()
	for {
		if _, err := w.observedGrant(true); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-done:
			return errors.Join(errBootstrapPassive, err)
		case <-tick.C:
		}
	}
	switch {
	case role == "job-scheduler":
		return runGoJobSchedulerManager(ctx, cfg)
	case apiDBHealthcheckMode():
		return runGoAPIDBHealthcheck(ctx, cfg)
	default:
		serveApplicationAfterSetup(ctx, cfg, previous)
		return nil
	}
}

// Never cache an expired proof or cross Pod, install, wire identity, or
// revision boundaries. The current member lease is also checked on the
// transaction connection at BEGIN and before COMMIT.
func setupObserver(initial protectedLaunchProof, read func(context.Context, string) (protectedLaunchProof, error)) (pendingSetupProof, <-chan struct{}) {
	var mu sync.Mutex
	last := initial
	normal := make(chan struct{})
	readPending := func(ctx context.Context) (protectedLaunchProof, error) {
		mu.Lock()
		defer mu.Unlock()
		select {
		case <-normal:
			return protectedLaunchProof{}, errBootstrapPassive
		default:
		}
		if ctx.Err() != nil || read == nil || initial.Pending == nil {
			return protectedLaunchProof{}, errBootstrapPassive
		}
		if last.pendingValid() && time.Until(last.Until) > clusterControllerLeaseRenewInterval/2 {
			return last, nil
		}
		p, err := read(ctx, "api-backend")
		last = protectedLaunchProof{}
		if err != nil || ctx.Err() != nil || p.Origin != initial.Origin || p.PodUID != initial.PodUID || p.DeploymentUID != initial.DeploymentUID ||
			p.NodeID != initial.NodeID || p.Role != initial.Role || p.Revision != initial.Revision || p.WireGuard != initial.WireGuard || !time.Now().Before(p.Until) {
			return last, errBootstrapPassive
		}
		if !p.Setup {
			close(normal)
			return last, errBootstrapPassive
		}
		if !p.pendingValid() || *p.Pending != *initial.Pending || p.ControllerUID != initial.ControllerUID {
			return last, errBootstrapPassive
		}
		last = p
		return last, nil
	}
	return readPending, normal
}

func runClaimedAPI(ctx context.Context, cfg gatewayConfig, launch protectedLaunchProof) (*goAegisService, error) {
	if cfg.protected == nil || cfg.protected.origin != launch.Origin || !launch.pendingValid() || !launch.WireGuard.mounted() || processIdentityConsumer == nil {
		return nil, errBootstrapPassive
	}
	secret, err := mountedEngineSecret(cfg)
	if err != nil {
		return nil, err
	}
	observe, normal := setupObserver(launch, readProtectedLaunch)
	current := func(ctx context.Context) bool { _, err := observe(ctx); return err == nil }
	inner := sql.OpenDB(&postgresControlConnector{dsn: normalizePostgresDriverURL(cfg)})
	inner.SetMaxIdleConns(0)
	pool := sql.OpenDB(protectedConnector{setup: observe, pool: inner, writer: expansionWriter{origin: launch.Origin}, own: true})
	defer pool.Close()
	pool.SetMaxOpenConns(cfg.DBMaxOpenConns)
	store := &postgresOperatorStore{db: pool}
	a := newGoAegisService(pool, []byte(secret))
	auth := &authService{initialWireGuard: launch.WireGuard, verifier: &tokenVerifier{secret: []byte(secret), maxAge: cfg.AuthTokenTTL, now: time.Now}, store: store,
		bootstrapGate: &goBootstrapGate{store: store, aegis: a}, aegis: a, timeout: cfg.AuthTimeout}
	if apiDBHealthcheckMode() {
		_, err := currentBootstrapState(ctx, auth)
		return nil, err
	}
	poll, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		ticker := time.NewTicker(clusterControllerLeaseRenewInterval / 3)
		defer ticker.Stop()
		for {
			select {
			case <-poll.Done():
				return
			case <-normal:
				return
			case <-ticker.C:
				_, _ = observe(poll)
			}
		}
	}()
	if err := serveClaimedSetup(ctx, cfg, auth, initialSetupGateway(auth, current), current, normal); err != nil {
		a.clearActiveKey()
		return nil, err
	}
	select {
	case <-normal:
		return a, nil
	default:
		a.clearActiveKey()
		return nil, errBootstrapPassive
	}
}

// Revalidate the in-memory setup key against the actual guarded RW route.
// Nothing is written to disk or transferred over a new channel.
func resumeSetupKey(ctx context.Context, auth *authService, setup *goAegisService) error {
	if setup == nil || auth == nil {
		return errBootstrapPassive
	}
	defer setup.clearActiveKey()
	receiver, ok := auth.aegis.(*goAegisService)
	if !ok || receiver == nil || receiver == setup {
		return errBootstrapPassive
	}
	key, err := setup.activeKey()
	if err != nil {
		return err
	}
	defer clear(key)
	return receiver.installClusterKey(ctx, key)
}
