package clusterbootstrap

import (
	"borealis/api-backend/internal/engineidentity"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
)

func protocolMembershipReceiptFixture(e PreparationExpected, source engineidentity.Binding, uid string, id uint64) PrejoinPreparationReceipt {
	digest := func(value any) string {
		raw, _ := json.Marshal(value)
		sum := sha256.Sum256(raw)
		return hex.EncodeToString(sum[:])
	}
	hash := func(value string) string { sum := sha256.Sum256([]byte(value)); return hex.EncodeToString(sum[:]) }
	r := PrejoinPreparationReceipt{Version: 1, ExpectedSHA256: digest(e), Source: source,
		Node: K3sJoinedNode{NodeUID: uid, Hostname: e.Target.Hostname, MachineID: e.Target.MachineID, BootID: e.TargetBootID, Address: e.Target.Address, K3sVersion: e.K3sVersion, Ready: true}, MemberID: id, MemberName: e.Target.Hostname + "-12345678", ImageTargetsSHA256: strings.Repeat("e", 64)}
	for i, name := range []string{"stage_source", "prepare_runtime_identity", "prepare_identity_root", "install_identity", "prepare_host", "stage_images", "install_k3s", "configure_k3s", "start_k3s", "verify_images", "activate_identity"} {
		r.Steps[i] = PreparationStepReceipt{Step: name, InputSHA256: strings.Repeat("a", 64), ResultSHA256: strings.Repeat("a", 64)}
	}
	r.Steps[8].InputSHA256 = hash("prepared-k3s-start-v1\x00" + r.Steps[7].ResultSHA256)
	r.Steps[8].ResultSHA256 = digest(struct {
		Domain, Input string
		Node          K3sJoinedNode
		MemberID      uint64
		MemberName    string
	}{"prepared-k3s-started-v1", r.Steps[8].InputSHA256, r.Node, r.MemberID, r.MemberName})
	r.Steps[9].InputSHA256 = hash("prepared-image-verification-v1\x00" + r.Steps[8].InputSHA256 + "\x00" + r.Steps[8].ResultSHA256 + "\x00" + r.ImageTargetsSHA256)
	r.Steps[9].ResultSHA256 = digest(struct{ Domain, Input, Startup, Targets string }{"prepared-image-verification-receipt-v1", r.Steps[9].InputSHA256, r.Steps[8].ResultSHA256, r.ImageTargetsSHA256})
	r.Steps[10].InputSHA256 = hash("prejoin-identity-activation-v1\x00" + r.Steps[9].InputSHA256 + "\x00" + r.Steps[9].ResultSHA256)
	r.Steps[10].ResultSHA256 = r.Steps[10].InputSHA256
	return r
}

func membershipProtocolFixture(t *testing.T, longest bool) (MembershipObservationRequest, MembershipObservation) {
	t.Helper()
	e, _ := preparationFixture()
	source := engineidentity.Binding{ClusterID: e.Target.ClusterID, SourceID: "77777777-7777-4777-8777-777777777777", SourceUID: "88888888-8888-4888-8888-888888888888"}
	_, n := sourceNetworkFixture(t)
	n.NodeUID = source.SourceUID
	n.PodCIDR, n.ServiceCIDR = e.PodCIDR, e.ServiceCIDR
	n.ManagementLink.Address = "192.168.3.250/24"
	if longest {
		n.Hostname = strings.Repeat("s", 63)
		e.Target.Hostname = strings.Repeat("t", 63)
	}
	receipt := protocolMembershipReceiptFixture(e, source, "99999999-9999-4999-8999-999999999999", math.MaxUint64)
	local := K3sJoinedNode{n.NodeUID, n.Hostname, n.MachineID, n.BootID, "192.168.3.250", n.K3sVersion, true}
	other := K3sJoinedNode{"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "engine-03", strings.Repeat("c", 32), "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "192.168.3.252", n.K3sVersion, true}
	if longest {
		other.Hostname = strings.Repeat("r", 63)
	}
	r := MembershipObservationRequest{Source: source, Network: n, KubeSystemUID: e.KubeSystemUID, Nodes: []MembershipNodeExpectation{{local, n.Hostname + "-12345678"}, {receipt.Node, receipt.MemberName}, {other, other.Hostname + "-12345678"}}, Prepared: []MembershipPreparedTarget{{e, receipt}}}
	o := MembershipObservation{Source: source, LocalNode: local, RequestSHA256: r.SHA256(), Membership: K3sMembership{LocalID: math.MaxUint64 - 1, Voting: true, Members: []K3sEtcdMember{{math.MaxUint64 - 1, r.Nodes[0].MemberName, local.Address, false}, {math.MaxUint64, receipt.MemberName, receipt.Node.Address, false}, {9007199254740993, r.Nodes[2].MemberName, other.Address, false}}}}
	if !r.Valid() || !o.Valid(r) {
		t.Fatal("invalid fixture")
	}
	return r, o
}
func TestMembershipObservationProtocolPrecisionBoundsAndBinding(t *testing.T) {
	for _, longest := range []bool{false, true} {
		r, o := membershipProtocolFixture(t, longest)
		encoded, err := EncodeMembershipObservationRequest(r)
		decoded, err2 := DecodeMembershipObservationRequest(encoded)
		if err != nil || err2 != nil || !reflect.DeepEqual(r, decoded) {
			t.Fatal("request identity", err, err2)
		}
		action, _ := json.Marshal(map[string]any{"verb": "InspectSourceMembership", "params": map[string]any{"payload": encoded}})
		var generic map[string]any
		if json.Unmarshal(action, &generic) != nil {
			t.Fatal("generic request")
		}
		wire, _ := json.Marshal(generic)
		parsed, err := ParseMembershipActionRequest(wire)
		if err != nil || parsed.Prepared[0].Receipt.MemberID != math.MaxUint64 || len(wire) > 64<<10 {
			t.Fatal("generic request rounded ID", err)
		}
		result, err := EncodeMembershipObservationResult(o, r)
		if err != nil {
			t.Fatal(err)
		}
		response, _ := json.Marshal(map[string]any{"ok": true, "verb": "InspectSourceMembership", "result": map[string]any{"membership_observation": result}})
		generic = nil
		if json.Unmarshal(response, &generic) != nil {
			t.Fatal("generic result")
		}
		response, _ = json.Marshal(generic)
		nonce, job, pod := r.Source.ClusterID, r.Source.SourceID, r.Source.SourceUID
		receipt, err := NewMembershipObservationReceipt(response, r, nonce, job, pod)
		got, err2 := ParseMembershipObservationReceipt(receipt, r, nonce, job, pod)
		if err != nil || err2 != nil || !reflect.DeepEqual(o, got) || len(receipt) > SourceNetworkReceiptLimit {
			t.Fatal("receipt identity/size", err, err2, len(receipt))
		}
		t.Logf("longest=%v request=%d response=%d receipt=%d", longest, len(wire), len(response), len(receipt))
		for _, ids := range [][3]string{{pod, job, pod}, {nonce, pod, pod}, {nonce, job, job}} {
			if _, err := ParseMembershipObservationReceipt(receipt, r, ids[0], ids[1], ids[2]); err == nil {
				t.Fatal("receipt replay accepted")
			}
		}
		changed := r
		changed.KubeSystemUID = job
		if _, err := ParseMembershipObservationReceipt(receipt, changed, nonce, job, pod); err == nil {
			t.Fatal("changed expectation accepted")
		}
	}
}

