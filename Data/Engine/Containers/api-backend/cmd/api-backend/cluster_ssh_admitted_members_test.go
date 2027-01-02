package main

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestClusterSSHAdmittedMembersPreserveMemberAndRejectAmbiguity(t *testing.T) {
	r := clusterSSHAdmittedMembers{Version: 1, OperationID: newClusterUUID(), ClusterID: newClusterUUID(), KubeSystemUID: newClusterUUID(),
		Controller: "original", PayloadSHA256: strings.Repeat("a", 64), Attempt: 1,
		Members: []clusterSSHAdmittedMember{
			{NodeID: newClusterUUID(), NodeUID: newClusterUUID(), NodeName: "one"},
			{NodeID: newClusterUUID(), NodeUID: newClusterUUID(), NodeName: "two"},
			{NodeID: newClusterUUID(), NodeUID: newClusterUUID(), NodeName: "three", TargetID: newClusterUUID(), MemberName: "three-0123abcd"},
		}}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	read, err := parseClusterSSHAdmittedMembers(raw)
	if err != nil || !reflect.DeepEqual(r, read) || read.Members[2].TargetID == read.Members[2].NodeID {
		t.Fatal("replacement lost durable membership, provisioning target or native identity", err)
	}
	plan := clusterMemberBootPlan{clusterSSHAdmittedMembers: read}
	if !plan.permitsHolder("original") || plan.permitsHolder("other") || plan.permitsHolder("") {
		t.Fatal("single-host replacement inherited the paired successor grant")
	}
	for name, input := range map[string]string{
		"duplicate field":           strings.Replace(string(raw), `"attempt":1`, `"attempt":2,"attempt":1`, 1),
		"case alias":                strings.Replace(string(raw), `"node_uid":`, `"NODE_UID":"alias","node_uid":`, 1),
		"duplicate durable member":  strings.Replace(string(raw), r.Members[2].NodeID, r.Members[0].NodeID, 1),
		"duplicate native identity": strings.Replace(string(raw), r.Members[1].NodeUID, r.Members[0].NodeUID, 1),
		"unknown voter":             strings.Replace(string(raw), r.Members[2].MemberName, "wrong-0123abcd", 1),
		"absent evidence":           "{}",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseClusterSSHAdmittedMembers([]byte(input)); err == nil {
				t.Fatal("accepted ambiguous or incomplete admission evidence")
			}
		})
	}
}
