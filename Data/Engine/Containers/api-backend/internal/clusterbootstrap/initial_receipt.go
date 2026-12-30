package clusterbootstrap

import (
	"regexp"
	"slices"
	"strings"
)

var initialDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

type InitialObservation uint8

const (
	ObservationUnknown InitialObservation = iota // includes forbidden, timeout and incomplete reads
	ObservationAbsent                            // authoritative absence
	ObservationPresent
)

// A host receipt outlives retries. A Pod, a boot ID and a heartbeat are
// intentionally absent from the installation identity.
type InstallationSeed struct {
	ClusterID, OriginalNodeID, MachineID, SourceSHA, OperationID string
	Generation                                                   int64
}

func (s InstallationSeed) Valid() bool {
	return sessionKubernetesUID.MatchString(s.ClusterID) && sessionKubernetesUID.MatchString(s.OriginalNodeID) &&
		s.MachineID != "" && shaPattern.MatchString(s.SourceSHA) &&
		sessionKubernetesUID.MatchString(s.OperationID) && s.Generation > 0
}

// The private first-host path binds these inputs under the same host lock.
// A missing row, empty namespace, or an unreachable predecessor database
// cannot produce the positive host and storage inventories required here.
type FreshInstallProof struct {
	Intent                                                         InstallationSeed
	MachineID, VerifiedSHA                                         string
	Locked, SupportedHost, VerifiedMedia, CapacityReserved         bool
	NewStorage, NoPredecessor, NoExternalCustody, NoExistingServer bool
}

func (p FreshInstallProof) Valid() bool {
	return p.Intent.Valid() && p.MachineID == p.Intent.MachineID && p.VerifiedSHA == p.Intent.SourceSHA &&
		p.Locked && p.SupportedHost && p.VerifiedMedia && p.CapacityReserved &&
		p.NewStorage && p.NoPredecessor && p.NoExternalCustody && p.NoExistingServer
}

// Stable identity across initialization, import verification and restart.
// SQL system identifiers are unsigned decimal values, never JSON floats.
type FirstDatabase struct {
	ClusterUID, NodeID, ClaimUID, PVUID, VolumeHandle, VolumeUID string
	SystemID                                                     uint64
}

type BootstrapAction string

const (
	BootstrapHold       BootstrapAction = ""
	BootstrapCreateDB   BootstrapAction = "create borealis/borealis-postgres"
	BootstrapRecordDB   BootstrapAction = "record CNPG UID"
	BootstrapSeedSQL    BootstrapAction = "conditionally seed control transaction"
	BootstrapCreateCR   BootstrapAction = "create borealis/borealis"
	BootstrapRecordCR   BootstrapAction = "record projection UID"
	BootstrapSeal       BootstrapAction = "seal installer journal"
	BootstrapAwaitClaim BootstrapAction = "await controller claim"
	BootstrapController BootstrapAction = "controller owns both resources"
)

type BootstrapDecision struct {
	Seed                                      InstallationSeed
	DatabaseUID, ProjectionUID, KubeSystemUID string
	Action                                    BootstrapAction
}

const (
	InitialPersist        BootstrapAction = "persist verified intent"
	InitialServer         BootstrapAction = "start embedded server"
	InitialBindServer     BootstrapAction = "bind sole local voter"
	InitialDependencies   BootstrapAction = "prepare pinned dependencies"
	InitialWireGuard      BootstrapAction = "publish initial WireGuard identity"
	InitialSchema         BootstrapAction = "submit serialized schema job"
	InitialBindStorage    BootstrapAction = "bind database and storage"
	InitialController     BootstrapAction = "create final controller"
	InitialBindController BootstrapAction = "bind controller deployment"
	InitialClaim          BootstrapAction = "claim sealed installation"
	InitialSetup          BootstrapAction = "serve restricted setup"
	InitialUnlock         BootstrapAction = "await unlock"
	InitialRoles          BootstrapAction = "reconcile missing node roles"
	InitialReady          BootstrapAction = "verify serving checkpoint"
)

// The bootstrap receipt records only the public identity, then the UID of the
// read-only projection. Neither a VIP nor a Secret name identifies this key.
type InitialWireGuardBinding struct {
	Read              InitialObservation
	PublicDigest, UID string
}

func (b InitialWireGuardBinding) Pending() bool {
	return b.Read == ObservationAbsent && b.UID == "" && initialDigestPattern.MatchString(b.PublicDigest) &&
		b.PublicDigest != "sha256:"+strings.Repeat("0", 64)
}

func (b InitialWireGuardBinding) Bound() bool {
	return b.Read == ObservationPresent && sessionKubernetesUID.MatchString(b.UID) && b.UID != "00000000-0000-0000-0000-000000000000" &&
		(InitialWireGuardBinding{Read: ObservationAbsent, PublicDigest: b.PublicDigest}).Pending()
}

