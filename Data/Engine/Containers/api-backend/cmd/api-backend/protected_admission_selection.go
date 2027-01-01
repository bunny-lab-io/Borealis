package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Current ownership, backup and live replication come from the protected
// controller. Read the post-drain horizon independently from the bound
// effect receipt. Neither SQL nor a holder selected here can replace it.
type protectedExpansionEvidence struct {
	gate    func(context.Context, *sql.Tx) (expansionGate, error)
	witness func(context.Context, *sql.Tx, expansionObservation) (expansionRead, error)
	proof   func(context.Context, string, int64) (expansionProof, error)
}

func (p protectedExpansionEvidence) writer(k *kubernetesAPIClient, origin expansionFence) (expansionWriter, error) {
	w, err := protectedExpansionWriter(k, origin, expansionProof{}, p.gate)
	if err != nil {
		return expansionWriter{}, err
	}
	if p.proof != nil {
		w.witness = p.witness
	}
	w.selectProof = func(ctx context.Context, id string, attempt int64) (expansionWriter, error) {
		if p.proof == nil || p.witness == nil || !vipScopeUUID(id) || id == origin.Operation || attempt <= 0 || ctx.Err() != nil {
			return expansionWriter{}, errExpansionHeld
		}
		proof, err := p.proof(ctx, id, attempt)
		if err != nil || proof.operation.ID != id || proof.operation.Attempt != attempt || proof.system != origin.System || proof.uid != origin.Database || ctx.Err() != nil {
			return expansionWriter{}, errors.Join(errExpansionHeld, err)
		}
		// The observer captures the owner at construction. Never update a
		// shared writer's proof in place while holders or operations change.
		// An owner selection cannot supply an acknowledged WAL horizon. Read
		// that from the independent target at the protected decision instead.
		proof = expansionProof{operation: proof.operation, system: origin.System, uid: origin.Database}
		selected, err := protectedExpansionWriter(k, origin, proof, p.gate)
		if err != nil {
			return expansionWriter{}, err
		}
		selected.runtime = w.runtime
		selected.witness = p.witness
		return selected, nil
	}
	return w, nil
}

// The admitted pair, not whichever administrative job happens to be current,
// identifies the historical protected transition on a recovered controller.
func (w expansionWriter) recoveredPair(ctx context.Context, db *sql.DB, e topologyEvidence) (expansionWriter, error) {
	id, _ := e.State.Config["current_admission_operation_id"].(string)
	if w.selectProof == nil || db == nil || !vipScopeUUID(id) || id == w.origin.Operation || e.State.ClusterID != w.origin.Installation ||
		e.State.ActiveSize != 3 || e.State.DesiredSize != 3 || e.State.ActiveOperation != "" {
		return expansionWriter{}, errExpansionHeld
	}
	var attempt int64
	var payload, details string
	err := db.QueryRowContext(ctx, `SELECT o.attempt, o.payload_json,
 (SELECT CASE WHEN octet_length(r.details_json)<=16384 THEN r.details_json END
  FROM engine.cluster_operation_events r WHERE r.operation_id=o.id AND r.cluster_id=s.cluster_id AND r.event_type='membership_admitted')
 FROM engine.cluster_state s JOIN engine.cluster_operations o ON o.id=$1
 WHERE s.id=1 AND s.cluster_id=$2 AND s.active_size=3 AND s.desired_size=3 AND s.active_operation_id IS NULL
 AND s.config_json::jsonb->>'current_admission_operation_id'=o.id AND o.kind='ssh_onboarding' AND o.state='succeeded'
 AND o.current_step='complete' AND o.finished_at IS NOT NULL AND COALESCE(o.error_text,'')=''
 AND octet_length(o.payload_json)<=262144 AND o.payload_json::jsonb->'require_member_boot'='true'::jsonb`,
		id, w.origin.Installation).Scan(&attempt, &payload, &details)
	if err != nil || !admittedPairMatches(e, w.origin, id, attempt, payload, details) {
		return expansionWriter{}, errors.Join(errExpansionHeld, err)
	}
	return w.selectProof(ctx, id, attempt)
}

