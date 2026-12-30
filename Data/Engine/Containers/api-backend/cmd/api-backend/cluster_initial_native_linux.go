package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Original-host adapter only. It never acquires credentials or uses the
// controller's service account. The privileged host resolves the *local*
// authenticated recipe, projected key source and installation-bound transport.
// No argument, API, cluster operation or workload can select this path.
type initialNativePlan struct {
	kube         *kubernetesAPIClient
	voter        func(context.Context) (clusterbootstrap.K3sJoinedNodeIdentity, string, []byte, error)
	selectedKeys func(context.Context) (vpnClientKeys, error)
	// One authenticated JSON document emitted from initial_cluster, distinct
	// from the other class and schedule objects in the same release.
	cluster                       []byte
	clusterDigest, manifestDigest string
	// Keep initial-images.json's version-bearing operand independent from
	// the digest-only Reference proven by the staged PostgreSQL archive.
	operand, postgresIndex string
	initializer            func(context.Context, initialSQLRequest, func(context.Context) error) (initialSQLReply, error)
	osVersion              string
}

const initialSecretPrefix = "/api/v1/namespaces/borealis/secrets/"

var errInitialNative = errors.New("initial host resource identity unavailable or conflicting")

// WireGuard and CNPG are the only create-only named resources observed here.
// A proxy 404, denial or incomplete object cannot authorize creation.
type initialNamedObservation struct {
	clusterNativeObservationObject
	missing bool
}

func (n *initialNamedObservation) readMissing(path string, body io.Reader) error {
	prefix, kind, group := initialSecretPrefix, "secrets", ""
	if path == clusterSSHStoragePostgresPath {
		prefix, kind, group = strings.TrimSuffix(path, "borealis-postgres"), "clusters", "postgresql.cnpg.io"
	} else if path == expansionProjection {
		prefix, kind, group = strings.TrimSuffix(path, "borealis"), "borealisclusters", "engine.borealis.io"
	} else if path != initialSecretPrefix+initialWireGuardName {
		return errInitialNative
	}
	missing, err := originalResourceMissing(path, prefix, kind, group, body)
	n.missing = missing
	return err
}

func (p initialNativePlan) named(ctx context.Context, path string) (map[string]any, error) {
	var observed initialNamedObservation
	if (path != initialSecretPrefix+initialWireGuardName && path != clusterSSHStoragePostgresPath && path != expansionProjection) ||
		p.kube.clusterSSHPrivateJSON(ctx, http.MethodGet, path, nil, &observed) != nil || ctx.Err() != nil ||
		observed.missing != (observed.clusterNativeObservationObject == nil) {
		return nil, errInitialNative
	}
	return observed.clusterNativeObservationObject, nil
}

func (p initialNativePlan) identity(ctx context.Context, intent initialIntent, r *initialRead, id *initialIdentity, voterName, boot *string) (topologyMember, error) {
	var node json.RawMessage
	var ns clusterNativeObservationObject
	invalid := func() (topologyMember, error) { return topologyMember{}, errInitialNative }
	expected, name, members, err := p.voter(ctx)
	if err != nil || expected.MachineID != intent.Seed.MachineID || !clusterSSHStorageName(expected.Hostname) ||
		p.kube.clusterSSHPrivateJSON(ctx, http.MethodGet, "/api/v1/namespaces/kube-system", nil, &ns) != nil ||
		p.kube.clusterSSHPrivateJSON(ctx, http.MethodGet, "/api/v1/nodes/"+expected.Hostname, nil, &node) != nil {
		return invalid()
	}
	kube, ok := clusterSSHStorageMetadata(ns, "v1", "Namespace", "")
	n, v, err := clusterbootstrap.ObserveInitialVoter(node, members, expected, name)
	if !ok || kube.Name != "kube-system" || err != nil || ctx.Err() != nil ||
		(r.Bootstrap.KubeSystemUID != "" && r.Bootstrap.KubeSystemUID != kube.UID) ||
		(id.NodeUID != "" && id.NodeUID != n.NodeUID) || (id.VoterID != 0 && id.VoterID != v.ID) ||
		(r.NodeName != "" && r.NodeName != n.Hostname) {
		return invalid()
	}
	if boot != nil {
		*boot = expected.BootID
	}
	if voterName != nil {
		*voterName = name
	}
	r.Bootstrap.KubeSystemUID, r.NodeName, id.NodeUID, id.VoterID = kube.UID, n.Hostname, n.NodeUID, v.ID
	return topologyMember{NodeID: intent.Seed.OriginalNodeID, MachineID: n.MachineID, Name: n.Hostname, UID: n.NodeUID, VoterID: v.ID, Address: n.Address}, nil
}

