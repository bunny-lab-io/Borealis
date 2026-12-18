package clusterbootstrap

import (
	"encoding/json"
	"net/netip"
	"regexp"
	"slices"
	"strings"
)

// Exact pinned K3s /db/info projection. Numeric IDs remain uint64, never float64.
// Learner observation and incomplete cohort are not final admission evidence.
type K3sEtcdMember struct {
	ID      uint64 `json:"id"`
	Name    string `json:"name"`
	Address string `json:"address"`
	Learner bool   `json:"learner"`
}

type K3sMembership struct {
	Members []K3sEtcdMember `json:"members"`
	LocalID uint64          `json:"local_id"`
	Voting  bool            `json:"voting"`
}

var k3sMemberSuffix = regexp.MustCompile(`^[0-9a-f]{8}$`)

func ValidK3sMemberName(name, hostname string) bool {
	return sessionHostname.MatchString(hostname) && strings.HasPrefix(name, hostname+"-") && k3sMemberSuffix.MatchString(strings.TrimPrefix(name, hostname+"-"))
}

// localName must come from the actual root-owned K3s etcd/name file. The fixed
// TLS loopback reader must prove its custody alongside the current join claim.
func ParseK3sMembership(raw []byte, expected PreparationExpected, localName string) (K3sMembership, error) {
	fail := func() (K3sMembership, error) { return K3sMembership{}, ErrPreparationConfig }
	if expected.Validate() != nil || expected.K3sVersion != K3sPins().Version || !ValidK3sMemberName(localName, expected.Target.Hostname) {
		return fail()
	}
	return parseK3sMembership(raw, expected.Target.Address, expected.PeerAddresses, localName)
}

// Identity-only reader for an existing original source. This accepts no worker
// claim and preserves the startup parser's incomplete/learner observations.
func ParseK3sMembershipIdentity(raw []byte, identity K3sJoinedNodeIdentity, peers []string, localName string) (K3sMembership, error) {
	fail := func() (K3sMembership, error) { return K3sMembership{}, ErrPreparationConfig }
	if !sessionHostname.MatchString(identity.Hostname) || identity.K3sVersion != K3sPins().Version ||
		!ValidK3sMemberName(localName, identity.Hostname) || len(peers) != 3 || !slices.IsSorted(peers) {
		return fail()
	}
	seen, local := map[string]bool{}, false
	for _, address := range peers {
		ip, err := netip.ParseAddr(address)
		if err != nil || !ip.Is4() || !ip.IsPrivate() || ip.String() != address || seen[address] {
			return fail()
		}
		seen[address], local = true, local || address == identity.Address
	}
	if !local {
		return fail()
	}
	return parseK3sMembership(raw, identity.Address, peers, localName)
}

// ParseSingleSourceMembership is restricted to the original, pre-admission
// voter. Joining and prepared evidence still require their larger cohorts.
func ParseSingleSourceMembership(raw []byte, request MembershipObservationRequest, name string) (K3sMembership, error) {
	if request.RecoveringPair || request.BeforeAdmission == nil || !request.Valid() || name != request.Nodes[0].MemberName {
		return K3sMembership{}, ErrPreparationConfig
	}
	return parseMembershipCount(raw, request.Nodes[0].Node.Address, request.BeforeAdmission.PeerAddresses, name, 1, 1)
}

// Complete native JSON must be validated before a membership observer projects
// Node/namespace fields. Reuse the existing bounded duplicate/alias walker.
func ParseK3sObservationObject(raw []byte) (map[string]json.RawMessage, error) {
	return sourceJSONObject(raw, 128<<10)
}

func parseK3sMembership(raw []byte, localAddress string, peers []string, localName string) (K3sMembership, error) {
	return parseMembershipCount(raw, localAddress, peers, localName, 2, 3)
}
func parseMembershipCount(raw []byte, localAddress string, peers []string, localName string, minMembers, maxMembers int) (K3sMembership, error) {
	fail := func() (K3sMembership, error) { return K3sMembership{}, ErrPreparationConfig }
	object, err := sourceJSONObject(raw, 64<<10)
	if err != nil || len(object) != 1 {
		return fail()
	}
	var entries []json.RawMessage
	if json.Unmarshal(object["members"], &entries) != nil || len(entries) < minMembers || len(entries) > maxMembers {
		return fail()
	}
	result := K3sMembership{}
	ids, addresses, names := map[uint64]bool{}, map[string]bool{}, map[string]bool{}
	for _, entry := range entries {
		fields, err := sourceJSONObject(entry, 8<<10)
		if err != nil {
			return fail()
		}
		for key := range fields {
			switch key {
			case "ID", "name", "peerURLs", "clientURLs", "isLearner":
			default:
				return fail()
			}
			if string(fields[key]) == "null" {
				return fail()
			}
		}
		var member struct {
			ID         uint64   `json:"ID"`
			Name       string   `json:"name"`
			PeerURLs   []string `json:"peerURLs"`
			ClientURLs []string `json:"clientURLs"`
			IsLearner  bool     `json:"isLearner"`
		}
		if json.Unmarshal(entry, &member) != nil || member.ID == 0 || ids[member.ID] || len(member.PeerURLs) != 1 || len(member.ClientURLs) > 1 {
			return fail()
		}
		address := ""
		for _, allowed := range peers {
			if member.PeerURLs[0] == "https://"+allowed+":2380" {
				address = allowed
				break
			}
		}
		if address == "" || addresses[address] || member.Name != "" && names[member.Name] {
			return fail()
		}
		if len(member.ClientURLs) == 1 && member.ClientURLs[0] != "https://"+address+":2379" {
			return fail()
		}
		// Unstarted other learner may have neither name nor client URL. It must
		// not appear voting or substitute for this target's fully started member.
		if member.Name == "" && (!member.IsLearner || len(member.ClientURLs) != 0) || !member.IsLearner && len(member.ClientURLs) != 1 {
			return fail()
		}
		if member.Name != "" {
			last := strings.LastIndexByte(member.Name, '-')
			if last < 1 || !ValidK3sMemberName(member.Name, member.Name[:last]) {
				return fail()
			}
		}
		ids[member.ID], addresses[address], names[member.Name] = true, true, true
		if address == localAddress {
			if member.Name != localName || len(member.ClientURLs) != 1 {
				return fail()
			}
			result.LocalID, result.Voting = member.ID, !member.IsLearner
		} else if member.Name == localName {
			return fail()
		}
		result.Members = append(result.Members, K3sEtcdMember{member.ID, member.Name, address, member.IsLearner})
	}
	if result.LocalID == 0 {
		return fail()
	}
	slices.SortFunc(result.Members, func(a, b K3sEtcdMember) int { return strings.Compare(a.Address, b.Address) })
	return result, nil
}
