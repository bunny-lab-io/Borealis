package main

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"strconv"
	"strings"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Resolved by the trusted first host, before the journal is entered. Keep
// machine paths, raw archive bytes and host clients out of controller requests.
// The authenticated archive descriptor and expected recipe come from the
// release authority, never from inspecting the candidate archive.
type initialHostMedia struct {
	// The fixed child cannot repeat the parent's K3s or archive stages.
	staged   bool
	images   map[string]string
	intent   initialIntent
	archive  clusterbootstrap.InitialPostgresArchive
	open     func(context.Context) (*os.File, error)
	scratch  string
	start    func(context.Context, string, func(context.Context) error) error
	prepare  func(context.Context, *clusterbootstrap.PostgresImage, clusterbootstrap.PostgresImageDemand, func(context.Context) error) error
	consumed func(context.Context) (clusterbootstrap.ExternalImageProof, error)
}

func (m initialHostMedia) pinnedWorkloads(ctx context.Context) (map[string]string, error) {
	pins := maps.Clone(m.images)
	if len(pins) == 0 {
		catalog, err := privateRevisionImages(ctx, m.intent.Release, m.intent.Seed.SourceSHA)
		if err != nil {
			return nil, err
		}
		pins = map[string]string{}
		for _, role := range permanentRoles {
			pins[role] = catalog[role]
		}
	}
	for _, role := range permanentRoles {
		if !(clusterbootstrap.InitialWorkload{Role: role}).ValidImage(pins[role]) {
			return nil, errInitialNative
		}
	}
	return pins, ctx.Err()
}

func (m initialHostMedia) prepareDependencies(ctx context.Context, check func(context.Context) error) (result error) {
	if ctx.Err() != nil || check == nil || check(ctx) != nil {
		return clusterbootstrap.ErrSessionAuthority
	}
	file, err := m.open(ctx)
	if err != nil || file == nil {
		return clusterbootstrap.ErrImageArchive
	}
	defer func() { result = errors.Join(result, file.Close()) }()
	image, err := m.archive.Stage(ctx, m.scratch, file, check)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, image.Close()) }()
	demand, err := image.StorageDemand(ctx, check)
	if err != nil {
		return err
	}
	if ctx.Err() != nil || check(ctx) != nil {
		return clusterbootstrap.ErrSessionAuthority
	}
	return m.prepare(ctx, image, demand, check)
}

func reconcileProtectedFirstBoot(ctx context.Context, host initialCustody, media initialHostMedia, plan initialNativePlan) error {
	boundary, err := media.installer(host, plan)
	if err != nil {
		return err
	}
	return reconcileInitial(ctx, installer, boundary, host.Clock)
}

// The trusted catalog selects the private initializer. It is not a
// permanent role, and a controller request cannot substitute another image.
func (p *initialNativePlan) bindInitializer(ctx context.Context, m initialHostMedia) error {
	if p.initializer != nil {
		return nil
	}
	catalog, err := privateRevisionImages(ctx, m.intent.Release, m.intent.Seed.SourceSHA)
	image := catalog["site-worker"]
	if err != nil || !(clusterbootstrap.InitialWorkload{Role: "site-worker"}).ValidImage(image) {
		return errInitialNative
	}
	p.initializer = initialSQLLauncher{kube: p.kube, image: image}.run
	return nil
}