func TestMembershipObservationListenerProofLegacyBytes(t *testing.T) {
	// Hashes captured from d0cdda2 before capability fields were introduced.
	for _, fixture := range []struct{ mode, request, result, receipt, digest string }{
		{"source", "b33ae7e26d52596e0454d15ec24c8b9ee681a426a7f4a9a5392257ea27455db1", "244b1b3a0ece372ad96d15572770081bf4a95dbe48a3d6e81bff497bc9117f99", "8245fda954ef51a5d64385a5e3a3349a7a51748f62748340f1f2b472fb881574", "835fb8c75b5c1162890e7af336bf42f9e7b07de3a175bc6b25f50a58ed52130e"},
		{"observer", "4482b90811d17365f13c17f452e78a7d26e9bb388c2f7b3969463290f177a80f", "d4068efc086847d19271f2baf0f227aabeeb3b1124e194c3a0d14e0763ea9f7c", "d624270e1931071c28c1a40ca46f904b8b9bbc05f3d70a3e614fcd30f5384449", "5ffa91cef0c6ed55cc5d5905d53cf9072c8d639d87917bcf1945b198f511d28b"},
	} {
		t.Run(fixture.mode, func(t *testing.T) {
			r, o := membershipProtocolFixture(t, false)
			if fixture.mode == "observer" {
				r, o = membershipObserverProtocolFixture(t, true, 1)
			}
			request, err := EncodeMembershipObservationRequest(r)
			result, resultErr := EncodeMembershipObservationResult(o, r)
			raw, _ := json.Marshal(map[string]any{"ok": true, "verb": "InspectSourceMembership", "result": map[string]any{"membership_observation": result}})
			receipt, receiptErr := NewMembershipObservationReceipt(raw, r, r.Source.ClusterID, r.Source.SourceID, r.Source.SourceUID)
			hash := func(b []byte) string { value := sha256.Sum256(b); return hex.EncodeToString(value[:]) }
			if err != nil || resultErr != nil || receiptErr != nil || hash([]byte(request)) != fixture.request || hash([]byte(result)) != fixture.result || hash(receipt) != fixture.receipt || r.SHA256() != fixture.digest {
				t.Fatal("legacy bytes or digest changed", err, resultErr, receiptErr)
			}
		})
	}
}

