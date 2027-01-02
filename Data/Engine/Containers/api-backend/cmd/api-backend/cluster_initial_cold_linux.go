package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sync/atomic"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Per-process pending observations. An interrupted caller must observe the
// native journal again. A completed successor never contacts the founder.
type coldInitialController struct {
	runtime *coldRuntime
	a       initialAuthority
	host    protectedFirstBootHost
	holder  string
	last    atomic.Pointer[coldInitialReport]
}
type coldInitialReport struct {
	container, apiWitness string
	reply                 clusterbootstrap.InitialAnswer
	until                 time.Time
}

// The trusted in-cluster API and actual RW route constrain the Downward API
// values. An enabled installation with incomplete corroboration cannot fall
// back to installer or pending-controller authority.
func composeColdController(ctx context.Context, cfg gatewayConfig, db *sql.DB, k *kubernetesAPIClient) (*initialControllerStartup, *expansionWriter, error) {
	if !protectedBuild || cfg.bootstrap != nil || cfg.protected != nil || db == nil || k == nil || k.httpClient == nil || clusterbootstrap.IsPairExecutor() {
		return nil, nil, errBootstrapPassive
	}
	call, done := context.WithTimeout(ctx, clusterControllerLeaseAcquireTimeout)
	defer done()
	a, enabled, err := readInitialAuthority(call, db, os.Getenv("BOREALIS_INSTALLATION_ID"))
	if err != nil {
		return nil, nil, err
	}
	name, pod, uid := os.Getenv("BOREALIS_ENGINE_NODE_NAME"), os.Getenv("BOREALIS_ENGINE_POD_NAME"), os.Getenv("BOREALIS_ENGINE_POD_UID")
	if !clusterSSHStorageName(name) || !clusterSSHStorageName(pod) || os.Getenv("BOREALIS_CLUSTER_CONTROLLER_ID") != pod || !vipScopeUUID(uid) {
		return nil, nil, errBootstrapPassive
	}
	local := *k
	p := initialControllerPlan{apiServiceUID: a.APIServiceUID, webServiceUID: a.WebServiceUID, member: a.Member, deploymentUID: a.Deployment, images: a.Images, podUID: uid, origin: a.Origin}
	rev := os.Getenv("BOREALIS_ENGINE_SOURCE_SHA")
	candidate := !clusterControllerEligible()
	var update privateUpdate
	if enabled {
		if err := a.completed(call, &local, db); err != nil {
			return nil, nil, err
		}
		update, err = p.selectInstalled(call, &local, db, a, name, rev, candidate)
		if err != nil {
			return nil, nil, err
		}
	} else if candidate || name != a.Member.Name || rev != a.Seed.SourceSHA {
		return nil, nil, errBootstrapPassive
	}
	if p.images["api-backend"] != os.Getenv("BOREALIS_CLUSTER_ACTION_IMAGE") || !candidate && p.caller(call, &local, pod, rev, true) != nil {
		return nil, nil, errBootstrapPassive
	}
	if candidate {
		s, err := p.passiveCandidate(call, &local, protectedLaunchTarget{PodName: pod, PodUID: uid, Node: name}, update)
		return s, &expansionWriter{origin: a.Origin, runtime: new(expansionRuntime)}, err
	}
	status := coldAPIStatus{node: p.member.Name}
	runtime := &coldRuntime{a: a, controller: p, db: db, k: &local, api: &status, holder: pod, revision: rev}
	w, err := runtime.recoveryWriter()
	if err != nil {
		return nil, nil, err
	}
	h := protectedFirstBootHost{launchState: new(initialLaunchState), controller: p, custody: initialCustody{Intent: a.initialIntent, Clock: time.Now}}
	h.runtime = func(ctx context.Context, leaseOnly bool) (topologyEvidence, []expansionMember, error) {
		e, members, err := runtime.observe(ctx, leaseOnly)
		if err != nil || e.ServingSHA != rev || p.caller(ctx, &local, pod, rev, false) != nil {
			return topologyEvidence{}, nil, errors.Join(errBootstrapPassive, err)
		}
		for _, node := range e.Nodes {
			if node.Name == p.member.Name && node.NodeID == p.member.NodeID && node.Address == p.member.Address {
				return e, members, nil
			}
		}
		return topologyEvidence{}, nil, errBootstrapPassive
	}
	cold := &coldInitialController{runtime: runtime, a: a, host: h, holder: pod}
	s := &initialControllerStartup{kube: &local, deploymentUID: p.deploymentUID, remote: cold.stage, syncInitial: cold.advance, launch: cold.launch}
	s.completed = func() bool { return h.launchState.completed.Load() != nil }
	s.apiStatus = &status
	h.bindRuntime(s, &w)
	if enabled {
		h.launchState.completed.Store(&a.WireGuard)
	}
	return s, &w, call.Err()
}

