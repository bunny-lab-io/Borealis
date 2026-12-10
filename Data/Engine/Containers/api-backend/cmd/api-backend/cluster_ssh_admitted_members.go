package main

import (
	"encoding/json"
	"strings"

	"borealis/api-backend/internal/clusterbootstrap"
)

// The admission decision binds durable SQL membership to the native identities
// seen before failure. A receipt alone grants no boot or recovery authority.
type clusterSSHAdmittedMembers struct {
	Version       int                        `json:"version"`
	OperationID   string                     `json:"operation_id"`
	ClusterID     string                     `json:"cluster_id"`
	KubeSystemUID string                     `json:"kube_system_uid"`
	Controller    string                     `json:"controller"`
	PayloadSHA256 string                     `json:"payload_sha256"`
	Attempt       int64                      `json:"attempt"`
	Members       []clusterSSHAdmittedMember `json:"members"`
}

type clusterSSHAdmittedMember struct {
	NodeID     string `json:"node_id"`
	NodeUID    string `json:"node_uid"`
	NodeName   string `json:"node_name"`
	TargetID   string `json:"target_id,omitempty"`
	MemberName string `json:"etcd_member_name,omitempty"`
}

func (r clusterSSHAdmittedMembers) valid() bool {
	if r.Version != 1 || r.Attempt < 1 || !vipScopeUUID(r.OperationID) || !vipScopeUUID(r.ClusterID) ||
		!vipScopeUUID(r.KubeSystemUID) || !validClusterSSHPreparationDigest(r.PayloadSHA256) ||
		r.Controller == "" || strings.TrimSpace(r.Controller) != r.Controller || len(r.Controller) > 1024 || len(r.Members) != 3 {
		return false
	}
	ids, uids, names, targets := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, member := range r.Members {
		if !vipScopeUUID(member.NodeID) || ids[member.NodeID] || !vipScopeUUID(member.NodeUID) || uids[member.NodeUID] ||
			!clusterControllerNodeRegex.MatchString(member.NodeName) || names[member.NodeName] {
			return false
		}
		ids[member.NodeID], uids[member.NodeUID], names[member.NodeName] = true, true, true
		if member.TargetID == "" {
			if member.MemberName != "" {
				return false
			}
			continue
		}
		if !vipScopeUUID(member.TargetID) || targets[member.TargetID] || !clusterbootstrap.ValidK3sMemberName(member.MemberName, member.NodeName) {
			return false
		}
		targets[member.TargetID] = true
	}
	return len(targets) == 1 || len(targets) == 2
}

// durableIDs comes from INSERT ... RETURNING id in the admission transaction.
// A replacement can reuse a removed node's SQL row under its original ID.
func encodeClusterSSHAdmittedMembers(op clusterControllerOperation, original clusterSSHPreparedAuthority, observed clusterSSHPreparedObservation, durableIDs map[string]string) (string, error) {
	if op.ID != observed.OperationID || op.Attempt != observed.Attempt || original.queue.ClusterID != observed.ClusterID ||
		original.proof.Source.KubeSystemUID != observed.KubeSystemUID || len(durableIDs) != len(original.receipt.Targets) {
		return "", errClusterConflict
	}
	r := clusterSSHAdmittedMembers{Version: 1, OperationID: op.ID, Attempt: op.Attempt, Controller: observed.Controller,
		ClusterID: observed.ClusterID, KubeSystemUID: observed.KubeSystemUID, PayloadSHA256: observed.PayloadSHA256}
	for _, source := range original.proof.Source.Members {
		r.Members = append(r.Members, clusterSSHAdmittedMember{NodeID: source.NodeID, NodeUID: source.NodeUID, NodeName: source.Name})
	}
	for _, target := range original.receipt.Targets {
		node, ok := observed.Nodes[target.TargetID]
		if !ok || target.Prejoin == nil || target.Prejoin.Receipt.Node != node {
			return "", errClusterConflict
		}
		r.Members = append(r.Members, clusterSSHAdmittedMember{NodeID: durableIDs[target.TargetID], TargetID: target.TargetID,
			NodeUID: node.NodeUID, NodeName: node.Hostname, MemberName: target.Prejoin.Receipt.MemberName})
	}
	if !r.valid() {
		return "", errClusterConflict
	}
	encoded, err := json.Marshal(r)
	return string(encoded), err
}

func parseClusterSSHAdmittedMembers(raw []byte) (clusterSSHAdmittedMembers, error) {
	var r clusterSSHAdmittedMembers
	var members []json.RawMessage
	if len(raw) > 8<<10 || clusterBootstrapObject(raw, map[string]any{
		"version": &r.Version, "operation_id": &r.OperationID, "cluster_id": &r.ClusterID, "kube_system_uid": &r.KubeSystemUID,
		"controller": &r.Controller, "payload_sha256": &r.PayloadSHA256, "attempt": &r.Attempt, "members": &members,
	}) != nil || len(members) != 3 {
		return clusterSSHAdmittedMembers{}, errClusterConflict
	}
	for _, encoded := range members {
		var m clusterSSHAdmittedMember
		if clusterBootstrapObject(encoded, map[string]any{"node_id": &m.NodeID, "node_uid": &m.NodeUID, "node_name": &m.NodeName,
			"target_id": &m.TargetID, "etcd_member_name": &m.MemberName}) != nil {
			return clusterSSHAdmittedMembers{}, errClusterConflict
		}
		r.Members = append(r.Members, m)
	}
	if !r.valid() {
		return clusterSSHAdmittedMembers{}, errClusterConflict
	}
	return r, nil
}
