package agentruntime

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bunny-lab-io/borealis/go-agent/internal/auth"
	agentconfig "github.com/bunny-lab-io/borealis/go-agent/internal/config"
	"github.com/bunny-lab-io/borealis/go-agent/internal/localui"
	"github.com/bunny-lab-io/borealis/go-agent/internal/roles/current_user"
	"github.com/bunny-lab-io/borealis/go-agent/internal/roles/device_audit"
	"github.com/bunny-lab-io/borealis/go-agent/internal/roles/file_management"
	patchmanagement "github.com/bunny-lab-io/borealis/go-agent/internal/roles/patch_management"
	"github.com/bunny-lab-io/borealis/go-agent/internal/roles/process_management"
	rdprole "github.com/bunny-lab-io/borealis/go-agent/internal/roles/rdp"
	"github.com/bunny-lab-io/borealis/go-agent/internal/roles/registry_management"
	"github.com/bunny-lab-io/borealis/go-agent/internal/roles/remote_shell"
	"github.com/bunny-lab-io/borealis/go-agent/internal/roles/service_management"
	"github.com/bunny-lab-io/borealis/go-agent/internal/roles/software_management"
	"github.com/bunny-lab-io/borealis/go-agent/internal/roles/system_context"
	vncrole "github.com/bunny-lab-io/borealis/go-agent/internal/roles/vnc"
	"github.com/bunny-lab-io/borealis/go-agent/internal/roles/wireguard_tunnel"
	"github.com/bunny-lab-io/borealis/go-agent/internal/transport"
)

type Options struct {
	ConfigPath         string
	ServerURL          string
	ServerIPFallback   string
	EnrollmentCode     string
	ServiceMode        string
	TrustedEngineCAPEM string
	TrustedEngineCAB64 string
	BuildID            string
	Once               bool
	Verbose            bool
}

type Agent struct {
	options       Options
	configPath    string
	config        agentconfig.AgentConfig
	authClient    *auth.Client
	logger        *log.Logger
	hostname      string
	bootID        string
	dispatcher    *currentuser.Dispatcher
	audit         func(context.Context) deviceaudit.Snapshot
	files         *filemanagement.Manager
	patches       *patchmanagement.Manager
	processes     *processmanagement.Manager
	registry      *registrymanagement.Manager
	rdp           *rdprole.Manager
	remoteShell   *remoteshell.Manager
	services      *servicemanagement.Manager
	software      *softwaremanagement.Manager
	vnc           *vncrole.Manager
	wireguard     *wireguardtunnel.Manager
	supervisor    *RoleSupervisor
	uiMu          sync.RWMutex
	uiSnapshot    localui.StatusSnapshot
	auditMu       sync.Mutex
	auditCache    deviceaudit.Snapshot
	auditAt       time.Time
	auditReady    chan struct{}
	roleMu        sync.Mutex
	roleStates    map[string]string
	roleDetails   map[string]string
	socketMu      sync.RWMutex
	socketState   string
	socketStateAt int64
	workerRoute   *workerRouteLease
	updateMu      sync.Mutex
	workerMu      sync.Mutex
	workerOutbox  *workerOperationOutbox
}

type heartbeatResponse struct {
	WorkerAssignment  *workerAssignment `json:"worker_assignment"`
	MetadataFieldAcks []string          `json:"metadata_field_acks"`
}

func New(options Options, logger *log.Logger) (*Agent, error) {
	configPath := strings.TrimSpace(options.ConfigPath)
	if configPath == "" {
		resolved, err := agentconfig.PathFromBinary()
		if err != nil {
			return nil, err
		}
		configPath = resolved
	}
	cfg, err := agentconfig.LoadOrCreate(configPath)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(options.ServerURL) != "" {
		if err := agentconfig.ValidateServerURLForEnrollment(options.ServerURL); err != nil {
			return nil, err
		}
		cfg.ServerURL = agentconfig.NormalizeServerURL(options.ServerURL)
	}
	if strings.TrimSpace(options.ServerIPFallback) != "" {
		if err := agentconfig.ValidateServerIPFallback(options.ServerIPFallback); err != nil {
			return nil, err
		}
		cfg.ServerIPFallback = agentconfig.NormalizeServerIPFallback(options.ServerIPFallback)
	}
	if strings.TrimSpace(options.TrustedEngineCAB64) != "" {
		pemText, err := agentconfig.DecodeEngineCAB64(options.TrustedEngineCAB64)
		if err != nil {
			return nil, err
		}
		cfg.Trust.EngineCAPEM = pemText
	}
	if strings.TrimSpace(options.TrustedEngineCAPEM) != "" {
		cfg.Trust.EngineCAPEM = agentconfig.NormalizeEngineCAPEM(options.TrustedEngineCAPEM)
	}
	if strings.TrimSpace(options.EnrollmentCode) != "" {
		cfg.EnrollmentCode = strings.TrimSpace(options.EnrollmentCode)
		cfg.ResetAuthForEnrollment()
	}
	if err := agentconfig.Save(configPath, &cfg); err != nil {
		return nil, err
	}
	if logger == nil {
		logger = log.New(os.Stdout, "", log.LstdFlags)
	}
	hostname, _ := os.Hostname()
	authClient, err := auth.NewClient(configPath, &cfg, options.ServiceMode, auth.WithHostname(hostname))
	if err != nil {
		return nil, err
	}
	dispatcher := currentuser.NewDispatcher()
	auditor := deviceaudit.NewAuditor()
	fileManager := filemanagement.New(authClient, hostname)
	patchManager := patchmanagement.New(authClient, hostname, options.ServiceMode)
	processManager := processmanagement.New(hostname)
	registryManager := registrymanagement.New(hostname, options.ServiceMode)
	rdpManager := rdprole.New(authClient, configPath)
	remoteShellManager := remoteshell.New(hostname, options.ServiceMode, configPath)
	remoteShellManager.SetOperationBinder(nil)
	serviceManager := servicemanagement.New(authClient, hostname, options.ServiceMode)
	softwareManager := softwaremanagement.New(authClient, hostname, options.ServiceMode)
	vncManager := vncrole.New(authClient, hostname, options.ServiceMode, configPath)
	wireGuardManager := wireguardtunnel.New(authClient, hostname, options.ServiceMode, configPath)
	agent := &Agent{
		options:     options,
		configPath:  configPath,
		config:      cfg,
		authClient:  authClient,
		logger:      logger,
		hostname:    hostname,
		bootID:      fmt.Sprintf("%d", time.Now().Unix()),
		dispatcher:  dispatcher,
		audit:       auditor.Collect,
		files:       fileManager,
		patches:     patchManager,
		processes:   processManager,
		registry:    registryManager,
		rdp:         rdpManager,
		remoteShell: remoteShellManager,
		services:    serviceManager,
		software:    softwareManager,
		vnc:         vncManager,
		wireguard:   wireGuardManager,
		supervisor:  NewRoleSupervisor(nil),
		roleStates:  map[string]string{},
		roleDetails: map[string]string{},
	}
	agent.supervisor.logRecovery = agent.logRecovery
	agent.registerRoleRecoveryHandlers()
	if agent.wireguard != nil {
		agent.wireguard.SetStatusReporter(agent.postWireGuardStatus)
	}
	return agent, nil
}

