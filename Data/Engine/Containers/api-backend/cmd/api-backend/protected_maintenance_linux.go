package main

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

type privateImagePins struct {
	release, sha string
	images       map[string]string
}

// Cache only authenticated content identities, never execution eligibility.
func privateRevisionImages(ctx context.Context, release, sha string) (map[string]string, error) {
	if !clusterSnapshotReleaseRE.MatchString(release) || !clusterControllerSHARegex.MatchString(sha) {
		return nil, errBootstrapPassive
	}
	inventory, err := resolveClusterSSHImageInventory(ctx, clusterBaselineExpected(release, sha))
	if err != nil {
		return nil, err
	}
	images := inventory.inventory.PinnedImages()
	for _, role := range permanentRoles {
		if !(clusterbootstrap.InitialWorkload{Role: role}).ValidImage(images[role]) {
			return nil, errBootstrapPassive
		}
	}
	return images, nil
}

func (l *initialLaunchState) images(ctx context.Context, release, sha string) (map[string]string, error) {
	if p := l.pins.Load(); p != nil && p.release == release && p.sha == sha {
		return p.images, nil
	}
	images, err := privateRevisionImages(ctx, release, sha)
	if err != nil {
		return nil, err
	}
	l.pins.Store(&privateImagePins{release, sha, images})
	return images, nil
}

func (u privateUpdate) maintenanceStep() bool {
	action, ok := strings.CutPrefix(u.step, "node:"+u.node+":")
	return u.state == "running" && (u.step == "verify_cluster" || ok && textInSet(action, "redeploy_revision", "inspect_candidate_health", "minimum_candidate_soak", "promote_candidate", "inspect_health", "minimum_ready_soak", "restore_roles", "inspect_role_health", "minimum_role_soak", "exit_drain"))
}

// Independent of ordinary admission. This read can neither claim a step,
// create a Job, mark an effect settled nor update the release projection.
func (h protectedFirstBootHost) maintenanceLaunch(ctx context.Context, c *clusterController, r *kubernetesClusterStepRunner, p protectedLaunchProof, target protectedLaunchTarget) (protectedLaunchProof, error) {
	var none protectedLaunchProof
	u := privateUpdate{writer: *r.protected, startup: c.startup, kube: r.kube, holder: c.holder}
	op, err := u.read(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return h.resumeLaunch(ctx, c, r, p, target)
	}
	source := u.preDrain() && p.Role == "api-backend"
	if err != nil || !(source || u.maintenanceStep()) || !p.WireGuard.Bound() {
		return none, errBootstrapPassive
	}
	plan := h.controller
	release, revision := u.release, u.sha
	if source {
		release, revision = u.source.Release, u.source.SHA
	}
	plan.images, err = h.launchState.images(ctx, release, revision)
	if err != nil {
		return none, err
	}
	// Neither this passive observer nor its caller can submit a step.
	u.observing = true
	if err = u.checkpoint(ctx, op, false); err != nil || target.Node != u.name || u.owner.Generation <= 0 {
		return none, errors.Join(errBootstrapPassive, err)
	}
	plan.member.Name = u.name
	get := initialKubeReader(ctx, r.kube)
	if source {
		p.Resume = true
		p.DeploymentUID, err = plan.launchPlacement(get, p.Role, revision, target)
	} else {
		p.DeploymentUID, err = plan.maintenancePlacement(func(path string) (map[string]any, error) {
			v, e := get(path)
			if path == maintenanceAPIOwnerPrefix+"deployments/"+nodeWorkloadDeploymentName(p.Role, target.Node) && e == nil {
				p.Resume = true
			}
			return v, e
		}, p.Role, revision, target)
	}
	if err != nil || ctx.Err() != nil {
		return none, errBootstrapPassive
	}
	p.NodeID, p.Generation, p.Revision = u.node, u.owner.Generation, revision
	p.Until = u.validUntil
	p.Maintenance = &maintenanceProof{Operation: u.id, Attempt: u.attempt, Predecessor: u.source.Release, SourceSHA: u.source.SHA, Target: u.release, Backup: initialDigest(nestedMap(op.Payload, snapshotReceiptKey))}
	if source {
		p.Maintenance.PreDrainTargetSHA = u.sha
		if op.Payload[snapshotReceiptKey] == nil {
			p.Maintenance.Backup = ""
		}
	}
	if !p.matches(p.Role, target, time.Now()) {
		return none, errBootstrapPassive
	}
	return p, nil
}

