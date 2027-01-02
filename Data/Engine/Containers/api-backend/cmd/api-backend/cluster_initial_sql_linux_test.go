package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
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

func TestInitialSQLFinalizingRead(t *testing.T) {
	q := testSQLInspection()
	if protectedBuild {
		q.Intent.SchemaDigest = clusterbootstrap.InitialSchemaDigest()
	}
	q.Action, q.Window, q.Serving = initialSQLReadback, 60, &map[string]int64{}
	d := q.Intent.ManifestDigest
	a := &initialAuthority{initialIntent: q.Intent, Member: q.Member, Storage: q.Storage, Origin: q.origin(newClusterUUID()),
		VoterName: q.Member.Name + "-abc12345", Deployment: newClusterUUID(), Namespace: newClusterUUID(), ClusterDigest: d,
		WireGuard: initialWireGuardBinding{Read: observationPresent, UID: newClusterUUID(), PublicDigest: d}, APIServiceUID: newClusterUUID(),
		WebServiceUID: newClusterUUID(), Bound: d, Images: map[string]string{}}
	for _, role := range permanentRoles {
		a.Images[role] = "borealis-engine/" + role + "@" + d
	}
	q.Authority = a
	q.Controller = &clusterbootstrap.InitialRequest{Action: clusterbootstrap.CompleteInitial, Nonce: newClusterUUID(), Binding: initialDigest(*a),
		Node: q.Member.Name, Deployment: a.Deployment, ControllerPod: newClusterUUID(), Holder: "borealis-cluster-controller-first",
		Container: strings.TrimPrefix(d, "sha256:"), Expires: q.Expires * 1000}
	if !protectedBuild {
		// The ordinary build exposes no schema plan. Even a well-shaped
		// request with a non-empty digest cannot enter this private path.
		if clusterbootstrap.InitialSchemaDigest() != "" || q.valid(time.Now()) {
			t.Fatal("ordinary build admitted private finalization")
		}
		return
	}
	if !q.valid(time.Now()) {
		t.Fatal("invalid finalization fixture")
	}
	pending := initialSQLReply{Request: initialDigest(q), Lease: q.Expires, Census: true, Schema: observationPresent, Member: observationPresent, Migration: q.migrationDigest()}
	settled := initialSQLReply{Request: pending.Request, Enabled: true, Completion: d}
	check := func(q initialSQLRequest, r initialSQLReply, want bool) initialSQLReply {
		t.Helper()
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		v, err := decodeInitialSQLReply(raw, q)
		if (err == nil) != want {
			t.Fatalf("unexpected acceptance %t for %+v", err == nil, r)
		}
		return v
	}
	if v := check(q, pending, true); v.primaryIP != q.Primary || v.Lease != pending.Lease || !v.Census {
		t.Fatal("lost pending proof")
	}
	if v := check(q, settled, true); v.primaryIP != "" || v.Lease != 0 || !v.Enabled {
		t.Fatal("recovered completion conferred authority")
	}
	for _, drift := range []func(*initialSQLReply){
		func(r *initialSQLReply) { r.Lease = time.Now().Unix() },
		func(r *initialSQLReply) { r.Member = observationAbsent },
		func(r *initialSQLReply) { r.Migration = d },
		func(r *initialSQLReply) { r.Completion = d; r.Enabled = true },
	} {
		bad := pending
		drift(&bad)
		check(q, bad, false)
	}
	plain := q
	plain.Controller, plain.Serving, plain.Window = nil, nil, 0
	check(plain, initialSQLReply{Request: initialDigest(plain)}, true)
	pending.Request = initialDigest(plain)
	check(plain, pending, false)
	for _, drift := range []func(*initialSQLRequest){
		func(r *initialSQLRequest) { r.Controller.Action = clusterbootstrap.ClaimInitial },
		func(r *initialSQLRequest) { r.Controller.Binding = d },
		func(r *initialSQLRequest) { r.Controller.Expires-- },
		func(r *initialSQLRequest) { r.Window, r.Serving = 0, nil },
		func(r *initialSQLRequest) { r.Serving = &map[string]int64{newClusterUUID(): 1} },
		func(r *initialSQLRequest) { r.Lease = r.Expires },
	} {
		bad, c := q, *q.Controller
		bad.Controller = &c
		drift(&bad)
		if bad.valid(time.Now()) {
			t.Fatal("accepted changed finalizing scope")
		}
	}
}
