package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultSocketPath   = "/run/borealis/node-manager.sock"
	defaultSecretPath   = "/etc/borealis/node-manager.token"
	defaultRevisionPath = "/etc/borealis/node-manager-revision"
	defaultRepoRoot     = "/opt/Borealis"
	defaultServiceName  = "borealis-node-manager.service"
	managerTokenHeader  = "X-Borealis-Node-Manager-Token"
	maxRequestBytes     = 64 << 10
	actionRuntimeID     = 64646
	defaultK3sVersion   = "v1.36.3+k3s1"
	memberFencePath     = "/etc/borealis/k3s-member-removal-fence.json"
	memberFenceDropIn   = "/etc/systemd/system/k3s.service.d/90-borealis-member-removal-fence.conf"
	k3sRegistriesPath   = "/etc/rancher/k3s/registries.yaml"
	k3sJoinConfigPath   = clusterbootstrap.PrejoinK3sJoinConfigPath
	k3sImageImportPath  = "/var/lib/rancher/k3s/agent/images"
	shutdownHandoffWait = 25 * time.Second
	shutdownHandoffPoll = 250 * time.Millisecond
)

var (
	stableReleasePattern        = regexp.MustCompile(`^[0-9]{4}\.[0-9]{1,2}\.[0-9]+(?:\.[0-9]+)?$`)
	qualificationReleasePattern = regexp.MustCompile(`^[0-9]{4}\.[0-9]{1,2}\.[0-9]+(?:\.[0-9]+)?-rc\.[1-9][0-9]*$`)
	snapshotReleasePattern      = regexp.MustCompile(`^dev-[0-9a-f]{64}$`)
	developmentReleasePattern   = regexp.MustCompile(`^dev-[0-9a-f]{12}$`)
	shaPattern                  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	nodePattern                 = regexp.MustCompile(`^[a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?$`)
	k3sPattern                  = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+\+k3s[0-9]+$`)
	clusterUUIDPattern          = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
)

type actionRequest struct {
	Verb   string         `json:"verb"`
	Params map[string]any `json:"params"`
}

type manager struct {
	installed       *installedInitialHost
	joined          *joinedVoterPins
	initial         *initialDeliveryAuthority
	bootstrap       *clusterbootstrap.InitialManager
	memberLifecycle sync.Mutex
	removalArmed    chan struct{}
	repoRoot        string
	nodeName        string
	secret          []byte
}

func main() {
	if len(os.Args) < 2 {
		fatalf("usage: borealis-node-manager <serve|status|join|client|activate-update|shutdown-handoff|bootstrap-session>")
	}
	if clusterbootstrap.IsPairExecutor() {
		switch os.Args[1] {
		case "bootstrap-source-session", "bootstrap-source-session-contained", "bootstrap-artifact-session", "bootstrap-artifact-session-contained":
		default:
			fatalf("pair recovery executor only supports supervised preparation")
		}
	}
	switch os.Args[1] {
	case "external-image-proof":
		if externalImageArchiveProof(os.Args[2:]) != nil {
			fatalf("immutable external image evidence invalid or changed")
		}
	case "k3s-archive-proof":
		if k3sArchiveProof(os.Args[2:]) != nil {
			fatalf("immutable K3s evidence invalid or changed")
		}
	case "initialize-first-host":
		if err := initializeFirstHost(os.Args[2:]); err != nil {
			if errors.Is(err, errFirstPending) {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(75)
			}
			fatalf("private first-host initialization held: %v", err)
		}
	case "verify-first-boot":
		if verifyFirstBoot(context.Background(), os.Args[2:]) != nil {
			fatalf("first-boot verification failed")
		}
	case "development-candidate-proof":
		if err := developmentCandidateProof(os.Args[2:]); err != nil {
			fatalf("development candidate verification failed: %v", err)
		}
	case "image-archive-proof":
		if imageArchiveProof(os.Args[2:]) != nil {
			fatalf("immutable image evidence invalid or changed")
		}
	case "serve":
		serve()
	case "status":
		m := loadManager(false)
		result, err := m.execute(context.Background(), actionRequest{Verb: "Status"})
		writeResult(result, err)
	case "join":
		join(os.Args[2:])
	case "client":
		client(os.Args[2:])
	case "initial-controller-client":
		if !clusterbootstrap.PrivateInitialization || initialControllerClient(os.Args[2:]) != nil {
			fatalf("initial authority unavailable")
		}
	case "source-membership-client":
		if err := sourceMembershipClient(os.Args[2:]); err != nil {
			if failure, ok := err.(clusterbootstrap.MembershipFailure); ok && failure.ExitCode() != 1 {
				fmt.Fprintln(os.Stderr, failure)
				os.Exit(failure.ExitCode())
			}
			fatalf("source membership observation unavailable")
		}
	case "source-network-client":
		if sourceNetworkClient(os.Args[2:]) != nil {
			fatalf("source network observation unavailable")
		}
	case "source-join-client":
		if sourceJoinClient(os.Args[2:]) != nil {
			fatalf("source join material unavailable")
		}
	case "source-vip-client":
		if sourceObservationClient(os.Args[2:], true) != nil {
			fatalf("source VIP observation unavailable")
		}
	case "activate-update":
		activateUpdate(os.Args[2:])
	case "shutdown-removed-engine":
		if err := shutdownRemovedEngine(); err != nil {
			fatalf("Engine remains fenced: %v", err)
		}
	case "shutdown-handoff":
		shutdownHandoff()
	case "bootstrap-session":
		bootstrapSession(os.Args[2:])
	case "bootstrap-session-contained":
		bootstrapSessionContained(os.Args[2:])
	case "bootstrap-source-session":
		bootstrapExecutor(os.Args[2:], true)
	case "bootstrap-source-session-contained":
		bootstrapSourceSessionContained(os.Args[2:])
	case "bootstrap-artifact-session":
		bootstrapExecutorFor(os.Args[2:], true, true)
	case "bootstrap-artifact-session-contained":
		bootstrapSourceSessionContainedFor(os.Args[2:], true)
	default:
		fatalf("unsupported command %q", os.Args[1])
	}
}

func shutdownHandoff() {
	if os.Geteuid() != 0 {
		fatalf("shutdown-handoff requires root")
	}
	state, _ := run(context.Background(), "", "systemctl", "is-system-running")
	if !systemIsStopping([]byte(state)) {
		writeResult(map[string]any{"handed_off": false, "reason": "system_not_stopping"}, nil)
		return
	}
	m := loadManager(false)
	ctx, cancel := context.WithTimeout(context.Background(), shutdownHandoffWait)
	defer cancel()
	result, err := m.performShutdownHandoff(ctx, shutdownHandoffPoll)
	writeResult(result, err)
}

func systemIsStopping(raw []byte) bool {
	return strings.TrimSpace(string(raw)) == "stopping"
}

func (m *manager) performShutdownHandoff(ctx context.Context, interval time.Duration) (map[string]any, error) {
	nodesJSON, err := run(ctx, "", "k3s", "kubectl", "get", "nodes", "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("read Engine peers before shutdown: %w", err)
	}
	peers, err := readyEnginePeers([]byte(nodesJSON), m.nodeName)
	if err != nil {
		return nil, err
	}
	if len(peers) == 0 {
		return map[string]any{
			"node_name":  m.nodeName,
			"handed_off": false,
			"reason":     "no_ready_engine_peer",
		}, nil
	}
	if _, err := run(ctx, "", "k3s", "kubectl", "label", "node", m.nodeName, "borealis.io/engine-node=false", "--overwrite"); err != nil {
		return nil, fmt.Errorf("withdraw local VIP eligibility: %w", err)
	}
	holders, err := m.waitForVIPLeaseHandoff(ctx, interval)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"node_name":     m.nodeName,
		"handed_off":    true,
		"ready_peers":   peers,
		"lease_holders": holders,
	}, nil
}

func (m *manager) waitForVIPLeaseHandoff(ctx context.Context, interval time.Duration) (map[string]string, error) {
	leaseNames := []string{"borealis-cluster-vip"}
	lastHolders := map[string]string{}
	var lastErr error
	for {
		allMoved := true
		for _, leaseName := range leaseNames {
			raw, err := run(ctx, "", "k3s", "kubectl", "-n", "kube-system", "get", "lease", leaseName, "-o", "json")
			if err != nil {
				lastErr = err
				allMoved = false
				break
			}
			holder, err := leaseHolder([]byte(raw))
			if err != nil {
				lastErr = err
				allMoved = false
				break
			}
			lastHolders[leaseName] = holder
			if holder == "" || holder == m.nodeName {
				allMoved = false
			}
		}
		if allMoved {
			return lastHolders, nil
		}
		select {
		case <-ctx.Done():
			if lastErr != nil {
				return nil, fmt.Errorf("wait for VIP lease handoff: %w", lastErr)
			}
			return nil, fmt.Errorf("wait for VIP lease handoff: %w (last holders: %v)", ctx.Err(), lastHolders)
		case <-time.After(interval):
		}
	}
}

func readyEnginePeers(raw []byte, localNode string) ([]string, error) {
	var payload struct {
		Items []struct {
			Metadata struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
			Status struct {
				Conditions []struct {
					Type   string `json:"type"`
					Status string `json:"status"`
				} `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("decode Engine peers: %w", err)
	}
	peers := make([]string, 0, len(payload.Items))
	for _, node := range payload.Items {
		name := strings.TrimSpace(node.Metadata.Name)
		if name == localNode || !nodePattern.MatchString(name) || !strings.EqualFold(strings.TrimSpace(node.Metadata.Labels["borealis.io/engine-node"]), "true") {
			continue
		}
		for _, condition := range node.Status.Conditions {
			if condition.Type == "Ready" && condition.Status == "True" {
				peers = append(peers, name)
				break
			}
		}
	}
	return peers, nil
}

