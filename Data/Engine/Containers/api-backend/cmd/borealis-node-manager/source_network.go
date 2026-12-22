package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptrace"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

var sourceNetworkHostname = regexp.MustCompile(`^[a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?$`)

// Fixed read-only source action. Existing host kubelet identity authenticates
// only to the local TLS supervisor. No K3s token, kubeconfig, process environment
// or response-supplied URL is used. The controller must independently compare
// the public result with its current source roster and sole-operation lease.
func (m *manager) inspectSourceNetwork(ctx context.Context) (map[string]any, error) {
	return currentSourceNetwork(ctx, m.readSourceNetwork)
}

func currentSourceNetwork(ctx context.Context, read func(context.Context) (map[string]any, error)) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	view, err := read(ctx)
	if err == errBootstrapStartupAPIUnavailable && ctx.Err() == nil {
		log.Print("source network observation repeating after temporary authenticated supervisor response")
		view, err = read(ctx)
	}
	if failure := sourceCSIFailure(err); failure != "" && ctx.Err() == nil {
		return nil, failure
	}
	if err != nil || ctx.Err() != nil {
		return nil, clusterbootstrap.ErrPreparationConfig
	}
	return view, nil
}

// Each attempt reopens credentials and owns its transport and executable proof.
func (m *manager) readSourceNetwork(ctx context.Context) (map[string]any, error) {
	root, err := os.OpenRoot("/var/lib/rancher/k3s/agent")
	if err != nil {
		return nil, clusterbootstrap.ErrPreparationConfig
	}
	defer root.Close()
	read := func(name string) ([]byte, error) {
		file, err := root.Open(name)
		if err != nil {
			return nil, clusterbootstrap.ErrPreparationConfig
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > 64<<10 {
			return nil, clusterbootstrap.ErrPreparationConfig
		}
		raw, err := io.ReadAll(io.LimitReader(file, (64<<10)+1))
		if err != nil || len(raw) > 64<<10 {
			return nil, clusterbootstrap.ErrPreparationConfig
		}
		return raw, nil
	}
	ca, caErr := read("server-ca.crt")
	cert, certErr := read("client-kubelet.crt")
	key, keyErr := read("client-kubelet.key")
	roots := x509.NewCertPool()
	pair, pairErr := tls.X509KeyPair(cert, key)
	if caErr != nil || certErr != nil || keyErr != nil || pairErr != nil || !roots.AppendCertsFromPEM(ca) {
		return nil, clusterbootstrap.ErrPreparationConfig
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}, DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	get := func(ctx context.Context, path string) ([]byte, error) {
		return sourceNetworkReadGET(ctx, client, "https://127.0.0.1:6443", path, sourceHTTPNetworkObservation)
	}
	identity := func() (string, string, error) {
		machine, err := os.ReadFile("/etc/machine-id")
		boot, bootErr := os.ReadFile("/proc/sys/kernel/random/boot_id")
		if err != nil || bootErr != nil || len(machine) > 64 || len(boot) > 64 {
			return "", "", clusterbootstrap.ErrPreparationConfig
		}
		return strings.TrimSpace(string(machine)), strings.TrimSpace(string(boot)), nil
	}
	var executable sourceKubeletExecutableProof
	defer executable.close()
	check := func(ctx context.Context, file *os.File) error {
		return executable.verify(ctx, file, checkSourceKubeletExecutable)
	}
	kubelet := func(ctx context.Context) (clusterbootstrap.SourceKubelet, error) {
		return readSourceKubelet(ctx, check)
	}
	observed, err := observeSourceNetwork(ctx, m.nodeName, identity, get, sourceManagementLink, kubelet)
	if err != nil {
		return nil, err
	}
	return map[string]any{"source_network": observed}, nil
}

type sourceHTTPReadPurpose uint8

const (
	sourceHTTPStrict sourceHTTPReadPurpose = iota
	sourceHTTPStartup
	sourceHTTPNetworkObservation
	sourceHTTPAdmissionHealth
	sourceHTTPQuorumRead
)

func sourceNetworkHTTPGet(ctx context.Context, client *http.Client, base, path string) (raw []byte, resultErr error) {
	return sourceNetworkReadGET(ctx, client, base, path, sourceHTTPStrict)
}

func sourceNetworkHTTPGetForNode(ctx context.Context, client *http.Client, base, path string, startup bool) ([]byte, error) {
	if startup {
		return sourceNetworkReadGET(ctx, client, base, path, sourceHTTPStartup)
	}
	return sourceNetworkHTTPGet(ctx, client, base, path)
}

func sourceNetworkReadGET(ctx context.Context, client *http.Client, base, path string, purpose sourceHTTPReadPurpose) ([]byte, error) {
	if client == nil || !strings.HasPrefix(base, "https://") {
		return nil, clusterbootstrap.ErrPreparationConfig
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return nil, clusterbootstrap.ErrPreparationConfig
	}
	request.Header.Set("Accept", "application/json")
	return sourceNetworkHTTPRequestStatus(client, request, 128<<10, purpose)
}

// Shared bounded response lifetime; callers construct their own fixed requests.
func sourceNetworkHTTPRequest(client *http.Client, request *http.Request, maximum int64) (raw []byte, resultErr error) {
	return sourceNetworkHTTPRequestStatus(client, request, maximum, sourceHTTPStrict)
}

func sourceNetworkHTTPRequestStatus(client *http.Client, request *http.Request, maximum int64, purpose sourceHTTPReadPurpose) (raw []byte, resultErr error) {
	startup := purpose == sourceHTTPStartup
	if client == nil || request == nil || request.URL == nil || request.URL.Scheme != "https" || maximum < 1 || maximum > 128<<10 {
		return nil, clusterbootstrap.ErrPreparationConfig
	}
	ctx := request.Context()
	copyClient := *client
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	copyClient.Transport = sourceNetworkResponseTransport{transport}
	healthGET := purpose == sourceHTTPAdmissionHealth && request.Method == http.MethodGet && request.URL.Host == "127.0.0.1:6443" && strings.HasPrefix(request.URL.Path, "/api/v1/nodes/")
	var authenticated atomic.Bool
	quorumRead := purpose == sourceHTTPQuorumRead && request.Method == http.MethodPost && request.URL.String() == bootstrapMembershipQuorumURL
	if startup || healthGET || quorumRead {
		trace := &httptrace.ClientTrace{TLSHandshakeDone: func(state tls.ConnectionState, err error) {
			authenticated.Store(err == nil && len(state.VerifiedChains) > 0)
		}}
		request = request.WithContext(httptrace.WithClientTrace(ctx, trace))
	}
	response, err := copyClient.Do(request)
	if err != nil {
		if quorumRead && response == nil && authenticated.Load() && ctx.Err() == context.DeadlineExceeded && errors.Is(err, context.DeadlineExceeded) {
			return nil, context.DeadlineExceeded
		}
		if (startup || healthGET) && authenticated.Load() && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return nil, errBootstrapStartupReadTimeout
		}
		return nil, clusterbootstrap.ErrPreparationConfig
	}
	defer func() {
		if response.Body.Close() != nil || ctx.Err() != nil {
			clear(raw)
			raw, resultErr = nil, clusterbootstrap.ErrPreparationConfig
		}
	}()
	networkGET := healthGET || (purpose == sourceHTTPNetworkObservation && request.Method == http.MethodGet && request.URL.Hostname() == "127.0.0.1")
	if (startup || networkGET) && response.TLS != nil && len(response.TLS.VerifiedChains) > 0 {
		switch response.StatusCode {
		case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			if networkGET {
				// An incomplete or oversized error response is ambiguous. The deferred
				// close also vetoes reobservation on cleanup failure or cancellation.
				n, err := io.Copy(io.Discard, io.LimitReader(response.Body, maximum+1))
				if err != nil || n > maximum {
					return nil, clusterbootstrap.ErrPreparationConfig
				}
			}
			return nil, errBootstrapStartupAPIUnavailable
		case http.StatusInternalServerError:
			// K3s returns 500 when its two-second etcd MemberList read expires.
			if startup && request.Method == http.MethodGet && request.URL.RequestURI() == "/db/info" {
				return nil, errBootstrapStartupAPIUnavailable
			}
		}
	}
	if startup && strings.HasPrefix(request.URL.Path, "/api/v1/nodes/") && response.StatusCode == http.StatusNotFound {
		return nil, errBootstrapNodeNotRegistered
	}
	if response.StatusCode != http.StatusOK {
		return nil, clusterbootstrap.ErrPreparationConfig
	}
	raw, err = io.ReadAll(io.LimitReader(response.Body, maximum+1))
	if err != nil || ctx.Err() != nil || len(raw) == 0 || int64(len(raw)) > maximum {
		return nil, clusterbootstrap.ErrPreparationConfig
	}
	return raw, nil
}

