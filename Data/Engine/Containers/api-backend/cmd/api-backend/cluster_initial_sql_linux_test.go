package main

import (
	"strings"
	"testing"
	"time"
)

func testSQLInspection() initialSQLRequest {
	s := testSeed()
	s.MachineID = strings.Repeat("b", 32)
	d := "sha256:" + strings.Repeat("1", 64)
	return initialSQLRequest{Intent: initialIntent{Seed: s, Release: "2026.12.1-rc.13", ManifestDigest: d, ProfileDigest: d, SchemaDigest: d},
		Member:  topologyMember{NodeID: s.OriginalNodeID, MachineID: s.MachineID, Name: "test-engine-01", UID: newClusterUUID(), Address: "10.0.0.12", VoterID: 42},
		Storage: firstDatabase{ClusterUID: newClusterUUID(), NodeID: s.OriginalNodeID, ClaimUID: newClusterUUID(), PVUID: newClusterUUID(), VolumeUID: newClusterUUID(), VolumeHandle: "pvc-" + newClusterUUID(), SystemID: 42},
		Primary: "10.42.0.10", Nonce: newClusterUUID(), Action: initialSQLInspect, Attempt: 1, Expires: time.Now().Unix() + 15}
}

func TestInitialSQLIdentity(t *testing.T) {
	q := testSQLInspection()
	if !q.valid(time.Now()) {
		t.Fatal("inspection")
	}
}

func TestProjectedSQLDestination(t *testing.T) {
	good := "postgresql://borealis:fixture@borealis-postgres-rw.borealis:5432/borealis"
	if v, e := initialSQLRouteURL(good); e != nil || v != good+"?sslmode=require" {
		t.Fatal("pinned CNPG uri does not require TLS")
	}
	for _, suffix := range []string{"?sslmode=require", "?sslmode=verify-ca", "?sslmode=verify-full"} {
		if v, e := initialSQLRouteURL(good + suffix); e != nil || v != good+suffix {
			t.Fatal("valid projected key denied")
		}
	}
	for _, bad := range []string{strings.Replace(good, "-rw", "-ro", 1), strings.Replace(good, "-rw.borealis", "-rw.other", 1),
		strings.Replace(good, ".borealis:", ":", 1), strings.Replace(good, ".borealis:", ".borealis.svc.cluster.local:", 1),
		strings.Replace(good, ":5432", "", 1),
		strings.Replace(good, "borealis:fixture", "postgres:fixture", 1), strings.Replace(good, ":5432", ":5433", 1),
		good + "?sslmode=disable", good + "?host=other", good + "?sslmode=require&user=postgres", good + "#fragment", good + "/other",
		"host=postgres-db", strings.Replace(good, "-postgres-rw.borealis", "", 1)} {
		if v, e := initialSQLRouteURL(bad); e == nil || v != "" {
			t.Fatal("unexpected destination accepted")
		}
	}
}

func TestInitialSQLPrivateBinding(t *testing.T) {
	v := testSQLInspection()
	release, manifest, _ := prepareTestDevelopmentCatalog(t, true, v.Intent.Seed.SourceSHA)
	v.Intent.Release, v.Intent.ManifestDigest = release, bootstrapDigest(string(manifest))
	q := newInitialSQL(v.Action, v.Intent, v.Member, v.Storage)
	q.Primary = v.Primary
	t.Setenv("BOREALIS_ENGINE_DEVELOPMENT_CANDIDATES", "")
	if q.Development == "" || !q.valid(time.Now()) {
		t.Fatal("missing self-contained identity")
	}
	for _, mutate := range []func(*initialSQLRequest){
		func(b *initialSQLRequest) { b.Development = "" },
		func(b *initialSQLRequest) { b.Development += " " },
		func(b *initialSQLRequest) { b.Intent.ManifestDigest = b.Intent.SchemaDigest },
		func(b *initialSQLRequest) { b.Intent.Seed.SourceSHA = strings.Repeat("f", 40) },
		func(b *initialSQLRequest) { b.Intent.Release = "dev-" + strings.Repeat("e", 64) },
		func(b *initialSQLRequest) { b.Intent.Release = "2026.12.1-rc.13" },
	} {
		bad := q
		mutate(&bad)
		if bad.valid(time.Now()) {
			t.Fatal("unbound identity accepted")
		}
	}
}