func leaseHolder(raw []byte) (string, error) {
	var lease struct {
		Spec struct {
			HolderIdentity string `json:"holderIdentity"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(raw, &lease); err != nil {
		return "", fmt.Errorf("decode VIP lease: %w", err)
	}
	return strings.TrimSpace(lease.Spec.HolderIdentity), nil
}

// During helper replacement the Job can mount the outgoing socket or
// a not-yet-ready path. A fresh Pod can bind the replacement. Never signal
// a startup retry for an HTTP response, an uncertain send or a mutation.
func candidateSocketUnavailable(verb, path string, err error) bool {
	var op *net.OpError
	return verb == "InspectCandidateHealth" && path == defaultSocketPath &&
		errors.As(err, &op) && op.Op == "dial" && op.Net == "unix" && op.Addr != nil && op.Addr.String() == path &&
		(errors.Is(op, syscall.EACCES) || errors.Is(op, syscall.ECONNREFUSED) || errors.Is(op, syscall.ENOENT))
}

func client(args []string) {
	flags := flag.NewFlagSet("client", flag.ExitOnError)
	verb := flags.String("verb", "", "Fixed node-manager action")
	release := flags.String("release-tag", "", "Stable or qualification release tag")
	targetSHA := flags.String("target-sha", "", "Pinned lowercase commit SHA")
	schemaPhase := flags.String("schema-phase", "", "Fixed cluster schema phase")
	k3sVersion := flags.String("k3s-version", "", "Stable K3s version")
	reason := flags.String("reason", "", "Single-line drain reason")
	clusterVIP := flags.String("cluster-vip", "", "Borealis Cluster Virtual IP")
	requireRecoveryArtifact := flags.Bool("require-recovery-artifact", false, "Verify the original artifact seed during cluster conversion")
	operationID := flags.String("operation-id", "", "Removal operation UUID")
	nodeID := flags.String("node-id", "", "Durable removal target UUID")
	removalNodeName := flags.String("node-name", "", "Expected target node name")
	nodeUID := flags.String("node-uid", "", "Expected Kubernetes Node UID")
	etcdMemberName := flags.String("etcd-member-name", "", "Expected K3s etcd member name")
	repair := flags.String("original-engine", "", "Original Engine repair request")
	admittedBoot := flags.String("admitted-boot", "", "Exact admitted-member boot activation request")
	var initial string
	if clusterbootstrap.PrivateInitialization {
		flags.StringVar(&initial, "initial-workload", "", "Private initial role delivery")
	}
	preparedAdmission := flags.String("prepared-admission", "", "Exact private prepared admission request")
	_ = flags.Parse(args)
	allowed := map[string]bool{
		"Status": true, "EnterApplicationDrain": true, "ExitApplicationDrain": true,
		"PrepareApplicationRestore": true,
		"InspectIdentityConsumers":  true,
		"ReconcileVIPPlacement":     true,
		"FenceEdge":                 true, "RestoreEdgeEligibility": true, "FetchRelease": true,
		"PreflightRelease": true, "StagePinnedRelease": true, "RedeployRevision": true, "RedeployStagedRevision": true,
		"StageRevisionImages": true,
		"InspectHealth":       true, "InspectSourceNetwork": true, "InspectCandidateHealth": true, "PromoteCandidate": true, "EnrollCluster": true,
		"RunSchemaPhase":                        true,
		"PrepareMemberRemoval":                  true,
		"RunK3sProbeConformance":                true,
		"CreateEtcdSnapshot":                    true,
		clusterbootstrap.PreparedAdmissionVerb:  true,
		clusterbootstrap.AdmittedMemberBootVerb: true, clusterbootstrap.OriginalEngineRepairVerb: true,
	}
	if !allowed[strings.TrimSpace(*verb)] && !(clusterbootstrap.PrivateInitialization && *verb == clusterbootstrap.InitialWorkloadVerb) {
		fatalf("unsupported fixed verb %q", *verb)
	}
	params := map[string]any{}
	if strings.TrimSpace(*release) != "" {
		params["release_tag"] = strings.TrimSpace(*release)
	}
	if strings.TrimSpace(*targetSHA) != "" {
		params["target_sha"] = strings.ToLower(strings.TrimSpace(*targetSHA))
	}
	if strings.TrimSpace(*schemaPhase) != "" {
		params["schema_phase"] = strings.ToLower(strings.TrimSpace(*schemaPhase))
	}
	if strings.TrimSpace(*k3sVersion) != "" {
		params["k3s_version"] = strings.TrimSpace(*k3sVersion)
	}
	if strings.TrimSpace(*reason) != "" {
		params["reason"] = strings.TrimSpace(*reason)
	}
	if strings.TrimSpace(*clusterVIP) != "" {
		params["cluster_vip"] = strings.TrimSpace(*clusterVIP)
	}
	if *requireRecoveryArtifact {
		params["require_recovery_artifact"] = true
	}
	for key, value := range map[string]string{"operation_id": *operationID, "node_id": *nodeID, "node_name": *removalNodeName, "node_uid": *nodeUID, "etcd_member_name": *etcdMemberName} {
		if value != "" {
			params[key] = value
		}
	}
	if *preparedAdmission != "" || strings.TrimSpace(*verb) == clusterbootstrap.PreparedAdmissionVerb {
		if strings.TrimSpace(*verb) != clusterbootstrap.PreparedAdmissionVerb || len(params) != 0 || flags.NArg() != 0 {
			fatalf("invalid prepared admission request")
		}
		if _, err := clusterbootstrap.DecodePreparedAdmissionRequest(*preparedAdmission); err != nil {
			fatalf("invalid prepared admission request")
		}
		params["payload"] = *preparedAdmission
	}
	var repairTarget clusterbootstrap.OriginalEngineRepair
	if *repair != "" || strings.TrimSpace(*verb) == clusterbootstrap.OriginalEngineRepairVerb {
		var err error
		repairTarget, err = clusterbootstrap.ParseOriginalEngineRepair(*repair)
		if err != nil || strings.TrimSpace(*verb) != clusterbootstrap.OriginalEngineRepairVerb || len(params) != 0 || flags.NArg() != 0 {
			fatalf("invalid original Engine repair request")
		}
		params["payload"] = *repair
	}
	var bootTarget clusterbootstrap.AdmittedMemberBoot
	if *admittedBoot != "" || strings.TrimSpace(*verb) == clusterbootstrap.AdmittedMemberBootVerb {
		var err error
		bootTarget, err = clusterbootstrap.ParseAdmittedMemberBoot(*admittedBoot)
		if err != nil || strings.TrimSpace(*verb) != clusterbootstrap.AdmittedMemberBootVerb || len(params) != 0 || flags.NArg() != 0 {
			fatalf("invalid admitted-member boot action")
		}
		params["payload"] = *admittedBoot
	}
	var removalTarget memberRemovalIdentity
	var identityTarget identityConsumerTarget
	if strings.TrimSpace(*verb) == "InspectIdentityConsumers" {
		var err error
		identityTarget, err = parseIdentityConsumerTarget(params, *removalNodeName)
		if err != nil {
			fatalf("invalid identity consumer target")
		}
	}
	if strings.TrimSpace(*verb) == "PrepareMemberRemoval" {
		var err error
		removalTarget, err = removalIdentity(params, *removalNodeName)
		if err != nil {
			fatalf("invalid removal identity: %v", err)
		}
	}
	var delivery clusterbootstrap.InitialDelivery
	if initial != "" || *verb == clusterbootstrap.InitialWorkloadVerb {
		var e error
		delivery, e = clusterbootstrap.DecodeInitialDelivery(initial, time.Now())
		if e != nil || *verb != clusterbootstrap.InitialWorkloadVerb || len(params) != 0 || flags.NArg() != 0 {
			fatalf("initial workload request rejected")
		}
		params["payload"] = initial
	}
	raw, _ := json.Marshal(actionRequest{Verb: strings.TrimSpace(*verb), Params: params})
	socketPath := envDefault("BOREALIS_NODE_MANAGER_SOCKET", defaultSocketPath)
	secretPath := envDefault("BOREALIS_NODE_MANAGER_SECRET_PATH", defaultSecretPath)
	secret, err := os.ReadFile(secretPath)
	if err != nil || len(strings.TrimSpace(string(secret))) < 32 {
		fatalf("node-manager client secret missing or too short: %s", secretPath)
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, "unix", socketPath)
	}}
	httpClient := &http.Client{Transport: transport, Timeout: nodeManagerActionTimeout(strings.TrimSpace(*verb)) + time.Minute}
	if strings.TrimSpace(*verb) == clusterbootstrap.PreparedAdmissionVerb {
		ctx, cancel := context.WithTimeout(context.Background(), nodeManagerActionTimeout(clusterbootstrap.PreparedAdmissionVerb)+time.Minute)
		defer cancel()
		defer transport.CloseIdleConnections()
		responseRaw, err := readPreparedAdmissionAcknowledgement(ctx, httpClient, strings.TrimSpace(string(secret)), *preparedAdmission)
		if err == errPreparedHealthWindow {
			os.Exit(clusterbootstrap.PreparedHealthWindowExit)
		}
		if err != nil {
			fatalf("prepared admission action failed; retain operation for reconciliation")
		}
		fmt.Println(string(responseRaw))
		return
	}
	request, err := http.NewRequest(http.MethodPost, "http://node-manager/v1/action", bytes.NewReader(raw))
	if err != nil {
		fatalf("create node-manager request: %v", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(managerTokenHeader, strings.TrimSpace(string(secret)))
	response, err := httpClient.Do(request)
	if err != nil {
		if candidateSocketUnavailable(*verb, socketPath, err) {
			fmt.Fprintf(os.Stderr, "candidate inspection socket unavailable before dispatch: %v\n", err)
			os.Exit(128)
		}
		fatalf("node-manager request: %v", err)
	}
	defer response.Body.Close()
	responseRaw, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode != http.StatusOK {
		fatalf("node-manager action rejected HTTP %d: %s", response.StatusCode, strings.TrimSpace(string(responseRaw)))
	}
	if *verb == clusterbootstrap.InitialWorkloadVerb {
		var ack struct {
			OK     bool
			Verb   string
			Result struct{ Nonce, Deployment string }
		}
		if json.Unmarshal(responseRaw, &ack) != nil || !ack.OK || ack.Verb != *verb || ack.Result.Nonce != delivery.Nonce || ack.Result.Deployment != delivery.Workload.Deployment() || !delivery.Valid(time.Now()) {
			fatalf("initial workload result unconfirmed")
		}
		return
	}
	if strings.TrimSpace(*verb) == clusterbootstrap.OriginalEngineRepairVerb {
		if err := recordOriginalRepairAck(responseRaw, repairTarget); err != nil {
			fatalf("original Engine repair acknowledgement failed")
		}
	}
	if strings.TrimSpace(*verb) == clusterbootstrap.AdmittedMemberBootVerb {
		if err := validateMemberBootAcknowledgement(responseRaw, bootTarget); err != nil {
			fatalf("boot verification failed: %v", err)
		}
	}
	if strings.TrimSpace(*verb) == "PrepareMemberRemoval" {
		if err := validateRemovalAcknowledgement(responseRaw, removalTarget); err != nil {
			fatalf("node-manager removal acknowledgement rejected: %v", err)
		}
	}
	if strings.TrimSpace(*verb) == "InspectIdentityConsumers" {
		if err := validateIdentityConsumerAcknowledgement(responseRaw, identityTarget); err != nil {
			fatalf("node-manager identity consumer acknowledgement rejected")
		}
	}
	fmt.Println(string(responseRaw))
}

func serve() {
	if os.Geteuid() != 0 {
		fatalf("serve requires root")
	}
	m := loadManager(true)
	socketPath := envDefault("BOREALIS_NODE_MANAGER_SOCKET", defaultSocketPath)
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o750); err != nil {
		fatalf("create socket directory: %v", err)
	}
	if info, err := os.Lstat(socketPath); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			fatalf("refusing to replace non-socket path %s", socketPath)
		}
		if err := os.Remove(socketPath); err != nil {
			fatalf("remove stale socket: %v", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		fatalf("inspect socket: %v", err)
	}
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		fatalf("listen: %v", err)
	}
	defer listener.Close()
	if err := os.Chmod(socketPath, 0o660); err != nil {
		fatalf("secure socket: %v", err)
	}
	if err := os.Chown(socketPath, 0, actionRuntimeID); err != nil {
		fatalf("assign node-action socket group: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if clusterbootstrap.PrivateInitialization && r.Header.Get(firstProgressHeader) == "1" {
			m.writeInitialProgress(w, r)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node_name": m.nodeName})
	})
	mux.HandleFunc("POST /v1/action", m.authorized(m.handleAction))
	mux.HandleFunc("POST "+clusterbootstrap.K3sJoinSourceSocketPath, m.authorized(m.handleSourceJoinMaterial))
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	if clusterbootstrap.PrivateInitialization {
		server.ConnContext = initialPeerContext
	}
	rootCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if m.installed != nil {
		m.observeInitialStartup(rootCtx)
	}
	m.removalArmed = make(chan struct{}, 1)
	if marker, err := loadRemovalMarker(memberFencePath, m.nodeName); err == nil && marker.Disabled {
		m.removalArmed <- struct{}{}
	}
	go m.monitorRemoval(rootCtx)
	go m.reportEtcdLeadership(rootCtx)
	exited := make(chan error, 2)
	if m.installed != nil || m.joined != nil {
		observations, closeObservations, err := voterListener()
		if err != nil {
			fatalf("voter observation directory or socket unavailable")
		}
		defer closeObservations()
		go func() { exited <- m.serveVoters(rootCtx, observations) }()
	}
	go func() {
		err := server.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		exited <- err
	}()
	select {
	case <-rootCtx.Done():
	case err := <-exited:
		if err != nil {
			fatalf("server: %v", err)
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = server.Shutdown(ctx)
	_ = os.Remove(socketPath)
}

func (m *manager) reportEtcdLeadership(ctx context.Context) {
	client := &http.Client{Timeout: 2 * time.Second}
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	lastReported := ""
	for {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:2381/metrics", nil)
		if err == nil {
			response, requestErr := client.Do(request)
			if requestErr == nil {
				raw, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<20))
				response.Body.Close()
				leader, observed := parseEtcdLeadership(raw)
				value := strconv.FormatBool(leader)
				if readErr == nil && response.StatusCode == http.StatusOK && observed && value != lastReported {
					reportCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
					_, labelErr := run(reportCtx, "", "k3s", "kubectl", "label", "node", m.nodeName, "borealis.io/etcd-leader="+value, "--overwrite")
					cancel()
					if labelErr == nil {
						lastReported = value
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func parseEtcdLeadership(raw []byte) (bool, bool) {
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) == 2 && fields[0] == "etcd_server_is_leader" {
			return fields[1] == "1", fields[1] == "0" || fields[1] == "1"
		}
	}
	return false, false
}

func loadManager(requireSecret bool) *manager {
	repoRoot := envDefault("BOREALIS_PROJECT_ROOT", defaultRepoRoot)
	nodeName := strings.ToLower(strings.TrimSpace(os.Getenv("BOREALIS_CLUSTER_NODE_NAME")))
	if nodeName == "" {
		hostname, _ := os.Hostname()
		nodeName = strings.ToLower(strings.TrimSpace(hostname))
	}
	if !nodePattern.MatchString(nodeName) {
		fatalf("invalid BOREALIS_CLUSTER_NODE_NAME")
	}
	secretPath := envDefault("BOREALIS_NODE_MANAGER_SECRET_PATH", defaultSecretPath)
	secret, err := os.ReadFile(secretPath)
	if requireSecret && (err != nil || len(strings.TrimSpace(string(secret))) < 32) {
		fatalf("node-manager secret missing or too short: %s", secretPath)
	}
	m := &manager{repoRoot: repoRoot, nodeName: nodeName, secret: []byte(strings.TrimSpace(string(secret)))}
	if clusterbootstrap.PrivateInitialization && requireSecret && !clusterbootstrap.IsPairExecutor() && os.Geteuid() == 0 {
		root, err := os.OpenRoot("/")
		if err == nil {
			m.installed = installedFirstHost(root)
			if m.installed == nil && m.repoRoot == defaultRepoRoot && installedVoterPeer(root) {
				m.joined = &joinedVoterPins{}
			}
			m.attachInitialControl()
			root.Close()
		}
	}
	return m
}

func (m *manager) authorized(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		presented := []byte(strings.TrimSpace(r.Header.Get(managerTokenHeader)))
		if len(presented) != len(m.secret) || subtle.ConstantTimeCompare(presented, m.secret) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		next(w, r)
	}
}

func (m *manager) handleAction(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes+1))
	if err != nil || len(raw) > maxRequestBytes {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request"})
		return
	}
	var request actionRequest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
		return
	}
	if clusterbootstrap.PrivateInitialization && request.Verb == clusterbootstrap.InitialControlVerb {
		if m.bootstrap == nil || m.bootstrap.Node != m.nodeName {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "initial_authority_unavailable"})
			return
		}
		bound := *m.bootstrap
		bound.Peer = initialPeer
		answer, err := bound.Accept(r.Context(), raw)
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "initial_authority_unavailable"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "verb": request.Verb, "result": answer})
		return
	}
	if strings.TrimSpace(request.Verb) == "InspectVIPNetwork" {
		if _, err := clusterbootstrap.ParseVIPActionRequest(raw); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request"})
			return
		}
	}
	if strings.TrimSpace(request.Verb) == "InspectSourceMembership" {
		if _, err := clusterbootstrap.ParseMembershipActionRequest(raw); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request"})
			return
		}
	}
	if strings.TrimSpace(request.Verb) == clusterbootstrap.PreparedAdmissionVerb {
		if _, err := clusterbootstrap.ParsePreparedAdmissionActionRequest(raw); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request"})
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), nodeManagerActionTimeout(request.Verb))
	defer cancel()
	var result map[string]any
	if clusterbootstrap.PrivateInitialization && request.Verb == clusterbootstrap.InitialWorkloadVerb && m.initial != nil {
		result, err = m.acceptInitialDelivery(ctx, raw, request)
	} else {
		result, err = m.execute(ctx, request)
	}
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "node_action_failed", "message": err.Error(), "verb": request.Verb})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "verb": request.Verb, "result": result})
}

func nodeManagerActionTimeout(verb string) time.Duration {
	switch strings.TrimSpace(verb) {
	case "InspectSourceNetwork", "InspectVIPNetwork", "InspectIdentityConsumers", "InspectSourceMembership":
		return 15 * time.Second
	case clusterbootstrap.OriginalEngineRepairVerb:
		return 120 * time.Second
	case "EnrollCluster":
		return 90 * time.Minute
	case "StageRevisionImages", "RedeployRevision", "RedeployStagedRevision", "PromoteCandidate", clusterbootstrap.PreparedAdmissionVerb:
		return 60 * time.Minute
	case "RunSchemaPhase":
		return 20 * time.Minute
	default:
		return 30 * time.Minute
	}
}

func (m *manager) execute(ctx context.Context, request actionRequest) (map[string]any, error) {
	if request.Params == nil {
		request.Params = map[string]any{}
	}
	snapshot := ""
	if release, ok := request.Params["release_tag"].(string); ok && strings.HasPrefix(release, "dev-") && !developmentReleasePattern.MatchString(release) {
		if !snapshotReleasePattern.MatchString(release) {
			return nil, errors.New("invalid immutable development identity")
		}
		snapshot = release
	}
	switch strings.TrimSpace(request.Verb) {
	case "EnterApplicationDrain", "ExitApplicationDrain", "PrepareApplicationRestore":
		// A late host write and an approved manual recovery share local ownership.
		m.memberLifecycle.Lock()
		defer m.memberLifecycle.Unlock()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	switch strings.TrimSpace(request.Verb) {
	case clusterbootstrap.PreparedAdmissionVerb:
		return m.preparedAdmission(ctx, request.Params)
	case "Status":
		return m.status(ctx)
	case "EnterApplicationDrain":
		return m.setApplicationState(ctx, "drained", requiredReason(request.Params))
	case "ExitApplicationDrain":
		return m.setApplicationState(ctx, "active", "")
	case "PrepareApplicationRestore":
		return m.prepareApplicationRestore(ctx)
	case "ReconcileVIPPlacement":
		return m.reconcileVIPPlacement(ctx)
	case "FenceEdge":
		return m.setNodeLabel(ctx, "borealis.io/edge-eligible", "false")
	case "RestoreEdgeEligibility":
		return m.setNodeLabel(ctx, "borealis.io/edge-eligible", "true")
	case "FetchRelease":
		return m.fetchRelease(ctx, requiredRelease(request.Params), requiredSHA(request.Params))
	case "PreflightRelease":
		return m.preflightRelease(ctx, requiredRelease(request.Params), requiredSHA(request.Params))
	case "StagePinnedRelease":
		return m.stagePinnedRelease(ctx, requiredRelease(request.Params), requiredSHA(request.Params))
	case "RedeployRevision":
		return m.redeployRevision(ctx, requiredSHA(request.Params), snapshot, nil)
	case "StageRevisionImages":
		return m.stageRevisionImages(ctx, requiredSHA(request.Params), snapshot, requiredRelease(request.Params))
	case "RedeployStagedRevision":
		return m.redeployStagedRevision(ctx, requiredSHA(request.Params))
	case "InspectHealth":
		return m.inspectHealth(ctx)
	case "InspectIdentityConsumers":
		return m.inspectIdentityConsumers(ctx, request.Params)
	case "InspectSourceMembership":
		return m.inspectSourceMembership(ctx, request.Params)
	case "InspectSourceNetwork":
		if len(request.Params) != 0 {
			return nil, clusterbootstrap.ErrPreparationConfig
		}
		return m.inspectSourceNetwork(ctx)
	case "InspectVIPNetwork":
		address, ok := request.Params["vip"].(string)
		if len(request.Params) != 1 || !ok || !clusterbootstrap.ValidVIPRequest(address) {
			return nil, clusterbootstrap.ErrPreparationConfig
		}
		return m.inspectSourceVIPNetwork(ctx, address)
	case "InspectCandidateHealth":
		return m.inspectCandidateHealth(ctx)
	case "PromoteCandidate":
		return m.promoteCandidate(ctx, requiredSHA(request.Params), snapshot)
	case "RunSchemaPhase":
		return m.runSchemaPhase(ctx, requiredSchemaPhase(request.Params), requiredSHA(request.Params), snapshot)
	case clusterbootstrap.OriginalEngineRepairVerb:
		return m.persistOriginalEngineDrain(ctx, request.Params)
	case clusterbootstrap.AdmittedMemberBootVerb:
		return m.activateMemberBoot(ctx, request.Params)
	case "PrepareMemberRemoval":
		m.memberLifecycle.Lock()
		defer m.memberLifecycle.Unlock()
		return m.prepareMemberRemoval(ctx, request.Params)
	case "RunK3sProbeConformance":
		return m.runK3sProbeConformance(ctx, requiredK3sVersion(request.Params))
	case "CreateEtcdSnapshot":
		return m.createEtcdSnapshot(ctx)
	case "EnrollCluster":
		return m.enrollCluster(ctx, request.Params, requiredSHA(request.Params))
	default:
		return nil, fmt.Errorf("unsupported fixed verb %q", request.Verb)
	}
}

func (m *manager) createEtcdSnapshot(ctx context.Context) (map[string]any, error) {
	name := "borealis-pre-k3s-" + time.Now().UTC().Format("20060102t150405z")
	output, err := run(ctx, "", "k3s", "etcd-snapshot", "save", "--name", name)
	if err != nil {
		return nil, err
	}
	return map[string]any{"node_name": m.nodeName, "snapshot_name": name, "output": truncate(output, 8192)}, nil
}

// Only report the trial number and a fixed category. Child output can
// contain Kubernetes diagnostics that must never enter the action response.
func probeConformanceFailure(output string) (string, string) {
	for _, line := range strings.Split(output, "\n") {
		detail, ok := strings.CutPrefix(line, "K3s probe conformance failed on trial ")
		if !ok {
			continue
		}
		trial, reason, ok := strings.Cut(detail, "/10: ")
		n, err := strconv.Atoi(trial)
		if !ok || err != nil || n < 1 || n > 10 || strconv.Itoa(n) != trial {
			continue
		}
		switch {
		case strings.HasPrefix(reason, "replacement did not complete"):
			return trial, "startup_budget"
		case strings.HasPrefix(reason, "evidence reader did not start"):
			return trial, "reader_start"
		case strings.HasPrefix(reason, "cannot read startup evidence"):
			return trial, "reader_logs"
		case strings.HasPrefix(reason, "invalid startup sequence"):
			return trial, "probe_sequence"
		case strings.HasPrefix(reason, "unexpected restart count"), strings.HasPrefix(reason, "missing initial container"):
			return trial, "container_identity"
		}
		return trial, "trial"
	}
	return "unknown", "command"
}

func (m *manager) runK3sProbeConformance(ctx context.Context, expectedVersion string) (map[string]any, error) {
	if !k3sPattern.MatchString(expectedVersion) {
		return nil, errors.New("stable k3s_version is required")
	}
	versionOutput, err := run(ctx, "", "k3s", "--version")
	if err != nil {
		return nil, err
	}
	fields := strings.Fields(versionOutput)
	if len(fields) < 3 || fields[2] != expectedVersion {
		return nil, fmt.Errorf("running K3s version does not match target %s", expectedVersion)
	}
	scriptPath := filepath.Join(m.repoRoot, "Data", "Engine", "K3s", "cluster", "run-probe-conformance.sh")
	if info, err := os.Stat(scriptPath); err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("K3s probe conformance script is unavailable")
	}
	output, err := run(ctx, m.repoRoot, "/usr/bin/bash", scriptPath)
	if err != nil {
		trial, check := probeConformanceFailure(output)
		log.Printf("K3s probe conformance failed trial=%s check=%s", trial, check)
		return nil, err
	}
	resultPath := envDefault("BOREALIS_K3S_PROBE_CONFORMANCE_FILE", "/etc/rancher/k3s/borealis-probe-conformance.json")
	raw, err := os.ReadFile(resultPath)
	if err != nil {
		return nil, err
	}
	var result struct {
		ID         string `json:"id"`
		Status     string `json:"status"`
		K3sVersion string `json:"k3s_version"`
		Trials     int    `json:"trials"`
	}
	if json.Unmarshal(raw, &result) != nil || result.ID != "pod-restart-policy-liveness-delay-guard-v1" || result.Status != "passed" || result.K3sVersion != expectedVersion || result.Trials != 10 {
		return nil, errors.New("K3s probe conformance result does not match upgraded version")
	}
	return map[string]any{"node_name": m.nodeName, "k3s_version": expectedVersion, "probe_conformance": "passed", "output": truncate(output, 8192)}, nil
}

func memberRemovalFenceSystemctlArgs() []string {
	// Disable boot activation before managed etcd removal. Restart=no drop-in
	// makes member-removal exit final while leaving current process running.
	return []string{"disable", "k3s.service"}
}

func ensureMemberFenceDropInDirectory() error {
	directory := filepath.Dir(memberFenceDropIn)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return err
	}
	if err := os.Chown(directory, 0, 0); err != nil {
		return err
	}
	return os.Chmod(directory, 0o755)
}

func (m *manager) verifyReleaseRef(ctx context.Context, release, targetSHA string) error {
	if !validPinnedRelease(release, targetSHA) {
		return errors.New("release_tag and target_sha are required and must use fixed formats")
	}
	if err := validateRepositoryRoot(m.repoRoot); err != nil {
		return err
	}
	expectedOrigin := normalizeRemote(envDefault("BOREALIS_ENGINE_REPOSITORY_URL", "https://github.com/bunny-lab-io/Borealis.git"))
	origin, err := runGit(ctx, m.repoRoot, "remote", "get-url", "origin")
	if err != nil || normalizeRemote(origin) != expectedOrigin {
		return errors.New("origin does not match configured Borealis repository")
	}
	if snapshotReleasePattern.MatchString(release) {
		return m.verifyLocalDevelopmentRevision(ctx, release, targetSHA)
	}
	ref := "refs/tags/" + release
	if developmentReleasePattern.MatchString(release) {
		ref = targetSHA
		if _, err := runGit(ctx, m.repoRoot, "fetch", "--no-tags", "origin", targetSHA); err != nil {
			return err
		}
	} else if _, err := runGit(ctx, m.repoRoot, "fetch", "--no-tags", "origin", ref+":"+ref); err != nil {
		return err
	}
	resolved, err := runGit(ctx, m.repoRoot, "rev-parse", ref+"^{commit}")
	if err != nil || strings.ToLower(strings.TrimSpace(resolved)) != targetSHA {
		return errors.New("release reference does not resolve to pinned target SHA")
	}
	return nil
}

func validPinnedRelease(release, targetSHA string) bool {
	release = strings.TrimSpace(release)
	targetSHA = strings.ToLower(strings.TrimSpace(targetSHA))
	if !shaPattern.MatchString(targetSHA) {
		return false
	}
	if stableReleasePattern.MatchString(release) || qualificationReleasePattern.MatchString(release) {
		return true
	}
	return snapshotReleasePattern.MatchString(release) || developmentReleasePattern.MatchString(release) && release == "dev-"+targetSHA[:12]
}

func validReleaseName(release string) bool {
	release = strings.TrimSpace(release)
	return stableReleasePattern.MatchString(release) || qualificationReleasePattern.MatchString(release) || developmentReleasePattern.MatchString(release) || snapshotReleasePattern.MatchString(release)
}

func (m *manager) stagePinnedRelease(ctx context.Context, release, targetSHA string) (map[string]any, error) {
	if err := m.verifyReleaseRef(ctx, release, targetSHA); err != nil {
		return nil, err
	}
	stageRoot := filepath.Join(m.repoRoot, "Engine", "Releases", targetSHA)
	if info, err := os.Stat(stageRoot); err == nil && info.IsDir() {
		resolved, resolveErr := runGit(ctx, stageRoot, "rev-parse", "HEAD")
		if resolveErr != nil || strings.TrimSpace(resolved) != targetSHA {
			return nil, errors.New("existing staged release does not match pinned SHA")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect staged release: %w", err)
	} else {
		if err := os.MkdirAll(filepath.Dir(stageRoot), 0o750); err != nil {
			return nil, err
		}
		if _, err := runGit(ctx, m.repoRoot, "worktree", "add", "--detach", stageRoot, targetSHA); err != nil {
			return nil, err
		}
	}
	hmrSource := filepath.Join(m.repoRoot, "Engine", "Services", "webui-frontend", "data", "web-interface")
	if info, err := os.Stat(hmrSource); err == nil && info.IsDir() {
		preserveRoot := filepath.Join(m.repoRoot, "Engine", "HMR", time.Now().UTC().Format("20060102T150405Z")+"-"+targetSHA[:12])
		if err := os.MkdirAll(preserveRoot, 0o750); err != nil {
			return nil, err
		}
		if _, err := run(ctx, "", "/bin/cp", "-a", hmrSource, filepath.Join(preserveRoot, "web-interface")); err != nil {
			return nil, err
		}
	}
	return map[string]any{"release_tag": release, "revision": targetSHA, "staged_path": stageRoot}, nil
}

func (m *manager) redeployStagedRevision(ctx context.Context, targetSHA string) (map[string]any, error) {
	if !shaPattern.MatchString(targetSHA) {
		return nil, errors.New("target_sha is required and must be a lowercase commit SHA")
	}
	stageRoot := filepath.Join(m.repoRoot, "Engine", "Releases", targetSHA)
	resolved, err := runGit(ctx, stageRoot, "rev-parse", "HEAD")
	if err != nil || strings.TrimSpace(resolved) != targetSHA {
		return nil, errors.New("pinned staged worktree is unavailable")
	}
	enginePath := filepath.Join(stageRoot, "Engine.sh")
	engineEnv, err := m.engineChildEnvironment(stageRoot)
	if err != nil {
		return nil, err
	}
	engineEnv = append(stagedRedeployEnvironment(engineEnv, m.repoRoot),
		"/usr/bin/bash", enginePath, "--cluster-node-redeploy", "--revision", targetSHA,
	)
	output, err := run(ctx, stageRoot, "/usr/bin/env", engineEnv...)
	if err != nil {
		return nil, err
	}
	return map[string]any{"revision": targetSHA, "redeployed": true, "staged_path": stageRoot, "output": truncate(output, 8192)}, nil
}

func stagedRedeployEnvironment(base []string, repoRoot string) []string {
	return append(base,
		"BOREALIS_ENGINE_HOST_ROOT="+repoRoot,
		"BOREALIS_ENGINE_RUNTIME_ROOT="+filepath.Join(repoRoot, "Engine"),
		"BOREALIS_CLUSTER_DEPLOYMENT_MODE=candidate",
	)
}

func (m *manager) enrollCluster(ctx context.Context, params map[string]any, baselineSHA string) (map[string]any, error) {
	clusterVIP := strings.TrimSpace(fmt.Sprint(params["cluster_vip"]))
	clusterIP := net.ParseIP(clusterVIP)
	if clusterIP == nil || clusterIP.To4() == nil || !clusterIP.IsPrivate() {
		return nil, errors.New("private cluster_vip IPv4 value is required")
	}
	if !shaPattern.MatchString(baselineSHA) {
		return nil, errors.New("target_sha is required and must be a lowercase commit SHA")
	}
	if err := validateRepositoryRoot(m.repoRoot); err != nil {
		return nil, err
	}
	enginePath := filepath.Join(m.repoRoot, "Engine.sh")
	release := requiredRelease(params)
	if release != "" && !validPinnedRelease(release, baselineSHA) {
		return nil, errors.New("invalid conversion release binding")
	}
	requireArtifact := "0"
	if required, present := params["require_recovery_artifact"]; present {
		if required != true {
			return nil, errors.New("invalid recovery artifact requirement")
		}
		requireArtifact = "1"
	}
	output, err := run(ctx, m.repoRoot, "/usr/bin/env", "BOREALIS_CLUSTER_PUBLISHED_RELEASE="+release, "BOREALIS_CLUSTER_ENROLL_OPERATION=1", "BOREALIS_CLUSTER_BASELINE_SHA="+baselineSHA, "BOREALIS_CLUSTER_REQUIRE_RECOVERY_ARTIFACT="+requireArtifact, "/usr/bin/bash", enginePath, "--cluster-enable", "--cluster-vip", clusterVIP)
	if err != nil {
		return nil, err
	}
	return map[string]any{"node_name": m.nodeName, "cluster_vip": clusterVIP, "enrolled": true, "output": truncate(output, 8192)}, nil
}

func (m *manager) status(ctx context.Context) (map[string]any, error) {
	revision, revisionErr := runGit(ctx, m.repoRoot, "rev-parse", "HEAD")
	branch, _ := runGit(ctx, m.repoRoot, "branch", "--show-current")
	dirty, dirtyErr := runGit(ctx, m.repoRoot, "status", "--porcelain", "--untracked-files=normal")
	nodeJSON, nodeErr := run(ctx, "", "k3s", "kubectl", "get", "node", m.nodeName, "-o", "json")
	managerRevision := ""
	if raw, err := os.ReadFile(defaultRevisionPath); err == nil && shaPattern.MatchString(strings.TrimSpace(string(raw))) {
		managerRevision = strings.TrimSpace(string(raw))
	}
	return map[string]any{
		"node_name":          m.nodeName,
		"manager_revision":   managerRevision,
		"architecture":       runtime.GOARCH,
		"revision":           strings.TrimSpace(revision),
		"branch":             strings.TrimSpace(branch),
		"worktree_clean":     dirtyErr == nil && strings.TrimSpace(dirty) == "",
		"git_available":      revisionErr == nil,
		"k3s_node_available": nodeErr == nil && strings.TrimSpace(nodeJSON) != "",
	}, nil
}

func activateUpdate(args []string) {
	flags := flag.NewFlagSet("activate-update", flag.ExitOnError)
	targetSHA := flags.String("target-sha", "", "Pinned lowercase commit SHA")
	sourceRootFlag := flags.String("source-root", "", "Pinned release worktree root")
	candidate := flags.String("development-candidate", "", "Exact local development candidate")
	_ = flags.Parse(args)
	if os.Geteuid() != 0 {
		fatalf("activate-update requires root")
	}
	revision := strings.ToLower(strings.TrimSpace(*targetSHA))
	if !shaPattern.MatchString(revision) {
		fatalf("activate-update requires --target-sha with lowercase 40-character commit SHA")
	}
	sourceRoot, err := filepath.Abs(filepath.Clean(strings.TrimSpace(*sourceRootFlag)))
	if err != nil || !filepath.IsAbs(sourceRoot) || validateRepositoryRoot(sourceRoot) != nil {
		fatalf("activate-update requires safe --source-root worktree")
	}
	resolved, err := runGit(context.Background(), sourceRoot, "rev-parse", "HEAD")
	if err != nil || strings.ToLower(strings.TrimSpace(resolved)) != revision {
		fatalf("activate-update source worktree does not match target SHA")
	}
	nodeName, err := os.Hostname()
	nodeName = strings.ToLower(strings.TrimSpace(nodeName))
	if err != nil || !nodePattern.MatchString(nodeName) {
		fatalf("activate-update could not resolve valid local node name")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	if err := activateNodeManagerFiles(ctx, nodeName, revision, sourceRoot, *candidate); err != nil {
		fatalf("activate-update: %v", err)
	}
	fmt.Printf("{\"node_name\":%q,\"manager_revision\":%q,\"activated\":true}\n", nodeName, revision)
}

func activateNodeManagerFiles(ctx context.Context, nodeName, revision, sourceRoot, candidate string) error {
	var stagedBinary, serviceSource string
	if candidate == "" {
		executable, err := os.Executable()
		stagedBinary = filepath.Join(sourceRoot, "Data", "Engine", "Containers", "api-backend", "dist", "borealis-node-manager")
		runningInfo, runningErr := os.Stat(executable)
		stagedInfo, stagedErr := os.Stat(stagedBinary)
		if err != nil || runningErr != nil || stagedErr != nil || !os.SameFile(runningInfo, stagedInfo) {
			return errors.New("activate-update must run target worktree node-manager binary")
		}
		serviceSource = filepath.Join(sourceRoot, "Data", "Engine", "K3s", "cluster", "node-manager.service")
		if info, statErr := os.Stat(serviceSource); statErr != nil || !info.Mode().IsRegular() {
			return errors.New("activate-update target service unit is unavailable")
		}
	} else {
		installed, err := os.Stat("/usr/local/sbin/borealis-node-manager")
		running, procErr := os.Stat("/proc/self/exe")
		if err != nil || procErr != nil || !os.SameFile(installed, running) {
			return errors.New("development activation requires the installed node-manager")
		}
		catalog, manifest, err := developmentHelperManifest(candidate, revision)
		if err != nil {
			return err
		}
		parent := os.Getenv("BOREALIS_ENGINE_DEVELOPMENT_CANDIDATES")
		if _, err = catalog.MemberImageManifest(parent, "/etc/borealis"); err != nil {
			return err
		}
		archive, err := catalog.OpenAsset(parent, clusterbootstrap.BundleName)
		if err != nil {
			return err
		}
		defer archive.Close()
		// Use the normal byte/inode reservation and verified Git tree. The serving
		// checkout may contain a dist binary from an entirely different build.
		bundle, err := clusterbootstrap.Stage(ctx, "/var/tmp", manifest, archive, "")
		if err != nil {
			return err
		}
		defer bundle.Close()
		stagedBinary = bundle.ManagerPath()
		serviceSource = filepath.Join(bundle.SourcePath(), "Data", "Engine", "K3s", "cluster", "node-manager.service")
	}
	if err := waitForNodeActionIdle(ctx, nodeName); err != nil {
		return fmt.Errorf("wait for node action idle: %w", err)
	}
	head, err := runGit(ctx, sourceRoot, "rev-parse", "HEAD")
	if err != nil || strings.TrimSpace(head) != revision {
		return errors.New("activation worktree moved while waiting for node actions")
	}
	if candidate != "" {
		marker, err := os.ReadFile(filepath.Join("/etc/borealis", "staged-"+candidate))
		if err != nil || strings.TrimSpace(string(marker)) != revision {
			return errors.New("development staging revision changed before activation")
		}
	}
	binary, err := os.ReadFile(stagedBinary)
	if err != nil {
		return fmt.Errorf("read target node-manager binary: %w", err)
	}
	if err := replaceExecutable("/usr/local/sbin/borealis-node-manager", binary); err != nil {
		return fmt.Errorf("install target node-manager binary: %w", err)
	}
	if err := ensureMemberFenceDropInDirectory(); err != nil {
		return fmt.Errorf("prepare member-removal systemd drop-in directory: %w", err)
	}
	if _, err := run(ctx, "", "install", "-m", "0644", "-o", "root", "-g", "root", serviceSource, "/etc/systemd/system/"+defaultServiceName); err != nil {
		return fmt.Errorf("install target node-manager service unit: %w", err)
	}
	if _, err := run(ctx, "", "systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("reload target node-manager service unit: %w", err)
	}
	if _, err := run(ctx, "", "systemctl", "enable", defaultServiceName); err != nil {
		return fmt.Errorf("enable target node-manager service: %w", err)
	}
	if _, err := run(ctx, "", "systemctl", "restart", defaultServiceName); err != nil {
		return fmt.Errorf("restart node-manager service: %w", err)
	}
	if err := waitForActiveNodeManagerExecutable(ctx, defaultServiceName, "/usr/local/sbin/borealis-node-manager", defaultSocketPath); err != nil {
		return fmt.Errorf("verify refreshed node-manager service: %w", err)
	}
	if err := replaceSecureConfig(defaultRevisionPath, []byte(revision+"\n")); err != nil {
		return fmt.Errorf("record node-manager revision: %w", err)
	}
	return nil
}

func waitForNodeActionIdle(ctx context.Context, nodeName string) error {
	return waitForNodeActionIdleWithInterval(ctx, nodeName, time.Second)
}

func waitForNodeActionIdleWithInterval(ctx context.Context, nodeName string, interval time.Duration) error {
	selector := "app.kubernetes.io/name=borealis-node-action"
	idleObservations := 0
	for {
		raw, err := run(ctx, "", "k3s", "kubectl", "-n", "borealis", "get", "pods", "-l", selector, "--field-selector", "spec.nodeName="+nodeName, "-o", "json")
		if err == nil {
			active, decodeErr := nodeActionPodsActive([]byte(raw))
			if decodeErr != nil {
				return decodeErr
			}
			if !active {
				idleObservations++
				if idleObservations >= 2 {
					return nil
				}
			} else {
				idleObservations = 0
			}
		} else {
			idleObservations = 0
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

func nodeActionPodsActive(raw []byte) (bool, error) {
	var payload struct {
		Items []struct {
			Status struct {
				Phase string `json:"phase"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return false, fmt.Errorf("decode node action pods: %w", err)
	}
	for _, item := range payload.Items {
		switch strings.TrimSpace(item.Status.Phase) {
		case "Succeeded", "Failed":
			continue
		default:
			return true, nil
		}
	}
	return false, nil
}

func waitForActiveNodeManagerExecutable(ctx context.Context, serviceName, executablePath, socketPath string) error {
	for {
		pidText, err := run(ctx, "", "systemctl", "show", "--property=MainPID", "--value", serviceName)
		pid, parseErr := strconv.Atoi(strings.TrimSpace(pidText))
		installed, installedErr := os.Stat(executablePath)
		running, runningErr := os.Stat(filepath.Join("/proc", strconv.Itoa(pid), "exe"))
		socket, socketErr := os.Stat(socketPath)
		if err == nil && parseErr == nil && pid > 0 && installedErr == nil && runningErr == nil && os.SameFile(installed, running) && socketErr == nil && socket.Mode()&os.ModeSocket != 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (m *manager) setApplicationState(ctx context.Context, state, reason string) (map[string]any, error) {
	if state != "active" && state != "drained" {
		return nil, errors.New("invalid application state")
	}
	if state == "drained" {
		if _, err := m.setNodeLabel(ctx, "borealis.io/application-state", state); err != nil {
			return nil, err
		}
		if err := persistJoinedK3sRuntimeLabels(k3sJoinConfigPath, state); err != nil {
			return nil, err
		}
	}
	if err := m.scaleNodeApplications(ctx, state); err != nil {
		return nil, err
	}
	if state == "active" {
		if _, err := m.setNodeLabel(ctx, "borealis.io/application-state", state); err != nil {
			return nil, err
		}
		if err := persistJoinedK3sRuntimeLabels(k3sJoinConfigPath, state); err != nil {
			return nil, err
		}
	}
	annotation := "borealis.io/drain-reason-"
	if reason != "" {
		annotation = "borealis.io/drain-reason=" + reason
	}
	if _, err := run(ctx, "", "k3s", "kubectl", "annotate", "node", m.nodeName, annotation, "--overwrite"); err != nil {
		return nil, err
	}
	return map[string]any{"node_name": m.nodeName, "application_state": state, "reason": reason}, nil
}

func persistJoinedK3sRuntimeLabels(path, applicationState string) error {
	if applicationState != "active" && applicationState != "drained" {
		return errors.New("invalid persistent application state")
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		// Foundational node does not use joined-server configuration.
		return nil
	}
	if err != nil {
		return err
	}
	updated, err := joinedK3sRuntimeLabels(raw, applicationState)
	if err != nil {
		return err
	}
	return replaceSecureConfig(path, updated)
}

func joinedK3sRuntimeLabels(raw []byte, applicationState string) ([]byte, error) {
	eligible := strconv.FormatBool(applicationState == "active")
	updates := map[string]string{
		"borealis.io/application-state":         applicationState,
		"borealis.io/control-plane-eligible":    eligible,
		"borealis.io/edge-eligible":             eligible,
		"borealis.io/scheduler-eligible":        eligible,
		"borealis.io/postgres-primary-eligible": eligible,
	}
	lines := strings.Split(string(raw), "\n")
	seen := make(map[string]int, len(updates))
	for index, line := range lines {
		trimmed := strings.TrimSpace(line)
		for key, value := range updates {
			prefix := "- " + key + "="
			if !strings.HasPrefix(trimmed, prefix) {
				continue
			}
			indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
			lines[index] = indent + prefix + value
			seen[key]++
		}
	}
	for key := range updates {
		if key == "borealis.io/control-plane-eligible" && seen[key] == 0 {
			var err error
			lines, err = insertJoinedK3sNodeLabel(lines, key, updates[key])
			if err != nil {
				return nil, err
			}
			continue
		}
		if seen[key] != 1 {
			return nil, fmt.Errorf("joined K3s config must contain exactly one %s label", key)
		}
	}
	return []byte(strings.Join(lines, "\n")), nil
}

func insertJoinedK3sNodeLabel(lines []string, key, value string) ([]string, error) {
	nodeLabelIndex := -1
	itemIndent := ""
	insertIndex := len(lines)
	for index, line := range lines {
		if strings.TrimSpace(line) == "node-label:" {
			if nodeLabelIndex >= 0 {
				return nil, errors.New("joined K3s config contains duplicate node-label blocks")
			}
			nodeLabelIndex = index
			continue
		}
		if nodeLabelIndex < 0 || index <= nodeLabelIndex {
			continue
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
		if len(indent) == 0 {
			insertIndex = index
			break
		}
		if strings.HasPrefix(trimmed, "- ") && itemIndent == "" {
			itemIndent = indent
		}
	}
	if nodeLabelIndex < 0 || itemIndent == "" {
		return nil, errors.New("joined K3s config lacks valid node-label list")
	}
	line := itemIndent + "- " + key + "=" + value
	lines = append(lines, "")
	copy(lines[insertIndex+1:], lines[insertIndex:])
	lines[insertIndex] = line
	return lines, nil
}

func replaceSecureConfig(destination string, content []byte) error {
	temporary, err := os.CreateTemp(filepath.Dir(destination), ".borealis-k3s-config-*")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(0o600); err != nil {
		temporary.Close()
		return err
	}
	if _, err := temporary.Write(content); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporaryPath, destination)
}

func (m *manager) prepareApplicationRestore(ctx context.Context) (map[string]any, error) {
	node, err := run(ctx, "", "k3s", "kubectl", "get", "node", m.nodeName, "-o", "json")
	if err != nil {
		return nil, err
	}
	applicationState := nodeLabelValue([]byte(node), "borealis.io/application-state")
	if applicationState != "drained" && applicationState != "active" {
		return nil, errors.New("application restore requires node to remain drained")
	}
	if err := m.scaleNodeApplications(ctx, "active"); err != nil {
		return nil, err
	}
	return map[string]any{
		"node_name": m.nodeName, "application_state": applicationState,
		"workloads_prepared": true, "already_active": applicationState == "active",
	}, nil
}

func (m *manager) scaleNodeApplications(ctx context.Context, state string) error {
	deploymentsJSON, err := run(ctx, "", "k3s", "kubectl", "-n", "borealis", "get", "deployments", "-l", "borealis.io/engine-node="+m.nodeName+",borealis.io/node-workload=true", "-o", "json")
	if err != nil {
		return err
	}
	var deployments struct {
		Items []struct {
			Metadata struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(deploymentsJSON), &deployments); err != nil {
		return fmt.Errorf("decode node deployments: %w", err)
	}
	replicas := "1"
	if state == "drained" {
		replicas = "0"
	}
	scalable := map[string]bool{
		"api-backend": true, "job-scheduler": true, "remote-desktop-guacd": true,
		"traefik-edge": true, "webui-frontend": true,
	}
	scaled := make([]string, 0, len(deployments.Items))
	for _, deployment := range deployments.Items {
		if !scalable[deployment.Metadata.Labels["app.kubernetes.io/name"]] {
			continue
		}
		if !nodePattern.MatchString(deployment.Metadata.Name) {
			return errors.New("node workload deployment name is invalid")
		}
		if _, err := run(ctx, "", "k3s", "kubectl", "-n", "borealis", "scale", "deployment/"+deployment.Metadata.Name, "--replicas="+replicas); err != nil {
			return err
		}
		scaled = append(scaled, deployment.Metadata.Name)
	}
	if state == "active" {
		for _, name := range scaled {
			if _, err := run(ctx, "", "k3s", "kubectl", "-n", "borealis", "rollout", "status", "deployment/"+name, "--timeout=10m"); err != nil {
				return err
			}
		}
	}
	if state == "drained" {
		_, err = run(ctx, "", "k3s", "kubectl", "-n", "borealis", "delete", "pods", "-l", "app.kubernetes.io/name=site-worker", "--field-selector", "spec.nodeName="+m.nodeName, "--grace-period=60", "--ignore-not-found=true")
		if err != nil {
			return err
		}
	}
	return nil
}

func (m *manager) setNodeLabel(ctx context.Context, key, value string) (map[string]any, error) {
	if _, err := run(ctx, "", "k3s", "kubectl", "label", "node", m.nodeName, key+"="+value, "--overwrite"); err != nil {
		return nil, err
	}
	if key == "borealis.io/edge-eligible" {
		// WireGuard control stays present on every active node. Cluster Virtual IP
		// ownership gates shared interface activation inside controller.
		if err := m.scaleNamedNodeWorkload(ctx, "wireguard-tunnel", "1"); err != nil {
			return nil, err
		}
	}
	return map[string]any{"node_name": m.nodeName, "label": key, "value": value}, nil
}

func (m *manager) reconcileVIPPlacement(ctx context.Context) (map[string]any, error) {
	raw, err := run(ctx, "", "k3s", "kubectl", "get", "nodes", "-l", "borealis.io/engine-node=true", "-o", "json")
	if err != nil {
		return nil, err
	}
	eligibility, err := clusterVIPEligibilityByNode([]byte(raw))
	if err != nil {
		return nil, err
	}
	nodeNames := make([]string, 0, len(eligibility))
	for nodeName := range eligibility {
		nodeNames = append(nodeNames, nodeName)
	}
	sort.Strings(nodeNames)
	for _, nodeName := range nodeNames {
		if _, err := run(ctx, "", "k3s", "kubectl", "label", "node", nodeName, "borealis.io/control-plane-eligible="+eligibility[nodeName], "--overwrite"); err != nil {
			return nil, err
		}
		if _, err := run(ctx, "", "k3s", "kubectl", "label", "node", nodeName, "borealis.io/edge-eligible="+eligibility[nodeName], "--overwrite"); err != nil {
			return nil, err
		}
	}
	selectorPatch := `{"spec":{"template":{"spec":{"nodeSelector":{"borealis.io/control-plane-eligible":"true","borealis.io/edge-eligible":"true"}}}}}`
	if _, err := run(ctx, "", "k3s", "kubectl", "-n", "kube-system", "patch", "daemonset/kube-vip-borealis-cluster", "--type=merge", "-p", selectorPatch); err != nil {
		return nil, err
	}
	if _, err := run(ctx, "", "k3s", "kubectl", "-n", "kube-system", "rollout", "status", "daemonset/kube-vip-borealis-cluster", "--timeout=3m"); err != nil {
		return nil, err
	}
	return map[string]any{"nodes": nodeNames, "cluster_vip_selector": "control-plane-eligible=true,edge-eligible=true"}, nil
}

func clusterVIPEligibilityByNode(raw []byte) (map[string]string, error) {
	var payload struct {
		Items []struct {
			Metadata struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("decode Engine node eligibility: %w", err)
	}
	if len(payload.Items) == 0 {
		return nil, errors.New("no Engine nodes available for Cluster Virtual IP placement")
	}
	result := make(map[string]string, len(payload.Items))
	for _, item := range payload.Items {
		nodeName := strings.TrimSpace(item.Metadata.Name)
		if !nodePattern.MatchString(nodeName) || !strings.EqualFold(strings.TrimSpace(item.Metadata.Labels["borealis.io/engine-node"]), "true") {
			return nil, fmt.Errorf("invalid Engine node identity %q", nodeName)
		}
		applicationState := strings.TrimSpace(item.Metadata.Labels["borealis.io/application-state"])
		if applicationState != "active" && applicationState != "drained" {
			return nil, fmt.Errorf("Engine node %s has invalid application state %q", nodeName, applicationState)
		}
		result[nodeName] = strconv.FormatBool(applicationState == "active")
	}
	return result, nil
}

func (m *manager) scaleNamedNodeWorkload(ctx context.Context, appName, replicas string) error {
	payload, err := run(ctx, "", "k3s", "kubectl", "-n", "borealis", "get", "deployments", "-l", "borealis.io/engine-node="+m.nodeName+",borealis.io/node-workload=true,app.kubernetes.io/name="+appName, "-o", "json")
	if err != nil {
		return err
	}
	var deployments struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(payload), &deployments); err != nil {
		return fmt.Errorf("decode %s node workload: %w", appName, err)
	}
	if len(deployments.Items) != 1 || !nodePattern.MatchString(deployments.Items[0].Metadata.Name) {
		return fmt.Errorf("expected one valid %s workload on node", appName)
	}
	_, err = run(ctx, "", "k3s", "kubectl", "-n", "borealis", "scale", "deployment/"+deployments.Items[0].Metadata.Name, "--replicas="+replicas)
	return err
}

func (m *manager) fetchRelease(ctx context.Context, release, targetSHA string) (map[string]any, error) {
	result, err := m.preflightRelease(ctx, release, targetSHA)
	if err != nil {
		return nil, err
	}
	if _, err := runGit(ctx, m.repoRoot, "merge", "--ff-only", targetSHA); err != nil {
		return nil, err
	}
	result["fast_forwarded"] = true
	return result, nil
}

func (m *manager) preflightRelease(ctx context.Context, release, targetSHA string) (map[string]any, error) {
	if err := m.verifyReleaseRef(ctx, release, targetSHA); err != nil {
		return nil, err
	}
	dirty, err := runGit(ctx, m.repoRoot, "status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(dirty) != "" {
		return nil, errors.New("worktree is not clean; refusing stash, reset, or checkout")
	}
	head, err := runGit(ctx, m.repoRoot, "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	head = strings.TrimSpace(head)
	if _, err := runGit(ctx, m.repoRoot, "merge-base", "--is-ancestor", head, targetSHA); err != nil {
		if snapshotReleasePattern.MatchString(release) {
			return nil, errors.New("development upgrade lacks local fast-forward proof")
		}
		shallow, shallowErr := runGit(ctx, m.repoRoot, "rev-parse", "--is-shallow-repository")
		if shallowErr != nil || strings.TrimSpace(shallow) != "true" {
			return nil, errors.New("target is not a fast-forward descendant")
		}
		origin, originErr := runGit(ctx, m.repoRoot, "remote", "get-url", "origin")
		if originErr != nil || normalizeRemote(origin) != normalizeRemote(envDefault("BOREALIS_ENGINE_REPOSITORY_URL", "https://github.com/bunny-lab-io/Borealis.git")) {
			return nil, errors.New("origin does not match configured Borealis repository")
		}
		// A prior shallow boundary can hide even a fetched target's ancestry.
		// Fetch only that pinned history once, within the existing action bound.
		if _, err := runGit(ctx, m.repoRoot, "fetch", "--no-tags", "--unshallow", "origin", targetSHA); err != nil {
			return nil, err
		}
		if _, err := runGit(ctx, m.repoRoot, "merge-base", "--is-ancestor", head, targetSHA); err != nil {
			return nil, errors.New("target is not a fast-forward descendant")
		}
		current, headErr := runGit(ctx, m.repoRoot, "rev-parse", "HEAD")
		dirty, statusErr := runGit(ctx, m.repoRoot, "status", "--porcelain", "--untracked-files=normal")
		if headErr != nil || statusErr != nil || strings.TrimSpace(current) != head || strings.TrimSpace(dirty) != "" {
			return nil, errors.New("worktree changed while fetching pinned ancestry; refusing checkout or mutation")
		}
	}
	return map[string]any{"release_tag": release, "revision": targetSHA, "worktree_clean": true, "fast_forward": true}, nil
}

func (m *manager) redeployRevision(ctx context.Context, targetSHA, snapshot string, prepared *clusterbootstrap.PreparedAdmissionRequest) (map[string]any, error) {
	// The prepared selector may originate only in the guarded call below,
	// never from an inherited service environment.
	if _, supplied := os.LookupEnv("BOREALIS_C2_PREPARED_MEMBER"); supplied {
		return nil, errPreparedAdmission
	}
	var preparedManifestSHA string
	if prepared != nil {
		preparedManifestSHA = prepared.Receipt.RuntimeManifestSHA256
		if snapshot != "" || preparedManifestSHA == "" || prepared.Expected.Source.SourceSHA != targetSHA || prepared.Action != "RedeployRevision" {
			return nil, errPreparedAdmission
		}
	}
	if !shaPattern.MatchString(targetSHA) {
		return nil, errors.New("target_sha is required and must be a lowercase commit SHA")
	}
	current, err := runGit(ctx, m.repoRoot, "rev-parse", "HEAD")
	if err != nil || strings.ToLower(strings.TrimSpace(current)) != targetSHA {
		return nil, errors.New("worktree HEAD does not match requested revision")
	}
	enginePath := filepath.Join(m.repoRoot, "Engine.sh")
	if info, err := os.Stat(enginePath); err != nil || info.Mode().IsRegular() == false {
		return nil, errors.New("Engine.sh missing from repository root")
	}
	engineEnv, err := m.engineChildEnvironment(m.repoRoot)
	if err != nil {
		return nil, err
	}
	if clusterbootstrap.PrivateInitialization && prepared != nil {
		selector, err := m.preparedSelector(ctx, *prepared)
		if err != nil {
			return nil, err
		}
		engineEnv = append(engineEnv, selector)
	}
	if snapshot != "" {
		if _, err := m.developmentMemberManifest(ctx, snapshot, targetSHA, false); err != nil {
			return nil, err
		}
		_, helper, err := developmentHelperManifest(snapshot, targetSHA)
		if err != nil {
			return nil, err
		}
		engineEnv = append(engineEnv, "BOREALIS_CLUSTER_SNAPSHOT_CANDIDATE="+snapshot, "BOREALIS_CLUSTER_SNAPSHOT_MANAGER_SHA256="+helper.ManagerSHA256())
		if clusterbootstrap.PrivateInitialization && preparedManifestSHA == "" {
			selector, err := m.directSelector(ctx)
			if err != nil {
				return nil, err
			}
			if selector != "" {
				engineEnv = append(engineEnv, selector)
			}
		}
	}
	engineEnv = append(engineEnv,
		"BOREALIS_CLUSTER_DEPLOYMENT_MODE=candidate",
		"/usr/bin/bash", enginePath, "--cluster-node-redeploy", "--revision", targetSHA,
	)
	if preparedManifestSHA != "" {
		engineEnv = append(engineEnv, preparedManifestSHA)
	}
	output, err := run(ctx, m.repoRoot, "/usr/bin/env", engineEnv...)
	if err != nil {
		return nil, err
	}
	return map[string]any{"revision": targetSHA, "redeployed": true, "output": truncate(output, 8192)}, nil
}

func (m *manager) stageRevisionImages(ctx context.Context, targetSHA, snapshot, release string) (map[string]any, error) {
	if !shaPattern.MatchString(targetSHA) {
		return nil, errors.New("target_sha is required and must be a lowercase commit SHA")
	}
	current, err := runGit(ctx, m.repoRoot, "rev-parse", "HEAD")
	if err != nil || strings.ToLower(strings.TrimSpace(current)) != targetSHA {
		return nil, errors.New("worktree HEAD does not match requested revision")
	}
	enginePath := filepath.Join(m.repoRoot, "Engine.sh")
	if info, statErr := os.Stat(enginePath); statErr != nil || !info.Mode().IsRegular() {
		return nil, errors.New("Engine.sh missing from repository root")
	}
	engineEnv, err := m.engineChildEnvironment(m.repoRoot)
	if err != nil {
		return nil, err
	}
	if release != "" {
		if !validPinnedRelease(release, targetSHA) {
			return nil, errors.New("invalid image staging release binding")
		}
		engineEnv = append(engineEnv, "BOREALIS_CLUSTER_PUBLISHED_RELEASE="+release)
	}
	if snapshot != "" {
		if _, err := m.developmentMemberManifest(ctx, snapshot, targetSHA, true); err != nil {
			return nil, err
		}
		engineEnv = append(engineEnv, "BOREALIS_CLUSTER_SNAPSHOT_CANDIDATE="+snapshot)
	}
	engineEnv = append(engineEnv,
		"/usr/bin/bash", enginePath, "--cluster-stage-revision", "--revision", targetSHA,
	)
	output, err := run(ctx, m.repoRoot, "/usr/bin/env", engineEnv...)
	if err != nil {
		return nil, err
	}
	return map[string]any{"revision": targetSHA, "images_staged": true, "output": truncate(output, 8192)}, nil
}

func (m *manager) runSchemaPhase(ctx context.Context, phase, targetSHA, snapshot string) (map[string]any, error) {
	if phase != "expand" && phase != "finalize" {
		return nil, errors.New("schema_phase must be expand or finalize")
	}
	if !shaPattern.MatchString(targetSHA) {
		return nil, errors.New("target_sha is required and must be a lowercase commit SHA")
	}
	current, err := runGit(ctx, m.repoRoot, "rev-parse", "HEAD")
	if err != nil || strings.ToLower(strings.TrimSpace(current)) != targetSHA {
		return nil, errors.New("worktree HEAD does not match schema phase revision")
	}
	enginePath := filepath.Join(m.repoRoot, "Engine.sh")
	if info, statErr := os.Stat(enginePath); statErr != nil || !info.Mode().IsRegular() {
		return nil, errors.New("Engine.sh missing from repository root")
	}
	engineEnv, err := m.engineChildEnvironment(m.repoRoot)
	if err != nil {
		return nil, err
	}
	if snapshot != "" {
		if _, err := m.developmentMemberManifest(ctx, snapshot, targetSHA, false); err != nil {
			return nil, err
		}
		engineEnv = append(engineEnv, "BOREALIS_CLUSTER_SNAPSHOT_CANDIDATE="+snapshot)
	}
	engineEnv = append(engineEnv,
		"/usr/bin/bash", enginePath,
		"--cluster-schema-phase", "--schema-phase", phase, "--revision", targetSHA,
	)
	output, err := run(ctx, m.repoRoot, "/usr/bin/env", engineEnv...)
	if err != nil {
		return nil, err
	}
	return map[string]any{"revision": targetSHA, "schema_phase": phase, "completed": true, "output": truncate(output, 8192)}, nil
}

func gitSafeDirectoryEnvironment(repoRoot string) []string {
	return []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=safe.directory",
		"GIT_CONFIG_VALUE_0=" + repoRoot,
	}
}

func (m *manager) engineChildEnvironment(gitRoot string) ([]string, error) {
	home := filepath.Join(m.repoRoot, "Engine", "Deploy", "node-manager-home")
	if err := ensureSecureDirectory(home); err != nil {
		return nil, fmt.Errorf("prepare Engine child home: %w", err)
	}
	return append(gitSafeDirectoryEnvironment(gitRoot),
		"HOME="+home,
		"XDG_CACHE_HOME="+filepath.Join(home, ".cache"),
	), nil
}

func (m *manager) promoteCandidate(ctx context.Context, targetSHA, snapshot string) (map[string]any, error) {
	if !shaPattern.MatchString(targetSHA) {
		return nil, errors.New("target_sha is required and must be a lowercase commit SHA")
	}
	reconciler := filepath.Join(m.repoRoot, "Data", "Engine", "K3s", "cluster", "reconcile-node-workloads.py")
	imageManifest := filepath.Join(m.repoRoot, "Engine", "Deploy", "image-manifest.json")
	if snapshot != "" {
		manifest, err := m.developmentMemberManifest(ctx, snapshot, targetSHA, false)
		if err != nil {
			return nil, err
		}
		_, bootstrap, err := developmentHelperManifest(snapshot, targetSHA)
		if err != nil {
			return nil, err
		}
		if err := verifyServingDevelopmentHelper("/proc/self/exe", "/usr/local/sbin/borealis-node-manager", defaultRevisionPath, bootstrap.ManagerSHA256(), targetSHA); err != nil {
			return nil, err
		}
		imageManifest = manifest
	}
	if info, err := os.Stat(reconciler); err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("cluster workload reconciler is unavailable")
	}
	var output string
	promote := func() error {
		var err error
		args := []string{reconciler, "--node", m.nodeName, "--revision", targetSHA, "--image-manifest", imageManifest, "--promote-candidate", "--reconcile-route-image"}
		if ctx.Value(preparedAdmissionCheckKey{}) != nil {
			args = append(args, "--admission")
		}
		if snapshot != "" || ctx.Value(preparedAdmissionCheckKey{}) != nil {
			args = append(args, "--verify-running-images")
		}
		if clusterbootstrap.PrivateInitialization && snapshot != "" && ctx.Value(preparedAdmissionCheckKey{}) == nil {
			selector, e := m.directSelector(ctx)
			if e != nil {
				return e
			}
			if selector != "" {
				output, err = run(ctx, m.repoRoot, "/usr/bin/env", append([]string{selector, "/usr/bin/python3"}, args...)...)
				return err
			}
		}
		output, err = run(ctx, m.repoRoot, "/usr/bin/python3", args...)
		return err
	}
	var err error
	if snapshot == "" {
		err = promote()
	} else {
		err = promoteDevelopmentGeneration(ctx, filepath.Join(m.repoRoot, "Engine", "Deploy"), imageManifest, promote)
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"revision": targetSHA, "promoted": true, "output": truncate(output, 8192)}, nil
}

func (m *manager) inspectCandidateHealth(ctx context.Context) (map[string]any, error) {
	selector := "borealis.io/engine-node=" + m.nodeName + "," + "borealis.io/update-candidate=true"
	deployments, deploymentErr := run(ctx, "", "k3s", "kubectl", "-n", "borealis", "get", "deployments", "-l", selector, "-o", "json")
	pods, podErr := run(ctx, "", "k3s", "kubectl", "-n", "borealis", "get", "pods", "-l", selector, "-o", "json")
	endpoints, endpointErr := run(ctx, "", "k3s", "kubectl", "-n", "borealis", "get", "endpointslices", "-l", "kubernetes.io/service-name=api-backend", "-o", "json")
	if deploymentErr != nil || podErr != nil || endpointErr != nil {
		return nil, errors.New("candidate workload or endpoint health inspection failed")
	}
	workloads, allReady, err := readyCandidateWorkloads([]byte(deployments))
	if err != nil {
		return nil, err
	}
	if !allReady || !workloads["api-backend-candidate"] || !workloads["job-scheduler-candidate"] {
		return nil, errors.New("required candidate workloads are not ready")
	}
	address, port, err := readyCandidateAPIEndpoint([]byte(pods))
	if err != nil {
		return nil, err
	}
	if endpointSliceContainsAddress([]byte(endpoints), address) {
		return nil, errors.New("candidate API endpoint entered shared Service before promotion")
	}
	for _, path := range []string{"/startup", "/ready", "/live"} {
		if err := probeHTTP(ctx, address, port, path); err != nil {
			return nil, fmt.Errorf("candidate API probe %s failed: %w", path, err)
		}
	}
	if err := probeHTTPExpectedStatus(ctx, address, port, http.MethodPost, "/api/agent/heartbeat", http.StatusUnauthorized); err != nil {
		return nil, fmt.Errorf("candidate Agent API path probe failed: %w", err)
	}
	return map[string]any{"node_name": m.nodeName, "candidate_isolated": true, "candidate_address": address, "agent_path": "passed", "workloads": workloads}, nil
}

// Only a fixed check name is safe for admission diagnostics. Command output,
// endpoint addresses and HTTP error strings must never enter that journal.
type healthInspectionError struct {
	check string
	cause error
}

func (e *healthInspectionError) Error() string { return e.cause.Error() }
func (e *healthInspectionError) Unwrap() error { return e.cause }

func (m *manager) inspectHealth(ctx context.Context) (map[string]any, error) {
	fail := func(check string, err error) (map[string]any, error) { return nil, &healthInspectionError{check, err} }
	node, err := run(ctx, "", "k3s", "kubectl", "get", "node", m.nodeName, "-o", "json")
	if err != nil {
		return fail("read_node", errors.New("K3s node health inspection failed"))
	}
	if !nodeReady([]byte(node)) {
		return fail("node_ready", errors.New("K3s node Ready condition is not true"))
	}
	deployments, err := run(ctx, "", "k3s", "kubectl", "-n", "borealis", "get", "deployments", "-l", "borealis.io/engine-node="+m.nodeName+",borealis.io/node-workload=true", "-o", "json")
	if err != nil {
		return fail("read_deployments", errors.New("K3s deployments health inspection failed"))
	}
	workloads, err := readyNodeWorkloads([]byte(deployments))
	if err != nil {
		return fail("deployment_status", err)
	}
	endpoints, err := run(ctx, "", "k3s", "kubectl", "-n", "borealis", "get", "endpointslices", "-l", "kubernetes.io/service-name=api-backend", "-o", "json")
	if err != nil {
		return fail("read_endpoints", errors.New("K3s endpoints health inspection failed"))
	}
	directAddress, directPort, err := readyAPIEndpoint([]byte(endpoints), m.nodeName)
	if err != nil {
		return fail("ready_api_endpoint", err)
	}
	service, err := run(ctx, "", "k3s", "kubectl", "-n", "borealis", "get", "service", "api-backend", "-o", "json")
	if err != nil {
		return fail("read_service", errors.New("K3s service health inspection failed"))
	}
	serviceAddress, servicePort, err := apiServiceAddress([]byte(service))
	if err != nil {
		return fail("api_service", err)
	}
	postgres, err := run(ctx, "", "k3s", "kubectl", "-n", "borealis", "get", "pods", "-l", "cnpg.io/cluster=borealis-postgres", "-o", "json")
	if err != nil {
		return fail("read_postgres", errors.New("K3s postgres health inspection failed"))
	}
	if !podListHasReadyPod([]byte(postgres)) {
		return fail("postgres_ready", errors.New("CloudNativePG has no ready instance"))
	}
	for _, path := range []string{"/startup", "/live"} {
		if err := probeHTTP(ctx, directAddress, directPort, path); err != nil {
			return fail("direct"+path, fmt.Errorf("direct API probe %s failed: %w", path, err))
		}
	}
	if err := probeHTTP(ctx, serviceAddress, servicePort, "/ready"); err != nil {
		return fail("service_ready", fmt.Errorf("API Service readiness probe failed: %w", err))
	}
	if err := probeHTTPExpectedStatus(ctx, serviceAddress, servicePort, http.MethodPost, "/api/agent/heartbeat", http.StatusUnauthorized); err != nil {
		return fail("agent_unauthorized", fmt.Errorf("Agent API Service path probe failed: %w", err))
	}
	if nodeLabelTrue([]byte(node), "borealis.io/edge-eligible") {
		cluster, err := run(ctx, "", "k3s", "kubectl", "-n", "borealis", "get", "borealiscluster.engine.borealis.io/borealis", "-o", "json")
		if err != nil {
			return fail("read_cluster", errors.New("K3s cluster health inspection failed"))
		}
		edge, err := clusterVirtualIP([]byte(cluster))
		if clusterbootstrap.PrivateInitialization {
			direct, e := observeDirectMember(m.nodeName, []byte(cluster), []byte(node))
			if e != nil {
				return fail("cluster_edge", e)
			}
			if direct != nil {
				if link, e := sourceManagementLink(ctx, direct.Address); e != nil || !link.MatchesAddress(direct.Address) {
					return fail("direct_edge_address", errDirectMember)
				}
				if err := probeTCP(ctx, direct.Address, 443); err != nil {
					return fail("direct_edge_tcp", err)
				}
				edge, err = "", nil
			}
		}
		if err != nil {
			return fail("cluster_vip", err)
		}
		if edge != "" {
			if err := probeTCP(ctx, edge, 443); err != nil {
				return fail("vip_tcp", fmt.Errorf("Cluster Virtual IP probe failed: %w", err))
			}
		}
	}
	requiredWorkloads := []string{"api-backend", "job-scheduler"}
	if nodeLabelTrue([]byte(node), "borealis.io/edge-eligible") {
		requiredWorkloads = append(requiredWorkloads, "wireguard-tunnel")
	}
	for _, required := range requiredWorkloads {
		if !workloads[required] {
			return fail("workload_"+required, fmt.Errorf("required node workload %s is not available", required))
		}
	}
	probes := map[string]string{
		"startup": "passed", "readiness": "passed", "liveness": "passed",
		"direct_endpoint": "passed", "service": "passed", "database": "passed",
		"scheduler": "passed", "agent_path": "passed", "wireguard": "passed",
	}
	return map[string]any{"node_name": m.nodeName, "probes": probes, "workloads": workloads}, nil
}

func clusterVirtualIP(raw []byte) (string, error) {
	var cluster struct {
		Spec struct {
			ClusterVIP string `json:"clusterVIP"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(raw, &cluster); err != nil {
		return "", fmt.Errorf("decode Borealis cluster: %w", err)
	}
	address := net.ParseIP(strings.TrimSpace(cluster.Spec.ClusterVIP))
	if address == nil || address.To4() == nil || !address.IsPrivate() {
		return "", errors.New("Borealis Cluster Virtual IP is invalid")
	}
	return address.String(), nil
}

func probeTCP(ctx context.Context, host string, port int) error {
	dialer := net.Dialer{Timeout: 3 * time.Second}
	connection, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return err
	}
	return connection.Close()
}

func nodeReady(raw []byte) bool {
	var node struct {
		Status struct {
			Conditions []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
			} `json:"conditions"`
		} `json:"status"`
	}
	if json.Unmarshal(raw, &node) != nil {
		return false
	}
	for _, condition := range node.Status.Conditions {
		if condition.Type == "Ready" {
			return condition.Status == "True"
		}
	}
	return false
}

func nodeLabelTrue(raw []byte, name string) bool {
	return strings.EqualFold(nodeLabelValue(raw, name), "true")
}

func nodeLabelValue(raw []byte, name string) string {
	var node struct {
		Metadata struct {
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
	}
	if json.Unmarshal(raw, &node) != nil {
		return ""
	}
	return strings.TrimSpace(node.Metadata.Labels[name])
}

func readyNodeWorkloads(raw []byte) (map[string]bool, error) {
	var payload struct {
		Items []struct {
			Metadata struct {
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
			Spec struct {
				Replicas int64 `json:"replicas"`
			} `json:"spec"`
			Status struct {
				Available int64 `json:"availableReplicas"`
				Ready     int64 `json:"readyReplicas"`
				Updated   int64 `json:"updatedReplicas"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("decode node workloads: %w", err)
	}
	ready := map[string]bool{}
	for _, item := range payload.Items {
		name := item.Metadata.Labels["app.kubernetes.io/name"]
		if name == "" || item.Spec.Replicas < 1 {
			continue
		}
		ready[name] = item.Status.Available >= item.Spec.Replicas && item.Status.Ready >= item.Spec.Replicas && item.Status.Updated >= item.Spec.Replicas
	}
	return ready, nil
}

func readyCandidateWorkloads(raw []byte) (map[string]bool, bool, error) {
	var payload struct {
		Items []struct {
			Metadata struct {
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
			Spec struct {
				Replicas int64 `json:"replicas"`
			} `json:"spec"`
			Status struct {
				Available int64 `json:"availableReplicas"`
				Ready     int64 `json:"readyReplicas"`
				Updated   int64 `json:"updatedReplicas"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, false, fmt.Errorf("decode candidate workloads: %w", err)
	}
	ready := map[string]bool{}
	runnable := 0
	allReady := true
	for _, item := range payload.Items {
		if !strings.EqualFold(item.Metadata.Labels["borealis.io/update-candidate"], "true") || item.Spec.Replicas < 1 {
			continue
		}
		runnable++
		name := item.Metadata.Labels["app.kubernetes.io/name"]
		isReady := name != "" && item.Status.Available >= item.Spec.Replicas && item.Status.Ready >= item.Spec.Replicas && item.Status.Updated >= item.Spec.Replicas
		ready[name] = isReady
		allReady = allReady && isReady
	}
	return ready, runnable > 0 && allReady, nil
}

func readyCandidateAPIEndpoint(raw []byte) (string, int, error) {
	var payload struct {
		Items []struct {
			Metadata struct {
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
			Spec struct {
				Containers []struct {
					Ports []struct {
						Name          string `json:"name"`
						ContainerPort int    `json:"containerPort"`
					} `json:"ports"`
				} `json:"containers"`
			} `json:"spec"`
			Status struct {
				PodIP      string `json:"podIP"`
				Conditions []struct {
					Type   string `json:"type"`
					Status string `json:"status"`
				} `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", 0, fmt.Errorf("decode candidate pods: %w", err)
	}
	for _, pod := range payload.Items {
		if pod.Metadata.Labels["app.kubernetes.io/name"] != "api-backend-candidate" || !strings.EqualFold(pod.Metadata.Labels["borealis.io/update-candidate"], "true") || net.ParseIP(pod.Status.PodIP) == nil {
			continue
		}
		ready := false
		for _, condition := range pod.Status.Conditions {
			if condition.Type == "Ready" && condition.Status == "True" {
				ready = true
			}
		}
		if !ready {
			continue
		}
		for _, container := range pod.Spec.Containers {
			for _, port := range container.Ports {
				if port.Name == "http" && port.ContainerPort > 0 {
					return pod.Status.PodIP, port.ContainerPort, nil
				}
			}
		}
	}
	return "", 0, errors.New("ready isolated candidate API pod is unavailable")
}

func endpointSliceContainsAddress(raw []byte, expected string) bool {
	if net.ParseIP(expected) == nil {
		return true
	}
	var payload struct {
		Items []struct {
			Endpoints []struct {
				Addresses []string `json:"addresses"`
			} `json:"endpoints"`
		} `json:"items"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return true
	}
	for _, item := range payload.Items {
		for _, endpoint := range item.Endpoints {
			for _, address := range endpoint.Addresses {
				if address == expected {
					return true
				}
			}
		}
	}
	return false
}

func readyAPIEndpoint(raw []byte, nodeName string) (string, int, error) {
	var payload struct {
		Items []struct {
			Ports []struct {
				Port int `json:"port"`
			} `json:"ports"`
			Endpoints []struct {
				Addresses  []string `json:"addresses"`
				NodeName   string   `json:"nodeName"`
				Conditions struct {
					Ready *bool `json:"ready"`
				} `json:"conditions"`
			} `json:"endpoints"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", 0, fmt.Errorf("decode API endpoints: %w", err)
	}
	for _, item := range payload.Items {
		if len(item.Ports) == 0 || item.Ports[0].Port < 1 {
			continue
		}
		for _, endpoint := range item.Endpoints {
			if endpoint.NodeName == nodeName && len(endpoint.Addresses) > 0 && (endpoint.Conditions.Ready == nil || *endpoint.Conditions.Ready) {
				return endpoint.Addresses[0], item.Ports[0].Port, nil
			}
		}
	}
	return "", 0, errors.New("node has no ready direct API endpoint")
}

func apiServiceAddress(raw []byte) (string, int, error) {
	var service struct {
		Spec struct {
			ClusterIP string `json:"clusterIP"`
			Ports     []struct {
				Port int `json:"port"`
			} `json:"ports"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(raw, &service); err != nil || net.ParseIP(service.Spec.ClusterIP) == nil || len(service.Spec.Ports) == 0 || service.Spec.Ports[0].Port < 1 {
		return "", 0, errors.New("API Service has no valid ClusterIP and port")
	}
	return service.Spec.ClusterIP, service.Spec.Ports[0].Port, nil
}

func podListHasReadyPod(raw []byte) bool {
	var payload struct {
		Items []struct {
			Status struct {
				Conditions []struct {
					Type   string `json:"type"`
					Status string `json:"status"`
				} `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return false
	}
	for _, pod := range payload.Items {
		for _, condition := range pod.Status.Conditions {
			if condition.Type == "Ready" && condition.Status == "True" {
				return true
			}
		}
	}
	return false
}

func probeHTTP(ctx context.Context, host string, port int, path string) error {
	return probeHTTPExpectedStatus(ctx, host, port, http.MethodGet, path, http.StatusOK)
}

func probeHTTPExpectedStatus(ctx context.Context, host string, port int, method, path string, expectedStatus int) error {
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(probeCtx, method, "http://"+net.JoinHostPort(host, fmt.Sprint(port))+path, nil)
	if err != nil {
		return err
	}
	response, err := (&http.Client{Timeout: 3 * time.Second}).Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != expectedStatus {
		return fmt.Errorf("HTTP %d, expected %d", response.StatusCode, expectedStatus)
	}
	return nil
}

func join(args []string) {
	flags := flag.NewFlagSet("join", flag.ExitOnError)
	endpoint := flags.String("endpoint", "", "Existing Borealis cluster HTTPS base URL")
	bundle := flags.String("invite-bundle", "", "Target-bound invitation bundle")
	nodeName := flags.String("node-name", "", "Cluster node name")
	managementIP := flags.String("management-ip", "", "Static management IP")
	osVersion := flags.String("os-version", "Ubuntu 24.04", "Operating system version")
	k3sServer := flags.String("k3s-server", "", "Optional expected K3s URL; must match cluster authority")
	k3sTokenFile := flags.String("k3s-token-file", "", "Root-readable K3s server token file")
	k3sVersion := flags.String("k3s-version", "", "Optional expected K3s version; must match cluster authority")
	peerCIDRs := flags.String("peer-cidrs", "", "Optional expected peer roster; must match cluster authority")
	caFile := flags.String("ca-file", "", "Optional Borealis API CA certificate")
	_ = flags.Parse(args)
	if os.Geteuid() != 0 || runtime.GOARCH != "amd64" {
		fatalf("join requires root on amd64 Engine host")
	}
	baseURL, err := validateClusterJoinEndpoint(*endpoint)
	if err != nil {
		fatalf("join endpoint: %v", err)
	}
	managementAddress := net.ParseIP(strings.TrimSpace(*managementIP))
	if strings.TrimSpace(*bundle) == "" || len(*bundle) > 16<<10 || !nodePattern.MatchString(strings.ToLower(strings.TrimSpace(*nodeName))) || managementAddress == nil || managementAddress.To4() == nil {
		fatalf("join requires invite-bundle, valid node-name, and management IPv4")
	}
	if _, err := os.Lstat(memberFencePath); !errors.Is(err, os.ErrNotExist) {
		fatalf("join requires a clean target without retained member-removal fence")
	}
	tokenPath := filepath.Clean(strings.TrimSpace(*k3sTokenFile))
	if !filepath.IsAbs(tokenPath) || tokenPath == "/" {
		fatalf("join requires absolute --k3s-token-file")
	}
	tokenInfo, err := os.Stat(tokenPath)
	if err != nil || !tokenInfo.Mode().IsRegular() || tokenInfo.Mode().Perm()&0o077 != 0 {
		fatalf("K3s token file must be regular and inaccessible to group/other")
	}
	client, err := clusterJoinHTTPClient(strings.TrimSpace(*caFile))
	if err != nil {
		fatalf("create cluster HTTPS client: %v", err)
	}
	hostname, _ := os.Hostname()
	payload := map[string]any{"invite_bundle": strings.TrimSpace(*bundle), "node_name": strings.ToLower(strings.TrimSpace(*nodeName)), "hostname": hostname, "management_ip": strings.TrimSpace(*managementIP), "architecture": runtime.GOARCH, "os_version": strings.TrimSpace(*osVersion)}
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	admission, err := submitClusterAdmission(ctx, client, baseURL, payload)
	if err != nil {
		fatalf("join request: %v", err)
	}
	approved, err := waitForClusterAdmission(ctx, client, baseURL, strings.TrimSpace(*bundle), admission.ID)
	if err != nil {
		fatalf("wait for admission approval: %v", err)
	}
	if approved.State == "Admitted" {
		fmt.Printf("{\"admission_id\":%q,\"state\":\"admitted\",\"node_name\":%q}\n", admission.ID, strings.ToLower(strings.TrimSpace(*nodeName)))
		return
	}
	if err := validateClusterJoinConfig(approved.Config, strings.TrimSpace(*managementIP), *k3sServer, *k3sVersion, *peerCIDRs); err != nil {
		fatalf("cluster join configuration: %v", err)
	}
	// Host preparation can exceed initial invitation TTL. It must follow
	// durable approval, and must never consume a pending invitation's lifetime.
	repoRoot := envDefault("BOREALIS_PROJECT_ROOT", defaultRepoRoot)
	if err := prepareJoinedNode(repoRoot, approved.Config.PeerCIDRs); err != nil {
		fatalf("prepare cluster node host: %v", err)
	}
	verifyCtx, verifyCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer verifyCancel()
	current, err := readClusterAdmission(verifyCtx, client, baseURL, strings.TrimSpace(*bundle), admission.ID)
	if err != nil || current.State != "Approved" || current.Config != approved.Config {
		fatalf("join authorization or configuration changed during preparation; resume from Cluster Management")
	}
	if err := installJoinedK3sServer(strings.ToLower(strings.TrimSpace(*nodeName)), strings.TrimSpace(*managementIP), current.Config.Server, tokenPath, current.Config.Version); err != nil {
		fatalf("install joined K3s server: %v", err)
	}
	if err := installLocalNodeManagerService(repoRoot); err != nil {
		fatalf("install local node-manager service: %v", err)
	}
	fmt.Printf("{\"admission_id\":%q,\"state\":\"joined\",\"node_name\":%q}\n", admission.ID, strings.ToLower(strings.TrimSpace(*nodeName)))
}

func normalizePeerCIDRs(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 1024 {
		return "", errors.New("value must contain no more than 1024 characters")
	}
	parts := strings.Split(value, ",")
	if len(parts) > 16 {
		return "", errors.New("value must contain no more than 16 CIDRs")
	}
	normalized := make([]string, 0, len(parts))
	seen := make(map[string]bool, len(parts))
	for _, part := range parts {
		ip, network, err := net.ParseCIDR(strings.TrimSpace(part))
		if err != nil || ip.To4() == nil || !privateIPv4Network(network) {
			return "", fmt.Errorf("%q is not a private IPv4 CIDR", strings.TrimSpace(part))
		}
		canonical := network.String()
		if !seen[canonical] {
			normalized = append(normalized, canonical)
			seen[canonical] = true
		}
	}
	return strings.Join(normalized, ","), nil
}

func privateIPv4Network(network *net.IPNet) bool {
	if network == nil || network.IP.To4() == nil || len(network.Mask) != net.IPv4len {
		return false
	}
	first := network.IP.To4()
	last := make(net.IP, net.IPv4len)
	for index := range first {
		last[index] = first[index] | ^network.Mask[index]
	}
	return first.IsPrivate() && last.IsPrivate()
}

func prepareJoinedNode(repoRoot, peerCIDRs string) error {
	if err := validateRepositoryRoot(repoRoot); err != nil {
		return err
	}
	enginePath := filepath.Join(repoRoot, "Engine.sh")
	info, err := os.Stat(enginePath)
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("repository lacks regular Engine.sh")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, "/usr/bin/bash", enginePath, "--cluster-prepare-node")
	command.Dir = repoRoot
	command.Env = environmentWithValue(os.Environ(), "BOREALIS_K3S_PEER_CIDRS", peerCIDRs)
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("Engine node preparation failed: %w: %s", err, truncateDiagnostic(strings.TrimSpace(string(output)), 2048))
	}
	return nil
}

func environmentWithValue(environment []string, key, value string) []string {
	prefix := key + "="
	result := make([]string, 0, len(environment)+1)
	for _, item := range environment {
		if !strings.HasPrefix(item, prefix) {
			result = append(result, item)
		}
	}
	return append(result, prefix+value)
}

func installJoinedK3sServer(nodeName, managementIP, serverURL, tokenFile, version string) error {
	if !hostHasIPv4(managementIP) {
		return errors.New("management IPv4 is not assigned to this host")
	}
	osRelease, err := os.ReadFile("/etc/os-release")
	if err != nil || !supportedUbuntuRelease(osRelease) {
		return errors.New("cluster nodes require Ubuntu 24.04 or newer")
	}
	configDirectory := "/etc/rancher/k3s/config.yaml.d"
	if err := os.MkdirAll(configDirectory, 0o700); err != nil {
		return err
	}
	controlVIP, _, err := net.SplitHostPort(strings.TrimPrefix(serverURL, "https://"))
	if err != nil || net.ParseIP(controlVIP) == nil {
		return errors.New("K3s server URL does not contain control-plane IPv4")
	}
	config := fmt.Sprintf("server: %q\ntoken-file: %q\nnode-name: %q\nnode-ip: %q\ntls-san:\n  - %q\ndisable:\n  - traefik\n  - servicelb\nsecrets-encryption: true\nembedded-registry: true\nnode-label:\n  - borealis.io/engine-node=true\n  - borealis.io/application-state=drained\n  - borealis.io/control-plane-eligible=false\n  - borealis.io/edge-eligible=false\n  - borealis.io/scheduler-eligible=false\n  - borealis.io/postgres-primary-eligible=false\n", serverURL, tokenFile, nodeName, managementIP, controlVIP)
	if err := os.WriteFile(k3sJoinConfigPath, []byte(config), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(k3sRegistriesPath, k3sRegistryMirrorsConfig(), 0o644); err != nil {
		return err
	}
	request, err := http.NewRequest(http.MethodGet, "https://get.k3s.io", nil)
	if err != nil {
		return err
	}
	response, err := (&http.Client{Timeout: 30 * time.Second}).Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("K3s installer returned HTTP %d", response.StatusCode)
	}
	installer, err := io.ReadAll(io.LimitReader(response.Body, 2<<20))
	if err != nil || len(installer) == 0 {
		return errors.New("K3s installer download was empty or unreadable")
	}
	command := exec.Command("/usr/bin/bash", "-s", "--")
	command.Stdin = bytes.NewReader(installer)
	command.Env = append(os.Environ(), "INSTALL_K3S_VERSION="+version, "INSTALL_K3S_EXEC=server")
	if output, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("K3s install failed: %w: %s", err, truncateDiagnostic(strings.TrimSpace(string(output)), 2048))
	}
	for attempt := 0; attempt < 90; attempt++ {
		if _, err := run(context.Background(), "", "systemctl", "is-active", "--quiet", "k3s.service"); err == nil {
			return nil
		}
		time.Sleep(2 * time.Second)
	}
	return errors.New("joined k3s.service did not become active")
}

func k3sRegistryMirrorsConfig() []byte {
	return []byte("# Borealis-managed Spegel registry sources. Engine.sh owns this file.\nmirrors:\n  docker.io:\n  ghcr.io:\n  quay.io:\n  registry.k8s.io:\n")
}

func supportedUbuntuRelease(osRelease []byte) bool {
	values := make(map[string]string)
	for _, line := range strings.Split(string(osRelease), "\n") {
		key, value, found := strings.Cut(strings.TrimSpace(line), "=")
		if !found {
			continue
		}
		values[key] = strings.Trim(strings.TrimSpace(value), `"'`)
	}
	if values["ID"] != "ubuntu" {
		return false
	}
	majorText, _, _ := strings.Cut(values["VERSION_ID"], ".")
	major, err := strconv.Atoi(majorText)
	return err == nil && major >= 24
}

func hostHasIPv4(expected string) bool {
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, address := range addresses {
		ip, _, err := net.ParseCIDR(address.String())
		if err == nil && ip.String() == expected {
			return true
		}
	}
	return false
}

func installLocalNodeManagerService(repoRoot string) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	binary, err := os.ReadFile(executable)
	if err != nil {
		return err
	}
	if _, err := run(context.Background(), "", "groupadd", "--force", "--gid", fmt.Sprint(actionRuntimeID), "borealis-engine"); err != nil {
		return err
	}
	if err := replaceExecutable(preparedManagerBinary, binary); err != nil {
		return err
	}
	if err := ensureSecureDirectory(filepath.Dir(defaultSecretPath)); err != nil {
		return err
	}
	if err := os.Chown(filepath.Dir(defaultSecretPath), 0, 0); err != nil {
		return err
	}
	if err := ensureNodeManagerToken(defaultSecretPath); err != nil {
		return err
	}
	if err := os.Chown(defaultSecretPath, 0, actionRuntimeID); err != nil {
		return err
	}
	if err := ensureBootstrapMutationRoot("/var/lib"); err != nil {
		return err
	}
	// systemd requires every ReadWritePaths target to exist before ExecStart.
	// K3s creates this leaf lazily, so joining nodes must create it explicitly.
	if err := os.MkdirAll(k3sImageImportPath, 0o755); err != nil {
		return err
	}
	if err := os.Chmod(k3sImageImportPath, 0o755); err != nil {
		return err
	}
	if err := ensureMemberFenceDropInDirectory(); err != nil {
		return err
	}
	unitSource := filepath.Join(repoRoot, preparedManagerUnitSource)
	unit, err := os.ReadFile(unitSource)
	if err != nil {
		return err
	}
	if err := os.WriteFile(preparedManagerUnit, unit, 0o644); err != nil {
		return err
	}
	if _, err := run(context.Background(), "", "systemctl", "daemon-reload"); err != nil {
		return err
	}
	if _, err := run(context.Background(), "", "systemctl", "enable", defaultServiceName); err != nil {
		return err
	}
	if _, err = run(context.Background(), "", "systemctl", "restart", defaultServiceName); err != nil {
		return err
	}
	revision, err := runGit(context.Background(), repoRoot, "rev-parse", "HEAD")
	if err != nil || !shaPattern.MatchString(strings.ToLower(strings.TrimSpace(revision))) {
		return errors.New("joined node-manager revision is unavailable")
	}
	return replaceSecureConfig(defaultRevisionPath, []byte(strings.ToLower(strings.TrimSpace(revision))+"\n"))
}

func ensureBootstrapMutationRoot(base string) error {
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.Mkdir("borealis", 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	parent, err := root.Lstat("borealis")
	if err != nil || !parent.IsDir() || parent.Mode()&os.ModeSymlink != 0 || parent.Mode().Perm()&0o022 != 0 {
		return errors.New("bootstrap journal parent must be a private root-owned directory")
	}
	owner, ok := parent.Sys().(*syscall.Stat_t)
	if !ok || int(owner.Uid) != os.Geteuid() {
		return errors.New("bootstrap journal parent must be a private root-owned directory")
	}
	borealis, err := root.OpenRoot("borealis")
	if err != nil {
		return err
	}
	defer borealis.Close()
	if err := borealis.Mkdir("cluster-bootstrap", 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	journal, err := borealis.Lstat("cluster-bootstrap")
	if err != nil || !journal.IsDir() || journal.Mode()&os.ModeSymlink != 0 || journal.Mode().Perm() != 0o700 {
		return errors.New("bootstrap journal must be a root-owned mode0700 directory")
	}
	owner, ok = journal.Sys().(*syscall.Stat_t)
	if !ok || int(owner.Uid) != os.Geteuid() {
		return errors.New("bootstrap journal must be a root-owned mode0700 directory")
	}
	parentDirectory, err := root.Open("borealis")
	if err != nil {
		return err
	}
	defer parentDirectory.Close()
	journalDirectory, err := borealis.Open("cluster-bootstrap")
	if err != nil {
		return err
	}
	defer journalDirectory.Close()
	baseDirectory, err := root.Open(".")
	if err != nil {
		return err
	}
	defer baseDirectory.Close()
	return errors.Join(baseDirectory.Sync(), parentDirectory.Sync(), journalDirectory.Sync())
}

func replaceExecutable(destination string, content []byte) error {
	directory := filepath.Dir(destination)
	temporary, err := os.CreateTemp(directory, ".borealis-node-manager-*")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(0o750); err != nil {
		temporary.Close()
		return err
	}
	if _, err := temporary.Write(content); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporaryPath, destination)
}

func ensureNodeManagerToken(path string) error {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		token, err := newNodeManagerToken()
		if err != nil {
			return err
		}
		defer clear(token)
		if err := os.WriteFile(path, token, 0o640); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	// Creation modes are filtered by umask. Action Jobs need group read even
	// when installation runs with umask 077 or repairs an existing token.
	return os.Chmod(path, 0o640)
}

func ensureSecureDirectory(path string) error {
	if err := os.MkdirAll(path, 0o750); err != nil {
		return err
	}
	return os.Chmod(path, 0o750)
}

func requiredRelease(params map[string]any) string {
	value := strings.TrimSpace(fmt.Sprint(params["release_tag"]))
	if !validReleaseName(value) {
		return ""
	}
	return value
}

func requiredSHA(params map[string]any) string {
	value := strings.ToLower(strings.TrimSpace(fmt.Sprint(params["target_sha"])))
	if !shaPattern.MatchString(value) {
		return ""
	}
	if _, err := hex.DecodeString(value); err != nil {
		return ""
	}
	return value
}

func requiredSchemaPhase(params map[string]any) string {
	value := strings.ToLower(strings.TrimSpace(fmt.Sprint(params["schema_phase"])))
	if value != "expand" && value != "finalize" {
		return ""
	}
	return value
}

func requiredK3sVersion(params map[string]any) string {
	value := strings.TrimSpace(fmt.Sprint(params["k3s_version"]))
	if !k3sPattern.MatchString(value) {
		return ""
	}
	return value
}

func requiredReason(params map[string]any) string {
	value := strings.TrimSpace(fmt.Sprint(params["reason"]))
	if value == "<nil>" {
		return ""
	}
	if len(value) > 256 || strings.ContainsAny(value, "\r\n\x00") {
		return ""
	}
	return value
}

func validateRepositoryRoot(root string) error {
	abs, err := filepath.Abs(root)
	if err != nil || abs == "/" || abs == "/opt" || abs == "/home" {
		return errors.New("unsafe repository root")
	}
	if _, err := os.Stat(filepath.Join(abs, ".git")); err != nil {
		return errors.New("repository root does not contain .git")
	}
	return nil
}

func normalizeRemote(value string) string {
	return strings.TrimSuffix(strings.TrimSpace(value), "/")
}

func run(ctx context.Context, workdir, binary string, args ...string) (string, error) {
	if err := checkPreparedAdmissionCommand(ctx); err != nil {
		return "", err
	}
	var output []byte
	var err error
	if _, guarded := ctx.Value(preparedAdmissionCheckKey{}).(func(context.Context) error); guarded {
		output, err = runPreparedAdmissionCommand(ctx, workdir, binary, args...)
	} else {
		command := exec.CommandContext(ctx, binary, args...)
		if workdir != "" {
			command.Dir = workdir
		}
		output, err = command.CombinedOutput()
	}
	if guardErr := checkPreparedAdmissionCommand(ctx); guardErr != nil {
		return "", guardErr
	}
	if err != nil {
		return string(output), fmt.Errorf("%s failed: %w: %s", filepath.Base(binary), err, truncateDiagnostic(strings.TrimSpace(string(output)), 2048))
	}
	return string(output), nil
}

func runGit(ctx context.Context, workdir string, args ...string) (string, error) {
	abs, err := filepath.Abs(workdir)
	if err != nil || abs == "/" || strings.TrimSpace(workdir) == "" {
		return "", errors.New("unsafe Git worktree path")
	}
	gitArgs := append([]string{"-c", "safe.directory=" + abs}, args...)
	return run(ctx, abs, "git", gitArgs...)
}

func truncate(value string, maximum int) string {
	if len(value) <= maximum {
		return value
	}
	return value[:maximum]
}

func truncateDiagnostic(value string, maximum int) string {
	if len(value) <= maximum {
		return value
	}
	const marker = "\n... output truncated ...\n"
	if maximum <= len(marker) {
		return value[len(value)-maximum:]
	}
	contentLength := maximum - len(marker)
	headLength := contentLength / 2
	tailLength := contentLength - headLength
	return value[:headLength] + marker + value[len(value)-tailLength:]
}

func envDefault(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func writeJSON(w http.ResponseWriter, status int, payload map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeResult(result map[string]any, err error) {
	if err != nil {
		fatalf("%v", err)
	}
	raw, _ := json.MarshalIndent(result, "", "  ")
	fmt.Println(string(raw))
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