func TestMembershipObservationListenerProofContract(t *testing.T) {
	for _, mode := range []string{"source", "pair source", "pair first", "pair second", "replacement source", "replacement target", "replacement other source"} {
		t.Run(mode, func(t *testing.T) {
			r, o := membershipProtocolFixture(t, true)
			if mode != "source" {
				index := 0
				if strings.Contains(mode, "first") || strings.Contains(mode, "target") {
					index = 1
				}
				if strings.Contains(mode, "second") || strings.Contains(mode, "other") {
					index = 2
				}
				r, o = membershipObserverProtocolFixture(t, strings.HasPrefix(mode, "pair"), index)
			}
			legacy, old := r, o
			r.RequireListenerProof = true
			o.RequestSHA256, o.ListenerProofVersion = r.SHA256(), MembershipListenerProofVersion
			if old.Valid(r) || o.Valid(legacy) || r.SHA256() == legacy.SHA256() {
				t.Fatal("capability crossed legacy binding")
			}
			encoded, err := EncodeMembershipObservationRequest(r)
			decoded, err2 := DecodeMembershipObservationRequest(encoded)
			if err != nil || err2 != nil || !reflect.DeepEqual(r, decoded) {
				t.Fatal("capability request lost identity", err, err2)
			}
			requestRaw, _ := base64.RawStdEncoding.DecodeString(encoded)
			for _, field := range []string{`"requirelistenerproof":true`, `"RequireListenerProof":false`, `"RequireListenerProof":null`, `"RequireListenerProof":1`, `"RequireListenerProof":"true"`, `"RequireListenerProof":true,"RequireListenerProof":true`} {
				bad := bytes.Replace(requestRaw, []byte(`"RequireListenerProof":true`), []byte(field), 1)
				if bytes.Equal(bad, requestRaw) {
					t.Fatal("request mutation absent")
				}
				if _, err := DecodeMembershipObservationRequest(base64.RawStdEncoding.EncodeToString(bad)); err == nil {
					t.Fatal("noncanonical capability request accepted", field)
				}
			}
			result, err := EncodeMembershipObservationResult(o, r)
			if err != nil {
				t.Fatal(err)
			}
			wrap := func(encoded string) []byte {
				raw, _ := json.Marshal(map[string]any{"ok": true, "verb": "InspectSourceMembership", "result": map[string]any{"membership_observation": encoded}})
				return raw
			}
			nonce, job, pod := r.Source.ClusterID, r.Source.SourceID, r.Source.SourceUID
			receipt, err := NewMembershipObservationReceipt(wrap(result), r, nonce, job, pod)
			got, err2 := ParseMembershipObservationReceipt(receipt, r, nonce, job, pod)
			if err != nil || err2 != nil || !reflect.DeepEqual(got, o) || len(receipt) > SourceNetworkReceiptLimit || !bytes.Contains(receipt, []byte(`"version":2`)) {
				t.Fatal("capability receipt or bounds", err, err2, len(receipt))
			}
			if _, err := ParseMembershipObservationReceipt(bytes.Replace(receipt, []byte(`"version":2`), []byte(`"version":1`), 1), r, nonce, job, pod); err == nil {
				t.Fatal("legacy receipt version promoted")
			}
			resultRaw, _ := base64.RawStdEncoding.DecodeString(result)
			for _, field := range []string{`"listenerproofversion":1`, `"ListenerProofVersion":0`, `"ListenerProofVersion":2`, `"ListenerProofVersion":256`, `"ListenerProofVersion":-1`, `"ListenerProofVersion":1.0`, `"ListenerProofVersion":null`, `"ListenerProofVersion":"1"`, `"ListenerProofVersion":true`, `"ListenerProofVersion":1,"ListenerProofVersion":1`} {
				bad := bytes.Replace(resultRaw, []byte(`"ListenerProofVersion":1`), []byte(field), 1)
				if bytes.Equal(bad, resultRaw) {
					t.Fatal("result mutation absent")
				}
				if _, err := NewMembershipObservationReceipt(wrap(base64.RawStdEncoding.EncodeToString(bad)), r, nonce, job, pod); err == nil {
					t.Fatal("unproven native capability accepted", field)
				}
			}
			// An older producer can echo all current caller input without having
			// performed listener checks. Digest agreement cannot supply proof.
			old.RequestSHA256 = r.SHA256()
			oldRaw, _ := json.Marshal(old)
			if _, err := NewMembershipObservationReceipt(wrap(base64.RawStdEncoding.EncodeToString(oldRaw)), r, nonce, job, pod); err == nil {
				t.Fatal("old native producer gained proof from current request")
			}
			t.Logf("request=%d result=%d receipt=%d", len(encoded), len(result), len(receipt))
		})
	}
}
func TestMembershipObservationProtocolRejectsMalformed(t *testing.T) {
	r, o := membershipProtocolFixture(t, false)
	encoded, _ := EncodeMembershipObservationRequest(r)
	raw, _ := base64.RawStdEncoding.DecodeString(encoded)
	for _, bad := range [][]byte{append(bytes.Clone(raw), ' '), bytes.Replace(raw, []byte(`"Source":`), []byte(`"source":`), 1), bytes.Replace(raw, []byte(`"MemberName":`), []byte(`"MemberName":"bad","MemberName":`), 1), bytes.Replace(raw, []byte("18446744073709551615"), []byte("18446744073709551616"), 1), bytes.Replace(raw, []byte("18446744073709551615"), []byte("1.5"), 1), append(bytes.Clone(raw), []byte(`{}`)...)} {
		if bytes.Equal(raw, bad) {
			t.Fatal("mutation missing")
		}
		if _, err := DecodeMembershipObservationRequest(base64.RawStdEncoding.EncodeToString(bad)); err == nil {
			t.Fatal("malformed accepted")
		}
	}
	for _, bad := range []string{encoded + "=", strings.Repeat("A", MembershipObservationRequestLimit+1), ""} {
		if _, err := DecodeMembershipObservationRequest(bad); err == nil {
			t.Fatal("encoded bounds")
		}
	}
	result, _ := EncodeMembershipObservationResult(o, r)
	response, _ := json.Marshal(map[string]any{"ok": true, "verb": "InspectSourceMembership", "result": map[string]any{"membership_observation": result}})
	nonce, job, pod := r.Source.ClusterID, r.Source.SourceID, r.Source.SourceUID
	receipt, _ := NewMembershipObservationReceipt(response, r, nonce, job, pod)
	for _, bad := range [][]byte{append(bytes.Clone(receipt), ' '), bytes.Replace(receipt, []byte(`"version":1`), []byte(`"version":1,"extra":0`), 1), bytes.Replace(receipt, []byte(`"learner":false`), []byte(`"learner":true`), 1), bytes.Replace(receipt, []byte(`"LocalNode":`), []byte(`"localnode":`), 1), bytes.Replace(receipt, []byte("18446744073709551615"), []byte("18446744073709551614"), 1)} {
		if bytes.Equal(receipt, bad) {
			t.Fatal("mutation missing")
		}
		if _, err := ParseMembershipObservationReceipt(bad, r, nonce, job, pod); err == nil {
			t.Fatal("malformed receipt accepted")
		}
	}
}

