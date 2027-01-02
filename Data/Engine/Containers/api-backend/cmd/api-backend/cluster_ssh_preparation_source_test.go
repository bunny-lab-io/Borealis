package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func sshPreparationSecretFixture() map[string]any {
	data := map[string]string{}
	for k, v := range sshPreparationRuntimeFixture() {
		data[k] = base64.StdEncoding.EncodeToString([]byte(v))
	}
	data["BOREALIS_REPO_ROOT"] = base64.StdEncoding.EncodeToString([]byte("/not-transferred"))
	return map[string]any{"apiVersion": "v1", "kind": "Secret", "type": "Opaque", "metadata": map[string]any{"name": "borealis-api-backend-runtime-env", "namespace": "borealis", "uid": "44444444-4444-4444-8444-444444444444", "resourceVersion": "100"}, "data": data}
}

func TestClusterSSHPreparationSourceFreshAuthorityAndPrivateReceipt(t *testing.T) {
	for _, mode := range []string{"success", "replacement", "inconsistent source networks", "authority lost", "claim drift", "source release drift", "source boot drift", "network UID", "wrong management link", "network version", "missing network", "link drift during read", "link changed later", "Secret changed during read", "Secret replaced later", "Secret revision later", "Secret content later", "secret missing setting", "secret error", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			cohort, source, lease, baseline := sshPreparationFixture(t)
			if mode == "replacement" || mode == "inconsistent source networks" {
				target := cohort.Targets[1]
				source.Members = append(source.Members, clusterSSHSourceMember{NodeID: newClusterUUID(), NodeUID: newClusterUUID(), Name: target.Report.Hostname, Address: target.Binding.Address, MachineID: target.Report.MachineID, BootID: target.Report.BootID})
				source.ActiveSize, source.DesiredSize, source.Status = 2, 3, "Degraded Quorum"
				cohort.Targets = cohort.Targets[:1]
			}
			current := clusterSSHPreparationAuthority{Cohort: cohort, Source: source, Lease: lease, Baseline: baseline, K3sVersion: "v1.36.3+k3s1"}
			// The replacement fixture has two survivors and four sequential network Jobs.
			// Model the time left after the initial storage read in the 60s broker scope.
			budget := clusterSSHSourceSnapshotTimeout
			if mode == "replacement" {
				budget = clusterSSHReadOnlySnapshotTimeout - 12*time.Second
			}
			deadline := time.Now().Add(budget)
			ctx, cancel := context.WithDeadline(context.Background(), deadline)
			defer cancel()
			authorityCalls, secretCalls, networkCalls := 0, 0, 0
			authority := func(context.Context) (clusterSSHPreparationAuthority, error) {
				authorityCalls++
				raw, _ := json.Marshal(current)
				var copy clusterSSHPreparationAuthority
				_ = json.Unmarshal(raw, &copy)
				copy.Cohort.ObservedAt += int64(authorityCalls)
				if mode == "authority lost" {
					return copy, errors.New("synthetic-private-authority")
				}
				if authorityCalls > 1 {
					if mode == "claim drift" {
						copy.Lease.Generation++
					}
					if mode == "source release drift" {
						copy.Baseline.SourceSHA = strings.Repeat("b", 40)
					}
				}
				return copy, nil
			}
			secret := sshPreparationSecretFixture()
			get := func(ctx context.Context, path string, out any) error {
				var object any
				switch path {
				case "/api/v1/namespaces/kube-system":
					object = map[string]any{"metadata": map[string]any{"uid": source.KubeSystemUID}}
				case "/api/v1/nodes":
					node := sshSourceKubernetesFixture(source.Members[0])
					if mode == "source boot drift" {
						node["status"].(map[string]any)["nodeInfo"].(map[string]any)["bootID"] = newClusterUUID()
					}
					items := []any{node}
					for _, member := range source.Members[1:] {
						items = append(items, sshSourceKubernetesFixture(member))
					}
					object = map[string]any{"items": items}
				case clusterSSHRuntimeSecretPath:
					secretCalls++
					if mode == "secret error" {
						return errors.New("synthetic-private-kubernetes")
					}
					if mode == "cancel" {
						cancel()
					}
					if mode == "Secret changed during read" && secretCalls > 1 {
						secret["metadata"].(map[string]any)["resourceVersion"] = "101"
					}
					if mode == "secret missing setting" {
						delete(secret["data"].(map[string]string), "BOREALIS_OPERATOR_SECRET")
					}
					object = secret
				default:
					t.Fatal("unexpected source GET")
				}
				raw, _ := json.Marshal(object)
				return json.Unmarshal(raw, out)
			}
			network := func(ctx context.Context, member clusterSSHSourceMember) (clusterbootstrap.SourceNetwork, error) {
				if got, ok := ctx.Deadline(); !ok || !got.Equal(deadline) {
					t.Fatalf("network observation lost broker deadline: got %v, want %v", got, deadline)
				}
				networkCalls++
				value := sshSourceNetworkFixture(member, "v1.36.3+k3s1")
				if (mode == "link drift during read" && networkCalls > len(source.Members)) || (mode == "link changed later" && networkCalls > 2*len(source.Members)) {
					value.ManagementLink.NetworkNamespace++
				}
				if mode == "wrong management link" {
					value.ManagementLink.Address = "192.168.90.99/24"
				}
				if mode == "network UID" {
					value.NodeUID = newClusterUUID()
				}
				if mode == "network version" {
					value.K3sVersion = "v1.36.4+k3s1"
				}
				if mode == "missing network" {
					value.PodCIDR = ""
				}
				if mode == "inconsistent source networks" && member.Name != source.Members[0].Name {
					value.PodCIDR = "10.44.0.0/16"
				}
				return value, nil
			}
			read := newClusterSSHPreparationSnapshotRead(authority, get, network)
			if mode == "replacement" {
				oversized, stop := context.WithTimeout(context.Background(), 2*clusterSSHReadOnlySnapshotTimeout)
				defer stop()
				for _, unbound := range []context.Context{context.Background(), oversized} {
					if _, err := read(unbound); err == nil || authorityCalls != 0 || networkCalls != 0 {
						t.Fatal("source read accepted work outside the bounded broker scope")
					}
				}
			}
			started := time.Now()
			value, err := read(ctx)
			expected, settings := value.Expected, value.Settings
			later := strings.HasSuffix(mode, "later")
			if mode == "success" || mode == "replacement" || later {
				if err != nil || expected.Validate() != nil || !reflect.DeepEqual(settings, sshPreparationRuntimeFixture()) || authorityCalls != 2 || secretCalls != 2 {
					t.Fatalf("source read failed: %v", err)
				}
				if networkCalls != 2*len(source.Members) || validateClusterSSHSourceNetworks(current, value.Sources) != nil || value.started.Before(started) {
					t.Fatal("source links not freshly observed twice")
				}
				// A consumer cannot change the retained peer expectation through aliases.
				value.Sources[0].ManagementLink.MAC = "02:00:00:00:00:ff"
				if mode == "Secret replaced later" {
					secret["metadata"].(map[string]any)["uid"] = newClusterUUID()
				}
				if mode == "Secret revision later" {
					secret["metadata"].(map[string]any)["resourceVersion"] = "101"
				}
				if mode == "Secret content later" {
					secret["data"].(map[string]string)["BOREALIS_REPO_ROOT"] = base64.StdEncoding.EncodeToString([]byte("/changed"))
				}
				nextValue, nextErr := read(ctx)
				next, nextSettings := nextValue.Expected, nextValue.Settings
				if later {
					if nextErr == nil || nextSettings != nil {
						t.Fatal("changed source receipt retained")
					}
				} else if nextErr != nil || !reflect.DeepEqual(expected, next) || !reflect.DeepEqual(settings, nextSettings) {
					t.Fatal("fresh equivalent read failed")
				}
			} else if err != clusterbootstrap.ErrPreparationConfig || settings != nil {
				t.Fatal("unsafe source read accepted or private error returned")
			}
		})
	}
}