// Exactly one bounded installer action. On interruption the journal and live
// effect determine the next step. Reapplication after seal cannot even open
// the archive. A successful import response is not a consumption receipt.
func (m initialHostMedia) installer(host initialCustody, plan initialNativePlan) (*initialCustody, error) {
	if m.intent != host.Intent || m.consumed == nil ||
		m.staged && (!protectedBuild || host.prerequisites == nil) ||
		!m.staged && (m.start == nil || m.prepare == nil || m.open == nil || m.scratch == "") ||
		host.Apply == nil || !m.archive.Valid() || m.archive.Reference != plan.postgresIndex ||
		!validClusterBaselineRelease(m.intent.Release, m.intent.Seed.SourceSHA) {
		return nil, errInitialNative
	}
	if plan.initializer == nil {
		plan.initializer = func(ctx context.Context, q initialSQLRequest, check func(context.Context) error) (initialSQLReply, error) {
			local := initialNativePlan{kube: plan.kube}
			if err := local.bindInitializer(ctx, m); err != nil {
				return initialSQLReply{}, err
			}
			return local.initializer(ctx, q, check)
		}
	}
	original := host.Apply
	host.Apply = func(ctx context.Context, step bootstrapAction, r initialRead, check func(context.Context) error) error {
		if m.staged && (step == initialServer || step == initialDependencies) {
			return clusterbootstrap.ErrSessionAuthority
		}
		switch step {
		case initialServer:
			if check(ctx) != nil {
				return clusterbootstrap.ErrSessionAuthority
			}
			// Only this drop-in is allowed, alongside the existing base
			// settings. Never supply a join address, token, VIP or SQL DSN.
			return m.start(ctx, "cluster-init: true\n", check)
		case initialDependencies:
			return m.prepareDependencies(ctx, check)
		case bootstrapCreateCR:
			return plan.createInitialProjection(ctx, m.intent, r, check)
		case initialController:
			owner := plan.owner(m.intent, r.Bootstrap.KubeSystemUID)
			persist := func(ctx context.Context, f expansionFence, exists bool) error {
				var id initialIdentity
				member, err := plan.identity(ctx, m.intent, &r, &id, nil, nil)
				if err != nil {
					return err
				}
				q := newInitialSQL(initialSQLClosure, m.intent, member, r.Bootstrap.First)
				q.Projection, q.Published = f.Projection, exists
				_, err = plan.initialize(ctx, q, check)
				return err
			}
			if err := prepareInitialClosure(ctx, plan.kube, persist, r, owner, check); err != nil {
				return err
			}
		case initialSchema:
		default:
			return clusterbootstrap.ErrSessionAuthority
		}
		if check(ctx) != nil {
			return clusterbootstrap.ErrSessionAuthority
		}
		return original(ctx, step, r, check)
	}
	boundary, err := protectedInitialInstaller(host, plan)
	if err != nil {
		return nil, err
	}
	m.images = maps.Clone(m.images)
	boundary.origin = func(ctx context.Context, p initialReceipt, readOnly bool, check func(context.Context) error) error {
		var r initialRead
		if err := p.attach(&r); err != nil {
			return err
		}
		origin, err := initialExpansionOrigin(r)
		if err != nil {
			return err
		}
		var id initialIdentity
		var name string
		member, err := plan.identity(ctx, m.intent, &r, &id, &name, nil)
		if err != nil {
			return err
		}
		serviceUID := func(role string) string {
			var obj clusterNativeObservationObject
			if plan.kube.clusterSSHPrivateJSON(ctx, http.MethodGet, "/api/v1/namespaces/borealis/services/"+role, nil, &obj) != nil {
				return ""
			}
			v, ok := clusterSSHStorageMetadata(obj, "v1", "Service", "borealis")
			if !ok || v.Name != role {
				return ""
			}
			return v.UID
		}
		images, err := m.pinnedWorkloads(ctx)
		if err != nil {
			return err
		}
		a := initialAuthority{initialIntent: m.intent, Member: member, Origin: origin, Deployment: p.ControllerUID,
			Storage: p.Storage, VoterName: name, APIServiceUID: serviceUID("api-backend"), WebServiceUID: serviceUID("webui-frontend"),
			Namespace: p.Binding.KubeSystemUID, ClusterDigest: plan.clusterDigest, WireGuard: p.Identity.WireGuard,
			Images: images, Bound: initialDigest(p)}
		if r.Bootstrap.KubeSystemUID != a.Namespace || !a.matches(p) {
			return errBootstrapPassive
		}
		q := newInitialSQL(initialSQLPublish, m.intent, member, p.Storage)
		q.Authority = &a
		if readOnly {
			q.Action = initialSQLReadback
		}
		reply, err := plan.initialize(ctx, q, check)
		if err != nil || reply.Enabled {
			return errors.Join(errBootstrapPassive, err)
		}
		return check(ctx)
	}
	authorize := boundary.Authorize
	boundary.Authorize = func(ctx context.Context, actor initialActor, r initialRead) error {
		if actor != installer {
			return clusterbootstrap.ErrSessionAuthority
		}
		if err := authorize(ctx, actor, r); err != nil {
			return err
		}
		if initialStep(r, host.Clock()) == bootstrapSeal {
			profile, err := host.Signal(ctx)
			if err != nil || !profile.matches(r.Bootstrap) {
				return errInitialSignalProfile
			}
			return verifyInitialProjection(ctx, plan.kube, r, plan.owner(m.intent, r.Bootstrap.KubeSystemUID))
		}
		return ctx.Err()
	}
	read := boundary.Read
	boundary.Read = func(ctx context.Context, actor initialActor) (initialRead, initialIdentity, error) {
		r, id, err := read(ctx, actor)
		if err != nil || !r.DependenciesReady || r.Dependencies != observationPresent {
			return r, id, err
		}
		proof, err := m.consumed(ctx)
		if err != nil || !m.archive.Matches(proof) {
			return initialRead{}, initialIdentity{}, clusterbootstrap.ErrImageArchive
		}
		if err := plan.observeInitialProjection(ctx, m.intent, &r.Bootstrap); err != nil {
			return initialRead{}, initialIdentity{}, err
		}
		return r, id, ctx.Err()
	}
	return boundary, nil
}

