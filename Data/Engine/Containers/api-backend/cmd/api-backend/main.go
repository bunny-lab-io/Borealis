package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var version = "dev"

type gatewayConfig struct {
	// Private native composition only. Never populated from process arguments,
	// environment, API input or an inferred topology.
	protected        *expansionWriter
	bootstrap        *privateControllerPlan
	initialWireGuard initialWireGuardBinding
	ListenHost       string
	ListenPort       string
	DatabaseURL      string
	DBSSLMode        string
	DBConnectTimeout time.Duration
	DBMaxOpenConns   int
	DBMaxIdleConns   int
	EngineSecretPath string
	AuthTimeout      time.Duration
	AuthTokenTTL     time.Duration
	ShutdownTimeout  time.Duration
}

func runAPICommand() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)

	cfg, err := loadConfig()
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}

	// A private binary without the trusted host composition has no
	// fallback to the public startup or credential creation paths.
	rootCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	if protectedBuild {
		if err := runPrivateProcess(rootCtx, cfg); err != nil && rootCtx.Err() == nil {
			log.Fatal(errBootstrapPassive)
		}
		return
	}

	if clusterbootstrap.IsPairExecutor() {
		if len(os.Args) == 2 && os.Args[1] == "pair-recovery-check" {
			ctx, cancel := context.WithTimeout(rootCtx, 10*time.Second)
			defer cancel()
			if err := checkPairRecoveryDeployment(ctx, cfg, os.Stdout); err != nil {
				log.Fatalf("stopped pair proof rejected: %v", err)
			}
			return
		}
		if len(os.Args) == 2 && os.Args[1] == "pair-recovery-worker" {
			if err := runPairRecoveryWorker(rootCtx, cfg, os.Stdin); err != nil {
				log.Fatalf("pair recovery worker: %v", err)
			}
			return
		}
		if !clusterControllerMode() {
			log.Fatal("pair executor requires recovery worker or original controller mode")
		}
	}

	if apiHealthcheckMode() {
		if err := runGoAPIHealthcheck(rootCtx, cfg); err != nil {
			log.Printf("Go api-backend healthcheck failed: %v", err)
			os.Exit(1)
		}
		return
	}

	if apiDBHealthcheckMode() {
		if err := holdProcessIdentityConsumer(cfg); err != nil {
			log.Fatalf("identity consumer startup blocked: %v", err)
		}
		if err := runGoAPIDBHealthcheck(rootCtx, cfg); err != nil {
			log.Printf("Go api-backend DB healthcheck failed: %v", err)
			os.Exit(1)
		}
		return
	}

	if schedulerHealthcheckMode() {
		if err := runGoJobSchedulerHealthcheck(rootCtx, cfg); err != nil {
			log.Printf("Go job-scheduler healthcheck failed: %v", err)
			os.Exit(1)
		}
		return
	}

	if borealisOperatorClientHealthcheckMode() {
		if err := runBorealisOperatorClientHealthcheck(rootCtx, cfg); err != nil {
			log.Printf("borealis-operator client healthcheck failed: %v", err)
			os.Exit(1)
		}
		return
	}

	if clusterControllerMode() {
		if err := runClusterController(rootCtx, cfg); err != nil {
			log.Fatalf("borealis-cluster-controller exited: %v", err)
		}
		return
	}

	if retiredSiteWorkerOrchestratorMode() {
		log.Fatalf("site-worker-orchestrator runtime mode is retired; use borealis-operator managed K3s site-worker lifecycle")
		return
	}

	if borealisOperatorMode() {
		if err := runBorealisOperator(rootCtx, cfg); err != nil {
			log.Fatalf("borealis-operator exited: %v", err)
		}
		return
	}

	// Both API and scheduler can retain session/signing keys. Acquire before
	// their first key read; controller/operator and HTTP-only probes do not.
	if err := holdProcessIdentityConsumer(cfg); err != nil {
		log.Fatalf("identity consumer startup blocked: %v", err)
	}
	if schedulerManagerMode() {
		if err := runGoJobSchedulerManager(rootCtx, cfg); err != nil {
			log.Fatalf("Go job-scheduler manager exited: %v", err)
		}
		return
	}

	serveApplication(rootCtx, cfg)
}