// http.Client may impose a shorter request timeout than the native scope.
// Capture that actual transport context and check it inside owned Close,
// before Client's outer cancelTimerBody cancels a healthy completed request.
// The copied client neither mutates nor closes the borrowed transport.
type sourceNetworkResponseTransport struct{ http.RoundTripper }

func (t sourceNetworkResponseTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := t.RoundTripper.RoundTrip(request)
	if response != nil && response.Body != nil {
		response.Body = &sourceNetworkResponseBody{ReadCloser: response.Body, ctx: request.Context()}
	}
	return response, err
}

type sourceNetworkResponseBody struct {
	io.ReadCloser
	ctx context.Context
}

func (b *sourceNetworkResponseBody) Close() error {
	if err := b.ReadCloser.Close(); err != nil || b.ctx.Err() != nil {
		return clusterbootstrap.ErrPreparationConfig
	}
	return nil
}

func observeSourceNetwork(ctx context.Context, name string, identity func() (string, string, error), get func(context.Context, string) ([]byte, error), linkRead func(context.Context, string) (clusterbootstrap.ManagementLink, error), kubeletRead func(context.Context) (clusterbootstrap.SourceKubelet, error)) (clusterbootstrap.SourceNetwork, error) {
	started := time.Now()
	fail := func(phase string) (clusterbootstrap.SourceNetwork, error) {
		log.Printf("source network observation rejected phase=%s elapsed=%s", phase, time.Since(started).Round(time.Millisecond))
		return clusterbootstrap.SourceNetwork{}, clusterbootstrap.ErrPreparationConfig
	}
	readFailure := func(phase string, err error) (clusterbootstrap.SourceNetwork, error) {
		empty, rejected := fail(phase)
		if err == errBootstrapStartupAPIUnavailable {
			return empty, err
		}
		return empty, rejected
	}
	kubeletFailure := func(phase string, err error) (clusterbootstrap.SourceNetwork, error) {
		empty, rejected := fail(phase)
		if failure := sourceCSIFailure(err); failure != "" && ctx.Err() == nil {
			return empty, failure
		}
		return empty, rejected
	}
	// Validate name before constructing the only Node request path.
	if !sourceNetworkHostname.MatchString(name) || identity == nil || get == nil || linkRead == nil || kubeletRead == nil || ctx.Err() != nil {
		return fail("request")
	}
	machine, boot, err := identity()
	if err != nil {
		return fail("host_identity")
	}
	before, err := get(ctx, "/v1-k3s/config")
	if err != nil {
		return readFailure("supervisor_config", err)
	}
	rawNode, err := get(ctx, "/api/v1/nodes/"+name)
	if err != nil {
		return readFailure("node_read", err)
	}
	var node struct {
		Metadata struct{ UID string }
		Status   struct {
			NodeInfo  struct{ KubeletVersion string }
			Addresses []struct{ Type, Address string }
		}
	}
	if json.Unmarshal(rawNode, &node) != nil {
		return fail("node_decode")
	}
	address := ""
	for _, item := range node.Status.Addresses {
		if item.Type == "InternalIP" {
			if address != "" {
				return fail("node_address")
			}
			address = item.Address
		}
	}
	link, err := linkRead(ctx, address)
	if err != nil || !link.MatchesAddress(address) {
		return fail("management_link")
	}
	kubelet, err := kubeletRead(ctx)
	if err != nil {
		return kubeletFailure("kubelet", err)
	}
	if kubelet.Validate() != nil || kubelet.NetworkNamespace != link.NetworkNamespace {
		return fail("kubelet")
	}
	base := clusterbootstrap.SourceNetwork{Kubelet: kubelet, NodeUID: node.Metadata.UID, Hostname: name, MachineID: machine, BootID: boot, K3sVersion: node.Status.NodeInfo.KubeletVersion, ManagementLink: link}
	network, err := clusterbootstrap.ParseSourceNetwork(before, base)
	if err != nil {
		return fail("supervisor_network")
	}
	if clusterbootstrap.ValidateSourceNode(rawNode, network, address) != nil {
		return fail("node_identity")
	}
	version, err := get(ctx, "/version")
	if err != nil {
		return readFailure("server_version", err)
	}
	if clusterbootstrap.ValidateSourceVersion(version, network.K3sVersion) != nil {
		return fail("server_version")
	}
	after, err := get(ctx, "/v1-k3s/config")
	if err != nil {
		return readFailure("supervisor_config_recheck", err)
	}
	rechecked, err := clusterbootstrap.ParseSourceNetwork(after, base)
	version, versionErr := get(ctx, "/version")
	currentNode, nodeErr := get(ctx, "/api/v1/nodes/"+name)
	currentLink, linkErr := linkRead(ctx, address)
	currentKubelet, kubeletErr := kubeletRead(ctx)
	currentMachine, currentBoot, identityErr := identity()
	switch {
	case ctx.Err() != nil:
		return fail("scope_closed")
	case kubeletErr != nil:
		return kubeletFailure("kubelet_recheck_failed", kubeletErr)
	case currentKubelet != kubelet:
		return fail("kubelet_identity_changed")
	case nodeErr != errBootstrapStartupAPIUnavailable && (nodeErr != nil || clusterbootstrap.ValidateSourceNode(currentNode, network, address) != nil):
		return fail("node_recheck")
	case linkErr != nil || currentLink != link:
		return fail("link_recheck")
	case err != nil || rechecked != network:
		return fail("configuration_changed")
	case versionErr != errBootstrapStartupAPIUnavailable && (versionErr != nil || clusterbootstrap.ValidateSourceVersion(version, network.K3sVersion) != nil):
		return fail("version_recheck")
	case identityErr != nil || currentMachine != machine || currentBoot != boot:
		return fail("identity_recheck")
	// A temporary GET response can justify a fresh attempt only after all other
	// observations from this attempt have passed their independent checks.
	case nodeErr != nil:
		return readFailure("node_recheck", nodeErr)
	case versionErr != nil:
		return readFailure("version_recheck", versionErr)
	}
	return network, nil
}
