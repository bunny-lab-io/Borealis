package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"
)

// Keep native observer names local; protocol owns portable binding/validation.
type bootstrapMembershipPreparedTarget = clusterbootstrap.MembershipPreparedTarget
type bootstrapMembershipNodeExpectation = clusterbootstrap.MembershipNodeExpectation
type bootstrapMembershipObservationRequest clusterbootstrap.MembershipObservationRequest
type bootstrapMembershipObservation = clusterbootstrap.MembershipObservation

func (r bootstrapMembershipObservationRequest) valid() bool {
	return clusterbootstrap.MembershipObservationRequest(r).Valid()
}
func (bootstrapMembershipObservationRequest) String() string {
	return "membership observation request [internal]"
}
func (bootstrapMembershipObservationRequest) GoString() string {
	return "membership observation request [internal]"
}

// Native read behind the fixed InspectSourceMembership action. SQL authority
// remains controller-owned; local reads independently bind selected observer host
// and runtime identity. Remote Node/namespace fields stay provided expectations,
// bracketed by the prepared-phase controller adapter using existing authority.
func (m *manager) observeBootstrapMembership(parent context.Context, request bootstrapMembershipObservationRequest, authority func(context.Context) error) (bootstrapMembershipObservation, error) {
	if m == nil || os.Geteuid() != 0 || os.Getegid() != 0 || m.nodeName != request.Network.Hostname || authority == nil {
		return bootstrapMembershipObservation{}, clusterbootstrap.MembershipFailure("membership_host_identity")
	}
	root, err := os.OpenRoot("/")
	if err != nil {
		return bootstrapMembershipObservation{}, clusterbootstrap.MembershipFailure("membership_host_identity")
	}
	defer root.Close()
	check := func(ctx context.Context) error {
		if ctx.Err() != nil || authority(ctx) != nil {
			return errBootstrapSource
		}
		hostname, err := os.Hostname()
		if err != nil || hostname != request.Network.Hostname {
			return errBootstrapSource
		}
		return verifyBootstrapMachineAndBoot("/etc/machine-id", request.Network.MachineID, request.Network.BootID)
	}
	source := func(ctx context.Context) (clusterbootstrap.SourceNetwork, error) {
		result, err := m.inspectSourceNetwork(ctx)
		value, ok := result["source_network"].(clusterbootstrap.SourceNetwork)
		if err != nil {
			return clusterbootstrap.SourceNetwork{}, err
		}
		if !ok {
			return clusterbootstrap.SourceNetwork{}, errBootstrapSource
		}
		return value, nil
	}
	return observeBootstrapMembershipAt(parent, root, request, check, source, newBootstrapJoinedNodeClient, captureBootstrapMembershipListener)
}