func membershipObserverProtocolFixture(t *testing.T, pair bool, index int) (MembershipObservationRequest, MembershipObservation) {
	t.Helper()
	r, o := membershipProtocolFixture(t, true)
	if pair {
		e := r.Prepared[0].Expected
		node := r.Nodes[2].Node
		e.Target.TargetID = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
		e.Target.Hostname, e.Target.Address, e.Target.MachineID, e.TargetBootID = node.Hostname, node.Address, node.MachineID, node.BootID
		receipt := protocolMembershipReceiptFixture(e, r.Source, node.NodeUID, o.Membership.Members[2].ID)
		r.Prepared = append(r.Prepared, MembershipPreparedTarget{e, receipt})
	}
	node := r.Nodes[index].Node
	r.Observer = &MembershipObserver{NodeUID: node.NodeUID}
	r.OriginalSourceNodeUIDs = []string{r.Source.SourceUID}
	if !pair {
		r.OriginalSourceNodeUIDs = append(r.OriginalSourceNodeUIDs, r.Nodes[2].Node.NodeUID)
	}
	r.Network.NodeUID, r.Network.Hostname, r.Network.MachineID, r.Network.BootID = node.NodeUID, node.Hostname, node.MachineID, node.BootID
	r.Network.ManagementLink.Address = node.Address + "/24"
	observer := *r.Observer
	o.Observer, o.LocalNode = &observer, node
	for _, member := range o.Membership.Members {
		if member.Address == node.Address {
			o.Membership.LocalID = member.ID
		}
	}
	o.RequestSHA256 = r.SHA256()
	if !r.Valid() || !o.Valid(r) {
		t.Fatal("invalid explicit observer fixture")
	}
	return r, o
}

func TestMembershipObservationObserverPreservesLegacyAndProvenance(t *testing.T) {
	legacy, oldResult := membershipProtocolFixture(t, false)
	type legacyRequest struct {
		Source        engineidentity.Binding
		Network       SourceNetwork
		KubeSystemUID string
		Nodes         []MembershipNodeExpectation
		Prepared      []MembershipPreparedTarget
	}
	type legacyResult struct {
		Source        engineidentity.Binding
		LocalNode     K3sJoinedNode
		Membership    K3sMembership
		RequestSHA256 string
	}
	old := legacyRequest{legacy.Source, legacy.Network, legacy.KubeSystemUID, legacy.Nodes, legacy.Prepared}
	want, _ := json.Marshal(old)
	got, _ := json.Marshal(legacy)
	if !bytes.Equal(want, got) {
		t.Fatal("legacy request bytes changed")
	}
	want, _ = json.Marshal(legacyResult{oldResult.Source, oldResult.LocalNode, oldResult.Membership, oldResult.RequestSHA256})
	got, _ = json.Marshal(oldResult)
	if !bytes.Equal(want, got) {
		t.Fatal("legacy result bytes changed")
	}
	raw, _ := json.Marshal(struct {
		Domain  string
		Request legacyRequest
	}{"original-source-membership-observation-v1", old})
	sum := sha256.Sum256(raw)
	if legacy.SHA256() != hex.EncodeToString(sum[:]) {
		t.Fatal("legacy digest changed")
	}
	for _, pair := range []bool{false, true} {
		seen := map[string]bool{}
		for index := range 3 {
			r, o := membershipObserverProtocolFixture(t, pair, index)
			if seen[o.LocalNode.NodeUID] || o.Source != legacy.Source {
				t.Fatal("observer reused UID or replaced original source")
			}
			seen[o.LocalNode.NodeUID] = true
			for _, p := range r.Prepared {
				if p.Receipt.Source != legacy.Source || p.Receipt.Validate(p.Expected, legacy.Source) != nil {
					t.Fatal("observer replaced historical receipt provenance")
				}
			}
			encoded, err := EncodeMembershipObservationRequest(r)
			decoded, decodeErr := DecodeMembershipObservationRequest(encoded)
			if err != nil || decodeErr != nil || !reflect.DeepEqual(r, decoded) {
				t.Fatal("observer request round trip", err, decodeErr)
			}
			raw, _ := base64.RawStdEncoding.DecodeString(encoded)
			if membershipCanonical(raw, MembershipObservationRequestLimit, &legacyRequest{}) == nil {
				t.Fatal("old decoder accepted explicit observer")
			}
			result, err := EncodeMembershipObservationResult(o, r)
			if err != nil {
				t.Fatal(err)
			}
			response, _ := json.Marshal(map[string]any{"ok": true, "verb": "InspectSourceMembership", "result": map[string]any{"membership_observation": result}})
			nonce, job, pod := r.Source.ClusterID, r.Source.SourceID, r.Source.SourceUID
			receipt, err := NewMembershipObservationReceipt(response, r, nonce, job, pod)
			parsed, parseErr := ParseMembershipObservationReceipt(receipt, r, nonce, job, pod)
			if err != nil || parseErr != nil || !reflect.DeepEqual(parsed, o) || len(receipt) > SourceNetworkReceiptLimit {
				t.Fatal("observer receipt", err, parseErr, len(receipt))
			}
			for _, ids := range [][3]string{{pod, job, pod}, {nonce, pod, pod}, {nonce, job, job}} {
				if _, err := ParseMembershipObservationReceipt(receipt, r, ids[0], ids[1], ids[2]); err == nil {
					t.Fatal("observer receipt replay accepted")
				}
			}
			other, _ := membershipObserverProtocolFixture(t, pair, (index+1)%3)
			if _, err := ParseMembershipObservationReceipt(receipt, other, nonce, job, pod); err == nil || o.Valid(legacy) || oldResult.Valid(r) {
				t.Fatal("observer or legacy result substituted")
			}
			t.Logf("pair=%v observer=%d request=%d receipt=%d", pair, index, len(encoded), len(receipt))
		}
	}
}

