//go:build borealis_c2 && !borealis_initial_db

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	cb "borealis/api-backend/internal/clusterbootstrap"
)

// One child for one authenticated exchange. No HTTP listener, generic
// command, installer capability, forwarded kubeconfig or parent SQL access.
func runSealedHost(ctx context.Context, in io.Reader, out io.Writer) error {
	var c cb.PostSealCall
	data, err := io.ReadAll(io.LimitReader(in, (1<<20)+1))
	if err != nil || len(data) > 1<<20 || json.Unmarshal(data, &c) != nil {
		return cb.ErrSessionAuthority
	}
	exact, err := json.Marshal(c)
	if err != nil || !bytes.Equal(exact, data) || !c.Request.Valid(time.Now()) {
		return cb.ErrSessionAuthority
	}
	ctx, cancel := context.WithDeadline(ctx, time.UnixMilli(c.Request.Expires))
	defer cancel()
	inventory, link := os.NewFile(3, "first-allocation"), os.NewFile(4, "sealed-child")
	defer inventory.Close()
	defer link.Close()
	conn, err := c.Parent(ctx, inventory, link)
	if err != nil {
		return err
	}
	defer conn.Close()
	peer := func(call context.Context) error { return cb.CheckPostSealParent(call, conn, false) }
	if peer(ctx) != nil {
		return cb.ErrSessionAuthority
	}
	s := c.Sample
	p, err := cb.InspectInitialReceipt(ctx, cb.FirstHostJournal)
	if err != nil || !c.Matches(p, time.Now()) || s.Intent.SchemaDigest != cb.InitialSchemaDigest() ||
		!initialReleaseBound(s.Intent, initialDevelopmentIdentity(s.Intent)) {
		return cb.ErrSessionAuthority
	}
	images, err := privateRevisionImages(ctx, s.Intent.Release, s.Intent.Seed.SourceSHA)
	if err != nil {
		return errInitialNative
	}
	d, err := renderFirstHost(ctx, s, images, p)
	if err != nil {
		return err
	}
	k, err := firstHostKube(s)
	if err != nil {
		return err
	}
	// Only this root process opens the local system:admin TLS identity.
	// K3s grants it administrative privileges. The enforcing boundaries are
	// the verified fixed child and its typed operations, not narrower RBAC.
	t := k.httpClient.Transport.(firstHostTransport)
	t.refresh = func(call context.Context) error { return cb.CheckPostSealParent(call, conn, true) }
	k.httpClient.Transport = sealedTransport{t, c.Request}
	k.httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return cb.ErrSessionAuthority }
	defer k.httpClient.CloseIdleConnections()
	answer, err := d.sealedControl(ctx, k, p, c, images, peer)
	if err != nil || peer(ctx) != nil {
		return cb.ErrSessionAuthority
	}
	reply, err := json.Marshal(answer)
	if err != nil {
		return err
	}
	if _, err := cb.ParseInitialAnswer(reply, c.Request, c.Caller); err != nil {
		return err
	}
	_, err = out.Write(reply)
	return err
}

// No general API proxy. These requests originate in fixed, private Go
// consumers. In particular no caller data chooses the URL or request body.
type sealedTransport struct {
	firstHostTransport
	request cb.InitialRequest
}