func observeBootstrapMembershipAt(parent context.Context, root *os.Root, request bootstrapMembershipObservationRequest,
	check func(context.Context) error, sourceRead func(context.Context) (clusterbootstrap.SourceNetwork, error), clientFor func(*tls.Config) *http.Client,
	listenerFor func(context.Context, clusterbootstrap.SourceKubelet, uint8) (*bootstrapMembershipListenerScope, error)) (observation bootstrapMembershipObservation, observationErr error) {
	stage := clusterbootstrap.MembershipFailure("membership_request")
	ctx := parent
	fail := func() (bootstrapMembershipObservation, error) {
		switch ctx.Err() {
		case context.DeadlineExceeded:
			return bootstrapMembershipObservation{}, clusterbootstrap.MembershipFailure("membership_deadline")
		case context.Canceled:
			return bootstrapMembershipObservation{}, clusterbootstrap.MembershipFailure("membership_canceled")
		}
		return bootstrapMembershipObservation{}, stage
	}
	if root == nil || check == nil || sourceRead == nil || clientFor == nil || listenerFor == nil || !request.valid() || parent.Err() != nil {
		return fail()
	}
	request.Nodes = slices.Clone(request.Nodes)
	request.Prepared = slices.Clone(request.Prepared)
	request.OriginalSourceNodeUIDs = slices.Clone(request.OriginalSourceNodeUIDs)
	if request.Observer != nil {
		observer := *request.Observer
		request.Observer = &observer
	}
	for i := range request.Prepared {
		request.Prepared[i].Expected.PeerAddresses = slices.Clone(request.Prepared[i].Expected.PeerAddresses)
	}
	requestSHA256 := clusterbootstrap.MembershipObservationRequest(request).SHA256()
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	prove := func() bool {
		stage = "membership_host_identity"
		if check(ctx) != nil {
			return false
		}
		network, err := sourceRead(ctx)
		if err != nil {
			stage = "membership_network_read"
			if failure := sourceCSIFailure(err); failure != "" {
				stage = failure
			}
			return false
		}
		if network != request.Network {
			stage = "membership_network_changed"
			return false
		}
		return check(ctx) == nil
	}
	quorum := request.RequiredListenerProofVersion == clusterbootstrap.MembershipQuorumProofVersion
	dual := quorum || request.RequiredListenerProofVersion == clusterbootstrap.MembershipLocalEtcdProofVersion
	if !dual && !prove() {
		return fail()
	}
	wantProof := clusterbootstrap.MembershipListenerProofVersion
	if dual {
		wantProof = clusterbootstrap.MembershipLocalEtcdProofVersion
	}
	if quorum {
		wantProof = clusterbootstrap.MembershipQuorumProofVersion
	}
	stage = "membership_listener"
	listener, listenerErr := listenerFor(ctx, request.Network.Kubelet, wantProof)
	if listener != nil && listener.close != nil {
		defer func() {
			// A rejected native listener also reports failure from close.
			// Preserve that first rejection after joining cleanup.
			closeErr := listener.close()
			if ctx.Err() != nil || closeErr != nil && observationErr != clusterbootstrap.MembershipFailure("membership_listener") {
				stage = "membership_cleanup"
				observation, observationErr = fail()
				return
			}
			// Publish capability only after native custody closes successfully.
			// Neither the request nor the action-image client supplies this proof.
			if observationErr == nil && request.RequireListenerProof {
				observation.ListenerProofVersion = listener.proofVersion
			}
		}()
	}
	if listenerErr != nil || listener == nil || listener.check == nil || listener.close == nil || listener.proofVersion != wantProof || listener.check(ctx) != nil {
		return fail()
	}
	checkListener := func(ctx context.Context) error {
		err := listener.check(ctx)
		if err != nil {
			stage = "membership_listener"
		}
		return err
	}
	// The new route claim requires actual Control projection while both native
	// listeners are retained. Reuse the initial source read, not an extra round.
	if dual && (!prove() || checkListener(ctx) != nil) {
		return fail()
	}
	var result bootstrapMembershipObservation
	stage = "membership_file_custody"
	err := withBootstrapK3sObservationFilesForProof(ctx, root, request.Network.Hostname, true, quorum, check, func(files []bootstrapHostFile, refresh func(context.Context) error, localName string) error {
		checkFiles := func(ctx context.Context) error {
			err := refresh(ctx)
			if err != nil {
				stage = "membership_file_custody"
			}
			return err
		}
		stage = "membership_client_certificate"
		pair, err := tls.X509KeyPair(files[1].data, files[2].data)
		if err != nil || len(pair.Certificate) == 0 {
			return errBootstrapSource
		}
		leaf, err := x509.ParseCertificate(pair.Certificate[0])
		if err != nil || leaf.Subject.CommonName != "system:node:"+request.Network.Hostname || len(leaf.Subject.Organization) != 1 || leaf.Subject.Organization[0] != "system:nodes" {
			return errBootstrapSource
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(files[0].data) {
			return errBootstrapSource
		}
		config := &tls.Config{RootCAs: roots, Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
		defer func() { pair.PrivateKey = nil; config.Certificates = nil; config.RootCAs = nil }()
		client := clientFor(config)
		if client == nil {
			return errBootstrapSource
		}
		defer client.CloseIdleConnections()
		get := func(path string) ([]byte, error) {
			if path != "/version" && path != "/db/info" && path != "/api/v1/nodes/"+request.Network.Hostname || ctx.Err() != nil || checkFiles(ctx) != nil || checkListener(ctx) != nil {
				return nil, errBootstrapSource
			}
			raw, err := sourceNetworkHTTPGet(ctx, client, "https://127.0.0.1:6443", path)
			if err != nil || checkListener(ctx) != nil || checkFiles(ctx) != nil {
				clear(raw)
				return nil, errBootstrapSource
			}
			return raw, nil
		}
		version := func() error {
			stage = "membership_version_read"
			raw, err := get("/version")
			defer clear(raw)
			if err != nil {
				return errBootstrapSource
			}
			stage = "membership_version_changed"
			return clusterbootstrap.ValidateSourceVersion(raw, request.Network.K3sVersion)
		}
		readMembership := func() (clusterbootstrap.K3sMembership, error) {
			stage = "membership_member_list_read"
			raw, err := get("/db/info")
			defer clear(raw)
			if err != nil {
				return clusterbootstrap.K3sMembership{}, errBootstrapSource
			}
			stage = "membership_member_list_changed"
			local := clusterbootstrap.K3sJoinedNodeIdentity{Hostname: request.Network.Hostname, MachineID: request.Network.MachineID, BootID: request.Network.BootID, K3sVersion: request.Network.K3sVersion}
			for _, node := range request.Nodes {
				if node.Node.NodeUID == clusterbootstrap.MembershipObservationRequest(request).ObserverUID() {
					local.Address = node.Node.Address
				}
			}
			var value clusterbootstrap.K3sMembership
			if request.RecoveringPair {
				// The exact count, voting state and every name/address pair
				// are checked below against the controller's Node observation.
				value, err = clusterbootstrap.ParseK3sMembershipIdentity(raw, local, request.BeforeAdmission.PeerAddresses, localName)
			} else if request.BeforeAdmission != nil {
				value, err = clusterbootstrap.ParseSingleSourceMembership(raw, clusterbootstrap.MembershipObservationRequest(request), localName)
			} else {
				value, err = clusterbootstrap.ParseK3sMembershipIdentity(raw, local, request.Prepared[0].Expected.PeerAddresses, localName)
			}
			if err != nil || len(value.Members) != len(request.Nodes) || !value.Voting {
				return clusterbootstrap.K3sMembership{}, errBootstrapSource
			}
			for _, member := range value.Members {
				if member.Learner {
					return clusterbootstrap.K3sMembership{}, errBootstrapSource
				}
				matched := false
				for _, expected := range request.Nodes {
					matched = matched || member.Address == expected.Node.Address && member.Name == expected.MemberName
				}
				if !matched {
					return clusterbootstrap.K3sMembership{}, errBootstrapSource
				}
				for _, target := range request.Prepared {
					if member.Address == target.Receipt.Node.Address && (member.ID != target.Receipt.MemberID || member.Name != target.Receipt.MemberName) {
						return clusterbootstrap.K3sMembership{}, errBootstrapSource
					}
				}
			}
			return value, nil
		}
		localNode := func(membership clusterbootstrap.K3sMembership) (clusterbootstrap.K3sJoinedNode, error) {
			stage = "membership_node_read"
			raw, err := get("/api/v1/nodes/" + request.Network.Hostname)
			defer clear(raw)
			if err != nil {
				return clusterbootstrap.K3sJoinedNode{}, errBootstrapSource
			}
			stage = "membership_node_changed"
			return observeBootstrapMembershipLocalNode(raw, request, membership, localName)
		}
		if version() != nil {
			return errBootstrapSource
		}
		before, err := readMembership()
		if err != nil {
			return errBootstrapSource
		}
		var firstQuorum bootstrapMembershipQuorumRead
		quorumRead := func(id uint64) (bootstrapMembershipQuorumRead, error) {
			stage = "membership_quorum_read"
			value, err := readBootstrapMembershipQuorum(ctx, files[4:], id, checkFiles, checkListener, clientFor)
			if failure, ok := err.(clusterbootstrap.MembershipFailure); ok {
				stage = failure
			}
			return value, err
		}
		if quorum {
			firstQuorum, err = quorumRead(before.LocalID)
			if err != nil {
				return errBootstrapSource
			}
		}
		first, err := localNode(before)
		if err != nil {
			return errBootstrapSource
		}
		second, err := localNode(before)
		if err != nil || first != second {
			return errBootstrapSource
		}
		after, err := readMembership()
		if err != nil || !reflect.DeepEqual(before, after) || version() != nil {
			return errBootstrapSource
		}
		var proof *clusterbootstrap.MembershipQuorumRead
		if quorum {
			last, err := quorumRead(after.LocalID)
			if err != nil {
				return err
			}
			stage = "membership_quorum_changed"
			if last.identity != firstQuorum.identity || last.revision < firstQuorum.revision || last.term < firstQuorum.term {
				return errBootstrapSource
			}
			proof = &last.identity
		}
		// The listener and certificate checks bracket each loopback request.
		// Compare the full source identity once after the last authenticated read
		// while those same descriptors are still held.
		if !prove() || quorum && checkListener(ctx) != nil {
			return errBootstrapSource
		}
		stage = "membership_file_custody" // final file refresh after the callback
		result = bootstrapMembershipObservation{Source: request.Source, LocalNode: second, Membership: after, RequestSHA256: requestSHA256, Observer: request.Observer, Quorum: proof}
		return nil
	})
	if err != nil || ctx.Err() != nil || checkListener(ctx) != nil {
		return fail()
	}
	return result, nil
}

func bootstrapMembershipObject(raw []byte, names ...string) (map[string]json.RawMessage, bool) {
	object, err := clusterbootstrap.ParseK3sObservationObject(raw)
	if err != nil {
		return nil, false
	}
	for key := range object {
		for _, name := range names {
			if key != name && strings.EqualFold(key, name) {
				return nil, false
			}
		}
	}
	return object, true
}
func bootstrapMembershipText(object map[string]json.RawMessage, key string) string {
	var text string
	raw := object[key]
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &text) != nil {
		return ""
	}
	return text
}
func bootstrapMembershipMetadata(object map[string]json.RawMessage, kind string) (map[string]json.RawMessage, bool) {
	if bootstrapMembershipText(object, "apiVersion") != "v1" || bootstrapMembershipText(object, "kind") != kind {
		return nil, false
	}
	m, ok := bootstrapMembershipObject(object["metadata"], "name", "uid", "namespace", "deletionTimestamp", "resourceVersion", "annotations", "labels")
	revision := bootstrapMembershipText(m, "resourceVersion")
	if !ok || !nodePattern.MatchString(bootstrapMembershipText(m, "name")) || !clusterUUIDPattern.MatchString(bootstrapMembershipText(m, "uid")) || bootstrapMembershipText(m, "uid") == "00000000-0000-0000-0000-000000000000" || len(revision) < 1 || len(revision) > 128 {
		return nil, false
	}
	if scope, present := m["namespace"]; present && string(scope) != `""` {
		return nil, false
	}
	if deletion, present := m["deletionTimestamp"]; present && string(deletion) != "null" {
		return nil, false
	}
	for _, c := range revision {
		if c < 33 || c > 126 {
			return nil, false
		}
	}
	return m, true
}
func observeBootstrapMembershipLocalNode(raw []byte, r bootstrapMembershipObservationRequest, membership clusterbootstrap.K3sMembership, localName string) (clusterbootstrap.K3sJoinedNode, error) {
	fail := func() (clusterbootstrap.K3sJoinedNode, error) {
		return clusterbootstrap.K3sJoinedNode{}, errBootstrapSource
	}
	object, ok := bootstrapMembershipObject(raw, "apiVersion", "kind", "metadata", "status")
	if !ok {
		return fail()
	}
	m, ok := bootstrapMembershipMetadata(object, "Node")
	if !ok {
		return fail()
	}
	uid, name := bootstrapMembershipText(m, "uid"), bootstrapMembershipText(m, "name")
	var want clusterbootstrap.K3sJoinedNode
	for _, node := range r.Nodes {
		if node.Node.NodeUID == uid && uid == clusterbootstrap.MembershipObservationRequest(r).ObserverUID() && node.MemberName == localName {
			want = node.Node
		}
	}
	if want.Hostname != name || want.NodeUID == "" {
		return fail()
	}
	annotations, ok := bootstrapMembershipObject(m["annotations"], "etcd.k3s.cattle.io/node-name", "etcd.k3s.cattle.io/removed-node-name")
	if !ok {
		return fail()
	}
	memberName := bootstrapMembershipText(annotations, "etcd.k3s.cattle.io/node-name")
	if !clusterbootstrap.ValidK3sMemberName(memberName, name) {
		return fail()
	}
	if value, exists := annotations["etcd.k3s.cattle.io/removed-node-name"]; exists && string(value) != `""` {
		return fail()
	}
	var member clusterbootstrap.K3sEtcdMember
	for _, value := range membership.Members {
		if value.Address == want.Address {
			member = value
		}
	}
	if member.ID == 0 || member.Name != memberName || memberName != localName {
		return fail()
	}
	preparedObserver := false
	if r.Observer != nil && !slices.Contains(r.OriginalSourceNodeUIDs, uid) {
		for _, target := range r.Prepared {
			if target.Receipt.Node.NodeUID == uid {
				// A settled target retains its exact drained/ineligible phase.
				// Original sources below still require active application state.
				observed, err := clusterbootstrap.ParseK3sJoinedNode(raw, target.Expected)
				if r.PreparedAdmission {
					observed, err = clusterbootstrap.ParsePreparedAdmissionNode(raw, clusterbootstrap.PreparedAdmissionRequest{Version: 1, Action: "InspectHealth", Expected: target.Expected, Receipt: target.Receipt})
				}
				if err != nil || observed != target.Receipt.Node || observed != want || member.ID != target.Receipt.MemberID {
					return fail()
				}
				preparedObserver = true
			}
		}
		if !preparedObserver {
			return fail()
		}
	}
	labels, ok := bootstrapMembershipObject(m["labels"])
	if !ok || bootstrapMembershipText(labels, "borealis.io/engine-node") != "true" {
		return fail()
	}
	if !preparedObserver && bootstrapMembershipText(labels, "borealis.io/application-state") != "active" {
		return fail()
	}
	status, ok := bootstrapMembershipObject(object["status"], "nodeInfo", "addresses", "conditions")
	if !ok {
		return fail()
	}
	info, ok := bootstrapMembershipObject(status["nodeInfo"], "machineID", "bootID", "kubeletVersion", "architecture", "operatingSystem")
	if !ok || bootstrapMembershipText(info, "machineID") != want.MachineID || bootstrapMembershipText(info, "bootID") != want.BootID || bootstrapMembershipText(info, "kubeletVersion") != want.K3sVersion || bootstrapMembershipText(info, "architecture") != "amd64" || bootstrapMembershipText(info, "operatingSystem") != "linux" {
		return fail()
	}
	var addresses, conditions []json.RawMessage
	if json.Unmarshal(status["addresses"], &addresses) != nil || json.Unmarshal(status["conditions"], &conditions) != nil {
		return fail()
	}
	internal, ready := 0, 0
	conditionNames := map[string]bool{}
	for _, raw := range addresses {
		value, ok := bootstrapMembershipObject(raw, "type", "address")
		if !ok || bootstrapMembershipText(value, "type") == "" || bootstrapMembershipText(value, "address") == "" {
			return fail()
		}
		if bootstrapMembershipText(value, "type") == "InternalIP" {
			internal++
			if bootstrapMembershipText(value, "address") != want.Address {
				return fail()
			}
		}
	}
	for _, raw := range conditions {
		value, ok := bootstrapMembershipObject(raw, "type", "status")
		kind, state := bootstrapMembershipText(value, "type"), bootstrapMembershipText(value, "status")
		if !ok || kind == "" || conditionNames[kind] || state != "True" && state != "False" && state != "Unknown" {
			return fail()
		}
		conditionNames[kind] = true
		if kind == "Ready" {
			ready++
			if state != "True" {
				return fail()
			}
		}
	}
	if internal != 1 || ready != 1 {
		return fail()
	}
	return want, nil
}