func TestMembershipObservationObserverRejectsForeignEvidence(t *testing.T) {
	for _, mode := range []string{"unknown observer", "zero observer", "wrong network", "missing original", "duplicate UID", "short census", "missing receipt", "dropped target receipt", "missing original roster", "unknown original UID", "duplicate original UID", "zero original UID", "overlapping partition", "omitted survivor", "original outside source roster", "legacy with roster", "original source", "receipt source", "target UID", "target member ID", "learner", "duplicate member", "wrong local UID", "missing result observer", "different result observer"} {
		t.Run(mode, func(t *testing.T) {
			r, o := membershipObserverProtocolFixture(t, true, 1)
			if mode == "duplicate original UID" || mode == "overlapping partition" || mode == "omitted survivor" || mode == "original outside source roster" {
				r, o = membershipObserverProtocolFixture(t, false, 1)
			}
			switch mode {
			case "unknown observer":
				r.Observer.NodeUID = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
			case "zero observer":
				r.Observer.NodeUID = "00000000-0000-0000-0000-000000000000"
			case "wrong network":
				r.Network.NodeUID = r.Source.SourceUID
			case "missing original":
				r.Nodes[0].Node.NodeUID = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
			case "duplicate UID":
				r.Nodes[2].Node.NodeUID = r.Nodes[1].Node.NodeUID
			case "short census":
				r.Nodes = r.Nodes[:2]
			case "missing receipt":
				r.Prepared = nil
			case "dropped target receipt":
				r.Prepared = r.Prepared[:1]
			case "missing original roster":
				r.OriginalSourceNodeUIDs = nil
			case "unknown original UID":
				r.OriginalSourceNodeUIDs[0] = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
			case "duplicate original UID":
				r.OriginalSourceNodeUIDs[1] = r.OriginalSourceNodeUIDs[0]
			case "zero original UID":
				r.OriginalSourceNodeUIDs[0] = "00000000-0000-0000-0000-000000000000"
			case "overlapping partition":
				r.OriginalSourceNodeUIDs[1] = r.Prepared[0].Receipt.Node.NodeUID
			case "omitted survivor":
				r.OriginalSourceNodeUIDs = r.OriginalSourceNodeUIDs[:1]
			case "original outside source roster":
				r.OriginalSourceNodeUIDs[0] = r.Prepared[0].Receipt.Node.NodeUID
			case "legacy with roster":
				r, o = membershipProtocolFixture(t, false)
				r.OriginalSourceNodeUIDs = []string{r.Source.SourceUID}
			case "original source":
				r.Source.SourceUID = r.Observer.NodeUID
			case "receipt source":
				r.Prepared[0].Receipt.Source.SourceUID = r.Observer.NodeUID
			case "target UID":
				r.Prepared[0].Receipt.Node.NodeUID = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
			case "target member ID":
				o.Membership.Members[1].ID--
			case "learner":
				o.Membership.Members[1].Learner = true
			case "duplicate member":
				o.Membership.Members[2] = o.Membership.Members[1]
			case "wrong local UID":
				o.LocalNode.NodeUID = r.Source.SourceUID
			case "missing result observer":
				o.Observer = nil
			case "different result observer":
				o.Observer.NodeUID = r.Source.SourceUID
			}
			o.RequestSHA256 = r.SHA256()
			if o.Valid(r) {
				t.Fatal("foreign observer evidence accepted")
			}
		})
	}
}

func TestMembershipObservationObserverRejectsAliases(t *testing.T) {
	r, o := membershipObserverProtocolFixture(t, true, 1)
	raw, _ := json.Marshal(r)
	for _, bad := range [][]byte{bytes.Replace(raw, []byte(`"Observer":`), []byte(`"observer":`), 1), bytes.Replace(raw, []byte(`"Observer":{`), []byte(`"Observer":null,"Observer":{`), 1), bytes.Replace(raw, []byte(`"Observer":{"NodeUID":`), []byte(`"Observer":{"nodeuid":`), 1), bytes.Replace(raw, []byte(`"Observer":{"NodeUID":`), []byte(`"Observer":{"extra":true,"NodeUID":`), 1), bytes.Replace(raw, []byte(`"OriginalSourceNodeUIDs":`), []byte(`"originalSourceNodeUIDs":`), 1), bytes.Replace(raw, []byte(`"OriginalSourceNodeUIDs":`), []byte(`"OriginalSourceNodeUIDs":[],"OriginalSourceNodeUIDs":`), 1)} {
		if bytes.Equal(raw, bad) {
			t.Fatal("missing observer mutation")
		}
		if _, err := DecodeMembershipObservationRequest(base64.RawStdEncoding.EncodeToString(bad)); err == nil {
			t.Fatal("malformed observer accepted")
		}
	}
	raw, _ = json.Marshal(o)
	bad := bytes.Replace(raw, []byte(`"Observer":`), []byte(`"observer":`), 1)
	if _, err := decodeMembershipObservationResult(base64.RawStdEncoding.EncodeToString(bad), r); err == nil {
		t.Fatal("aliased result observer accepted")
	}
}