func TestClusterSSHPreparationPrivateKubernetesHTTPBoundary(t *testing.T) {
	var requests, redirected atomic.Int32
	var mode atomic.Value
	mode.Store("success")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path == "/leak" {
			redirected.Add(1)
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != clusterSSHRuntimeSecretPath || r.Header.Get("Authorization") != "Bearer synthetic-private-token" {
			t.Error("unexpected private request")
		}
		switch mode.Load().(string) {
		case "redirect":
			http.Redirect(w, r, "/leak", http.StatusFound)
		case "failure":
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "synthetic-private-response")
		case "large":
			_, _ = io.WriteString(w, strings.Repeat("s", (2<<20)+1))
		default:
			_ = json.NewEncoder(w).Encode(sshPreparationSecretFixture())
		}
	}))
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	defer transport.CloseIdleConnections()
	kube := &kubernetesAPIClient{baseURL: server.URL, token: "synthetic-private-token", httpClient: &http.Client{Transport: transport}}
	var raw json.RawMessage
	if err := kube.getClusterSSHPreparationJSON(context.Background(), clusterSSHRuntimeSecretPath, &raw); err != nil {
		t.Fatal(err)
	}
	if _, err := clusterbootstrap.ParsePreparationRuntimeSecret(raw, sshPreparationConfigurationFixture(t, false).Baseline); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"redirect", "failure", "large"} {
		mode.Store(bad)
		raw = nil
		if err := kube.getClusterSSHPreparationJSON(context.Background(), clusterSSHRuntimeSecretPath, &raw); err != clusterbootstrap.ErrPreparationConfig || raw != nil {
			t.Fatal("private response boundary failed")
		}
	}
	if redirected.Load() != 0 {
		t.Fatal("credential-bearing redirect followed")
	}
	before := requests.Load()
	if err := kube.getClusterSSHPreparationJSON(context.Background(), "/api/v1/secrets", &raw); err == nil || requests.Load() != before {
		t.Fatal("unbounded secret path accepted")
	}
	kube.baseURL = "http://127.0.0.1"
	if err := kube.getClusterSSHPreparationJSON(context.Background(), clusterSSHRuntimeSecretPath, &raw); err == nil {
		t.Fatal("plaintext source accepted")
	}
	kube.baseURL = server.URL
	kube.httpClient = &http.Client{}
	if err := kube.getClusterSSHPreparationJSON(context.Background(), clusterSSHRuntimeSecretPath, &raw); err == nil {
		t.Fatal("untrusted source TLS accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := kube.getClusterSSHPreparationJSON(ctx, clusterSSHRuntimeSecretPath, &raw); err == nil {
		t.Fatal("cancelled private read accepted")
	}
}