func (t sealedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if !t.request.Valid(time.Now()) || !t.permits(r) {
		return nil, cb.ErrSessionAuthority
	}
	return t.firstHostTransport.RoundTrip(r)
}
func (t sealedTransport) permits(r *http.Request) bool {
	const deployments = maintenanceAPIOwnerPrefix + "deployments"
	const pods = "/api/v1/namespaces/borealis/pods"
	const services = "/api/v1/namespaces/borealis/services/"
	const slices = "/apis/discovery.k8s.io/v1/namespaces/borealis/endpointslices"
	path, query := r.URL.Path, r.URL.RawQuery
	if r.URL.RawPath != "" || r.URL.Opaque != "" || r.URL.Fragment != "" {
		return false
	}
	action := t.request.Action
	switch r.Method {
	case http.MethodGet:
		switch path {
		case initialAppPath:
			return action != cb.ObserveInitial && query == "" && r.Header.Get("Accept") == "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1"
		case "/api/v1/namespaces/kube-system", "/api/v1/nodes/" + t.request.Node, expansionProjection, clusterSSHStoragePostgresPath, initialRWServicePath, services + "api-backend", services + "webui-frontend":
			return query == ""
		case initialJobPath:
			return query == sealedInitializerQuery
		case deployments, pods, slices:
			if path == pods && r.URL.RequestURI() == clusterSSHSiteWorkerPodsPath(t.request.Node) {
				return true
			}
			for key := range r.URL.Query() {
				if key != "labelSelector" && key != "limit" {
					return false
				}
			}
			return strings.HasPrefix(query, "labelSelector=") && r.URL.Query().Get("labelSelector") != ""
		}
		if query != "" {
			return false
		}
		// The generated ReplicaSet suffix can take an otherwise legal
		// node-bound Deployment name beyond a DNS label's 63 bytes.
		if name, ok := strings.CutPrefix(path, maintenanceAPIOwnerPrefix+"replicasets/"); ok {
			for _, role := range append(permanentRoles[:len(permanentRoles):len(permanentRoles)], initialControllerRole) {
				hash, ok := strings.CutPrefix(name, nodeWorkloadDeploymentName(role, t.request.Node)+"-")
				if ok && len(hash) <= 10 && clusterSSHStorageNameRE.MatchString(hash) && !strings.Contains(hash, "-") {
					return true
				}
			}
			return false
		}
		for _, prefix := range []string{initialJobPath + "/", deployments + "/", pods + "/", clusterSSHStorageClaimsPath + "/", clusterSSHStoragePVPrefix, clusterSSHStorageVolumePrefix} {
			if name, ok := strings.CutPrefix(path, prefix); ok {
				return clusterSSHStorageName(name)
			}
		}
	case http.MethodPost:
		if path == initialJobPath {
			return (action == cb.ClaimInitial || action == cb.CompleteInitial) && (query == "fieldValidation=Strict" || query == "dryRun=All&fieldValidation=Strict")
		}
		return path == deployments && action == cb.CompleteInitial && query == "fieldValidation=Strict"
	case http.MethodPatch:
		return path == expansionProjection && query == "" && action == cb.CompleteInitial
	}
	return false
}

func (d firstResources) sealedControl(ctx context.Context, k *kubernetesAPIClient, p cb.InitialReceipt, c cb.PostSealCall, images map[string]string, peer func(context.Context) error) (cb.InitialAnswer, error) {
	var none cb.InitialAnswer
	s, q := c.Sample, c.Request
	if peer == nil || peer(ctx) != nil || !c.Matches(p, time.Now()) || !d.boundWorkloads(q.Node, s.Intent.Seed, images, s.Node.Address) ||
		!(cb.InitialWorkload{Role: "site-worker"}).ValidImage(images["site-worker"]) {
		return none, cb.ErrSessionAuthority
	}
	plan := firstNative(k, s, d, peer)
	recipe, err := plan.recipe()
	if err != nil {
		return none, err
	}
	owner := plan.owner(s.Intent, p.Binding.KubeSystemUID)
	m := topologyMember{NodeID: s.Intent.Seed.OriginalNodeID, MachineID: s.Node.MachineID, Name: q.Node, UID: s.NodeUID, VoterID: s.VoterID, Address: s.Node.Address}
	media := initialHostMedia{intent: s.Intent, archive: s.Archive, staged: true, images: map[string]string{}}
	for _, role := range permanentRoles {
		media.images[role] = images[role]
	}
	cp := initialControllerPlan{member: m, deploymentUID: p.ControllerUID, podUID: q.ControllerPod, clusterDigest: plan.clusterDigest, images: media.images, manifestDigest: s.Intent.ManifestDigest, workerWindow: 300}
	cp.verifyRole = d.postSealVerifier(owner)
	get := initialKubeReader(ctx, k)
	ip, err := d.sealedServices(get, &cp, owner)
	if err != nil {
		return none, err
	}
	launcher := initialSQLLauncher{kube: k, image: images["site-worker"]}
	plan.initializer = func(call context.Context, req initialSQLRequest, guard func(context.Context) error) (initialSQLReply, error) {
		if q.Action == cb.ObserveInitial || req.Intent != s.Intent || req.Member != m || req.Storage != p.Storage || guard == nil ||
			!textInSet(req.Action, initialSQLTenure, initialSQLComplete, initialSQLReadback) ||
			(req.Controller != nil && *req.Controller != q) || req.Action == initialSQLComplete && !p.Reached(cb.InitialClaim) {
			return initialSQLReply{}, cb.ErrSessionAuthority
		}
		return launcher.run(call, req, func(now context.Context) error {
			if !q.Valid(time.Now()) || peer(now) != nil {
				return cb.ErrSessionAuthority
			}
			return guard(now)
		})
	}
	h := protectedFirstBootHost{controller: cp, clusterDigest: plan.clusterDigest, custody: initialCustody{Path: cb.FirstHostJournal, Intent: s.Intent, Clock: time.Now}}
	h.custody.Read = func(call context.Context, actor initialActor) (initialRead, initialIdentity, error) {
		if actor != controller || q.Action == cb.ObserveInitial || peer(call) != nil {
			return initialRead{}, initialIdentity{}, cb.ErrSessionAuthority
		}
		return d.sealedRead(call, plan, recipe, cp, p, q, owner, ip)
	}
	h.custody.Authorize = func(call context.Context, actor initialActor, r initialRead) error {
		if actor != controller || r.NodeName != m.Name || r.ControllerUID != q.Deployment || r.Bootstrap.Receipt != p.Binding ||
			!q.Valid(time.Now()) || r.Owner != (operationOwner{ID: s.Intent.Seed.OperationID, Holder: q.Holder, Attempt: 1, Generation: s.Intent.Seed.Generation}) ||
			verifyInitialProjection(call, k, r, owner) != nil {
			return cb.ErrSessionAuthority
		}
		return peer(call)
	}
	if err := h.bindExecutor(postSealRoles(k, d, owner, images)); err != nil {
		return none, err
	}
	manager, err := h.initialManager(ctx, media, plan)
	if err != nil {
		return none, err
	}
	return manager.Control(ctx, q, c.Caller, c.Peer, peer)
}