func (b *coldInitialController) stage(ctx context.Context) (controllerStage, error) {
	r := b.last.Load()
	if r == nil || !time.Now().Before(r.until) {
		return controllerStage{}, ctx.Err()
	}
	return controllerStage{sealed: r.reply.Stage != clusterbootstrap.BoundInitial, claimed: textInSet(r.reply.Stage, clusterbootstrap.ClaimedInitial, clusterbootstrap.FinalizingInitial, clusterbootstrap.ReadyInitial)}, ctx.Err()
}

func (a initialAuthority) pendingProjection(ctx context.Context, k *kubernetesAPIClient) error {
	var r initialRead
	r.Bootstrap.Receipt = bootstrapDecision{Seed: a.Seed, DatabaseUID: a.Origin.Database, ProjectionUID: a.Origin.Projection, KubeSystemUID: a.Namespace}
	r.Bootstrap.First = a.Storage
	owner := (initialNativePlan{clusterDigest: a.ClusterDigest}).owner(a.initialIntent, a.Namespace)
	return verifyInitialProjection(ctx, k, r, owner)
}

// Keep the pending origin, SQL drain and lease in the same locked
// observation. A check before opening the lease transaction would leave
// a gap for provenance or closure replacement at restricted launch.
func (a initialAuthority) pendingTenure(ctx context.Context, db *sql.DB, holder string, acquire bool) (time.Time, error) {
	if !a.valid() {
		return time.Time{}, errBootstrapPassive
	}
	return checkedInitialLease(ctx, db, a.Seed, a.Release, a.Member, holder, a.Origin.System, acquire, func(ctx context.Context, tx *sql.Tx) error {
		var ok bool
		q := initialSQLRequest{Intent: a.initialIntent, Member: a.Member, Storage: a.Storage}
		err := tx.QueryRowContext(ctx, `SELECT config_json::jsonb->>'initial_seed'=$2 AND config_json::jsonb->>'initial_origin'=$3
 AND config_json::jsonb->>'expansion_drain'=$4 AND NOT(config_json::jsonb ? 'initial_completion')
 FROM engine.cluster_state WHERE id=1 AND enabled=0 AND cluster_id=$1`, a.Seed.ClusterID, q.seedDigest(), expansionWire(a), expansionWire(a.Origin)).Scan(&ok)
		if err != nil || !ok {
			return errors.Join(errBootstrapPassive, err)
		}
		return ctx.Err()
	})
}