func pendingProjection(intent initialIntent, b bootstrapDecision) (map[string]any, error) {
	if !intent.Valid() || b.Seed != intent.Seed {
		return nil, errInitialNative
	}
	spec, _, err := initialClusterResource(clusterControllerState{
		ClusterID: b.Seed.ClusterID, BaselineSHA: b.Seed.SourceSHA, BaselineRelease: intent.Release,
		ActiveSize: 1, DesiredSize: 1, HMRState: "inactive", Status: "Initializing",
	}, b)
	return spec, err
}

func (p initialNativePlan) createInitialProjection(ctx context.Context, intent initialIntent, r initialRead, check func(context.Context) error) error {
	o := r.Bootstrap
	spec, err := pendingProjection(intent, o.Receipt)
	if err != nil || r.Actor != installer || nextBootstrapStep(o).Action != bootstrapCreateCR ||
		check == nil || check(ctx) != nil || ctx.Err() != nil {
		return clusterbootstrap.ErrSessionAuthority
	}
	obj := map[string]any{
		"apiVersion": "engine.borealis.io/v1alpha1", "kind": "BorealisCluster", "spec": spec,
		"metadata": map[string]any{
			"name": "borealis", "namespace": "borealis",
			"labels":      map[string]string{"app.kubernetes.io/name": "borealis-cluster", "app.kubernetes.io/part-of": "borealis"},
			"annotations": map[string]string{initialOwnerAnnotation: p.owner(intent, o.KubeSystemUID)},
		},
	}
	var result json.RawMessage
	if p.kube.clusterSSHPrivateJSON(ctx, http.MethodPost, strings.TrimSuffix(expansionProjection, "/borealis"), obj, &result) != nil {
		return clusterbootstrap.ErrMutationUnknown
	}
	return ctx.Err()
}

func (p initialNativePlan) observeInitialProjection(ctx context.Context, intent initialIntent, o *bootstrapObservation) error {
	obj, err := p.named(ctx, expansionProjection)
	if err != nil {
		return err
	}
	seen := bootstrapObject{Read: observationAbsent}
	if obj != nil {
		id, ok := clusterSSHStorageMetadata(obj, "engine.borealis.io/v1alpha1", "BorealisCluster", "borealis")
		b := bootstrapDecision{Seed: intent.Seed, KubeSystemUID: o.KubeSystemUID, DatabaseUID: o.Database.UID}
		expected, err := pendingProjection(intent, b)
		meta := clusterSSHStorageMap(obj, "metadata")
		labels := clusterSSHStorageMap(meta, "labels")
		a := clusterSSHStorageMap(meta, "annotations")
		spec := clusterSSHStorageMap(obj, "spec")
		if !ok || err != nil || id.Name != "borealis" || !clusterNativeObservationExactKeys(obj) ||
			labels["app.kubernetes.io/name"] != "borealis-cluster" || labels["app.kubernetes.io/part-of"] != "borealis" ||
			a[initialOwnerAnnotation] != p.owner(intent, b.KubeSystemUID) || !clusterSSHStorageEmptyList(meta["ownerReferences"]) ||
			spec["accessMode"] != "Direct" || spec["clusterVIP"] != nil || spec["hmrNodeID"] != nil ||
			spec["activeSize"] != json.Number("1") || spec["desiredSize"] != json.Number("1") ||
			spec["baselineSHA"] != expected["baselineSHA"] || spec["baselineRelease"] != expected["baselineRelease"] ||
			spec["releaseChannel"] != expected["releaseChannel"] {
			return errInitialNative
		}
		seen = bootstrapObject{observationPresent, intent.Seed, id.UID, true}
	}
	if o.Projection != (bootstrapObject{}) && o.Projection != seen {
		return errInitialNative
	}
	o.Projection = seen
	return nil
}