// Resolve the same intent and recipe even when only the acknowledgement was
// lost. Do not put key bytes, host identity or an execution grant in metadata.
func (p initialNativePlan) owner(intent initialIntent, kubeUID string) string {
	raw, _ := json.Marshal([]any{intent, kubeUID, p.clusterDigest})
	return fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
}

// Only the original loader can supply the selected key pair. Re-reading a
// projected Secret is not authority to mint or rotate credentials.
func (p initialNativePlan) keys(ctx context.Context, owner string) (initialWireGuardBinding, error) {
	pair, err := p.selectedKeys(ctx)
	digest := initialWireGuardDigest(pair)
	if err != nil || digest == "" {
		return initialWireGuardBinding{}, errInitialNative
	}
	obj, err := p.named(ctx, initialSecretPrefix+initialWireGuardName)
	if err != nil {
		return initialWireGuardBinding{}, err
	}
	if obj == nil {
		return initialWireGuardBinding{Read: observationAbsent, PublicDigest: digest}, nil
	}
	b, ok := observeInitialWireGuard(obj, owner, digest)
	if !ok {
		return initialWireGuardBinding{}, errInitialNative
	}
	return b, nil
}

// Join real native observations and conditional creates to the protected
// journal. The host still owns preflight, K3s and dependency delivery, native
// settlement, controller creation and each live fence.
// The returned boundary cannot claim controller authority.
func protectedInitialInstaller(host initialCustody, p initialNativePlan) (*initialCustody, error) {
	if !host.Intent.Valid() || host.Intent.ManifestDigest != p.manifestDigest || host.Read == nil || host.Apply == nil ||
		host.Resolve == nil || host.Authorize == nil || host.Signal == nil || host.Clock == nil || p.voter == nil ||
		p.selectedKeys == nil || p.kube == nil || p.kube.httpClient == nil || p.osVersion == "" {
		return nil, errInitialNative
	}
	u, err := url.Parse(p.kube.baseURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" && u.Path != "/" {
		return nil, errInitialNative
	}
	client := *p.kube
	p.kube = &client
	recipe, err := p.recipe()
	if err != nil {
		return nil, err
	}
	bound := host
	var member topologyMember // scoped to the journal's exclusive decision
	bound.Read = func(ctx context.Context, actor initialActor) (initialRead, initialIdentity, error) {
		if actor != installer {
			return initialRead{}, initialIdentity{}, clusterbootstrap.ErrSessionAuthority
		}
		r, id, err := host.Read(ctx, actor)
		if err != nil || r.Server != observationPresent || !r.ServerVerified {
			return r, id, err
		}
		member, err = p.identity(ctx, host.Intent, &r, &id, nil, nil)
		if err != nil || !r.DependenciesReady || r.Dependencies != observationPresent {
			return r, id, err
		}
		owner := p.owner(host.Intent, r.Bootstrap.KubeSystemUID)
		r.WireGuard, err = p.keys(ctx, owner)
		if err != nil {
			return r, id, err
		}
		err = p.observeDatabase(ctx, owner, recipe, member, host.Intent, &r)
		if err == nil && r.SchemaCommitted && host.Intent.SchemaDigest == clusterbootstrap.InitialSchemaDigest() {
			q := initialSQLRequest{Intent: host.Intent, Member: member, Storage: r.Bootstrap.Live.Identity}
			if id.MigrationDigest != "" && id.MigrationDigest != q.migrationDigest() {
				return r, id, errInitialNative
			}
			id.MigrationDigest = q.migrationDigest()
		}
		return r, id, err
	}
	bound.Apply = func(ctx context.Context, a bootstrapAction, r initialRead, check func(context.Context) error) error {
		owner := p.owner(host.Intent, r.Bootstrap.KubeSystemUID)
		var path string
		var obj map[string]any
		switch a {
		case initialWireGuard:
			pair, err := p.selectedKeys(ctx)
			if err != nil || !r.WireGuard.Pending() || initialWireGuardDigest(pair) != r.WireGuard.PublicDigest {
				return errInitialNative
			}
			path = strings.TrimSuffix(initialSecretPrefix, "/")
			obj = map[string]any{"apiVersion": "v1", "kind": "Secret", "type": "Opaque", "immutable": true,
				"metadata": map[string]any{"name": initialWireGuardName, "namespace": "borealis"},
				"data":     map[string][]byte{"server_private.key": []byte(pair.Private + "\n"), "server_public.key": []byte(pair.Public + "\n")}}
		case bootstrapCreateDB:
			// CNPG will not take ownership of an existing foreign Secret.
			if _, err := observeInitialCredential(ctx, p.kube, nil); err != nil {
				return err
			}
			path = strings.TrimSuffix(clusterSSHStoragePostgresPath, "/borealis-postgres")
			obj = recipe
		case initialSchema:
			return p.installInitialSchema(ctx, member, host.Intent, r, check)
		case bootstrapSeedSQL:
			return p.seed(ctx, member, host.Intent, r, check)
		default:
			return host.Apply(ctx, a, r, check)
		}
		clusterSSHStorageMap(obj, "metadata")["annotations"] = map[string]string{initialOwnerAnnotation: owner}
		if check(ctx) != nil || ctx.Err() != nil {
			return clusterbootstrap.ErrSessionAuthority
		}
		// Admission or connection errors may include the rejected data. Never
		// retain payloads. The next decision requires separate UID readback.
		var reply json.RawMessage
		if p.kube.clusterSSHPrivateJSON(ctx, http.MethodPost, path, obj, &reply) != nil {
			return clusterbootstrap.ErrMutationUnknown
		}
		return nil
	}
	return &bound, nil
}