func serveApplication(rootCtx context.Context, cfg gatewayConfig) {
	serveApplicationAfterSetup(rootCtx, cfg, nil)
}

func serveApplicationAfterSetup(rootCtx context.Context, cfg gatewayConfig, setup *goAegisService) {
	auth, closeAuth, err := newAuthService(cfg)
	if err != nil {
		log.Fatalf("failed to initialise Go auth service: %v", err)
	}
	defer closeAuth()
	if cfg.protected != nil {
		a, _ := auth.aegis.(*goAegisService)
		defer observeAPIKey(cfg, a)()
	}
	if setup != nil && resumeSetupKey(rootCtx, auth, setup) != nil {
		log.Fatal(errBootstrapPassive)
	}
	aegisClusterServer, aegisClusterExited, err := startAegisClusterKeyServer(auth)
	if err != nil {
		log.Fatalf("failed to initialise Aegis cluster key listener: %v", err)
	}
	startAegisClusterKeyFanoutLoop(rootCtx, auth)

	fallback := http.NotFoundHandler()
	operatorRealtime := newOperatorRealtimeHub()
	vpnRuntime := newVPNTunnelService(auth)
	vncRuntime := newVNCRuntime(auth, vpnRuntime)
	rdpRuntime := newRDPRuntime(auth, vpnRuntime)
	mux := http.NewServeMux()
	mux.HandleFunc("/health", healthHandler(cfg))
	registerAPIProbes(mux, auth)
	mux.HandleFunc("/api/system/go-backend/status", statusHandler(cfg))
	registerRealtimeRoutes(mux, auth, operatorRealtime)
	registerAuthRoutes(mux, auth, fallback)
	registerAegisRoutes(mux, auth)
	registerBackupRoutes(mux, auth)
	if err := registerAgentTokenRoutes(mux, auth, operatorRealtime, cfg.EngineSecretPath); err != nil {
		log.Fatalf("failed to initialise Agent token routes: %v", err)
	}
	if err := registerAgentVPNRuntimeRoutes(mux, auth, vpnRuntime, vncRuntime); err != nil {
		log.Fatalf("failed to initialise Agent VPN/VNC runtime routes: %v", err)
	}
	if err := registerRemoteShellRoutes(mux, auth, nil, vpnRuntime); err != nil {
		log.Fatalf("failed to initialise remote shell routes: %v", err)
	}
	registerTunnelRoutes(mux, auth, vpnRuntime)
	registerServerTimeRoutes(mux, auth)
	registerServerOverviewRoutes(mux, auth, operatorRealtime, fallback)
	registerServerClusterRoutes(mux, auth)
	registerBorealisOperatorRoutes(mux, auth)
	registerServerSettingsRoutes(mux, auth, fallback)
	registerServerWorkerRoutes(mux, auth, fallback)
	registerServerActionRoutes(mux, auth, fallback)
	registerServerWireGuardRoutes(mux, auth)
	registerServerLogRoutes(mux, auth, fallback)
	registerMetadataRoutes(mux, auth)
	registerDeviceRoutes(mux, auth, devicePurgeRuntime{vpn: vpnRuntime, vnc: vncRuntime}, operatorRealtime)
	registerSoftwareRoutes(mux, auth, fallback)
	registerPatchRoutes(mux, auth, fallback)
	registerAgentMaintenanceRoutes(mux, auth)
	registerProcessRoutes(mux, auth, fallback)
	registerRemoteFileRoutes(mux, auth, fallback)
	registerRemoteRegistryRoutes(mux, auth, fallback)
	registerVNCRoutes(mux, auth, vpnRuntime, vncRuntime, rdpRuntime)
	registerDeviceViewRoutes(mux, auth)
	registerDeviceFilterRoutes(mux, auth)
	registerDeviceSearchRoutes(mux, auth)
	registerSiteRoutes(mux, auth)
	registerUserRoutes(mux, auth, fallback)
	registerUserSiteAssignmentRoutes(mux, auth, fallback)
	registerDirectoryRoutes(mux, auth, fallback)
	registerCredentialRoutes(mux, auth, fallback)
	registerAssemblyRoutes(mux, auth, fallback)
	registerQuickRunRoutes(mux, auth, operatorRealtime)
	registerAdminDeviceRoutes(mux, auth)
	registerWorkflowRoutes(mux, auth, fallback)
	registerWatchdogRoutes(mux, auth, fallback, operatorRealtime)
	registerScheduledJobRoutes(mux, auth, fallback)
	registerNotificationRoutes(mux, auth, operatorRealtime)
	registerInternalSchedulerRoutes(mux, auth, vpnRuntime, fallback)
	registerActivityRoutes(mux, auth)
	mux.Handle("/", fallback)
	stopSSHInspections := func() {}
	stopSSHIdentityRecovery := func() {}
	stopExistingIdentityInspection := func() {}
	stopExistingIdentityRecovery := func() {}
	if apiBackgroundLoopsEnabled() {
		if err := vpnRuntime.startClusterPeerReconciler(rootCtx, cfg); err != nil {
			log.Fatal("cluster WireGuard peer database configuration is unavailable")
		}
	}
	// Background administrative jobs need their own operation receipts.
	// Never run them solely because the API won an ordinary transaction.
	if apiBackgroundLoopsEnabled() && cfg.protected == nil {
		startGoWatchdogRuntime(rootCtx, auth, operatorRealtime)
		startServerLogRetentionRuntime(rootCtx)
		stopSSHInspections = startClusterSSHInspectionRuntime(rootCtx, auth)
		stopSSHIdentityRecovery = startClusterSSHIdentityRecoveryRuntime(rootCtx, auth)
		stopExistingIdentityInspection = startClusterExistingIdentityInspectionRuntime(rootCtx, auth)
		stopExistingIdentityRecovery = startClusterExistingIdentityRecoveryRuntime(rootCtx, auth)
	} else {
		log.Printf("Go api-backend administrative background loops disabled")
	}

	server := &http.Server{
		Addr:              net.JoinHostPort(cfg.ListenHost, cfg.ListenPort),
		Handler:           withRequestHeaders(withPublicInputValidation(runtimeAdmission(cfg, auth, mux))),
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       2 * time.Minute,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}

	serverExited := make(chan error, 1)
	go func() {
		log.Printf("Go api-backend listening on http://%s", server.Addr)
		err := server.ListenAndServe()
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serverExited <- err
	}()

	exitCode := 0
	serverAlreadyExited := false
	aegisClusterAlreadyExited := false
	select {
	case <-rootCtx.Done():
		apiDraining.Store(true)
		log.Printf("shutdown requested")
	case err := <-serverExited:
		serverAlreadyExited = true
		if err != nil {
			log.Printf("Go api-backend gateway exited: %v", err)
			exitCode = 1
		}
	case err := <-aegisClusterExited:
		aegisClusterAlreadyExited = true
		if err != nil {
			log.Printf("Aegis cluster key listener exited: %v", err)
			exitCode = 1
		}
	}

	// Cancel and join SSH work before Aegis listeners or database pool close.
	stopExistingIdentityRecovery()
	stopExistingIdentityInspection()
	stopSSHIdentityRecovery()
	stopSSHInspections()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("gateway shutdown error: %v", err)
		_ = server.Close()
	}
	if aegisClusterServer != nil {
		if err := aegisClusterServer.Shutdown(shutdownCtx); err != nil {
			log.Printf("Aegis cluster key listener shutdown error: %v", err)
			_ = aegisClusterServer.Close()
		}
	}
	if !serverAlreadyExited {
		select {
		case err := <-serverExited:
			if err != nil {
				log.Printf("Go api-backend gateway exited during shutdown: %v", err)
				exitCode = 1
			}
		default:
		}
	}
	if aegisClusterServer != nil && !aegisClusterAlreadyExited {
		select {
		case err := <-aegisClusterExited:
			if err != nil {
				log.Printf("Aegis cluster key listener exited during shutdown: %v", err)
				exitCode = 1
			}
		default:
		}
	}

	if exitCode != 0 {
		os.Exit(exitCode)
	}
}