func maintenanceHealth(last *atomic.Pointer[protectedLaunchProof]) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := last.Load()
		if p != nil && p.Maintenance != nil && time.Now().Before(p.Until) && r.Method == http.MethodPost && r.URL.Path == "/api/agent/heartbeat" && r.URL.RawPath == "" && r.URL.RawQuery == "" {
			// Match the native negative-auth probe without parsing a request or
			// admitting a heartbeat, even if a caller attaches a credential.
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodGet || !textInSet(r.URL.Path, "/health", "/startup", "/live", "/ready") || p == nil || p.Maintenance == nil || !time.Now().Before(p.Until) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "maintenance", "admitted": false})
	}
}

// Only the health mux is present while ordinary grants are revoked. Drain
// the listener before the normal API binds, including on cancellation.
func serveMaintenance(ctx context.Context, cfg gatewayConfig, last *atomic.Pointer[protectedLaunchProof], ready <-chan struct{}) error {
	if cfg.ShutdownTimeout <= 0 {
		return errBootstrapPassive
	}
	s := &http.Server{Addr: net.JoinHostPort(cfg.ListenHost, cfg.ListenPort), Handler: maintenanceHealth(last), ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second}
	done := make(chan error, 1)
	go func() { done <- s.ListenAndServe() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	case <-ready:
	}
	stop, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := s.Shutdown(stop); err != nil {
		return errors.Join(err, s.Close())
	}
	if err := <-done; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return ctx.Err()
}

// Only the singleton can enter restricted unlock. A settled pair can
// refresh passive probes, but cannot use this path for key delivery.
func (h protectedFirstBootHost) resumeLaunch(ctx context.Context, c *clusterController, r *kubernetesClusterStepRunner, p protectedLaunchProof, target protectedLaunchTarget) (protectedLaunchProof, error) {
	var none protectedLaunchProof
	if c.startup.resume == nil || !p.WireGuard.Bound() {
		return none, errBootstrapPassive
	}
	e, err := c.startup.resume(ctx)
	now := time.Now()
	view := projectTopology(e, now)
	if err != nil || !view.probeCandidate || e.CurrentOwner.Holder != c.holder ||
		e.Seed.ClusterID != p.Origin.Installation || e.Seed.OperationID != p.Origin.Operation ||
		e.ProjectionUID != p.Origin.Projection || e.Database.ClusterUID != p.Origin.Database || e.Database.SystemID != p.Origin.System {
		return none, errBootstrapPassive
	}
	get := initialKubeReader(ctx, r.kube)
	paired := e.State.ActiveSize == 3
	if paired {
		proof := e.renewal
		id, _ := e.State.Config["current_admission_operation_id"].(string)
		if proof == nil || !proof.probeReady || proof.owner != e.CurrentOwner || !proof.until.Equal(e.LeaseUntil) ||
			proof.record == nil || proof.before == nil || e.ValidUntil.After(proof.earlier.until) ||
			!vipScopeUUID(id) || proof.drain.Closed || proof.drain.Operation != id || !now.Before(proof.earlier.until) {
			return none, errBootstrapPassive
		}
		base, ok := p.Origin.cycle(id, proof.drain)
		if !ok || proof.drain != base.transition(id, false) || proof.fence != base.transition(id, true) {
			return none, errBootstrapPassive
		}
		if p.Role == "api-backend" {
			report, _ := ctx.Value(apiPresence{}).(*apiPresence)
			if report == nil || report.q.Target != target || report.q.Wire != p.WireGuard {
				return none, errBootstrapPassive
			}
			// Reuse the exact Pod lookup that launchPlacement validates.
			read := get
			get = func(path string) (map[string]any, error) {
				obj, err := read(path)
				if path == "/api/v1/namespaces/borealis/pods/"+target.PodName && !report.matchesPod(obj) {
					return nil, errBootstrapPassive
				}
				return obj, err
			}
		}
	} else if view.Phase != topologySettled {
		return none, errBootstrapPassive
	}
	plan := h.controller
	plan.member = launchMember(e.currentLaunchMembers(), target.Node)
	if e.ServingSHA != p.Revision {
		plan.images, err = h.launchState.images(ctx, e.ServingRelease, e.ServingSHA)
		if err != nil {
			return none, err
		}
	}
	p.DeploymentUID, err = plan.launchPlacement(get, p.Role, e.ServingSHA, target)
	if err != nil {
		return none, err
	}
	p.NodeID, p.Generation, p.Revision = plan.member.NodeID, e.CurrentOwner.Generation, e.ServingSHA
	p.Until = e.ValidUntil
	if e.LeaseUntil.Before(p.Until) {
		p.Until = e.LeaseUntil
	}
	if end := now.Add(clusterControllerLeaseRenewInterval); end.Before(p.Until) {
		p.Until = end
	}
	p.Resume = true
	if !p.matches(p.Role, target, time.Now()) || paired && e.renewal.record.Load() != e.renewal.before {
		return none, errBootstrapPassive
	}
	return p, ctx.Err()
}