// At most one native controller Job per pending control tick. Healthy restricted setup
// can wait without another native action or any extension of authority.
// A pending action may have committed without a usable Job reply. First
// reconcile the durable completion, then the current journal stage.
func (b *coldInitialController) advance(ctx context.Context, c *clusterController) error {
	s := c.startup
	if c.holder != b.holder || s.holder != b.holder || s.pendingDB == nil || s.kube == nil {
		return errBootstrapPassive
	}
	ctx, cancel := context.WithTimeout(ctx, clusterControllerLeaseRenewalGrace)
	defer cancel()
	if s.completed() {
		// The first lease route and subsequent renewals both sample the
		// current roster alongside the SQL tenure, never through an action Job.
		return nil
	}
	hold := func(err error) error { b.last.Store(nil); return errors.Join(errBootstrapPassive, err) }
	a, enabled, err := readInitialAuthority(ctx, s.pendingDB, b.a.Seed.ClusterID)
	if err != nil || initialDigest(a) != initialDigest(b.a) {
		return hold(err)
	}
	if enabled {
		if err := a.completed(ctx, s.kube, s.pendingDB); err != nil {
			return hold(err)
		}
		b.host.launchState.completed.Store(&a.WireGuard)
		b.last.Store(nil)
		return nil
	}
	p := b.host.controller
	previous := b.last.Load()
	action := clusterbootstrap.ObserveInitial
	if previous != nil && time.Now().Before(previous.until) {
		switch previous.reply.Stage {
		case clusterbootstrap.SealedInitial:
			action = clusterbootstrap.ClaimInitial
		case clusterbootstrap.ClaimedInitial, clusterbootstrap.FinalizingInitial, clusterbootstrap.ReadyInitial:
			action = clusterbootstrap.CompleteInitial
		}
	}
	container, err := p.callerContainer(ctx, s.kube, c.holder, a.Seed.SourceSHA, action == clusterbootstrap.ObserveInitial)
	if err != nil {
		return hold(nil)
	}
	if action == clusterbootstrap.CompleteInitial && previous.reply.AwaitingUnlock &&
		previous.container == container && b.setupWaiting(ctx, s, previous) {
		return ctx.Err()
	}
	deadline, _ := ctx.Deadline()
	if action != clusterbootstrap.ObserveInitial {
		// The original controller renews on its own SQL route only after an
		// authenticated seal observation from this same running container.
		if previous.container != container || !time.Now().Before(previous.until) {
			return hold(errBootstrapPassive)
		}
		if err := a.pendingProjection(ctx, s.kube); err != nil {
			return hold(err)
		}
		until, e := a.pendingTenure(ctx, s.pendingDB, b.holder, true)
		now := time.Now()
		if e != nil || ctx.Err() != nil || !now.Before(until) || !now.Before(previous.until) {
			return hold(e)
		}
		if until.Before(deadline) {
			deadline = until
		}
		// The Job that established custody can finish near its deadline.
		// Keep the verified claim and role identities available during this
		// exchange, only under the just-checked container, projection and
		// pending SQL tenure. launch rechecks each target and issues its own
		// short proof. Never renew concurrently with SQL completion.
		if action == clusterbootstrap.CompleteInitial && !b.continueSetup(previous, deadline) {
			return hold(errBootstrapPassive)
		}
	}
	q := clusterbootstrap.InitialRequest{Action: action, Nonce: newClusterUUID(), Binding: initialDigest(a), Node: a.Member.Name, Deployment: a.Deployment,
		Container: container, ControllerPod: p.podUID, Holder: c.holder, Expires: deadline.UnixMilli()}
	if action == clusterbootstrap.CompleteInitial {
		if x := s.apiStatus.current(a, a.Seed.SourceSHA, time.Now()); x != nil {
			q.APIWitness = setupWitness(x.q.Target, x.address, x.q.Wire)
		}
	}
	answer, err := a.dispatch(ctx, s.kube, q, a.Images["api-backend"])
	if err != nil {
		return hold(err)
	}
	if answer.Stage == clusterbootstrap.BoundInitial && answer.Receipt != a.Bound ||
		previous != nil && previous.reply.Stage == answer.Stage && previous.reply.Receipt != answer.Receipt {
		return hold(errBootstrapPassive)
	}
	b.last.Store(&coldInitialReport{container: container, apiWitness: q.APIWitness, reply: answer, until: deadline})
	return ctx.Err()
}

func (b *coldInitialController) continueSetup(previous *coldInitialReport, until time.Time) bool {
	if !time.Now().Before(previous.until) || !time.Now().Before(until) {
		return false
	}
	// Do not carry a challenge response or a caller credential forward.
	next := &coldInitialReport{container: previous.container, apiWitness: previous.apiWitness, until: until,
		reply: clusterbootstrap.InitialAnswer{Stage: previous.reply.Stage, Receipt: previous.reply.Receipt,
			Setup: previous.reply.Setup, AwaitingUnlock: previous.reply.AwaitingUnlock}}
	return b.last.CompareAndSwap(previous, next)
}

