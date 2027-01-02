package main

import "testing"

func testSeed() installationSeed {
	return installationSeed{ClusterID: "10000000-0000-4000-8000-000000000000", OriginalNodeID: "20000000-0000-4000-8000-000000000001", MachineID: "machine-1",
		SourceSHA: "0123456789abcdef0123456789abcdef01234567", OperationID: "30000000-0000-4000-8000-000000000000", Generation: 1}
}

func TestBootstrapHandoffBoundaries(t *testing.T) {
	s := testSeed()
	absent := bootstrapObject{Read: observationAbsent}
	obs := bootstrapObservation{Origin: verifiedFresh(s), Receipt: bootstrapDecision{Seed: s, KubeSystemUID: "kube"}, HostLocked: true, OriginalHostVerified: true,
		KubeSystemUID: "kube", Database: absent, Projection: absent, SQL: observationAbsent, Claim: observationAbsent}
	want := func(o bootstrapObservation, a bootstrapAction) bootstrapDecision {
		t.Helper()
		d := nextBootstrapStep(o)
		if d.Action != a {
			t.Fatalf("want %q, got %q", a, d.Action)
		}
		d.Action = bootstrapHold
		return d
	}
	want(obs, bootstrapCreateDB)
	for _, edit := range []func(*bootstrapObservation){
		func(o *bootstrapObservation) { o.HostLocked = false },
		func(o *bootstrapObservation) { o.OriginalHostVerified = false },
		func(o *bootstrapObservation) { o.Claim = observationUnknown },
		func(o *bootstrapObservation) { o.SQL = observationUnknown },
		func(o *bootstrapObservation) { o.Database.Read = observationUnknown },
		func(o *bootstrapObservation) { o.Projection.Read = observationUnknown },
		func(o *bootstrapObservation) { o.KubeSystemUID = "another" },
		func(o *bootstrapObservation) { o.Receipt.Seed.OperationID = "" },
	} {
		other := obs
		edit(&other)
		want(other, bootstrapHold)
	}
	// A lost create reply is resolved by an exact read, never another apply.
	obs.Database = bootstrapObject{observationPresent, s, "db", true}
	other := obs
	other.Database.Seed.Generation++
	want(other, bootstrapHold)
	other = obs
	other.Database.InitialFieldsMatch = false
	want(other, bootstrapHold)
	obs.Receipt = want(obs, bootstrapRecordDB)
	want(obs, bootstrapHold)
	obs.Live = initialDatabaseFixture(s)
	obs.First = obs.Live.Identity
	want(obs, bootstrapSeedSQL)
	other = obs
	other.Database = absent
	want(other, bootstrapHold)
	obs.Live.PositiveVacancy = false
	obs.SQL, obs.SQLSeed, obs.SQLDatabaseUID = observationPresent, s, "db"
	want(obs, bootstrapCreateCR)
	other = obs
	other.SQLDatabaseUID = "foreign"
	want(other, bootstrapHold)
	obs.Projection = bootstrapObject{observationPresent, s, "cr", true}
	other = obs
	other.Projection.Seed.MachineID = "foreign"
	want(other, bootstrapHold)
	obs.Receipt = want(obs, bootstrapRecordCR)
	want(obs, bootstrapSeal)
	other = obs
	other.Projection = absent
	want(other, bootstrapHold)
	obs.Sealed = true
	want(obs, bootstrapAwaitClaim)
	other = obs
	other.Claim = observationUnknown
	want(other, bootstrapHold)
	obs.Claim, obs.Claimed = observationPresent, obs.Receipt
	// The controller can already have changed both specs. Even when the
	// host missed the last acknowledgement its entire write set stays empty.
	obs.Database.InitialFieldsMatch, obs.Projection.InitialFieldsMatch = false, false
	obs.HostLocked = false
	want(obs, bootstrapController)
	obs.Sealed = false
	obs.HostLocked = true
	want(obs, bootstrapController)
	other = obs
	other.Receipt.ProjectionUID = ""
	want(other, bootstrapHold)
	other = obs
	other.Claimed.Seed.OperationID = "changed"
	want(other, bootstrapHold)
	other = obs
	other.Database.UID = "replaced"
	want(other, bootstrapHold)
	other = obs
	other.Projection = absent
	want(other, bootstrapHold)
	other = obs
	other.SQL = observationUnknown
	want(other, bootstrapHold)
}
