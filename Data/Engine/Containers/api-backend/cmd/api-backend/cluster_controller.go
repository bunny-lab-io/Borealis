package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	clusterControllerLeaseName           = "cluster-operation-controller"
	clusterControllerLeaseTTL            = 20 * time.Second
	clusterControllerLeaseRenewInterval  = 5 * time.Second
	clusterControllerLeaseRenewalGrace   = clusterControllerLeaseTTL - clusterControllerLeaseRenewInterval
	clusterControllerLeaseAcquireTimeout = 5 * time.Second
	clusterNodeManagerSocket             = "/run/borealis/node-manager.sock"
	clusterNodeManagerToken              = "/etc/borealis/node-manager.token"
	clusterUpgradeNamespace              = "system-upgrade"
	clusterSharedArtifactPVCName         = "borealis-agent-artifacts"
	clusterLonghornNamespace             = "longhorn-system"
	clusterLonghornCSIDriver             = "driver.longhorn.io"
	clusterSharedArtifactReplicaCount    = int64(3)
	clusterK3sEtcdRemoveAnnotation       = "etcd.k3s.cattle.io/remove"
	clusterK3sEtcdRemovedNameAnnotation  = "etcd.k3s.cattle.io/removed-node-name"
	clusterK3sEtcdNodeNameAnnotation     = "etcd.k3s.cattle.io/node-name"
)

var (
	errClusterControllerLeaseLost    = errors.New("cluster controller operation lease lost")
	clusterControllerSHARegex        = regexp.MustCompile(`^[0-9a-f]{40}$`)
	clusterControllerNodeRegex       = regexp.MustCompile(`^[a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?$`)
	clusterControllerLabelValueRegex = regexp.MustCompile(`^(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])?$`)
)

type clusterControllerOperation struct {
	ID            string
	Kind          string
	State         string
	CurrentStep   string
	TargetNodeID  string
	TargetRelease string
	TargetSHA     string
	Payload       map[string]any
	Attempt       int64
}

type clusterControllerNode struct {
	ID               string
	Name             string
	ApplicationState string
	ReleaseTag       string
	ReleaseSHA       string
	DrainReason      string
	Roles            map[string]any
	ProbeHealth      map[string]any
}

type clusterControllerState struct {
	ClusterID       string
	Enabled         bool
	Status          string
	ActiveSize      int64
	DesiredSize     int64
	ControlPlaneVIP string
	EdgeVIP         string
	BaselineRelease string
	BaselineSHA     string
	HMRState        string
	HMRNodeID       string
	ActiveOperation string
	Config          map[string]any
}

type clusterControllerAdmission struct {
	ID           string
	NodeName     string
	Hostname     string
	ManagementIP string
	Architecture string
	OSVersion    string
	State        string
	ApprovedBy   string
	ApprovedAt   int64
}

type clusterControllerOperationResource struct {
	Operation clusterControllerOperation
	ErrorText string
}

type clusterControllerStep struct {
	Name   string
	NodeID string
}

type clusterAdmissionNodeAction struct {
	stepName      string
	verb          string
	targetRelease string
	soakAfter     bool
}

func clusterAdmissionConformanceAction(nodeID, k3sVersion string) clusterAdmissionNodeAction {
	return clusterAdmissionNodeAction{stepName: "admit:" + nodeID + ":probe_conformance", verb: "RunK3sProbeConformance", targetRelease: k3sVersion}
}

func clusterAdmissionWorkloadActions(nodeID string) []clusterAdmissionNodeAction {
	return []clusterAdmissionNodeAction{
		{stepName: "admit:" + nodeID + ":redeploy", verb: "RedeployRevision"},
		{stepName: "admit:" + nodeID + ":candidate_health", verb: "InspectCandidateHealth", soakAfter: true},
		{stepName: "admit:" + nodeID + ":promote", verb: "PromoteCandidate"},
	}
}

type clusterControllerStepRunner interface {
	Run(context.Context, clusterControllerOperation, clusterControllerStep, []clusterControllerNode) error
}

type clusterController struct {
	preparing                  *pairPreparation
	sourceStage                *clusterSSHSourceStage
	leaseTransport             leaseExecutor
	startup                    *initialControllerStartup
	nextSSHCleanup             time.Time
	scratchReady               bool
	leaseConfirmedAt           atomic.Pointer[time.Time]
	store                      *postgresOperatorStore
	runner                     clusterControllerStepRunner
	holder                     string
	now                        func() time.Time
	leaseRenewInterval         time.Duration
	leaseAcquireTimeout        time.Duration
	maxIdleConnections         int
	lastPrune                  atomic.Int64
	lastCustomResourceSync     atomic.Int64
	lastRuntimeRoleObservation string
	lastCustomResourceError    string
	lastSharedArtifactError    string
	lastDNSCheck               time.Time
	lastDNSError               string
	lastIsolationError         string
	returnSoak                 automaticReturnSoak
	lastDeferredAgentCheck     time.Time
	lastDeferredAgentError     string
}

type clusterControllerLeaseGuard struct {
	ctx             context.Context
	cancel          context.CancelCauseFunc
	heartbeatCancel context.CancelFunc
	done            chan struct{}
	mu              sync.Mutex
	err             error
}

func startClusterControllerLeaseGuard(parent context.Context, interval time.Duration, renew func(context.Context) (bool, error)) *clusterControllerLeaseGuard {
	return startClusterControllerLeaseGuardWithGrace(parent, interval, clusterControllerLeaseRenewalGrace, renew)
}

func startClusterControllerLeaseGuardWithGrace(parent context.Context, interval, renewalGrace time.Duration, renew func(context.Context) (bool, error)) *clusterControllerLeaseGuard {
	return startOwnershipLeaseGuard(parent, interval, renewalGrace, time.Now(), errClusterControllerLeaseLost, renew)
}

func startOwnershipLeaseGuard(parent context.Context, interval, renewalGrace time.Duration, confirmedAt time.Time, lost error, renew func(context.Context) (bool, error)) *clusterControllerLeaseGuard {
	if interval <= 0 {
		interval = clusterControllerLeaseRenewInterval
	}
	if renewalGrace <= 0 {
		renewalGrace = clusterControllerLeaseRenewalGrace
	}
	guardCtx, cancel := context.WithCancelCause(parent)
	heartbeatCtx, heartbeatCancel := context.WithCancel(guardCtx)
	guard := &clusterControllerLeaseGuard{
		ctx: guardCtx, cancel: cancel, heartbeatCancel: heartbeatCancel, done: make(chan struct{}),
	}
	type renewal struct {
		started time.Time
		owned   bool
		err     error
	}
	results := make(chan renewal)
	// Only this goroutine calls the transport. The watchdog below never waits
	// for renewal to return, including during shutdown or an unresponsive driver.
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-heartbeatCtx.Done():
				return
			case <-ticker.C:
				if heartbeatCtx.Err() != nil {
					return
				}
				started := time.Now()
				owned, err := renew(heartbeatCtx)
				select {
				case results <- renewal{started: started, owned: owned, err: err}:
				case <-heartbeatCtx.Done():
					return
				}
			}
		}
	}()
	go func() {
		defer close(guard.done)
		defer heartbeatCancel()
		deadline := confirmedAt.Add(renewalGrace)
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		for {
			select {
			case <-guardCtx.Done():
				return
			case <-timer.C:
				guard.fail(fmt.Errorf("%w: renewal deadline exceeded", lost))
				return
			case result := <-results:
				// A delayed result must not revive ownership after the watchdog's
				// deadline, even when the result and timer become ready together.
				if !time.Now().Before(deadline) || (result.err == nil && !result.owned) {
					guard.fail(lost)
					return
				}
				if result.err != nil {
					continue
				}
				// Lease expiry is based on query start, not response arrival.
				deadline = result.started.Add(renewalGrace)
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(time.Until(deadline))
			}
		}
	}()
	return guard
}

func (g *clusterControllerLeaseGuard) fail(err error) {
	g.mu.Lock()
	if g.err == nil {
		g.err = err
	}
	g.mu.Unlock()
	g.cancel(err)
}

func (g *clusterControllerLeaseGuard) Context() context.Context {
	return g.ctx
}

func (g *clusterControllerLeaseGuard) Err() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.err
}

func (g *clusterControllerLeaseGuard) Close() {
	g.cancel(context.Canceled)
	g.heartbeatCancel()
	<-g.done
}

type kubernetesClusterStepRunner struct {
	membership                    *protectedMembership
	protected                     *expansionWriter
	kube                          *kubernetesAPIClient
	controllerHolder              string
	db                            *sql.DB
	namespace                     string
	actionImage                   string
	soak                          time.Duration
	jobPollInterval               time.Duration
	clusterInitAuthorizationGrace time.Duration
	postgresReplicationProbe      func(context.Context, string, int64) (bool, error)
	admissionReplicationRead      clusterAutomaticRecoveryDatabaseRead
	persistRemovalFence           func(context.Context, clusterControllerOperation, clusterRemovalFence) error
	recordOperationSoak           clusterOperationSoakRecorder

	// Set only on the private runner copy for one broker read.
	sourceObservationRejected func(string)
}

func clusterControllerMode() bool {
	if explicitHealthcheckArgMode() {
		return false
	}
	return processArgMatches("borealis-cluster-controller", "cluster-controller") || processRoleMatches("borealis-cluster-controller", "cluster-controller")
}

func runClusterController(ctx context.Context, cfg gatewayConfig) error {
	if cfg.protected != nil {
		return errBootstrapPassive
	}
	return runClusterControllerWithStartup(ctx, cfg, nil)
}

// Only the existing controller selects nil. There is no environment flag to
// promote a bootstrap controller, or to opt out of an unfinished handoff.
func runClusterControllerWithStartup(ctx context.Context, cfg gatewayConfig, startup *initialControllerStartup) error {
	operatorStore, closeStore, err := startup.openStore(cfg)
	if err != nil {
		return err
	}
	defer closeStore()
	store, ok := operatorStore.(*postgresOperatorStore)
	if !ok {
		return errors.New("cluster controller requires PostgreSQL operation store")
	}
	var kube *kubernetesAPIClient
	if startup != nil {
		kube = startup.kube
	}
	if kube == nil {
		kube, err = newInClusterKubernetesAPIClient()
		if err != nil {
			return err
		}
	}
	if cfg.protected != nil {
		client := *kube.httpClient
		if client.Transport == nil {
			client.Transport = http.DefaultTransport
		}
		client.Transport = protectedControlHTTP{client.Transport, cfg.protected.origin}
		kube.httpClient = &client
	}
	hostname, _ := os.Hostname()
	holder := firstText(strings.TrimSpace(os.Getenv("BOREALIS_CLUSTER_CONTROLLER_ID")), strings.TrimSpace(hostname)+"-"+newClusterUUID())
	runner := &kubernetesClusterStepRunner{
		protected:        cfg.protected,
		controllerHolder: holder,
		kube:             kube,
		db:               store.db,
		namespace:        borealisOperatorNamespace(),
		actionImage:      strings.TrimSpace(os.Getenv("BOREALIS_CLUSTER_ACTION_IMAGE")),
		soak:             envDurationSeconds("BOREALIS_CLUSTER_MIN_READY_SOAK_SECONDS", 30*time.Second),
	}
	controller := &clusterController{startup: startup, store: store, runner: runner, holder: holder, now: time.Now, maxIdleConnections: cfg.DBMaxIdleConns, leaseTransport: &postgresLeaseTransport{dsn: normalizePostgresDriverURL(cfg)}}
	if startup != nil {
		startup.holder = holder
	}

	defer controller.discardSourceStage()
	runner.persistRemovalFence = controller.persistRemovalFence
	runner.recordOperationSoak = controller.recordOperationSoak
	healthServer := controller.healthServer()
	healthServer.BaseContext = func(net.Listener) context.Context { return ctx }
	healthExited := make(chan error, 1)
	go func() {
		err := healthServer.ListenAndServe()
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		healthExited <- err
	}()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = healthServer.Shutdown(shutdownCtx)
	}()
	if !clusterControllerEligible() {
		log.Printf("borealis-cluster-controller running as isolated update candidate")
		select {
		case <-ctx.Done():
			return nil
		case err := <-healthExited:
			return err
		}
	}
	if startup == nil {
		if err := initializeSSHSourceScratch(); err != nil {
			return err
		}
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	log.Printf("borealis-cluster-controller started holder=%s", holder)
	for {
		if startup == nil {
			controller.maintainSSH(ctx)
		}
		if err := controller.runOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("cluster controller reconcile failed: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case err := <-healthExited:
			return err
		case <-ticker.C:
		}
	}
}

func clusterControllerEligible() bool {
	return parseBoolEnvDefault("BOREALIS_CLUSTER_CONTROLLER_ELIGIBLE", true)
}

