package main

import (
	"context"
	"errors"
	"strings"
)

// Look up the machine observed during the completed admission. A reboot
// changes Linux's boot ID. Reinstalling the host with the same node name can
// leave the Kubernetes object in place while changing its machine identity.
func originalRecoveryMachine(ctx context.Context, db clusterAutomaticRecoveryReader, r clusterAutomaticRecoveryRecord) (string, error) {
	var machine string
	err := db.QueryRowContext(ctx, `WITH original AS (
        SELECT o.payload_json::jsonb AS payload,member
        FROM engine.cluster_operations o JOIN engine.cluster_operation_events e
        ON e.operation_id=o.id AND e.cluster_id=$2 AND e.event_type='membership_admitted',
        LATERAL jsonb_array_elements(e.details_json::jsonb#>'{admitted_members,members}') member
        WHERE o.id=$1 AND o.kind='ssh_onboarding' AND o.state='succeeded' AND o.current_step='complete'
        AND octet_length(o.payload_json)<=262144
        AND e.details_json::jsonb#>>'{admitted_members,payload_sha256}'=encode(sha256(convert_to(o.payload_json,'UTF8')),'hex')
        AND member->>'node_id'=$3 AND member->>'node_name'=$4 AND member->>'node_uid'=$5
    )
    SELECT (SELECT source->>'MachineID' FROM original, LATERAL jsonb_array_elements(payload#>'{ssh_inspection,proof,source,Members}') source
        WHERE NOT (member ? 'target_id') AND source->>'NodeID'=$3 AND source->>'Name'=$4 AND source->>'NodeUID'=$5
        UNION ALL
        SELECT target#>>'{prejoin,receipt,node,machine_id}' FROM original, LATERAL jsonb_array_elements(payload#>'{ssh_preparation,targets}') target
        WHERE target->>'target_id'=member->>'target_id' AND target#>>'{prejoin,receipt,node,hostname}'=$4
        AND target#>>'{prejoin,receipt,node,node_uid}'=$5)`, r.AdmissionID, r.ClusterID, r.NodeID, r.NodeName, r.NodeUID).Scan(&machine)
	if err != nil || !clusterSSHMachineID.MatchString(machine) || machine == strings.Repeat("0", 32) {
		return "", errors.New("original Ubuntu machine identity is unavailable from admission")
	}
	return machine, nil
}

// Recheck the whole original cohort. Every read of the returning Node must
// still show its own automatic drain, original machine and withdrawn roles.
func observeReturningEngine(ctx context.Context, kube *kubernetesAPIClient, s automaticMaintenanceState, machine string) (bool, error) {
	get := func(ctx context.Context, path string, out any) error {
		if err := kube.getClusterAutomaticRecoveryJSON(ctx, path, out); err != nil {
			return err
		}
		if path != "/api/v1/nodes/"+s.record.NodeName {
			return nil
		}
		node := *(out.(*clusterNativeObservationObject))
		meta, status := clusterSSHStorageMap(node, "metadata"), clusterSSHStorageMap(node, "status")
		if !automaticNodeWithdrawn(meta, s.record.OperationID) || clusterSSHStorageText(clusterSSHStorageMap(status, "nodeInfo"), "machineID") != machine {
			return errors.New("returning Node differs from admitted Ubuntu machine or automatic drain")
		}
		return nil
	}
	ready, err := readRecoveryReadiness(ctx, get, s.members)
	if err != nil {
		return false, err
	}
	for _, status := range ready {
		if status != "True" {
			return false, nil
		}
	}
	return len(ready) == 3, nil
}

func automaticNodeWithdrawn(meta map[string]any, id string) bool {
	labels, ann := clusterSSHStorageMap(meta, "labels"), clusterSSHStorageMap(meta, "annotations")
	if labels["borealis.io/application-state"] != "drained" || ann["borealis.io/drain-reason"] != automaticDrainReason(id) || ann["etcd.k3s.cattle.io/remove"] != nil || ann["etcd.k3s.cattle.io/removed-node-name"] != nil {
		return false
	}
	for key, value := range clusterRoleLabels(false) {
		if labels[key] != value {
			return false
		}
	}
	return true
}