func (a *Agent) registerRoleRecoveryHandlers() {
	if a == nil || a.supervisor == nil {
		return
	}
	if a.vnc != nil {
		a.supervisor.RegisterRecoveryHandler("system:vnc", func(snapshot RoleSnapshot) {
			a.logRecovery("role_supervisor", snapshot.RoleID, "recover", "start", "vnc_ensure", nil)
			a.vnc.RequestEnsure("role_supervisor_recovery")
		})
	}
	if a.rdp != nil {
		a.supervisor.RegisterRecoveryHandler("system:rdp", func(snapshot RoleSnapshot) {
			a.logRecovery("role_supervisor", snapshot.RoleID, "recover", "start", "rdp_ensure", nil)
			a.rdp.RequestEnsure("role_supervisor_recovery")
		})
	}
	if a.wireguard != nil {
		a.supervisor.RegisterRecoveryHandler("system:wireguard_tunnel", func(snapshot RoleSnapshot) {
			a.logRecovery("role_supervisor", snapshot.RoleID, "recover", "start", "wireguard_ensure", nil)
			a.wireguard.RequestEnsure("role_supervisor_recovery")
		})
	}
	if a.remoteShell != nil {
		a.supervisor.RegisterRecoveryHandler("system:remote_shell", func(snapshot RoleSnapshot) {
			a.logRecovery("role_supervisor", snapshot.RoleID, "recover", "start", "remote_shell_restart", nil)
			a.remoteShell.Restart(context.Background(), "role_supervisor_recovery")
		})
	}
}

func (a *Agent) Run(ctx context.Context) error {
	a.logger.Printf("agent starting service_mode=%s config=%s", auth.NormalizeServiceMode(a.options.ServiceMode), a.configPath)
	a.updateUIStatus("process_start", "starting", "Agent process starting.")
	a.startLivenessLoop(ctx.Done())
	if err := writeInstalledBuildID(a.configPath, a.options.BuildID); err != nil {
		a.logger.Printf("record installed build failed: %v", err)
	}
	if err := cleanupStartupTemp(a.configPath, a.logger); err != nil {
		a.logger.Printf("startup temp cleanup failed: %v", err)
	}
	a.startTrayBridgeIfSupported(ctx)
	if a.dispatcher != nil {
		a.dispatcher.Start(ctx, a.configPath)
	}
	if err := a.waitAuthenticated(ctx); err != nil {
		return err
	}
	if a.processes != nil {
		a.processes.Start(ctx)
	}
	if a.services != nil {
		a.services.Start(ctx)
	}
	if a.patches != nil {
		a.patches.Start(ctx)
	}
	if a.software != nil {
		a.software.Start(ctx)
	}
	if a.wireguard != nil {
		a.wireguard.Start(ctx)
	}
	if a.vnc != nil {
		a.vnc.Start(ctx)
		defer a.vnc.Stop(context.Background())
	}
	if a.rdp != nil {
		a.rdp.Start(ctx)
		defer a.rdp.Stop(context.Background())
	}
	if a.remoteShell != nil {
		a.remoteShell.Start(ctx)
		defer a.remoteShell.Stop(context.Background())
	}
	if err := a.postStatus(ctx, "status_channel_online", "healthy", "Status channel online."); err != nil {
		a.logger.Printf("status post failed: %v", err)
	}
	if err := a.postHeartbeat(ctx); err != nil {
		a.logger.Printf("heartbeat failed: %v", err)
	}
	if a.options.Once {
		return nil
	}
	go a.heartbeatLoop(ctx)
	return a.socketLoop(ctx)
}