// The first host has no SSH join session. Store only original provenance
// and observed identities. Neither a saved lease nor a Pod can grant control.
type InitialIntent struct {
	Seed                                                 InstallationSeed
	Release, ManifestDigest, ProfileDigest, SchemaDigest string
}
type InitialIdentity struct {
	Intent                   InitialIntent
	NodeUID, ClusterCADigest string
	VoterID                  uint64
	MigrationDigest          string
	WireGuard                InitialWireGuardBinding
}

// InitialReceipt is the only wire format for installation history.
// Its immutable identifiers are never substitutes for current authority.
type InitialReceipt struct {
	Version, Sequence int
	Origin            FreshInstallProof
	Identity          InitialIdentity
	Binding           BootstrapDecision
	Storage           FirstDatabase
	ControllerUID     string
}

// Each external submission occupies its own immutable slot before dispatch.
// Reopening the same slot requires affirmative proof of absence and settlement.
// Uncertain work blocks later steps, including the irreversible seal.
var initialOrder = []BootstrapAction{
	InitialPersist, InitialServer, InitialBindServer, InitialDependencies, InitialWireGuard,
	BootstrapCreateDB, BootstrapRecordDB, InitialBindStorage, InitialSchema,
	BootstrapSeedSQL, BootstrapCreateCR, BootstrapRecordCR, InitialController,
	InitialBindController, BootstrapSeal, InitialClaim, InitialReady,
}

func (s InitialIntent) Valid() bool {
	return s.Seed.Valid() && s.Release != "" && initialDigestPattern.MatchString(s.ManifestDigest) &&
		initialDigestPattern.MatchString(s.ProfileDigest) && initialDigestPattern.MatchString(s.SchemaDigest)
}
func (p InitialReceipt) Reached(a BootstrapAction) bool {
	i := slices.Index(initialOrder, a)
	return i >= 0 && p.Sequence > i
}

func (p InitialReceipt) Valid(expected InitialIntent) bool {
	b, d, id := p.Binding, p.Storage, p.Identity
	origin := p.Origin
	origin.Locked = true // historical preflight took place under lock, never a current grant
	if p.Version != 1 || p.Sequence < 1 || p.Sequence > len(initialOrder) || !expected.Valid() || id.Intent != expected ||
		!origin.Valid() || p.Origin.Locked || origin.Intent != expected.Seed || b.Seed != expected.Seed || b.Action != BootstrapHold {
		return false
	}
	if p.Reached(InitialBindServer) {
		if b.KubeSystemUID == "" || id.NodeUID == "" || id.VoterID == 0 || !initialDigestPattern.MatchString(id.ClusterCADigest) {
			return false
		}
	} else if b.KubeSystemUID != "" || id.NodeUID != "" || id.VoterID != 0 || id.ClusterCADigest != "" {
		return false
	}
	switch {
	case p.Reached(BootstrapCreateDB):
		if !id.WireGuard.Bound() {
			return false
		}
	case p.Reached(InitialWireGuard):
		if !id.WireGuard.Pending() {
			return false
		}
	default:
		if id.WireGuard != (InitialWireGuardBinding{}) {
			return false
		}
	}
	if p.Reached(InitialBindStorage) {
		if d.ClusterUID != b.DatabaseUID || d.NodeID != b.Seed.OriginalNodeID || d.SystemID == 0 || d.ClaimUID == "" || d.PVUID == "" || d.VolumeHandle == "" || d.VolumeUID == "" {
			return false
		}
	} else if d != (FirstDatabase{}) {
		return false
	}
	return (b.DatabaseUID != "") == p.Reached(BootstrapRecordDB) &&
		(b.ProjectionUID != "") == p.Reached(BootstrapRecordCR) &&
		(p.ControllerUID != "") == p.Reached(InitialBindController) &&
		((id.MigrationDigest == "" && !p.Reached(BootstrapSeedSQL)) ||
			(p.Reached(BootstrapSeedSQL) && initialDigestPattern.MatchString(id.MigrationDigest)))
}

func InitialOrder() []BootstrapAction { return slices.Clone(initialOrder) }

// NativeStage records historical control transfer only. It never issues
// a lease or permits a controller to begin a new operation.
func (p InitialReceipt) NativeStage() string {
	switch {
	case p.Reached(InitialReady):
		return ReadyInitial
	case p.Reached(InitialClaim):
		return ClaimedInitial
	case p.Reached(BootstrapSeal):
		return SealedInitial
	case p.Reached(InitialBindController):
		return BoundInitial
	}
	return ""
}

// External steps are recorded before submission. Their presence does not
// imply a successful effect. The previous outcome must be reconciled.
func (a BootstrapAction) External() bool {
	switch a {
	case InitialServer, InitialDependencies, InitialWireGuard, BootstrapCreateDB, InitialSchema, BootstrapSeedSQL, BootstrapCreateCR, InitialController:
		return true
	}
	return false
}

func (p InitialReceipt) PendingExternal() BootstrapAction {
	if p.Sequence > 0 && p.Sequence <= len(initialOrder) {
		if a := initialOrder[p.Sequence-1]; a.External() {
			return a
		}
	}
	return BootstrapHold
}