func (c *clusterController) healthServer() *http.Server {
	mux := http.NewServeMux()
	runner, _ := c.runner.(*kubernetesClusterStepRunner)
	if c.startup != nil && runner != nil && runner.protected != nil {
		mux.HandleFunc("POST "+protectedControllerPath, c.serveProtectedObservation)
	}
	sourceBroker := newClusterSSHSourceBroker(c.store, runner, c.holder, strings.TrimSpace(os.Getenv("BOREALIS_OPERATOR_SECRET")))
	mux.HandleFunc("POST "+clusterSSHSourceBrokerPath, sourceBroker.handle)
	joinBroker := newClusterSSHJoinBroker(c.store, runner, c.holder, strings.TrimSpace(os.Getenv("BOREALIS_OPERATOR_SECRET")))
	mux.HandleFunc("POST "+clusterSSHJoinBrokerPath, joinBroker.handle)
	mux.HandleFunc("POST /internal/cluster/k3s-join-result", joinBroker.deliveries.handle)
	identityBroker := newClusterExistingIdentityBroker(c, runner, strings.TrimSpace(os.Getenv("BOREALIS_OPERATOR_SECRET")))
	mux.HandleFunc("POST "+clusterExistingIdentityBrokerPath, identityBroker.handle)
	custodyBroker := newClusterExistingIdentityCustodyBroker(c, runner, strings.TrimSpace(os.Getenv("BOREALIS_OPERATOR_SECRET")))
	mux.HandleFunc("POST "+clusterExistingIdentityCustodyPath, custodyBroker.handle)
	prejoinCustodyBroker := newClusterSSHPrejoinCustodyBroker(c.store, runner, c.holder, strings.TrimSpace(os.Getenv("BOREALIS_OPERATOR_SECRET")))
	mux.HandleFunc("POST "+clusterSSHPrejoinCustodyPath, prejoinCustodyBroker.handle)
	vipBroker := newClusterSSHVIPBroker(c.store, runner, c.holder, strings.TrimSpace(os.Getenv("BOREALIS_OPERATOR_SECRET")))
	mux.HandleFunc("POST "+clusterSSHVIPStartPath, vipBroker.start)
	mux.HandleFunc("POST "+clusterSSHVIPCheckPath, vipBroker.check)
	mux.HandleFunc("GET /startup", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /live", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, request *http.Request) {
		ctx, cancel := context.WithTimeout(request.Context(), 2*time.Second)
		defer cancel()
		if err := c.store.db.PingContext(ctx); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "reason": "operation_store_unavailable"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	return &http.Server{Addr: net.JoinHostPort("0.0.0.0", envDefault("BOREALIS_CLUSTER_CONTROLLER_PORT", "8090")), Handler: c.startup.protect(mux),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 40 * time.Second, IdleTimeout: 15 * time.Second, MaxHeaderBytes: 16 << 10}
}

func (c *clusterController) runOnce(ctx context.Context) (result error) {
	defer func() {
		if result != nil {
			c.returnSoak = automaticReturnSoak{}
		}
	}()
	if c.startup != nil {
		if c.startup.syncInitial != nil {
			if err := c.startup.syncInitial(ctx, c); err != nil {
				return err
			}
		}
		stage, err := c.startup.stage(ctx)
		if err != nil || !stage.sealed {
			return err
		}
		if !stage.completed {
			// Pending startup takes at most one guarded action per tick. There
			// is no background renewal racing the journal or outliving its Pod.
			pending, cancel := context.WithTimeout(ctx, clusterControllerLeaseRenewalGrace)
			defer cancel()
			return c.startup.reconcile(pending, c, stage.claimed)
		}
	}
	owned, err := c.acquireLease(ctx)
	if err != nil || !owned {
		c.returnSoak = automaticReturnSoak{}
		controllerErr := c.discardSourceStage()
		return errors.Join(err, controllerErr)
	}
	confirmedAt := time.Now()
	if confirmed := c.leaseConfirmedAt.Load(); confirmed != nil {
		confirmedAt = *confirmed
	}
	renew := c.acquireLease
	var renewed chan struct{}
	if c.startup != nil && c.startup.refreshGrant != nil {
		renewed = make(chan struct{}, 1)
		renew = func(ctx context.Context) (bool, error) {
			owned, err := c.acquireLease(ctx)
			if owned && err == nil {
				select {
				case renewed <- struct{}{}:
				default:
				}
			}
			return owned, err
		}
	}
	leaseGuard := startOwnershipLeaseGuard(ctx, c.leaseRenewInterval, clusterControllerLeaseRenewalGrace, confirmedAt, errClusterControllerLeaseLost, renew)
	// Standbys may still hold idle operation-store sockets to the former
	// primary. Discard those before beginning work under newly acquired lease.
	c.store.db.SetMaxIdleConns(0)
	c.store.db.SetMaxIdleConns(c.maxIdleConnections)
	defer leaseGuard.Close()
	runCtx := leaseGuard.Context()
	if c.startup != nil {
		stage, err := c.startup.stage(runCtx)
		if err != nil || !stage.sealed {
			return err
		}
		if !stage.completed {
			return errBootstrapPassive
		}
		if handled, err := c.advanceProtectedPair(runCtx); handled || err != nil {
			return err
		}
		if handled, err := c.advanceProtectedUpdate(runCtx, leaseGuard); handled || err != nil {
			return err
		}
		if err := c.startup.refresh(runCtx); err != nil {
			return err
		}
		if !c.startup.serving(runCtx) {
			return errBootstrapPassive
		}
		if !c.scratchReady {
			if err := initializeSSHSourceScratch(); err != nil {
				return err
			}
			c.scratchReady = true
		}
		// Long-running ordinary work must not depend on the next outer
		// reconciliation tick for a fresh grant. Never run during expansion.
		stop := c.startup.keepCurrent(runCtx, renewed)
		defer stop()
		c.maintainSSH(runCtx)
	}
	if clusterbootstrap.IsPairExecutor() {
		return c.runReservedPair(runCtx)
	}
	if err := c.pruneSourceStage(runCtx); err != nil {
		return err
	}
	if err := c.reconcileAdmissions(runCtx); err != nil {
		return err
	}
	if now := c.now().UTC().Unix(); now-c.lastPrune.Load() >= int64(time.Hour/time.Second) {
		if runner, ok := c.runner.(*kubernetesClusterStepRunner); ok {
			if pruneErr := runner.pruneDailyCNPGBackups(runCtx, 14); pruneErr != nil {
				log.Printf("cluster snapshot retention reconcile failed: %v", pruneErr)
			} else {
				c.lastPrune.Store(now)
			}
		}
	}
	if runner, ok := c.runner.(*kubernetesClusterStepRunner); ok {
		c.observeRuntimeRoles(runCtx, runner)
		c.observeCustomResources(runCtx, runner)
		suspect, incident := c.observeMemberInfrastructure(runCtx, runner)
		var maintenanceErr error
		switch {
		case incident != "":
			maintenanceErr = c.reconcileAutomaticNodeIsolation(runCtx, runner, incident)
		default:
			c.returnSoak = automaticReturnSoak{}
			maintenanceErr = c.reconcileAutomaticIsolation(runCtx, runner, suspect)
		}
		if maintenanceErr != nil {
			c.returnSoak = automaticReturnSoak{}
			if message := maintenanceErr.Error(); message != c.lastIsolationError {
				log.Printf("automatic Engine maintenance pending: %s", message)
				c.lastIsolationError = message
			}
		} else {
			c.lastIsolationError = ""
		}
		if incident == "" && suspect == "" && c.now().Sub(c.lastDeferredAgentCheck) >= 30*time.Second {
			c.lastDeferredAgentCheck = c.now()
			err := c.confirmDeferredAgentPaths(runCtx, runner)
			if err != nil && err.Error() != c.lastDeferredAgentError {
				c.lastDeferredAgentError = err.Error()
				log.Printf("post-return Agent confirmation pending: %v", err)
			} else if err == nil {
				c.lastDeferredAgentError = ""
			}
		}
		if recovered, recoveryErr := c.reconcileLostHMRNode(runCtx, runner); recoveryErr != nil || recovered {
			return recoveryErr
		}
		if runner.kube != nil {
			if handled, err := c.reconcileClusterExistingIdentityMutation(runCtx, runner.kube.getJSON); handled || err != nil {
				return err
			}
		}
	}
	operation, ok, err := c.claimOperation(runCtx)
	if err != nil || !ok {
		return err
	}
	if operation.Kind == "node_maintenance" && operation.CurrentStep == maintenanceRestoreWithdrawal {
		return c.withdrawFailedMaintenanceRestore(runCtx, operation)
	}
	// Old queued or interrupted entry may predate the API/store gate. Fail it
	// through normal recovery state before creating intent or running any step.
	if operation.Kind == "hmr_start" {
		return c.failOperation(runCtx, operation, errClusterHMREntryDisabled)
	}
	if runner, ok := c.runner.(*kubernetesClusterStepRunner); ok {
		if err := runner.recordClusterIntent(runCtx, operation, clusterControllerStep{Name: operation.CurrentStep, NodeID: operation.TargetNodeID}); err != nil {
			// Cluster enablement installs CRDs during foundation step. Until then,
			// PostgreSQL remains authoritative and later reconciliation creates CR.
			if operation.Kind != "cluster_enable" {
				return err
			}
		}
	}
	if operation.Kind == "ssh_onboarding" {
		if operation.CurrentStep == clusterActivateMemberBoot {
			return c.activateAdmittedMemberBoot(runCtx, operation)
		}
		if textInSet(operation.CurrentStep, "apply_membership", "verify_quorum") {
			return c.runSSHPreparedAdmissionParent(runCtx, operation)
		}
		var observe func(context.Context, string, any) error
		if runner, ok := c.runner.(*kubernetesClusterStepRunner); ok && runner.kube != nil {
			observe = runner.kube.getJSON
		}
		if textInSet(operation.CurrentStep, "preflight", clusterSSHInspectionOperationStep) {
			return c.runSSHInspectionParent(runCtx, operation, observe)
		}
		if operation.CurrentStep == clusterSSHIdentityRecoveryOperationStep {
			return c.runSSHIdentityRecoveryParent(runCtx, operation, observe)
		}
		return c.runSSHPreparationParent(runCtx, operation, observe)
	}
	return c.runOperationStep(runCtx, leaseGuard, operation)
}

func (c *clusterController) runOperationStep(runCtx context.Context, leaseGuard *clusterControllerLeaseGuard, operation clusterControllerOperation) error {
	u, protected := runCtx.Value(privateUpdateKey{}).(*privateUpdate)
	fail := func(err error) error {
		if protected {
			return errors.Join(errExpansionHeld, err)
		} // retain the checkpoint on an uncertain effect
		return c.failOperation(runCtx, operation, err)
	}
	nodes, err := c.activeNodes(runCtx)
	if err != nil {
		if cause := context.Cause(runCtx); cause != nil {
			return cause
		}
		return fail(err)
	}
	if protected && !u.target(operation, nodes) {
		return errExpansionHeld
	}
	steps, err := clusterOperationSteps(operation, nodes)
	if err != nil {
		return fail(err)
	}
	stepIndex := -1
	for i := range steps {
		if steps[i].Name == operation.CurrentStep {
			stepIndex = i
			break
		}
	}
	if stepIndex < 0 {
		return fail(fmt.Errorf("recorded operation step %q is not valid for current operation state", operation.CurrentStep))
	}
	step := steps[stepIndex]
	stepCtx, cancel := context.WithTimeout(runCtx, clusterControllerStepTimeout(step.Name))
	err = c.runner.Run(stepCtx, operation, step, nodes)
	cancel()
	if leaseErr := leaseGuard.Err(); leaseErr != nil {
		return leaseErr
	}
	if cause := context.Cause(runCtx); cause != nil {
		return cause
	}
	if err != nil {
		return fail(fmt.Errorf("%s: %w", step.Name, err))
	}
	nextStep, err := nextClusterOperationStep(operation, steps, stepIndex)
	if err != nil {
		return fail(err)
	}
	if protected {
		if err := u.checkpoint(runCtx, operation, nextStep == ""); err != nil {
			return err
		}
	}
	if nextStep == "" {
		return c.completeOperation(runCtx, operation, nodes)
	}
	return c.advanceOperation(runCtx, operation, nextStep)
}

func nextClusterOperationStep(operation clusterControllerOperation, steps []clusterControllerStep, currentIndex int) (string, error) {
	if currentIndex < 0 || currentIndex >= len(steps) {
		return "", errors.New("current operation step index is invalid")
	}
	if currentIndex+1 == len(steps) {
		return "", nil
	}
	if steps[currentIndex].Name != "preflight" {
		return steps[currentIndex+1].Name, nil
	}
	resumeStep := cleanText(operation.Payload["retry_resume_step"])
	if resumeStep == "" {
		return steps[currentIndex+1].Name, nil
	}
	for index := currentIndex + 1; index < len(steps); index++ {
		if steps[index].Name == resumeStep {
			return resumeStep, nil
		}
	}
	return "", fmt.Errorf("recorded retry resume step %q is not valid for current operation state", resumeStep)
}

func (c *clusterController) observeRuntimeRoles(ctx context.Context, runner *kubernetesClusterStepRunner) {
	err := c.reconcileRuntimeRoles(ctx, runner)
	if err == nil {
		if c.lastRuntimeRoleObservation != "" {
			log.Printf("cluster runtime role observation recovered")
			c.lastRuntimeRoleObservation = ""
		}
		return
	}
	message := err.Error()
	if message != c.lastRuntimeRoleObservation {
		log.Printf("cluster runtime role observation pending: %v", err)
		c.lastRuntimeRoleObservation = message
	}
}

func (c *clusterController) observeCustomResources(ctx context.Context, runner *kubernetesClusterStepRunner) {
	now := c.now().UTC().Unix()
	if now-c.lastCustomResourceSync.Load() < 10 {
		return
	}
	err := c.reconcileCustomResources(ctx, runner, now)
	if err == nil {
		c.lastCustomResourceSync.Store(now)
		if c.lastCustomResourceError != "" {
			log.Printf("cluster custom-resource reconciliation recovered")
			c.lastCustomResourceError = ""
		}
		return
	}
	message := err.Error()
	if message != c.lastCustomResourceError {
		log.Printf("cluster custom-resource reconciliation pending: %v", err)
		c.lastCustomResourceError = message
	}
}

func (c *clusterController) observeMemberInfrastructure(ctx context.Context, runner *kubernetesClusterStepRunner) (suspect, incident string) {
	nodes, err := c.activeNodes(ctx)
	if err == nil && len(nodes) == int(clusterSharedArtifactReplicaCount) {
		// Keep cluster DNS available even when the Engine hosting its first Pod
		// disappears. Native Deployment reconciliation continues without SQL.
		now := c.now()
		if now.Sub(c.lastDNSCheck) >= time.Minute {
			c.lastDNSCheck = now
			dnsErr := runner.ensureClusterDNSReplicas(ctx)
			if dnsErr != nil && dnsErr.Error() != c.lastDNSError {
				c.lastDNSError = dnsErr.Error()
				log.Printf("cluster DNS replication pending: %v", dnsErr)
			} else if dnsErr == nil && c.lastDNSError != "" {
				c.lastDNSError = ""
				log.Print("cluster DNS replication recovered")
			}
		}

		for _, node := range nodes {
			if id, ok := strings.CutPrefix(node.DrainReason, "automatic_recovery:"); ok && vipScopeUUID(id) && node.ApplicationState == "drained" {
				incident = id
			}
		}
		for _, node := range nodes {
			ready, readyErr := runner.nodeReady(ctx, node.Name)
			if readyErr != nil {
				err = readyErr
				break
			}
			if !ready {
				suspect = node.ID
				err = fmt.Errorf("full shared artifact replica reconciliation paused while %s is unavailable", node.Name)
				break
			}
		}
		if err == nil {
			err = runner.reconcileSharedArtifactStorage(ctx, nodes)
		}
	}
	if err == nil {
		if c.lastSharedArtifactError != "" {
			log.Printf("cluster shared artifact storage reconciliation recovered")
			c.lastSharedArtifactError = ""
		}
		return suspect, incident
	}
	message := err.Error()
	if message != c.lastSharedArtifactError {
		log.Printf("cluster shared artifact storage reconciliation pending: %v", err)
		c.lastSharedArtifactError = message
	}
	return suspect, incident
}

// xmin distinguishes an operator operation that started and finished during the
// native reads even if the visible cluster state returned to its prior values.
type clusterRuntimeRoleSnapshot struct {
	revision, status, config, activeOperation, hmrState string
	enabled                                             int
}

func (c *clusterController) reconcileRuntimeRoles(ctx context.Context, runner *kubernetesClusterStepRunner) error {
	var s clusterRuntimeRoleSnapshot
	var state clusterControllerState
	query := `SELECT xmin::text,enabled,status,config_json,COALESCE(active_operation_id,''),hmr_state`
	fields := []any{&s.revision, &s.enabled, &s.status, &s.config, &s.activeOperation, &s.hmrState}
	if runner.protected != nil {
		query += `,cluster_id,active_size,desired_size,coalesce(control_plane_vip,''),coalesce(edge_vip,''),baseline_release,baseline_sha`
		fields = append(fields, &state.ClusterID, &state.ActiveSize, &state.DesiredSize, &state.ControlPlaneVIP, &state.EdgeVIP, &state.BaselineRelease, &state.BaselineSHA)
	}
	if err := c.store.db.QueryRowContext(ctx, query+` FROM engine.cluster_state WHERE id=1`).Scan(fields...); err != nil {
		return err
	}
	if s.enabled != 1 {
		return nil
	}
	nodes, err := c.activeNodes(ctx)
	if err != nil {
		return err
	}
	if runner.protected != nil {
		state.Enabled, state.Status, state.Config, state.ActiveOperation, state.HMRState = true, s.status, parseClusterJSON(s.config), s.activeOperation, s.hmrState
	}
	owners, err := runner.runtimeRoleOwners(ctx, c.store.db, c.now().UTC().Unix(), state, nodes)
	if err != nil {
		return err
	}
	kubernetesNodes := make(map[string]map[string]any, len(nodes))
	for _, node := range nodes {
		var payload map[string]any
		if err := runner.kube.getJSON(ctx, "/api/v1/nodes/"+node.Name, &payload); err != nil {
			return err
		}
		kubernetesNodes[node.Name] = payload
	}
	databaseRuntime, err := runner.runtimeDatabaseState(ctx, int64(len(nodes)))
	if err != nil {
		return err
	}
	if err := c.persistRuntimeRoles(ctx, s, nodes, kubernetesNodes, owners, databaseRuntime); err != nil {
		return err
	}
	for _, node := range nodes {
		if err := runner.reconcileNodeRuntime(ctx, node, kubernetesNodes[node.Name], c.now().UTC().Unix()); err != nil {
			return err
		}
	}
	return nil
}

func (c *clusterController) persistRuntimeRoles(ctx context.Context, s clusterRuntimeRoleSnapshot, nodes []clusterControllerNode, kubernetesNodes map[string]map[string]any, owners map[string]string, databaseRuntime map[string]any) error {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := c.requireLeaseOwnership(ctx, tx); err != nil {
		return err
	}
	if err := checkClusterAutomaticRecoveryLease(ctx, tx, c.holder); err != nil {
		return err
	}
	var revision string
	if err := tx.QueryRowContext(ctx, `SELECT xmin::text FROM engine.cluster_state WHERE id=1 FOR UPDATE`).Scan(&revision); err != nil {
		return err
	}
	if revision != s.revision {
		return fmt.Errorf("%w: cluster operation state changed during runtime observation", errClusterConflict)
	}
	currentNodes, err := readClusterActiveNodes(ctx, tx, true)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(currentNodes, nodes) {
		return fmt.Errorf("%w: members changed during runtime observation", errClusterConflict)
	}
	runtimeDrainObserved := false
	for index, node := range nodes {
		if node.ApplicationState == "drained" && node.DrainReason == "k3s_restart_label_drift" {
			runtimeDrainObserved = true
		}
		if updated, changed := clusterObservedDrainTransition(node, kubernetesNodes[node.Name], s.activeOperation == "" && s.hmrState == "inactive"); changed {
			result, err := tx.ExecContext(ctx, `UPDATE engine.cluster_nodes SET application_state='drained',drain_reason=$1,updated_at=$2
				WHERE id=$3 AND node_name=$4 AND membership_state='Active' AND application_state='active' AND COALESCE(drain_reason,'')=''`,
				updated.DrainReason, c.now().UTC().Unix(), node.ID, node.Name)
			if err != nil {
				return err
			}
			count, err := result.RowsAffected()
			if err != nil || count != 1 {
				return fmt.Errorf("%w: member changed during drain observation", errClusterConflict)
			}
			node = updated
			runtimeDrainObserved = true
		}
		if node.Roles == nil {
			node.Roles = map[string]any{}
		}
		before := marshalClusterJSON(node.Roles)
		for role, owner := range owners {
			node.Roles[role] = owner != "" && owner == node.Name
		}
		after := marshalClusterJSON(node.Roles)
		if before != after {
			if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_nodes SET roles_json=$1,updated_at=$2 WHERE id=$3`, after, c.now().UTC().Unix(), node.ID); err != nil {
				return err
			}
		}
		nodes[index] = node
	}
	config := parseClusterJSON(s.config)
	beforeDatabaseRuntime := marshalClusterJSON(mapStringAny(config["database_runtime"]))
	nextStatus := clusterRuntimeDatabaseStatus(s.status, databaseRuntime)
	if runtimeDrainObserved && s.activeOperation == "" && s.hmrState == "inactive" {
		nextStatus = "Degraded Quorum"
	}
	if beforeDatabaseRuntime != marshalClusterJSON(databaseRuntime) || nextStatus != s.status {
		if _, err := tx.ExecContext(ctx, clusterRuntimeDatabaseUpdateSQL, nextStatus, marshalClusterJSON(databaseRuntime), c.now().UTC().Unix()); err != nil {
			return err
		}
	}
	if err := checkClusterAutomaticRecoveryLease(ctx, tx, c.holder); err != nil {
		return err
	}
	return tx.Commit()
}

func clusterObservedDrainTransition(node clusterControllerNode, kubernetesNode map[string]any, steadyState bool) (clusterControllerNode, bool) {
	observed := cleanText(nestedMap(nestedMap(kubernetesNode, "metadata"), "labels")["borealis.io/application-state"])
	if !steadyState || node.ApplicationState != "active" || observed != "drained" {
		return node, false
	}
	node.ApplicationState = "drained"
	node.DrainReason = "k3s_restart_label_drift"
	return node, true
}

func (r *kubernetesClusterStepRunner) runtimeDatabaseState(ctx context.Context, activeSize int64) (map[string]any, error) {
	path := fmt.Sprintf("/apis/postgresql.cnpg.io/v1/namespaces/%s/clusters/borealis-postgres", r.namespace)
	var cluster map[string]any
	if err := r.kube.getJSON(ctx, path, &cluster); err != nil {
		return nil, err
	}
	state := clusterDatabaseRuntimeState(cluster, activeSize)
	// CNPG expands before the two joining Engines are admitted. During
	// that interval the admission workflow owns the stronger WAL barrier.
	// Do not feed a second sender observation into preparation authority.
	if activeSize == 3 && state["configured_instances"] == int64(3) {
		// One bounded primary observation per role refresh. A Ready Pod can be
		// stuck on an old timeline even while CNPG reports a healthy cluster.
		rows, err := readClusterAutomaticRecoveryDatabaseSQL(ctx, r.db)
		if err != nil {
			rows = nil
		}
		observeRuntimeReplication(state, nestedMap(cluster, "status"), rows)
	}
	return state, nil
}

// Runtime display tracks streaming membership and synchronous coverage. Unlike
// the admission barrier it does not require every flush to match a moving WAL tip.
func observeRuntimeReplication(state, status map[string]any, rows []clusterAutomaticRecoveryDatabaseRow) {
	primary := cleanText(status["currentPrimary"])
	members := nestedMap(status, "instancesReportedState")
	writer := cleanText(nestedMap(members, primary)["ip"])
	peers := make(map[string]string)
	for name, value := range members {
		if name != primary && clusterSSHStorageInstanceRE.MatchString(name) {
			peers[name] = cleanText(mapStringAny(value)["ip"])
		}
	}
	streaming, synchronous := 0, false
	if len(members) == 3 && len(peers) == 2 && clusterSSHStorageInstanceRE.MatchString(primary) && recoveryApplicationIP(writer) {
		names := make([]string, 0, 2)
		for name := range peers {
			names = append(names, name)
		}
		seen := map[string]bool{writer: true}
		for _, row := range rows {
			if row.Recovery || !row.Server.Valid || row.Server.String != writer || !row.Commit.Valid || row.Commit.String != "on" ||
				!row.Standbys.Valid || !recoveryDatabaseStandbyPolicy(row.Standbys.String, primary, names[0], names[1]) ||
				!row.Application.Valid || !row.Client.Valid || !recoveryApplicationIP(row.Client.String) ||
				peers[row.Application.String] != row.Client.String || seen[row.Client.String] ||
				!row.State.Valid || row.State.String != "streaming" || !row.Sync.Valid || !textInSet(row.Sync.String, "quorum", "async") || !row.Flush.Valid {
				continue
			}
			seen[row.Client.String] = true
			streaming++
			synchronous = synchronous || row.Sync.String == "quorum"
		}
	}
	state["durability_quorum"] = state["durability_quorum"] == true && synchronous
	state["fully_ready"] = state["fully_ready"] == true && synchronous && streaming == 2 && len(rows) == 2
	if state["fully_ready"] == false && state["phase"] == "Cluster in healthy state" {
		state["phase"] = "Waiting for two verified streaming standbys and synchronous replication"
	}
}

func clusterDatabaseRuntimeState(cluster map[string]any, activeSize int64) map[string]any {
	spec := nestedMap(cluster, "spec")
	status := nestedMap(cluster, "status")
	configured := coerceInt64(spec["instances"])
	if configured == 0 {
		configured = coerceInt64(status["instances"])
	}
	if configured == 0 {
		configured = activeSize
	}
	ready := coerceInt64(status["readyInstances"])
	requiredReady := int64(1)
	acknowledgements := int64(0)
	if configured > 1 {
		requiredReady = 2
		acknowledgements = 1
	}
	return map[string]any{
		"configured_instances":          configured,
		"ready_instances":               ready,
		"required_ready_for_durability": requiredReady,
		"synchronous_acknowledgements":  acknowledgements,
		"durability_quorum":             ready >= requiredReady,
		"fully_ready":                   configured > 0 && ready == configured,
		"phase":                         cleanText(status["phase"]),
		"primary_pod":                   cleanText(status["currentPrimary"]),
	}
}

const clusterRuntimeDatabaseUpdateSQL = `UPDATE engine.cluster_state SET status=$1,config_json=jsonb_set(COALESCE(NULLIF(config_json,''),'{}')::jsonb,'{database_runtime}',$2::jsonb,true)::text,updated_at=$3 WHERE id=1`

func clusterRuntimeDatabaseStatus(current string, database map[string]any) string {
	if current != "Healthy" && current != "Degraded Database" {
		return current
	}
	fullyReady, _ := database["fully_ready"].(bool)
	durabilityQuorum, _ := database["durability_quorum"].(bool)
	if !fullyReady || !durabilityQuorum {
		return "Degraded Database"
	}
	return "Healthy"
}

func (c *clusterController) reconcileCustomResources(ctx context.Context, runner *kubernetesClusterStepRunner, observedAt int64) error {
	state, admissions, operations, err := c.customResourceSnapshot(ctx)
	if err != nil || !state.Enabled {
		return err
	}
	if err := runner.reconcileClusterResource(ctx, state, observedAt); err != nil {
		return err
	}
	for _, admission := range admissions {
		if err := runner.reconcileAdmissionResource(ctx, admission, observedAt); err != nil {
			return err
		}
	}
	for _, operation := range operations {
		if err := runner.reconcileOperationResource(ctx, operation, observedAt); err != nil {
			return err
		}
	}
	return nil
}

func (c *clusterController) customResourceSnapshot(ctx context.Context) (clusterControllerState, []clusterControllerAdmission, []clusterControllerOperationResource, error) {
	conn, err := c.store.db.Conn(ctx)
	if err != nil {
		return clusterControllerState{}, nil, nil, err
	}
	var state clusterControllerState
	var enabled int64
	var configJSON string
	err = conn.QueryRowContext(ctx, `
		SELECT cluster_id,enabled,status,active_size,desired_size,
		       COALESCE(control_plane_vip,''),COALESCE(edge_vip,''),
		       COALESCE(baseline_release,''),COALESCE(baseline_sha,''),
		       hmr_state,COALESCE(hmr_node_id,''),COALESCE(active_operation_id,''),config_json
		  FROM engine.cluster_state WHERE id=1
	`).Scan(
		&state.ClusterID,
		&enabled,
		&state.Status,
		&state.ActiveSize,
		&state.DesiredSize,
		&state.ControlPlaneVIP,
		&state.EdgeVIP,
		&state.BaselineRelease,
		&state.BaselineSHA,
		&state.HMRState,
		&state.HMRNodeID,
		&state.ActiveOperation,
		&configJSON,
	)
	if errors.Is(err, sql.ErrNoRows) {
		conn.Close()
		return clusterControllerState{}, nil, nil, nil
	}
	if err != nil {
		conn.Close()
		return clusterControllerState{}, nil, nil, err
	}
	state.Enabled = enabled == 1
	if !state.Enabled {
		conn.Close()
		return state, nil, nil, nil
	}

	admissionRows, err := conn.QueryContext(ctx, `
		SELECT id,node_name,hostname,management_ip,architecture,os_version,state,
		       COALESCE(approved_by,''),COALESCE(approved_at,0)
		  FROM engine.cluster_admissions ORDER BY updated_at DESC LIMIT 25
	`)
	if err != nil {
		conn.Close()
		return clusterControllerState{}, nil, nil, err
	}
	admissions := make([]clusterControllerAdmission, 0, 3)
	for admissionRows.Next() {
		var admission clusterControllerAdmission
		if err := admissionRows.Scan(
			&admission.ID,
			&admission.NodeName,
			&admission.Hostname,
			&admission.ManagementIP,
			&admission.Architecture,
			&admission.OSVersion,
			&admission.State,
			&admission.ApprovedBy,
			&admission.ApprovedAt,
		); err != nil {
			admissionRows.Close()
			conn.Close()
			return clusterControllerState{}, nil, nil, err
		}
		admissions = append(admissions, admission)
	}
	if err := admissionRows.Err(); err != nil {
		admissionRows.Close()
		conn.Close()
		return clusterControllerState{}, nil, nil, err
	}
	admissionRows.Close()

	operationRows, err := conn.QueryContext(ctx, `
		SELECT id,kind,state,current_step,COALESCE(target_node_id,''),
		       COALESCE(target_release,''),COALESCE(target_sha,''),COALESCE(error_text,''),attempt
		  FROM engine.cluster_operations ORDER BY updated_at DESC LIMIT 25
	`)
	if err != nil {
		conn.Close()
		return clusterControllerState{}, nil, nil, err
	}
	operations := make([]clusterControllerOperationResource, 0, 25)
	for operationRows.Next() {
		var resource clusterControllerOperationResource
		if err := operationRows.Scan(
			&resource.Operation.ID,
			&resource.Operation.Kind,
			&resource.Operation.State,
			&resource.Operation.CurrentStep,
			&resource.Operation.TargetNodeID,
			&resource.Operation.TargetRelease,
			&resource.Operation.TargetSHA,
			&resource.ErrorText,
			&resource.Operation.Attempt,
		); err != nil {
			operationRows.Close()
			conn.Close()
			return clusterControllerState{}, nil, nil, err
		}
		operations = append(operations, resource)
	}
	if err := operationRows.Err(); err != nil {
		operationRows.Close()
		conn.Close()
		return clusterControllerState{}, nil, nil, err
	}
	operationRows.Close()
	if err := conn.Close(); err != nil {
		return clusterControllerState{}, nil, nil, err
	}
	state.Config = parseClusterJSON(configJSON)
	return state, admissions, operations, nil
}

func (c *clusterController) reconcileLostHMRNode(ctx context.Context, runner *kubernetesClusterStepRunner) (bool, error) {
	conn, err := c.store.db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	var state, targetID string
	if err := conn.QueryRowContext(ctx, `SELECT hmr_state,COALESCE(hmr_node_id,'') FROM engine.cluster_state WHERE id=1`).Scan(&state, &targetID); errors.Is(err, sql.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if state != "active" && state != "recovering" {
		return false, nil
	}
	var targetName string
	if err := conn.QueryRowContext(ctx, `SELECT node_name FROM engine.cluster_nodes WHERE id=$1 AND membership_state='Active'`, targetID).Scan(&targetName); err != nil {
		return false, err
	}
	if state == "active" {
		ready, err := runner.nodeReady(ctx, targetName)
		if err != nil {
			return false, err
		}
		if ready && runner.verifyReadyEndpointsForNode(ctx, targetName) != nil {
			ready = false
		}
		if ready {
			return false, nil
		}
		if _, err := conn.ExecContext(ctx, `UPDATE engine.cluster_state SET hmr_state='recovering',status='HMR Recovery',updated_at=$1 WHERE id=1 AND hmr_state='active'`, c.now().UTC().Unix()); err != nil {
			return false, err
		}
	}
	nodes, err := c.activeNodes(ctx)
	if err != nil {
		return true, err
	}
	standby := make([]clusterControllerNode, 0, len(nodes)-1)
	for _, node := range nodes {
		if node.ID != targetID {
			standby = append(standby, node)
		}
	}
	if len(standby) == 0 {
		return true, errors.New("HMR target is unavailable and no standby node can restore production")
	}
	if err := runner.patchNodeLabels(ctx, targetName, map[string]string{"borealis.io/application-state": "drained", "borealis.io/hmr-target": "false"}); err != nil {
		return true, err
	}
	if err := runner.setNodeRoleEligibility(ctx, targetName, false); err != nil {
		return true, err
	}
	roleNode := standby[0]
	if err := runner.ensurePostgresPrimaryOnNode(ctx, roleNode.Name); err != nil {
		return true, err
	}
	recovery := clusterControllerOperation{ID: newClusterUUID(), Kind: "hmr_recover", TargetNodeID: roleNode.ID}
	var restoredOwners []string
	for _, node := range standby {
		if err := runner.patchNodeLabels(ctx, node.Name, map[string]string{
			"borealis.io/application-state": "drained",
			"borealis.io/hmr-target":        "false",
		}); err != nil {
			return true, err
		}
		step := clusterControllerStep{Name: "hmr-recovery:" + node.ID, NodeID: node.ID}
		if err := runner.nodeActionJob(ctx, recovery, clusterControllerStep{Name: step.Name + ":prepare", NodeID: node.ID}, node, "PrepareApplicationRestore"); err != nil {
			return true, err
		}
		if err := runner.nodeActionJob(ctx, recovery, clusterControllerStep{Name: step.Name + ":health", NodeID: node.ID}, node, "InspectHealth"); err != nil {
			return true, err
		}
		if err := runner.minimumReadySoak(ctx, node.Name); err != nil {
			return true, err
		}
		if err := runner.setNodeRoleEligibility(ctx, node.Name, true); err != nil {
			return true, err
		}
		if err := runner.nodeActionJob(ctx, recovery, clusterControllerStep{Name: step.Name + ":role-health", NodeID: node.ID}, node, "InspectHealth"); err != nil {
			return true, err
		}
		if err := runner.minimumReadySoak(ctx, node.Name); err != nil {
			return true, err
		}
		if err := runner.nodeActionJob(ctx, recovery, clusterControllerStep{Name: step.Name + ":activate", NodeID: node.ID}, node, "ExitApplicationDrain"); err != nil {
			return true, err
		}
		restoredOwners = append(restoredOwners, node.Name)
	}
	target := clusterNodeByID(nodes, targetID)
	if target.ID == "" {
		return true, errors.New("lost HMR target disappeared from active membership")
	}
	targetReady, err := runner.nodeReady(ctx, targetName)
	if err != nil {
		return true, err
	}
	if targetReady {
		targetRecovery := recovery
		targetRecovery.TargetNodeID = targetID
		targetRecovery.Payload = map[string]any{"reason": "hmr_target_lost"}
		step := clusterControllerStep{Name: "hmr-recovery:" + targetID + ":fence-rejoined-target", NodeID: targetID}
		if err := runner.nodeActionJob(ctx, targetRecovery, step, target, "EnterApplicationDrain"); err != nil {
			return true, err
		}
	}
	if err := runner.setNodeRoleEligibility(ctx, targetName, false); err != nil {
		return true, err
	}
	if targetReady {
		if err := runner.waitNodeEndpointsWithdrawn(ctx, targetName); err != nil {
			return true, err
		}
	}
	if err := runner.waitVIPAndWireGuardOwnersAwayFrom(ctx, targetName, restoredOwners); err != nil {
		return true, err
	}
	now := c.now().UTC().Unix()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return true, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_nodes SET application_state=CASE WHEN id=$1 THEN 'drained' ELSE 'active' END,drain_reason=CASE WHEN id=$1 THEN 'hmr_target_lost' ELSE NULL END,updated_at=$2 WHERE membership_state='Active'`, targetID, now); err != nil {
		return true, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_state SET hmr_state='inactive',hmr_node_id=NULL,status='Degraded Quorum',updated_at=$1 WHERE id=1`, now); err != nil {
		return true, err
	}
	if err := insertClusterEvent(ctx, tx, "", "", "", "hmr_target_lost_recovered", "succeeded", "Pinned production workloads restored on standby nodes after HMR target loss.", map[string]any{"lost_node_id": targetID, "role_node_id": roleNode.ID}, now); err != nil {
		return true, err
	}
	if err := insertClusterAudit(ctx, tx, "borealis-cluster-controller", "hmr_target_lost_recovery", targetID, "succeeded", map[string]any{"role_node_id": roleNode.ID}, now); err != nil {
		return true, err
	}
	return true, tx.Commit()
}

func clusterControllerStepTimeout(step string) time.Duration {
	switch {
	case strings.HasSuffix(step, ":stage_revision_images"), strings.HasSuffix(step, ":redeploy_revision"), strings.HasSuffix(step, ":promote_candidate"):
		return 65 * time.Minute
	case strings.HasSuffix(step, ":prepare_restore"):
		return 15 * time.Minute
	case step == "hmr_restore_pinned_release", step == "hmr_promote_candidate":
		return 65 * time.Minute
	case strings.HasSuffix(step, ":fetch_release"), strings.HasSuffix(step, ":apply_k3s_upgrade"):
		return 35 * time.Minute
	case step == "apply_cluster_foundation":
		return 95 * time.Minute
	case step == "apply_membership":
		// Pair admission runs conformance, cold image builds, candidate probes,
		// promotion, and two ready soaks on each joining node in sequence.
		return 3 * time.Hour
	case step == "pre_change_snapshot", step == "migrate_postgres", step == "expand_schema", step == "finalize_schema", step == "prepare_postgres_removal", step == "scale_postgres_membership":
		return 20 * time.Minute
	default:
		return 5 * time.Minute
	}
}

func clusterOperationSteps(operation clusterControllerOperation, nodes []clusterControllerNode) ([]clusterControllerStep, error) {
	base := []clusterControllerStep{{Name: "preflight"}}
	switch operation.Kind {
	case restoreRefreshKind:
		return restoreSteps(operation, nodes)
	case "ssh_onboarding":
		return append(base, clusterControllerStep{Name: clusterSSHInspectionOperationStep}, clusterControllerStep{Name: clusterSSHQualificationStep}), nil
	case "engine_update":
		ordered, err := clusterUpdateNodes(operation, nodes)
		if err != nil {
			return nil, err
		}
		migration := cleanText(clusterCompatibilityMap(operation.Payload["compatibility"])["database_migration"])
		if !textInSet(migration, "none", "expand-contract") {
			return nil, errors.New("Engine update lacks supported database migration contract")
		}
		base = append(base, clusterControllerStep{Name: "pre_change_snapshot"})
		for index, node := range ordered {
			for _, action := range []string{"transfer_roles", "enter_drain", "wait_endpoint_withdrawal", "fetch_release", "stage_revision_images", "redeploy_revision", "inspect_candidate_health", "minimum_candidate_soak", "promote_candidate", "inspect_health", "minimum_ready_soak", "restore_roles", "inspect_role_health", "minimum_role_soak", "exit_drain"} {
				base = append(base, clusterControllerStep{Name: "node:" + node.ID + ":" + action, NodeID: node.ID})
				if migration == "expand-contract" && index == 0 && action == "stage_revision_images" {
					base = append(base, clusterControllerStep{Name: "expand_schema", NodeID: node.ID})
				}
			}
		}
		releaseChannel := clusterReleaseChannel(operation.TargetRelease)
		if migration == "expand-contract" && releaseChannel == "stable" {
			base = append(base, clusterControllerStep{Name: "finalize_schema", NodeID: ordered[0].ID})
		}
		return append(base, clusterControllerStep{Name: "verify_cluster"}), nil
	case "k3s_update":
		ordered, err := clusterUpdateNodes(operation, nodes)
		if err != nil {
			return nil, err
		}
		base = append(base, clusterControllerStep{Name: "pre_change_snapshot"})
		for _, node := range ordered {
			for _, action := range []string{"transfer_roles", "enter_drain", "wait_endpoint_withdrawal", "apply_k3s_upgrade", "wait_k3s_ready", "post_k3s_conformance", "prepare_restore", "inspect_health", "minimum_ready_soak", "restore_roles", "inspect_role_health", "minimum_role_soak", "exit_drain"} {
				base = append(base, clusterControllerStep{Name: "node:" + node.ID + ":" + action, NodeID: node.ID})
			}
		}
		return append(base, clusterControllerStep{Name: "verify_cluster"}), nil
	case "hmr_start":
		if clusterNodeByID(nodes, operation.TargetNodeID).ID == "" {
			return nil, errors.New("HMR target is not an active cluster node")
		}
		return append(base,
			clusterControllerStep{Name: "pre_change_snapshot"},
			clusterControllerStep{Name: "hmr_stage_pinned_release", NodeID: operation.TargetNodeID},
			clusterControllerStep{Name: "hmr_reconcile_vip_placement", NodeID: operation.TargetNodeID},
			clusterControllerStep{Name: "hmr_move_roles", NodeID: operation.TargetNodeID},
			clusterControllerStep{Name: "hmr_drain_standby", NodeID: operation.TargetNodeID},
			clusterControllerStep{Name: "hmr_activate_target", NodeID: operation.TargetNodeID},
			clusterControllerStep{Name: "hmr_verify_target", NodeID: operation.TargetNodeID},
		), nil
	case "hmr_exit":
		targetID := operation.TargetNodeID
		if targetID == "" {
			targetID = cleanText(operation.Payload["hmr_node_id"])
		}
		if clusterNodeByID(nodes, targetID).ID == "" {
			return nil, errors.New("saved HMR target is not an active cluster node")
		}
		steps := append([]clusterControllerStep{}, base...)
		steps = append(steps, clusterControllerStep{Name: "hmr_reconcile_vip_placement", NodeID: targetID})
		standbyID := ""
		for _, node := range nodes {
			if node.ID != targetID {
				if standbyID == "" {
					standbyID = node.ID
				}
				steps = append(steps,
					clusterControllerStep{Name: "node:" + node.ID + ":prepare_restore", NodeID: node.ID},
					clusterControllerStep{Name: "node:" + node.ID + ":inspect_health", NodeID: node.ID},
					clusterControllerStep{Name: "node:" + node.ID + ":minimum_ready_soak", NodeID: node.ID},
					clusterControllerStep{Name: "node:" + node.ID + ":restore_roles", NodeID: node.ID},
					clusterControllerStep{Name: "node:" + node.ID + ":inspect_role_health", NodeID: node.ID},
					clusterControllerStep{Name: "node:" + node.ID + ":minimum_role_soak", NodeID: node.ID},
					clusterControllerStep{Name: "node:" + node.ID + ":exit_drain", NodeID: node.ID},
				)
			}
		}
		if standbyID != "" {
			steps = append(steps, clusterControllerStep{Name: "hmr_move_roles_to_standby", NodeID: standbyID})
		} else {
			steps = append(steps, clusterControllerStep{Name: "hmr_fence_target_roles", NodeID: targetID})
		}
		for _, action := range []string{"enter_drain", "wait_endpoint_withdrawal"} {
			steps = append(steps, clusterControllerStep{Name: "node:" + targetID + ":" + action, NodeID: targetID})
		}
		steps = append(steps,
			clusterControllerStep{Name: "hmr_restore_pinned_release", NodeID: targetID},
			clusterControllerStep{Name: "hmr_inspect_candidate", NodeID: targetID},
			clusterControllerStep{Name: "hmr_candidate_soak", NodeID: targetID},
			clusterControllerStep{Name: "hmr_promote_candidate", NodeID: targetID},
			clusterControllerStep{Name: "hmr_verify_production", NodeID: targetID},
			clusterControllerStep{Name: "node:" + targetID + ":restore_roles", NodeID: targetID},
			clusterControllerStep{Name: "node:" + targetID + ":inspect_role_health", NodeID: targetID},
			clusterControllerStep{Name: "node:" + targetID + ":minimum_role_soak", NodeID: targetID},
			clusterControllerStep{Name: "node:" + targetID + ":exit_drain", NodeID: targetID},
			clusterControllerStep{Name: "verify_cluster"},
		)
		return steps, nil
	case "node_maintenance":
		action := cleanText(operation.Payload["action"])
		if action == "enter" {
			return append(base, clusterControllerStep{Name: "node:" + operation.TargetNodeID + ":reconcile_vip_placement", NodeID: operation.TargetNodeID}, clusterControllerStep{Name: "node:" + operation.TargetNodeID + ":transfer_roles", NodeID: operation.TargetNodeID}, clusterControllerStep{Name: "node:" + operation.TargetNodeID + ":enter_drain", NodeID: operation.TargetNodeID}, clusterControllerStep{Name: "node:" + operation.TargetNodeID + ":wait_endpoint_withdrawal", NodeID: operation.TargetNodeID}), nil
		}
		return append(base,
			clusterControllerStep{Name: "node:" + operation.TargetNodeID + ":reconcile_vip_placement", NodeID: operation.TargetNodeID},
			clusterControllerStep{Name: "node:" + operation.TargetNodeID + ":prepare_restore", NodeID: operation.TargetNodeID},
			clusterControllerStep{Name: "node:" + operation.TargetNodeID + ":inspect_health", NodeID: operation.TargetNodeID},
			clusterControllerStep{Name: "node:" + operation.TargetNodeID + ":minimum_ready_soak", NodeID: operation.TargetNodeID},
			clusterControllerStep{Name: "node:" + operation.TargetNodeID + ":restore_roles", NodeID: operation.TargetNodeID},
			clusterControllerStep{Name: "node:" + operation.TargetNodeID + ":inspect_role_health", NodeID: operation.TargetNodeID},
			clusterControllerStep{Name: "node:" + operation.TargetNodeID + ":minimum_role_soak", NodeID: operation.TargetNodeID},
			clusterControllerStep{Name: "node:" + operation.TargetNodeID + ":exit_drain", NodeID: operation.TargetNodeID},
		), nil
	case "node_remove":
		ordered, err := clusterRemovalNodes(operation, nodes)
		if err != nil {
			return nil, err
		}
		if emergency, _ := operation.Payload["emergency"].(bool); emergency {
			for _, node := range ordered {
				base = append(base,
					clusterControllerStep{Name: "node:" + node.ID + ":delete_member_node", NodeID: node.ID},
					clusterControllerStep{Name: "node:" + node.ID + ":verify_member_removed", NodeID: node.ID},
				)
			}
			return append(base, clusterControllerStep{Name: "scale_postgres_membership"}, clusterControllerStep{Name: "verify_quorum"}), nil
		}
		base = append(base, clusterControllerStep{Name: "pre_change_snapshot"}, clusterControllerStep{Name: "prepare_postgres_removal"})
		for _, node := range ordered {
			for _, action := range []string{"transfer_roles", "enter_drain", "wait_endpoint_withdrawal", "prepare_member_removal", "remove_etcd_membership", "wait_member_fenced", "delete_member_node", "verify_member_removed"} {
				base = append(base, clusterControllerStep{Name: "node:" + node.ID + ":" + action, NodeID: node.ID})
			}
		}
		return append(base, clusterControllerStep{Name: "scale_shared_artifact_membership"}, clusterControllerStep{Name: "verify_quorum"}), nil
	case "membership_admit", "membership_scale":
		return append(base, clusterControllerStep{Name: "apply_membership"}, clusterControllerStep{Name: "verify_quorum"}), nil
	case "postgres_switchover":
		return append(base, clusterControllerStep{Name: "pre_change_snapshot"}, clusterControllerStep{Name: "postgres_role_change", NodeID: operation.TargetNodeID}, clusterControllerStep{Name: "verify_postgres"}), nil
	case "postgres_emergency_failover":
		// Emergency failover must remain usable when failed primary cannot
		// complete new backup. Existing scheduled/pre-change backups remain
		// recovery source; promotion starts after normal preflight checks.
		return append(base, clusterControllerStep{Name: "postgres_role_change", NodeID: operation.TargetNodeID}, clusterControllerStep{Name: "verify_postgres"}), nil
	case "cluster_enable":
		return append(base, clusterControllerStep{Name: "apply_cluster_foundation"}, clusterControllerStep{Name: "migrate_postgres"}, clusterControllerStep{Name: "verify_cluster"}), nil
	default:
		return nil, fmt.Errorf("unsupported cluster operation kind %q", operation.Kind)
	}
}

func clusterUpdateNodes(operation clusterControllerOperation, nodes []clusterControllerNode) ([]clusterControllerNode, error) {
	if pinned := anySlice(operation.Payload["update_node_ids"]); len(pinned) > 0 {
		expected := len(nodes)
		if cleanText(operation.Payload["scope"]) == "node" {
			expected = 1
		}
		if len(pinned) != expected {
			return nil, errors.New("pinned update order does not match operation scope")
		}
		selected := make([]clusterControllerNode, 0, len(pinned))
		seen := make(map[string]bool, len(pinned))
		for _, rawID := range pinned {
			id := cleanText(rawID)
			if seen[id] {
				return nil, errors.New("pinned update order contains duplicate node")
			}
			seen[id] = true
			node := clusterNodeByID(nodes, id)
			if node.ID == "" {
				return nil, fmt.Errorf("pinned update node %s is not active", id)
			}
			selected = append(selected, node)
		}
		return selected, nil
	}
	selected := append([]clusterControllerNode(nil), nodes...)
	if cleanText(operation.Payload["scope"]) == "node" {
		selected = nil
		for _, raw := range anySlice(operation.Payload["node_ids"]) {
			node := clusterNodeByID(nodes, cleanText(raw))
			if node.ID == "" {
				return nil, fmt.Errorf("selected update node %s is not active", cleanText(raw))
			}
			selected = append(selected, node)
		}
	}
	if len(selected) == 0 {
		return nil, errors.New("update has no active target nodes")
	}
	sort.SliceStable(selected, func(i, j int) bool {
		left := clusterNodeLeadershipWeight(selected[i])
		right := clusterNodeLeadershipWeight(selected[j])
		if left == right {
			return selected[i].Name < selected[j].Name
		}
		return left < right
	})
	return selected, nil
}

func clusterRemovalNodes(operation clusterControllerOperation, nodes []clusterControllerNode) ([]clusterControllerNode, error) {
	rawIDs, pinned := operation.Payload["removal_node_ids"]
	ids := anySlice(rawIDs)
	if !pinned {
		for _, id := range clusterRemovalNodeIDs(operation.TargetNodeID, operation.Payload) {
			ids = append(ids, id)
		}
	}
	emergency, _ := operation.Payload["emergency"].(bool)
	expected := 2
	if emergency {
		expected = 1
	}
	if len(ids) != expected {
		return nil, fmt.Errorf("node removal requires %d target(s)", expected)
	}
	selected := make([]clusterControllerNode, 0, expected)
	seen := map[string]bool{}
	for _, rawID := range ids {
		id := cleanText(rawID)
		if seen[id] {
			return nil, errors.New("node removal targets must be distinct")
		}
		seen[id] = true
		node := clusterNodeByID(nodes, id)
		if node.ID == "" {
			return nil, fmt.Errorf("removal target %s is not active", id)
		}
		selected = append(selected, node)
	}
	// Role ownership changes during removal. Re-sorting would move the current
	// checkpoint across its sibling and could skip or replay that sibling's steps.
	// Both the pinned cohort and legacy target fields already have stable order.
	return selected, nil
}

func clusterNodeLeadershipWeight(node clusterControllerNode) int {
	weight := 0
	for _, key := range []string{"etcd_leader", "postgres_primary", "scheduler_leader", "wireguard_owner"} {
		if value, _ := node.Roles[key].(bool); value {
			weight++
		}
	}
	controlOwner, _ := node.Roles["control_vip_owner"].(bool)
	edgeOwner, _ := node.Roles["edge_vip_owner"].(bool)
	if controlOwner || edgeOwner {
		weight++
	}
	return weight
}

func clusterNodeByID(nodes []clusterControllerNode, id string) clusterControllerNode {
	for _, node := range nodes {
		if node.ID == id {
			return node
		}
	}
	return clusterControllerNode{}
}

func clusterAllNodesAtRevision(nodes []clusterControllerNode, revision string) bool {
	if len(nodes) == 0 || !clusterControllerSHARegex.MatchString(revision) {
		return false
	}
	for _, node := range nodes {
		if node.ReleaseSHA != revision {
			return false
		}
	}
	return true
}

func (c *clusterController) acquireLease(ctx context.Context) (bool, error) {
	timeout := c.leaseAcquireTimeout
	if timeout <= 0 {
		timeout = clusterControllerLeaseAcquireTimeout
	}
	acquireCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	started := time.Now()
	var owned bool
	var err error
	if c.startup != nil {
		target, ok := c.startup.leaseRoute(acquireCtx)
		if !ok {
			return false, errBootstrapPassive
		}
		owned, err = target.acquire(acquireCtx, c.leaseTransport, c.holder)
	} else {
		executor := c.leaseTransport
		if executor == nil {
			executor = c.store.db
		}
		owned, err = writeControllerLease(acquireCtx, executor, c.holder, c.now().UTC().Unix())
	}
	if owned && err == nil {
		c.leaseConfirmedAt.Store(&started)
	}
	return owned, err
}

func writeControllerLease(ctx context.Context, executor leaseExecutor, holder string, now int64) (bool, error) {
	expires := now + int64(clusterControllerLeaseTTL/time.Second)
	result, err := executor.ExecContext(ctx, `
		INSERT INTO engine.cluster_application_leases(name, holder, expires_at, updated_at)
		VALUES($1,$2,$3,$4)
		ON CONFLICT(name) DO UPDATE
		SET holder=EXCLUDED.holder, expires_at=EXCLUDED.expires_at, updated_at=EXCLUDED.updated_at
		WHERE engine.cluster_application_leases.holder=EXCLUDED.holder
		   OR engine.cluster_application_leases.expires_at < EXCLUDED.updated_at
	`, clusterControllerLeaseName, holder, expires, now)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
}

func (c *clusterController) requireLeaseOwnership(ctx context.Context, tx *sql.Tx) error {
	var holder string
	var expiresAt int64
	err := tx.QueryRowContext(ctx, `
		SELECT holder, expires_at
		  FROM engine.cluster_application_leases
		 WHERE name=$1
		 FOR UPDATE
	`, clusterControllerLeaseName).Scan(&holder, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return errClusterControllerLeaseLost
	}
	if err != nil {
		return err
	}
	now := c.now().UTC().Unix()
	if holder != c.holder || expiresAt < now {
		return fmt.Errorf("%w: holder=%q expires_at=%d", errClusterControllerLeaseLost, holder, expiresAt)
	}
	if u, ok := ctx.Value(privateUpdateKey{}).(*privateUpdate); ok {
		if u == nil || u.holder != holder || u.owner.Holder != holder || u.owner.ID != u.id || u.owner.Attempt != u.attempt || expiresAt <= now {
			return errClusterControllerLeaseLost
		}
		owner, until, err := readTenure(ctx, tx, u.writer.origin)
		if err != nil || owner != u.owner || until.Before(u.validUntil) || !time.Now().Before(u.validUntil) {
			return errors.Join(errClusterControllerLeaseLost, err)
		}
	}
	if c.preparing != nil {
		return c.preparing.current(ctx, tx)
	}
	return nil
}

func (c *clusterController) claimOperation(ctx context.Context) (clusterControllerOperation, bool, error) {
	conn, err := c.store.db.Conn(ctx)
	if err != nil {
		return clusterControllerOperation{}, false, err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return clusterControllerOperation{}, false, err
	}
	defer tx.Rollback()
	if err := c.requireLeaseOwnership(ctx, tx); err != nil {
		return clusterControllerOperation{}, false, err
	}
	var operation clusterControllerOperation
	var targetNodeID, targetRelease, targetSHA, payloadJSON string
	query := `
		SELECT o.id, o.kind, o.state, o.current_step,
		       COALESCE(o.target_node_id,''), COALESCE(o.target_release,''), COALESCE(o.target_sha,''), o.payload_json, o.attempt
		  FROM engine.cluster_operations o
		  JOIN engine.cluster_state c ON c.active_operation_id=o.id
		 WHERE o.state IN ('queued','running','waiting')
		   AND o.kind<>'ssh_identity_recovery'
           AND (o.kind<>'restore_refresh' OR o.payload_json::jsonb->'files_ready'='true'::jsonb
                OR o.created_at+300<=extract(epoch FROM statement_timestamp()))
		   AND NOT(o.kind='node_maintenance' AND o.payload_json::jsonb ? 'automatic_recovery')
		   AND (o.kind<>'ssh_onboarding' OR o.current_step<>'prepare_ssh_targets'
		     OR o.payload_json::jsonb->'ssh_preparation'->>'version' IN ('1','2')
		     OR (o.state='running' AND NOT (o.payload_json::jsonb ? 'ssh_preparation')
		       AND o.payload_json::jsonb ? 'ssh_preparation_authorization'
		       AND EXISTS (
		         SELECT 1 FROM engine.cluster_onboarding_targets t
		         WHERE t.operation_id=o.id GROUP BY t.operation_id
		         HAVING bool_and(t.state='queued' AND t.current_step IN ('qualification_complete','pair_reconcile')
                     AND o.payload_json::jsonb#>>'{ssh_qualification,installation,restart_sha256}' IS NOT NULL AND COALESCE(o.error_text,'')=''
                     AND (t.credential_state='required'
                        OR COALESCE(o.payload_json::jsonb#>>'{ssh_pair_auto,controller}',o.payload_json::jsonb#>>'{ssh_preparation_authorization,controller_holder}')<>$3
                        OR COALESCE(o.payload_json::jsonb#>>'{ssh_pair_auto,after}',o.payload_json::jsonb#>>'{ssh_preparation_confirmation,confirmed_at}')::bigint+$4::bigint<=extract(epoch FROM statement_timestamp())))
                    OR bool_and(t.state='running' AND t.current_step='stage_source'
		           AND ((t.lease_holder<>'' AND t.lease_expires_at>0
		             AND t.lease_expires_at<=extract(epoch FROM statement_timestamp()))
		             OR (t.credential_state='required' AND t.lease_holder='' AND t.lease_expires_at=0))))))
		   AND NOT (o.kind='ssh_onboarding' AND o.state='waiting' AND o.current_step='qualify_ssh_targets'
             AND COALESCE(o.payload_json::jsonb->>'target_count','')='2'
             AND COALESCE(o.payload_json::jsonb->>'ssh_source_staging_required','')='false'
             AND NOT(o.payload_json::jsonb ? 'ssh_preparation_request'))
           AND NOT (o.kind='ssh_onboarding' AND o.current_step='recover_ssh_preparation')
		   AND NOT (o.kind='ssh_onboarding' AND COALESCE(o.error_text,'') IN ($1,$2))
		 `
	args := []any{clusterSSHPreparedAdmissionRunning, clusterSSHPreparedAdmissionBlocked, c.holder, int64(pairReadinessWindow / time.Second)}
	if clusterbootstrap.IsPairExecutor() {
		pin, err := clusterbootstrap.RecoveryPair()
		if err != nil {
			return operation, false, err
		}
		query += ` AND o.id=$5 AND o.kind='ssh_onboarding' AND o.state='running' AND c.hmr_state='inactive'
 AND o.current_step IN ('prepare_ssh_targets','apply_membership','verify_quorum','activate_member_boot') AND (o.current_step='activate_member_boot' OR coalesce(o.error_text,'')='')
 AND o.payload_json::jsonb#>>'{ssh_pair_resume,plan_sha256}'=$6 AND o.payload_json::jsonb#>>'{ssh_preparation_authorization,controller_holder}'=$7`
		args = append(args, pin.Operation, pin.Plan, c.holder)
	}
	if u, ok := ctx.Value(privateUpdateKey{}).(*privateUpdate); ok {
		if len(args) != 4 || u == nil {
			return operation, false, errExpansionHeld
		}
		query += ` AND o.id=$5 AND o.kind='engine_update' AND o.attempt=$6 AND o.current_step=$7 AND o.state=$8 AND c.cluster_id=$9`
		args = append(args, u.id, u.attempt, u.step, u.state, u.writer.origin.Installation)
	}
	if p := c.preparing; p != nil {
		if len(args) != 4 {
			return operation, false, errExpansionHeld
		}
		query += " AND o.id=$5 AND o.kind='ssh_onboarding' AND o.attempt=$6 AND o.current_step=$7 AND o.state=$8 AND o.payload_json=$9"
		args = append(args, p.op.ID, p.op.Attempt, p.op.CurrentStep, p.op.State, p.raw)
	}
	err = tx.QueryRowContext(ctx, query+" FOR UPDATE OF o SKIP LOCKED", args...).Scan(&operation.ID, &operation.Kind, &operation.State, &operation.CurrentStep, &targetNodeID, &targetRelease, &targetSHA, &payloadJSON, &operation.Attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return clusterControllerOperation{}, false, nil
	}
	if err != nil {
		return clusterControllerOperation{}, false, err
	}
	operation.TargetNodeID = targetNodeID
	operation.TargetRelease = targetRelease
	operation.TargetSHA = targetSHA
	operation.Payload = parseClusterJSON(payloadJSON)
	if u, ok := ctx.Value(privateUpdateKey{}).(*privateUpdate); ok && !u.matches(operation) {
		return operation, false, errExpansionHeld
	}
	// Waiting SSH proposals retain their exact confirmed payload and phase.
	// Reading them never starts preparation or replaces original ownership.
	if operation.Kind == "ssh_onboarding" && (operation.State == "waiting" || operation.CurrentStep == clusterActivateMemberBoot || clusterSSHPreparedAuthorityPhase(operation.CurrentStep)) {
		if err := tx.Commit(); err != nil {
			return clusterControllerOperation{}, false, err
		}
		return operation, true, nil
	}
	if runner, ok := c.runner.(*kubernetesClusterStepRunner); ok {
		actionImage := clusterOperationActionImage(operation, runner.actionImage)
		if !borealisOperatorImmutableImageRefPattern.MatchString(actionImage) {
			return clusterControllerOperation{}, false, errors.New("cluster operation action image must be immutable")
		}
		if cleanText(operation.Payload["action_image"]) == "" {
			operation.Payload["action_image"] = actionImage
			if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET payload_json=$1 WHERE id=$2`, marshalClusterJSON(operation.Payload), operation.ID); err != nil {
				return clusterControllerOperation{}, false, err
			}
		}
	}
	if operation.Kind == "hmr_exit" && operation.TargetNodeID == "" {
		_ = tx.QueryRowContext(ctx, `SELECT COALESCE(hmr_node_id,'') FROM engine.cluster_state WHERE id=1`).Scan(&operation.TargetNodeID)
		operation.Payload["hmr_node_id"] = operation.TargetNodeID
	}
	if operation.State == "queued" || operation.State == "waiting" {
		now := c.now().UTC().Unix()
		if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET state='running', started_at=COALESCE(started_at,$1), updated_at=$1 WHERE id=$2`, now, operation.ID); err != nil {
			return clusterControllerOperation{}, false, err
		}
		if err := insertClusterEvent(ctx, tx, operation.ID, "", "", "operation_started", "running", "Cluster controller acquired operation.", map[string]any{"holder": c.holder}, now); err != nil {
			return clusterControllerOperation{}, false, err
		}
		operation.State = "running"
	}
	if err := tx.Commit(); err != nil {
		return clusterControllerOperation{}, false, err
	}
	return operation, true, nil
}

func (c *clusterController) activeNodes(ctx context.Context) ([]clusterControllerNode, error) {
	return readClusterActiveNodes(ctx, c.store.db, false)
}

func readClusterActiveNodes(ctx context.Context, db clusterAutomaticRecoveryReader, lock bool) ([]clusterControllerNode, error) {
	query := `
		SELECT id, node_name, application_state, COALESCE(release_tag,''), COALESCE(release_sha,''), COALESCE(drain_reason,''), roles_json, probe_health_json
		  FROM engine.cluster_nodes WHERE membership_state='Active' ORDER BY node_name`
	if lock {
		query += " FOR UPDATE"
	}
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	nodes := make([]clusterControllerNode, 0, 3)
	for rows.Next() {
		var node clusterControllerNode
		var rolesJSON string
		var probesJSON string
		if err := rows.Scan(&node.ID, &node.Name, &node.ApplicationState, &node.ReleaseTag, &node.ReleaseSHA, &node.DrainReason, &rolesJSON, &probesJSON); err != nil {
			return nil, err
		}
		node.Roles = parseClusterJSON(rolesJSON)
		node.ProbeHealth = parseClusterJSON(probesJSON)
		nodes = append(nodes, node)
	}
	return nodes, rows.Err()
}

func (c *clusterController) advanceOperation(ctx context.Context, operation clusterControllerOperation, nextStep string) error {
	conn, err := c.store.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := c.requireLeaseOwnership(ctx, tx); err != nil {
		return err
	}
	now := c.now().UTC().Unix()
	// Bind the verified identity atomically to step advancement. Never replace
	// other operation fields or treat this receipt as live storage evidence.
	if operation.CurrentStep == "pre_change_snapshot" && operation.Payload[snapshotReceiptKey] != nil {
		result, err := tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET payload_json=jsonb_set(payload_json::jsonb,'{verified_recovery_point}',$1::jsonb)::text
 WHERE id=$2 AND attempt=$3 AND current_step='pre_change_snapshot'
 AND (NOT (payload_json::jsonb ? 'verified_recovery_point') OR payload_json::jsonb->'verified_recovery_point'=$1::jsonb)`, marshalClusterJSON(operation.Payload[snapshotReceiptKey]), operation.ID, operation.Attempt)
		if err != nil {
			return err
		}
		if count, err := result.RowsAffected(); err != nil || count != 1 {
			return errors.Join(errClusterConflict, err)
		}
	}
	result, err := tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET current_step=$1, updated_at=$2
		WHERE id=$3 AND state='running' AND attempt=$4 AND current_step=$5
		AND EXISTS(SELECT 1 FROM engine.cluster_state WHERE id=1 AND active_operation_id=$3)`,
		nextStep, now, operation.ID, operation.Attempt, operation.CurrentStep)
	if err != nil {
		return err
	}
	if changed, err := result.RowsAffected(); err != nil || changed != 1 {
		return errors.Join(errClusterConflict, err)
	}
	if nodeID, state, reason, ok := clusterOperationNodeStateTransition(operation); ok {
		if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_nodes SET application_state=$1,drain_reason=$2,updated_at=$3 WHERE id=$4 AND membership_state='Active'`, state, nullClusterString(reason), now, nodeID); err != nil {
			return err
		}
	}
	if operation.Kind == "engine_update" && strings.HasSuffix(operation.CurrentStep, ":inspect_health") && operation.TargetRelease != "" {
		nodeID := clusterStepNodeID(operation.CurrentStep)
		if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_nodes SET release_tag=$1, release_sha=$2, probe_health_json=$3, last_seen_at=$4, updated_at=$4 WHERE id=$5`, operation.TargetRelease, operation.TargetSHA, `{"startup":"passed","readiness":"passed","liveness":"passed","direct_endpoint":"passed","service":"passed","database":"passed","scheduler":"passed","agent_path":"passed","wireguard":"passed"}`, now, nodeID); err != nil {
			return err
		}
	}
	if operation.Kind == "k3s_update" && strings.HasSuffix(operation.CurrentStep, ":post_k3s_conformance") {
		nodeID := clusterStepNodeID(operation.CurrentStep)
		if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_nodes SET roles_json=jsonb_set(COALESCE(NULLIF(roles_json,''),'{}')::jsonb,'{k3s_version}',to_jsonb($1::text),true)::text,last_seen_at=$2,updated_at=$2 WHERE id=$3`, operation.TargetRelease, now, nodeID); err != nil {
			return err
		}
	}
	if err := insertClusterEvent(ctx, tx, operation.ID, "", "", "operation_step_passed", "running", "Cluster operation step passed.", map[string]any{"step": operation.CurrentStep, "next_step": nextStep}, now); err != nil {
		return err
	}
	return tx.Commit()
}

// A native topology change can invalidate the original member roster even when
// the affected durable Node row and hostname survive. Other operations retain it.
func changesClusterMembership(kind string) bool {
	return textInSet(kind, "cluster_enable", "membership_scale", "membership_admit", "node_remove")
}

func (c *clusterController) failOperation(ctx context.Context, operation clusterControllerOperation, cause error) error {
	if maintenanceRestoreTrial(operation) {
		return c.queueMaintenanceRestoreWithdrawal(ctx, operation, cause)
	}
	conn, err := c.store.db.Conn(ctx)
	if err != nil {
		return errors.Join(cause, err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return errors.Join(cause, err)
	}
	defer tx.Rollback()
	if err := c.requireLeaseOwnership(ctx, tx); err != nil {
		return errors.Join(cause, err)
	}
	// Match API recovery/completion lock order before changing operation state.
	if _, err := tx.ExecContext(ctx, `SELECT id FROM engine.cluster_state WHERE id=1 FOR UPDATE`); err != nil {
		return errors.Join(cause, err)
	}
	now := c.now().UTC().Unix()
	message := truncateClusterError(cause.Error(), 2048)
	if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET state='failed', error_text=$1, finished_at=$2, updated_at=$2 WHERE id=$3`, message, now, operation.ID); err != nil {
		return errors.Join(cause, err)
	}
	// EnterApplicationDrain labels node before scaling workloads down. Persist
	// conservative drained state even when action fails after label change.
	if nodeID, state, reason, ok := clusterOperationNodeStateTransition(operation); ok && state == "drained" {
		if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_nodes SET application_state=$1,drain_reason=$2,updated_at=$3 WHERE id=$4 AND membership_state='Active'`, state, nullClusterString(reason), now, nodeID); err != nil {
			return errors.Join(cause, err)
		}
	}
	isHMR := operation.Kind == "hmr_start" || operation.Kind == "hmr_exit"
	if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_state SET status=CASE WHEN $5 THEN status ELSE 'Degraded Quorum' END,hmr_state=CASE WHEN $3 THEN 'restore_failed' ELSE hmr_state END,
 config_json=CASE WHEN $4 AND (config_json::jsonb ?| array['current_admission_operation_id','current_recovery_artifact_admission_id']) THEN (config_json::jsonb-'current_admission_operation_id'-'current_recovery_artifact_admission_id')::text ELSE config_json END,
 active_operation_id=NULL,updated_at=$1 WHERE id=1 AND active_operation_id=$2`, now, operation.ID, isHMR, changesClusterMembership(operation.Kind), operation.Kind == restoreRefreshKind); err != nil {
		return errors.Join(cause, err)
	}
	notice := "Operation halted. Check node drain state and review the failed step before retrying or recovering."
	if operation.Kind == "engine_update" && operation.CurrentStep == "preflight" {
		notice = "Engine update stopped at preflight. Review the failed check, correct the cause and retry this operation."
	}
	if err := insertClusterEvent(ctx, tx, operation.ID, "", "", "operation_failed", "failed", notice, map[string]any{"step": operation.CurrentStep, "error": message}, now); err != nil {
		return errors.Join(cause, err)
	}
	if err := tx.Commit(); err != nil {
		return errors.Join(cause, err)
	}
	return cause
}

func (c *clusterController) completeOperation(ctx context.Context, operation clusterControllerOperation, nodes []clusterControllerNode) error {
	var artifactOrigin *clusterRecoveryArtifactReference
	var artifactWait string
	if required, present := operation.Payload[requireConversionRecoveryArtifact]; operation.Kind == "cluster_enable" && present {
		if required != true || operation.CurrentStep != "verify_cluster" {
			return errClusterConflict
		}
		artifactOrigin, artifactWait = c.conversionRecoveryArtifact(ctx)
	}
	var removal clusterRemovalCompletion
	if operation.Kind == "node_remove" {
		var err error
		removal, err = prepareClusterRemovalCompletion(operation, nodes)
		if err != nil {
			return err
		}
	}
	conn, err := c.store.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := c.requireLeaseOwnership(ctx, tx); err != nil {
		return err
	}
	now := c.now().UTC().Unix()
	var clusterStatus, configJSON string
	var activeSize, desiredSize int64
	if err := tx.QueryRowContext(ctx, `SELECT status,active_size,desired_size,config_json FROM engine.cluster_state WHERE id=1 FOR UPDATE`).Scan(&clusterStatus, &activeSize, &desiredSize, &configJSON); err != nil {
		return err
	}
	switch operation.Kind {
	case restoreRefreshKind: // A rollout cannot declare quorum healthy.
	case "cluster_enable":
		if artifactOrigin != nil || artifactWait != "" {
			var current bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM engine.cluster_operations o
 JOIN engine.cluster_state c ON c.id=1 AND c.active_operation_id=o.id AND c.enabled=0
 WHERE o.id=$1 AND o.attempt=$2 AND o.kind='cluster_enable' AND o.state='running' AND o.current_step='verify_cluster'
 AND o.payload_json::jsonb=$3::jsonb)`, operation.ID, operation.Attempt, marshalClusterJSON(operation.Payload)).Scan(&current); err != nil || !current {
				return errClusterConflict
			}
		}
		if artifactWait != "" {
			return c.recordConversionArtifactWait(ctx, tx, operation, artifactWait, now)
		}
		nodeName := cleanText(operation.Payload["node_name"])
		managementIP := cleanText(operation.Payload["management_ip"])
		architecture := cleanText(operation.Payload["architecture"])
		nodeID := newClusterUUID()
		rolesJSON := marshalClusterJSON(map[string]any{"etcd_leader": true, "control_vip_owner": true, "edge_vip_owner": true, "postgres_primary": true, "scheduler_leader": true, "wireguard_owner": true, "k3s_version": cleanText(operation.Payload["k3s_version"])})
		_, err = tx.ExecContext(ctx, `
			INSERT INTO engine.cluster_nodes(id,node_name,hostname,management_ip,architecture,os_version,membership_state,application_state,release_tag,release_sha,roles_json,probe_health_json,last_seen_at,created_at,updated_at)
			VALUES($1,$2,$2,$3,$4,'Ubuntu 24.04','Active','active',$5,$6,$7,$8,$9,$9,$9)
			ON CONFLICT(node_name) DO UPDATE SET membership_state='Active', application_state='active',management_ip=EXCLUDED.management_ip,architecture=EXCLUDED.architecture,release_tag=EXCLUDED.release_tag,release_sha=EXCLUDED.release_sha,roles_json=EXCLUDED.roles_json,probe_health_json=EXCLUDED.probe_health_json,last_seen_at=EXCLUDED.last_seen_at,updated_at=EXCLUDED.updated_at
		`, nodeID, nodeName, managementIP, architecture, cleanText(operation.Payload["baseline_release"]), cleanText(operation.Payload["baseline_sha"]), rolesJSON, `{"startup":"passed","readiness":"passed","liveness":"passed","direct_endpoint":"passed","service":"passed","database":"passed","scheduler":"passed","agent_path":"passed","wireguard":"passed"}`, now)
		if err == nil {
			baselineRelease := cleanText(operation.Payload["baseline_release"])
			baselineSHA := cleanText(operation.Payload["baseline_sha"])
			nextConfig := parseClusterJSON(configJSON)
			if artifactOrigin != nil {
				nextConfig[recoveryArtifactOriginKey] = artifactOrigin
			}
			nextConfig["k3s_version"] = cleanText(operation.Payload["k3s_version"])
			nextConfig["release_channel"] = clusterReleaseChannel(baselineRelease)
			if tag := cleanText(operation.Payload["development_ancestor_release"]); clusterDevelopmentReleaseRE.MatchString(baselineRelease) && clusterReleaseBase(tag) != "" {
				nextConfig["development_ancestor_release"] = tag
				nextConfig["development_ancestor_sha"] = cleanText(operation.Payload["development_ancestor_sha"])
				nextConfig["development_version_floor"] = clusterReleaseBase(tag)
			}
			if clusterReleaseChannel(baselineRelease) == "stable" {
				nextConfig["last_stable_release"] = baselineRelease
				nextConfig["last_stable_sha"] = baselineSHA
			}
			_, err = tx.ExecContext(ctx, `UPDATE engine.cluster_state SET enabled=1,status='Healthy',active_size=1,desired_size=1,baseline_release=$1,baseline_sha=$2,hmr_state='inactive',config_json=$3,updated_at=$4 WHERE id=1`, baselineRelease, baselineSHA, marshalClusterJSON(nextConfig), now)
		}
	case "hmr_start":
		if _, err = tx.ExecContext(ctx, `UPDATE engine.cluster_state SET hmr_state='active',hmr_node_id=$1,status='HMR Non-HA',updated_at=$2 WHERE id=1`, operation.TargetNodeID, now); err == nil {
			_, err = tx.ExecContext(ctx, `UPDATE engine.cluster_nodes SET application_state=CASE WHEN id=$1 THEN 'active' ELSE 'drained' END,drain_reason=CASE WHEN id=$1 THEN NULL ELSE 'cluster_hmr' END,updated_at=$2 WHERE membership_state='Active'`, operation.TargetNodeID, now)
		}
	case "hmr_exit":
		status := completedClusterRecoveryStatus(operation, clusterStatus, activeSize, desiredSize, true, parseClusterJSON(configJSON))
		if _, err = tx.ExecContext(ctx, `UPDATE engine.cluster_state SET hmr_state='inactive',hmr_node_id=NULL,status=$1,updated_at=$2 WHERE id=1`, status, now); err == nil {
			_, err = tx.ExecContext(ctx, `UPDATE engine.cluster_nodes SET application_state='active',drain_reason=NULL,updated_at=$1 WHERE membership_state='Active'`, now)
		}
	case "engine_update":
		var remaining int64
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM engine.cluster_nodes WHERE membership_state='Active' AND (COALESCE(release_sha,'')<>$1 OR COALESCE(release_tag,'')<>$2)`, operation.TargetSHA, operation.TargetRelease).Scan(&remaining); err == nil {
			if remaining == 0 {
				nextConfig := completedEngineReleaseConfig(parseClusterJSON(configJSON), operation)
				_, err = tx.ExecContext(ctx, `UPDATE engine.cluster_state SET baseline_release=$1,baseline_sha=$2,status='Healthy',config_json=$3,updated_at=$4 WHERE id=1`, operation.TargetRelease, operation.TargetSHA, marshalClusterJSON(nextConfig), now)
			} else {
				_, err = tx.ExecContext(ctx, `UPDATE engine.cluster_state SET status='Mixed Version',updated_at=$1 WHERE id=1`, now)
			}
		}
	case "k3s_update":
		_, err = tx.ExecContext(ctx, `UPDATE engine.cluster_state SET status='Healthy',config_json=jsonb_set(COALESCE(NULLIF(config_json,''),'{}')::jsonb,'{k3s_version}',to_jsonb($1::text),true)::text,updated_at=$2 WHERE id=1`, operation.TargetRelease, now)
	case "node_maintenance":
		state := "active"
		reason := ""
		if cleanText(operation.Payload["action"]) == "enter" {
			state = "drained"
			reason = cleanText(operation.Payload["reason"])
		}
		_, err = tx.ExecContext(ctx, `UPDATE engine.cluster_nodes SET application_state=$1,drain_reason=$2,updated_at=$3 WHERE id=$4`, state, nullClusterString(reason), now, operation.TargetNodeID)
		if err == nil && state == "active" {
			err = settleSupersededAutomaticIncident(ctx, tx, operation, operation.TargetNodeID, now)
		}
		if err == nil && state == "active" {
			var drained int64
			if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM engine.cluster_nodes WHERE membership_state='Active' AND application_state<>'active'`).Scan(&drained); err == nil {
				status := completedClusterRecoveryStatus(operation, clusterStatus, activeSize, desiredSize, drained == 0, parseClusterJSON(configJSON))
				_, err = tx.ExecContext(ctx, `UPDATE engine.cluster_state SET status=$1,updated_at=$2 WHERE id=1`, status, now)
			}
		}
	case "postgres_switchover", "postgres_emergency_failover":
		status := completedClusterRecoveryStatus(operation, clusterStatus, activeSize, desiredSize, true, parseClusterJSON(configJSON))
		_, err = tx.ExecContext(ctx, `UPDATE engine.cluster_state SET status=$1,updated_at=$2 WHERE id=1`, status, now)
	case "node_remove":
		// Native absence/quorum observations authorize only this original
		// operation and active census, not a replacement or resumed attempt.
		if err := c.requireRemovalCompletion(ctx, tx, operation, removal, activeSize); err != nil {
			return err
		}
		for _, node := range removal.targets {
			if err := settleSupersededAutomaticIncident(ctx, tx, operation, node.ID, now); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `UPDATE engine.cluster_nodes SET membership_state='Removed',application_state='drained',drain_reason=$1,roles_json='{}',updated_at=$2 WHERE id=$3`, firstText(cleanText(operation.Payload["reason"]), "removed"), now, node.ID)
			if err == nil {
				err = completeFencedSSHTarget(ctx, tx, operation, node, now)
			}
			if err != nil {
				break
			}
		}
		if err == nil {
			targetSize := coerceInt64(operation.Payload["target_size"])
			emergency, _ := operation.Payload["emergency"].(bool)
			desiredSize, status := completedRemovalClusterState(targetSize, emergency)
			_, err = tx.ExecContext(ctx, `UPDATE engine.cluster_state SET active_size=$1,desired_size=$2,status=$3,updated_at=$4 WHERE id=1`, targetSize, desiredSize, status, now)
		}
	case "membership_scale":
		_, err = tx.ExecContext(ctx, `UPDATE engine.cluster_state SET desired_size=$1,status='Pending Quorum',updated_at=$2 WHERE id=1`, coerceInt64(operation.Payload["desired_size"]), now)
	case "membership_admit":
		baselineRelease := cleanText(operation.Payload["baseline_release"])
		baselineSHA := cleanText(operation.Payload["baseline_sha"])
		rolesJSON := marshalClusterJSON(map[string]any{"k3s_version": cleanText(operation.Payload["k3s_version"])})
		probeHealth := `{"startup":"passed","readiness":"passed","liveness":"passed","direct_endpoint":"passed","service":"passed","database":"passed","scheduler":"passed","agent_path":"passed","wireguard":"passed"}`
		for _, rawID := range anySlice(operation.Payload["admission_ids"]) {
			var id, nodeName, hostname, managementIP, architecture, osVersion string
			scanErr := tx.QueryRowContext(ctx, `SELECT id,node_name,hostname,management_ip,architecture,os_version FROM engine.cluster_admissions WHERE id=$1 AND state IN ('Approved','Recovery Required')`, cleanText(rawID)).Scan(&id, &nodeName, &hostname, &managementIP, &architecture, &osVersion)
			if scanErr != nil {
				err = scanErr
				break
			}
			var durableNodeID string
			scanErr = tx.QueryRowContext(ctx, `
				INSERT INTO engine.cluster_nodes(id,node_name,hostname,management_ip,architecture,os_version,membership_state,application_state,release_tag,release_sha,drain_reason,roles_json,probe_health_json,last_seen_at,created_at,updated_at)
				VALUES($1,$2,$3,$4,$5,$6,'Active','active',$7,$8,NULL,$9,$10,$11,$11,$11)
				ON CONFLICT(node_name) DO UPDATE SET
					hostname=EXCLUDED.hostname,
					management_ip=EXCLUDED.management_ip,
					architecture=EXCLUDED.architecture,
					os_version=EXCLUDED.os_version,
					membership_state='Active',
					application_state='active',
					release_tag=EXCLUDED.release_tag,
					release_sha=EXCLUDED.release_sha,
					drain_reason=NULL,
					roles_json=EXCLUDED.roles_json,
					probe_health_json=EXCLUDED.probe_health_json,
					last_seen_at=EXCLUDED.last_seen_at,
					updated_at=EXCLUDED.updated_at
				WHERE engine.cluster_nodes.membership_state='Removed' OR engine.cluster_nodes.id=EXCLUDED.id
				RETURNING id
			`, id, nodeName, hostname, managementIP, architecture, osVersion, baselineRelease, baselineSHA, rolesJSON, probeHealth, now).Scan(&durableNodeID)
			if errors.Is(scanErr, sql.ErrNoRows) {
				err = fmt.Errorf("membership admission node %q conflicts with non-removed durable identity", nodeName)
				break
			}
			if scanErr != nil {
				err = scanErr
				break
			}
			_, err = tx.ExecContext(ctx, `UPDATE engine.cluster_admissions SET state='Admitted',updated_at=$1 WHERE id=$2`, now, id)
			if err != nil {
				break
			}
		}
		if err == nil {
			_, err = tx.ExecContext(ctx, `UPDATE engine.cluster_state SET active_size=(SELECT COUNT(*) FROM engine.cluster_nodes WHERE membership_state='Active'),desired_size=(SELECT COUNT(*) FROM engine.cluster_nodes WHERE membership_state='Active'),status='Healthy',updated_at=$1 WHERE id=1`, now)
		}
	default:
		_, err = tx.ExecContext(ctx, `UPDATE engine.cluster_state SET status='Healthy',updated_at=$1 WHERE id=1`, now)
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_operations SET state='succeeded',current_step='complete',finished_at=$1,updated_at=$1,
 error_text=CASE WHEN kind='cluster_enable' THEN NULL ELSE error_text END WHERE id=$2`, now, operation.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE engine.cluster_state SET active_operation_id=NULL,updated_at=$1,
 config_json=CASE WHEN $3 AND (config_json::jsonb ?| array['current_admission_operation_id','current_recovery_artifact_admission_id']) THEN (config_json::jsonb-'current_admission_operation_id'-'current_recovery_artifact_admission_id')::text ELSE config_json END
 WHERE id=1 AND active_operation_id=$2`, now, operation.ID, changesClusterMembership(operation.Kind)); err != nil {
		return err
	}
	if err := insertClusterEvent(ctx, tx, operation.ID, "", "", "operation_succeeded", "succeeded", "Cluster operation completed.", map[string]any{"kind": operation.Kind}, now); err != nil {
		return err
	}
	if operation.Kind == "node_remove" {
		if err := c.requireLeaseOwnership(ctx, tx); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func clusterStepNodeID(step string) string {
	parts := strings.Split(step, ":")
	if len(parts) == 3 && parts[0] == "node" {
		return parts[1]
	}
	return ""
}

func clusterOperationNodeStateTransition(operation clusterControllerOperation) (string, string, string, bool) {
	nodeID := clusterStepNodeID(operation.CurrentStep)
	if nodeID == "" {
		return "", "", "", false
	}
	switch strings.TrimPrefix(operation.CurrentStep, "node:"+nodeID+":") {
	case "enter_drain":
		return nodeID, "drained", firstText(cleanText(operation.Payload["reason"]), operation.Kind), true
	case "exit_drain":
		return nodeID, "active", "", true
	default:
		return "", "", "", false
	}
}

func completedEngineReleaseConfig(config map[string]any, operation clusterControllerOperation) map[string]any {
	nextConfig := copyMap(config)
	releaseChannel := clusterReleaseChannel(operation.TargetRelease)
	nextConfig["release_channel"] = releaseChannel
	if releaseChannel == "development" {
		nextConfig["development_version_floor"] = cleanText(operation.Payload["development_version_floor"])
		nextConfig["development_validation_status"] = cleanText(operation.Payload["validation_status"])
	} else {
		delete(nextConfig, "development_version_floor")
		delete(nextConfig, "development_validation_status")
	}
	compatibility := clusterCompatibilityMap(operation.Payload["compatibility"])
	if textInSet(releaseChannel, "qualification", "development") && cleanText(compatibility["database_migration"]) == "expand-contract" {
		nextConfig["qualification_schema_finalize_pending"] = true
	}
	if textInSet(releaseChannel, "qualification", "development") && clusterReleaseChannel(cleanText(operation.Payload["source_release"])) == "stable" {
		nextConfig["last_stable_release"] = cleanText(operation.Payload["source_release"])
		nextConfig["last_stable_sha"] = cleanText(operation.Payload["source_sha"])
	}
	if releaseChannel == "stable" {
		nextConfig["last_stable_release"] = operation.TargetRelease
		nextConfig["last_stable_sha"] = operation.TargetSHA
		delete(nextConfig, "qualification_schema_finalize_pending")
	}
	return nextConfig
}

func completedClusterRecoveryStatus(operation clusterControllerOperation, current string, activeSize, desiredSize int64, allApplicationsActive bool, config map[string]any) string {
	if activeSize == 2 && desiredSize == 3 {
		return "Degraded Quorum"
	}
	if operation.Kind == "postgres_emergency_failover" && current == "Degraded Quorum" {
		return current
	}
	if operation.Kind == "node_maintenance" && cleanText(operation.Payload["action"]) == "exit" && (!allApplicationsActive || activeSize != desiredSize) {
		return current
	}
	database := mapStringAny(config["database_runtime"])
	if len(database) == 0 {
		if current == "Degraded Database" {
			return current
		}
		return "Healthy"
	}
	return clusterRuntimeDatabaseStatus("Healthy", database)
}

func truncateClusterError(value string, maximum int) string {
	if len(value) <= maximum {
		return value
	}
	return value[:maximum]
}

func (r *kubernetesClusterStepRunner) Run(ctx context.Context, operation clusterControllerOperation, step clusterControllerStep, nodes []clusterControllerNode) error {
	ctx = r.soakContext(ctx, operation, step)
	if operation.Kind == "hmr_start" {
		return errClusterHMREntryDisabled
	}
	if r == nil || r.kube == nil {
		return errors.New("Kubernetes cluster runner is unavailable")
	}
	if operation.Kind == restoreRefreshKind {
		return r.refreshRestoredService(ctx, operation, step)
	}
	if step.Name == "preflight" {
		if plannedClusterRemoval(operation) {
			targets, err := clusterRemovalNodes(operation, nodes)
			if err != nil {
				return err
			}
			for _, target := range targets {
				if _, _, err := r.removalFenceStatus(ctx, operation, target); err != nil {
					return err
				}
			}
		}
		if operation.Kind == "engine_update" {
			if err := validateClusterEngineUpdateIdentity(operation.TargetRelease, operation.TargetSHA, operation.Payload); err != nil {
				return err
			}
			// Recheck observed versions before any backup, role movement or drain.
			// Stored compatibility cannot authorize a silently changed cluster.
			if err := r.verifyEngineUpdateK3s(ctx, operation, nodes); err != nil {
				return err
			}
		}
		if operation.Kind == "k3s_update" {
			if err := validateK3sUpgradePath(cleanText(operation.Payload["source_k3s_version"]), operation.TargetRelease); err != nil {
				return err
			}
			if !borealisOperatorImmutableImageRefPattern.MatchString(cleanText(operation.Payload["upgrade_image"])) {
				return errors.New("K3s upgrade image must be content-addressed")
			}
			if operation.Attempt > 1 {
				if err := r.cleanupK3sUpgradeOperationPlans(ctx, operation.ID); err != nil {
					return err
				}
			}
		}
		if (operation.Kind == "engine_update" || operation.Kind == "k3s_update") && len(nodes) == 1 && cleanText(operation.Payload["maintenance_outage_acknowledgement"]) != "ACCEPT OUTAGE" {
			return errors.New("one-node update requires ACCEPT OUTAGE acknowledgement")
		}
		if operation.Kind != "cluster_enable" && len(nodes) != 1 && len(nodes) != 3 && !clusterOperationSupportsTwoNodeRecovery(operation, len(nodes)) {
			return fmt.Errorf("active node count %d is not supported", len(nodes))
		}
		if len(nodes) == int(clusterSharedArtifactReplicaCount) && clusterOperationRequiresSharedArtifactHA(operation) {
			storageNodes := nodes
			requireFullHA := true
			if operation.Kind == "node_remove" && operation.Attempt > 1 {
				fenced, err := r.removalRetryHasFencedTarget(ctx, operation, nodes)
				if err != nil {
					return err
				}
				if fenced {
					storageNodes, err = clusterRemovalSurvivorNodes(operation, nodes)
					if err != nil {
						return err
					}
					requireFullHA = false
				}
			}
			var err error
			if requireFullHA {
				err = r.waitForSharedArtifactStorageHA(ctx, storageNodes)
			} else {
				err = r.waitForSharedArtifactStorageState(ctx, storageNodes, int64(len(storageNodes)), false, false)
			}
			if err != nil {
				return fmt.Errorf("shared Agent artifact storage is not failure-safe: %w", err)
			}
		}
		if operation.Kind == "engine_update" {
			selected, err := clusterUpdateNodes(operation, nodes)
			if err != nil {
				return err
			}
			for _, node := range selected {
				if err := r.nodeActionJob(ctx, operation, clusterControllerStep{Name: "preflight:" + node.ID, NodeID: node.ID}, node, "PreflightRelease"); err != nil {
					return fmt.Errorf("node %s release preflight failed: %w", node.Name, err)
				}
			}
		}
		return nil
	}
	if step.Name == "pre_change_snapshot" {
		if operation.Kind == "k3s_update" {
			ordered, err := clusterUpdateNodes(operation, nodes)
			if err != nil {
				return err
			}
			if len(ordered) == 0 {
				return errors.New("K3s snapshot has no healthy target server")
			}
			if err := r.nodeActionJob(ctx, operation, clusterControllerStep{Name: "pre_change_snapshot:etcd", NodeID: ordered[0].ID}, ordered[0], "CreateEtcdSnapshot"); err != nil {
				return err
			}
		}
		if u, protected := ctx.Value(privateUpdateKey{}).(*privateUpdate); protected {
			if u == nil || u.kube != r.kube || r.protected == nil || r.namespace != "borealis" || r.db == nil || u.startup == nil || r.db != u.startup.pendingDB {
				return errExpansionHeld
			}
			return u.snapshot(ctx, r, operation)
		}
		return r.createCNPGBackup(ctx, operation)
	}
	if snapshotBoundary(operation, step.Name) {
		if err := r.recheckRecoveryPoint(ctx, operation); err != nil {
			return fmt.Errorf("pre-change recovery check: %w", err)
		}
	}
	if step.Name == "prepare_postgres_removal" {
		return r.preparePostgresRemoval(ctx, operation, nodes)
	}
	if step.Name == "scale_postgres_membership" {
		return r.scaleCNPGMembership(ctx, int(coerceInt64(operation.Payload["target_size"])), operation, nodes)
	}
	if step.Name == "scale_shared_artifact_membership" {
		if plannedClusterRemoval(operation) {
			if err := r.requireRemovalCohortAbsent(ctx, operation, nodes); err != nil {
				return err
			}
		}
		survivors, err := clusterRemovalSurvivorNodes(operation, nodes)
		if err != nil {
			return err
		}
		return r.waitForSharedArtifactStorageState(ctx, survivors, coerceInt64(operation.Payload["target_size"]), true, true)
	}
	if step.Name == "expand_schema" || step.Name == "finalize_schema" {
		node := clusterNodeByID(nodes, step.NodeID)
		if node.ID == "" {
			return errors.New("schema phase target is not an active node")
		}
		if step.Name == "finalize_schema" {
			if !clusterAllNodesAtRevision(nodes, operation.TargetSHA) {
				// Node-scoped updates keep contract work pending until last active
				// node reaches target revision through later explicit update.
				return nil
			}
		}
		phase := strings.TrimSuffix(step.Name, "_schema")
		phaseOperation := operation
		phaseOperation.Payload = copyMap(operation.Payload)
		phaseOperation.Payload["schema_phase"] = phase
		return r.nodeActionJob(ctx, phaseOperation, step, node, "RunSchemaPhase")
	}
	if step.Name == "verify_cluster" && operation.Kind == "engine_update" && len(nodes) == 3 && clusterAllNodesAtRevision(nodes, operation.TargetSHA) {
		if err := r.upgradeFailoverQuorum(ctx); err != nil {
			return fmt.Errorf("verify managed PostgreSQL failover quorum: %w", err)
		}
	}
	if step.Name == "verify_cluster" || step.Name == "verify_quorum" || step.Name == "verify_postgres" {
		if step.Name == "verify_quorum" && plannedClusterRemoval(operation) {
			if err := r.requireRemovalCohortAbsent(ctx, operation, nodes); err != nil {
				return err
			}
		}
		return r.verifyReadyEndpoints(ctx)
	}
	if step.Name == "apply_cluster_foundation" {
		nodeName := cleanText(operation.Payload["node_name"])
		node := clusterControllerNode{ID: operation.ID, Name: nodeName}
		return r.nodeActionJob(ctx, operation, step, node, "EnrollCluster")
	}
	if step.Name == "migrate_postgres" {
		return r.verifyCNPGMigration(ctx)
	}
	if step.Name == "postgres_role_change" {
		node := clusterNodeByID(nodes, step.NodeID)
		if node.ID == "" {
			return errors.New("PostgreSQL target is not active")
		}
		return r.ensurePostgresPrimaryOnNode(ctx, node.Name)
	}
	if step.Name == "apply_membership" && operation.Kind == "membership_admit" {
		return r.admitPendingMembers(ctx, operation, nodes)
	}
	if step.Name == "apply_membership" {
		return r.recordClusterIntent(ctx, operation, step)
	}
	if step.Name == "hmr_reconcile_vip_placement" {
		node := clusterNodeByID(nodes, step.NodeID)
		if node.ID == "" {
			return errors.New("HMR VIP reconciliation target disappeared")
		}
		return r.nodeActionJob(ctx, operation, step, node, "ReconcileVIPPlacement")
	}
	if step.Name == "hmr_move_roles" {
		node := clusterNodeByID(nodes, step.NodeID)
		if err := r.ensurePostgresPrimaryOnNode(ctx, node.Name); err != nil {
			return err
		}
		if err := r.waitPostgresClusterSynchronizedOnNode(ctx, node.Name); err != nil {
			return err
		}
		for _, candidate := range nodes {
			target := candidate.ID == node.ID
			if err := r.setNodeRoleEligibility(ctx, candidate.Name, target); err != nil {
				return err
			}
		}
		return r.waitVIPAndWireGuardOwner(ctx, node.Name)
	}
	if step.Name == "hmr_move_roles_to_standby" {
		targetID := firstText(operation.TargetNodeID, cleanText(operation.Payload["hmr_node_id"]))
		target := clusterNodeByID(nodes, targetID)
		standby := clusterNodeByID(nodes, step.NodeID)
		if target.ID == "" || standby.ID == "" || target.ID == standby.ID {
			return errors.New("HMR production restore lacks distinct active role targets")
		}
		if err := r.ensurePostgresPrimaryOnNode(ctx, standby.Name); err != nil {
			return err
		}
		if err := r.waitPostgresClusterSynchronizedOnNode(ctx, standby.Name); err != nil {
			return err
		}
		if err := r.setNodeRoleEligibility(ctx, standby.Name, true); err != nil {
			return err
		}
		if err := r.setNodeRoleEligibility(ctx, target.Name, false); err != nil {
			return err
		}
		// PostgreSQL is deliberately pinned to the first restored standby, but
		// kube-vip may elect any standby restored by the preceding steps.
		var restoredOwners []string
		for _, node := range nodes {
			if node.ID != targetID {
				restoredOwners = append(restoredOwners, node.Name)
			}
		}
		return r.waitVIPAndWireGuardOwnersAwayFrom(ctx, target.Name, restoredOwners)
	}
	if step.Name == "hmr_fence_target_roles" {
		target := clusterNodeByID(nodes, step.NodeID)
		if target.ID == "" {
			return errors.New("saved HMR target unavailable")
		}
		return r.setNodeRoleEligibility(ctx, target.Name, false)
	}
	if step.Name == "hmr_drain_standby" {
		for _, node := range nodes {
			state := "drained"
			edge := "false"
			if node.ID == step.NodeID {
				state = "active"
				edge = "true"
			}
			if err := r.patchNodeLabels(ctx, node.Name, map[string]string{"borealis.io/application-state": state, "borealis.io/control-plane-eligible": edge, "borealis.io/edge-eligible": edge, "borealis.io/hmr-target": strconv.FormatBool(node.ID == step.NodeID)}); err != nil {
				return err
			}
			if node.ID != step.NodeID {
				drainStep := clusterControllerStep{Name: "hmr:" + node.ID + ":enter_drain", NodeID: node.ID}
				if err := r.nodeActionJob(ctx, operation, drainStep, node, "EnterApplicationDrain"); err != nil {
					return err
				}
				if err := r.waitNodeEndpointsWithdrawn(ctx, node.Name); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if step.Name == "hmr_stage_pinned_release" {
		node := clusterNodeByID(nodes, step.NodeID)
		stage := operation
		stage.TargetRelease = cleanText(operation.Payload["baseline_release"])
		stage.TargetSHA = cleanText(operation.Payload["baseline_sha"])
		return r.nodeActionJob(ctx, stage, step, node, "StagePinnedRelease")
	}
	if step.Name == "hmr_activate_target" || step.Name == "hmr_verify_target" {
		node := clusterNodeByID(nodes, step.NodeID)
		if node.ID == "" {
			return errors.New("HMR target disappeared")
		}
		if step.Name == "hmr_verify_target" {
			if err := r.nodeActionJob(ctx, operation, step, node, "InspectHealth"); err != nil {
				return err
			}
			return r.minimumReadySoak(ctx, node.Name)
		}
		if err := r.patchNodeLabels(ctx, node.Name, map[string]string{"borealis.io/application-state": "active", "borealis.io/control-plane-eligible": "true", "borealis.io/edge-eligible": "true", "borealis.io/scheduler-eligible": "true", "borealis.io/postgres-primary-eligible": "true", "borealis.io/hmr-target": "true"}); err != nil {
			return err
		}
		return r.nodeActionJob(ctx, operation, step, node, "ExitApplicationDrain")
	}
	if step.Name == "hmr_restore_pinned_release" {
		node := clusterNodeByID(nodes, step.NodeID)
		if node.ID == "" {
			return errors.New("saved HMR target unavailable")
		}
		restore, err := hmrPinnedRestoreOperation(operation, node)
		if err != nil {
			return err
		}
		if err := r.nodeActionJob(ctx, restore, clusterControllerStep{Name: step.Name + ":stage", NodeID: node.ID}, node, "StagePinnedRelease"); err != nil {
			return err
		}
		return r.nodeActionJob(ctx, restore, clusterControllerStep{Name: step.Name + ":deploy", NodeID: node.ID}, node, "RedeployStagedRevision")
	}
	if step.Name == "hmr_inspect_candidate" || step.Name == "hmr_candidate_soak" || step.Name == "hmr_promote_candidate" {
		node := clusterNodeByID(nodes, step.NodeID)
		if node.ID == "" {
			return errors.New("saved HMR target unavailable")
		}
		restore, err := hmrPinnedRestoreOperation(operation, node)
		if err != nil {
			return err
		}
		switch step.Name {
		case "hmr_inspect_candidate":
			return r.nodeActionJob(ctx, restore, step, node, "InspectCandidateHealth")
		case "hmr_promote_candidate":
			return r.nodeActionJob(ctx, restore, step, node, "PromoteCandidate")
		default:
			if err := r.nodeActionJob(ctx, restore, clusterControllerStep{Name: step.Name + ":start", NodeID: node.ID}, node, "InspectCandidateHealth"); err != nil {
				return err
			}
			if err := r.waitOperationSoak(ctx, "candidate"); err != nil {
				return err
			}
			return r.nodeActionJob(ctx, restore, clusterControllerStep{Name: step.Name + ":finish", NodeID: node.ID}, node, "InspectCandidateHealth")
		}
	}
	if step.Name == "hmr_verify_production" {
		node := clusterNodeByID(nodes, step.NodeID)
		if err := r.nodeActionJob(ctx, operation, step, node, "InspectHealth"); err != nil {
			return err
		}
		return r.minimumReadySoak(ctx, node.Name)
	}
	if strings.HasPrefix(step.Name, "node:") {
		node := clusterNodeByID(nodes, step.NodeID)
		if node.ID == "" {
			return errors.New("operation target is not an active node")
		}
		action := strings.TrimPrefix(step.Name, "node:"+step.NodeID+":")
		var removalFence clusterRemovalFence
		var removalNode map[string]any
		if plannedClusterRemoval(operation) {
			var err error
			removalFence, removalNode, err = r.removalFenceStatus(ctx, operation, node)
			if err != nil {
				return err
			}
			if textInSet(action, "remove_etcd_membership", "wait_member_fenced", "delete_member_node", "verify_member_removed") && removalFence.AcknowledgedAt == 0 {
				return removalFenceRequired(node.Name)
			}
			if removalFence.AcknowledgedAt > 0 && textInSet(action, "transfer_roles", "enter_drain", "prepare_member_removal") {
				return nil
			}
		}
		switch action {
		case "reconcile_vip_placement":
			return r.nodeActionJob(ctx, operation, step, node, "ReconcileVIPPlacement")
		case "transfer_roles":
			if operation.Kind == "node_remove" {
				return r.transferRemovalRolesAway(ctx, operation, node, nodes)
			}
			return r.transferRolesAway(ctx, node, nodes, operation.Kind == "node_maintenance")
		case "enter_drain":
			return r.nodeActionJob(ctx, operation, step, node, "EnterApplicationDrain")
		case "wait_endpoint_withdrawal":
			return r.waitNodeEndpointsWithdrawn(ctx, node.Name)
		case "prepare_member_removal":
			if err := r.recordClusterIntent(ctx, operation, step); err != nil {
				return err
			}
			return r.prepareRemovalFence(ctx, operation, node)
		case "remove_etcd_membership":
			// Keep kubelet available until the target workloads actually exit.
			// K3s uses KillMode=process and surviving shims can outlive membership.
			annotations := clusterStringMap(nestedMap(removalNode, "metadata")["annotations"])
			if removalFence.AcknowledgedAt > 0 && removalNode != nil && annotations[clusterK3sEtcdRemoveAnnotation] != "true" && annotations[clusterK3sEtcdRemovedNameAnnotation] == "" {
				if err := r.drainFencedWorkloads(ctx, node.Name); err != nil {
					return err
				}
			}
			return r.removeEtcdMembership(ctx, node.Name, removalFence)
		case "wait_member_fenced":
			return r.waitNodeNotReady(ctx, node.Name)
		case "delete_member_node":
			if plannedClusterRemoval(operation) {
				return r.deleteNodeResourceWithFence(ctx, node.Name, &removalFence)
			}
			if _, fenced := operation.Payload[poweredOffRepairKey]; fenced {
				return r.checkPoweredOffRepairNode(ctx, operation, node, true)
			}
			return r.deleteNodeResource(ctx, node.Name)
		case "verify_member_removed":
			if plannedClusterRemoval(operation) {
				if removalNode != nil {
					return errors.New("removed Engine still registered; keep it fenced")
				}
				if err := r.awaitLocalRetirement(ctx, operation, removalFence); err != nil {
					return err
				}
			}
			return r.verifyMemberRemoved(ctx, operation, node.Name, nodes)
		case "fetch_release":
			return r.nodeActionJob(ctx, operation, step, node, "FetchRelease")
		case "stage_revision_images":
			return r.nodeActionJob(ctx, operation, step, node, "StageRevisionImages")
		case "redeploy_revision":
			return r.nodeActionJob(ctx, operation, step, node, "RedeployRevision")
		case "apply_k3s_upgrade":
			return r.applyK3sUpgrade(ctx, operation, node)
		case "wait_k3s_ready":
			return r.verifyK3sNodeVersion(ctx, node.Name, operation.TargetRelease)
		case "post_k3s_conformance":
			if err := r.nodeActionJob(ctx, operation, step, node, "RunK3sProbeConformance"); err != nil {
				return err
			}
			return r.cleanupK3sUpgrade(ctx, operation, node.Name)
		case "inspect_candidate_health":
			return r.nodeActionJob(ctx, operation, step, node, "InspectCandidateHealth")
		case "minimum_candidate_soak":
			if err := r.nodeActionJob(ctx, operation, clusterControllerStep{Name: step.Name + ":start", NodeID: node.ID}, node, "InspectCandidateHealth"); err != nil {
				return err
			}
			if err := r.waitOperationSoak(ctx, "candidate"); err != nil {
				return err
			}
			return r.nodeActionJob(ctx, operation, clusterControllerStep{Name: step.Name + ":finish", NodeID: node.ID}, node, "InspectCandidateHealth")
		case "promote_candidate":
			return r.nodeActionJob(ctx, operation, step, node, "PromoteCandidate")
		case "prepare_restore":
			return r.nodeActionJob(ctx, operation, step, node, "PrepareApplicationRestore")
		case "inspect_health":
			return r.nodeActionJob(ctx, operation, step, node, "InspectHealth")
		case "minimum_ready_soak", "minimum_role_soak":
			if err := r.minimumReadySoak(ctx, node.Name); err != nil {
				return err
			}
			return r.verifyMaintenanceArtifact(ctx, operation, node, newRecoveryPodHTTPClient(clusterControllerLeaseAcquireTimeout))
		case "restore_roles":
			update, private := ctx.Value(privateUpdateKey{}).(*privateUpdate)
			if private && (update == nil || update.observing || r.protected == nil || r.protected.origin != update.writer.origin || update.kube != r.kube || update.owner.Holder != r.controllerHolder || !update.target(operation, nodes) || step.Name != update.step || update.access == "" || !time.Now().Before(update.validUntil)) {
				return errExpansionHeld
			}
			if operation.Kind == "node_maintenance" {
				if err := r.maintenanceRoleLabels(ctx, operation, node, true); err != nil {
					return err
				}
				if err := r.scaleNodeWorkloadWithReadiness(ctx, node.Name, "wireguard-tunnel", true, false); err != nil {
					return err
				}
			} else if err := r.setNodeRoleEligibility(ctx, node.Name, true); err != nil {
				return err
			}
			if len(nodes) == 1 {
				// Direct 1/1 has a permanent tunnel deployment without kube-vip.
				// setNodeRoleEligibility already selected it. The next checkpoint
				// rechecks the access binding before allowing step advancement.
				if private && update.access == "Direct" {
					ready, err := r.recoveryDeploymentReady(ctx, node.Name, "wireguard-tunnel")
					if err != nil || !ready {
						return errors.Join(errExpansionHeld, err)
					}
					return nil
				}
				return r.waitVIPAndWireGuardOwner(ctx, node.Name)
			}
			return nil
		case "inspect_role_health":
			return r.nodeActionJob(ctx, operation, step, node, "InspectHealth")
		case "exit_drain":
			if err := r.nodeActionJob(ctx, operation, step, node, "ExitApplicationDrain"); err != nil {
				return err
			}
			return r.patchNodeLabels(ctx, node.Name, map[string]string{"borealis.io/hmr-target": "false"})
		}
	}
	return fmt.Errorf("unsupported cluster controller step %q", step.Name)
}

func clusterOperationSupportsTwoNodeRecovery(operation clusterControllerOperation, activeNodes int) bool {
	if activeNodes != 2 {
		return false
	}
	switch operation.Kind {
	case "membership_admit", "postgres_emergency_failover":
		return true
	case "node_maintenance":
		return cleanText(operation.Payload["action"]) == "exit"
	default:
		return false
	}
}

func clusterOperationRequiresSharedArtifactHA(operation clusterControllerOperation) bool {
	switch operation.Kind {
	case "engine_update", "k3s_update", "hmr_start":
		return true
	case "node_maintenance":
		return cleanText(operation.Payload["action"]) == "enter"
	case "node_remove":
		emergency, _ := operation.Payload["emergency"].(bool)
		return !emergency
	default:
		return false
	}
}

func completedRemovalClusterState(targetSize int64, emergency bool) (int64, string) {
	if emergency {
		return 3, "Degraded Quorum"
	}
	return targetSize, "Healthy"
}

func hmrPinnedRestoreOperation(operation clusterControllerOperation, node clusterControllerNode) (clusterControllerOperation, error) {
	sha := firstText(operation.TargetSHA, cleanText(operation.Payload["baseline_sha"]), node.ReleaseSHA)
	release := firstText(operation.TargetRelease, cleanText(operation.Payload["baseline_release"]), node.ReleaseTag)
	if !validClusterBaselineRelease(release, sha) {
		return clusterControllerOperation{}, errors.New("saved pinned cluster baseline is unavailable")
	}
	restore := operation
	restore.TargetSHA = sha
	restore.TargetRelease = release
	return restore, nil
}

func validateCurrentReleaseAdmission(activeNodes, pendingAdmissions int) error {
	if (activeNodes == 1 && pendingAdmissions == 2) || (activeNodes == 2 && pendingAdmissions == 1) {
		return nil
	}
	return fmt.Errorf("membership admission from %d active node(s) with %d pending node(s) is unsupported; current release restores exactly three active nodes and odd membership changes beyond three nodes are future roadmap work", activeNodes, pendingAdmissions)
}

func (r *kubernetesClusterStepRunner) admitPendingMembers(ctx context.Context, operation clusterControllerOperation, activeNodes []clusterControllerNode) error {
	// The old count-only database path cannot be selected on a protected
	// runner. Its scoped copy must still prove the exact live reservation.
	if r.protected != nil {
		bound := clusterSSHPreparedAdmissionRuntimeFrom(ctx)
		if bound == nil || bound.check == nil || r.membership == nil || bound.operation.ID != operation.ID ||
			bound.operation.Attempt != operation.Attempt || bound.check(ctx) != nil || len(activeNodes) != 1 {
			return errExpansionHeld
		}
	}
	ids := anySlice(operation.Payload["admission_ids"])
	names := anySlice(operation.Payload["node_names"])
	baselineRelease := cleanText(operation.Payload["baseline_release"])
	baselineSHA := cleanText(operation.Payload["baseline_sha"])
	if err := validateCurrentReleaseAdmission(len(activeNodes), len(ids)); err != nil {
		return err
	}
	if len(names) != len(ids) || !validClusterBaselineRelease(baselineRelease, baselineSHA) {
		return errors.New("membership admission lacks pinned cluster baseline")
	}
	pending := make([]clusterControllerNode, 0, len(ids))
	for index := range ids {
		node := clusterControllerNode{ID: cleanText(ids[index]), Name: cleanText(names[index]), ReleaseTag: baselineRelease, ReleaseSHA: baselineSHA}
		if !clusterUUIDRE.MatchString(node.ID) || !clusterControllerNodeRegex.MatchString(node.Name) {
			return errors.New("membership admission contains invalid node identity")
		}
		pending = append(pending, node)
	}
	mutated := r.membership != nil && len(r.membership.prior) > 0
	preparedContainment := clusterSSHPreparedAdmissionRuntimeFrom(ctx) != nil
	contain := func(cause error) error {
		if !mutated || !preparedContainment {
			return cause
		}
		return errors.Join(cause, r.containClusterSSHPreparedAdmissionTargets(ctx, operation, pending))
	}
	newSize := len(activeNodes) + len(pending)
	for _, node := range pending {
		if err := r.waitNodeReady(ctx, node.Name); err != nil {
			return contain(err)
		}
		// The first native dispatch can only follow both drained label
		// patches. Reapplying those after a committed exit would undo activation.
		if r.membership != nil && len(r.membership.prior) > 0 {
			continue
		}
		mutated = true
		if bound := clusterSSHPreparedAdmissionRuntimeFrom(ctx); bound != nil {
			bound.mutated = true
		}
		if err := r.patchNodeLabels(ctx, node.Name, map[string]string{
			"borealis.io/application-state":         "drained",
			"borealis.io/control-plane-eligible":    "false",
			"borealis.io/edge-eligible":             "false",
			"borealis.io/scheduler-eligible":        "false",
			"borealis.io/postgres-primary-eligible": "false",
			"borealis.io/hmr-target":                "false",
		}); err != nil {
			return contain(err)
		}
	}
	k3sVersion := cleanText(operation.Payload["k3s_version"])
	if !clusterK3sRE.MatchString(k3sVersion) {
		return errors.New("membership admission lacks stable K3s version")
	}
	for _, node := range pending {
		action := clusterAdmissionConformanceAction(node.ID, k3sVersion)
		conformance := operation
		conformance.TargetNodeID = node.ID
		conformance.TargetRelease = action.targetRelease
		if err := r.nodeActionJob(ctx, conformance, clusterControllerStep{Name: action.stepName, NodeID: node.ID}, node, action.verb); err != nil {
			return contain(err)
		}
	}
	var retired *replicaCustody
	if len(activeNodes) == 2 {
		var err error
		retired, err = r.prepareReplicaSlot(ctx, operation, activeNodes)
		if err != nil {
			return contain(fmt.Errorf("replacement stopped before database expansion; verify retired claim custody, references and backups: %w", err))
		}
	}
	if r.protected == nil {
		if err := r.expandCNPGForAdmission(ctx, len(activeNodes) == 2, retired); err != nil {
			return contain(err)
		}
	} else if err := r.membership.check(ctx); err != nil {
		return contain(err)
	}
	if retired != nil {
		if err := r.verifyReplacementStorage(ctx, *retired, pending[0].Name); err != nil {
			if emit, ok := ctx.Value(clusterSSHPreparationObserverKey{}).(func(string)); ok {
				emit("check=admission_retired_claim stage=post_scale_storage reason=distinct_storage_unverified")
			}
			return contain(fmt.Errorf("verify separate replacement and retained volumes: %w", err))
		}
	}
	storageNodes := append(append(make([]clusterControllerNode, 0, newSize), activeNodes...), pending...)
	if err := r.waitForAdmissionArtifacts(ctx, storageNodes); err != nil {
		return contain(fmt.Errorf("shared Agent artifact storage did not reach one healthy replica per Engine: %w", err))
	}
	for _, node := range pending {
		redeploy := operation
		redeploy.TargetNodeID = node.ID
		redeploy.TargetRelease = baselineRelease
		redeploy.TargetSHA = baselineSHA
		for _, action := range clusterAdmissionWorkloadActions(node.ID) {
			actionOperation := redeploy
			if action.targetRelease != "" {
				actionOperation.TargetRelease = action.targetRelease
			}
			if err := r.nodeActionJob(ctx, actionOperation, clusterControllerStep{Name: action.stepName, NodeID: node.ID}, node, action.verb); err != nil {
				return contain(err)
			}
			if action.soakAfter {
				if !r.membership.completed(action.stepName + ":soak") {
					if err := r.waitOperationSoak(ctx, action.stepName); err != nil {
						return contain(err)
					}
				}
				if err := r.nodeActionJob(ctx, actionOperation, clusterControllerStep{Name: action.stepName + ":soak", NodeID: node.ID}, node, action.verb); err != nil {
					return contain(err)
				}
			}
		}
		// Start and prove local WireGuard while all cluster roles remain fenced.
		// Eligibility is enabled only after active workload soak completes.
		if !r.membership.completed("admit:" + node.ID + ":active_health") {
			if err := r.scaleNodeWorkload(ctx, node.Name, "wireguard-tunnel", true); err != nil {
				return contain(err)
			}
		}
		healthStep := clusterControllerStep{Name: "admit:" + node.ID + ":active_health", NodeID: node.ID}
		if err := r.nodeActionJob(ctx, redeploy, healthStep, node, "InspectHealth"); err != nil {
			return contain(err)
		}
		if !r.membership.completed(healthStep.Name + ":soak") {
			if err := r.waitOperationSoak(ctx, healthStep.Name); err != nil {
				return contain(err)
			}
		}
		if err := r.nodeActionJob(ctx, redeploy, clusterControllerStep{Name: healthStep.Name + ":soak", NodeID: node.ID}, node, "InspectHealth"); err != nil {
			return contain(err)
		}
		if !r.membership.completed("admit:" + node.ID + ":role_health") {
			if err := r.patchNodeLabels(ctx, node.Name, map[string]string{
				"borealis.io/control-plane-eligible":    "true",
				"borealis.io/edge-eligible":             "true",
				"borealis.io/scheduler-eligible":        "true",
				"borealis.io/postgres-primary-eligible": "true",
			}); err != nil {
				return contain(err)
			}
		}
		activationErr := r.nodeActionJob(ctx, redeploy, clusterControllerStep{Name: "admit:" + node.ID + ":role_health", NodeID: node.ID}, node, "InspectHealth")
		if activationErr == nil && !r.membership.completed("admit:"+node.ID+":role_health:soak") {
			activationErr = r.waitOperationSoak(ctx, "admit:"+node.ID+":role_health")
		}
		if activationErr == nil {
			activationErr = r.nodeActionJob(ctx, redeploy, clusterControllerStep{Name: "admit:" + node.ID + ":role_health:soak", NodeID: node.ID}, node, "InspectHealth")
		}
		if activationErr == nil {
			activationErr = r.nodeActionJob(ctx, redeploy, clusterControllerStep{Name: "admit:" + node.ID + ":exit_drain", NodeID: node.ID}, node, "ExitApplicationDrain")
		}
		if activationErr != nil {
			if !preparedContainment {
				_ = r.patchNodeLabels(ctx, node.Name, map[string]string{
					"borealis.io/control-plane-eligible":    "false",
					"borealis.io/edge-eligible":             "false",
					"borealis.io/scheduler-eligible":        "false",
					"borealis.io/postgres-primary-eligible": "false",
				})
				_ = r.scaleNodeWorkload(ctx, node.Name, "wireguard-tunnel", false)
			}
			return contain(activationErr)
		}
	}
	if err := r.recordClusterIntent(ctx, operation, clusterControllerStep{Name: "apply_membership"}); err != nil {
		return contain(err)
	}
	return nil
}

func (r *kubernetesClusterStepRunner) waitForSharedArtifactStorageHA(ctx context.Context, nodes []clusterControllerNode) error {
	return r.waitForSharedArtifactStorageState(ctx, nodes, clusterSharedArtifactReplicaCount, true, false)
}

type admissionArtifactReadKey struct{}

type artifactAdmissionFailure struct {
	check string
	cause error
}

func (e *artifactAdmissionFailure) Error() string {
	return "shared artifact admission failed at " + e.check
}
func (e *artifactAdmissionFailure) Unwrap() error { return e.cause }

func (r *kubernetesClusterStepRunner) waitForSharedArtifactStorageState(ctx context.Context, nodes []clusterControllerNode, replicaCount int64, requireHealthy, exactReplicaCount bool) error {
	return r.waitForArtifactReplicas(ctx, nodes, replicaCount, requireHealthy, exactReplicaCount, nil)
}

// Keep progress local to this admission, including a two-survivor replacement.
// Once the desired count is established, observe convergence only. A different
// binding or replica intent must never cause a second write.
type admissionArtifactProgress struct {
	volume string
}

func (r *kubernetesClusterStepRunner) waitForAdmissionArtifacts(ctx context.Context, nodes []clusterControllerNode) error {
	return r.waitForArtifactReplicas(ctx, nodes, clusterSharedArtifactReplicaCount, true, false, &admissionArtifactProgress{})
}

func (r *kubernetesClusterStepRunner) waitForArtifactReplicas(ctx context.Context, nodes []clusterControllerNode, replicaCount int64, requireHealthy, exactReplicaCount bool, progress *admissionArtifactProgress) error {
	pollInterval := r.jobPollInterval
	if pollInterval <= 0 {
		pollInterval = 2 * time.Second
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var lastErr error
	bound := clusterSSHPreparedAdmissionRuntimeFrom(ctx)
	started := time.Now()
	retries := 0
	report := func(check, reason string) {
		if emit, ok := ctx.Value(clusterSSHPreparationObserverKey{}).(func(string)); ok {
			emit(fmt.Sprintf("check=admission_artifact_%s reason=%s reobservations=%d elapsed_ms=%d", check, reason, retries, time.Since(started).Milliseconds()))
		}
	}
	for {
		if err := r.observeArtifactReplicas(ctx, nodes, replicaCount, requireHealthy, exactReplicaCount, progress); err == nil {
			return nil
		} else {
			lastErr = err
		}
		// Only a failed observation can spend this budget. Never submit the
		// replica PATCH again after losing its acknowledgement.
		var failure *artifactAdmissionFailure
		if errors.As(lastErr, &failure) {
			reason, retry := admissionStatusFailure(ctx, failure.cause)
			if failure.check == "volume_patch" {
				report(failure.check, "outcome_unverified")
				return lastErr
			}
			if bound == nil || !retry || retries >= pairRecoveryAttempts || r.kube == bound.cleanupKube {
				report(failure.check, reason)
				return lastErr
			}
			delay := (8 * min(pollInterval, time.Second)) << retries
			log.Printf("SSH admission operation=%s attempt=%d check=admission_artifact_%s reason=%s reobservation=%d delay_ms=%d", bound.operation.ID, bound.operation.Attempt, failure.check, reason, retries+1, delay.Milliseconds())
			select {
			case <-ctx.Done():
				report(failure.check, "context_ended")
				return ctx.Err()
			case <-time.After(delay):
			}
			if ctx.Err() != nil || bound.check == nil || bound.check(ctx) != nil || ctx.Err() != nil {
				report(failure.check, "original_authority_or_response_custody_unavailable")
				return errClusterConflict
			}
			retries++
			continue
		}
		select {
		case <-ctx.Done():
			if bound != nil {
				report("replica_convergence", "context_ended")
			}
			return errors.Join(lastErr, ctx.Err())
		case <-ticker.C:
		}
	}
}

func (r *kubernetesClusterStepRunner) reconcileSharedArtifactStorage(ctx context.Context, nodes []clusterControllerNode) error {
	return r.reconcileSharedArtifactStorageState(ctx, nodes, clusterSharedArtifactReplicaCount, true, false)
}

func (r *kubernetesClusterStepRunner) reconcileSharedArtifactStorageState(ctx context.Context, nodes []clusterControllerNode, replicaCount int64, requireHealthy, exactReplicaCount bool) error {
	return r.observeArtifactReplicas(ctx, nodes, replicaCount, requireHealthy, exactReplicaCount, nil)
}

func (r *kubernetesClusterStepRunner) observeArtifactReplicas(ctx context.Context, nodes []clusterControllerNode, replicaCount int64, requireHealthy, exactReplicaCount bool, progress *admissionArtifactProgress) error {
	if r == nil || r.kube == nil {
		return errors.New("Kubernetes cluster runner is unavailable")
	}
	if len(nodes) == 0 || replicaCount < 1 || replicaCount > clusterSharedArtifactReplicaCount || int64(len(nodes)) < replicaCount {
		return errors.New("shared Agent artifact storage received invalid replica safety target")
	}
	wantedNodes := make(map[string]bool, len(nodes))
	for _, node := range nodes {
		if !clusterControllerNodeRegex.MatchString(node.Name) || wantedNodes[node.Name] {
			return errors.New("shared Agent artifact storage received invalid or duplicate Engine node identity")
		}
		wantedNodes[node.Name] = true
	}

	bound := clusterSSHPreparedAdmissionRuntimeFrom(ctx)
	read := func(check, path string, out any) error {
		if progress == nil {
			return r.kube.getJSON(ctx, path, out)
		}
		readCtx := ctx
		if bound != nil {
			readCtx = context.WithValue(ctx, admissionArtifactReadKey{}, path)
		}
		err := r.kube.getJSON(readCtx, path, out)
		if err != nil {
			return &artifactAdmissionFailure{check, err}
		}
		return nil
	}
	binding := func() (string, error) {
		pvcPath := fmt.Sprintf("/api/v1/namespaces/%s/persistentvolumeclaims/%s", r.namespace, clusterSharedArtifactPVCName)
		var pvc map[string]any
		if err := read("pvc", pvcPath, &pvc); err != nil {
			return "", fmt.Errorf("read shared Agent artifact PVC: %w", err)
		}
		pvcSpec := nestedMap(pvc, "spec")
		if cleanText(nestedMap(pvc, "status")["phase"]) != "Bound" {
			return "", errors.New("shared Agent artifact PVC is not Bound")
		}
		if !anyTextSliceContains(pvcSpec["accessModes"], "ReadWriteMany") {
			return "", errors.New("shared Agent artifact PVC is not ReadWriteMany")
		}
		volumeName := cleanText(pvcSpec["volumeName"])
		if !clusterControllerNodeRegex.MatchString(volumeName) {
			return "", errors.New("shared Agent artifact PVC has invalid bound volume identity")
		}

		var pv map[string]any
		if err := read("pv", "/api/v1/persistentvolumes/"+volumeName, &pv); err != nil {
			return "", fmt.Errorf("read shared Agent artifact PV: %w", err)
		}
		pvSpec := nestedMap(pv, "spec")
		claimRef := nestedMap(pvSpec, "claimRef")
		if cleanText(claimRef["namespace"]) != r.namespace || cleanText(claimRef["name"]) != clusterSharedArtifactPVCName {
			return "", errors.New("shared Agent artifact PV claim ownership does not match fixed Borealis PVC")
		}
		if !anyTextSliceContains(pvSpec["accessModes"], "ReadWriteMany") {
			return "", errors.New("shared Agent artifact PV is not ReadWriteMany")
		}
		csi := nestedMap(pvSpec, "csi")
		if cleanText(csi["driver"]) != clusterLonghornCSIDriver || cleanText(csi["volumeHandle"]) != volumeName {
			return "", errors.New("shared Agent artifact PV is not exact Longhorn volume")
		}

		return volumeName, nil
	}
	var volumeName string
	if progress != nil {
		volumeName = progress.volume
	}
	polling := volumeName != ""
	if !polling {
		var err error
		volumeName, err = binding()
		if err != nil {
			var failure *artifactAdmissionFailure
			if progress != nil && !errors.As(err, &failure) {
				return &artifactAdmissionFailure{"binding", err}
			}
			return err
		}
	}
	volumePath := fmt.Sprintf("/apis/longhorn.io/v1beta2/namespaces/%s/volumes/%s", clusterLonghornNamespace, volumeName)
	var volume map[string]any
	if err := read("volume", volumePath, &volume); err != nil {
		return fmt.Errorf("read shared Agent artifact Longhorn volume: %w", err)
	}
	volumeSpec := nestedMap(volume, "spec")
	volumeStatus := nestedMap(volume, "status")
	kubernetesStatus := nestedMap(volumeStatus, "kubernetesStatus")
	if cleanText(volumeSpec["accessMode"]) != "rwx" ||
		cleanText(kubernetesStatus["namespace"]) != r.namespace ||
		cleanText(kubernetesStatus["pvcName"]) != clusterSharedArtifactPVCName ||
		cleanText(kubernetesStatus["pvName"]) != volumeName {
		err := errors.New("Longhorn volume ownership or RWX mode does not match fixed shared Agent artifact PVC")
		if progress != nil {
			return &artifactAdmissionFailure{"volume_ownership", err}
		}
		return err
	}
	if current := coerceInt64(volumeSpec["numberOfReplicas"]); current < replicaCount || (exactReplicaCount && current != replicaCount) {
		if polling || (progress != nil && current < 1) {
			return &artifactAdmissionFailure{"volume_replica_intent", errClusterConflict}
		}
		patch := map[string]any{"spec": map[string]any{"numberOfReplicas": replicaCount}}
		var patched map[string]any
		if err := r.kube.doJSON(ctx, http.MethodPatch, volumePath, patch, "application/merge-patch+json", &patched, 30*time.Second); err != nil {
			if progress != nil {
				return &artifactAdmissionFailure{"volume_patch", err}
			}
			return fmt.Errorf("reconcile shared Agent artifact Longhorn replicas: %w", err)
		}
		if progress != nil {
			progress.volume = volumeName
		}
		return fmt.Errorf("Longhorn replica reconciliation started: %d of %d configured", current, replicaCount)
	}
	if progress != nil {
		progress.volume = volumeName
	}
	robustness := cleanText(volumeStatus["robustness"])
	if requireHealthy && robustness != "healthy" {
		return fmt.Errorf("Longhorn volume robustness is %q", robustness)
	}
	if !requireHealthy && !textInSet(robustness, "healthy", "degraded") {
		return fmt.Errorf("Longhorn volume robustness is %q", robustness)
	}

	replicaPath := fmt.Sprintf("/apis/longhorn.io/v1beta2/namespaces/%s/replicas?labelSelector=%s", clusterLonghornNamespace, url.QueryEscape("longhornvolume="+volumeName))
	var replicas map[string]any
	if err := read("replicas", replicaPath, &replicas); err != nil {
		return fmt.Errorf("read shared Agent artifact Longhorn replicas: %w", err)
	}
	healthyNodes := make(map[string]bool, len(wantedNodes))
	for _, raw := range anySlice(replicas["items"]) {
		replica, _ := raw.(map[string]any)
		spec := nestedMap(replica, "spec")
		status := nestedMap(replica, "status")
		nodeName := cleanText(spec["nodeID"])
		evictionRequested, _ := spec["evictionRequested"].(bool)
		if wantedNodes[nodeName] && cleanText(spec["failedAt"]) == "" && cleanText(spec["healthyAt"]) != "" &&
			cleanText(spec["desireState"]) == "running" && cleanText(status["currentState"]) == "running" && !evictionRequested {
			healthyNodes[nodeName] = true
		}
	}
	missing := make([]string, 0, len(wantedNodes))
	for nodeName := range wantedNodes {
		if !healthyNodes[nodeName] {
			missing = append(missing, nodeName)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("Longhorn lacks healthy running replica on Engine node(s): %s", strings.Join(missing, ", "))
	}
	// Recheck the fixed claim before accepting asynchronously converged replicas.
	if polling {
		current, err := binding()
		if err != nil {
			var failure *artifactAdmissionFailure
			if errors.As(err, &failure) {
				return err
			}
			return &artifactAdmissionFailure{"binding", err}
		}
		if current != volumeName {
			return &artifactAdmissionFailure{"binding_changed", errClusterConflict}
		}
	}
	return nil
}

func anyTextSliceContains(value any, wanted string) bool {
	for _, raw := range anySlice(value) {
		if cleanText(raw) == wanted {
			return true
		}
	}
	return false
}

func (r *kubernetesClusterStepRunner) waitNodeReady(ctx context.Context, nodeName string) error {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		ready, err := r.nodeReady(ctx, nodeName)
		if err != nil {
			return err
		}
		if ready {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("node %s did not join Ready: %w", nodeName, ctx.Err())
		case <-ticker.C:
		}
	}
}

func validateCNPGMembershipSize(size int) error {
	if size < 1 || size > 3 {
		return fmt.Errorf("unsupported CloudNativePG membership size %d", size)
	}
	return nil
}

func requiredCNPGSynchronousPolicy() map[string]any {
	return map[string]any{"method": "any", "number": int64(1), "dataDurability": "required", "failoverQuorum": true}
}

// A legacy annotation takes precedence over the native field. Never silently
// override an explicit operator policy or accept a filtered API response.
func managedFailoverQuorum(cluster map[string]any) bool {
	_, legacy := nestedMap(nestedMap(cluster, "metadata"), "annotations")["alpha.cnpg.io/failoverQuorum"]
	return !legacy && sourceJSONEqual(nestedMap(nestedMap(cluster, "spec"), "postgresql")["synchronous"], requiredCNPGSynchronousPolicy())
}

// Application redeploy alone does not update the database instance managers.
// Check the completed bootstrap images once at the policy adoption boundary.
// CNPG 1.30.0 can lose a pending reload and publish unsafe failover evidence.
func (r *kubernetesClusterStepRunner) verifyQuorumBootstrap(ctx context.Context, uid string, status map[string]any) error {
	path := fmt.Sprintf("/api/v1/namespaces/%s/pods?labelSelector=cnpg.io%%2Fcluster%%3Dborealis-postgres", r.namespace)
	var raw json.RawMessage
	if err := r.kube.getJSON(ctx, path, &raw); err != nil {
		return err
	}
	list, err := decodeClusterSSHStorageObject(raw)
	if err != nil || cleanText(nestedMap(list, "metadata")["continue"]) != "" {
		return errors.New("incomplete CloudNativePG instance evidence for failover quorum")
	}
	owner := clusterSSHStorageIdentity{Name: "borealis-postgres", UID: uid}
	remaining := nestedMap(status, "instancesReportedState")
	if len(remaining) != 3 {
		return errClusterConflict
	}
	seen := make(map[string]bool)
	for _, item := range anySlice(list["items"]) {
		pod, _ := item.(map[string]any)
		meta := nestedMap(pod, "metadata")
		name := cleanText(meta["name"])
		if remaining[name] == nil || seen[name] || meta["deletionTimestamp"] != nil || !clusterSSHStorageOwner(pod, owner) {
			return errors.New("unexpected or changing CloudNativePG instance during failover quorum verification")
		}
		if _, ok := observeClusterSSHPostgresBootstrap(clusterSSHStorageMap(pod, "spec"), clusterSSHStorageMap(pod, "status")); !ok {
			return errors.New("failover quorum requires the pinned CloudNativePG instance manager on every database pod; verify the operator rollout before continuing")
		}
		seen[name] = true
	}
	if len(seen) != 3 {
		return errors.New("missing CloudNativePG instances during failover quorum verification")
	}
	return nil
}

// Only a completed whole-cohort revision transition can adopt the old
// Borealis ANY 1 policy. Conditional merge preserves every other setting.
// Re-entry after a lost reply sees the desired state and does not patch again.
func (r *kubernetesClusterStepRunner) upgradeFailoverQuorum(ctx context.Context) error {
	path := fmt.Sprintf("/apis/postgresql.cnpg.io/v1/namespaces/%s/clusters/borealis-postgres", r.namespace)
	var cluster map[string]any
	if err := r.kube.getJSON(ctx, path, &cluster); err != nil {
		return err
	}
	meta, spec, status := nestedMap(cluster, "metadata"), nestedMap(cluster, "spec"), nestedMap(cluster, "status")
	uid, rv := cleanText(meta["uid"]), cleanText(meta["resourceVersion"])
	postgres := nestedMap(spec, "postgresql")
	_, override := nestedMap(meta, "annotations")["alpha.cnpg.io/failoverQuorum"]
	if override || !clusterUUIDRE.MatchString(uid) || rv == "" || meta["deletionTimestamp"] != nil ||
		nestedMap(meta, "labels")["app.kubernetes.io/part-of"] != "borealis" ||
		!sourceJSONEqual(spec["instances"], 3) || nestedMap(postgres, "parameters")["synchronous_commit"] != "on" {
		return errClusterConflict
	}
	if err := r.verifyQuorumBootstrap(ctx, uid, status); err != nil {
		return err
	}
	if managedFailoverQuorum(cluster) {
		return nil
	}
	previous := requiredCNPGSynchronousPolicy()
	delete(previous, "failoverQuorum")
	if !sourceJSONEqual(postgres["synchronous"], previous) || status["phase"] != "Cluster in healthy state" ||
		status["currentPrimary"] != status["targetPrimary"] || !sourceJSONEqual(status["readyInstances"], 3) {
		return errClusterConflict
	}
	rows, err := r.readAdmissionReplication(ctx)
	if err != nil {
		return err
	}
	if !admissionStandbysReady(status, rows, true) {
		return errClusterConflict
	}
	patch := map[string]any{"metadata": map[string]any{"uid": uid, "resourceVersion": rv},
		"spec": map[string]any{"postgresql": map[string]any{"synchronous": map[string]any{"failoverQuorum": true}}}}
	var result map[string]any
	if err := r.kube.doJSON(ctx, http.MethodPatch, path, patch, "application/merge-patch+json", &result, 30*time.Second); err != nil {
		return err
	}
	if nestedMap(result, "metadata")["uid"] != uid || !managedFailoverQuorum(result) {
		return errors.New("CloudNativePG did not retain the requested failover quorum policy")
	}
	return nil
}

type admissionCNPGStatusReadKey struct{}

// Scaling a sole primary and requiring a synchronous standby in the same patch
// blocks commits, including controller lease renewals, while the replica copies.
func (r *kubernetesClusterStepRunner) expandCNPGForAdmission(ctx context.Context, replacement bool, retired *replicaCustody) (resultErr error) {
	if r.protected != nil {
		return errExpansionHeld
	}
	path := fmt.Sprintf("/apis/postgresql.cnpg.io/v1/namespaces/%s/clusters/borealis-postgres", r.namespace)
	check := "admission_cnpg_scale_instances"
	reason := "scale_request_failed"
	reobservations := 0
	started := time.Now()
	defer func() {
		if emit, ok := ctx.Value(clusterSSHPreparationObserverKey{}).(func(string)); ok && resultErr != nil {
			emit(fmt.Sprintf("check=%s reason=%s reobservations=%d elapsed_ms=%d", check, reason, reobservations, time.Since(started).Milliseconds()))
		}
	}()
	var cluster map[string]any
	var uid string
	if retired != nil {
		uid = retired.OwnerUID
	}
	if !replacement {
		if err := r.kube.doJSON(ctx, http.MethodPatch, path, map[string]any{"spec": map[string]any{"instances": 3}},
			"application/merge-patch+json", &cluster, 30*time.Second); err != nil {
			return err
		}
		uid = cleanText(nestedMap(cluster, "metadata")["uid"])
		if !clusterUUIDRE.MatchString(uid) {
			reason = "invalid_cluster_uid"
			return errClusterConflict
		}
	}
	policyRequested := replacement
	scaleRequested := !replacement
	interval := r.jobPollInterval
	if interval <= 0 || interval > 3*time.Second {
		interval = 3 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	bound := clusterSSHPreparedAdmissionRuntimeFrom(ctx)
	readCtx := ctx
	if bound != nil {
		readCtx = context.WithValue(ctx, admissionCNPGStatusReadKey{}, path)
	}
	// A rejected resourceVersion consumes the same finite recovery window
	// as an interrupted status read. A missing acknowledgement is terminal.
	reobserve := func(cause error) error {
		if ctx.Err() != nil {
			reason = "admission_context_ended"
			return ctx.Err()
		}
		if reobservations >= pairRecoveryAttempts || (bound != nil && r.kube == bound.cleanupKube) {
			return cause
		}
		delay := (8 * min(interval, time.Second)) << reobservations
		select {
		case <-ctx.Done():
			reason = "admission_context_ended"
			return ctx.Err()
		case <-time.After(delay):
		}
		if bound != nil {
			if ctx.Err() != nil || bound.check == nil || bound.check(ctx) != nil || ctx.Err() != nil {
				reason = "original_authority_or_response_custody_unavailable"
				return errClusterConflict
			}
			log.Printf("SSH admission operation=%s attempt=%d check=%s reason=%s reobservation=%d", bound.operation.ID, bound.operation.Attempt, check, reason, reobservations+1)
		}
		reobservations++
		return nil
	}
	var rejectedVersion string
	// Only a definitive 409 can authorize a new guarded write. The caller
	// must re-read the object and re-establish the prerequisites first.
	guardedPatch := func(version string, spec map[string]any) (bool, error) {
		if version == "" || ctx.Err() != nil {
			reason = "resource_version_or_context_unavailable"
			return false, errClusterConflict
		}
		patch := map[string]any{"metadata": map[string]any{"uid": uid, "resourceVersion": version}, "spec": spec}
		err := r.kube.doJSON(ctx, http.MethodPatch, path, patch, "application/merge-patch+json", nil, 30*time.Second)
		if err == nil {
			return true, nil
		}
		if !kubernetesAPIErrorHasStatus(err, http.StatusConflict) {
			reason = "patch_outcome_unverified"
			return false, err
		}
		rejectedVersion = version
		reason = "resource_conflict"
		return false, reobserve(err)
	}
	for {
		check = "admission_cnpg_streaming_standbys"
		if policyRequested {
			check = "admission_cnpg_required_quorum"
		}
		cluster = nil
		if err := r.kube.getJSON(readCtx, path, &cluster); err != nil {
			failure, retry := admissionStatusFailure(ctx, err)
			reason = "cluster_status_" + failure
			if ctx.Err() != nil {
				reason = "admission_context_ended"
				return ctx.Err()
			}
			if !retry || bound == nil {
				return err
			}
			if err := reobserve(err); err != nil {
				return err
			}
			continue
		}
		metadata, spec, status := nestedMap(cluster, "metadata"), nestedMap(cluster, "spec"), nestedMap(cluster, "status")
		present := nestedMap(spec, "postgresql")["synchronous"]
		required := managedFailoverQuorum(cluster)
		if uid == "" {
			uid = cleanText(metadata["uid"])
			if !clusterUUIDRE.MatchString(uid) {
				reason = "invalid_cluster_uid"
				return errClusterConflict
			}
		}
		switch {
		case metadata["uid"] != uid:
			reason = "cluster_uid_changed"
			return errClusterConflict
		case (present != nil || policyRequested) && !required:
			reason = "synchronous_policy_changed"
			return errClusterConflict
		}
		// A replacement already has mandatory quorum. Never rewrite that policy
		// or issue another scale after a successful or unacknowledged request.
		needsScale := !scaleRequested && sourceJSONEqual(spec["instances"], 2)
		if !needsScale && !sourceJSONEqual(spec["instances"], 3) {
			reason = "desired_instance_count_changed"
			return errClusterConflict
		}
		version := cleanText(metadata["resourceVersion"])
		if rejectedVersion != "" && version == rejectedVersion && (needsScale || !required) {
			reason = "version_still_conflicted"
			if err := reobserve(errClusterConflict); err != nil {
				return err
			}
			continue
		}
		if needsScale {
			if retired != nil {
				name, err := replacementSlot(cluster)
				if err != nil || name != retired.Volume.Claim || status["systemID"] != retired.SystemID || !required {
					reason = "retired_release_binding_changed"
					return errClusterConflict
				}
				if _, err = r.removalObject(ctx, clusterSSHStorageClaimsPath+"/"+name); !kubernetesAPIErrorHasStatus(err, http.StatusNotFound) {
					reason = "retired_replica_name_not_free"
					return errClusterConflict
				}
			}
			check = "admission_cnpg_scale_instances"
			accepted, err := guardedPatch(version, map[string]any{"instances": 3})
			if err != nil {
				return err
			}
			scaleRequested = accepted
			continue
		}
		scaleRequested = true
		if coerceInt64(status["instances"]) == 3 && coerceInt64(status["readyInstances"]) == 3 {
			rows, err := r.readAdmissionReplication(ctx)
			if err != nil {
				reason = "primary_replication_read_failed"
				return err
			}
			if admissionStandbysReady(status, rows, required) {
				if required {
					return nil
				}
				check = "admission_cnpg_set_required_quorum"
				policyRequested, err = guardedPatch(version, map[string]any{"postgresql": map[string]any{"synchronous": requiredCNPGSynchronousPolicy()}})
				if err != nil {
					return err
				}
				if !policyRequested {
					continue
				}
			}
		}
		select {
		case <-ctx.Done():
			reason = "admission_context_ended"
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (r *kubernetesClusterStepRunner) readAdmissionReplication(ctx context.Context) ([]clusterAutomaticRecoveryDatabaseRow, error) {
	if r.admissionReplicationRead != nil {
		return r.admissionReplicationRead(ctx)
	}
	return readClusterAutomaticRecoveryDatabaseSQL(ctx, r.db)
}

// Final settlement consumes a fresh CNPG and primary SQL observation. The
// cached database_runtime display is never evidence for application admission.
func (r *kubernetesClusterStepRunner) verifyAdmissionDatabase(ctx context.Context) error {
	var pg map[string]any
	path := fmt.Sprintf("/apis/postgresql.cnpg.io/v1/namespaces/%s/clusters/borealis-postgres", r.namespace)
	if err := r.kube.getJSON(ctx, path, &pg); err != nil {
		return err
	}
	return r.verifyThreeMemberReplication(ctx, pg)
}

func (r *kubernetesClusterStepRunner) verifyThreeMemberReplication(ctx context.Context, pg map[string]any) error {
	spec, status := nestedMap(pg, "spec"), nestedMap(pg, "status")
	if !sourceJSONEqual(spec["instances"], 3) || !sourceJSONEqual(status["instances"], 3) || !sourceJSONEqual(status["readyInstances"], 3) ||
		!managedFailoverQuorum(pg) {
		return errClusterConflict
	}
	rows, err := r.readAdmissionReplication(ctx)
	if err != nil {
		return err
	}
	if !admissionStandbysReady(status, rows, true) {
		return errClusterConflict
	}
	return nil
}

func admissionStandbysReady(status map[string]any, rows []clusterAutomaticRecoveryDatabaseRow, required bool) bool {
	members := nestedMap(status, "instancesReportedState")
	primary := cleanText(status["currentPrimary"])
	if len(members) != 3 || len(rows) != 2 || !clusterSSHStorageInstanceRE.MatchString(primary) || nestedMap(members, primary)["isPrimary"] != true {
		return false
	}
	quorum := false
	for i, row := range rows {
		name := row.Application.String
		if !clusterSSHStorageInstanceRE.MatchString(name) || name == primary || nestedMap(members, name)["isPrimary"] != false ||
			i > 0 && rows[0].Application.String == name || row.Recovery || row.State.String != "streaming" || !row.Flush.Valid {
			return false
		}
		if required {
			if !row.Commit.Valid || row.Commit.String != "on" || !row.Standbys.Valid || row.Standbys != rows[0].Standbys ||
				!textInSet(row.Sync.String, "quorum", "async") {
				return false
			}
			quorum = quorum || row.Sync.String == "quorum"
		}
	}
	return !required || (quorum && recoveryDatabaseStandbyPolicy(rows[0].Standbys.String, primary, rows[0].Application.String, rows[1].Application.String))
}

func (r *kubernetesClusterStepRunner) scaleCNPG(ctx context.Context, size int) error {
	return r.scaleCNPGMembership(ctx, size, clusterControllerOperation{}, nil)
}

func (r *kubernetesClusterStepRunner) scaleCNPGMembership(ctx context.Context, size int, op clusterControllerOperation, nodes []clusterControllerNode) error {
	cleaned := false
	if err := validateCNPGMembershipSize(size); err != nil {
		return err
	}
	path := fmt.Sprintf("/apis/postgresql.cnpg.io/v1/namespaces/%s/clusters/borealis-postgres", r.namespace)
	// An unconstrained decrease lets CNPG choose a healthy survivor while
	// the failed Engine's Pod is still cached as Ready. Wait for positive
	// inactivity evidence and retain the exact claim before reducing size.
	emergency := size == 2 && op.Kind == "node_remove" && op.Payload["emergency"] == true
	if !emergency {
		var synchronous any
		if size > 1 {
			synchronous = requiredCNPGSynchronousPolicy()
		}
		patch := map[string]any{"spec": map[string]any{"instances": size, "postgresql": map[string]any{"synchronous": synchronous}}}
		var result map[string]any
		if err := r.kube.doJSON(ctx, http.MethodPatch, path, patch, "application/merge-patch+json", &result, 30*time.Second); err != nil {
			return err
		}
	}
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		var cluster map[string]any
		if err := r.kube.getJSON(ctx, path, &cluster); err != nil {
			return err
		}
		status := nestedMap(cluster, "status")
		if size > 1 && !managedFailoverQuorum(cluster) {
			return errors.New("CloudNativePG synchronous failover quorum policy unavailable")
		}
		// CNPG may count only the two surviving claims while the failed Pod
		// still needs UID-bound cleanup, including after a controller restart.
		failedInstances := nestedMap(status, "instancesStatus")["failed"]
		settled := !emergency || (sourceJSONEqual(nestedMap(cluster, "spec")["instances"], 2) && clusterSSHStorageEmptyList(failedInstances))
		if settled && coerceInt64(status["instances"]) == int64(size) && coerceInt64(status["readyInstances"]) == int64(size) {
			if emergency {
				owner, ok := clusterSSHStorageMetadata(cluster, "postgresql.cnpg.io/v1", "Cluster", "borealis")
				target := clusterNodeByID(nodes, op.TargetNodeID)
				if !ok || owner.Name != "borealis-postgres" || target.Name == "" || r.db == nil {
					return errors.New("cannot verify final removed Engine database topology")
				}
				return r.verifyReplicaSurvivors(ctx, op, nodes, cluster, target.Name, owner)
			}
			return nil
		}
		if !cleaned && emergency && sourceJSONEqual(status["readyInstances"], 2) && (sourceJSONEqual(status["instances"], 3) || sourceJSONEqual(status["instances"], 2)) {
			failed := anySlice(failedInstances)
			if len(failed) == 1 && removableInstance(cleanText(failed[0])) {
				if err := r.retireInactiveReplica(ctx, op, nodes, cleanText(failed[0])); err != nil {
					return fmt.Errorf("preserve removed Engine database claim: %w", err)
				}
				cleaned = true
			}
		}
		select {
		case <-ctx.Done():
			// Report the last poll without another API call or untrusted phase text.
			failed := "unknown"
			for _, value := range anySlice(nestedMap(status, "instancesStatus")["failed"]) {
				if name, ok := value.(string); ok && clusterSSHStorageInstanceRE.MatchString(name) {
					failed = name
					break
				}
			}
			return fmt.Errorf("CloudNativePG membership pending: desired=%d observed=%d ready=%d failed=%s. Check replica scheduling and storage before retrying: %w", size, coerceInt64(status["instances"]), coerceInt64(status["readyInstances"]), failed, ctx.Err())
		case <-ticker.C:
		}
	}
}

func (r *kubernetesClusterStepRunner) preparePostgresRemoval(ctx context.Context, operation clusterControllerOperation, nodes []clusterControllerNode) error {
	selected, err := clusterRemovalNodes(operation, nodes)
	if err != nil {
		return err
	}
	targetSize := int(coerceInt64(operation.Payload["target_size"]))
	if targetSize != len(nodes)-len(selected) || (targetSize != 1 && targetSize != 3) {
		return errors.New("safe paired removal has invalid PostgreSQL target size")
	}
	selectedIDs := make(map[string]bool, len(selected))
	for _, node := range selected {
		selectedIDs[node.ID] = true
	}
	var survivor clusterControllerNode
	for _, node := range nodes {
		if !selectedIDs[node.ID] && node.ApplicationState == "active" {
			survivor = node
			break
		}
	}
	if survivor.ID == "" {
		return errors.New("safe paired removal has no active PostgreSQL survivor")
	}
	if err := r.ensurePostgresPrimaryOnNode(ctx, survivor.Name); err != nil {
		return fmt.Errorf("move CloudNativePG primary to surviving node %s: %w", survivor.Name, err)
	}
	if err := r.scaleCNPG(ctx, targetSize); err != nil {
		return err
	}
	targetNames := map[string]bool{}
	for _, node := range selected {
		targetNames[node.Name] = true
	}
	// Ready instance counts can settle before the removed Pods disappear.
	// Even terminating or completed Pods block fencing until their deletion.
	pollInterval := r.jobPollInterval
	if pollInterval <= 0 {
		pollInterval = 2 * time.Second
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	occupied := make([]string, 0, len(targetNames))
	for nodeName := range targetNames {
		occupied = append(occupied, nodeName)
	}
	sort.Strings(occupied)
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("CloudNativePG did not vacate removal targets %s: %w", strings.Join(occupied, ", "), err)
		}
		observed, err := r.cnpgPodsOnNodes(ctx, targetNames)
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("CloudNativePG did not vacate removal targets %s: %w", strings.Join(occupied, ", "), ctx.Err())
			}
			return err
		}
		occupied = observed
		if len(occupied) == 0 {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			// The step deadline or lost controller lease ends mutation authority;
			// never restore membership with a fresh context after cancellation.
			return fmt.Errorf("CloudNativePG did not vacate removal targets %s: %w", strings.Join(occupied, ", "), ctx.Err())
		case <-ticker.C:
		}
	}
}

func (r *kubernetesClusterStepRunner) cnpgPodsOnNodes(ctx context.Context, nodeNames map[string]bool) ([]string, error) {
	path := fmt.Sprintf("/api/v1/namespaces/%s/pods?labelSelector=cnpg.io%%2Fcluster%%3Dborealis-postgres", r.namespace)
	var payload map[string]any
	if err := r.kube.getJSON(ctx, path, &payload); err != nil {
		return nil, err
	}
	items, ok := payload["items"].([]any)
	if !ok || cleanText(nestedMap(payload, "metadata")["continue"]) != "" {
		return nil, errors.New("CloudNativePG Pod observation is not a complete list")
	}
	occupied := make([]string, 0, len(nodeNames))
	seen := map[string]bool{}
	for _, raw := range items {
		pod, ok := raw.(map[string]any)
		if !ok || pod == nil {
			return nil, errors.New("CloudNativePG Pod observation contains an invalid Pod")
		}
		rawNodeName := nestedMap(pod, "spec")["nodeName"]
		nodeName, validNodeName := rawNodeName.(string)
		if rawNodeName != nil && !validNodeName {
			return nil, errors.New("CloudNativePG Pod observation contains an invalid node name")
		}
		nodeName = strings.TrimSpace(nodeName)
		if nodeName == "" {
			// A Pending Pod may not have a node yet. Unknown placement cannot
			// prove either removal target is clear; wait for a later census.
			for target := range nodeNames {
				if !seen[target] {
					seen[target] = true
					occupied = append(occupied, target)
				}
			}
			continue
		}
		if nodeNames[nodeName] && !seen[nodeName] {
			seen[nodeName] = true
			occupied = append(occupied, nodeName)
		}
	}
	sort.Strings(occupied)
	return occupied, nil
}

func activeRoleTransferOwners(nodes []clusterControllerNode, excluded map[string]bool) []string {
	var owners []string
	for _, node := range nodes {
		if !excluded[node.ID] && node.ApplicationState == "active" {
			owners = append(owners, node.Name)
		}
	}
	return owners
}

func (r *kubernetesClusterStepRunner) transferRolesAway(ctx context.Context, target clusterControllerNode, nodes []clusterControllerNode, keepHealthyPrimary bool) error {
	if len(nodes) == 1 && nodes[0].ID == target.ID {
		// One-node maintenance/update has an acknowledged outage.
		return r.setNodeRoleEligibility(ctx, target.Name, false)
	}
	owners := activeRoleTransferOwners(nodes, map[string]bool{target.ID: true})
	if len(owners) == 0 {
		return errors.New("role transfer has no active surviving member")
	}
	if keepHealthyPrimary {
		if err := r.maintainPostgresPrimaryAwayFrom(ctx, target.Name, owners[0], nodes); err != nil {
			return err
		}
	} else if err := r.ensurePostgresPrimaryOnNode(ctx, owners[0]); err != nil {
		return err
	}
	if err := r.setNodeRoleEligibility(ctx, owners[0], true); err != nil {
		return err
	}
	if err := r.setNodeRoleEligibility(ctx, target.Name, false); err != nil {
		return err
	}
	return r.waitVIPAndWireGuardOwnersAwayFrom(ctx, target.Name, owners)
}

func (r *kubernetesClusterStepRunner) transferRemovalRolesAway(ctx context.Context, operation clusterControllerOperation, target clusterControllerNode, nodes []clusterControllerNode) error {
	targets, err := clusterRemovalNodes(operation, nodes)
	if err != nil {
		return err
	}
	removing := make(map[string]bool, len(targets))
	for _, member := range targets {
		removing[member.ID] = true
	}
	if !removing[target.ID] {
		return errors.New("role transfer target is outside the removal operation")
	}
	owners := activeRoleTransferOwners(nodes, removing)
	if len(owners) == 0 {
		return errors.New("paired removal has no active surviving role target")
	}
	if err := r.ensurePostgresPrimaryOnNode(ctx, owners[0]); err != nil {
		return err
	}
	if err := r.setNodeRoleEligibility(ctx, owners[0], true); err != nil {
		return err
	}
	// The VIP must move to a survivor before the first drain. The other
	// departing member can already hold the lease or win the election.
	// Withdraw only its VIP eligibility now. Never revisit a removed node
	// during the second transfer.
	if len(targets) == 2 && target.ID == targets[0].ID {
		peer := targets[1]
		if err := r.patchNodeLabels(ctx, peer.Name, map[string]string{"borealis.io/edge-eligible": "false"}); err != nil {
			return fmt.Errorf("withdraw VIP eligibility from paired removal target %s: %w", peer.Name, err)
		}
	}
	if err := r.setNodeRoleEligibility(ctx, target.Name, false); err != nil {
		return err
	}
	return r.waitVIPAndWireGuardOwnersAwayFrom(ctx, target.Name, owners)
}

func clusterRoleLabels(eligible bool) map[string]string {
	value := strconv.FormatBool(eligible)
	return map[string]string{
		"borealis.io/control-plane-eligible":    value,
		"borealis.io/edge-eligible":             value,
		"borealis.io/scheduler-eligible":        value,
		"borealis.io/postgres-primary-eligible": value,
	}
}

func (r *kubernetesClusterStepRunner) setNodeRoleEligibility(ctx context.Context, nodeName string, eligible bool) error {
	if err := r.patchNodeLabels(ctx, nodeName, clusterRoleLabels(eligible)); err != nil {
		return err
	}
	// WireGuard controller remains available on every active node. Its
	// owner-aware readiness and interface gate follow Cluster Virtual IP ownership.
	// Eligibility changes happen before VIP ownership moves. Keep the
	// controller present without requiring standby readiness from the prior
	// release; transfer callers prove the elected owner's readiness afterward.
	if err := r.scaleNodeWorkloadWithReadiness(ctx, nodeName, "wireguard-tunnel", true, false); err != nil {
		if !eligible {
			return err
		}
		rollbackLabels := map[string]string{
			"borealis.io/control-plane-eligible":    "false",
			"borealis.io/edge-eligible":             "false",
			"borealis.io/scheduler-eligible":        "false",
			"borealis.io/postgres-primary-eligible": "false",
		}
		labelErr := r.patchNodeLabels(ctx, nodeName, rollbackLabels)
		return errors.Join(err, labelErr)
	}
	return nil
}

func (r *kubernetesClusterStepRunner) waitVIPAndWireGuardOwner(ctx context.Context, nodeName string) error {
	if !clusterControllerNodeRegex.MatchString(nodeName) {
		return errors.New("invalid VIP owner node")
	}
	_, err := r.waitForVIPRoleTransfer(ctx, []string{nodeName}, true, r.nodeWorkloadReady)
	return err
}

func (r *kubernetesClusterStepRunner) waitVIPAndWireGuardOwnersAwayFrom(ctx context.Context, target string, owners []string) error {
	if !clusterControllerNodeRegex.MatchString(target) || len(owners) == 0 || textInSet(target, owners...) {
		return errors.New("role transfer requires eligible surviving members distinct from the former owner")
	}
	_, err := r.waitForVIPRoleTransfer(ctx, owners, false, r.nodeWorkloadReady)
	return err
}

func (r *kubernetesClusterStepRunner) waitForVIPRoleTransfer(ctx context.Context, owners []string, activate bool, checkReady func(context.Context, string, string) (bool, error)) (string, error) {
	for _, owner := range owners {
		if !clusterControllerNodeRegex.MatchString(owner) {
			return "", errors.New("invalid surviving VIP owner")
		}
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var progress clusterbootstrap.VIPLeaseProgress
	// Only a renewal witnessed on this controller's clock establishes a live
	// holder. A new election or failed read starts a fresh observation.
	var readErr error
	observe := func() (owner, pending string) {
		started := time.Now()
		lease, err := r.kube.readClusterVIPLeaseStatus(ctx)
		readErr = err
		if err != nil {
			progress = clusterbootstrap.VIPLeaseProgress{}
			return "", "VIP lease unreadable or invalid"
		}
		if !textInSet(lease.Holder, owners...) {
			progress = clusterbootstrap.VIPLeaseProgress{}
			return "", "VIP lease holder outside eligible members"
		}
		renewed, _, err := progress.Observe(lease, started, time.Now())
		if err != nil {
			progress = clusterbootstrap.VIPLeaseProgress{}
		}
		if !renewed {
			return "", "awaiting renewal by an eligible VIP holder"
		}
		return lease.Holder, ""
	}
	for {
		owner, lastCheck := observe()
		if owner != "" {
			if activate {
				// Directed transfer enables the selected owner's workload once.
				if err := r.scaleNodeWorkloadWithReadiness(ctx, owner, "wireguard-tunnel", true, false); err != nil {
					return "", err
				}
				activate = false
			}
			ready, err := checkReady(ctx, owner, "wireguard-tunnel")
			if err != nil {
				var apiErr *kubernetesAPIError
				if errors.As(err, &apiErr) {
					return "", fmt.Errorf("%w: %w", originalRepairCheck("WireGuard Deployment read on the VIP holder"), recoveryProbeHTTPStatus(apiErr.StatusCode))
				}
				return "", fmt.Errorf("%w: %w", originalRepairCheck("WireGuard Deployment read on the VIP holder"), err)
			}
			lastCheck = "WireGuard workload unavailable on the VIP holder"
			if ready {
				// The workload read may span an election or expire our observation.
				if after, _ := observe(); after == owner && ctx.Err() == nil {
					return owner, nil
				}
				lastCheck = "VIP lease changed or expired during WireGuard readiness check"
			}
		}
		var status recoveryProbeHTTPStatus
		if errors.As(readErr, &status) && status >= 300 && status < 500 {
			return "", fmt.Errorf("%w: %w", originalRepairCheck("VIP lease read"), status)
		}
		select {
		case <-ctx.Done():
			if errors.As(readErr, &status) {
				return "", fmt.Errorf("%w: %w: %w", originalRepairCheck("VIP lease read"), status, ctx.Err())
			}
			return "", fmt.Errorf("VIP and WireGuard transfer to %s pending: %w: %w", strings.Join(owners, ", "), originalRepairCheck(lastCheck), ctx.Err())
		case <-ticker.C:
		}
	}
}

func (r *kubernetesClusterStepRunner) runtimeRoleOwners(ctx context.Context, db *sql.DB, now int64, state clusterControllerState, nodes []clusterControllerNode) (map[string]string, error) {
	direct := ""
	if r.protected != nil {
		if state.ControlPlaneVIP != state.EdgeVIP {
			return nil, errExpansionHeld
		}
		if state.EdgeVIP == "" {
			if len(nodes) != 1 || nodes[0].Name == "" || state.ActiveOperation != "" {
				return nil, errExpansionHeld
			}
			if _, err := r.readProtectedProjection(ctx, state); err != nil {
				return nil, err
			}
			direct = nodes[0].Name
		}
	}
	etcdOwner, err := r.etcdLeaderOwner(ctx)
	if err != nil {
		return nil, err
	}
	clusterOwner := ""
	if direct == "" {
		clusterOwner, err = r.kubernetesLeaseOwner(ctx, "borealis-cluster-vip")
		if err != nil {
			return nil, err
		}
	} else if etcdOwner != direct {
		return nil, errExpansionHeld
	}
	clusterPath := fmt.Sprintf("/apis/postgresql.cnpg.io/v1/namespaces/%s/clusters/borealis-postgres", r.namespace)
	var cluster map[string]any
	if err := r.kube.getJSON(ctx, clusterPath, &cluster); err != nil {
		return nil, err
	}
	primaryPod := cleanText(nestedMap(cluster, "status")["currentPrimary"])
	postgresOwner, err := r.kubernetesPodNode(ctx, r.namespace, primaryPod)
	if err != nil {
		return nil, err
	}
	schedulerOwner := ""
	if db != nil {
		conn, connErr := db.Conn(ctx)
		if connErr != nil {
			return nil, connErr
		}
		var holder string
		queryErr := conn.QueryRowContext(ctx, `SELECT holder FROM engine.cluster_application_leases WHERE name='scheduler-leader' AND expires_at >= $1`, now).Scan(&holder)
		conn.Close()
		if queryErr != nil && !errors.Is(queryErr, sql.ErrNoRows) {
			return nil, queryErr
		}
		if queryErr == nil {
			schedulerOwner, err = r.kubernetesPodNode(ctx, r.namespace, schedulerLeadershipPod(holder))
			if err != nil {
				return nil, err
			}
		}
	}
	wireGuardOwner := ""
	target, probe := clusterOwner, r.nodeWorkloadReady
	if direct != "" {
		if postgresOwner != direct || schedulerOwner != "" && schedulerOwner != direct {
			return nil, errExpansionHeld
		}
		target, probe = direct, r.recoveryDeploymentReady
	}
	if ready, readyErr := probe(ctx, target, "wireguard-tunnel"); readyErr != nil {
		return nil, readyErr
	} else if ready {
		wireGuardOwner = target
	}
	return map[string]string{
		"etcd_leader":       etcdOwner,
		"control_vip_owner": clusterOwner,
		"edge_vip_owner":    clusterOwner,
		"postgres_primary":  postgresOwner,
		"scheduler_leader":  schedulerOwner,
		"wireguard_owner":   wireGuardOwner,
	}, nil
}

func (r *kubernetesClusterStepRunner) etcdLeaderOwner(ctx context.Context) (string, error) {
	var payload map[string]any
	path := "/api/v1/nodes?labelSelector=borealis.io%2Fetcd-leader%3Dtrue"
	if err := r.kube.getJSON(ctx, path, &payload); err != nil {
		return "", err
	}
	readyLeaders := make([]map[string]any, 0, 1)
	for _, raw := range anySlice(payload["items"]) {
		node, _ := raw.(map[string]any)
		if kubernetesNodeReady(node) {
			readyLeaders = append(readyLeaders, node)
		}
	}
	if len(readyLeaders) != 1 {
		return "", fmt.Errorf("expected one ready observed etcd leader, found %d", len(readyLeaders))
	}
	node := readyLeaders[0]
	name := cleanText(nestedMap(node, "metadata")["name"])
	if !clusterControllerNodeRegex.MatchString(name) {
		return "", errors.New("observed etcd leader has invalid node name")
	}
	return name, nil
}

func kubernetesNodeReady(node map[string]any) bool {
	for _, raw := range anySlice(nestedMap(node, "status")["conditions"]) {
		condition, _ := raw.(map[string]any)
		if cleanText(condition["type"]) == "Ready" {
			return cleanText(condition["status"]) == "True"
		}
	}
	return false
}

func clusterNodeRuntimeState(node clusterControllerNode, kubernetesNode map[string]any) (map[string]any, map[string]any, error) {
	if !clusterUUIDRE.MatchString(node.ID) || !clusterControllerNodeRegex.MatchString(node.Name) {
		return nil, nil, errors.New("cluster node runtime identity is invalid")
	}
	desiredApplicationState := cleanText(node.ApplicationState)
	if !textInSet(desiredApplicationState, "active", "drained", "standby") {
		desiredApplicationState = "standby"
	}
	spec := map[string]any{
		"nodeID":                  node.ID,
		"nodeName":                node.Name,
		"desiredApplicationState": desiredApplicationState,
	}
	if clusterReleaseRE.MatchString(node.ReleaseTag) || validClusterBaselineRelease(node.ReleaseTag, node.ReleaseSHA) {
		spec["desiredRelease"] = node.ReleaseTag
		spec["desiredReleaseChannel"] = clusterReleaseChannel(node.ReleaseTag)
	}
	if clusterControllerSHARegex.MatchString(node.ReleaseSHA) {
		spec["desiredSHA"] = node.ReleaseSHA
	}
	observedApplicationState := cleanText(nestedMap(nestedMap(kubernetesNode, "metadata"), "labels")["borealis.io/application-state"])
	if !textInSet(observedApplicationState, "active", "drained", "standby") {
		observedApplicationState = desiredApplicationState
	}
	conditionStatus := "False"
	conditionReason := "KubernetesNodeNotReady"
	if kubernetesNodeReady(kubernetesNode) {
		conditionStatus = "True"
		conditionReason = "KubernetesNodeReady"
	}
	status := map[string]any{
		"observedApplicationState": observedApplicationState,
		"nodeReady":                conditionStatus == "True",
		"releaseTag":               node.ReleaseTag,
		"releaseSHA":               node.ReleaseSHA,
		"drainReason":              node.DrainReason,
		"roles":                    copyMap(node.Roles),
		"probeHealth":              copyMap(node.ProbeHealth),
		"conditions": []any{map[string]any{
			"type":   "Ready",
			"status": conditionStatus,
			"reason": conditionReason,
		}},
	}
	return spec, status, nil
}

func clusterRuntimeMapEqual(current, desired map[string]any, ignoredKeys ...string) bool {
	left := copyMap(current)
	right := copyMap(desired)
	for _, key := range ignoredKeys {
		delete(left, key)
		delete(right, key)
	}
	return marshalClusterJSON(left) == marshalClusterJSON(right)
}

func clusterMergePatchMap(current, desired map[string]any) map[string]any {
	patch := copyMap(desired)
	for key := range current {
		if _, present := desired[key]; !present {
			patch[key] = nil
		}
	}
	return patch
}

func (r *kubernetesClusterStepRunner) reconcileNodeRuntime(ctx context.Context, node clusterControllerNode, kubernetesNode map[string]any, observedAt int64) error {
	spec, status, err := clusterNodeRuntimeState(node, kubernetesNode)
	if err != nil {
		return err
	}
	return r.reconcileNamespacedClusterResource(
		ctx,
		"borealisnoderuntimes",
		node.Name,
		"BorealisNodeRuntime",
		map[string]string{
			"app.kubernetes.io/name":    "borealis-node-runtime",
			"app.kubernetes.io/part-of": "borealis",
			"borealis.io/node-id":       node.ID,
		},
		spec,
		status,
		observedAt,
	)
}

func clusterResourceState(state clusterControllerState) (map[string]any, map[string]any, error) {
	return projectClusterResource(state, false)
}

// Only a verified first-member receipt can select direct access. An empty
// address from a failed or partial ordinary observation never enables it.
func initialClusterResource(state clusterControllerState, receipt bootstrapDecision) (map[string]any, map[string]any, error) {
	seed := receipt.Seed
	if !seed.Valid() || receipt.DatabaseUID == "" || receipt.KubeSystemUID == "" ||
		state.ClusterID != seed.ClusterID || state.BaselineSHA != seed.SourceSHA ||
		state.HMRState != "inactive" || state.HMRNodeID != "" || state.ActiveOperation != "" ||
		!validClusterBaselineRelease(state.BaselineRelease, state.BaselineSHA) ||
		state.ActiveSize != 1 || state.DesiredSize != 1 ||
		(!state.Enabled && state.Status != "Initializing") ||
		(state.Enabled && (state.Status != "Healthy" || receipt.ProjectionUID == "")) {
		return nil, nil, errors.New("unverified first member projection")
	}
	return projectClusterResource(state, true)
}

func projectClusterResource(state clusterControllerState, initial bool) (map[string]any, map[string]any, error) {
	if !clusterUUIDRE.MatchString(state.ClusterID) || (!state.Enabled && !initial) {
		return nil, nil, errors.New("cluster custom-resource identity is invalid")
	}
	supportedMembership := (state.ActiveSize == 1 && (state.DesiredSize == 1 || state.DesiredSize == 3)) || (state.ActiveSize == 3 && state.DesiredSize == 3)
	replacementRecovery := state.ActiveSize == 2 && state.DesiredSize == 3 && state.Status == "Degraded Quorum"
	if !supportedMembership && !replacementRecovery {
		return nil, nil, errors.New("cluster custom-resource size is invalid")
	}
	clusterVIP := firstText(state.ControlPlaneVIP, state.EdgeVIP)
	direct := initial && state.ControlPlaneVIP == "" && state.EdgeVIP == ""
	if !direct && (len(validateClusterIP("cluster_vip", clusterVIP)) != 0 || (state.ControlPlaneVIP != "" && state.EdgeVIP != "" && state.ControlPlaneVIP != state.EdgeVIP)) {
		return nil, nil, errors.New("cluster custom-resource Cluster Virtual IP is invalid")
	}
	spec := map[string]any{
		"activeSize":  state.ActiveSize,
		"desiredSize": state.DesiredSize,
	}
	if direct {
		spec["accessMode"] = "Direct"
	} else {
		spec["clusterVIP"] = clusterVIP
	}
	if clusterReleaseRE.MatchString(state.BaselineRelease) || validClusterBaselineRelease(state.BaselineRelease, state.BaselineSHA) {
		spec["baselineRelease"] = state.BaselineRelease
		spec["releaseChannel"] = clusterReleaseChannel(state.BaselineRelease)
	}
	if clusterControllerSHARegex.MatchString(state.BaselineSHA) {
		spec["baselineSHA"] = state.BaselineSHA
	}
	if clusterUUIDRE.MatchString(state.HMRNodeID) {
		spec["hmrNodeID"] = state.HMRNodeID
	}
	ready := textInSet(state.Status, "Healthy", "Mixed Version", "HMR Non-HA")
	conditionStatus := "False"
	conditionReason := "ClusterNotReady"
	if ready {
		conditionStatus = "True"
		conditionReason = "ClusterServing"
	}
	status := map[string]any{
		"clusterID":     state.ClusterID,
		"phase":         state.Status,
		"activeSize":    state.ActiveSize,
		"desiredSize":   state.DesiredSize,
		"hmrState":      state.HMRState,
		"configuration": copyMap(state.Config),
		"conditions": []any{map[string]any{
			"type":   "Ready",
			"status": conditionStatus,
			"reason": conditionReason,
		}},
	}
	if clusterUUIDRE.MatchString(state.HMRNodeID) {
		status["hmrNodeID"] = state.HMRNodeID
	}
	if clusterUUIDRE.MatchString(state.ActiveOperation) {
		status["activeOperationID"] = state.ActiveOperation
	}
	return spec, status, nil
}

func (r *kubernetesClusterStepRunner) reconcileClusterResource(ctx context.Context, state clusterControllerState, observedAt int64) error {
	if r.protected != nil {
		return r.reconcileProtectedProjection(ctx, state, observedAt)
	}
	spec, status, err := clusterResourceState(state)
	if err != nil {
		return err
	}
	return r.reconcileNamespacedClusterResource(
		ctx,
		"borealisclusters",
		"borealis",
		"BorealisCluster",
		map[string]string{
			"app.kubernetes.io/name":    "borealis-cluster",
			"app.kubernetes.io/part-of": "borealis",
		},
		spec,
		status,
		observedAt,
	)
}

func clusterAdmissionResourceState(admission clusterControllerAdmission) (map[string]any, map[string]any, error) {
	if !clusterUUIDRE.MatchString(admission.ID) || len(validateClusterNodeName("node_name", admission.NodeName)) != 0 {
		return nil, nil, errors.New("cluster admission custom-resource identity is invalid")
	}
	if err := validateHostInput("hostname", admission.Hostname); err != nil || len(admission.Hostname) > clusterHostnameMaxLength {
		return nil, nil, errors.New("cluster admission hostname is invalid")
	}
	if len(validateClusterIP("management_ip", admission.ManagementIP)) != 0 {
		return nil, nil, errors.New("cluster admission management IP is invalid")
	}
	if admission.Architecture != "amd64" || admission.OSVersion == "" || len(admission.OSVersion) > 64 {
		return nil, nil, errors.New("cluster admission platform is invalid")
	}
	spec := map[string]any{
		"admissionID":  admission.ID,
		"nodeName":     admission.NodeName,
		"hostname":     admission.Hostname,
		"managementIP": admission.ManagementIP,
		"architecture": admission.Architecture,
		"osVersion":    admission.OSVersion,
	}
	status := map[string]any{
		"state": admission.State,
	}
	if admission.ApprovedBy != "" {
		status["approvedBy"] = admission.ApprovedBy
	}
	if admission.ApprovedAt > 0 {
		status["approvedAt"] = admission.ApprovedAt
	}
	return spec, status, nil
}

func (r *kubernetesClusterStepRunner) reconcileAdmissionResource(ctx context.Context, admission clusterControllerAdmission, observedAt int64) error {
	spec, status, err := clusterAdmissionResourceState(admission)
	if err != nil {
		return err
	}
	return r.reconcileNamespacedClusterResource(
		ctx,
		"borealisnodeadmissions",
		admission.ID,
		"BorealisNodeAdmission",
		map[string]string{
			"app.kubernetes.io/name":    "borealis-node-admission",
			"app.kubernetes.io/part-of": "borealis",
			"borealis.io/node-name":     admission.NodeName,
		},
		spec,
		status,
		observedAt,
	)
}

func clusterOperationResourceState(resource clusterControllerOperationResource) (map[string]any, map[string]any, error) {
	operation := resource.Operation
	if !clusterUUIDRE.MatchString(operation.ID) || operation.Kind == "" || len(operation.Kind) > 64 || operation.CurrentStep == "" || len(operation.CurrentStep) > 128 {
		return nil, nil, errors.New("cluster operation custom-resource identity is invalid")
	}
	spec := map[string]any{
		"operationID": operation.ID,
		"kind":        operation.Kind,
		"step":        operation.CurrentStep,
	}
	if clusterUUIDRE.MatchString(operation.TargetNodeID) {
		spec["targetNodeID"] = operation.TargetNodeID
	}
	if clusterReleaseRE.MatchString(operation.TargetRelease) || validClusterBaselineRelease(operation.TargetRelease, operation.TargetSHA) {
		spec["targetRelease"] = operation.TargetRelease
		spec["targetReleaseChannel"] = clusterReleaseChannel(operation.TargetRelease)
	}
	if clusterControllerSHARegex.MatchString(operation.TargetSHA) {
		spec["targetSHA"] = operation.TargetSHA
	}
	status := map[string]any{
		"state":   operation.State,
		"attempt": operation.Attempt,
	}
	if resource.ErrorText != "" {
		status["error"] = resource.ErrorText
	}
	return spec, status, nil
}

func (r *kubernetesClusterStepRunner) reconcileOperationResource(ctx context.Context, resource clusterControllerOperationResource, observedAt int64) error {
	spec, status, err := clusterOperationResourceState(resource)
	if err != nil {
		return err
	}
	return r.reconcileNamespacedClusterResource(
		ctx,
		"borealisclusteroperations",
		resource.Operation.ID,
		"BorealisClusterOperation",
		map[string]string{
			"app.kubernetes.io/name":     "borealis-cluster-operation",
			"app.kubernetes.io/part-of":  "borealis",
			"borealis.io/operation-kind": clusterActionStepLabel(resource.Operation.Kind),
		},
		spec,
		status,
		observedAt,
	)
}

func (r *kubernetesClusterStepRunner) reconcileNamespacedClusterResource(
	ctx context.Context,
	resource string,
	name string,
	kind string,
	labels map[string]string,
	spec map[string]any,
	status map[string]any,
	observedAt int64,
) error {
	path := fmt.Sprintf("/apis/engine.borealis.io/v1alpha1/namespaces/%s/%s/%s", r.namespace, resource, name)
	collectionPath := fmt.Sprintf("/apis/engine.borealis.io/v1alpha1/namespaces/%s/%s", r.namespace, resource)
	var existing map[string]any
	err := r.kube.getJSON(ctx, path, &existing)
	if err != nil && !strings.Contains(err.Error(), "returned HTTP 404") {
		return err
	}
	if err != nil {
		manifest := map[string]any{
			"apiVersion": "engine.borealis.io/v1alpha1",
			"kind":       kind,
			"metadata": map[string]any{
				"name":      name,
				"namespace": r.namespace,
				"labels":    labels,
			},
			"spec": spec,
		}
		if err := r.kube.doJSON(ctx, http.MethodPost, collectionPath, manifest, "application/json", &existing, 30*time.Second); err != nil {
			return err
		}
	} else if !clusterRuntimeMapEqual(nestedMap(existing, "spec"), spec) {
		specPatch := clusterMergePatchMap(nestedMap(existing, "spec"), spec)
		if err := r.kube.doJSON(ctx, http.MethodPatch, path, map[string]any{"spec": specPatch}, "application/merge-patch+json", &existing, 30*time.Second); err != nil {
			return err
		}
	}
	currentStatus := nestedMap(existing, "status")
	if clusterRuntimeMapEqual(currentStatus, status, "observedAt") {
		return nil
	}
	status = copyMap(status)
	status["observedAt"] = observedAt
	status = clusterMergePatchMap(currentStatus, status)
	var updated map[string]any
	return r.kube.doJSON(ctx, http.MethodPatch, path+"/status", map[string]any{"status": status}, "application/merge-patch+json", &updated, 30*time.Second)
}

func (r *kubernetesClusterStepRunner) kubernetesLeaseOwner(ctx context.Context, name string) (string, error) {
	if name != "borealis-cluster-vip" {
		return "", errors.New("unsupported cluster lease")
	}
	var lease map[string]any
	path := "/apis/coordination.k8s.io/v1/namespaces/kube-system/leases/" + name
	if err := r.kube.getJSON(ctx, path, &lease); err != nil {
		return "", err
	}
	owner := cleanText(nestedMap(lease, "spec")["holderIdentity"])
	if !clusterControllerNodeRegex.MatchString(owner) {
		return "", fmt.Errorf("%s has no valid holder", name)
	}
	return owner, nil
}

func (r *kubernetesClusterStepRunner) kubernetesPodNode(ctx context.Context, namespace, podName string) (string, error) {
	if !clusterControllerNodeRegex.MatchString(podName) || !clusterControllerNodeRegex.MatchString(namespace) {
		return "", errors.New("runtime role pod identity is invalid")
	}
	var pod map[string]any
	path := fmt.Sprintf("/api/v1/namespaces/%s/pods/%s", namespace, podName)
	if err := r.kube.getJSON(ctx, path, &pod); err != nil {
		return "", err
	}
	nodeName := cleanText(nestedMap(pod, "spec")["nodeName"])
	if !clusterControllerNodeRegex.MatchString(nodeName) {
		return "", errors.New("runtime role pod has no valid node")
	}
	return nodeName, nil
}

func (r *kubernetesClusterStepRunner) nodeWorkloadReady(ctx context.Context, nodeName, appName string) (bool, error) {
	if !clusterControllerNodeRegex.MatchString(nodeName) || !clusterControllerNodeRegex.MatchString(appName) {
		return false, errors.New("node workload identity is invalid")
	}
	selector := "borealis.io/engine-node=" + nodeName + ",borealis.io/node-workload=true,app.kubernetes.io/name=" + appName
	path := fmt.Sprintf("/apis/apps/v1/namespaces/%s/deployments?labelSelector=%s", r.namespace, url.QueryEscape(selector))
	var deployments map[string]any
	if err := r.kube.getJSON(ctx, path, &deployments); err != nil {
		return false, err
	}
	items := anySlice(deployments["items"])
	if len(items) != 1 {
		return false, nil
	}
	deployment, _ := items[0].(map[string]any)
	metadata := nestedMap(deployment, "metadata")
	spec := nestedMap(deployment, "spec")
	status := nestedMap(deployment, "status")
	replicas := coerceInt64(spec["replicas"])
	return replicas == 1 &&
		coerceInt64(status["observedGeneration"]) >= coerceInt64(metadata["generation"]) &&
		coerceInt64(status["availableReplicas"]) >= replicas &&
		coerceInt64(status["readyReplicas"]) >= replicas &&
		coerceInt64(status["updatedReplicas"]) >= replicas, nil
}

func (r *kubernetesClusterStepRunner) scaleNodeWorkload(ctx context.Context, nodeName, appName string, active bool) error {
	return r.scaleNodeWorkloadWithReadiness(ctx, nodeName, appName, active, active)
}

func (r *kubernetesClusterStepRunner) scaleNodeWorkloadWithReadiness(ctx context.Context, nodeName, appName string, active, waitForReady bool) error {
	selector := "borealis.io/engine-node=" + nodeName + ",borealis.io/node-workload=true,app.kubernetes.io/name=" + appName
	path := fmt.Sprintf("/apis/apps/v1/namespaces/%s/deployments?labelSelector=%s", r.namespace, url.QueryEscape(selector))
	if !active || !waitForReady {
		var deployments map[string]any
		if err := r.kube.getJSON(ctx, path, &deployments); err != nil {
			return err
		}
		items := anySlice(deployments["items"])
		if len(items) != 1 {
			return fmt.Errorf("expected one %s workload on node %s, found %d", appName, nodeName, len(items))
		}
		dep, _ := items[0].(map[string]any)
		name := cleanText(nestedMap(dep, "metadata")["name"])
		if !clusterControllerNodeRegex.MatchString(name) {
			return errors.New("invalid node workload deployment name")
		}
		replicas := 0
		if active {
			replicas = 1
		}
		return r.kube.doJSON(ctx, http.MethodPatch, fmt.Sprintf("/apis/apps/v1/namespaces/%s/deployments/%s", r.namespace, name), map[string]any{"spec": map[string]any{"replicas": replicas}}, "application/merge-patch+json", new(map[string]any), 30*time.Second)
	}
	// Paired admission must activate the selected dormant object. Never follow
	// its name to a replacement, or carry status over from the PATCH response.
	if r.namespace != "borealis" || appName != "wireguard-tunnel" || !clusterControllerNodeRegex.MatchString(nodeName) {
		return errClusterConflict
	}
	var list clusterNativeObservationObject
	if err := r.kube.clusterSSHPrivateJSON(ctx, http.MethodGet, path, nil, &list); err != nil {
		return err
	}
	items, ok := clusterSSHTypedListItems(list, "apps/v1", "Deployment", 1)
	if !ok || len(items) != 1 {
		return errClusterConflict
	}
	dep := items[0]
	id, ok := selectedDeploymentIdentity(dep, nodeName, appName)
	count, valid := clusterSSHStorageInteger(clusterSSHStorageMap(dep, "spec")["replicas"])
	if !ok || !valid || count > 1 {
		return errClusterConflict
	}
	if count == 0 {
		patch := map[string]any{"metadata": map[string]any{"uid": id.UID, "resourceVersion": id.Revision}, "spec": map[string]any{"replicas": 1}}
		if err := r.kube.clusterSSHPrivateJSON(ctx, http.MethodPatch, maintenanceAPIOwnerPrefix+"deployments/"+id.Name, patch, new(clusterNativeObservationObject)); err != nil {
			return err
		}
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		ready, err := r.selectedDeploymentReady(ctx, nodeName, appName, id.UID)
		if err != nil || ready {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s workload on node %s did not become available: %w", appName, nodeName, ctx.Err())
		case <-ticker.C:
		}
	}
}

func (r *kubernetesClusterStepRunner) ensurePostgresPrimaryOnNode(ctx context.Context, nodeName string) error {
	if !clusterControllerNodeRegex.MatchString(nodeName) {
		return errors.New("invalid PostgreSQL target node")
	}
	clusterPath := fmt.Sprintf("/apis/postgresql.cnpg.io/v1/namespaces/%s/clusters/borealis-postgres", r.namespace)
	var cluster map[string]any
	if err := r.kube.getJSON(ctx, clusterPath, &cluster); err != nil {
		return err
	}
	return r.transferPostgresPrimaryToNode(ctx, nodeName, clusterPath, cluster, "")
}

// Ordinary maintenance specifies only the node to drain. Keep a synchronized
// incumbent on an eligible peer; a concurrent CNPG election invalidates a
// planned switchover before it can disturb a newly elected primary.
func (r *kubernetesClusterStepRunner) maintainPostgresPrimaryAwayFrom(ctx context.Context, affected, replacement string, nodes []clusterControllerNode) error {
	path := fmt.Sprintf("/apis/postgresql.cnpg.io/v1/namespaces/%s/clusters/borealis-postgres", r.namespace)
	for range 3 {
		var cluster map[string]any
		if err := r.kube.getJSON(ctx, path, &cluster); err != nil {
			return err
		}
		version := cleanText(nestedMap(cluster, "metadata")["resourceVersion"])
		status := nestedMap(cluster, "status")
		current := cleanText(status["currentPrimary"])
		if version == "" || current == "" || cleanText(status["targetPrimary"]) != current {
			return errors.New("CloudNativePG primary placement is unknown or a transition is in progress")
		}
		owner, err := r.kubernetesPodNode(ctx, r.namespace, current)
		if err != nil {
			return err
		}
		if owner != affected {
			for _, peer := range nodes {
				if peer.Name == owner && peer.ApplicationState == "active" {
					return r.waitPostgresClusterSynchronized(ctx, current)
				}
			}
			return errors.New("current CloudNativePG primary is outside the active maintenance peers")
		}
		err = r.transferPostgresPrimaryToNode(ctx, replacement, path, cluster, version)
		if !kubernetesAPIErrorHasStatus(err, http.StatusConflict) {
			return err
		}
	}
	return errors.New("CloudNativePG placement changed during three conditional maintenance switchover attempts")
}

func (r *kubernetesClusterStepRunner) transferPostgresPrimaryToNode(ctx context.Context, nodeName, clusterPath string, cluster map[string]any, version string) error {
	status := nestedMap(cluster, "status")
	current := cleanText(status["currentPrimary"])
	podsPath := fmt.Sprintf("/api/v1/namespaces/%s/pods?labelSelector=cnpg.io%%2Fcluster%%3Dborealis-postgres&fieldSelector=spec.nodeName%%3D%s", r.namespace, nodeName)
	var pods map[string]any
	if err := r.kube.getJSON(ctx, podsPath, &pods); err != nil {
		return err
	}
	target := ""
	for _, raw := range anySlice(pods["items"]) {
		pod, _ := raw.(map[string]any)
		metadata := nestedMap(pod, "metadata")
		candidate := cleanText(metadata["name"])
		if candidate == "" || !podReady(pod) {
			continue
		}
		if candidate == current {
			if version != "" {
				return r.waitPostgresClusterSynchronized(ctx, current)
			}
			return nil
		}
		target = candidate
		break
	}
	if target == "" {
		return fmt.Errorf("healthy CloudNativePG replica is unavailable on node %s", nodeName)
	}
	if err := r.waitPostgresReplicaSynchronized(ctx, target); err != nil {
		return err
	}
	patch := map[string]any{"status": map[string]any{
		"targetPrimary":          target,
		"targetPrimaryTimestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"phase":                  "Switchover",
		"phaseReason":            "Borealis cluster-aware role transfer to " + target,
	}}
	var output map[string]any
	if version != "" {
		patch["metadata"] = map[string]string{"resourceVersion": version}
	}
	if err := r.kube.doJSON(ctx, http.MethodPatch, clusterPath+"/status", patch, "application/merge-patch+json", &output, 30*time.Second); err != nil {
		return err
	}
	return r.waitPostgresClusterSynchronized(ctx, target)
}

func (r *kubernetesClusterStepRunner) waitPostgresReplicaSynchronized(ctx context.Context, target string) error {
	if !clusterControllerNodeRegex.MatchString(target) {
		return errors.New("invalid CloudNativePG replica identity")
	}
	pollInterval := r.jobPollInterval
	if pollInterval <= 0 {
		pollInterval = time.Second
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var lastErr error
	for {
		ready, err := r.postgresReplicationReady(ctx, target, 0)
		if err == nil && ready {
			return nil
		}
		if err != nil {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			message := fmt.Errorf("CloudNativePG replica %s did not become a synchronized streaming quorum candidate: %w", target, ctx.Err())
			if lastErr != nil {
				return errors.Join(message, lastErr)
			}
			return message
		case <-ticker.C:
		}
	}
}

func (r *kubernetesClusterStepRunner) waitPostgresClusterSynchronizedOnNode(ctx context.Context, nodeName string) error {
	if !clusterControllerNodeRegex.MatchString(nodeName) {
		return errors.New("invalid CloudNativePG primary node")
	}
	clusterPath := fmt.Sprintf("/apis/postgresql.cnpg.io/v1/namespaces/%s/clusters/borealis-postgres", r.namespace)
	var cluster map[string]any
	if err := r.kube.getJSON(ctx, clusterPath, &cluster); err != nil {
		return err
	}
	primaryPod := cleanText(nestedMap(cluster, "status")["currentPrimary"])
	primaryNode, err := r.kubernetesPodNode(ctx, r.namespace, primaryPod)
	if err != nil {
		return err
	}
	if primaryNode != nodeName {
		return fmt.Errorf("CloudNativePG primary %s is on %s instead of %s", primaryPod, primaryNode, nodeName)
	}
	return r.waitPostgresClusterSynchronized(ctx, primaryPod)
}

func (r *kubernetesClusterStepRunner) waitPostgresClusterSynchronized(ctx context.Context, target string) error {
	if !clusterControllerNodeRegex.MatchString(target) {
		return errors.New("invalid CloudNativePG primary identity")
	}
	clusterPath := fmt.Sprintf("/apis/postgresql.cnpg.io/v1/namespaces/%s/clusters/borealis-postgres", r.namespace)
	pollInterval := r.jobPollInterval
	if pollInterval <= 0 {
		pollInterval = 2 * time.Second
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	lastState := "unknown"
	var lastErr error
	for {
		var cluster map[string]any
		if err := r.kube.getJSON(ctx, clusterPath, &cluster); err != nil {
			lastErr = err
		} else {
			spec := nestedMap(cluster, "spec")
			status := nestedMap(cluster, "status")
			instances := coerceInt64(spec["instances"])
			if instances == 0 {
				instances = coerceInt64(status["instances"])
			}
			readyInstances := coerceInt64(status["readyInstances"])
			current := cleanText(status["currentPrimary"])
			requested := cleanText(status["targetPrimary"])
			phase := cleanText(status["phase"])
			lastState = fmt.Sprintf("phase=%s current=%s target=%s ready=%d/%d", phase, current, requested, readyInstances, instances)
			if instances > 0 && readyInstances == instances && current == target && requested == target && strings.EqualFold(phase, "Cluster in healthy state") {
				replicationReady, probeErr := r.postgresReplicationReady(ctx, "", instances-1)
				if probeErr != nil {
					lastErr = probeErr
				} else if replicationReady {
					return nil
				}
			}
		}
		select {
		case <-ctx.Done():
			message := fmt.Errorf("CloudNativePG did not reach synchronized healthy state on %s (%s): %w", target, lastState, ctx.Err())
			if lastErr != nil {
				return errors.Join(message, lastErr)
			}
			return message
		case <-ticker.C:
		}
	}
}

func (r *kubernetesClusterStepRunner) postgresReplicationReady(ctx context.Context, target string, expectedReplicas int64) (bool, error) {
	if r.postgresReplicationProbe != nil {
		return r.postgresReplicationProbe(ctx, target, expectedReplicas)
	}
	if r.db == nil {
		return false, errors.New("PostgreSQL replication probe database is unavailable")
	}
	if target == "" && expectedReplicas <= 0 {
		return true, nil
	}
	conn, err := r.db.Conn(ctx)
	if err != nil {
		return false, err
	}
	if target != "" {
		var state, syncState string
		var flushCaughtUp bool
		queryErr := conn.QueryRowContext(ctx, `
			SELECT state,
			       sync_state,
			       COALESCE(flush_lsn >= pg_current_wal_flush_lsn(), FALSE)
			FROM pg_stat_replication
			WHERE application_name=$1
		`, target).Scan(&state, &syncState, &flushCaughtUp)
		closeErr := conn.Close()
		if errors.Is(queryErr, sql.ErrNoRows) {
			return false, closeErr
		}
		if queryErr != nil {
			return false, queryErr
		}
		if closeErr != nil {
			return false, closeErr
		}
		return state == "streaming" && (syncState == "sync" || syncState == "quorum") && flushCaughtUp, nil
	}
	var caughtUp, synchronous int64
	queryErr := conn.QueryRowContext(ctx, `
		SELECT COUNT(*) FILTER (
		           WHERE state='streaming'
		             AND flush_lsn IS NOT NULL
		             AND flush_lsn >= pg_current_wal_flush_lsn()
		       ),
		       COUNT(*) FILTER (
		           WHERE state='streaming'
		             AND sync_state IN ('sync','quorum')
		             AND flush_lsn IS NOT NULL
		             AND flush_lsn >= pg_current_wal_flush_lsn()
		       )
		FROM pg_stat_replication
	`).Scan(&caughtUp, &synchronous)
	closeErr := conn.Close()
	if queryErr != nil {
		return false, queryErr
	}
	if closeErr != nil {
		return false, closeErr
	}
	return caughtUp >= expectedReplicas && synchronous >= 1, nil
}

func podReady(pod map[string]any) bool {
	for _, raw := range anySlice(nestedMap(pod, "status")["conditions"]) {
		condition, _ := raw.(map[string]any)
		if cleanText(condition["type"]) == "Ready" {
			return strings.EqualFold(cleanText(condition["status"]), "True")
		}
	}
	return false
}

func (r *kubernetesClusterStepRunner) patchNodeLabels(ctx context.Context, nodeName string, labels map[string]string) error {
	values := make(map[string]any, len(labels))
	for key, value := range labels {
		values[key] = value
	}
	return r.patchNodeLabelValues(ctx, nodeName, values)
}

func (r *kubernetesClusterStepRunner) patchNodeLabelValues(ctx context.Context, nodeName string, labels map[string]any) error {
	if !clusterControllerNodeRegex.MatchString(nodeName) {
		return errors.New("invalid Kubernetes node name")
	}
	metadata, err := r.preparedAdmissionNodeMetadata(ctx, nodeName)
	if err != nil {
		return err
	}
	metadata["labels"] = labels
	var output map[string]any
	return r.kube.doJSON(ctx, http.MethodPatch, "/api/v1/nodes/"+nodeName, map[string]any{"metadata": metadata}, "application/strategic-merge-patch+json", &output, 30*time.Second)
}

func (r *kubernetesClusterStepRunner) nodeActionJob(ctx context.Context, operation clusterControllerOperation, step clusterControllerStep, node clusterControllerNode, verb string) error {
	// Only a fully contained, read-only health window can request another
	// observation. Rebuild its request from current SQL authority every time.
	for observation := 1; ; observation++ {
		current := step
		if observation > 1 {
			current.Name = fmt.Sprintf("%s:observation:%d", step.Name, observation)
		}
		err := r.nodeActionJobOnce(ctx, operation, current, node, verb)
		if err != errAdmissionHealthWindow || verb != "InspectHealth" || clusterSSHPreparedAdmissionRuntimeFrom(ctx) == nil {
			return err
		}
		if observation == pairRecoveryAttempts {
			if emit, ok := ctx.Value(clusterSSHPreparationObserverKey{}).(func(string)); ok {
				emit(fmt.Sprintf("check=admission_health_window_closed target=%s observations=%d", node.ID, observation))
			}
			return err
		}
		delay := r.jobPollInterval
		if delay <= 0 || delay > time.Second {
			delay = time.Second
		}
		delay <<= observation - 1
		log.Printf("SSH admission operation=%s attempt=%d target=%s check=admission_health_window_closed observation=%d delay_ms=%d", operation.ID, operation.Attempt, node.ID, observation, delay.Milliseconds())
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

func (r *kubernetesClusterStepRunner) nodeActionJobOnce(ctx context.Context, operation clusterControllerOperation, step clusterControllerStep, node clusterControllerNode, verb string) error {
	actionImage := clusterOperationActionImage(operation, r.actionImage)
	if !borealisOperatorImmutableImageRefPattern.MatchString(actionImage) {
		return errors.New("BOREALIS_CLUSTER_ACTION_IMAGE must be immutable")
	}
	if node.ID == "" || !clusterControllerNodeRegex.MatchString(node.Name) {
		return errors.New("node action target is invalid")
	}
	jobName := clusterActionJobName(operation.ID, fmt.Sprintf("attempt:%d:%s", operation.Attempt, step.Name))
	path := fmt.Sprintf("/apis/batch/v1/namespaces/%s/jobs/%s", r.namespace, jobName)
	args := clusterNodeActionArgs(operation, verb)
	var preparedRequest *clusterbootstrap.PreparedAdmissionRequest
	if bound := clusterSSHPreparedAdmissionRuntimeFrom(ctx); bound != nil {
		if operation.Kind != "ssh_onboarding" || operation.ID != bound.operation.ID || operation.Attempt != bound.operation.Attempt {
			return errClusterConflict
		}
		request, err := bound.request(ctx, node, verb)
		if err != nil {
			return err
		}
		encoded, err := clusterbootstrap.EncodePreparedAdmissionRequest(request)
		if err != nil {
			return err
		}
		preparedRequest = &request
		args = []string{"client", "--verb", clusterbootstrap.PreparedAdmissionVerb, "--prepared-admission", encoded}
	} else if operation.Kind == "ssh_onboarding" {
		return errClusterConflict // A name-only action cannot consume SSH preparation.
	}
	if verb == "PrepareMemberRemoval" {
		fence, exists, err := removalFenceRecord(operation, node)
		if err != nil {
			return err
		}
		if !exists {
			return removalFenceRequired(node.Name)
		}
		args = append(args, removalFenceArgs(fence)...)
	}
	manifest := clusterActionJobManifest(jobName, r.namespace, node.Name, actionImage, args, operation.ID, step.Name)
	retryHealthStartup := operation.Kind == "engine_update" && verb == "InspectCandidateHealth"
	if retryHealthStartup {
		// During helper replacement runc can exit 128 before the client starts
		// when its socket mount disappears. A proven pre-dispatch socket
		// dial failure uses the same startup code. Remount once in a fresh Pod.
		// A rejected health check still exits 1 and fails immediately.
		spec := manifest["spec"].(map[string]any)
		spec["backoffLimit"] = 1
		spec["podFailurePolicy"] = map[string]any{"rules": []any{map[string]any{
			"action": "FailJob", "onExitCodes": map[string]any{
				"containerName": "action", "operator": "NotIn", "values": []int{128},
			},
		}}}
	}
	if preparedRequest != nil {
		return r.runClusterSSHPreparedAdmissionJob(ctx, operation, step, node, manifest, *preparedRequest)
	}
	u, private := ctx.Value(privateUpdateKey{}).(*privateUpdate)
	var observation nativeJobObservation
	if private {
		if u == nil || r.db == nil || r.namespace != "borealis" || cleanText(operation.Payload["action_image"]) != actionImage {
			return errExpansionHeld
		}
		var err error
		observation, err = u.updateJob(ctx, operation, node, verb, manifest)
		if err != nil {
			return err
		}
		if observation.Result != "" {
			if err = u.beforeJob(ctx, operation, nil); err != nil {
				return err
			}
			return observation.result()
		}
	}
	existing, err := r.readActionJob(ctx, path)
	if err != nil {
		if !kubernetesAPIErrorHasStatus(err, http.StatusNotFound) {
			return err
		}
		if private {
			if err := u.beforeJob(ctx, operation, &observation.Charge); err != nil {
				return err
			}
		}
		if err := r.kube.doJSON(ctx, http.MethodPost, fmt.Sprintf("/apis/batch/v1/namespaces/%s/jobs", r.namespace), manifest, "application/json", &existing, 30*time.Second); err != nil {
			if !kubernetesAPIErrorHasStatus(err, http.StatusConflict) {
				return err
			}
			existing, err = r.readActionJob(ctx, path)
			if err != nil {
				return fmt.Errorf("node action Job %s collision could not be inspected: %w", jobName, err)
			}
		}
	}
	if private {
		if err := observation.identify(existing, manifest); err != nil {
			return err
		}
		if err := observation.persist(ctx, r.db, u.owner); err != nil {
			return err
		}
		return r.waitActionResult(ctx, jobName, false, retryHealthStartup, func(job map[string]any) error {
			if err := observation.observe(ctx, r.kube, r.db, u.owner, job, manifest); err != nil {
				return err
			}
			return observation.result()
		})
	}
	if err := validateClusterActionJobIdentityForOperation(existing, manifest, operation.Kind == "engine_update" && !private); err != nil {
		return fmt.Errorf("node action Job %s does not match requested immutable action: %w", jobName, err)
	}
	if verb == "EnrollCluster" {
		return r.waitClusterInitJob(ctx, jobName)
	}
	return r.waitNodeActionJob(ctx, jobName, false, retryHealthStartup)
}

func clusterOperationActionImage(operation clusterControllerOperation, fallback string) string {
	if pinned := cleanText(operation.Payload["action_image"]); pinned != "" {
		return pinned
	}
	return strings.TrimSpace(fallback)
}

func clusterNodeActionArgs(operation clusterControllerOperation, verb string) []string {
	args := []string{"client", "--verb", verb}
	if verb == "PreflightRelease" || verb == "FetchRelease" || verb == "StagePinnedRelease" {
		args = append(args, "--release-tag", operation.TargetRelease, "--target-sha", operation.TargetSHA)
	}
	if verb == "StageRevisionImages" || verb == "RedeployRevision" || verb == "RedeployStagedRevision" || verb == "PromoteCandidate" {
		args = append(args, "--target-sha", operation.TargetSHA)
	}
	if (verb == "StageRevisionImages" && operation.TargetRelease != "") || (clusterSnapshotReleaseRE.MatchString(operation.TargetRelease) && textInSet(verb, "RedeployRevision", "RunSchemaPhase", "PromoteCandidate")) {
		args = append(args, "--release-tag", operation.TargetRelease)
	}
	if verb == "RunSchemaPhase" {
		args = append(args, "--schema-phase", cleanText(operation.Payload["schema_phase"]), "--target-sha", operation.TargetSHA)
	}
	if verb == "RunK3sProbeConformance" {
		args = append(args, "--k3s-version", operation.TargetRelease)
	}
	if verb == "EnterApplicationDrain" || verb == "PrepareMemberRemoval" {
		args = append(args, "--reason", firstText(cleanText(operation.Payload["reason"]), operation.Kind))
	}
	if verb == "EnrollCluster" {
		args = append(args,
			"--release-tag", cleanText(operation.Payload["baseline_release"]),
			"--cluster-vip", cleanText(operation.Payload["cluster_vip"]),
			"--target-sha", cleanText(operation.Payload["baseline_sha"]),
		)
		if operation.Payload[requireConversionRecoveryArtifact] == true {
			args = append(args, "--require-recovery-artifact")
		}
	}
	return args
}

func (r *kubernetesClusterStepRunner) applyK3sUpgrade(ctx context.Context, operation clusterControllerOperation, node clusterControllerNode) error {
	version := operation.TargetRelease
	imageRef := cleanText(operation.Payload["upgrade_image"])
	if !clusterK3sRE.MatchString(version) || !borealisOperatorImmutableImageRefPattern.MatchString(imageRef) {
		return errors.New("K3s Plan requires stable version and immutable upgrade image")
	}
	attemptKey := clusterOperationAttemptKey(operation)
	planName := clusterK3sPlanName(attemptKey, node.Name)
	var currentNode map[string]any
	if err := r.kube.getJSON(ctx, "/api/v1/nodes/"+node.Name, &currentNode); err == nil && k3sNodeReadyAtVersion(currentNode, version) {
		// A restarted controller can observe the new kubelet before the
		// upgrade Job has committed its Node update. Let the Plan finish.
		if cleanText(nestedMap(nestedMap(currentNode, "metadata"), "labels")["borealis.io/k3s-upgrade-operation"]) == attemptKey {
			return r.waitK3sUpgradePlan(ctx, planName, node.Name, version)
		}
		if err := r.setNodeUnschedulable(ctx, node.Name, false); err != nil {
			return err
		}
		return r.verifyK3sNodeVersion(ctx, node.Name, version)
	} else if err != nil && !transientKubernetesAPIError(err) {
		return err
	}
	planPath := fmt.Sprintf("/apis/upgrade.cattle.io/v1/namespaces/%s/plans/%s", clusterUpgradeNamespace, planName)
	manifest := map[string]any{
		"apiVersion": "upgrade.cattle.io/v1",
		"kind":       "Plan",
		"metadata": map[string]any{
			"name":      planName,
			"namespace": clusterUpgradeNamespace,
			"labels": map[string]string{
				"app.kubernetes.io/name":   "borealis-k3s-upgrade",
				"borealis.io/operation-id": operation.ID,
			},
		},
		"spec": map[string]any{
			"concurrency":           1,
			"exclusive":             true,
			"cordon":                true,
			"jobActiveDeadlineSecs": 1800,
			"version":               version,
			"serviceAccountName":    "system-upgrade",
			"nodeSelector": map[string]any{"matchExpressions": []any{map[string]any{
				"key": "borealis.io/k3s-upgrade-operation", "operator": "In", "values": []string{attemptKey},
			}}},
			"upgrade": map[string]any{"image": imageRef},
		},
	}
	var existing map[string]any
	if err := r.kube.getJSON(ctx, planPath, &existing); err != nil {
		if !strings.Contains(err.Error(), "returned HTTP 404") {
			return err
		}
		if err := r.kube.doJSON(ctx, http.MethodPost, fmt.Sprintf("/apis/upgrade.cattle.io/v1/namespaces/%s/plans", clusterUpgradeNamespace), manifest, "application/json", &existing, 30*time.Second); err != nil {
			return err
		}
	} else if cleanText(nestedMap(nestedMap(existing, "metadata"), "labels")["borealis.io/operation-id"]) != operation.ID {
		return errors.New("K3s upgrade Plan name collision")
	}
	if err := r.patchNodeLabelValues(ctx, node.Name, map[string]any{"borealis.io/k3s-upgrade-operation": attemptKey}); err != nil {
		return err
	}
	return r.waitK3sUpgradePlan(ctx, planName, node.Name, version)
}

func clusterK3sPlanName(operationID, nodeName string) string {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(operationID + ":" + nodeName))
	prefix := strings.ReplaceAll(operationID, "-", "")
	if len(prefix) > 12 {
		prefix = prefix[:12]
	}
	return fmt.Sprintf("borealis-k3s-%s-%08x", prefix, hash.Sum32())
}

func clusterOperationAttemptKey(operation clusterControllerOperation) string {
	attempt := operation.Attempt
	if attempt < 1 {
		attempt = 1
	}
	return fmt.Sprintf("%s-attempt-%d", operation.ID, attempt)
}

func (r *kubernetesClusterStepRunner) waitK3sUpgradePlan(ctx context.Context, planName, nodeName, version string) error {
	planPath := fmt.Sprintf("/apis/upgrade.cattle.io/v1/namespaces/%s/plans/%s", clusterUpgradeNamespace, planName)
	jobsPath := fmt.Sprintf("/apis/batch/v1/namespaces/%s/jobs?labelSelector=%s", clusterUpgradeNamespace, url.QueryEscape("upgrade.cattle.io/plan="+planName))
	pollInterval := r.jobPollInterval
	if pollInterval <= 0 {
		pollInterval = 3 * time.Second
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var lastTransientErr error
	var pending string
	for {
		var plan map[string]any
		if err := r.kube.getJSON(ctx, planPath, &plan); err != nil {
			if !transientKubernetesAPIError(err) {
				return err
			}
			lastTransientErr = err
		} else {
			lastTransientErr = nil
			status := nestedMap(plan, "status")
			if clusterK3sPlanVersionMatches(cleanText(status["latestVersion"]), version) {
				for _, raw := range anySlice(status["conditions"]) {
					condition, _ := raw.(map[string]any)
					conditionType := cleanText(condition["type"])
					conditionStatus := cleanText(condition["status"])
					if conditionType == "Validated" && conditionStatus == "False" {
						return fmt.Errorf("K3s upgrade Plan validation failed: %s", firstText(cleanText(condition["message"]), cleanText(condition["reason"])))
					}
					if conditionType == "Complete" && conditionStatus == "True" {
						// A Plan can be Complete before its selector matches a Node.
						// The upgrade controller writes this hash and clears its
						// cordon in one Node update after the Job succeeds.
						var node map[string]any
						if err := r.kube.getJSON(ctx, "/api/v1/nodes/"+nodeName, &node); err != nil {
							if !transientKubernetesAPIError(err) {
								return err
							}
							lastTransientErr = err
							break
						}
						hash := cleanText(status["latestHash"])
						labels := nestedMap(nestedMap(node, "metadata"), "labels")
						applied := hash != "" && cleanText(labels["plan.upgrade.cattle.io/"+planName]) == hash
						cordoned := nestedMap(node, "spec")["unschedulable"] == true
						ready := k3sNodeReadyAtVersion(node, version)
						if applied && ready && !cordoned {
							return nil
						}
						pending = fmt.Sprintf("node %s requires completed Plan hash, Ready voter at %s and released cordon (hash matched=%t, ready voter at target=%t, cordoned=%t)", nodeName, version, applied, ready, cordoned)
					}
				}
			}
			var jobs map[string]any
			if err := r.kube.getJSON(ctx, jobsPath, &jobs); err != nil {
				if !transientKubernetesAPIError(err) {
					return err
				}
				lastTransientErr = err
			} else {
				for _, raw := range anySlice(jobs["items"]) {
					job, _ := raw.(map[string]any)
					if resourceConditionTrue(job, "Failed") {
						return fmt.Errorf("K3s upgrade Plan %s has failed Job", planName)
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			message := fmt.Errorf("K3s upgrade Plan %s did not complete: %w", planName, ctx.Err())
			if pending != "" {
				message = fmt.Errorf("%w: %s", message, pending)
			}
			if lastTransientErr != nil {
				return errors.Join(message, lastTransientErr)
			}
			return message
		case <-ticker.C:
		}
	}
}

func clusterK3sPlanVersionMatches(reported, target string) bool {
	return reported == target || reported == strings.Replace(target, "+k3s", "-k3s", 1)
}

func (r *kubernetesClusterStepRunner) setNodeUnschedulable(ctx context.Context, nodeName string, unschedulable bool) error {
	var output map[string]any
	return r.kube.doJSON(
		ctx,
		http.MethodPatch,
		"/api/v1/nodes/"+nodeName,
		map[string]any{"spec": map[string]any{"unschedulable": unschedulable}},
		"application/merge-patch+json",
		&output,
		30*time.Second,
	)
}

func (r *kubernetesClusterStepRunner) verifyK3sNodeVersion(ctx context.Context, nodeName, version string) error {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		var node map[string]any
		if err := r.kube.getJSON(ctx, "/api/v1/nodes/"+nodeName, &node); err == nil {
			if k3sNodeReadyAtVersion(node, version) && nestedMap(node, "spec")["unschedulable"] != true {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("node %s did not return Ready as K3s %s: %w", nodeName, version, ctx.Err())
		case <-ticker.C:
		}
	}
}

func k3sNodeReadyAtVersion(node map[string]any, version string) bool {
	nodeInfo := nestedMap(nestedMap(node, "status"), "nodeInfo")
	return nodeConditionTrue(node, "Ready") && nodeConditionTrue(node, "EtcdIsVoter") && cleanText(nodeInfo["kubeletVersion"]) == version
}

func (r *kubernetesClusterStepRunner) cleanupK3sUpgrade(ctx context.Context, operation clusterControllerOperation, nodeName string) error {
	planName := clusterK3sPlanName(clusterOperationAttemptKey(operation), nodeName)
	if err := r.patchNodeLabelValues(ctx, nodeName, map[string]any{"borealis.io/k3s-upgrade-operation": nil}); err != nil {
		return err
	}
	var output map[string]any
	path := fmt.Sprintf("/apis/upgrade.cattle.io/v1/namespaces/%s/plans/%s", clusterUpgradeNamespace, planName)
	if err := r.kube.doJSON(ctx, http.MethodDelete, path, map[string]any{"apiVersion": "v1", "kind": "DeleteOptions", "propagationPolicy": "Background"}, "application/json", &output, 30*time.Second); err != nil && !strings.Contains(err.Error(), "returned HTTP 404") {
		return err
	}
	return nil
}

func (r *kubernetesClusterStepRunner) cleanupK3sUpgradeOperationPlans(ctx context.Context, operationID string) error {
	listPath := fmt.Sprintf(
		"/apis/upgrade.cattle.io/v1/namespaces/%s/plans?labelSelector=%s",
		clusterUpgradeNamespace,
		url.QueryEscape("borealis.io/operation-id="+operationID),
	)
	var plans map[string]any
	if err := r.kube.getJSON(ctx, listPath, &plans); err != nil {
		return err
	}
	for _, raw := range anySlice(plans["items"]) {
		plan, _ := raw.(map[string]any)
		metadata := nestedMap(plan, "metadata")
		name := cleanText(metadata["name"])
		if !clusterControllerNodeRegex.MatchString(name) || cleanText(nestedMap(metadata, "labels")["borealis.io/operation-id"]) != operationID {
			return errors.New("K3s retry found Plan outside operation ownership")
		}
		var output map[string]any
		path := fmt.Sprintf("/apis/upgrade.cattle.io/v1/namespaces/%s/plans/%s", clusterUpgradeNamespace, name)
		if err := r.kube.doJSON(ctx, http.MethodDelete, path, map[string]any{"apiVersion": "v1", "kind": "DeleteOptions", "propagationPolicy": "Background"}, "application/json", &output, 30*time.Second); err != nil && !strings.Contains(err.Error(), "returned HTTP 404") {
			return err
		}
	}
	return nil
}

func (r *kubernetesClusterStepRunner) verifyCNPGMigration(ctx context.Context) error {
	// EnrollCluster verifies the original StatefulSet and actual executions
	// under the conversion lock after workload initialization. This controller
	// has no StatefulSet read grant. Independently verify the destination here.
	var cluster struct {
		Metadata struct{ DeletionTimestamp string }
		Spec     struct{ Instances int }
		Status   struct {
			Instances, ReadyInstances int
			CurrentPrimary            string
		}
	}
	path := fmt.Sprintf("/apis/postgresql.cnpg.io/v1/namespaces/%s/clusters/borealis-postgres", r.namespace)
	if err := r.kube.getJSON(ctx, path, &cluster); err != nil {
		return err
	}
	status := cluster.Status
	if cluster.Metadata.DeletionTimestamp != "" || cluster.Spec.Instances != 1 ||
		status.Instances != 1 || status.ReadyInstances != 1 || strings.TrimSpace(status.CurrentPrimary) == "" {
		return fmt.Errorf("CloudNativePG migration requires a single ready primary: desired=%d instances=%d ready=%d primary_present=%t deleting=%t",
			cluster.Spec.Instances, status.Instances, status.ReadyInstances, strings.TrimSpace(status.CurrentPrimary) != "", cluster.Metadata.DeletionTimestamp != "")
	}
	return nil
}

func clusterActionJobName(operationID, step string) string {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(step))
	prefix := strings.ReplaceAll(operationID, "-", "")
	if len(prefix) > 12 {
		prefix = prefix[:12]
	}
	return fmt.Sprintf("cluster-%s-%08x", prefix, hash.Sum32())
}

func clusterActionStepLabel(step string) string {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(step))
	value := strings.Map(func(char rune) rune {
		switch {
		case char >= 'a' && char <= 'z', char >= 'A' && char <= 'Z', char >= '0' && char <= '9', char == '-', char == '_', char == '.':
			return char
		default:
			return '-'
		}
	}, step)
	value = strings.Trim(value, "-_.")
	if value == "" {
		value = "step"
	}
	if len(value) <= 63 {
		return value
	}
	prefix := strings.TrimRight(value[:54], "-_.")
	if prefix == "" {
		prefix = "step"
	}
	return fmt.Sprintf("%s-%08x", prefix, hash.Sum32())
}

func clusterActionJobManifest(name, namespace, nodeName, imageRef string, args []string, operationID, step string) map[string]any {
	return map[string]any{
		"apiVersion": "batch/v1", "kind": "Job",
		"metadata": map[string]any{
			"name": name, "namespace": namespace,
			"labels":      map[string]string{"app.kubernetes.io/name": "borealis-node-action", "borealis.io/operation-id": operationID},
			"annotations": map[string]string{"borealis.io/operation-step": step},
		},
		"spec": map[string]any{"backoffLimit": 0, "ttlSecondsAfterFinished": 86400, "template": map[string]any{
			"metadata": map[string]any{"labels": map[string]string{"app.kubernetes.io/name": "borealis-node-action", "borealis.io/operation-step": clusterActionStepLabel(step)}},
			"spec": map[string]any{
				"restartPolicy": "Never", "nodeName": nodeName, "serviceAccountName": "borealis-cluster-controller", "automountServiceAccountToken": false,
				"containers": []any{map[string]any{
					"name": "action", "image": imageRef, "imagePullPolicy": "IfNotPresent", "command": []string{"/usr/local/bin/borealis-node-manager"}, "args": args,
					"securityContext": map[string]any{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "runAsNonRoot": true, "runAsUser": 64646, "runAsGroup": 64646, "capabilities": map[string]any{"drop": []string{"ALL"}}},
					"volumeMounts": []any{
						map[string]any{"name": "manager-socket", "mountPath": clusterNodeManagerSocket},
						map[string]any{"name": "manager-token", "mountPath": clusterNodeManagerToken, "readOnly": true},
					},
				}},
				"volumes": []any{
					map[string]any{"name": "manager-socket", "hostPath": map[string]any{"path": clusterNodeManagerSocket, "type": "Socket"}},
					map[string]any{"name": "manager-token", "hostPath": map[string]any{"path": clusterNodeManagerToken, "type": "File"}},
				},
			},
		}},
	}
}

func validateClusterActionJobIdentity(actual, expected map[string]any) error {
	return validateClusterActionJobIdentityForOperation(actual, expected, false)
}

func validateClusterActionJobIdentityForOperation(actual, expected map[string]any, allowEngineUpdateImageTransition bool) error {
	actualMetadata := nestedMap(actual, "metadata")
	expectedMetadata := nestedMap(expected, "metadata")
	for _, key := range []string{"name", "namespace"} {
		if cleanText(actualMetadata[key]) != cleanText(expectedMetadata[key]) {
			return fmt.Errorf("metadata %s mismatch", key)
		}
	}
	actualLabels := clusterStringMap(actualMetadata["labels"])
	expectedLabels := clusterStringMap(expectedMetadata["labels"])
	if actualLabels["borealis.io/operation-id"] != expectedLabels["borealis.io/operation-id"] {
		return errors.New("operation label mismatch")
	}
	actualAnnotations := clusterStringMap(actualMetadata["annotations"])
	expectedAnnotations := clusterStringMap(expectedMetadata["annotations"])
	if actualAnnotations["borealis.io/operation-step"] != expectedAnnotations["borealis.io/operation-step"] {
		return errors.New("operation step annotation mismatch")
	}

	actualSpec, expectedSpec := nestedMap(actual, "spec"), nestedMap(expected, "spec")
	// A Job created by the previous controller can retain its stricter
	// zero-retry policy. Never adopt a broader retry budget or failure policy.
	if coerceInt64(actualSpec["backoffLimit"]) != 0 || actualSpec["podFailurePolicy"] != nil {
		if coerceInt64(actualSpec["backoffLimit"]) != coerceInt64(expectedSpec["backoffLimit"]) ||
			canonicalJSON(actualSpec["podFailurePolicy"]) != canonicalJSON(expectedSpec["podFailurePolicy"]) {
			return errors.New("action Job retry policy mismatch")
		}
	}
	actualTemplate := nestedMap(actualSpec, "template")
	expectedTemplate := nestedMap(expectedSpec, "template")
	actualStepLabels := clusterStringMap(nestedMap(actualTemplate, "metadata")["labels"])
	expectedStepLabels := clusterStringMap(nestedMap(expectedTemplate, "metadata")["labels"])
	if actualStepLabels["borealis.io/operation-step"] != expectedStepLabels["borealis.io/operation-step"] {
		return errors.New("operation step label mismatch")
	}
	actualPod := nestedMap(actualTemplate, "spec")
	expectedPod := nestedMap(expectedTemplate, "spec")
	if cleanText(actualPod["nodeName"]) != cleanText(expectedPod["nodeName"]) {
		return errors.New("target node mismatch")
	}
	if cleanText(actualPod["serviceAccountName"]) != cleanText(expectedPod["serviceAccountName"]) || actualPod["automountServiceAccountToken"] != expectedPod["automountServiceAccountToken"] {
		return errors.New("pod identity boundary mismatch")
	}
	actualContainers := anySlice(actualPod["containers"])
	expectedContainers := anySlice(expectedPod["containers"])
	if len(actualContainers) != 1 || len(expectedContainers) != 1 {
		return errors.New("action container count mismatch")
	}
	actualContainer, actualOK := actualContainers[0].(map[string]any)
	expectedContainer, expectedOK := expectedContainers[0].(map[string]any)
	if !actualOK || !expectedOK || cleanText(actualContainer["name"]) != cleanText(expectedContainer["name"]) {
		return errors.New("action container identity mismatch")
	}
	actualImage := cleanText(actualContainer["image"])
	expectedImage := cleanText(expectedContainer["image"])
	if actualImage != expectedImage {
		// A rolling Engine update can replace the controller holding the
		// operation lease while its already-created fixed action Job is still
		// running. Resume that exact operation/attempt/step only when both old
		// and new action images remain immutable Borealis image references.
		if !allowEngineUpdateImageTransition || !borealisOperatorImmutableImageRefPattern.MatchString(actualImage) || !borealisOperatorImmutableImageRefPattern.MatchString(expectedImage) {
			return errors.New("action image mismatch")
		}
	}
	if !clusterStringSlicesEqual(clusterStringSlice(actualContainer["command"]), clusterStringSlice(expectedContainer["command"])) {
		return errors.New("action command mismatch")
	}
	if !clusterStringSlicesEqual(clusterStringSlice(actualContainer["args"]), clusterStringSlice(expectedContainer["args"])) {
		return errors.New("action arguments mismatch")
	}
	return nil
}

func clusterStringMap(value any) map[string]string {
	result := map[string]string{}
	switch typed := value.(type) {
	case map[string]string:
		for key, item := range typed {
			result[key] = item
		}
	case map[string]any:
		for key, item := range typed {
			result[key] = cleanText(item)
		}
	}
	return result
}

func clusterStringSlice(value any) []string {
	switch typed := value.(type) {
	case []string:
		return append([]string(nil), typed...)
	case []any:
		result := make([]string, 0, len(typed))
		for _, item := range typed {
			result = append(result, cleanText(item))
		}
		return result
	default:
		return nil
	}
}

func clusterStringSlicesEqual(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

// A successor may need to attach to an already running Job while the
// API is restarting. Retry only its GET, under the current operation lease.
// Only a definitive initial 404 permits creation. Never replay a POST here.
func (r *kubernetesClusterStepRunner) readActionJob(ctx context.Context, path string) (map[string]any, error) {
	interval := r.jobPollInterval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	delay := interval
	start := time.Now()
	for attempt := 1; ; attempt++ {
		var job map[string]any
		err := r.kube.getJSON(ctx, path, &job)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !transientKubernetesAPIError(err) {
			return job, err
		}
		if attempt == 5 {
			return nil, fmt.Errorf("action Job observation unavailable after %d reads in %s: %w", attempt, time.Since(start).Round(time.Millisecond), err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
		delay = min(2*delay+interval, 65*time.Second)
	}
}

func (r *kubernetesClusterStepRunner) waitJob(ctx context.Context, name string) error {
	return r.waitNodeActionJob(ctx, name, false, false)
}

func (r *kubernetesClusterStepRunner) waitClusterInitJob(ctx context.Context, name string) error {
	return r.waitNodeActionJob(ctx, name, true, false)
}

func (r *kubernetesClusterStepRunner) waitNodeActionJob(ctx context.Context, name string, allowClusterInitAuthorizationTransition, retryHealthStartup bool) error {
	return r.waitActionResult(ctx, name, allowClusterInitAuthorizationTransition, retryHealthStartup, nil)
}

func (r *kubernetesClusterStepRunner) waitActionResult(ctx context.Context, name string, allowClusterInitAuthorizationTransition, retryHealthStartup bool, terminal func(map[string]any) error) error {
	path := fmt.Sprintf("/apis/batch/v1/namespaces/%s/jobs/%s", r.namespace, name)
	pollInterval := r.jobPollInterval
	if pollInterval <= 0 {
		pollInterval = 2 * time.Second
	}
	authorizationGrace := r.clusterInitAuthorizationGrace
	if authorizationGrace <= 0 {
		authorizationGrace = 2 * time.Minute
	}
	var authorizationFailureStarted time.Time
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		var job map[string]any
		if err := r.kube.getJSON(ctx, path, &job); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if allowClusterInitAuthorizationTransition && clusterInitAuthorizationTransitionError(err) {
				if authorizationFailureStarted.IsZero() {
					authorizationFailureStarted = time.Now()
				}
				if time.Since(authorizationFailureStarted) >= authorizationGrace {
					return fmt.Errorf("cluster-init Kubernetes authorization did not recover within %s: %w", authorizationGrace, err)
				}
			} else if !transientKubernetesAPIError(err) {
				return err
			}
		} else {
			authorizationFailureStarted = time.Time{}
			status := nestedMap(job, "status")
			if terminal != nil {
				if resourceConditionTrue(job, "Complete") || resourceConditionTrue(job, "Failed") {
					return terminal(job)
				}
			} else if coerceInt64(status["succeeded"]) > 0 {
				return nil
			}
			// A failed Pod is terminal for zero-retry Jobs. For a Job with a
			// retry budget, Kubernetes decides when the failure is terminal.
			waitingForRetry := retryHealthStartup && coerceInt64(nestedMap(job, "spec")["backoffLimit"]) == 1
			if terminal == nil && (resourceConditionTrue(job, "Failed") || (coerceInt64(status["failed"]) > 0 && !waitingForRetry)) {
				return fmt.Errorf("node action Job %s failed", name)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func clusterInitAuthorizationTransitionError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "returned http 401") || strings.Contains(message, "returned http 403")
}

func transientKubernetesAPIError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) {
		return true
	}
	message := strings.ToLower(err.Error())
	for _, status := range []string{
		"returned http 429",
		"returned http 500",
		"returned http 502",
		"returned http 503",
		"returned http 504",
	} {
		if strings.Contains(message, status) {
			return true
		}
	}
	var networkError net.Error
	if errors.As(err, &networkError) && (networkError.Timeout() || networkError.Temporary()) {
		return true
	}
	for _, fragment := range []string{
		"connection refused",
		"connection reset",
		"connection aborted",
		"server closed idle connection",
		"tls handshake timeout",
		"unexpected eof",
	} {
		if strings.Contains(message, fragment) {
			return true
		}
	}
	return false
}

func (r *kubernetesClusterStepRunner) waitNodeEndpointsWithdrawn(ctx context.Context, nodeName string) error {
	path := fmt.Sprintf("/apis/discovery.k8s.io/v1/namespaces/%s/endpointslices?labelSelector=app.kubernetes.io%%2Fpart-of%%3Dborealis", r.namespace)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		var payload map[string]any
		if err := r.kube.getJSON(ctx, path, &payload); err != nil {
			return err
		}
		foundReady := false
		for _, item := range anySlice(payload["items"]) {
			slice, _ := item.(map[string]any)
			serviceName := cleanText(nestedMap(nestedMap(slice, "metadata"), "labels")["kubernetes.io/service-name"])
			if !clusterDrainedTrafficService(serviceName) {
				continue
			}
			for _, endpointRaw := range anySlice(slice["endpoints"]) {
				endpoint, _ := endpointRaw.(map[string]any)
				conditions := mapStringAny(endpoint["conditions"])
				if cleanText(endpoint["nodeName"]) == nodeName && conditions["ready"] != false && !clusterCandidateEndpoint(endpoint) {
					foundReady = true
				}
			}
		}
		if !foundReady {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func clusterCandidateEndpoint(endpoint map[string]any) bool {
	targetRef := mapStringAny(endpoint["targetRef"])
	return cleanText(targetRef["kind"]) == "Pod" && strings.Contains(cleanText(targetRef["name"]), "-candidate-")
}

func clusterDrainedTrafficService(name string) bool {
	return textInSet(name,
		"api-backend",
		"api-backend-aegis",
		"job-scheduler",
		"remote-desktop-guacd",
		"traefik-edge",
		"webui-frontend",
	) || strings.HasPrefix(name, "site-worker-")
}

func (r *kubernetesClusterStepRunner) nodeReady(ctx context.Context, nodeName string) (bool, error) {
	if !clusterControllerNodeRegex.MatchString(nodeName) {
		return false, errors.New("invalid cluster node name")
	}
	var node map[string]any
	if err := r.kube.getJSON(ctx, "/api/v1/nodes/"+nodeName, &node); err != nil {
		if strings.Contains(err.Error(), "returned HTTP 404") {
			return false, nil
		}
		return false, err
	}
	for _, conditionRaw := range anySlice(nestedMap(node, "status")["conditions"]) {
		condition, _ := conditionRaw.(map[string]any)
		if cleanText(condition["type"]) == "Ready" {
			return cleanText(condition["status"]) == "True", nil
		}
	}
	return false, nil
}

func (r *kubernetesClusterStepRunner) kubernetesNodeExists(ctx context.Context, nodeName string) (bool, error) {
	if !clusterControllerNodeRegex.MatchString(nodeName) {
		return false, errors.New("invalid cluster node name")
	}
	var node map[string]any
	if err := r.kube.getJSON(ctx, "/api/v1/nodes/"+nodeName, &node); err != nil {
		if strings.Contains(err.Error(), "returned HTTP 404") {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (r *kubernetesClusterStepRunner) waitNodeNotReady(ctx context.Context, nodeName string) error {
	pollInterval := r.jobPollInterval
	if pollInterval <= 0 {
		pollInterval = 2 * time.Second
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var lastErr error
	for {
		ready, err := r.nodeReady(ctx, nodeName)
		if err == nil && !ready {
			return nil
		}
		if err != nil {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			message := fmt.Errorf("node %s did not become NotReady after K3s fence: %w", nodeName, ctx.Err())
			if lastErr != nil {
				return errors.Join(message, lastErr)
			}
			return message
		case <-ticker.C:
		}
	}
}

func (r *kubernetesClusterStepRunner) removeEtcdMembership(ctx context.Context, nodeName string, fence clusterRemovalFence) error {
	if !clusterControllerNodeRegex.MatchString(nodeName) || fence.NodeName != nodeName || fence.AcknowledgedAt == 0 ||
		!clusterUUIDRE.MatchString(fence.NodeUID) || !clusterEtcdMemberNameRE.MatchString(fence.EtcdMemberName) {
		return removalFenceRequired(nodeName)
	}
	path := "/api/v1/nodes/" + nodeName
	pollInterval := r.jobPollInterval
	if pollInterval <= 0 {
		pollInterval = 2 * time.Second
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var lastErr error
	for {
		var observed map[string]any
		err := r.kube.getJSON(ctx, path, &observed)
		if err != nil && kubernetesAPIErrorHasStatus(err, http.StatusNotFound) {
			return nil
		}
		if err != nil {
			lastErr = err
		} else {
			if err := validateRemovalNodeIdentity(observed, fence); err != nil {
				return err
			}
			observedAnnotations, _ := nestedMap(observed, "metadata")["annotations"].(map[string]any)
			removedName := cleanText(observedAnnotations[clusterK3sEtcdRemovedNameAnnotation])
			if removedName != "" {
				return nil
			}
			if cleanText(observedAnnotations[clusterK3sEtcdRemoveAnnotation]) != "true" {
				resourceVersion := cleanText(nestedMap(observed, "metadata")["resourceVersion"])
				if resourceVersion == "" {
					return errors.New("Kubernetes member resource version is unavailable")
				}
				patch := map[string]any{"metadata": map[string]any{"uid": fence.NodeUID, "resourceVersion": resourceVersion, "annotations": map[string]any{clusterK3sEtcdRemoveAnnotation: "true"}}}
				var output map[string]any
				if patchErr := r.kube.doJSON(ctx, http.MethodPatch, path, patch, "application/strategic-merge-patch+json", &output, 30*time.Second); patchErr != nil {
					lastErr = patchErr
				} else {
					lastErr = nil
				}
			}
		}
		select {
		case <-ctx.Done():
			message := fmt.Errorf("K3s etcd membership was not removed for %s: %w", nodeName, ctx.Err())
			if lastErr != nil {
				return errors.Join(message, lastErr)
			}
			return message
		case <-ticker.C:
		}
	}
}

func (r *kubernetesClusterStepRunner) removalRetryHasFencedTarget(ctx context.Context, operation clusterControllerOperation, nodes []clusterControllerNode) (bool, error) {
	targets := make(map[string]bool, len(anySlice(operation.Payload["removal_node_ids"])))
	for _, rawID := range anySlice(operation.Payload["removal_node_ids"]) {
		targets[cleanText(rawID)] = true
	}
	fenced := false
	for _, node := range nodes {
		if !targets[node.ID] {
			continue
		}
		fence, _, err := r.removalFenceStatus(ctx, operation, node)
		if err != nil {
			return false, err
		}
		fenced = fenced || fence.AcknowledgedAt > 0
	}
	return fenced, nil
}

func clusterRemovalSurvivorNodes(operation clusterControllerOperation, nodes []clusterControllerNode) ([]clusterControllerNode, error) {
	removed := make(map[string]bool, len(anySlice(operation.Payload["removal_node_ids"])))
	for _, rawID := range anySlice(operation.Payload["removal_node_ids"]) {
		removed[cleanText(rawID)] = true
	}
	survivors := make([]clusterControllerNode, 0, len(nodes))
	for _, node := range nodes {
		if !removed[node.ID] {
			survivors = append(survivors, node)
		}
	}
	if int64(len(survivors)) != coerceInt64(operation.Payload["target_size"]) || len(survivors) == 0 {
		return nil, errors.New("node removal survivor set does not match target size")
	}
	return survivors, nil
}

func (r *kubernetesClusterStepRunner) deleteNodeResource(ctx context.Context, nodeName string) error {
	return r.deleteNodeResourceWithFence(ctx, nodeName, nil)
}

func (r *kubernetesClusterStepRunner) deleteNodeResourceWithFence(ctx context.Context, nodeName string, fence *clusterRemovalFence) error {
	if !clusterControllerNodeRegex.MatchString(nodeName) {
		return errors.New("invalid Kubernetes member node name")
	}
	path := "/api/v1/nodes/" + nodeName
	var node map[string]any
	if err := r.kube.getJSON(ctx, path, &node); err != nil {
		if strings.Contains(err.Error(), "returned HTTP 404") {
			return nil
		}
		return err
	}
	uid := cleanText(nestedMap(node, "metadata")["uid"])
	if uid == "" || len(uid) > 128 {
		return errors.New("Kubernetes member node UID is unavailable")
	}
	preconditions := map[string]any{"uid": uid}
	if fence != nil {
		if err := validateRemovalNodeIdentity(node, *fence); err != nil {
			return err
		}
		version := cleanText(nestedMap(node, "metadata")["resourceVersion"])
		if version == "" {
			return errors.New("Kubernetes member resource version is unavailable")
		}
		preconditions["resourceVersion"] = version
	}
	deleteOptions := map[string]any{"apiVersion": "v1", "kind": "DeleteOptions", "propagationPolicy": "Foreground", "preconditions": preconditions}
	var output map[string]any
	return r.kube.doJSON(ctx, http.MethodDelete, path, deleteOptions, "application/json", &output, 30*time.Second)
}

func (r *kubernetesClusterStepRunner) verifyMemberRemoved(ctx context.Context, operation clusterControllerOperation, targetName string, nodes []clusterControllerNode) error {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		healthy, err := r.memberRemovalStateHealthy(ctx, operation, targetName, nodes)
		if err != nil {
			return err
		}
		if healthy {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("K3s membership did not converge after removing %s: %w", targetName, ctx.Err())
		case <-ticker.C:
		}
	}
	if err := r.retireMemberWorkloads(ctx, targetName); err != nil {
		return err
	}
	// A Pod waiting on hostname affinity has no spec.nodeName yet. Do
	// not release the hostname while it could still land on a replacement.
	if err := r.waitRemovedWorkloadExit(ctx, targetName, "labelSelector="+url.QueryEscape(removedWorkloadSelector(targetName))); err != nil {
		return err
	}
	if err := r.waitOperationSoak(ctx, "member_removal"); err != nil {
		return err
	}
	healthy, err := r.memberRemovalStateHealthy(ctx, operation, targetName, nodes)
	if err != nil {
		return err
	}
	if !healthy {
		return errors.New("K3s membership lost voter health during removal soak")
	}
	return nil
}

func (r *kubernetesClusterStepRunner) memberRemovalStateHealthy(ctx context.Context, operation clusterControllerOperation, targetName string, nodes []clusterControllerNode) (bool, error) {
	removedIDs := map[string]bool{}
	for _, rawID := range anySlice(operation.Payload["removal_node_ids"]) {
		removedIDs[cleanText(rawID)] = true
	}
	for _, node := range nodes {
		if _, fenced := operation.Payload[poweredOffRepairKey]; fenced && node.Name == targetName {
			if err := r.checkPoweredOffRepairNode(ctx, operation, node, false); err != nil {
				if errors.Is(err, errOriginalRepairNodeStillPresent) {
					return false, nil
				}
				return false, err
			}
			continue
		}
		var payload map[string]any
		err := r.kube.getJSON(ctx, "/api/v1/nodes/"+node.Name, &payload)
		missing := err != nil && strings.Contains(err.Error(), "returned HTTP 404")
		if node.Name == targetName {
			if missing {
				continue
			}
			if err != nil {
				return false, err
			}
			return false, nil
		}
		if missing && removedIDs[node.ID] {
			continue
		}
		if err != nil {
			return false, err
		}
		if !nodeConditionTrue(payload, "Ready") || !nodeConditionTrue(payload, "EtcdIsVoter") {
			return false, nil
		}
	}
	return true, nil
}

func (r *kubernetesClusterStepRunner) drainFencedWorkloads(ctx context.Context, node string) error {
	if err := r.retireMemberWorkloads(ctx, node); err != nil {
		return err
	}
	return r.waitRemovedWorkloadExit(ctx, node, "fieldSelector="+url.QueryEscape("spec.nodeName="+node)+"&labelSelector="+url.QueryEscape("borealis.io/node-workload=true"))
}

func (r *kubernetesClusterStepRunner) waitRemovedWorkloadExit(ctx context.Context, node, query string) error {
	path := fmt.Sprintf("/api/v1/namespaces/%s/pods?%s", r.namespace, query)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		var pods struct {
			Items    []map[string]any `json:"items"`
			Metadata struct {
				Continue string `json:"continue"`
			} `json:"metadata"`
		}
		if err := r.kube.getJSON(ctx, path, &pods); err != nil {
			return fmt.Errorf("verify workload exit on %s: %w", node, err)
		}
		if pods.Items == nil || pods.Metadata.Continue != "" {
			return fmt.Errorf("incomplete workload observation for %s", node)
		}
		pending := 0
		for _, pod := range pods.Items {
			if !textInSet(cleanText(nestedMap(pod, "status")["phase"]), "Succeeded", "Failed") {
				pending++
			}
		}
		if pending == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for %d node workloads to exit for removed Engine %s: %w", pending, node, ctx.Err())
		case <-ticker.C:
		}
	}
}

func removedWorkloadSelector(node string) string {
	return "borealis.io/engine-node=" + node + ",borealis.io/node-workload=true"
}

// Retire the complete installed set, including application roles normally
// withdrawn by a local drain. A powered-off member cannot run that drain.
// Reuse the admission role list and fence each scale to the object observed.
func (r *kubernetesClusterStepRunner) retireMemberWorkloads(ctx context.Context, nodeName string) error {
	if r.namespace != "borealis" || !clusterControllerNodeRegex.MatchString(nodeName) {
		return errClusterConflict
	}
	var list struct {
		APIVersion, Kind string
		Metadata         struct {
			Continue           string
			RemainingItemCount int
		}
		Items []struct {
			Metadata struct {
				Name, Namespace, UID, ResourceVersion string
				Labels                                map[string]string
				DeletionTimestamp                     *string
			}
			Spec struct {
				Replicas *int
				Template struct {
					Metadata struct{ Labels map[string]string }
				}
			}
		}
	}
	path := strings.TrimSuffix(clusterSSHApplicationDeploymentPrefix, "/") + "?labelSelector=" + url.QueryEscape(removedWorkloadSelector(nodeName))
	if err := r.kube.getJSON(ctx, path, &list); err != nil {
		return fmt.Errorf("read removed Engine workloads on %s: %w", nodeName, err)
	}
	if list.APIVersion != "apps/v1" || list.Kind != "DeploymentList" || list.Metadata.Continue != "" || list.Metadata.RemainingItemCount != 0 || len(list.Items) != len(clusterSSHApplicationDeployments) {
		return fmt.Errorf("incomplete workload inventory on removed Engine %s", nodeName)
	}
	expected := make(map[string]string, len(list.Items))
	for _, app := range clusterSSHApplicationDeployments {
		expected[nodeWorkloadDeploymentName(app, nodeName)] = app
	}
	for _, item := range list.Items {
		m := item.Metadata
		app, ok := expected[m.Name]
		if !ok || m.Namespace != r.namespace || !clusterUUIDRE.MatchString(m.UID) || m.ResourceVersion == "" || m.DeletionTimestamp != nil || item.Spec.Replicas == nil || *item.Spec.Replicas < 0 {
			return fmt.Errorf("ambiguous Deployment identity on removed Engine %s", nodeName)
		}
		for _, labels := range []map[string]string{m.Labels, item.Spec.Template.Metadata.Labels} {
			if labels["borealis.io/engine-node"] != nodeName || labels["borealis.io/node-workload"] != "true" || labels["app.kubernetes.io/name"] != app || labels["app.kubernetes.io/part-of"] != "borealis" || labels["borealis.io/update-candidate"] != "false" {
				return fmt.Errorf("unexpected workload owner for %s", m.Name)
			}
		}
		delete(expected, m.Name)
	}
	for _, item := range list.Items {
		if *item.Spec.Replicas == 0 {
			continue
		}
		m := item.Metadata
		patch := map[string]any{"metadata": map[string]string{"uid": m.UID, "resourceVersion": m.ResourceVersion}, "spec": map[string]int{"replicas": 0}}
		if err := r.kube.doJSON(ctx, http.MethodPatch, clusterSSHApplicationDeploymentPrefix+m.Name, patch, "application/merge-patch+json", nil, 30*time.Second); err != nil {
			return fmt.Errorf("retire %s on removed Engine %s: %w", m.Name, nodeName, err)
		}
	}
	return nil
}

func nodeConditionTrue(node map[string]any, conditionType string) bool {
	return resourceConditionTrue(node, conditionType)
}

func resourceConditionTrue(resource map[string]any, conditionType string) bool {
	for _, raw := range anySlice(nestedMap(resource, "status")["conditions"]) {
		condition, _ := raw.(map[string]any)
		if cleanText(condition["type"]) == conditionType {
			return cleanText(condition["status"]) == "True"
		}
	}
	return false
}

func (r *kubernetesClusterStepRunner) minimumReadySoak(ctx context.Context, nodeName string) error {
	check := func(ctx context.Context) error { return r.verifyReadyEndpointsForNode(ctx, nodeName) }
	return waitClusterOperationSoak(ctx, "ready:"+nodeName, r.soak, time.Now, nil, nil, check)
}

func (r *kubernetesClusterStepRunner) verifyReadyEndpoints(ctx context.Context) error {
	return r.verifyReadyEndpointsForNode(ctx, "")
}

func (r *kubernetesClusterStepRunner) verifyReadyEndpointsForNode(ctx context.Context, nodeName string) error {
	var payload map[string]any
	path := fmt.Sprintf("/apis/discovery.k8s.io/v1/namespaces/%s/endpointslices?labelSelector=app.kubernetes.io%%2Fpart-of%%3Dborealis", r.namespace)
	if err := r.kube.getJSON(ctx, path, &payload); err != nil {
		return err
	}
	ready := 0
	for _, item := range anySlice(payload["items"]) {
		slice, _ := item.(map[string]any)
		for _, endpointRaw := range anySlice(slice["endpoints"]) {
			endpoint, _ := endpointRaw.(map[string]any)
			conditions := mapStringAny(endpoint["conditions"])
			if nodeName != "" {
				// A returning member needs affirmative readiness from a serving endpoint.
				if cleanText(endpoint["nodeName"]) != nodeName || conditions["ready"] != true ||
					(conditions["terminating"] != nil && conditions["terminating"] != false) ||
					(conditions["serving"] != nil && conditions["serving"] != true) {
					continue
				}
			}
			if conditions["ready"] != false {
				ready++
			}
		}
	}
	if ready == 0 {
		if nodeName != "" {
			return fmt.Errorf("node %s has no ready Borealis endpoints", nodeName)
		}
		return errors.New("cluster has no ready Borealis endpoints")
	}
	return nil
}

func (r *kubernetesClusterStepRunner) submitCNPGBackup(ctx context.Context, operation clusterControllerOperation, annotation string) (string, error) {
	name := clusterActionJobName(operation.ID, fmt.Sprintf("attempt:%d:snapshot", operation.Attempt))
	path := fmt.Sprintf("/apis/postgresql.cnpg.io/v1/namespaces/%s/backups", r.namespace)
	manifest := map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1", "kind": "Backup",
		"metadata": map[string]any{"name": name, "namespace": r.namespace, "labels": map[string]string{"borealis.io/operation-id": operation.ID}},
		"spec":     map[string]any{"method": "volumeSnapshot", "cluster": map[string]any{"name": "borealis-postgres"}},
	}
	if annotation != "" {
		manifest["metadata"].(map[string]any)["annotations"] = map[string]string{pairSnapshotAnnotation: annotation}
	}
	var created map[string]any
	err := r.kube.doJSON(ctx, http.MethodPost, path, manifest, "application/json", &created, 30*time.Second)
	return cleanText(nestedMap(created, "metadata")["uid"]), err
}

func (r *kubernetesClusterStepRunner) createCNPGBackup(ctx context.Context, operation clusterControllerOperation) error {
	name := clusterActionJobName(operation.ID, fmt.Sprintf("attempt:%d:snapshot", operation.Attempt))
	path := fmt.Sprintf("/apis/postgresql.cnpg.io/v1/namespaces/%s/backups", r.namespace)
	// A conflict or lost reply must be reconciled by exact operation ownership.
	// Never merge an earlier response into a later incomplete observation.
	boundUID, createErr := r.submitCNPGBackup(ctx, operation, "")
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		output, err := r.backingObject(ctx, path+"/"+name)
		if err != nil {
			return errors.Join(err, maintenanceRestoreReportedError(createErr))
		}
		createErr = nil
		meta := nestedMap(output, "metadata")
		uid := cleanText(meta["uid"])
		if !clusterUUIDRE.MatchString(uid) || (boundUID != "" && boundUID != uid) || meta["deletionTimestamp"] != nil ||
			meta["name"] != name || nestedMap(meta, "labels")["borealis.io/operation-id"] != operation.ID {
			return errors.New("pre-change PostgreSQL backup owner or identity differs")
		}
		boundUID = uid
		phase := strings.ToLower(cleanText(nestedMap(output, "status")["phase"]))
		switch phase {
		case "completed":
			receipt, err := r.proveRecoveryPoint(ctx, operation, output, nil, nil, nil)
			if err == nil && operation.Payload != nil && operation.CurrentStep == "pre_change_snapshot" {
				operation.Payload[snapshotReceiptKey] = receipt
			}
			return err
		case "failed":
			return errors.New("pre-change CloudNativePG backup failed")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (r *kubernetesClusterStepRunner) pruneDailyCNPGBackups(ctx context.Context, retain int) error {
	if retain < 1 {
		return errors.New("snapshot retention must be positive")
	}
	path := fmt.Sprintf("/apis/postgresql.cnpg.io/v1/namespaces/%s/backups", r.namespace)
	var payload map[string]any
	if err := r.kube.getJSON(ctx, path, &payload); err != nil {
		// Standalone mode has no CNPG CRD. Nothing to retain yet.
		if strings.Contains(err.Error(), "HTTP 404") {
			return nil
		}
		return err
	}
	type retainedBackup struct {
		name      string
		createdAt string
	}
	backups := make([]retainedBackup, 0)
	for _, raw := range anySlice(payload["items"]) {
		item, _ := raw.(map[string]any)
		metadata := nestedMap(item, "metadata")
		isDaily := false
		for _, ownerRaw := range anySlice(metadata["ownerReferences"]) {
			owner, _ := ownerRaw.(map[string]any)
			if cleanText(owner["kind"]) == "ScheduledBackup" && cleanText(owner["name"]) == "borealis-postgres-daily" {
				isDaily = true
				break
			}
		}
		if !isDaily || strings.ToLower(cleanText(nestedMap(item, "status")["phase"])) != "completed" {
			continue
		}
		name := cleanText(metadata["name"])
		if name != "" {
			backups = append(backups, retainedBackup{name: name, createdAt: cleanText(metadata["creationTimestamp"])})
		}
	}
	sort.Slice(backups, func(i, j int) bool { return backups[i].createdAt > backups[j].createdAt })
	if len(backups) <= retain {
		return nil
	}
	for _, backup := range backups[retain:] {
		var deleted map[string]any
		if err := r.kube.doJSON(ctx, http.MethodDelete, path+"/"+backup.name, map[string]any{"propagationPolicy": "Foreground"}, "application/json", &deleted, 30*time.Second); err != nil {
			return err
		}
	}
	return nil
}

func (r *kubernetesClusterStepRunner) recordClusterIntent(ctx context.Context, operation clusterControllerOperation, step clusterControllerStep) error {
	operation.CurrentStep = step.Name
	if operation.State == "" {
		operation.State = "running"
	}
	return r.reconcileOperationResource(ctx, clusterControllerOperationResource{Operation: operation}, time.Now().UTC().Unix())
}

// The patched, same-UID controller Pod still acquires its usual lease. Run
// only the reserved operation and keep the original serving deployment intact.
func (c *clusterController) runReservedPair(ctx context.Context) error {
	op, ok, err := c.claimOperation(ctx)
	if err != nil || !ok {
		return err
	}
	runner, ok := c.runner.(*kubernetesClusterStepRunner)
	if !ok || runner.kube == nil {
		return errClusterUnavailable
	}
	switch op.CurrentStep {
	case clusterSSHPreparationOperationStep:
		return c.runSSHPreparationParent(ctx, op, runner.kube.getJSON)
	case clusterActivateMemberBoot:
		return c.activateAdmittedMemberBoot(ctx, op)
	case "apply_membership", "verify_quorum":
		return c.runSSHPreparedAdmissionParent(ctx, op)
	default:
		return errClusterConflict
	}
}