func schedulerManagerMode() bool {
	if explicitHealthcheckArgMode() {
		return false
	}
	role := processRoleValue()
	if role != "" {
		return textInSet(role, "job-scheduler", "scheduler-manager")
	}
	return processArgMatches("job-scheduler", "scheduler-manager")
}

func apiHealthcheckMode() bool {
	if processArgMatches("api-healthcheck", "api-backend-healthcheck") {
		return true
	}
	return processRoleMatches("api-healthcheck", "api-backend-healthcheck")
}

func apiDBHealthcheckMode() bool {
	if processArgMatches("api-db-healthcheck", "api-backend-db-healthcheck", "api-shadow-db-healthcheck") {
		return true
	}
	return processRoleMatches("api-db-healthcheck", "api-backend-db-healthcheck", "api-shadow-db-healthcheck")
}

func schedulerHealthcheckMode() bool {
	if processArgMatches("job-scheduler-healthcheck", "scheduler-healthcheck") {
		return true
	}
	return processRoleMatches("job-scheduler-healthcheck", "scheduler-healthcheck")
}

func processRoleMatches(allowed ...string) bool {
	role := processRoleValue()
	if role == "" {
		return false
	}
	return textInSet(role, allowed...)
}

func processRoleValue() string {
	return strings.ToLower(strings.TrimSpace(os.Getenv("BOREALIS_PROCESS_ROLE")))
}