// An authenticated wait retains only the irreversible claim and the
// restricted API target. Recheck current setup placement every tick. A
// missing role, lost route or unlock wakes the native reconciler immediately.
func (b *coldInitialController) setupWaiting(ctx context.Context, s *initialControllerStartup, previous *coldInitialReport) bool {
	if s.apiStatus != nil {
		if report := s.apiStatus.last.Load(); report != nil && report.q.Expires > time.Now().UnixMilli() && report.q.Wire.Bound() {
			return false
		}
	}
	a, p := b.a, b.host.controller
	get := initialKubeReader(ctx, s.kube)
	const app = "app.kubernetes.io/name"
	deps, err := get.byRole(maintenanceAPIOwnerPrefix+"deployments", "apps/v1", "Deployment", app, setupRoles[:])
	if err != nil || nestedMap(deps["api-backend"], "metadata")["uid"] != previous.reply.Setup["api-backend"] {
		return false
	}
	pods, err := get.byRole("/api/v1/namespaces/borealis/pods", "v1", "Pod", app, setupRoles[:])
	if err != nil {
		return false
	}
	for _, role := range setupRoles {
		if ready, err := p.roleOnTarget(get, role, a.Seed.SourceSHA, deps[role], pods[role], true); err != nil || !ready {
			return false
		}
	}
	if ready, err := p.setupRoutes(get, pods); err != nil || !ready {
		return false
	}
	exp, err := a.pendingTenure(ctx, s.pendingDB, b.holder, false)
	if err != nil || previous != b.last.Load() || !time.Now().Before(previous.until) || !time.Now().Before(exp) {
		return false
	}
	if time.Until(exp) > clusterControllerLeaseRenewInterval && time.Until(previous.until) > clusterControllerLeaseRenewInterval {
		return true
	}

	// A locked API can wait indefinitely for a human. Renew only the
	// existing pending SQL lease and only while this same controller,
	// live restricted API and projection still agree. Never refresh a
	// previous execution grant, reissue the native claim or run a Job
	// to rediscover unchanged setup. Each API transaction checks SQL.
	if !s.apiStatus.lockedSetup(pods["api-backend"], a, time.Now()) || a.pendingProjection(ctx, s.kube) != nil ||
		!time.Now().Before(previous.until) || !time.Now().Before(exp) {
		return false
	}
	renewed, err := a.pendingTenure(ctx, s.pendingDB, b.holder, true)
	until, ok := ctx.Deadline()
	if err != nil || !ok || !time.Now().Before(previous.until) || !time.Now().Before(exp) || !time.Now().Before(renewed) ||
		!s.apiStatus.lockedSetup(pods["api-backend"], a, time.Now()) {
		return false
	}
	if renewed.Before(until) {
		until = renewed
	}
	return b.continueSetup(previous, until)
}

func (r *coldInitialReport) sameSetup(next *coldInitialReport, role string, now time.Time) bool {
	return next != nil && now.Before(r.until) && now.Before(next.until) && next.container == r.container &&
		next.reply.Stage == r.reply.Stage && next.reply.Receipt == r.reply.Receipt && next.reply.Setup[role] == r.reply.Setup[role] &&
		(role == "api-backend" || next.apiWitness == r.apiWitness)
}

func (b *coldInitialController) launch(ctx context.Context, c *clusterController, role string, target protectedLaunchTarget) (protectedLaunchProof, error) {
	if c.startup.completed() {
		return b.host.launch(ctx, c, role, target)
	}
	p := b.host.controller
	var zero protectedLaunchProof
	report := b.last.Load()
	if report == nil || !time.Now().Before(report.until) || !vipScopeUUID(report.reply.Setup[role]) || c.holder != b.holder {
		return zero, errBootstrapPassive
	}
	var exp time.Time
	var deployment string
	for checked := false; ; checked = true {
		active, err := p.callerContainer(ctx, c.startup.kube, c.holder, b.a.Seed.SourceSHA, false)
		if err != nil || active != report.container {
			return zero, errBootstrapPassive
		}
		deployment, err = p.launchPlacement(initialKubeReader(ctx, c.startup.kube), role, b.a.Seed.SourceSHA, target)
		if err != nil || deployment != report.reply.Setup[role] {
			return zero, errBootstrapPassive
		}
		if err := b.a.pendingProjection(ctx, c.startup.kube); err != nil {
			return zero, err
		}
		exp, err = b.a.pendingTenure(ctx, c.startup.pendingDB, c.holder, false)
		if err != nil || c.startup.completed() || !time.Now().Before(exp) || !time.Now().Before(report.until) {
			return zero, errBootstrapPassive
		}
		next := b.last.Load()
		if next == report {
			break
		}
		// A renewal may overtake placement. Retry the read set once,
		// only for the same verified custody and exact target.
		if checked || !report.sameSetup(next, role, time.Now()) {
			return zero, errBootstrapPassive
		}
		report = next
	}
	if role != "api-backend" {
		x := c.startup.apiStatus.current(b.a, b.a.Seed.SourceSHA, time.Now())
		if x == nil || report.apiWitness == "" || report.apiWitness != setupWitness(x.q.Target, x.address, x.q.Wire) {
			return zero, errBootstrapPassive
		}
		if until := time.UnixMilli(x.q.Expires); until.Before(exp) {
			exp = until
		}
	}
	if exp.After(report.until) {
		exp = report.until
	}
	if until := time.Now().Add(clusterControllerLeaseRenewInterval); exp.After(until) {
		exp = until
	}
	proof := protectedLaunchProof{Role: role, Holder: c.holder, ControllerUID: p.deploymentUID, Revision: b.a.Seed.SourceSHA,
		PodUID: target.PodUID, Origin: b.a.Origin, NodeID: b.a.Member.NodeID, DeploymentUID: deployment, Generation: b.a.Seed.Generation,
		Until: exp, WireGuard: b.a.WireGuard, Setup: true}
	if role == "api-backend" {
		proof.Pending = &pendingInstallation{b.a.Seed, b.a.Member, b.a.Release}
	}
	return proof, ctx.Err()
}