func TestMembershipObservationLocalEtcdPreservesListenerBytes(t *testing.T) {
	// Hashes captured from immutable5327 before adding local-etcd capability.
	for _, fixture := range []struct{ mode, request, result, receipt, digest string }{
		{"source", "3f11d845a8208d94540a3953c2ea5b49914558ba4b69153a02cecad63bce1bd7", "d54ec9de15f451b43949f9cf56a0566408dfa7cd90f75a936521a6486ac5e74b", "ca5d88cbde7ad171737effd89b3c25b83d58d00cf9bdb41adad8f0e681ed8426", "b1672ff9ae532d6eedb7fd3f8f38d88750be41b874a54197d853b8f9b88f4e49"},
		{"observer", "e7f8b1ca875769e9d595264a622565d52143ceae300e6a4037692633d9183e7a", "5ffddf431c7c1556edf54378aa948f4db2704f0519d94adecd2f8c0444807151", "72a5d27316e92953fe55d7cb3a1120e65b3bc466e7bfa4ed11a33a938e30ce3e", "567c6dce1cef76252e00c13f9f634a4791dddb3af9751e3d9edad191983bd273"},
	} {
		t.Run(fixture.mode, func(t *testing.T) {
			r, o := membershipProtocolFixture(t, false)
			if fixture.mode == "observer" {
				r, o = membershipObserverProtocolFixture(t, true, 1)
			}
			r.RequireListenerProof = true
			o.RequestSHA256, o.ListenerProofVersion = r.SHA256(), MembershipListenerProofVersion
			request, err := EncodeMembershipObservationRequest(r)
			result, resultErr := EncodeMembershipObservationResult(o, r)
			raw, _ := json.Marshal(map[string]any{"ok": true, "verb": "InspectSourceMembership", "result": map[string]any{"membership_observation": result}})
			receipt, receiptErr := NewMembershipObservationReceipt(raw, r, r.Source.ClusterID, r.Source.SourceID, r.Source.SourceUID)
			hash := func(b []byte) string { value := sha256.Sum256(b); return hex.EncodeToString(value[:]) }
			if err != nil || resultErr != nil || receiptErr != nil || hash([]byte(request)) != fixture.request || hash([]byte(result)) != fixture.result || hash(receipt) != fixture.receipt || r.SHA256() != fixture.digest {
				t.Fatal("legacy bytes or digest changed", err, resultErr, receiptErr)
			}
		})
	}
}

func TestMembershipObservationLocalEtcdProofContract(t *testing.T) {
	for _, mode := range []string{"source", "pair source", "pair first", "pair second", "replacement source", "replacement target", "replacement other source"} {
		t.Run(mode, func(t *testing.T) {
			r, o := membershipProtocolFixture(t, true)
			if mode != "source" {
				index := 0
				if strings.Contains(mode, "first") || strings.Contains(mode, "target") {
					index = 1
				}
				if strings.Contains(mode, "second") || strings.Contains(mode, "other") {
					index = 2
				}
				r, o = membershipObserverProtocolFixture(t, strings.HasPrefix(mode, "pair"), index)
			}
			legacy, old := r, o
			legacy.RequireListenerProof = true
			old.RequestSHA256, old.ListenerProofVersion = legacy.SHA256(), MembershipListenerProofVersion
			r = legacy
			r.RequiredListenerProofVersion = MembershipLocalEtcdProofVersion
			o.RequestSHA256, o.ListenerProofVersion = r.SHA256(), MembershipLocalEtcdProofVersion
			if old.Valid(r) || o.Valid(legacy) || r.SHA256() == legacy.SHA256() {
				t.Fatal("capability crossed legacy binding")
			}
			invalid := r
			invalid.RequireListenerProof = false
			if invalid.Valid() || invalid.SHA256() != "" {
				t.Fatal("local-etcd proof accepted without listener opt-in")
			}
			domain := "original-source-membership-local-etcd-observation-v1"
			if r.Observer != nil {
				domain = "settled-cohort-membership-local-etcd-observation-v1"
			}
			digestRaw, _ := json.Marshal(struct {
				Domain  string
				Request MembershipObservationRequest
			}{domain, r})
			digest := sha256.Sum256(digestRaw)
			if r.SHA256() != hex.EncodeToString(digest[:]) {
				t.Fatal("wrong local-etcd domain")
			}

			encoded, err := EncodeMembershipObservationRequest(r)
			decoded, err2 := DecodeMembershipObservationRequest(encoded)
			if err != nil || err2 != nil || !reflect.DeepEqual(r, decoded) {
				t.Fatal("capability request lost identity", err, err2)
			}
			requestRaw, _ := base64.RawStdEncoding.DecodeString(encoded)
			for _, field := range []string{`"requiredlistenerproofversion":2`, `"RequiredListenerProofVersion":0`, `"RequiredListenerProofVersion":1`, `"RequiredListenerProofVersion":4`, `"RequiredListenerProofVersion":256`, `"RequiredListenerProofVersion":-1`, `"RequiredListenerProofVersion":2.0`, `"RequiredListenerProofVersion":null`, `"RequiredListenerProofVersion":"2"`, `"RequiredListenerProofVersion":true`, `"RequiredListenerProofVersion":2,"RequiredListenerProofVersion":2`} {
				bad := bytes.Replace(requestRaw, []byte(`"RequiredListenerProofVersion":2`), []byte(field), 1)
				if bytes.Equal(bad, requestRaw) {
					t.Fatal("request mutation absent")
				}
				if _, err := DecodeMembershipObservationRequest(base64.RawStdEncoding.EncodeToString(bad)); err == nil {
					t.Fatal("noncanonical capability request accepted", field)
				}
			}
			result, err := EncodeMembershipObservationResult(o, r)
			if err != nil {
				t.Fatal(err)
			}
			wrap := func(encoded string) []byte {
				raw, _ := json.Marshal(map[string]any{"ok": true, "verb": "InspectSourceMembership", "result": map[string]any{"membership_observation": encoded}})
				return raw
			}
			nonce, job, pod := r.Source.ClusterID, r.Source.SourceID, r.Source.SourceUID
			receipt, err := NewMembershipObservationReceipt(wrap(result), r, nonce, job, pod)
			got, err2 := ParseMembershipObservationReceipt(receipt, r, nonce, job, pod)
			if err != nil || err2 != nil || !reflect.DeepEqual(got, o) || len(receipt) > SourceNetworkReceiptLimit || !bytes.Contains(receipt, []byte(`"version":3`)) {
				t.Fatal("capability receipt or bounds", err, err2, len(receipt))
			}
			if _, err := ParseMembershipObservationReceipt(bytes.Replace(receipt, []byte(`"version":3`), []byte(`"version":1`), 1), r, nonce, job, pod); err == nil {
				t.Fatal("legacy receipt version promoted")
			}
			if _, err := ParseMembershipObservationReceipt(bytes.Replace(receipt, []byte(`"version":3`), []byte(`"version":2`), 1), r, nonce, job, pod); err == nil {
				t.Fatal("listener-only receipt promoted")
			}

			resultRaw, _ := base64.RawStdEncoding.DecodeString(result)
			for _, field := range []string{`"listenerproofversion":2`, `"ListenerProofVersion":0`, `"ListenerProofVersion":1`, `"ListenerProofVersion":3`, `"ListenerProofVersion":256`, `"ListenerProofVersion":-1`, `"ListenerProofVersion":2.0`, `"ListenerProofVersion":null`, `"ListenerProofVersion":"2"`, `"ListenerProofVersion":true`, `"ListenerProofVersion":2,"ListenerProofVersion":2`} {
				bad := bytes.Replace(resultRaw, []byte(`"ListenerProofVersion":2`), []byte(field), 1)
				if bytes.Equal(bad, resultRaw) {
					t.Fatal("result mutation absent")
				}
				if _, err := NewMembershipObservationReceipt(wrap(base64.RawStdEncoding.EncodeToString(bad)), r, nonce, job, pod); err == nil {
					t.Fatal("unproven native capability accepted", field)
				}
			}
			// An older producer can echo all current caller input without having
			// performed listener checks. Digest agreement cannot supply proof.
			old.RequestSHA256 = r.SHA256()
			oldRaw, _ := json.Marshal(old)
			if _, err := NewMembershipObservationReceipt(wrap(base64.RawStdEncoding.EncodeToString(oldRaw)), r, nonce, job, pod); err == nil {
				t.Fatal("old native producer gained proof from current request")
			}
			t.Logf("request=%d result=%d receipt=%d", len(encoded), len(result), len(receipt))
		})
	}
}

