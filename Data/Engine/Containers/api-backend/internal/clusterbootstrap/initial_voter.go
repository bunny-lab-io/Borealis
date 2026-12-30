package clusterbootstrap

// ObserveInitialVoter binds one Ready server to its local etcd name BEFORE
// peers exist. This cannot establish a fresh host, authorize service or
// replace the full-cohort admission checks after expansion starts.
func ObserveInitialVoter(nodeJSON, membershipJSON []byte, expected K3sJoinedNodeIdentity, localName string) (K3sJoinedNode, K3sEtcdMember, error) {
	node, err := parseK3sJoinedNodeIdentity(nodeJSON, expected, false)
	if err != nil || !node.Ready || !ValidK3sMemberName(localName, node.Hostname) {
		return K3sJoinedNode{}, K3sEtcdMember{}, ErrPreparationConfig
	}
	members, err := parseMembershipCount(membershipJSON, node.Address, []string{node.Address}, localName, 1, 1)
	if err != nil || !members.Voting {
		return K3sJoinedNode{}, K3sEtcdMember{}, ErrPreparationConfig
	}
	return node, members.Members[0], nil
}