// Reuse the two Service identities in the original SQL publication. A new
// Service with the old name changes the authority digest and fails binding.
func (d firstResources) sealedServices(get initialGet, p *initialControllerPlan, owner string) (string, error) {
	var ip string
	for _, want := range d.Dependencies {
		if want["kind"] != "Service" {
			continue
		}
		target, name, err := firstTarget(want, p.member.Name)
		if err != nil {
			return "", err
		}
		if name != "api-backend" && name != "webui-frontend" {
			continue
		}
		have, err := get(target.prefix + name)
		id, ok := firstBoundContent(have, want, owner)
		if err != nil || !ok || !vipScopeUUID(id.UID) {
			return "", errInitialNative
		}
		if name == "api-backend" && p.apiServiceUID == "" {
			p.apiServiceUID = id.UID
			ip = clusterSSHStorageText(nestedMap(have, "spec"), "clusterIP")
		} else if name == "webui-frontend" && p.webServiceUID == "" {
			p.webServiceUID = id.UID
		} else {
			return "", errInitialNative
		}
	}
	if !recoveryApplicationIP(ip) || p.apiServiceUID == "" || p.webServiceUID == "" || p.apiServiceUID == p.webServiceUID {
		return "", errInitialNative
	}
	return ip, nil
}

// Before the first API exists, verify the required (non-optional) bindings
// from the pinned release. Serving additionally requires the actual matching
// Deployment, running Pod, routed EndpointSlice and API witness of mounted
// keys. Do not read private key material in this process.
func (d firstResources) setupBindings() bool {
	for _, role := range []string{"api-backend", "traefik-edge"} {
		spec := nestedMap(nestedMap(nestedMap(d.Deployments[role], "spec"), "template"), "spec")
		containers := anySlice(spec["containers"])
		if len(containers) != 1 {
			return false
		}
		container, _ := containers[0].(map[string]any)
		required := map[string]string{"local-edge-serving": "/run/borealis-local-serving"}
		if role == "api-backend" {
			required = map[string]string{"local-edge-public": "/run/borealis-local-public", "aegis-mtls": "/var/run/secrets/borealis-aegis-mtls"}
		}
		bound := map[string]bool{}
		for _, v := range anySlice(spec["volumes"]) {
			volume, _ := v.(map[string]any)
			name := clusterSSHStorageText(volume, "name")
			secret := nestedMap(volume, "secret")
			if name == "aegis-mtls" {
				for _, src := range anySlice(nestedMap(volume, "projected")["sources"]) {
					obj, _ := src.(map[string]any)
					key := nestedMap(obj, "secret")
					if key["name"] == "borealis-api-aegis-mtls" && key["optional"] != true {
						bound[name] = true
					}
				}
			} else if secret["secretName"] == "borealis-local-edge-serving" && secret["optional"] != true {
				bound[name] = true
			}
		}
		for _, item := range anySlice(container["volumeMounts"]) {
			mount, _ := item.(map[string]any)
			name := clusterSSHStorageText(mount, "name")
			if bound[name] && required[name] != "" && mount["mountPath"] == required[name] && mount["readOnly"] == true {
				delete(required, name)
			}
		}
		if len(required) != 0 {
			return false
		}
	}
	return true
}