func TestMembershipObservationQuorumProofContract(t *testing.T) {
	for _, longest := range []bool{false, true} {
		r, o := membershipProtocolFixture(t, longest)
		r.RequireListenerProof, r.RequiredListenerProofVersion = true, MembershipQuorumProofVersion
		o.ListenerProofVersion, o.RequestSHA256 = MembershipQuorumProofVersion, r.SHA256()
		o.Quorum = &MembershipQuorumRead{ClusterID: math.MaxUint64, MemberID: o.Membership.LocalID}
		encoded, err := EncodeMembershipObservationRequest(r)
		decoded, err2 := DecodeMembershipObservationRequest(encoded)
		if err != nil || err2 != nil || !reflect.DeepEqual(decoded, r) {
			t.Fatal("quorum request", err, err2)
		}
		result, err := EncodeMembershipObservationResult(o, r)
		raw, _ := json.Marshal(map[string]any{"ok": true, "verb": "InspectSourceMembership", "result": map[string]any{"membership_observation": result}})
		receipt, err2 := NewMembershipObservationReceipt(raw, r, r.Source.ClusterID, r.Source.SourceID, r.Source.SourceUID)
		got, err3 := ParseMembershipObservationReceipt(receipt, r, r.Source.ClusterID, r.Source.SourceID, r.Source.SourceUID)
		if err != nil || err2 != nil || err3 != nil || !reflect.DeepEqual(got, o) || !bytes.Contains(receipt, []byte(`"version":4`)) {
			t.Fatal("quorum receipt", err, err2, err3, len(receipt))
		}
		t.Logf("quorum receipt bytes=%d", len(receipt))
		for _, version := range []uint8{0, 1, 2} {
			older := r
			older.RequiredListenerProofVersion = version
			if version == 0 {
				older.RequireListenerProof = false
			}
			if older.SHA256() == r.SHA256() || o.Valid(older) {
				t.Fatal("new proof crossed old request")
			}
			stale := o
			stale.ListenerProofVersion = version
			if stale.Valid(r) {
				t.Fatal("old marker gained quorum proof")
			}
			stale = o
			stale.Quorum = nil
			if stale.Valid(r) {
				t.Fatal("missing quorum accepted")
			}
		}
		for _, proof := range []*MembershipQuorumRead{nil, {}, {ClusterID: 1}, {ClusterID: 1, MemberID: o.Membership.LocalID - 1}} {
			bad := o
			bad.Quorum = proof
			if bad.Valid(r) {
				t.Fatal("foreign/missing responder accepted")
			}
		}
		for _, field := range []string{`"Quorum":null`, `"quorum":{"ClusterID":1,"MemberID":1}`, `"Quorum":{"ClusterID":1,"MemberID":1,"extra":true}`, `"Quorum":{"ClusterID":1,"ClusterID":2,"MemberID":1}`} {
			rawResult, _ := json.Marshal(o)
			start := bytes.Index(rawResult, []byte(`"Quorum":`))
			bad := append(bytes.Clone(rawResult[:start]), []byte(field+"}")...)
			if _, err := decodeMembershipObservationResult(base64.RawStdEncoding.EncodeToString(bad), r); err == nil {
				t.Fatal("malformed quorum accepted", field)
			}
		}
		r.RequireListenerProof = false
		if r.Valid() {
			t.Fatal("quorum without listener custody")
		}
	}
}