// These adapters are fixed by the local, authenticated host. The controller
// receives the one constrained create method, never a shell or file path.
type protectedFirstBootHost struct {
	launchState   *initialLaunchState
	create        func(context.Context, clusterbootstrap.InitialWorkload, func(context.Context) error) error
	custody       initialCustody
	controller    initialControllerPlan
	clusterDigest string
	runtime       func(context.Context, bool) (topologyEvidence, []expansionMember, error)
}

func (h *protectedFirstBootHost) bindExecutor(e clusterbootstrap.InitialWorkloadExecutor) error {
	if e.Resolve == nil || e.Observe == nil || e.Command == nil || h.custody.Workload != nil || h.create != nil {
		return clusterbootstrap.ErrSessionAuthority
	}
	intent, plan := h.custody.Intent, h.controller
	images := maps.Clone(plan.images)
	resolve := e.Resolve
	e.Resolve = func(ctx context.Context, r clusterbootstrap.InitialWorkload) (clusterbootstrap.InitialRecipe, error) {
		s := intent.Seed
		if r.Cluster != s.ClusterID || r.NodeID != s.OriginalNodeID || r.Node != plan.member.Name || r.ControllerUID != plan.deploymentUID ||
			r.Operation != s.OperationID || r.Revision != s.SourceSHA || r.Generation != s.Generation || r.ReleaseDigest != intent.ManifestDigest {
			return clusterbootstrap.InitialRecipe{}, clusterbootstrap.ErrSessionAuthority
		}
		p, err := resolve(ctx, r)
		if err != nil || p.Image != images[r.Role] ||
			r.Role == "borealis-operator" && !initialDirectEdge(p.Content, r.Cluster, plan.member.Address) {
			return clusterbootstrap.InitialRecipe{}, clusterbootstrap.ErrSessionAuthority
		}
		return p, nil
	}
	h.create = e.Create
	return nil
}

// The first Worker connects through this member's verified direct address.
// A locally signed image by itself does not establish that route. Require
// exactly one literal binding and an explicit empty VIP to override envFrom.
func initialDirectEdge(content []byte, installation, address string) bool {
	if len(validateClusterIP("node", address)) != 0 || !vipScopeUUID(installation) || len(content) > 1<<20 {
		return false
	}
	var dep clusterNativeObservationObject
	if json.Unmarshal(content, &dep) != nil {
		return false
	}
	spec := clusterSSHStorageMap(clusterSSHStorageMap(clusterSSHStorageMap(dep, "spec"), "template"), "spec")
	containers := anySlice(spec["containers"])
	if len(containers) != 1 {
		return false
	}
	operator, _ := containers[0].(map[string]any)
	want := map[string]string{"BOREALIS_INSTALLATION_ID": installation, "BOREALIS_CLUSTER_EDGE_VIP": "", "BOREALIS_ENGINE_DIRECT_EDGE_IP": address}
	seen := map[string]bool{}
	for _, v := range anySlice(operator["env"]) {
		e, _ := v.(map[string]any)
		name := clusterSSHStorageText(e, "name")
		if expected, ok := want[name]; ok {
			if seen[name] || e["name"] != name || e["valueFrom"] != nil || e["value"] != expected {
				return false
			}
			seen[name] = true
		}
	}
	return len(seen) == len(want)
}

