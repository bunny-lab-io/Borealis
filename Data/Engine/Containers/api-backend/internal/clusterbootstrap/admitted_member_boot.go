package clusterbootstrap

import (
	"encoding/json"
	"errors"
)

const AdmittedMemberBootVerb = "ActivateAdmittedMemberBoot"

// Carried only by the controller's fixed, node-pinned action Job. The host
// matches this request against the live Job, namespace and native voter.
type AdmittedMemberBoot struct {
	OperationID   string `json:"operation_id"`
	NodeID        string `json:"node_id"`
	NodeUID       string `json:"node_uid"`
	NodeName      string `json:"node_name"`
	MemberName    string `json:"member_name"`
	KubeSystemUID string `json:"kube_system_uid"`
	Namespace     string `json:"namespace"`
	Job           string `json:"job"`
}

func ParseAdmittedMemberBoot(raw string) (AdmittedMemberBoot, error) {
	var req AdmittedMemberBoot
	if membershipCanonical([]byte(raw), 2048, &req) != nil ||
		!nonzeroPreparationUUID(req.OperationID) || !nonzeroPreparationUUID(req.NodeID) ||
		!nonzeroPreparationUUID(req.NodeUID) || !nonzeroPreparationUUID(req.KubeSystemUID) ||
		!sessionHostname.MatchString(req.NodeName) || req.Namespace != "borealis" ||
		!sessionHostname.MatchString(req.Job) || !ValidK3sMemberName(req.MemberName, req.NodeName) {
		return AdmittedMemberBoot{}, errors.New("invalid admitted-member boot action identity")
	}
	return req, nil
}

func (req AdmittedMemberBoot) Args() []string {
	raw, _ := json.Marshal(req)
	return []string{"client", "--verb", AdmittedMemberBootVerb, "--admitted-boot", string(raw)}
}

func (req AdmittedMemberBoot) VerifyNode(node []byte) error {
	var current struct {
		Metadata struct {
			Name, UID           string
			DeletionTimestamp   *string
			Labels, Annotations map[string]string
		}
	}
	if json.Unmarshal(node, &current) != nil || current.Metadata.Name != req.NodeName ||
		current.Metadata.UID != req.NodeUID || current.Metadata.Annotations["etcd.k3s.cattle.io/node-name"] != req.MemberName ||
		current.Metadata.Annotations["etcd.k3s.cattle.io/remove"] != "" || current.Metadata.Annotations["etcd.k3s.cattle.io/removed-node-name"] != "" ||
		current.Metadata.DeletionTimestamp != nil || current.Metadata.Labels["node-role.kubernetes.io/etcd"] != "true" {
		return errors.New("native voter UID, role or removal state differs from admitted cohort")
	}
	return nil
}