func TestMembershipFailureCSIWireCodes(t *testing.T) {
	for code, failure := range map[int]MembershipFailure{
		34: "membership_network_read",
		56: "membership_canceled",
		57: "membership_csi_connect",
		58: "membership_csi_process",
		59: "membership_csi_listener",
		60: "membership_csi_path",
		61: "membership_csi_binding",
		62: "membership_csi_recheck",
		63: "membership_csi_process_changed",
		64: "membership_csi_listener_changed",
	} {
		if failure.ExitCode() != code || MembershipFailureForExit(code) != failure {
			t.Fatalf("membership diagnostic %q must retain exit code %d", failure, code)
		}
	}
}

func TestMembershipObservationSingleVoterRecovery(t *testing.T) {
	r, o := membershipProtocolFixture(t, false)
	r.BeforeAdmission = &r.Prepared[0].Expected
	r.Prepared = nil
	r.Nodes = r.Nodes[:1]
	r.RequireListenerProof = true
	r.RequiredListenerProofVersion = MembershipQuorumProofVersion
	encoded, e := EncodeMembershipObservationRequest(r)
	if e != nil {
		t.Fatal(e)
	}
	r, e = DecodeMembershipObservationRequest(encoded)
	if e != nil {
		t.Fatal(e)
	}
	name := r.Nodes[0].MemberName
	member := `{"ID":17,"name":"` + name + `","peerURLs":["https://192.168.3.250:2380"],"clientURLs":["https://192.168.3.250:2379"]}`
	raw := []byte(`{"members":[` + member + `]}`)
	o.Membership, e = ParseSingleSourceMembership(raw, r, name)
	if e != nil {
		t.Fatal(e)
	}
	o.RequestSHA256 = r.SHA256()
	o.Quorum = &MembershipQuorumRead{ClusterID: 5, MemberID: 17}
	o.ListenerProofVersion = MembershipQuorumProofVersion
	if !o.Valid(r) {
		t.Fatal("original voter")
	}
	if _, e = ParseK3sMembership(raw, *r.BeforeAdmission, name); e == nil {
		t.Fatal("one voter accepted at join")
	}
	for _, tail := range []string{`,{"ID":18,"peerURLs":["https://192.168.3.251:2380"],"isLearner":true}`, `,{"ID":18,"name":"other-12345678","peerURLs":["https://192.168.3.251:2380"],"clientURLs":["https://192.168.3.251:2379"]}`} {
		if _, e = ParseSingleSourceMembership([]byte(`{"members":[`+member+tail+`]}`), r, name); e == nil {
			t.Fatal("additional member")
		}
	}
	o.Quorum = nil
	if o.Valid(r) {
		t.Fatal("missing quorum")
	}
	r.PreparedAdmission = true
	if r.Valid() {
		t.Fatal("admission bypass")
	}
}

func TestMembershipObservationRecoveryCohort(t *testing.T) {
	for _, count := range []int{2, 3} {
		r, o := membershipProtocolFixture(t, false)
		r.BeforeAdmission = &r.Prepared[0].Expected
		r.Prepared = nil
		r.Nodes = r.Nodes[:count]
		r.RequireListenerProof = true
		r.RequiredListenerProofVersion = MembershipQuorumProofVersion
		if r.Valid() {
			t.Fatal("ordinary source proof accepted peers")
		}
		r.RecoveringPair = true
		wire, err := EncodeMembershipObservationRequest(r)
		if err != nil {
			t.Fatal(err)
		}
		r, err = DecodeMembershipObservationRequest(wire)
		if err != nil {
			t.Fatal(err)
		}
		o.RequestSHA256 = r.SHA256()
		o.ListenerProofVersion = MembershipQuorumProofVersion
		o.Quorum = &MembershipQuorumRead{ClusterID: 5, MemberID: o.Membership.LocalID}
		o.Membership.Members = o.Membership.Members[:count]
		if !o.Valid(r) {
			t.Fatal("expected matching quorum")
		}
		o.Membership.Members[1].Learner = true
		if o.Valid(r) {
			t.Fatal("learner accepted")
		}
		o.Membership.Members[1].Learner = false
		o.Quorum = nil
		if o.Valid(r) {
			t.Fatal("no quorum")
		}
		for mode, change := range map[string]func(*MembershipObservationRequest){
			"wrong boot":   func(v *MembershipObservationRequest) { v.Nodes[1].Node.BootID = "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee" },
			"wrong peer":   func(v *MembershipObservationRequest) { v.Nodes[1].Node.Address = "192.168.3.40" },
			"wrong source": func(v *MembershipObservationRequest) { v.Nodes[0], v.Nodes[1] = v.Nodes[1], v.Nodes[0] },
			"weak proof": func(v *MembershipObservationRequest) {
				v.RequiredListenerProofVersion = MembershipLocalEtcdProofVersion
			},
			"admission": func(v *MembershipObservationRequest) { v.PreparedAdmission = true },
		} {
			v, _ := DecodeMembershipObservationRequest(wire)
			change(&v)
			if v.Valid() {
				t.Fatal(mode)
			}
		}
	}
}