func (a *Agent) waitAuthenticated(ctx context.Context) error {
	backoff := 5 * time.Second
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		a.updateUIStatus("authenticating", "recovering", "Engine authentication starting.")
		if err := a.authClient.EnsureAuthenticated(ctx); err != nil {
			a.logger.Printf("authentication failed; retrying: %v", err)
			a.logRecovery("runtime", "startup:auth", "authenticate", "retry", "auth_failed", err)
			a.updateUIStatus("authenticating", "recovering", err.Error())
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
			if backoff < time.Minute {
				backoff *= 2
				if backoff > time.Minute {
					backoff = time.Minute
				}
			}
			continue
		}
		a.updateUIStatus("authenticated", "healthy", "Engine authentication complete.")
		a.logRecovery("runtime", "startup:auth", "authenticate", "success", "authenticated", nil)
		return nil
	}
}

func (a *Agent) heartbeatLoop(ctx context.Context) {
	for {
		waitFor := heartbeatIntervalWithJitter(time.Now())
		timer := time.NewTimer(waitFor)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			if err := a.postHeartbeat(ctx); err != nil {
				a.logger.Printf("heartbeat failed: %v", err)
			}
		}
	}
}

func heartbeatIntervalWithJitter(now time.Time) time.Duration {
	base := 20 * time.Second
	jitter := time.Duration(now.UnixNano() % int64(5*time.Second))
	return base + jitter
}

const socketRegistrationAckTimeout = 15 * time.Second
const configTempCleanupMinAge = time.Hour