func processArgMatches(allowed ...string) bool {
	for _, arg := range os.Args[1:] {
		normalized := strings.ToLower(strings.TrimSpace(arg))
		if textInSet(normalized, allowed...) {
			return true
		}
	}
	return false
}

func explicitHealthcheckArgMode() bool {
	return processArgMatches(
		"api-healthcheck",
		"api-backend-healthcheck",
		"api-db-healthcheck",
		"api-backend-db-healthcheck",
		"api-shadow-db-healthcheck",
		"job-scheduler-healthcheck",
		"scheduler-healthcheck",
		"site-worker-orchestrator-healthcheck",
		"worker-orchestrator-healthcheck",
		"borealis-operator-healthcheck",
		"operator-healthcheck",
	)
}

func retiredSiteWorkerOrchestratorMode() bool {
	if processArgMatches("site-worker-orchestrator", "worker-orchestrator", "site-worker-orchestrator-healthcheck", "worker-orchestrator-healthcheck") {
		return true
	}
	return processRoleMatches("site-worker-orchestrator", "worker-orchestrator", "site-worker-orchestrator-healthcheck", "worker-orchestrator-healthcheck")
}

func textInSet(value string, allowed ...string) bool {
	for _, item := range allowed {
		if value == item {
			return true
		}
	}
	return false
}

