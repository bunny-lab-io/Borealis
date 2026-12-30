package clusterbootstrap

import (
	"bytes"
	"fmt"
	"math"
	"testing"
)

func TestInitialVoterBeforePeerConfiguration(t *testing.T) {
	p, node := joinedNodeFixture(t)
	id := K3sJoinedNodeIdentity{p.Target.Hostname, p.Target.MachineID, p.TargetBootID, p.Target.Address, p.K3sVersion}
	name := id.Hostname + "-aa112233"
	member := fmt.Sprintf(`{"ID":18446744073709551615,"name":"%s","peerURLs":["https://%s:2380"],"clientURLs":["https://%s:2379"]}`, name, id.Address, id.Address)
	raw := []byte(`{"members":[` + member + `]}`)
	n, m, err := ObserveInitialVoter(node, raw, id, name)
	if err != nil || m.ID != math.MaxUint64 || n.NodeUID == "" {
		t.Fatal(m, err)
	}
	if _, err := ParseK3sMembershipIdentity(raw, id, nil, name); err == nil {
		t.Fatal("ordinary admission accepted peerless membership")
	}
	for _, tc := range []struct{ node, raw []byte }{
		{nil, raw}, {node, nil},
		{node, bytes.Replace(raw, []byte(`"ID":`), []byte(`"isLearner":true,"ID":`), 1)},
		{node, []byte(`{"members":[` + member + "," + member + `]}`)},
		{node, bytes.Replace(raw, []byte(id.Address), []byte("10.55.4.3"), 1)},
		{bytes.Replace(node, []byte(`"True"`), []byte(`"Unknown"`), 1), raw},
		{bytes.Replace(node, []byte(id.MachineID), []byte("unrelated"), 1), raw},
	} {
		if _, _, err := ObserveInitialVoter(tc.node, tc.raw, id, name); err == nil {
			t.Fatal("ambiguous local voter accepted")
		}
	}
}
