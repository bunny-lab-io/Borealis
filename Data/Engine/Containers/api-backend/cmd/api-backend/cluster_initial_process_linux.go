package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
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
	if textInSet(role, initialControllerRole, "api-backend", "job-scheduler") {
		// Never let a stale standalone route or legacy "disable" or "prefer"
		// setting reach the protected pool, even for startup health checks.
		dsn, err := initialSQLRouteURL(cfg.DatabaseURL)
		if err != nil || cfg.DBSSLMode != "require" {
			return errBootstrapPassive
		}
		cfg.DatabaseURL = dsn
	}
	if role == initialControllerRole {
		if !clusterControllerMode() {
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
	broker, err := newClusterSSHSourceBrokerClientWithTimeout(clusterControllerLeaseRenewInterval)
	if err != nil {
		return errBootstrapPassive
	}
	launch, err := broker.startupLaunch(ctx, role)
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
	if role == "api-backend" && !initialWireGuardMounted(launch.WireGuard) {
		return errBootstrapPassive
	}
	cfg.initialWireGuard = launch.WireGuard
	w := &expansionWriter{origin: launch.Origin, runtime: new(expansionRuntime)}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	cfg.protected = w
	var previous *goAegisService
	if role == "api-backend" && (launch.Setup || launch.Resume) {
		previous, err = runClaimedAPI(ctx, cfg, launch)
		if err != nil || apiDBHealthcheckMode() {
			return err
		}
		defer previous.clearActiveKey()
		defer observeAPIKey(cfg, previous)()
	}
	done := make(chan error, 1)
	last := &w.runtime.passive
	if launch.Maintenance != nil {
		last.Store(&launch)
	}
	go func() { done <- w.followProtectedController(ctx, launch) }()
	var ready chan struct{}
	var drain <-chan error
	if role == "api-backend" && launch.Maintenance != nil && !launch.Resume {
		if apiDBHealthcheckMode() {
			// Never open the ordinary connection pool while dispatch is closed.
			db := sql.OpenDB(&postgresControlConnector{dsn: normalizePostgresDriverURL(cfg)})
			defer db.Close()
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if !initialRWMatches(ctx, tx, launch.Origin.System) || !time.Now().Before(launch.Until) {
				return errBootstrapPassive
			}
			return nil
		}
		ready = make(chan struct{})
		exit := make(chan error, 1)
		drain = exit
		go func() { exit <- serveMaintenance(ctx, cfg, last, ready) }()
	}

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
		// Never wait for API readiness with the only listener closed.
		// A revoked/expired handoff must restart in restricted mode.
		if previous != nil {
			return errBootstrapPassive
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-drain:
			return errors.Join(errBootstrapPassive, err)
		case err := <-done:
			return errors.Join(errBootstrapPassive, err)
		case <-tick.C:
		}
	}
	if ready != nil {
		close(ready)
		if err := <-drain; err != nil {
			return err
		}
		if _, err := w.observedGrant(true); err != nil {
			return err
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

// A new Pod can start before its Deployment UID reaches the claimed
// controller. Await passive evidence over the existing authenticated
// transport instead of forcing a failed process and Kubernetes backoff.
// Every read uses a new challenge. Health probes remain single-attempt.
func (c *clusterSSHSourceBrokerClient) startupLaunch(ctx context.Context, role string) (protectedLaunchProof, error) {
	// A role may be created during one exchange and its live identity
	// confirmed during the next. Only the passive wait spans both.
	ctx, cancel := context.WithTimeout(ctx, 2*clusterControllerLeaseRenewalGrace)
	defer cancel()
	probe := explicitHealthcheckArgMode()
	for delay := 500 * time.Millisecond; ; delay = min(2*delay, clusterControllerLeaseRenewInterval) {
		o, err := c.protectedObservation(ctx, role)
		// An old singleton sample or a reply racing withdrawal can arrive first.
		// A cold process has no key to renew it. Wait for authenticated
		// Resume rather than starting the grant loop without an unlock mux.
		stale := role == "api-backend" && !o.Request.KeyReported && o.Size != 3 && !o.Launch.Setup && !o.Launch.Resume && o.Launch.Maintenance == nil
		if probe || ctx.Err() != nil || (err == nil && !stale) {
			return o.Launch, errors.Join(err, ctx.Err())
		}
		select {
		case <-ctx.Done():
			return protectedLaunchProof{}, ctx.Err()
		case <-time.After(delay):
		}
	}
}

// Never cache an expired proof or cross Pod, install, wire identity, or
// revision boundaries. The current member lease is also checked on the
// transaction connection at BEGIN and before COMMIT.
func setupObserver(initial protectedLaunchProof, writer *expansionWriter, read func(context.Context, string) (protectedObservation, error)) (pendingSetupProof, pendingSetupProof, <-chan struct{}) {
	var mu sync.Mutex
	last := initial
	resumed := initial.Resume
	normal := make(chan struct{})
	sample := func(ctx context.Context, refresh bool) (protectedLaunchProof, error) {
		mu.Lock()
		defer mu.Unlock()
		select {
		case <-normal:
			return protectedLaunchProof{}, errBootstrapPassive
		default:
		}
		if ctx.Err() != nil || read == nil || (initial.Pending == nil && !initial.Resume) {
			return protectedLaunchProof{}, errBootstrapPassive
		}
		if !refresh && last.pendingValid() && time.Until(last.Until) > clusterControllerLeaseRenewInterval/2 {
			return last, nil
		}
		o, err := read(ctx, "api-backend")
		p := o.Launch
		last = protectedLaunchProof{}
		if err != nil || ctx.Err() != nil || !initial.sameProcess(p) || !time.Now().Before(p.Until) {
			return last, errBootstrapPassive
		}
		if p.Resume {
			if !p.pendingValid() {
				return last, errBootstrapPassive
			}
			// A pre-drain refresh can cross the first verified backup receipt.
			// Pin it once and reject rollback, substitution or operation changes.
			if m, next := initial.Maintenance, p.Maintenance; m != nil && m.PreDrainTargetSHA != "" && m.Backup == "" && next != nil && clusterBootstrapDigestPattern.MatchString(next.Backup) {
				pinned := *m
				pinned.Backup = next.Backup
				if pinned == *next {
					initial.Maintenance = &pinned
				}
			}
			if sameMaintenance(initial.Maintenance, p.Maintenance) {
				// Enabling membership is irreversible. Unlock can still
				// be required after the SQL transition or controller restart.
				resumed = true
				last = p
				return last, nil
			}
			return last, errBootstrapPassive
		}
		if p.Maintenance != nil {
			return last, errBootstrapPassive
		}
		if !p.Setup {
			// Publish and signal under the same lock, after all setup checks.
			// A canceled probe must never strand a sample in the empty slot
			// required for the first grant, with the setup listener still open.
			if o.Settlement || o.adopt(writer, nil, time.Now()) != nil {
				return last, errBootstrapPassive
			}
			close(normal)
			return last, errBootstrapPassive
		}
		if resumed || !p.pendingValid() || *p.Pending != *initial.Pending || p.ControllerUID != initial.ControllerUID {
			return last, errBootstrapPassive
		}
		last = p
		return last, nil
	}
	// API presence sent in a broker request expires after half the renewal
	// interval, sooner than its launch proof. The periodic reporter must
	// publish every tick even when a local request can still reuse its proof.
	readPending := func(ctx context.Context) (protectedLaunchProof, error) { return sample(ctx, false) }
	refresh := func(ctx context.Context) (protectedLaunchProof, error) { return sample(ctx, true) }
	return readPending, refresh, normal
}

func runClaimedAPI(ctx context.Context, cfg gatewayConfig, launch protectedLaunchProof) (*goAegisService, error) {
	if cfg.protected == nil || cfg.protected.origin != launch.Origin || !launch.pendingValid() || !initialWireGuardMounted(launch.WireGuard) || processIdentityConsumer == nil {
		return nil, errBootstrapPassive
	}
	secret, err := mountedEngineSecret(cfg)
	if err != nil {
		return nil, err
	}
	client, err := newClusterSSHSourceBrokerClientWithTimeout(clusterControllerLeaseRenewInterval)
	if err != nil {
		return nil, err
	}
	observe, refresh, normal := setupObserver(launch, cfg.protected, client.protectedObservation)
	current := func(ctx context.Context) bool { _, err := observe(ctx); return err == nil }
	inner := sql.OpenDB(&postgresControlConnector{dsn: normalizePostgresDriverURL(cfg)})
	inner.SetMaxIdleConns(0)
	pool := sql.OpenDB(protectedConnector{setup: observe, pool: inner, writer: expansionWriter{origin: launch.Origin}, own: true})
	defer pool.Close()
	pool.SetMaxOpenConns(cfg.DBMaxOpenConns)
	store := &postgresOperatorStore{db: pool}
	a := newGoAegisService(pool, []byte(secret))
	if !apiDBHealthcheckMode() {
		defer observeAPIKey(cfg, a)()
	}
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
				_, _ = refresh(poll)
			}
		}
	}()
	setup := initialSetupGateway(auth, func(ctx context.Context) bool {
		p, err := observe(ctx)
		return err == nil && p.Setup && !p.Resume
	})
	resume := resumeGateway(auth, a, observe)
	gateway := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := observe(r.Context())
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if p.Resume {
			resume.ServeHTTP(w, r)
			return
		}
		setup.ServeHTTP(w, r)
	})
	if err := serveClaimedSetup(ctx, cfg, auth, gateway, current, normal); err != nil {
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