// Restart must corroborate the observed members against the original
// inspection and admitted resources. Neither the signed approval nor these
// historical bindings prove current voting, a present grant or WAL lineage.
func admittedPairMatches(e topologyEvidence, f expansionFence, id string, attempt int64, payload, details string) bool {
	receipt, proof, prepared, ok := admissionEvidence(f, e.KubeSystemUID, id, attempt, payload, details)
	if !ok || e.Database.SystemID != f.System || e.Database.ClusterUID != f.Database {
		return false
	}
	roster := pairRoster(e)
	if len(roster) != 3 {
		return false
	}
	source := proof.Source.Members[0]
	for _, r := range receipt.Members {
		m := roster[r.NodeID]
		if m.UID != r.NodeUID || m.Name != r.NodeName {
			return false
		}
		if r.TargetID == "" {
			if !m.Source || source.NodeID != m.NodeID || source.NodeUID != m.UID || source.Name != m.Name || source.Address != m.Address || source.MachineID != m.MachineID {
				return false
			}
			continue
		}
		matched := false
		for _, join := range prepared.Targets {
			if join.TargetID != r.TargetID || join.Prejoin == nil {
				continue
			}
			x := join.Prejoin.Receipt
			matched = x.MemberID == m.VoterID && x.MemberName == r.MemberName && x.MemberName == m.VoterName &&
				x.Node.NodeUID == m.UID && x.Node.Hostname == m.Name && x.Node.Address == m.Address && x.Node.MachineID == m.MachineID
		}
		if !matched {
			return false
		}
	}
	return true
}

// Only stable identity fields participate in receipt reuse. A changed
// controller, Pod, heartbeat or order does not change admitted membership.
type admittedVoter struct {
	topologyMember
	VoterName, NamespaceUID string
	Source                  bool
}

func pairRoster(e topologyEvidence) map[string]admittedVoter {
	if len(e.Enrolled) != 3 || len(e.Voters) != 3 || !vipScopeUUID(e.KubeSystemUID) {
		return nil
	}
	// Source rows in the admission receipt have no etcd member name or ID.
	// Bind the current voter to the independent pre-expansion identity.
	// After a supported reduction the source may be a retained survivor.
	source := e.Seed.OriginalNodeID
	if r := e.Retirement; r != nil {
		if !r.Settled || !r.PermanentlyFenced || r.Seed != e.Seed || r.Previous.NodeID != source || r.Survivor.NodeID == source {
			return nil
		}
		source = r.Survivor.NodeID
	}
	roster := make(map[string]admittedVoter, 3)
	for _, m := range e.Enrolled {
		for _, v := range e.Voters {
			if m.VoterID != 0 && m.VoterID == v.ID && !v.Learner && v.Address == m.Address && clusterbootstrap.ValidK3sMemberName(v.Name, m.Name) {
				isSource := m.NodeID == source
				if isSource && (v != e.SourceVoter || e.Retirement != nil && e.Retirement.Survivor != m) {
					return nil
				}
				roster[m.NodeID] = admittedVoter{m, v.Name, e.KubeSystemUID, isSource}
			}
		}
	}
	if len(roster) != 3 || !roster[source].Source {
		return nil
	}
	return roster
}

func admissionEvidence(f expansionFence, namespace, id string, attempt int64, payload, details string) (clusterSSHAdmittedMembers, clusterSSHParentProof, clusterSSHPreparationReceipt, bool) {
	var baseline clusterbootstrap.Expected
	var members json.RawMessage
	var system string
	if clusterBootstrapObject([]byte(details), map[string]any{"admitted_members": &members, "postgres_system_identifier": &system}) != nil ||
		system != strconv.FormatUint(f.System, 10) ||
		clusterBootstrapObject([]byte(payload), map[string]any{"baseline_release": &baseline.Release, "baseline_sha": &baseline.SourceSHA}) != nil {
		return clusterSSHAdmittedMembers{}, clusterSSHParentProof{}, clusterSSHPreparationReceipt{}, false
	}
	receipt, err := parseClusterSSHAdmittedMembers(members)
	if err != nil || receipt.ClusterID != f.Installation || receipt.OperationID != id || receipt.Attempt != attempt || receipt.KubeSystemUID != namespace ||
		receipt.PayloadSHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(payload))) || receipt.Controller != preparedExecutor(payload) {
		return clusterSSHAdmittedMembers{}, clusterSSHParentProof{}, clusterSSHPreparationReceipt{}, false
	}
	anchor := clusterSSHTargetLease{OperationID: id, OperationAttempt: attempt, ControllerHolder: receipt.Controller}
	proof, _, err := parseClusterSSHPreparationInspection([]byte(payload), anchor, baseline)
	if err != nil || proof.Source.ClusterID != f.Installation || proof.Source.KubeSystemUID != namespace || len(proof.Source.Members) != 1 {
		return clusterSSHAdmittedMembers{}, clusterSSHParentProof{}, clusterSSHPreparationReceipt{}, false
	}
	prepared, err := parseClusterSSHPreparationReceiptVersion(payload, proof, 2)
	if err != nil || len(prepared.Targets) != 2 {
		return clusterSSHAdmittedMembers{}, clusterSSHParentProof{}, clusterSSHPreparationReceipt{}, false
	}
	return receipt, proof, prepared, true
}
