package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// While the preparation worker joins its targets, SQL still has one member.
// Keep the unadmitted observations separate from both that row and the
// eventual settled receipt. They can reach only the controller lease CAS.
type joiningVoters struct {
	payloadSHA string
	nodes      []clusterbootstrap.MembershipNodeExpectation
	offset     int64
	allocation int64
}

func (b *coldRuntime) joiningVoters(ctx context.Context, e *topologyEvidence, payload string) error {
	a, op := b.a, e.Operation
	if !pairAwaitingTargets(op) || b.controller.member != a.Member || e.State.ActiveSize != 1 ||
		!pairRecoverySource(a.Storage, a.Origin, a.Member.NodeID, nestedMap(op.Payload, snapshotReceiptKey)) {
		return errBootstrapPassive
	}
	source, err := readClusterSSHExpansionSource(ctx, b.db, a.Origin, op.ID)
	if err != nil {
		return err
	}
	owner := clusterSSHTargetLease{OperationID: op.ID, OperationAttempt: op.Attempt, ControllerHolder: preparedExecutor(payload)}
	proof, version, err := parseClusterSSHPreparationInspection([]byte(payload), owner, clusterBaselineExpected(source.Release, source.SHA))
	if err != nil || version != clusterbootstrap.K3sPins().Version || len(proof.Source.Members) != 1 || len(proof.Cohort.Targets) != 2 ||
		proof.Source.ClusterID != a.Origin.Installation || proof.Source.KubeSystemUID != a.Namespace || proof.Source.ControlPlaneVIP != source.ControlVIP ||
		proof.Source.EdgeVIP != source.EdgeVIP || source.Release != e.ServingRelease || source.SHA != e.ServingSHA {
		return errors.Join(errBootstrapPassive, err)
	}
	m := proof.Source.Members[0]
	if m.NodeID != a.Member.NodeID || m.NodeUID != a.Member.UID || m.MachineID != a.Member.MachineID || m.Address != a.Member.Address || m.Name != a.Member.Name {
		return errBootstrapPassive
	}
	approval, report, err := parseClusterSSHPreparationAuthorization(payload, proof, source)
	var confirmation clusterSSHPreparationConfirmation
	if err != nil || approval.Version != 2 || report.Version != 2 || clusterBootstrapObject([]byte(payload), map[string]any{"ssh_preparation_confirmation": &confirmation}) != nil {
		return errors.Join(errBootstrapPassive, err)
	}
	deadline, err := pairExecutionDeadline(payload, confirmation, clusterSSHPreparationWorkerBudget(true, 2), time.Now())
	if err != nil {
		return err
	}
	if deadline.Before(e.ValidUntil) {
		e.ValidUntil = deadline
	}
	// Pin the last committed allocation before looking at Nodes. Its ID
	// alone grants nothing. The lease statement must still match that
	// exact event to this attempt, payload, worker and both target claims.
	var allocation int64
	if err := b.db.QueryRowContext(ctx, `SELECT coalesce(max(id),0) FROM engine.cluster_operation_events
 WHERE operation_id=$1 AND event_type=$2`, op.ID, sshPreparationAllocated).Scan(&allocation); err != nil {
		return errors.Join(errBootstrapPassive, err)
	}
	// The first read constrains the supervisor request. Compare the complete
	// UID, boot and placement set again after the fresh native response.
	nodes, _, err := readSSHMembershipNodes(ctx, b.k.getClusterSSHNodeCohortJSON, proof.Cohort, proof.Source, version, nil)
	if err != nil {
		return err
	}
	if len(nodes) > 1 && allocation <= 0 {
		return errBootstrapPassive
	}
	slices.SortFunc(nodes, func(i, j clusterbootstrap.MembershipNodeExpectation) int {
		return strings.Compare(i.Node.Address, j.Node.Address)
	})
	p := &joiningVoters{payloadSHA: sshPreparationFenceDigest(payload), nodes: nodes, offset: pairRecoveryOffset(payload), allocation: allocation}
	e.joining = p
	return ctx.Err()
}

// The supervisor is the source of the joining numeric IDs until the native
// journals settle. Never infer them from addresses or reuse this observation
// in an admitted cohort. The founder ID must match the sealed origin.
func (p *joiningVoters) matches(roster []clusterbootstrap.K3sEtcdMember, source clusterbootstrap.K3sEtcdMember) bool {
	if len(roster) != len(p.nodes) || !slices.Contains(roster, source) {
		return false
	}
	seen := map[uint64]bool{}
	for i, r := range roster {
		if r.Learner || r.ID == 0 || seen[r.ID] || r.Address != p.nodes[i].Node.Address || r.Name != p.nodes[i].MemberName {
			return false
		}
		seen[r.ID] = true
	}
	return true
}

func (p *joiningVoters) current(list []map[string]any, v *coldVoter, source clusterbootstrap.K3sEtcdMember) bool {
	if len(list) != len(p.nodes) || !p.matches(v.roster, source) {
		return false
	}
	for _, expected := range p.nodes {
		n := expected.Node
		i := slices.IndexFunc(list, func(o map[string]any) bool { return nestedMap(o, "metadata")["uid"] == n.NodeUID })
		if i < 0 {
			return false
		}
		obj := list[i]
		m := topologyMember{Name: n.Hostname, MachineID: n.MachineID, Address: n.Address, UID: n.NodeUID}
		boot, ok := currentVoterNode(obj, m, expected.MemberName)
		if !ok || boot != n.BootID {
			return false
		}
		if expected.MemberName == source.Name {
			labels := nestedMap(nestedMap(obj, "metadata"), "labels")
			if boot != v.boot || labels["borealis.io/application-state"] != "active" || labels["borealis.io/engine-node"] != "true" ||
				nestedMap(nestedMap(obj, "status"), "nodeInfo")["kubeletVersion"] != n.K3sVersion {
				return false
			}
			continue
		}
		// No active or partially promoted target may be covered by a
		// pre-admission observation, even if it retains the same Node UID.
		observed, err := clusterbootstrap.ParseK3sJoinedNodeIdentity([]byte(expansionWire(obj)), clusterbootstrap.K3sJoinedNodeIdentity{
			Hostname: n.Hostname, MachineID: n.MachineID, BootID: n.BootID, Address: n.Address, K3sVersion: n.K3sVersion})
		if err != nil || observed != n {
			return false
		}
	}
	return true
}