func (a *Agent) socketLoop(ctx context.Context) error {
	backoff := time.Second
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		wasConnected := false
		if err := a.connectSocket(ctx); err != nil {
			socketState, _ := a.currentSocketState()
			wasConnected = strings.EqualFold(strings.TrimSpace(socketState), "connected")
			a.recordSocketState("disconnected")
			a.logger.Printf("socket disconnected: %v", err)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := a.postStatus(ctx, "socket_disconnected", "degraded", err.Error()); err != nil {
				a.logger.Printf("status post failed: %v", err)
			}
			if wasConnected {
				backoff = time.Second
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		if !wasConnected && backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func (a *Agent) connectSocket(ctx context.Context) error {
	a.recordSocketState("connecting")
	if err := a.postStatus(ctx, "socket_connecting", "healthy", "Site-worker socket connecting."); err != nil {
		a.logger.Printf("status post failed: %v", err)
	}
	if err := a.authClient.RefreshRemoteOpsRoute(ctx); err != nil {
		return fmt.Errorf("refresh Site Worker assignment: %w", err)
	}
	route := a.authClient.Config().RemoteOps
	socketBaseURL := route.BaseURL
	if !auth.RemoteOpsRouteUsable(route) || (route.RequireWorkerRouteAck && (route.SiteID <= 0 || route.RouteGeneration <= 0 || route.RouteGeneration > 1<<53-1)) {
		return fmt.Errorf("site-worker remote ops route unavailable")
	}
	socketCtx := ctx
	if route.RequireWorkerRouteAck {
		var release func()
		socketCtx, release = a.watchWorkerRoute(ctx, workerAssignment{route.SiteID, route.WorkerGUID, route.RouteGeneration}, time.Now(), workerRouteLifetime)
		defer release()
	}
	a.logger.Printf("socket connecting route=%s", socketBaseURL)
	headers := a.authClient.AuthHeaders()
	socket := transport.NewClient(socketBaseURL, headers, transport.WithTLSConfig(a.authClient.TLSConfig()), transport.WithDialContext(a.authClient.DialContext()))
	socket.OnActivity(a.recordConnectedSocketActivity)
	operations := a.workerOperationConnection(socket)
	defer operations.close()
	role := systemcontext.New(operations, a.authClient, a.dispatcher)
	role.Hostname = a.hostname
	if a.software != nil {
		role.SoftwareRefresh = a.software
	}
	var routeVerified atomic.Bool
	routeVerified.Store(!route.RequireWorkerRouteAck)
	defer routeVerified.Store(false)
	if protectedWorkerMode {
		operations.currentRoute = func() bool {
			return route.RequireWorkerRouteAck && routeVerified.Load() && socketCtx.Err() == nil
		}
	}
	onWorkerEvent := func(event string, handler transport.Handler) {
		socket.On(event, func(ctx context.Context, packet any) (any, error) {
			if !routeVerified.Load() || socketCtx.Err() != nil {
				return nil, fmt.Errorf("worker_route_unverified")
			}
			return handler(ctx, packet)
		})
	}
	if route.RequireWorkerRouteAck {
		onWorkerEvent("recovery_reachability", a.recoveryReachability)
	}
	onWorkerEvent("quick_job_run", operations.scripts(ctx, role.HandleQuickJob, a.hostname))
	if a.files != nil {
		onWorkerEvent("file_management_request", operations.async("file_management_request", a.files.HandleRequestWithCompletion))
	}
	if a.processes != nil {
		onWorkerEvent("process_management_request", operations.synchronous("process_management_request", a.processes.HandleRequest, workerOperationSynchronousProcess))
	}
	if a.registry != nil {
		onWorkerEvent("registry_management_request", operations.synchronous("registry_management_request", a.registry.HandleRequest, workerOperationSynchronousRegistry))
	}
	if a.services != nil {
		onWorkerEvent("service_control_action", operations.async("service_control_action", a.services.HandleControlActionWithCompletion))
	}
	if a.patches != nil {
		onWorkerEvent("patch_inventory_refresh_request", operations.async("patch_inventory_refresh_request", a.patches.HandleRefreshRequestWithCompletion))
		onWorkerEvent("patch_install_request", operations.async("patch_install_request", a.patches.HandleInstallRequestWithCompletion))
		onWorkerEvent("patch_policy_enforcement_request", operations.async("patch_policy_enforcement_request", a.patches.HandlePolicyEnforcementRequestWithCompletion))
		onWorkerEvent("patch_reboot_request", operations.synchronous("patch_reboot_request", a.patches.HandleRebootRequest, workerOperationUnsupported))
	}
	if a.software != nil {
		onWorkerEvent("software_inventory_refresh_request", operations.async("software_inventory_refresh_request", a.software.HandleRefreshRequestWithCompletion))
	}
	if a.wireguard != nil {
		onWorkerEvent("vpn_tunnel_start", a.wireguard.HandleStart)
		onWorkerEvent("vpn_tunnel_stop", a.wireguard.HandleStop)
		onWorkerEvent("vpn_tunnel_activity", a.wireguard.HandleActivity)
	}
	if a.remoteShell != nil {
		var check func(context.Context, map[string]any) bool
		if protectedWorkerMode {
			check = operations.checkShellInput
		}
		defer a.remoteShell.SetCheckedOperationBinder(func(ctx context.Context, packet map[string]any) (func(error), error) {
			if !routeVerified.Load() || socketCtx.Err() != nil {
				return nil, fmt.Errorf("worker_route_unverified")
			}
			return operations.bindShell(ctx, packet)
		}, check)()
		onWorkerEvent("remote_shell_restart", operations.async("remote_shell_restart", a.handleRemoteShellRestartWithCompletion))
	}
	if a.vnc != nil {
		onWorkerEvent("vnc_start", operations.async("vnc_start", a.vnc.TrackCommand(a.vnc.HandleStart)))
		onWorkerEvent("vnc_stop", operations.async("vnc_stop", a.vnc.TrackCommand(a.vnc.HandleStop)))
		onWorkerEvent("vnc_refresh", operations.async("vnc_refresh", a.vnc.TrackCommand(a.vnc.HandleRefresh)))
		onWorkerEvent("vnc_credential_request", operations.async("vnc_credential_request", a.vnc.TrackCommand(a.vnc.HandleCredentialRequest)))
	}
	if a.rdp != nil {
		onWorkerEvent("rdp_start", operations.async("rdp_start", a.rdp.HandleStartWithCompletion))
	}
	onWorkerEvent("agent_update_request", operations.synchronous("agent_update_request", a.handleUpdateRequest, workerOperationUnsupported))
	onWorkerEvent("agent_maintenance_request", operations.maintenance(a))
	socket.OnConnected(func(ctx context.Context) error {
		payload := map[string]any{
			"agent_id":     a.authClient.AgentID(),
			"service_mode": auth.NormalizeServiceMode(a.options.ServiceMode),
			"hostname":     a.hostname,
			"capabilities": map[string]any{
				"runtime":             "go",
				"system_scripts":      true,
				"file_management":     true,
				"patch_management":    true,
				"process_management":  true,
				"rdp":                 true,
				"registry_management": true,
				"remote_shell":        true,
				"service_management":  true,
				"software_management": true,
				"vnc":                 true,
				"wireguard_tunnel":    true,
				"python_fallback":     false,
				"linux_currentuser":   false,
			},
		}
		if a.dispatcher != nil && a.dispatcher.SupportsCurrentUserDispatch() {
			payload["helper_contexts"] = []string{"currentuser"}
			payload["capabilities"].(map[string]any)["helper_contexts"] = []string{"currentuser"}
		}
		operations.addRegistrationCapabilities(payload)
		if protectedWorkerMode {
			payload["worker_authority_version"] = 1
		}
		if route.RequireWorkerRouteAck {
			payload["route_generation"] = route.RouteGeneration
		}
		ack, err := socket.EmitWithAck(ctx, "connect_agent", payload, socketRegistrationAckTimeout)
		if err != nil {
			return err
		}
		if err := validateSocketRegistrationAck(ack, route); err != nil {
			return err
		}
		if protectedWorkerMode {
			identity, err := workerIdentity(ack, route, a.authClient.GUID())
			if err != nil {
				return err
			}
			operations.identity = identity
		}
		if route.RequireWorkerRouteAck {
			routeVerified.Store(true)
			payload["confirm_route"] = true
			ack, err = socket.EmitWithAck(ctx, "connect_agent", payload, socketRegistrationAckTimeout)
			if err != nil {
				routeVerified.Store(false)
				return err
			}
			if err = validateSocketRegistrationAck(ack, route); err != nil {
				routeVerified.Store(false)
				return err
			}
			if protectedWorkerMode {
				confirmation, err := workerIdentity(ack, route, a.authClient.GUID())
				if err != nil || confirmation != operations.identity {
					routeVerified.Store(false)
					return errWorkerOperation
				}
			}
		}
		operations.startReplay(ctx)
		a.recordSocketState("connected")
		if a.wireguard != nil {
			a.wireguard.RequestEnsure("socket_connect")
		}
		_ = a.postStatus(ctx, "steady_state_online", "healthy", "Agent steady state online.")
		return nil
	})
	return socket.Connect(socketCtx)
}

func validateSocketRegistrationAck(ack []any, route agentconfig.RemoteOpsSection) error {
	if len(ack) == 0 {
		return fmt.Errorf("site-worker socket registration missing ack")
	}
	payload, ok := ack[0].(map[string]any)
	if !ok {
		return fmt.Errorf("site-worker socket registration ack has invalid payload")
	}
	if errorText := cleanSocketAckText(payload["error"]); errorText != "" {
		if statusCode := cleanSocketAckText(payload["status_code"]); statusCode != "" {
			return fmt.Errorf("site-worker socket registration rejected: %s status=%s", errorText, statusCode)
		}
		return fmt.Errorf("site-worker socket registration rejected: %s", errorText)
	}
	status := strings.ToLower(cleanSocketAckText(payload["status"]))
	if status != "ok" {
		return fmt.Errorf("site-worker socket registration rejected: status=%s", cleanSocketAckText(payload["status"]))
	}
	if route.RequireWorkerRouteAck {
		generation, genOK := payload["route_generation"].(float64)
		site, siteOK := payload["site_id"].(float64)
		worker, workerOK := payload["worker_guid"].(string)
		if !genOK || !siteOK || !workerOK || route.RouteGeneration < 1 || route.RouteGeneration > 1<<53-1 ||
			route.SiteID < 1 || route.WorkerGUID == "" || generation != float64(route.RouteGeneration) ||
			site != float64(route.SiteID) || worker != route.WorkerGUID {
			return fmt.Errorf("Site Worker registration differs from current Engine assignment")
		}
	}
	return nil
}

func (a *Agent) postStatus(ctx context.Context, phase string, status string, message string) error {
	now := time.Now().Unix()
	payload := map[string]any{
		"hostname":     a.hostname,
		"service_mode": auth.NormalizeServiceMode(a.options.ServiceMode),
		"phase":        phase,
		"status":       status,
		"message":      message,
		"boot_id":      a.bootID,
		"milestones":   startupMilestones(phase, status, message, now),
	}
	a.updateUIStatus(phase, status, message)
	_, err := a.authClient.PostJSON(ctx, "/api/agent/status", payload, nil)
	return err
}

func (a *Agent) postWireGuardStatus(ctx context.Context, phase string, status string, message string) error {
	err := a.postStatus(ctx, phase, status, message)
	switch strings.TrimSpace(phase) {
	case "wireguard_starting", "wireguard_online":
		go func() {
			heartbeatCtx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			if heartbeatErr := a.postHeartbeat(heartbeatCtx); heartbeatErr != nil {
				a.logger.Printf("wireguard heartbeat refresh failed: %v", heartbeatErr)
			}
		}()
	}
	return err
}

func (a *Agent) postHeartbeat(ctx context.Context) error {
	currentUserHealth := currentuser.RoleHealth{
		Status:     "unsupported",
		StatusCode: "unsupported",
		Detail:     "CURRENTUSER helper broker is unavailable.",
		Details: map[string]any{
			"running_status": "Unavailable",
			"runtime":        "go",
		},
	}
	if a.dispatcher != nil {
		currentUserHealth = a.dispatcher.RoleHealth()
	}
	auditSnapshot := a.cachedAuditSnapshot(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	fileHealth := filemanagement.RoleHealth{
		Status:     "unsupported",
		StatusCode: "unsupported",
		Detail:     "File Management role is unavailable.",
		Details: map[string]any{
			"running_status": "Unavailable",
			"runtime":        "go",
		},
	}
	if a.files != nil {
		fileHealth = a.files.Health()
	}
	processHealth := processmanagement.RoleHealth{
		Status:     "unsupported",
		StatusCode: "unsupported",
		Detail:     "Process Management role is unavailable.",
		Details: map[string]any{
			"running_status": "Unavailable",
			"runtime":        "go",
		},
	}
	if a.processes != nil {
		processHealth = a.processes.Health()
	}
	registryHealth := registrymanagement.RoleHealth{
		Status:     "unsupported",
		StatusCode: "unsupported",
		Detail:     "Registry Management role is unavailable.",
		Details: map[string]any{
			"running_status": "Unavailable",
			"runtime":        "go",
		},
	}
	if a.registry != nil {
		registryHealth = a.registry.Health()
	}
	remoteShellHealth := remoteshell.RoleHealth{
		Status:     "unsupported",
		StatusCode: "unsupported",
		Detail:     "Remote Shell role is unavailable.",
		Details: map[string]any{
			"running_status": "Unavailable",
			"runtime":        "go",
		},
	}
	if a.remoteShell != nil {
		remoteShellHealth = a.remoteShell.Health()
	}
	serviceHealth := servicemanagement.RoleHealth{
		Status:     "unsupported",
		StatusCode: "unsupported",
		Detail:     "Service Management role is unavailable.",
		Details: map[string]any{
			"running_status": "Unavailable",
			"runtime":        "go",
		},
	}
	if a.services != nil {
		serviceHealth = a.services.Health()
	}
	patchHealth := patchmanagement.RoleHealth{
		Status:     "unsupported",
		StatusCode: "unsupported",
		Detail:     "Patch Management role is unavailable.",
		Details: map[string]any{
			"running_status": "Unavailable",
			"runtime":        "go",
		},
	}
	if a.patches != nil {
		patchHealth = a.patches.Health()
	}
	softwareHealth := softwaremanagement.RoleHealth{
		Status:     "unsupported",
		StatusCode: "unsupported",
		Detail:     "Software Management role is unavailable.",
		Details: map[string]any{
			"running_status": "Unavailable",
			"runtime":        "go",
		},
	}
	if a.software != nil {
		softwareHealth = a.software.Health()
	}
	vncHealth := vncrole.RoleHealth{
		Status:     "unsupported",
		StatusCode: "unsupported",
		Detail:     "VNC role is unavailable.",
		Details: map[string]any{
			"running_status": "Unavailable",
			"runtime":        "go",
		},
	}
	if a.vnc != nil {
		vncHealth = a.vnc.Health()
	}
	rdpHealth := rdprole.RoleHealth{
		Status:     "unsupported",
		StatusCode: "unsupported",
		Detail:     "RDP role is unavailable.",
		Details: map[string]any{
			"running_status": "Unavailable",
			"runtime":        "go",
		},
	}
	if a.rdp != nil {
		rdpHealth = a.rdp.Health()
	}
	wireGuardHealth := wireguardtunnel.RoleHealth{
		Status:     "unsupported",
		StatusCode: "unsupported",
		Detail:     "WireGuard tunnel role is unavailable.",
		Details: map[string]any{
			"running_status": "Unavailable",
			"runtime":        "go",
		},
	}
	if a.wireguard != nil {
		wireGuardHealth = a.wireguard.Health()
	}
	metrics := map[string]any{
		"service_mode":     auth.NormalizeServiceMode(a.options.ServiceMode),
		"operating_system": operatingSystemName(),
	}
	for key, value := range auditSnapshot.Metrics {
		if value != nil && fmt.Sprint(value) != "" {
			metrics[key] = value
		}
	}
	now := time.Now().Unix()
	if a.supervisor == nil {
		a.supervisor = NewRoleSupervisor(a.logRecovery)
	}
	roleHealthPayload := a.supervisor.Update([]RoleSnapshot{
		{
			RoleID:     "system:context_system",
			RoleName:   "context_system",
			RoleLabel:  "SYSTEM Context",
			Context:    "system",
			Status:     "healthy",
			StatusCode: "healthy",
			Detail:     "Go SYSTEM script listener is ready.",
			Details: map[string]any{
				"running_status":    "Ready",
				"execution_context": "SYSTEM",
				"runtime":           "go",
			},
			CheckedAt: now,
		},
		a.engineSocketRoleSnapshot(now),
		roleSnapshotFromHealth("system:context_currentuser", "context_currentuser", "Current User Context", "currentuser", currentUserHealth.Status, currentUserHealth.StatusCode, currentUserHealth.Detail, currentUserHealth.Details, now),
		roleSnapshotFromHealth("system:device_auditor", "device_auditor", "Device Auditor", "system", auditSnapshot.Health.Status, auditSnapshot.Health.StatusCode, auditSnapshot.Health.Detail, auditSnapshot.Health.Details, now),
		roleSnapshotFromHealth("system:file_management", "file_management", "File Management", "system", fileHealth.Status, fileHealth.StatusCode, fileHealth.Detail, fileHealth.Details, now),
		roleSnapshotFromHealth("system:process_management", "process_management", "Process Management", "system", processHealth.Status, processHealth.StatusCode, processHealth.Detail, processHealth.Details, now),
		roleSnapshotFromHealth("system:registry_management", "registry_management", "Registry Management", "system", registryHealth.Status, registryHealth.StatusCode, registryHealth.Detail, registryHealth.Details, now),
		roleSnapshotFromHealth("system:remote_shell", "remote_shell", "Remote Shell", "system", remoteShellHealth.Status, remoteShellHealth.StatusCode, remoteShellHealth.Detail, remoteShellHealth.Details, now),
		roleSnapshotFromHealth("system:rdp", "rdp", "Borealis Agent - RDP", "system", rdpHealth.Status, rdpHealth.StatusCode, rdpHealth.Detail, rdpHealth.Details, now),
		roleSnapshotFromHealth("system:service_management", "service_management", "Service Management", "system", serviceHealth.Status, serviceHealth.StatusCode, serviceHealth.Detail, serviceHealth.Details, now),
		roleSnapshotFromHealth("system:patch_management", "patch_management", "Patch Management", "system", patchHealth.Status, patchHealth.StatusCode, patchHealth.Detail, patchHealth.Details, now),
		roleSnapshotFromHealth("system:software_management", "software_management", "Software Management", "system", softwareHealth.Status, softwareHealth.StatusCode, softwareHealth.Detail, softwareHealth.Details, now),
		roleSnapshotFromHealth("system:vnc", "vnc", "UltraVNC Service", "system", vncHealth.Status, vncHealth.StatusCode, vncHealth.Detail, vncHealth.Details, now),
		roleSnapshotFromHealth("system:wireguard_tunnel", "wireguard_tunnel", "WireGuard VPN", "system", wireGuardHealth.Status, wireGuardHealth.StatusCode, wireGuardHealth.Detail, wireGuardHealth.Details, now),
	})
	reconcileUpdateWithRoleHealth(a.configPath, roleHealthPayload, a.options.BuildID)
	payload := map[string]any{
		"hostname":          a.hostname,
		"service_mode":      auth.NormalizeServiceMode(a.options.ServiceMode),
		"metrics":           metrics,
		"inventory":         auditSnapshot.Inventory,
		"agent_build_id":    strings.TrimSpace(a.options.BuildID),
		"agent_role_health": roleHealthPayload,
	}
	if auditSnapshot.InternalIP != "" {
		payload["internal_ip"] = auditSnapshot.InternalIP
	}
	if auditSnapshot.DeviceType != "" {
		payload["device_type"] = auditSnapshot.DeviceType
	}
	cfg := a.authClient.Config()
	if diskCfg, err := agentconfig.Load(a.configPath); err == nil {
		cfg = diskCfg
	}
	if cfg.Agent.AgentID != "" {
		payload["agent_id"] = cfg.Agent.AgentID
	}
	if queuedMetadataFields, queueErr := agentconfig.LoadQueuedMetadataFields(a.configPath); queueErr != nil {
		a.logger.Printf("metadata queue load failed: %v", queueErr)
	} else if len(queuedMetadataFields) > 0 {
		payload["metadata_fields"] = queuedMetadataFields
	}
	installedBuildID := agentconfig.NormalizeBuildID(cfg.Agent.InstalledBuildID)
	if installedBuildID == "" {
		installedBuildID = agentconfig.NormalizeBuildID(a.options.BuildID)
	}
	payload["installed_build_id"] = installedBuildID
	if cfg.Agent.Update.ReportInHeartbeat() {
		payload["agent_update_status"] = map[string]any{
			"operation_id":           cfg.Agent.Update.OperationID,
			"kind":                   cfg.Agent.Update.Kind,
			"state":                  cfg.Agent.Update.Status,
			"started_at":             cfg.Agent.Update.StartedAt,
			"updated_at":             cfg.Agent.Update.UpdatedAt,
			"completed_at":           cfg.Agent.Update.CompletedAt,
			"deadline_at":            cfg.Agent.Update.DeadlineAt,
			"last_error":             cfg.Agent.Update.LastError,
			"source":                 cfg.Agent.Update.Source,
			"requested_by":           cfg.Agent.Update.RequestedBy,
			"scheduled_job_id":       cfg.Agent.Update.ScheduledJobID,
			"scheduled_job_run_id":   cfg.Agent.Update.ScheduledJobRunID,
			"target_build_id":        cfg.Agent.Update.TargetBuildID,
			"installed_build_before": cfg.Agent.Update.InstalledBuildBefore,
			"installed_build_after":  cfg.Agent.Update.InstalledBuildAfter,
			"events":                 cfg.Agent.Update.Events,
		}
	}
	a.updateUIHeartbeat(payload)
	a.recordHeartbeatAttempt()
	var response heartbeatResponse
	requestStarted := time.Now()
	_, err := a.authClient.PostJSON(ctx, "/api/agent/heartbeat", payload, &response)
	if err == nil {
		a.observeWorkerAssignment(requestStarted, response.WorkerAssignment)
		if syncErr := agentconfig.AckQueuedMetadataFields(a.configPath, response.MetadataFieldAcks); syncErr != nil {
			a.logger.Printf("metadata queue ack failed: %v", syncErr)
		}
		if removed, cleanupErr := agentconfig.PruneStaleTempFiles(a.configPath, configTempCleanupMinAge); cleanupErr != nil {
			a.logger.Printf("config temp cleanup failed: %v", cleanupErr)
		} else if removed > 0 {
			a.logger.Printf("config temp cleanup removed %d stale file(s)", removed)
		}
	}
	a.recordHeartbeatResult(err)
	return err
}

func roleSnapshotFromHealth(roleID string, roleName string, roleLabel string, contextLabel string, status string, statusCode string, detail string, details map[string]any, checkedAt int64) RoleSnapshot {
	return RoleSnapshot{
		RoleID:     roleID,
		RoleName:   roleName,
		RoleLabel:  roleLabel,
		Context:    contextLabel,
		Status:     status,
		StatusCode: statusCode,
		Detail:     detail,
		Details:    details,
		CheckedAt:  checkedAt,
	}
}

func (a *Agent) cachedAuditSnapshot(ctx context.Context) deviceaudit.Snapshot {
	fallback := deviceaudit.Snapshot{
		Inventory: map[string]any{},
		Metrics:   map[string]any{},
		Health: deviceaudit.RoleHealth{
			Status:     "recovering",
			StatusCode: "recovering",
			Detail:     "Device audit inventory has not run.",
			Details: map[string]any{
				"running_status": "Starting",
				"runtime":        "go",
			},
		},
	}
	if a.audit == nil {
		return fallback
	}
	// Periodic and WireGuard heartbeats can arrive together. Share the
	// refresh and let each waiter leave on its own deadline.
	for ctx.Err() == nil {
		a.auditMu.Lock()
		if !a.auditAt.IsZero() && time.Since(a.auditAt) < 5*time.Minute {
			snapshot := a.auditCache
			a.auditMu.Unlock()
			return snapshot
		}
		if ready := a.auditReady; ready != nil {
			a.auditMu.Unlock()
			select {
			case <-ctx.Done():
				return fallback
			case <-ready:
				continue
			}
		}
		a.auditReady = make(chan struct{})
		a.auditMu.Unlock()

		snapshot := a.audit(ctx)
		a.auditMu.Lock()
		// Keep genuine partial results. Discard work abandoned by its caller.
		if ctx.Err() == nil {
			a.auditCache = snapshot
			a.auditAt = time.Now()
		}
		close(a.auditReady)
		a.auditReady = nil
		a.auditMu.Unlock()
		return snapshot
	}
	return fallback
}

func (a *Agent) recordRoleHealthTransitions(payload map[string]any) {
	rawHealth, _ := payload["agent_role_health"].(map[string]any)
	rawRoles, _ := rawHealth["roles"].([]map[string]any)
	if len(rawRoles) == 0 {
		if anyRoles, ok := rawHealth["roles"].([]any); ok {
			for _, item := range anyRoles {
				if mapped, ok := item.(map[string]any); ok {
					a.recordOneRoleHealth(mapped)
				}
			}
		}
		return
	}
	for _, role := range rawRoles {
		a.recordOneRoleHealth(role)
	}
}

func (a *Agent) recordOneRoleHealth(role map[string]any) {
	roleID := strings.TrimSpace(fmt.Sprint(role["role_id"]))
	status := strings.TrimSpace(fmt.Sprint(firstNonNil(role["status_code"], role["status"])))
	detail := strings.TrimSpace(fmt.Sprint(role["detail"]))
	if roleID == "" || status == "" {
		return
	}
	a.roleMu.Lock()
	if a.roleStates == nil {
		a.roleStates = map[string]string{}
	}
	if a.roleDetails == nil {
		a.roleDetails = map[string]string{}
	}
	previous := a.roleStates[roleID]
	previousDetail := a.roleDetails[roleID]
	if previous != status {
		a.roleStates[roleID] = status
	}
	if previousDetail != detail {
		a.roleDetails[roleID] = detail
	}
	a.roleMu.Unlock()
	if previous != "" && previous != status {
		a.logRecovery("role_supervisor", roleID, "status_transition", status, detail, nil)
	}
	if (status == "unhealthy" || status == "recovering" || status == "failed") && (previous != status || previousDetail != detail) {
		a.logRecovery("role_supervisor", roleID, "health_check", status, detail, nil)
	}
}

func firstNonNil(values ...any) any {
	for _, value := range values {
		if value != nil {
			return value
		}
	}
	return ""
}

func cleanSocketAckText(value any) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

func (a *Agent) engineSocketRoleSnapshot(now int64) RoleSnapshot {
	socketState, socketStateAt := a.currentSocketState()
	normalizedState := strings.ToLower(strings.TrimSpace(socketState))
	status := "recovering"
	statusCode := "recovering"
	runningStatus := "Starting"
	detail := "Engine Socket.IO control channel has not connected yet."
	if normalizedState == "" {
		normalizedState = "not_started"
	}
	switch normalizedState {
	case "connected":
		status = "healthy"
		statusCode = "healthy"
		runningStatus = "Ready"
		detail = "Engine Socket.IO control channel is connected."
		if socketStateAt > 0 && time.Unix(now, 0).Sub(time.Unix(socketStateAt, 0)) > watchdogSocketStaleAfter {
			status = "unhealthy"
			statusCode = "unhealthy"
			runningStatus = "Stale"
			detail = "Engine Socket.IO control channel has stale connected state."
		}
	case "connecting":
		runningStatus = "Connecting"
		detail = "Engine Socket.IO control channel is connecting."
		if socketStateAt > 0 && time.Unix(now, 0).Sub(time.Unix(socketStateAt, 0)) > watchdogSocketStaleAfter {
			status = "unhealthy"
			statusCode = "unhealthy"
			runningStatus = "Stale"
			detail = "Engine Socket.IO control channel is stuck connecting."
		}
	case "disconnected":
		status = "unhealthy"
		statusCode = "unhealthy"
		runningStatus = "Disconnected"
		detail = "Engine Socket.IO control channel is disconnected."
	}
	details := map[string]any{
		"running_status": runningStatus,
		"runtime":        "go",
		"socket_state":   normalizedState,
	}
	if socketStateAt > 0 {
		details["socket_state_at"] = socketStateAt
		details["socket_state_age_seconds"] = now - socketStateAt
	}
	return RoleSnapshot{
		RoleID:     "system:engine_socket",
		RoleName:   "engine_socket",
		RoleLabel:  "Engine Socket",
		Context:    "system",
		Status:     status,
		StatusCode: statusCode,
		Detail:     detail,
		Details:    details,
		CheckedAt:  now,
	}
}

type startupMilestoneDefinition struct {
	Key   string
	Label string
}

var startupMilestoneDefinitions = []startupMilestoneDefinition{
	{Key: "process_start", Label: "Agent process started"},
	{Key: "server_config_loaded", Label: "Server configuration loaded"},
	{Key: "identity_loaded", Label: "Device identity loaded"},
	{Key: "authenticating", Label: "Engine authentication started"},
	{Key: "authenticated", Label: "Engine authentication complete"},
	{Key: "roles_loading", Label: "Agent role loading"},
	{Key: "roles_ready", Label: "Agent roles ready"},
	{Key: "wireguard_starting", Label: "WireGuard tunnel starting"},
	{Key: "wireguard_online", Label: "WireGuard tunnel online"},
	{Key: "status_channel_online", Label: "Status channel online"},
	{Key: "socket_connecting", Label: "Engine socket connecting"},
	{Key: "socket_connected", Label: "Engine socket connected"},
	{Key: "steady_state_online", Label: "Agent steady state online"},
}

func startupMilestones(phase string, status string, message string, timestamp int64) []map[string]any {
	normalizedPhase := strings.ToLower(strings.TrimSpace(phase))
	if normalizedPhase == "socket_connected" {
		normalizedPhase = "steady_state_online"
	}
	phaseRank := len(startupMilestoneDefinitions) - 1
	for index, definition := range startupMilestoneDefinitions {
		if definition.Key == normalizedPhase {
			phaseRank = index
			break
		}
	}
	failed := strings.EqualFold(strings.TrimSpace(status), "unhealthy") || strings.EqualFold(strings.TrimSpace(status), "failed")
	out := make([]map[string]any, 0, len(startupMilestoneDefinitions))
	for index, definition := range startupMilestoneDefinitions {
		state := "pending"
		if index < phaseRank {
			state = "complete"
		} else if index == phaseRank {
			if failed {
				state = "failed"
			} else if definition.Key == "steady_state_online" {
				state = "complete"
			} else {
				state = "active"
			}
		}
		if normalizedPhase == "steady_state_online" && index <= phaseRank {
			state = "complete"
		}
		item := map[string]any{
			"key":   definition.Key,
			"label": definition.Label,
			"state": state,
		}
		if state == "complete" || state == "active" || state == "failed" {
			item["updated_at"] = timestamp
		}
		if state == "complete" {
			item["completed_at"] = timestamp
		}
		if state == "active" {
			item["started_at"] = timestamp
		}
		if state == "failed" {
			item["detail"] = message
		}
		out = append(out, item)
	}
	return out
}
