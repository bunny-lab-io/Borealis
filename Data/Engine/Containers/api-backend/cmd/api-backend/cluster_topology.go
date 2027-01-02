package main

import (
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Read-only lifecycle decisions. No runtime caller until the corresponding
// readers, fences and bootstrap protocol can be switched together. The source
// of desired membership is the control transaction, never a cached CR status.
type topologyPhase string

const (
	topologyFresh        topologyPhase = "fresh"
	topologyInitializing topologyPhase = "initializing"
	topologySettled      topologyPhase = "settled"
	topologyTransition   topologyPhase = "transition"
	topologyFailed       topologyPhase = "failed"
	topologyDegraded     topologyPhase = "degraded"
	topologyDisputed     topologyPhase = "disputed"
	topologyUnavailable  topologyPhase = "unavailable"
)

type observedResource = clusterbootstrap.InitialObservation

const (
	observationUnknown = clusterbootstrap.ObservationUnknown
	observationAbsent  = clusterbootstrap.ObservationAbsent
	observationPresent = clusterbootstrap.ObservationPresent
)

type installationSeed = clusterbootstrap.InstallationSeed

type topologyMember struct {
	NodeID, MachineID, UID, Name, Address string
	VoterID                               uint64
}

type databaseAuthority struct {
	initial       firstDatabase // Original storage confirmed by the live singleton placement check.
	ClusterUID    string
	SystemID      uint64
	Timeline      uint64
	PrimaryNodeID string
	// Current, distinct Ready placements with verified storage ownership.
	ReadyNodes  []string
	Synchronous bool
}

type operationOwner struct {
	ID, Holder          string
	Attempt, Generation int64
}

// Derived only from settled membership evidence. This identifies the approved
// survivor endpoint. It cannot grant an administrative or execution lease.
type founderRetirement struct {
	Seed                       installationSeed
	Previous                   topologyMember
	Survivor                   topologyMember
	OperationID                string
	Settled, PermanentlyFenced bool
}

type topologyEvidence struct {
	joining                                                  *joiningVoters                    // only for lease observation during sequential preparation
	joined                                                   clusterbootstrap.VoterPreparation // admitted native voter on this controller host only
	renewal                                                  *renewalCanary                    // process-only, bound to the actual lease statement
	Retirement                                               *founderRetirement
	Seed                                                     installationSeed
	State                                                    clusterControllerState
	SQL, Projection                                          observedResource
	KubeSystemUID, ProjectionUID, ServingRelease, ServingSHA string
	ProjectedGeneration                                      int64
	// Absence alone proves nothing. CleanHost requires a complete preflight
	// under the installation lock, including all local and external residues.
	CleanHost bool
	Fresh     freshInstallProof
	Handoff   bootstrapDecision
	Enrolled  []topologyMember
	Nodes     []clusterSSHSourceMember
	Voters    []clusterbootstrap.K3sEtcdMember
	// Independent historical source of an admitted pair. Seeded from
	// verified origin or retained survivor evidence, never current polling.
	SourceVoter                 clusterbootstrap.K3sEtcdMember
	Quorum                      bool
	Database                    databaseAuthority
	DatabaseSystemID            uint64 // retained identity from the initialized control store
	Operation                   clusterControllerOperation
	ExpectedOwner, CurrentOwner operationOwner
	// One bounded observation window for this projection. Authority expires
	// independently and must be checked again at any future mutation boundary.

	ObservedAt, ValidUntil, LeaseUntil         time.Time
	WorkloadsReady, ReleaseVerified, EdgeReady bool
	Fenced, Unlocked, KeysVerified             bool
	Failed, RecoveryVerified, PublicTLS        bool
}

type topologyView struct {
	Phase                topologyPhase
	Reason               string
	AsOf                 time.Time
	Desired              int64
	Nodes, Votes         int
	OperationID          string
	Address, Challenge   string
	RequireProjectedKeys bool

	DatabaseReady, ApplicationReady bool
	Redundant, Eligible, CanResume  bool
	probeCandidate                  bool // current control and database proof, no application grant
	RuntimeCandidate                bool // ordinary SQL work only, subject to the current write veto and grant
}

func (v topologyView) blocked(phase topologyPhase, reason string) topologyView {
	v.Phase, v.Reason = phase, reason
	return v
}

// Do not let an unavailable control store or a partial inventory become a
// fresh-install signal. Historical identity and current effects both veto it.
func (e topologyEvidence) cleanPreflight() bool {
	s, db := e.State, e.Database
	return e.joining == nil && e.joined == (clusterbootstrap.VoterPreparation{}) && db.initial == (firstDatabase{}) &&
		e.Retirement == nil && e.Fresh.Valid() && e.CleanHost && e.SQL == observationAbsent && e.Projection == observationAbsent &&
		e.Seed == (installationSeed{}) && e.Handoff == (bootstrapDecision{}) && e.KubeSystemUID == "" &&
		e.ProjectionUID == "" && e.ProjectedGeneration == 0 && e.ServingRelease == "" && e.ServingSHA == "" &&
		s.ClusterID == "" && s.ActiveSize == 0 && s.DesiredSize == 0 && !s.Enabled && s.ActiveOperation == "" &&
		s.EdgeVIP == "" && s.ControlPlaneVIP == "" && s.BaselineSHA == "" && s.BaselineRelease == "" &&
		e.Operation.ID == "" && e.ExpectedOwner == (operationOwner{}) && e.CurrentOwner == (operationOwner{}) &&
		e.SourceVoter == (clusterbootstrap.K3sEtcdMember{}) && len(e.Nodes)+len(e.Voters)+len(e.Enrolled) == 0 && db.ClusterUID == "" && db.PrimaryNodeID == "" &&
		db.SystemID == 0 && db.Timeline == 0 && e.DatabaseSystemID == 0 && len(db.ReadyNodes) == 0 && !e.Quorum && !e.Failed
}

func projectTopology(e topologyEvidence, now time.Time) topologyView {
	s := e.State
	v := topologyView{AsOf: e.ObservedAt, Desired: s.DesiredSize, Nodes: len(e.Nodes),
		OperationID: s.ActiveOperation, RequireProjectedKeys: true}
	for _, m := range e.Voters {
		if !m.Learner {
			v.Votes++
		}
	}
	if e.ObservedAt.IsZero() || now.Before(e.ObservedAt) || !now.Before(e.ValidUntil) ||
		e.SQL == observationUnknown || e.Projection == observationUnknown {
		return v.blocked(topologyUnavailable, "refresh topology evidence")
	}
	if e.cleanPreflight() {
		return v.blocked(topologyFresh, "claim installation under host lock")
	}
	if !e.Seed.Valid() || e.Handoff.Seed != e.Seed || e.Handoff.Action == bootstrapHold {
		return v.blocked(topologyDisputed, "reconcile installation receipts")
	}
	if e.Handoff.Action != bootstrapController {
		if s.Enabled || (s.ClusterID != "" && s.ClusterID != e.Seed.ClusterID) {
			return v.blocked(topologyDisputed, "conflicting control state")
		}
		return v.blocked(topologyInitializing, "reconcile bootstrap handoff")
	}
	if e.SQL != observationPresent || e.Projection != observationPresent || s.ClusterID != e.Seed.ClusterID ||
		e.KubeSystemUID == "" || e.KubeSystemUID != e.Handoff.KubeSystemUID || e.ProjectionUID == "" || e.ProjectionUID != e.Handoff.ProjectionUID ||
		e.ProjectedGeneration != e.Seed.Generation || e.Database.ClusterUID == "" || e.Database.ClusterUID != e.Handoff.DatabaseUID ||
		e.DatabaseSystemID == 0 || e.Database.SystemID != e.DatabaseSystemID {
		return v.blocked(topologyDisputed, "verify control and database identities")
	}
	if s.DesiredSize != 1 && s.DesiredSize != 3 {
		return v.blocked(topologyDisputed, "invalid desired membership")
	}
	// Use the approved node endpoint until a matching edge has been
	// configured. A shrink never implicitly withdraws an existing VIP.
	vip := s.EdgeVIP
	if s.ControlPlaneVIP != vip || (vip != "" && len(validateClusterIP("cluster_vip", vip)) != 0) {
		return v.blocked(topologyDisputed, "conflicting edge configuration")
	}
	members := make(map[string]topologyMember)
	byAddress := make(map[string]topologyMember)
	ids := make(map[uint64]bool)
	uids := make(map[string]bool)
	machines := make(map[string]bool)
	names := make(map[string]bool)
	for _, m := range e.Enrolled {
		if !clusterUUIDRE.MatchString(m.NodeID) || members[m.NodeID].NodeID != "" || m.MachineID == "" || machines[m.MachineID] ||
			m.UID == "" || uids[m.UID] || m.VoterID == 0 || ids[m.VoterID] || m.Name == "" || names[m.Name] || m.Address == vip ||
			len(validateClusterIP("node", m.Address)) != 0 || byAddress[m.Address].NodeID != "" {
			return v.blocked(topologyDisputed, "verify unique member identities")
		}
		names[m.Name] = true
		members[m.NodeID], byAddress[m.Address] = m, m
		ids[m.VoterID], uids[m.UID], machines[m.MachineID] = true, true, true
	}
	access, present := members[e.Seed.OriginalNodeID]
	if present {
		if access.MachineID != e.Seed.MachineID || e.Retirement != nil {
			return v.blocked(topologyDisputed, "verify original member")
		}
	} else {
		r := e.Retirement
		if r == nil || r.Seed != e.Seed || !clusterUUIDRE.MatchString(r.OperationID) || r.OperationID == e.Seed.OperationID ||
			!r.Settled || !r.PermanentlyFenced || r.Previous.NodeID != e.Seed.OriginalNodeID ||
			r.Previous.MachineID != e.Seed.MachineID || r.Previous.UID == "" || r.Previous.VoterID == 0 ||
			machines[e.Seed.MachineID] || uids[r.Previous.UID] || ids[r.Previous.VoterID] ||
			r.Survivor.NodeID == "" || members[r.Survivor.NodeID] != r.Survivor {
			return v.blocked(topologyDisputed, "verify founder retirement and retained member")
		}
		access = r.Survivor
	}
	v.Address = access.Address
	if vip != "" {
		v.Address = vip
	}
	if e.PublicTLS {
		v.Challenge = "tls-alpn-01"
		if vip != "" {
			v.Challenge = "http-01"
		}
	}
	for _, n := range e.Nodes {
		m, ok := members[n.NodeID]
		if !ok || !uids[n.NodeUID] || m.UID != n.NodeUID || m.MachineID != n.MachineID || m.Name != n.Name || m.Address != n.Address {
			return v.blocked(topologyDisputed, "reconcile Node identity")
		}
		delete(uids, n.NodeUID)
	}
	// Pending voters count in the live roster. Only the original voter
	// can match an enrolled SQL row before the admission transaction.
	if e.joining != nil && (!pairAwaitingTargets(e.Operation) || s.ActiveSize != 1 || s.DesiredSize != 1 || len(members) != 1 ||
		e.Retirement != nil || access.VoterID != e.SourceVoter.ID || !e.joining.matches(e.Voters, e.SourceVoter)) {
		return v.blocked(topologyDisputed, "verify joining voters")
	}
	for _, vote := range e.Voters {
		if e.joining != nil && vote != e.SourceVoter {
			continue
		}
		m, ok := byAddress[vote.Address]
		if !ok || !ids[vote.ID] || m.VoterID != vote.ID || !clusterbootstrap.ValidK3sMemberName(vote.Name, m.Name) {
			return v.blocked(topologyDisputed, "reconcile voting identity")
		}
		delete(ids, vote.ID)
	}
	placements := make(map[string]bool)
	for _, id := range e.Database.ReadyNodes {
		if _, ok := members[id]; !ok || placements[id] {
			return v.blocked(topologyDisputed, "reconcile database placement")
		}
		placements[id] = true
	}
	primary := members[e.Database.PrimaryNodeID]
	v.DatabaseReady = placements[e.Database.PrimaryNodeID] && !uids[primary.UID]
	releaseReady := e.ReleaseVerified && clusterControllerSHARegex.MatchString(s.BaselineSHA) && e.ServingSHA == s.BaselineSHA && e.ServingRelease != "" && e.ServingRelease == s.BaselineRelease
	v.ApplicationReady = v.DatabaseReady && e.WorkloadsReady && e.EdgeReady && releaseReady && e.KeysVerified && e.Unlocked
	if e.Failed {
		return v.blocked(topologyFailed, "failed operation requires reconciliation")
	}
	if s.ActiveOperation != "" || e.Operation.ID != "" {
		owner := e.ExpectedOwner
		if !clusterUUIDRE.MatchString(s.ActiveOperation) || s.ActiveOperation != e.Operation.ID || owner.ID != s.ActiveOperation ||
			owner.Attempt <= 0 || owner.Attempt != e.Operation.Attempt || owner.Generation <= 0 || owner.Holder == "" || owner != e.CurrentOwner {
			return v.blocked(topologyDisputed, "reconcile operation ownership")
		}
		// A specific checkpoint may resume while application roles are down.
		// This never authorizes ordinary dispatch, a retry or a new operation.
		v.CanResume = e.joining == nil && e.Operation.State == "running" && e.RecoveryVerified && e.Fenced &&
			now.Before(e.LeaseUntil) && e.Quorum && v.Votes > 0 && v.DatabaseReady && e.KeysVerified && e.Unlocked && releaseReady && s.HMRState == "inactive"
		if !v.CanResume {
			return v.blocked(topologyTransition, "verify checkpoint and authority")
		}
		return v.blocked(topologyTransition, "resume verified checkpoint")
	}
	if !s.Enabled {
		return v.blocked(topologyInitializing, "verify first-run setup")
	}
	// Membership changes still require the full settled topology. Ordinary
	// work may survive one unavailable member only after the expansion
	// receipt, synchronous protection and controller authority are verified.
	complete := s.DesiredSize == s.ActiveSize && int64(len(members)) == s.DesiredSize &&
		v.Votes == len(members) && e.Quorum && v.DatabaseReady &&
		(s.DesiredSize == 1 || (e.Database.Synchronous && vip != ""))
	for id := range placements {
		if uids[members[id].UID] {
			complete = false // no current Node observation for this Ready database
		}
	}
	v.probeCandidate = complete && len(placements) > len(members)/2 && releaseReady &&
		e.Fenced && s.HMRState == "inactive" && now.Before(e.LeaseUntil) &&
		e.ExpectedOwner == e.CurrentOwner && e.CurrentOwner.Holder != "" && e.CurrentOwner.Generation > 0 &&
		e.CurrentOwner.ID == "" && e.CurrentOwner.Attempt == 0
	v.RuntimeCandidate = v.probeCandidate && v.ApplicationReady
	if !complete || v.Nodes != len(members) || len(placements) != len(members) {
		return v.blocked(topologyDegraded, "degraded membership or database protection")
	}
	v.Phase = topologySettled
	if !e.Unlocked {
		return v.blocked(v.Phase, "unlock required")
	}
	if !v.ApplicationReady {
		return v.blocked(v.Phase, "verify release, workloads, edge and trust")
	}
	v.Redundant = s.DesiredSize == 3 && e.Fenced && s.HMRState == "inactive"
	v.Eligible = v.RuntimeCandidate
	if !v.Eligible {
		v.Reason = "verify execution authority"
	}
	return v
}