// The caller validates typed Pod metadata, including UID and absence of
// deletionTimestamp. Mirror conversion_writers.terminal for retained Job and
// Deployment Pods. Phase alone cannot prove exit or storage detachment.
func initialCompletedPod(pod map[string]any) bool {
	status, spec := clusterSSHStorageMap(pod, "status"), clusterSSHStorageMap(pod, "spec")
	if !textInSet(clusterSSHStorageText(status, "phase"), "Failed", "Succeeded") {
		return false
	}
	for _, keys := range [][2]string{{"containers", "containerStatuses"}, {"initContainers", "initContainerStatuses"}, {"ephemeralContainers", "ephemeralContainerStatuses"}} {
		if keys[0] != "containers" && clusterSSHStorageEmptyList(spec[keys[0]]) && clusterSSHStorageEmptyList(status[keys[1]]) {
			continue
		}
		declared, states := anySlice(spec[keys[0]]), anySlice(status[keys[1]])
		if len(declared) == 0 || len(declared) != len(states) {
			return false
		}
		names := make(map[string]bool, len(declared))
		for _, item := range declared {
			container, _ := item.(map[string]any)
			name := clusterSSHStorageText(container, "name")
			if name == "" || names[name] {
				return false
			}
			names[name] = true
		}
		for _, item := range states {
			state, _ := item.(map[string]any)
			name := clusterSSHStorageText(state, "name")
			current := clusterSSHStorageMap(state, "state")
			end := clusterSSHStorageMap(current, "terminated")
			_, exit := clusterSSHStorageInteger(end["exitCode"])
			finished, err := time.Parse(time.RFC3339Nano, clusterSSHStorageText(end, "finishedAt"))
			if !names[name] || state["ready"] != false || len(current) != 1 || !exit || err != nil || finished.IsZero() {
				return false
			}
			delete(names, name)
		}
	}
	return true
}
