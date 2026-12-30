package main

// This models the next observation or conditional step. No installer, API,
// persistence or RBAC changes. There is deliberately no apply/update action.
type bootstrapAction string

const (
	bootstrapHold       bootstrapAction = ""
	bootstrapCreateDB   bootstrapAction = "create borealis/borealis-postgres"
	bootstrapRecordDB   bootstrapAction = "record CNPG UID"
	bootstrapSeedSQL    bootstrapAction = "conditionally seed control transaction"
	bootstrapCreateCR   bootstrapAction = "create borealis/borealis"
	bootstrapRecordCR   bootstrapAction = "record projection UID"
	bootstrapSeal       bootstrapAction = "seal installer journal"
	bootstrapAwaitClaim bootstrapAction = "await controller claim"
	bootstrapController bootstrapAction = "controller owns both resources"
)

type bootstrapDecision struct {
	Seed                                      installationSeed
	DatabaseUID, ProjectionUID, KubeSystemUID string
	Action                                    bootstrapAction
}

// Reads are scoped to the exact GVK, namespace and name. Match the seed
// and initial owned fields on read-back, excluding operator-managed status,
// defaults, heartbeat and resourceVersion. Never match by label alone.
type bootstrapObject struct {
	Read               observedResource
	Seed               installationSeed
	UID                string
	InitialFieldsMatch bool
}

type bootstrapObservation struct {
	Origin                                   freshInstallProof // positively verified and persisted before first-server startup
	First                                    firstDatabase
	Live                                     databaseObservation
	Receipt                                  bootstrapDecision // durable bindings only, never a cached action
	HostLocked, OriginalHostVerified, Sealed bool
	KubeSystemUID                            string
	Database, Projection                     bootstrapObject
	SQL, Claim                               observedResource
	SQLSeed                                  installationSeed
	SQLDatabaseUID                           string
	// Read under the control transaction. A durable ownership transfer is
	// independent of the current controller Pod, generation of its lease or TTL.
	Claimed bootstrapDecision
}

func nextBootstrapStep(o bootstrapObservation) bootstrapDecision {
	r := o.Receipt
	r.Action = bootstrapHold
	if !r.Seed.valid() || r.KubeSystemUID == "" || r.KubeSystemUID != o.KubeSystemUID {
		return r
	}
	matches := func(obj bootstrapObject, uid string) bool {
		return obj.Read == observationPresent && obj.Seed == r.Seed && obj.UID != "" && (uid == "" || uid == obj.UID)
	}
	sqlMatches := o.SQL == observationPresent && o.SQLSeed == r.Seed && r.DatabaseUID != "" && o.SQLDatabaseUID == r.DatabaseUID
	if o.Claim == observationPresent {
		// Even a conflicting or partially observed claim forbids installer work.
		if sqlMatches && r.ProjectionUID != "" && matches(o.Database, r.DatabaseUID) && matches(o.Projection, r.ProjectionUID) &&
			o.Claimed == r {
			r.Action = bootstrapController
		}
		return r
	}
	// Seal is persisted under the original lock BEFORE making the controller
	// eligible to claim both UIDs. Never unseal on lost SQL replies or 404.
	if o.Claim != observationAbsent || o.Claimed != (bootstrapDecision{}) {
		return r
	}
	if o.Sealed {
		if o.Live.matches(o.First, r) && o.Database.InitialFieldsMatch && o.Projection.InitialFieldsMatch && sqlMatches && r.ProjectionUID != "" && matches(o.Database, r.DatabaseUID) && matches(o.Projection, r.ProjectionUID) {
			r.Action = bootstrapAwaitClaim
		}
		return r
	}
	if !o.HostLocked || !o.OriginalHostVerified || !o.Origin.valid() || o.Origin.Intent != r.Seed {
		return r
	}
	emptySQL := o.SQL == observationAbsent && o.SQLSeed == (installationSeed{}) && o.SQLDatabaseUID == ""
	emptyCR := o.Projection == (bootstrapObject{Read: observationAbsent}) && r.ProjectionUID == ""
	if r.DatabaseUID == "" {
		if !emptySQL || !emptyCR || o.First != (firstDatabase{}) {
			return r
		}
		if o.Database == (bootstrapObject{Read: observationAbsent}) {
			r.Action = bootstrapCreateDB
		} else if matches(o.Database, "") && o.Database.InitialFieldsMatch {
			r.Action, r.DatabaseUID = bootstrapRecordDB, o.Database.UID
		}
		return r
	}
	if !matches(o.Database, r.DatabaseUID) || !o.Database.InitialFieldsMatch || !o.Live.matches(o.First, r) {
		return r
	}
	switch {
	case emptySQL && emptyCR && o.Live.PositiveVacancy:
		r.Action = bootstrapSeedSQL
	case !sqlMatches:
		return r
	case emptyCR:
		r.Action = bootstrapCreateCR
	case !matches(o.Projection, r.ProjectionUID) || !o.Projection.InitialFieldsMatch:
		return r
	case r.ProjectionUID == "":
		r.Action, r.ProjectionUID = bootstrapRecordCR, o.Projection.UID
	default:
		r.Action = bootstrapSeal
	}
	return r
}