// Use identical current-release selection on both sides of native
// observation. Neither endpoint may nominate an unverified controller.
func (p *initialControllerPlan) selectInstalled(call context.Context, k *kubernetesAPIClient, db *sql.DB, a initialAuthority, name, rev string, candidate bool) (privateUpdate, error) {
	var update privateUpdate
	var release, base, application, reason string
	var m topologyMember
	m.Name = name
	n := clusterControllerNode{Name: name}
	err := db.QueryRowContext(call, `SELECT n.id,n.management_ip,s.baseline_release,s.baseline_sha,n.release_tag,n.release_sha,n.application_state,COALESCE(n.drain_reason,'')
FROM engine.cluster_state s JOIN engine.cluster_nodes n ON n.node_name=$2
WHERE s.id=1 AND s.enabled=1 AND s.cluster_id=$1 AND n.membership_state='Active'`, a.Seed.ClusterID, name).Scan(&n.ID, &m.Address, &release, &base, &n.ReleaseTag, &n.ReleaseSHA, &application, &reason)
	m.NodeID = n.ID
	if m.NodeID == a.Member.NodeID && m.Name == a.Member.Name && m.Address == a.Member.Address {
		m = a.Member
	}
	if err != nil || !vipScopeUUID(n.ID) || len(validateClusterIP("node", m.Address)) != 0 || !validClusterBaselineRelease(release, base) {
		return update, errors.Join(errBootstrapPassive, err)
	}
	if candidate || application != "active" || reason != "" || n.ReleaseTag != release || n.ReleaseSHA != base || rev != base {
		update = privateUpdate{writer: expansionWriter{origin: a.Origin}, startup: &initialControllerStartup{pendingDB: db}, name: name, address: m.Address}
		op, err := update.read(call)
		sourceResume := !candidate && rev == base && n.ReleaseSHA == base && n.ReleaseTag == release && application == "drained" && update.sourceMaintenance()
		if err != nil || !update.target(op, []clusterControllerNode{n}) || !(update.maintenanceStep() || sourceResume) || update.source.SHA != base || update.source.Release != release ||
			!(application == "drained" && reason == firstText(cleanText(op.Payload["reason"]), op.Kind) || application == "active" && reason == "") ||
			!(rev == update.sha || !candidate && rev == base) {
			return update, errors.Join(errBootstrapPassive, err)
		}
		if rev == update.sha {
			release = update.release
		}
	}
	if release != a.Release || rev != a.Seed.SourceSHA {
		p.images, err = privateRevisionImages(call, release, rev)
		if err != nil {
			return update, err
		}
	}
	deployment := nodeWorkloadDeploymentName(initialControllerRole, name)
	if candidate {
		deployment = maintenanceCandidateName(initialControllerRole, name)
	}
	selected, err := initialKubeReader(call, k)(maintenanceAPIOwnerPrefix + "deployments/" + deployment)
	d, ok := clusterSSHStorageMetadata(selected, "apps/v1", "Deployment", "borealis")
	if err != nil || !ok || !vipScopeUUID(d.UID) {
		return update, errBootstrapPassive
	}
	p.member, p.deploymentUID = m, d.UID

	return update, call.Err()
}
