package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDirectMemberRequiresExplicitProtectedTopology(t *testing.T) {
	d := "sha256:" + strings.Repeat("1", 64)
	projection := "11111111-1111-4111-8111-111111111111"
	f := `{"Installation":"11111111-1111-4111-8111-111111111112","Database":"11111111-1111-4111-8111-111111111113","Projection":"` + projection + `","Operation":"11111111-1111-4111-8111-111111111114","Epoch":1,"Closed":false,"System":4673}`
	s, _ := json.Marshal(f)
	cluster := `{"kind":"BorealisCluster","apiVersion":"engine.borealis.io/v1alpha1","metadata":{"uid":"` + projection + `","namespace":"borealis","name":"borealis","annotations":{"borealis.io/initial-completion":"` + d + `","engine.borealis.io/initial-owner":"` + d + `","engine.borealis.io/write-closure":` + string(s) + `}},"spec":{"activeSize":1,"desiredSize":1,"accessMode":"Direct","releaseChannel":"development","baselineSHA":"` + strings.Repeat("a", 40) + `","baselineRelease":"dev-` + strings.Repeat("b", 64) + `"}}`
	node := `{"kind":"Node","apiVersion":"v1","metadata":{"name":"engine","uid":"11111111-1111-4111-8111-111111111115","resourceVersion":"24","labels":{"borealis.io/engine-node":"true"}},"status":{"conditions":[{"type":"Ready","status":"True"}],"addresses":[{"type":"InternalIP","address":"192.168.1.3"}]}}`
	observe := func(c, n string) (*directMember, error) { return observeDirectMember("engine", []byte(c), []byte(n)) }
	if got, err := observe(cluster, node); err != nil || got == nil || got.Address != "192.168.1.3" || got.Projection != projection {
		t.Fatal(got, err)
	}
	if _, err := clusterVirtualIP([]byte(cluster)); err == nil {
		t.Fatal("ordinary parser bypassed VIP")
	}
	if got, err := observe(`{"spec":{"clusterVIP":"192.168.3.248"}}`, node); err != nil || got != nil {
		t.Fatal("VIP not preserved")
	}
	for _, item := range [][2]string{{"Direct", ""}, {"development", "stable"}, {`"desiredSize":1`, `"desiredSize":3`}, {`"activeSize":1`, `"activeSize":1,"clusterVIP":"192.168.1.5"`}, {"initial-completion", "stale"}, {projection, "11111111-1111-4111-8111-111111111119"}, {"false", "true"}} {
		if got, err := observe(strings.Replace(cluster, item[0], item[1], 1), node); got != nil || err == nil {
			t.Fatal(item)
		}
	}
	for _, bad := range []string{strings.Replace(node, "engine", "other", 1), strings.Replace(node, "192.168.1.3", "127.0.0.1", 1), strings.Replace(node, "InternalIP", "Host", 1), strings.Replace(node, "True", "False", 1), strings.Replace(node, `"addresses":[`, `"addresses":[{"type":"InternalIP","address":"192.168.1.4"},`, 1)} {
		if got, err := observe(cluster, bad); got != nil || err == nil {
			t.Fatal("stale or ambiguous identity")
		}
	}
}