func (d firstResources) sealedRead(ctx context.Context, plan initialNativePlan, recipe map[string]any, cp initialControllerPlan, p cb.InitialReceipt, q cb.InitialRequest, owner, ip string) (initialRead, initialIdentity, error) {
	fail := func(err error) (initialRead, initialIdentity, error) { return initialRead{}, initialIdentity{}, err }
	s, m := p.Identity.Intent, cp.member
	if !d.setupBindings() || !p.Identity.WireGuard.Bound() || cp.verifyRole == nil || cp.deploymentUID != q.Deployment || p.ControllerUID != q.Deployment {
		return fail(errInitialNative)
	}
	get := initialKubeReader(ctx, plan.kube)
	node := ""
	if p.Reached(cb.InitialClaim) {
		node = m.Name
	}
	if err := initialArtifactBinding(get, s.ProfileDigest, node); err != nil {
		return fail(err)
	}
	// The exclusive seal follows successful schema readback and quiescence.
	// A surviving or delayed initializer still has to be independently terminal.
	if err := sealedInitializerIdle(get); err != nil {
		return fail(err)
	}
	r := initialRead{Actor: controller, NodeName: m.Name, Current: true, Server: observationPresent, ServerVerified: true, Dependencies: observationPresent, DependenciesReady: true,
		WireGuard: p.Identity.WireGuard, SchemaJob: observationAbsent, ControllerStarted: true,
		Controller: bootstrapObject{observationPresent, s.Seed, q.Deployment, true},
		Bootstrap:  bootstrapObservation{OriginalHostVerified: true, KubeSystemUID: p.Binding.KubeSystemUID},
		Owner:      operationOwner{ID: s.Seed.OperationID, Holder: q.Holder, Attempt: 1, Generation: s.Seed.Generation},
		Setup:      true, apiServiceIP: ip, SetupInputs: initialSetupInputs{ServicesBound: true, AgentStorageBound: true, RuntimeMounted: true, EdgeTrust: true, AegisPeerTrust: true}}
	if err := plan.observeDatabase(ctx, owner, recipe, m, s, &r); err != nil {
		return fail(err)
	}
	if !recoveryApplicationIP(r.primaryIP) || r.Bootstrap.Live.Identity != p.Storage {
		return fail(errBootstrapPassive)
	}
	if err := plan.observeInitialProjection(ctx, s, &r.Bootstrap); err != nil {
		return fail(err)
	}
	id := initialIdentity{Intent: s, NodeUID: m.UID, VoterID: m.VoterID, ClusterCADigest: p.Identity.ClusterCADigest, WireGuard: r.WireGuard}
	// UnderOwnership holds the host journal. Only the independent pending
	// SQL tenure transaction may supply LeaseUntil after placement validation.
	r.Exclusive, r.NoConflicts = true, true
	return r, id, ctx.Err()
}

const sealedInitializerQuery = "labelSelector=app.kubernetes.io%2Fname%3Dborealis-initial-db%2Cborealis.io%2Finitial-read-only%21%3Dtrue&limit=128"

func sealedInitializerIdle(get initialGet) error {
	for _, q := range []struct{ path, version, kind string }{{initialJobPath, "batch/v1", "Job"}, {"/api/v1/namespaces/borealis/pods", "v1", "Pod"}} {
		list, err := get(q.path + "?" + sealedInitializerQuery)
		items, ok := clusterSSHTypedListItems(list, q.version, q.kind, 128)
		if err != nil || !ok {
			return errInitialNative
		}
		for _, obj := range items {
			id, valid := clusterSSHStorageMetadata(obj, q.version, q.kind, "borealis")
			if !valid || !strings.HasPrefix(id.Name, "borealis-initial-db-") {
				return errInitialNative
			}
			status := nestedMap(obj, "status")
			if q.kind == "Pod" && initialCompletedPod(obj) || q.kind == "Job" && validSourceConditions(status) && sourceCount(status["active"], 0) && sourceCount(status["terminating"], 0) && (sourceConditionTrue(status, "Complete") || sourceConditionTrue(status, "Failed")) {
				continue
			}
			return errInitialProvisioning
		}
	}
	return nil
}