func (h protectedFirstBootHost) startup(w *expansionWriter) (*initialControllerStartup, error) {
	if h.create == nil || h.custody.Workload != nil || w == nil || w.runtime == nil || w.observe == nil || h.runtime == nil || h.controller.probes == nil ||
		!clusterBootstrapDigestPattern.MatchString(h.clusterDigest) || !validClusterBaselineRelease(h.custody.Intent.Release, h.custody.Intent.Seed.SourceSHA) ||
		w.origin.Closed || w.origin.Epoch != 1 || w.origin.Installation != h.custody.Intent.Seed.ClusterID ||
		w.origin.Operation != h.custody.Intent.Seed.OperationID || w.origin.System == 0 || !vipScopeUUID(w.origin.Projection) ||
		!vipScopeUUID(w.origin.Database) || w.origin.Database == w.origin.Projection {
		return nil, errBootstrapPassive
	}
	h.custody.Workload = h.create
	h.custody.verifyClaim = func(p initialReceipt) bool {
		return p.Binding.Seed == h.custody.Intent.Seed && p.Binding.ProjectionUID == w.origin.Projection &&
			p.Binding.DatabaseUID == w.origin.Database && p.Storage.SystemID == w.origin.System
	}
	h.controller.clusterDigest = h.clusterDigest
	h.controller.origin = w.origin
	start, err := protectedInitialController(h.custody, h.controller, func(context.Context) bool { return false })
	if err != nil {
		return nil, err
	}
	h.launchState = new(initialLaunchState)
	start.launch = h.launch
	start.completed = func() bool { return h.launchState.receipt.Load() != nil }
	h.bindRuntime(start, w)
	start.activated = func(ctx context.Context) (bool, error) {
		if start.completed() {
			return true, nil
		}
		if start.pendingDB == nil {
			return false, errBootstrapPassive
		}
		// This read can only defer completed startup. It never grants a
		// lease. The binding and runtime topology are checked separately.
		var enabled bool
		err := start.pendingDB.QueryRowContext(ctx, `SELECT enabled=1 FROM engine.cluster_state
 WHERE id=1 AND cluster_id=$1 AND (SELECT system_identifier::text FROM pg_catalog.pg_control_system())=$2
 AND NOT pg_is_in_recovery()`, w.origin.Installation, strconv.FormatUint(w.origin.System, 10)).Scan(&enabled)
		if err == nil && enabled {
			// The current owner may serve after the founding member
			// disappears. Retain only previously sealed, immutable provenance.
			err = h.rememberReady(ctx)
			enabled = err == nil
		}
		return enabled, err
	}
	return start, nil
}

// Both the original process and a cold controller enter exactly the
// same runtime lease acquisition, serving and transaction policy.
func (h protectedFirstBootHost) bindRuntime(start *initialControllerStartup, w *expansionWriter) {
	start.current = func(ctx context.Context) bool {
		g, err := w.currentRuntimeGrant()
		return err == nil && start.holder != "" && g.owner.Holder == start.holder && ctx.Err() == nil
	}
	// The first lease can precede its own runtime grant. It cannot confer
	// application authority. The fresh sample and protected pool enforce that
	// at dispatch and again before committing the transaction.
	start.acquire = func(ctx context.Context) (controllerLeaseRoute, bool) {
		e, members, err := h.runtime(ctx, true)
		if err != nil || e.Seed != h.custody.Intent.Seed {
			return controllerLeaseRoute{}, false
		}
		return controllerRoute(e, members, w.origin, h.custody.Clock())
	}
	start.resume = func(ctx context.Context) (topologyEvidence, error) {
		e, _, err := h.runtime(ctx, false)
		if err != nil || e.Seed != h.custody.Intent.Seed || start.holder == "" || e.CurrentOwner.Holder != start.holder {
			return topologyEvidence{}, errors.Join(errBootstrapPassive, err)
		}
		return e, ctx.Err()
	}
	start.refreshGrant = func(ctx context.Context) error {
		e, members, err := h.runtime(ctx, false)
		if err != nil || e.Seed != h.custody.Intent.Seed || start.holder == "" || e.CurrentOwner.Holder != start.holder || start.pendingDB == nil {
			w.runtime.revoke()
			return errors.Join(errBootstrapPassive, err)
		}
		if err := w.refreshRuntime(ctx, start.pendingDB, e, members); err != nil {
			return err
		}
		if err := h.launchState.remember(w, e); err != nil {
			w.runtime.revoke()
			return err
		}
		return nil
	}
}

// Only trusted native composition can supply the journal and authenticated
// observers. An ordinary Pod cannot reconstruct these from its environment.
// The Downward API values constrain the launch, never authorize one.
type privateControllerPlan struct {
	host     protectedFirstBootHost
	evidence protectedExpansionEvidence
}