func runGoAPIHealthcheck(ctx context.Context, cfg gatewayConfig) error {
	host := envDefault("BOREALIS_API_HEALTH_HOST", cfg.ListenHost)
	port := envDefault("BOREALIS_API_HEALTH_PORT", cfg.ListenPort)
	host = strings.TrimSpace(host)
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	port = strings.TrimSpace(port)
	if port == "" {
		port = "5000"
	}
	checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	url := "http://" + net.JoinHostPort(host, port) + "/health"
	req, err := http.NewRequestWithContext(checkCtx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("API healthcheck returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func runGoAPIDBHealthcheck(ctx context.Context, cfg gatewayConfig) error {
	auth, closeAuth, err := newAuthService(cfg)
	if err != nil {
		return err
	}
	defer closeAuth()

	checkTimeout := cfg.DBConnectTimeout + 15*time.Second
	if checkTimeout < 15*time.Second {
		checkTimeout = 15 * time.Second
	}
	checkCtx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()

	state, err := currentBootstrapState(checkCtx, auth)
	if err != nil {
		return fmt.Errorf("bootstrap state query failed: %w", err)
	}
	phase := strings.TrimSpace(fmt.Sprint(state["phase"]))
	if phase == "" {
		return errors.New("bootstrap phase empty")
	}
	log.Printf(
		"Go api-backend DB healthcheck passed: phase=%s configured=%v locked=%v user_count=%v admin_count=%v ready_admin_count=%v",
		phase,
		state["configured"],
		state["locked"],
		state["user_count"],
		state["admin_count"],
		state["ready_admin_count"],
	)
	return nil
}

func loadConfig() (gatewayConfig, error) {
	return gatewayConfig{
		ListenHost:       envDefault("BOREALIS_GO_API_HOST", "127.0.0.1"),
		ListenPort:       envDefault("BOREALIS_GO_API_PORT", "5000"),
		DatabaseURL:      envDefault("BOREALIS_DATABASE_URL", ""),
		DBSSLMode:        envDefault("BOREALIS_DB_SSLMODE", "prefer"),
		DBConnectTimeout: envDurationSeconds("BOREALIS_DB_CONNECT_TIMEOUT", 15*time.Second),
		DBMaxOpenConns:   envInt("BOREALIS_GO_API_DB_MAX_OPEN_CONNS", 8, 1, 100),
		DBMaxIdleConns:   envInt("BOREALIS_GO_API_DB_MAX_IDLE_CONNS", 4, 0, 100),
		EngineSecretPath: envDefault("BOREALIS_ENGINE_SECRET_PATH", "/opt/Borealis/Engine/Services/api-backend/secrets/engine_secret.txt"),
		AuthTimeout:      envDurationSeconds("BOREALIS_GO_API_AUTH_TIMEOUT_SECONDS", 3*time.Second),
		AuthTokenTTL:     envDurationSeconds("BOREALIS_TOKEN_TTL_SECONDS", 30*24*time.Hour),
		ShutdownTimeout:  envDurationSeconds("BOREALIS_GO_API_SHUTDOWN_TIMEOUT_SECONDS", 20*time.Second),
	}, nil
}

func apiBackgroundLoopsEnabled() bool {
	value := strings.ToLower(strings.TrimSpace(os.Getenv("BOREALIS_API_BACKGROUND_LOOPS")))
	switch value {
	case "", "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

func envDefault(name, fallback string) string {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	return value
}

func envDurationSeconds(name string, fallback time.Duration) time.Duration {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	seconds, err := strconv.ParseFloat(value, 64)
	if err != nil || seconds <= 0 {
		return fallback
	}
	return time.Duration(seconds * float64(time.Second))
}

func envInt(name string, fallback, minimum, maximum int) int {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return fallback
	}
	if parsed < minimum {
		return minimum
	}
	if maximum > 0 && parsed > maximum {
		return maximum
	}
	return parsed
}

func setEnv(base []string, key, value string) []string {
	prefix := key + "="
	result := make([]string, 0, len(base)+1)
	replaced := false
	for _, item := range base {
		if strings.HasPrefix(item, prefix) {
			result = append(result, prefix+value)
			replaced = true
			continue
		}
		result = append(result, item)
	}
	if !replaced {
		result = append(result, prefix+value)
	}
	return result
}

func healthHandler(cfg gatewayConfig) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"status":  "healthy",
			"backend": "go",
			"version": version,
			"listen":  net.JoinHostPort(cfg.ListenHost, cfg.ListenPort),
		})
	}
}

func statusHandler(cfg gatewayConfig) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"status":  "running",
			"backend": "go",
			"version": version,
			"listen":  net.JoinHostPort(cfg.ListenHost, cfg.ListenPort),
		})
	}
}

func withRequestHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Borealis-Api-Backend", "go")
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, payload map[string]any) {
	// Removing a Pod from the Service does not retire Traefik's open socket.
	// Return the failure once and let the next request select a ready backend.
	if status == http.StatusBadGateway && strings.TrimSpace(os.Getenv("BOREALIS_CLUSTER_EDGE_VIP")) != "" {
		w.Header().Set("Connection", "close")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeMethodNotAllowed(w http.ResponseWriter, allowed string) {
	w.Header().Set("Allow", allowed)
	writeJSON(w, http.StatusMethodNotAllowed, map[string]any{
		"error": "method_not_allowed",
	})
}

func proxyFallbackOrMethodNotAllowed(w http.ResponseWriter, r *http.Request, fallback http.Handler, allowed string) {
	if fallback != nil {
		fallback.ServeHTTP(w, r)
		return
	}
	writeMethodNotAllowed(w, allowed)
}

func registerAPIProbes(mux *http.ServeMux, auth *authService) {
	mux.HandleFunc("/startup", apiStartupHandler())
	mux.HandleFunc("/live", apiLivenessHandler())
	mux.HandleFunc("/ready", apiReadinessHandler(auth))
}
