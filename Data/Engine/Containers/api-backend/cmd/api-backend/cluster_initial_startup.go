package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

var errBootstrapPassive = errors.New("unverified controller startup authority")

type initialControllerBoundary interface {
	initialBoundary
	controllerOwnership(context.Context, string) (sealed, claimed, completed bool, err error)
}

// Supplied only by the protected startup adapter. A durable completion
// receipt records past work. It cannot replace current runtime authority.
type initialControllerStartup struct {
	apiStatus     *coldAPIStatus
	kube          *kubernetesAPIClient
	syncInitial   func(context.Context, *clusterController) error
	remote        func(context.Context) (controllerStage, error)
	completed     func() bool
	launch        func(context.Context, *clusterController, string, protectedLaunchTarget) (protectedLaunchProof, error)
	boundary      initialControllerBoundary
	pendingDB     *sql.DB
	holder        string
	activated     func(context.Context) (bool, error)
	refreshGrant  func(context.Context) error
	resume        func(context.Context) (topologyEvidence, error)
	pending       func(*clusterController, bool) (initialBoundary, error)
	deploymentUID string
	current       func(context.Context) bool
	acquire       func(context.Context) (controllerLeaseRoute, bool)
}
type controllerStage struct{ sealed, claimed, completed bool }

func (s *initialControllerStartup) stage(ctx context.Context) (controllerStage, error) {
	if s == nil || s.deploymentUID == "" || ctx.Err() != nil || clusterbootstrap.IsPairExecutor() ||
		(s.boundary == nil) == (s.remote == nil) || s.remote != nil && (s.pendingDB == nil || s.kube == nil || s.holder == "") {
		return controllerStage{}, errBootstrapPassive
	}
	// Completed initialization cannot become pending again. Reuse only
	// this irreversible historical fact, never a lease or a serving grant.
	if s.completed != nil && s.completed() {
		return controllerStage{true, true, true}, nil
	}
	if s.remote != nil {
		return s.remote(ctx)
	}
	sealed, claim, done, err := s.boundary.controllerOwnership(ctx, s.deploymentUID)
	if err != nil || (!sealed && claim) || (!claim && done) {
		return controllerStage{}, errors.Join(errBootstrapPassive, err)
	}
	if done && s.activated != nil {
		done, err = s.activated(ctx)
		if err != nil {
			return controllerStage{}, errors.Join(errBootstrapPassive, err)
		}
	}
	return controllerStage{sealed, claim, done}, nil
}

func (s *initialControllerStartup) refresh(ctx context.Context) error {
	if s.refreshGrant != nil {
		return s.refreshGrant(ctx)
	}
	return ctx.Err()
}

func (s *initialControllerStartup) serving(ctx context.Context) bool {
	return s.current != nil && ctx.Err() == nil && s.current(ctx)
}

// Acquiring the ordinary controller lease must not require already holding
// it. It does require a completed handoff, the live target and a current
// admission decision. Serving rechecks the actual owner after acquisition.
func (s *initialControllerStartup) leaseRoute(ctx context.Context) (controllerLeaseRoute, bool) {
	stage, err := s.stage(ctx)
	if err != nil || !stage.completed || s.acquire == nil {
		return controllerLeaseRoute{}, false
	}
	return s.acquire(ctx)
}

func (s *initialControllerStartup) openStore(cfg gatewayConfig) (operatorStore, func(), error) {
	if s == nil {
		return openPairControllerStore(cfg)
	}
	// Normal startup owns schema reconciliation. Passive startup has no
	// such privilege, even before the first tick or a failed connection.
	db, err := openPostgresPool(cfg, true)
	if err != nil {
		return nil, nil, err
	}
	// The ordinary pool retains the runtime writer guard. An initializing
	// singleton cannot satisfy that guard. Give only the sealed pending-lease
	// routines a separate bounded control connection, never the general
	// operator store, dispatch loop or controller broker.
	pending := sql.OpenDB(&postgresControlConnector{dsn: normalizePostgresDriverURL(cfg)})
	pending.SetMaxOpenConns(1)
	pending.SetMaxIdleConns(0)
	s.pendingDB = pending
	return &postgresOperatorStore{db: db}, func() { _ = pending.Close(); _ = db.Close() }, nil
}

func (s *initialControllerStartup) reconcile(ctx context.Context, c *clusterController, claimed bool) error {
	// Exactly one scoped host call in the control tick.
	if s.remote != nil {
		if s.syncInitial == nil || c == nil || s.pendingDB == nil || s.holder == "" || s.holder != c.holder {
			return errBootstrapPassive
		}
		return ctx.Err()
	}
	if s.pending == nil || ctx.Err() != nil {
		return errBootstrapPassive
	}
	boundary, err := s.pending(c, claimed)
	if err != nil || boundary == nil {
		return errors.Join(errBootstrapPassive, err)
	}
	return boundary.UnderOwnership(ctx, controller, func(r initialRead) bootstrapAction {
		if ctx.Err() != nil || r.Actor != controller || r.ControllerUID != s.deploymentUID || r.Owner.Holder != c.holder || c.holder == "" ||
			claimed != (r.Bootstrap.Claim == observationPresent) {
			return bootstrapHold
		}
		return initialStep(r, c.now())
	})
}

func (s *initialControllerStartup) protect(next http.Handler) http.Handler {
	if s == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		get := r.Method == http.MethodGet && r.URL.RawPath == ""
		if get && (r.URL.Path == "/startup" || r.URL.Path == "/live") {
			next.ServeHTTP(w, r)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		stage, err := s.stage(ctx)
		// A claimed controller can become Ready during restricted setup.
		// All administrative brokers still require completed initialization.
		// A pending peer may authenticate to discover its restricted role.
		// The broker independently checks the Pod, claim and live lease.
		launch := r.Method == http.MethodPost && r.URL.RawPath == "" && r.URL.Path == protectedControllerPath && s.launch != nil
		if err == nil && stage.claimed && ((get && r.URL.Path == "/ready") || launch || (stage.completed && s.serving(ctx))) {
			next.ServeHTTP(w, r)
			return
		}
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "reason": "controller_passive"})
	})
}

func (c *clusterController) maintainSSH(ctx context.Context) {
	if time.Now().Before(c.nextSSHCleanup) {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := c.store.cleanupClusterSSHCredentials(cleanupCtx); err != nil {
		log.Printf("cluster SSH credential cleanup unavailable")
	}
	c.nextSSHCleanup = time.Now().Add(30 * time.Second)
}
