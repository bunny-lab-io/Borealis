package main

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// The authenticated controller broker supplies this target. No query, CLI
// argument or local file can turn a process into an admitted application.
type protectedLaunchTarget struct{ PodName, PodUID, Node string }

// No authentication material or mutable journal is disclosed to consumers.
// An observed setup process cannot turn this response into a runtime grant.
type protectedLaunchProof struct {
	Pending                                                              *pendingInstallation
	Role, Holder, Revision, NodeID, PodUID, DeploymentUID, ControllerUID string
	Origin                                                               expansionFence
	Generation                                                           int64
	Until                                                                time.Time
	Setup                                                                bool
	WireGuard                                                            initialWireGuardBinding
}

func (p protectedLaunchProof) matches(role string, target protectedLaunchTarget, now time.Time) bool {
	if !textInSet(role, "api-backend", "job-scheduler", "borealis-operator") || p.Role != role || p.Holder == "" ||
		p.Generation <= 0 || !clusterControllerSHARegex.MatchString(p.Revision) || !p.Until.After(now) ||
		p.Until.After(now.Add(clusterControllerLeaseRenewInterval)) || !p.WireGuard.bound() ||
		p.Origin.Epoch != 1 || p.Origin.Closed || p.Origin.System == 0 || p.PodUID != target.PodUID ||
		!clusterSSHStorageName(target.PodName) || len(validateClusterNodeName("node", target.Node)) != 0 {
		return false
	}
	ids := map[string]bool{}
	for _, id := range []string{p.Origin.Installation, p.Origin.Database, p.Origin.Projection, p.Origin.Operation,
		p.NodeID, p.PodUID, p.DeploymentUID, p.ControllerUID, p.WireGuard.UID} {
		if !vipScopeUUID(id) || ids[id] {
			return false
		}
		ids[id] = true
	}
	return true
}

func (c *clusterController) protectedLaunch(ctx context.Context, role string) (protectedLaunchProof, error) {
	target, ok := ctx.Value(protectedLaunchTarget{}).(protectedLaunchTarget)
	if !ok || c == nil || c.holder == "" || c.startup == nil || c.startup.holder != c.holder ||
		c.startup.launch == nil || !textInSet(role, "api-backend", "job-scheduler", "borealis-operator") ||
		!vipScopeUUID(target.PodUID) || !clusterSSHStorageName(target.PodName) ||
		len(validateClusterNodeName("node", target.Node)) != 0 || ctx.Err() != nil {
		return protectedLaunchProof{}, errBootstrapPassive
	}
	p, err := c.startup.launch(ctx, c, role, target)
	if err != nil || p.Holder != c.holder || !p.matches(role, target, time.Now()) || ctx.Err() != nil {
		return protectedLaunchProof{}, errBootstrapPassive
	}
	return p, nil
}

// These identifiers are only sent to the setup API. They never confer
// administrative or ordinary application authority.
type pendingInstallation struct {
	Seed    installationSeed
	Member  topologyMember
	Release string
}

type pendingSetupProof func(context.Context) (protectedLaunchProof, error)

func (p protectedLaunchProof) pendingValid() bool {
	if !p.Setup || p.Role != "api-backend" || p.Pending == nil || !time.Now().Before(p.Until) || p.Holder == "" || p.Origin.Closed || p.Origin.Epoch != 1 {
		return false
	}
	s, m := p.Pending.Seed, p.Pending.Member
	return s.valid() && s.ClusterID == p.Origin.Installation && s.OperationID == p.Origin.Operation && s.Generation == p.Generation &&
		s.SourceSHA == p.Revision && m.NodeID == s.OriginalNodeID && m.NodeID == p.NodeID && s.MachineID == m.MachineID &&
		validClusterBaselineRelease(p.Pending.Release, p.Revision)
}

// Only the scoped setup mux owns this connector. Hold the member, drain,
// and lease rows through commit. A local API proof cannot follow an enabled
// database, a lease transfer, a foreign RW route or a withdrawn drain.
func (p protectedLaunchProof) checkPending(ctx context.Context, tx *sql.Tx) error {
	if !p.pendingValid() || tx == nil || !initialRWMatches(ctx, tx, p.Origin.System) {
		return errBootstrapPassive
	}
	if err := lockInitialMembership(ctx, tx); err != nil {
		return err
	}
	until, err := pendingMemberLease(ctx, tx, p.Pending.Seed, p.Pending.Release, p.Pending.Member, p.Holder, false)
	if err != nil || p.Until.After(until) {
		return errors.Join(errBootstrapPassive, err)
	}
	var ok bool
	err = tx.QueryRowContext(ctx, `SELECT config_json::jsonb->>'expansion_drain'=$2 AND clock_timestamp()<$3
 FROM engine.cluster_state WHERE id=1 AND cluster_id=$1 FOR SHARE NOWAIT`, p.Origin.Installation, expansionWire(p.Origin), p.Until).Scan(&ok)
	if err != nil || !ok || !time.Now().Before(p.Until) {
		return errors.Join(errBootstrapPassive, err)
	}
	return ctx.Err()
}
