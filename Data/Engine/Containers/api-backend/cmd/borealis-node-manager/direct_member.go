package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"regexp"
	"strings"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Only the non-default manager may select the existing, explicitly direct
// installation. This is an observation, not permission to start an update.
type directMember struct{ Installation, Projection, NodeUID, Address string }

var bindingDigest = regexp.MustCompile("^sha256:[a-f0-9]{64}$")
var errDirectMember = errors.New("direct Engine placement unverified")

func observeDirectMember(name string, raw, node []byte) (*directMember, error) {
	obj, ok := bootstrapMembershipObject(raw, "apiVersion", "kind", "metadata", "spec")
	spec, sok := bootstrapMembershipObject(obj["spec"], "clusterVIP", "accessMode", "activeSize", "desiredSize", "releaseChannel", "baselineSHA", "baselineRelease")
	if !ok || !sok {
		return nil, errDirectMember
	}
	if spec["clusterVIP"] != nil {
		if _, err := clusterVirtualIP(raw); err != nil || spec["accessMode"] != nil {
			return nil, errDirectMember
		}
		return nil, nil
	}
	text := bootstrapMembershipText
	meta, mok := bootstrapMembershipObject(obj["metadata"], "uid", "name", "namespace", "annotations", "deletionTimestamp")
	annotations, aok := bootstrapMembershipObject(meta["annotations"])
	if !mok || !aok || text(obj, "apiVersion") != "engine.borealis.io/v1alpha1" || text(obj, "kind") != "BorealisCluster" ||
		text(meta, "name") != "borealis" || text(meta, "namespace") != "borealis" || meta["deletionTimestamp"] != nil ||
		!bindingDigest.MatchString(text(annotations, "engine.borealis.io/initial-owner")) || !bindingDigest.MatchString(text(annotations, "borealis.io/initial-completion")) ||
		text(spec, "accessMode") != "Direct" || text(spec, "releaseChannel") != "development" || string(spec["activeSize"]) != "1" || string(spec["desiredSize"]) != "1" ||
		!shaPattern.MatchString(text(spec, "baselineSHA")) || !snapshotReleasePattern.MatchString(text(spec, "baselineRelease")) {
		return nil, errDirectMember
	}
	fence, ok := bootstrapMembershipObject([]byte(text(annotations, "engine.borealis.io/write-closure")), "Projection", "Installation", "Database", "Operation", "System", "Epoch", "Closed")
	var system uint64
	if !ok || text(fence, "Projection") != text(meta, "uid") || string(fence["Epoch"]) != "1" || string(fence["Closed"]) != "false" || json.Unmarshal(fence["System"], &system) != nil || system == 0 {
		return nil, errDirectMember
	}
	n, nok := bootstrapMembershipObject(node, "apiVersion", "kind", "metadata", "status")
	nm, ok := bootstrapMembershipMetadata(n, "Node")
	if !nok || !ok || text(nm, "name") != name || !nodeReady(node) || !nodeLabelTrue(node, "borealis.io/engine-node") {
		return nil, errDirectMember
	}
	d := directMember{Installation: text(fence, "Installation"), Projection: text(meta, "uid"), NodeUID: text(nm, "uid")}
	seen := map[string]bool{}
	for _, id := range []string{d.Installation, d.Projection, d.NodeUID, text(fence, "Operation"), text(fence, "Database")} {
		if !clusterUUIDPattern.MatchString(id) || seen[id] {
			return nil, errDirectMember
		}
		seen[id] = true
	}
	status, ok := bootstrapMembershipObject(n["status"], "addresses")
	var ips []struct{ Type, Address string }
	if !ok || json.Unmarshal(status["addresses"], &ips) != nil {
		return nil, errDirectMember
	}
	for _, a := range ips {
		if a.Type != "InternalIP" {
			continue
		}
		ip := net.ParseIP(a.Address)
		if d.Address != "" || ip.To4() == nil || !ip.IsPrivate() || ip.String() != a.Address {
			return nil, errDirectMember
		}
		d.Address = a.Address
	}
	if d.Address == "" {
		return nil, errDirectMember
	}
	return &d, nil
}

func (m *manager) directSelector(ctx context.Context) (string, error) {
	if !clusterbootstrap.PrivateInitialization || !nodePattern.MatchString(m.nodeName) {
		return "", errDirectMember
	}
	raw, err := run(ctx, "", "k3s", "kubectl", "-n", "borealis", "get", "borealiscluster.engine.borealis.io/borealis", "-o", "json")
	if err != nil {
		return "", errDirectMember
	}
	node, err := run(ctx, "", "k3s", "kubectl", "get", "node", m.nodeName, "-o", "json")
	if err != nil {
		return "", errDirectMember
	}
	d, err := observeDirectMember(m.nodeName, []byte(raw), []byte(node))
	if d == nil {
		return "", err
	}
	link, e := sourceManagementLink(ctx, d.Address)
	if e != nil || !link.MatchesAddress(d.Address) {
		return "", errDirectMember
	}
	return "BOREALIS_C2_DIRECT_MEMBER=" + strings.Join([]string{d.Installation, d.Projection, d.NodeUID, d.Address}, ","), nil
}