func TestClusterSSHPreparationSourceWaitHonorsCancellation(t *testing.T) {
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	authority := func(context.Context) (clusterSSHPreparationAuthority, error) {
		close(entered)
		<-release
		return clusterSSHPreparationAuthority{}, clusterbootstrap.ErrPreparationConfig
	}
	read := newClusterSSHPreparationSourceRead(authority, func(context.Context, string, any) error { return nil }, func(context.Context, clusterSSHSourceMember) (clusterbootstrap.SourceNetwork, error) {
		return clusterbootstrap.SourceNetwork{}, nil
	})
	go func() { defer close(done); _, _, _ = read(context.Background()) }()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() { _, _, err := read(ctx); result <- err }()
	select {
	case err := <-result:
		if err != clusterbootstrap.ErrPreparationConfig {
			t.Error("cancelled reader did not fail closed")
		}
	case <-time.After(time.Second):
		t.Error("cancelled reader blocked behind another observation")
	}
	close(release)
	<-done
}

// The same protected build reads the approved source and publishes both
// joining hosts. Neither the founder Secret nor caller input selects the mode.
func TestClusterSSHPreparationSourceMemberProjection(t *testing.T) {
	cohort, source, lease, ordinary := sshPreparationFixture(t)
	release, _, _ := prepareTestDevelopmentCatalog(t, true, ordinary.SourceSHA)
	baseline := clusterBaselineExpected(release, ordinary.SourceSHA)
	if baseline.Validate() != nil || baseline.Development == "" {
		t.Fatal("missing development binding")
	}
	version := clusterbootstrap.K3sPins().Version
	authority := func(context.Context) (clusterSSHPreparationAuthority, error) {
		return clusterSSHPreparationAuthority{Cohort: cohort, Source: source, Lease: lease, Baseline: baseline, K3sVersion: version}, nil
	}
	object := sshPreparationConfigurationSecret()
	data := object["data"].(map[string]string)
	delete(data, "BOREALIS_DATABASE_URL")
	delete(data, "POSTGRES_PASSWORD")
	set := func(k, v string) { data[k] = base64.StdEncoding.EncodeToString([]byte(v)) }
	set("BOREALIS_ENGINE_NETWORK_MODE", "local")
	set("BOREALIS_AGENT_ENGINE_CA_PEM_B64", base64.StdEncoding.EncodeToString(newAegisTestCA(t, time.Now(), 1).pem))
	set("BOREALIS_DB_SSLMODE", "require")
	set("BOREALIS_CLUSTER_SIZING_RANK", "2")
	set("BOREALIS_CLUSTER_SIZING_MEMORY_MIB", "32768")
	set("BOREALIS_POSTGRES_DB_MEMORY_LIMIT", "12Gi")
	set("TZ", "America/Denver")
	for _, svc := range []string{"API_BACKEND", "JOB_SCHEDULER", "SITE_WORKER", "WEBUI_FRONTEND", "TRAEFIK_EDGE", "REMOTE_DESKTOP_GUACD", "WIREGUARD_TUNNEL"} {
		set("BOREALIS_"+svc+"_PIDS_LIMIT", "512")
	}
	set("BOREALIS_SITE_WORKER_MEMORY_LIMIT", "512m")
	set("BOREALIS_SITE_WORKER_CPU_LIMIT", "1")
	set("BOREALIS_K3S_PEER_CIDRS", "")
	set("BOREALIS_CLUSTER_NODE_NAME", "wrong-founder")
	get := func(ctx context.Context, path string, out any) error {
		var v any
		switch path {
		case "/api/v1/namespaces/kube-system":
			v = map[string]any{"metadata": map[string]any{"uid": source.KubeSystemUID}}
		case "/api/v1/nodes":
			v = map[string]any{"items": []any{sshSourceKubernetesFixture(source.Members[0])}}
		case clusterSSHRuntimeSecretPath:
			v = object
		default:
			t.Fatal("unexpected private read")
		}
		raw, _ := json.Marshal(v)
		return json.Unmarshal(raw, out)
	}
	network := func(ctx context.Context, m clusterSSHSourceMember) (clusterbootstrap.SourceNetwork, error) {
		return sshSourceNetworkFixture(m, version), nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), clusterSSHSourceSnapshotTimeout)
	defer cancel()
	read := func() (clusterSSHPreparationSnapshot, error) {
		return newClusterSSHPreparationSnapshotRead(authority, get, network)(ctx)
	}
	if !clusterbootstrap.PrivateInitialization || clusterbootstrap.IsPairExecutor() {
		if _, err := read(); err == nil {
			t.Fatal("ordinary build accepted protected runtime")
		}
		object = sshPreparationSecretFixture()
		if _, err := read(); err != nil {
			t.Fatal("ordinary development baseline rejected", err)
		}
		return
	}
	for _, target := range cohort.Targets {
		lease.TargetID, lease.Generation = target.Binding.TargetID, target.Generation+1
		v, err := read()
		if err != nil {
			t.Fatal("protected source rejected", err)
		}
		if _, err := clusterSSHPreparationConfigurationReceiptFromSettings(baseline, clusterSSHParentProof{Cohort: cohort, Source: source}, strings.Repeat("a", 64), version, v.Settings, v.Observation, v.Sources); err != nil {
			t.Fatal("protected configuration plan rejected", err)
		}
		c, err := clusterbootstrap.NewPreparationConfiguration(v.Expected, v.Settings)
		if err != nil {
			t.Fatal(err)
		}
		wire, err := c.Export()
		if err != nil {
			t.Fatal(err)
		}
		imported, err := clusterbootstrap.ImportPreparationConfiguration(wire, v.Expected)
		if err != nil {
			t.Fatal(err)
		}
		env, err := imported.Environment()
		if err != nil {
			t.Fatal(err)
		}
		values := map[string]string{}
		for _, line := range strings.Split(strings.TrimSpace(string(env)), "\n") {
			key, value, _ := strings.Cut(line, "=")
			values[key] = value
		}
		if values["BOREALIS_CLUSTER_NODE_NAME"] != target.Report.Hostname || values["BOREALIS_K3S_PEER_CIDRS"] != strings.Join(v.Expected.PeerAddresses, "/32,")+"/32" ||
			values["BOREALIS_K3S_INSTALL_VERSION"] != version || values["BOREALIS_K3S_CLUSTER_CIDR"] != v.Sources[0].PodCIDR || values["BOREALIS_K3S_SERVICE_CIDR"] != v.Sources[0].ServiceCIDR ||
			values["BOREALIS_DB_SSLMODE"] != "require" || values["BOREALIS_OPERATOR_SECRET"] == "" {
			t.Fatal("protected target settings changed")
		}
		for _, key := range []string{"POSTGRES_PASSWORD", "BOREALIS_DATABASE_URL", "PGPASSFILE", "BOREALIS_REPO_ROOT"} {
			if _, present := values[key]; present {
				t.Fatal("unexpected target setting", key)
			}
		}
		if _, err := clusterbootstrap.NewPreparationConfiguration(v.Expected, sshPreparationRuntimeFixture()); err == nil {
			t.Fatal("legacy settings accepted for protected target")
		}
	}
	for _, k := range []string{"BOREALIS_DATABASE_URL", "BOREALIS_POSTGRES_PASSWORD", "POSTGRES_PASSWORD", "PGPASSWORD", "PGSERVICE", "PGPASSFILE", "BOREALIS_DB_SSLMODE", "POSTGRES_USER", "POSTGRES_DB", "BOREALIS_ENGINE_NETWORK_MODE", "BOREALIS_AGENT_ENGINE_CA_PEM_B64"} {
		prior, exists := data[k]
		set(k, "private-invalid")
		if _, err := read(); !errors.Is(err, clusterbootstrap.ErrPreparationConfig) {
			t.Fatal("accepted changed", k)
		}
		if exists {
			data[k] = prior
		} else {
			delete(data, k)
		}
	}
	for key, invalid := range map[string]string{"TZ": "../UTC", "BOREALIS_WIREGUARD_TUNNEL_PIDS_LIMIT": "0", "BOREALIS_SITE_WORKER_PIDS_LIMIT": "0", "BOREALIS_SITE_WORKER_MEMORY_LIMIT": ""} {
		prior := data[key]
		set(key, invalid)
		if _, err := read(); err == nil {
			t.Fatal("unsafe renderer input", key)
		}
		delete(data, key)
		if _, err := read(); err == nil {
			t.Fatal("missing renderer input", key)
		}
		data[key] = prior
	}
	delete(data, "BOREALIS_DB_SSLMODE")
	if _, err := read(); err == nil {
		t.Fatal("missing TLS mode")
	}
}
