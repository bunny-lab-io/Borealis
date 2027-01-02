//go:build borealis_c2 && !borealis_initial_db

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
	"borealis/api-backend/internal/engineidentity"
	"borealis/api-backend/internal/wireguardcontrol"
)

// Private release only. Never fall through to the API, its credential
// resolution or its normal schema runner after a malformed invocation.
func main() {
	if len(os.Args) > 1 && os.Args[1] == clusterbootstrap.PostSealMode {
		if len(os.Args) != 2 || os.Geteuid() != 0 || os.Getegid() != 0 {
			os.Exit(1)
		}
		syscall.CloseOnExec(3)
		syscall.CloseOnExec(4)
		if err := runSealedHost(context.Background(), os.Stdin, os.Stdout); err != nil {
			os.Exit(1)
		}
		return
	}
	if len(os.Args) < 2 || os.Args[1] != "--protected-first-host" {
		runAPICommand()
		return
	}
	if len(os.Args) != 2 || os.Geteuid() != 0 {
		os.Exit(1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
	err := runFirstHost(ctx, os.Stdin)
	cancel()
	if err == nil {
		return
	}
	code := firstHostExit(err)
	if code == 75 {
		fmt.Fprintln(os.Stderr, "first host waiting for verified provisioning")
	} else {
		fmt.Fprintln(os.Stderr, "first host refused:", clusterbootstrap.FirstHostCheck(code))
	}
	os.Exit(code)
}

// A transport or write error never becomes permission to retry. Preserve
// the existing read-only wait status, and never forward raw error text.
func firstHostExit(err error) int {
	var check clusterbootstrap.FirstHostCheck
	switch {
	case errors.Is(err, clusterbootstrap.ErrMutationJournal):
		return int(clusterbootstrap.FirstJournal)
	case errors.Is(err, clusterbootstrap.ErrMutationUnknown):
		return int(clusterbootstrap.FirstEffect)
	case errors.Is(err, context.DeadlineExceeded):
		return int(clusterbootstrap.FirstDeadline)
	case errors.Is(err, errInitialProvisioning):
		return 75
	case errors.As(err, &check) && check >= clusterbootstrap.FirstKubeClient && check <= clusterbootstrap.FirstReconcile:
		return int(check)
	}
	return 1
}

var errInitialProvisioning = errors.New("initial provisioning in progress")

// Accept only the local, single-context form written by the pinned K3s
// server. Never use a proxy, a selected context, exec auth, file references,
// a bearer token or an unpinned CA. The parent never receives these bytes.
func firstHostTLS(raw []byte, expectedCA string) (*tls.Config, error) {
	lines := bytes.Split(bytes.TrimSuffix(raw, []byte("\n")), []byte("\n"))
	fixed := []string{"apiVersion: v1", "clusters:", "- cluster:", "    certificate-authority-data: ", "    server: https://127.0.0.1:6443", "  name: default", "contexts:", "- context:", "    cluster: default", "    user: default", "  name: default", "current-context: default", "kind: Config", "preferences: {}", "users:", "- name: default", "  user:", "    client-certificate-data: ", "    client-key-data: "}
	// Client-go omits empty preferences in newer config serializers.
	if len(lines) == len(fixed)-1 {
		fixed = append(fixed[:13], fixed[14:]...)
	}
	if len(lines) != len(fixed) {
		return nil, errInitialNative
	}
	var parts [][]byte
	for i, want := range fixed {
		if !strings.HasSuffix(want, "-data: ") {
			if string(lines[i]) != want {
				return nil, errInitialNative
			}
			continue
		}
		encoded, ok := bytes.CutPrefix(lines[i], []byte(want))
		if !ok || len(encoded) == 0 || bytes.ContainsAny(encoded, "\r \t") {
			return nil, errInitialNative
		}
		buf := make([]byte, base64.StdEncoding.DecodedLen(len(encoded)))
		defer clear(buf)
		n, err := base64.StdEncoding.Strict().Decode(buf, encoded)
		if err != nil || n == 0 {
			return nil, errInitialNative
		}
		parts = append(parts, buf[:n])
	}
	ca := x509.NewCertPool()
	if fmt.Sprintf("sha256:%x", sha256.Sum256(parts[0])) != expectedCA || !ca.AppendCertsFromPEM(parts[0]) {
		return nil, errInitialNative
	}
	cert, err := tls.X509KeyPair(parts[1], parts[2])
	if err != nil || cert.Leaf == nil || cert.Leaf.Subject.CommonName != "system:admin" || time.Now().Before(cert.Leaf.NotBefore) || !time.Now().Before(cert.Leaf.NotAfter) {
		return nil, errInitialNative
	}
	return &tls.Config{RootCAs: ca, Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}, nil
}

// The private installer uses host client TLS. No bearer token crosses this
// boundary. Recheck local custody, boot and current voter identity only on
// actual submissions, not on every GET or receipt polling iteration.
type firstHostTransport struct {
	*http.Transport
	refresh func(context.Context) error
}

func (t firstHostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != "127.0.0.1:6443" || req.URL.User != nil || req.Host != req.URL.Host ||
		req.Header.Get("Authorization") != "Bearer " && req.Header.Get("Authorization") != "" {
		return nil, clusterbootstrap.ErrSessionAuthority
	}
	switch req.Method {
	case http.MethodGet:
	case http.MethodPost, http.MethodPatch:
		if t.refresh == nil || t.refresh(req.Context()) != nil {
			return nil, clusterbootstrap.ErrSessionAuthority
		}
	default:
		return nil, clusterbootstrap.ErrSessionAuthority
	}
	call := req.Clone(req.Context())
	call.Header.Del("Authorization")
	return t.Transport.RoundTrip(call)
}

func firstHostKube(s clusterbootstrap.FirstHostSample) (*kubernetesAPIClient, error) {
	const path = "/etc/rancher/k3s/k3s.yaml"
	file, err := os.Open(path)
	if err != nil {
		return nil, errInitialNative
	}
	defer file.Close()
	meta, e := file.Stat()
	name, err := filepath.EvalSymlinks(path)
	if err != nil || e != nil || name != path || meta.Mode() != 0600 || meta.Size() < 1 || meta.Size() > clusterbootstrap.MaxK3sGeneratedKubeconfigBytes ||
		meta.Sys().(*syscall.Stat_t).Uid != 0 || meta.Sys().(*syscall.Stat_t).Nlink != 1 {
		return nil, errInitialNative
	}
	raw := make([]byte, meta.Size())
	defer clear(raw)
	if _, err := io.ReadFull(file, raw); err != nil {
		return nil, errInitialNative
	}
	cfg, err := firstHostTLS(raw, s.ClusterCA)
	if err != nil {
		return nil, err
	}
	transport := firstHostTransport{Transport: &http.Transport{TLSClientConfig: cfg}, refresh: func(ctx context.Context) error { return clusterbootstrap.RefreshFirstHostSample(ctx, s) }}
	return &kubernetesAPIClient{baseURL: "https://127.0.0.1:6443", httpClient: &http.Client{Transport: transport}}, nil
}

func runFirstHost(ctx context.Context, in io.Reader) error {
	var s clusterbootstrap.FirstHostSample
	data, err := io.ReadAll(io.LimitReader(in, (1<<20)+1))
	if err != nil || len(data) > 1<<20 || json.Unmarshal(data, &s) != nil {
		return clusterbootstrap.ErrSessionAuthority
	}
	exact, err := json.Marshal(s)
	if err != nil || !bytes.Equal(bytes.TrimSuffix(data, []byte("\n")), exact) || clusterbootstrap.CheckFirstHostSample(ctx, s) != nil ||
		!clusterbootstrap.InitialSignalVerified(s.Ubuntu, s.Signal) || s.Intent.SchemaDigest != clusterbootstrap.InitialSchemaDigest() ||
		!s.Archive.Matches(s.Consumed) || !initialReleaseBound(s.Intent, initialDevelopmentIdentity(s.Intent)) {
		return clusterbootstrap.ErrSessionAuthority
	}
	p, err := clusterbootstrap.InspectInitialReceipt(ctx, clusterbootstrap.FirstHostJournal)
	if err != nil || !p.Valid(s.Intent) || p.Sequence != s.Sequence || !p.Reached(initialDependencies) || p.Reached(bootstrapSeal) ||
		s.ClusterCA != p.Identity.ClusterCADigest || s.KubeUID != p.Binding.KubeSystemUID ||
		s.NodeUID != p.Identity.NodeUID || s.VoterID != p.Identity.VoterID {
		return clusterbootstrap.ErrSessionAuthority
	}
	kube, err := firstHostKube(s)
	if err != nil {
		return errors.Join(err, clusterbootstrap.FirstKubeClient)
	}
	defer kube.httpClient.CloseIdleConnections()
	return firstHostStep(ctx, s, p, kube)
}

func firstHostStep(ctx context.Context, s clusterbootstrap.FirstHostSample, p clusterbootstrap.InitialReceipt, k *kubernetesAPIClient) error {
	check := func(call context.Context) error { return clusterbootstrap.RecheckFirstHostSample(call, s) }
	source := s.Intent.Seed
	images, err := privateRevisionImages(ctx, s.Intent.Release, source.SourceSHA)
	if err != nil {
		return errors.Join(errInitialNative, clusterbootstrap.FirstCatalog)
	}
	resources, err := renderFirstHost(ctx, s, images, p)
	if err != nil {
		return errors.Join(err, clusterbootstrap.FirstRender)
	}
	plan := firstNative(k, s, resources, func(call context.Context) error { return clusterbootstrap.RefreshFirstHostSample(call, s) })
	plan.selectedKeys = func(call context.Context) (vpnClientKeys, error) {
		private, public, err := wireguardcontrol.InitialServerKeys(false)
		return vpnClientKeys{Private: private, Public: public}, err
	}
	if _, err := plan.recipe(); err != nil {
		return errors.Join(err, clusterbootstrap.FirstDatabaseRecipe)
	}
	owner := plan.owner(s.Intent, p.Binding.KubeSystemUID)
	// Nothing in the receipt or caller can override the local role images.
	media := initialHostMedia{intent: s.Intent, archive: s.Archive, consumed: func(call context.Context) (clusterbootstrap.ExternalImageProof, error) {
		return s.Consumed, check(call)
	}, staged: true}
	media.images = map[string]string{}
	for _, role := range permanentRoles {
		media.images[role] = images[role]
	}
	if !(clusterbootstrap.InitialWorkload{Role: "site-worker"}).ValidImage(images["site-worker"]) {
		return errInitialNative
	}
	launcher := initialSQLLauncher{kube: k, image: images["site-worker"]}
	var custody func(context.Context) error
	plan.initializer = func(ctx context.Context, q initialSQLRequest, guard func(context.Context) error) (initialSQLReply, error) {
		// Even the inspection helper is a Job creation. Bind its submission
		// to the same exclusive custody as the fixed SQL actions.
		return launcher.run(ctx, q, func(call context.Context) error {
			if custody == nil || guard == nil || guard(call) != nil {
				return clusterbootstrap.ErrSessionAuthority
			}
			return custody(call)
		})
	}
	host := initialCustody{Path: clusterbootstrap.FirstHostJournal, Intent: s.Intent, Clock: time.Now, Resolve: firstHostResolution}
	host.Signal = func(call context.Context) (initialSignalProfile, error) {
		return initialSignalProfile{MachineID: s.Node.MachineID, KubeSystemUID: p.Binding.KubeSystemUID, ServerSHA256: clusterbootstrap.K3sPins().ServerExecutable.SHA256, Ubuntu: s.Ubuntu, Profile: s.Signal}, clusterbootstrap.RefreshFirstHostSignal(call, s)
	}
	host.Authorize = func(call context.Context, actor initialActor, r initialRead) error {
		if actor != installer || r.NodeName != s.Node.Hostname || r.Bootstrap.KubeSystemUID != p.Binding.KubeSystemUID {
			return clusterbootstrap.ErrSessionAuthority
		}
		return check(call)
	}
	var snapshot initialRead
	var identity initialIdentity
	host.prerequisites = func(call context.Context, receipt initialReceipt, locked func(context.Context) error) error {
		if clusterbootstrap.InitialReceipt(receipt) != p || check(call) != nil || locked(call) != nil {
			return clusterbootstrap.ErrSessionAuthority
		}
		fence := func(call context.Context) error {
			if check(call) != nil {
				return clusterbootstrap.ErrSessionAuthority
			}
			return locked(call)
		}
		r := initialRead{Server: observationPresent, ServerVerified: true, Dependencies: observationPresent, DependenciesReady: true,
			Bootstrap: bootstrapObservation{OriginalHostVerified: true, SQL: observationAbsent, KubeSystemUID: p.Binding.KubeSystemUID}}
		id := initialIdentity{Intent: s.Intent, ClusterCADigest: s.ClusterCA, NodeUID: p.Identity.NodeUID, VoterID: p.Identity.VoterID}
		member, err := plan.identity(call, s.Intent, &r, &id, nil, nil)
		if err != nil {
			return errors.Join(err, clusterbootstrap.FirstMember)
		}
		r.Current = true
		custody = fence
		if err := resources.controller(call, k, p, member, owner, images, &r); err != nil {
			return errors.Join(err, clusterbootstrap.FirstController)
		}
		if err := firstHostQuiescent(call, k, p, member, images["api-backend"]); err != nil {
			return errors.Join(err, clusterbootstrap.FirstQuiescence)
		}
		r.NoConflicts, r.SchemaJob = true, observationAbsent
		if !p.Reached(initialWireGuard) || p.Reached(initialBindController) {
			if err := firstArtifactStorage(initialKubeReader(call, k), s.Intent.ProfileDigest); err != nil {
				return errors.Join(err, clusterbootstrap.FirstArtifacts)
			}
		}
		if err := resources.prepare(call, k, p, member, owner, fence); err != nil {
			return errors.Join(err, clusterbootstrap.FirstDependencies)
		}
		if !p.Reached(initialWireGuard) {
			secret, err := plan.named(call, initialSecretPrefix+initialWireGuardName)
			if err != nil || secret != nil || fence(call) != nil || clusterbootstrap.RefreshFirstHostSample(call, s) != nil {
				return errors.Join(errInitialNative, clusterbootstrap.FirstWireGuard)
			}
			if _, _, err := wireguardcontrol.InitialServerKeys(true); err != nil {
				return errors.Join(errInitialNative, clusterbootstrap.FirstWireGuard)
			}
		}
		// Only this pre-seal API child holds the original allocation and
		// journal, with verified quiescence. Never mint on a later slot.
		if p.PendingExternal() == initialDependencies || p.Reached(initialBindController) {
			if err := engineidentity.FirstAPIIdentity(s.Intent.ProfileDigest, p.PendingExternal() == initialDependencies, func() error { return fence(call) }); err != nil {
				return errors.Join(err, clusterbootstrap.FirstSigning)
			}
		}
		snapshot, identity = r, id
		return fence(call)
	}
	host.Read = func(call context.Context, actor initialActor) (initialRead, initialIdentity, error) {
		if actor != installer || !snapshot.Current {
			return initialRead{}, initialIdentity{}, clusterbootstrap.ErrSessionAuthority
		}
		return snapshot, identity, check(call)
	}
	host.Apply = func(call context.Context, step bootstrapAction, r initialRead, guard func(context.Context) error) error {
		if step != initialController || !p.Reached(bootstrapRecordCR) {
			return clusterbootstrap.ErrSessionAuthority
		}
		return resources.createController(call, k, s.Node.Hostname, owner, guard)
	}
	if err := reconcileProtectedFirstBoot(ctx, host, media, plan); err != nil {
		// Preserve the innermost allowlisted check before the phase fallback.
		return errors.Join(err, clusterbootstrap.FirstReconcile)
	}
	return nil
}

func firstNative(k *kubernetesAPIClient, s clusterbootstrap.FirstHostSample, resources firstResources, check func(context.Context) error) initialNativePlan {
	return initialNativePlan{kube: k, cluster: resources.Cluster, clusterDigest: fmt.Sprintf("sha256:%x", sha256.Sum256(resources.Cluster)), manifestDigest: s.Intent.ManifestDigest, operand: resources.Operand, postgresIndex: s.Archive.Reference, osVersion: "Ubuntu " + s.Ubuntu,
		voter: func(call context.Context) (clusterbootstrap.K3sJoinedNodeIdentity, string, []byte, error) {
			return s.Node, s.Member, s.Members, check(call)
		}}
}