func (p privateControllerPlan) compose(ctx context.Context, k *kubernetesAPIClient) (*initialControllerStartup, *expansionWriter, error) {
	h := p.host
	m, seed := h.controller.member, h.custody.Intent.Seed
	pod := os.Getenv("BOREALIS_ENGINE_POD_NAME")
	if ctx.Err() != nil || k == nil || k.httpClient == nil || !clusterSSHStorageName(pod) ||
		os.Getenv("BOREALIS_CLUSTER_CONTROLLER_ID") != pod || os.Getenv("BOREALIS_ENGINE_POD_UID") != h.controller.podUID ||
		os.Getenv("BOREALIS_ENGINE_NODE_NAME") != m.Name || os.Getenv("BOREALIS_INSTALLATION_ID") != seed.ClusterID ||
		os.Getenv("BOREALIS_ENGINE_SOURCE_SHA") != seed.SourceSHA || os.Getenv("BOREALIS_CLUSTER_ACTION_IMAGE") != h.controller.images["api-backend"] {
		return nil, nil, errBootstrapPassive
	}
	var origin expansionFence
	err := h.custody.locked(ctx, false, func(j *clusterbootstrap.InitialJournal, receipt initialReceipt) error {
		// Startup may precede the seal. The independent per-tick startup
		// boundary still requires seal, verified placement and SQL authority.
		if !receipt.reached(initialBindController) || receipt.ControllerUID != h.controller.deploymentUID ||
			receipt.Identity.NodeUID != m.UID || receipt.Identity.VoterID != m.VoterID || j.Check(ctx) != nil {
			return errBootstrapPassive
		}
		r := initialRead{Actor: controller}
		if err := receipt.attach(&r); err != nil {
			return err
		}
		var err error
		origin, err = initialExpansionOrigin(r)
		return err
	})
	if err != nil {
		return nil, nil, errors.Join(errBootstrapPassive, err)
	}
	// Private runtime transport wrapping must not replace a host observer's
	// HTTP client. Share it only between this controller and its writer.
	local := *k
	w, err := p.evidence.writer(&local, origin)
	if err != nil {
		return nil, nil, errors.Join(errBootstrapPassive, err)
	}
	h.controller.images = maps.Clone(h.controller.images)
	start, err := h.startup(&w)
	if err != nil || ctx.Err() != nil {
		return nil, nil, errors.Join(errBootstrapPassive, err, ctx.Err())
	}
	start.kube = &local
	return start, &w, nil
}

// The protected selector cannot fall through to ordinary startup on failure.
func runProtectedInitialController(ctx context.Context, cfg gatewayConfig, k *kubernetesAPIClient) error {
	if !protectedBuild || cfg.protected != nil || processRoleValue() != initialControllerRole {
		return errBootstrapPassive
	}
	var start *initialControllerStartup
	var w *expansionWriter
	var err error
	if cfg.bootstrap == nil {
		db, openErr := openPostgresPool(cfg, true)
		if openErr != nil {
			return openErr
		}
		db.SetMaxIdleConns(0)
		defer db.Close()
		start, w, err = composeColdController(ctx, cfg, db, k)
	} else {
		start, w, err = cfg.bootstrap.compose(ctx, k)
	}
	if err != nil {
		return err
	}
	cfg.bootstrap, cfg.protected = nil, w
	return runClusterControllerWithStartup(ctx, cfg, start)
}

// Construct the ordinary private API configuration only after the controller
// claimed the host and enabled the corresponding database. The journal pins
// provenance; an independently refreshed grant is still required.
func (h protectedFirstBootHost) applicationConfig(ctx context.Context, cfg gatewayConfig, w *expansionWriter) (gatewayConfig, error) {
	if w == nil || w.runtime == nil || cfg.protected != nil || h.custody.Intent.Seed.ClusterID != w.origin.Installation || h.custody.Intent.Seed.OperationID != w.origin.Operation {
		return gatewayConfig{}, errBootstrapPassive
	}
	err := h.custody.locked(ctx, false, func(j *clusterbootstrap.InitialJournal, p initialReceipt) error {
		if !p.reached(initialReady) || p.Binding.ProjectionUID != w.origin.Projection || p.Binding.DatabaseUID != w.origin.Database || p.Storage.SystemID != w.origin.System ||
			!initialWireGuardMounted(p.Identity.WireGuard) || j.Check(ctx) != nil {
			return errBootstrapPassive
		}
		if _, err := w.currentRuntimeGrant(); err != nil {
			return err
		}
		cfg.protected = w
		cfg.initialWireGuard = p.Identity.WireGuard
		return ctx.Err()
	})
	if err != nil {
		return gatewayConfig{}, err
	}
	return cfg, nil
}
