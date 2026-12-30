package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Test-only restart medium. No new production journal, grant or schema.
// Persist only fixture observations, never consume them as runtime authority.
type restartImage struct {
	read initialRead
	step bootstrapAction
}

var lostReply = errors.New("fixture lost acknowledgement")

func initialSignalFixture(kube string) initialSignalProfile {
	return initialSignalProfile{testSeed().MachineID, kube, clusterbootstrap.K3sPins().ServerExecutable.SHA256,
		"26.04", "13d7355b453c80356176c451d0654fa75b6f2dba2e653af339f1f9a42362acbf"}
}

func (i *restartImage) UnderOwnership(_ context.Context, actor initialActor, decide func(initialRead) bootstrapAction) error {
	r := &i.read
	r.Actor = actor
	i.step = decide(*r)
	o := &r.Bootstrap
	s := o.Origin.Intent
	switch i.step {
	case initialJournal:
		r.Intent = observationPresent
		o.Receipt.Seed = s
	case initialServer:
		r.Server = observationPresent
		r.ServerVerified = true
		o.KubeSystemUID = "kube"
		r.Signal = initialSignalFixture(o.KubeSystemUID)
	case initialBindServer:
		o.Receipt.KubeSystemUID = o.KubeSystemUID
	case initialDependencies:
		r.Dependencies = observationPresent
		r.DependenciesReady = true
		r.WireGuard = initialWireGuardFixture()
		r.WireGuard.Read, r.WireGuard.UID = observationAbsent, ""
	case initialWireGuard:
		r.WireGuard = initialWireGuardFixture()
	case bootstrapCreateDB:
		o.Database = bootstrapObject{observationPresent, s, "db", true}
		// The operator may have created storage before the UID receipt.
		o.Live = initialDatabaseFixture(s)
		o.Live.SchemaVerified = false
	case bootstrapRecordDB:
		o.Receipt.DatabaseUID = o.Database.UID
		o.Live = initialDatabaseFixture(s)
		o.Live.SchemaVerified = false
	case initialBindStorage:
		o.First = o.Live.Identity
	case initialSchema:
		r.SchemaJob = observationPresent
		r.SchemaJobOwned = true
	case bootstrapSeedSQL:
		o.SQL = observationPresent
		o.SQLSeed = s
		o.SQLDatabaseUID = o.First.ClusterUID
		o.Live.PositiveVacancy = false
	case bootstrapCreateCR:
		o.Projection = bootstrapObject{observationPresent, s, "cr", true}
	case bootstrapRecordCR:
		o.Receipt.ProjectionUID = o.Projection.UID
	case initialController:
		r.Controller = bootstrapObject{observationPresent, s, "deployment", true}
	case initialBindController:
		r.ControllerUID = r.Controller.UID
	case bootstrapSeal:
		o.Sealed = true
	case initialClaim:
		o.Claim = observationPresent
		o.Claimed = o.Receipt
	case initialSetup, initialRoles:
		role := nextInitialRole(*r, i.step)
		if role == "" {
			return errors.New("no eligible role")
		}
		r.Roles[role] = initialRole{observationPresent, role, true, true}
	case initialReady, initialUnlock, bootstrapHold:
		return nil
	default:
		return errors.New("unhandled fixture transition")
	}
	return lostReply
}

func initialWireGuardFixture() initialWireGuardBinding {
	return initialWireGuardBinding{Read: observationPresent, PublicDigest: "sha256:6c9fbc6c687acc6e994f10b506d0deb13a18d3c61a761a1c76c24e02763eb88d", UID: "80000000-0000-4000-8000-000000000000"}
}

func setupInputs(name string) initialSetupInputs {
	return initialSetupInputs{Labels: map[string]string{"kubernetes.io/hostname": name, "borealis.io/engine-node": "true", "borealis.io/application-state": "active", "borealis.io/edge-eligible": "true", "borealis.io/scheduler-eligible": "true"},
		NodeReady: true, Schedulable: true, ServicesBound: true, RuntimeMounted: true, AgentStorageBound: true, EdgeTrust: true, AegisPeerTrust: true, WireGuardKeyBound: true}
}

func TestInitialHandoffRestartAtEveryBoundary(t *testing.T) {
	now := time.Unix(100, 0)
	s := testSeed()
	absent := bootstrapObject{Read: observationAbsent}
	image := restartImage{read: initialRead{
		Bootstrap: bootstrapObservation{Origin: verifiedFresh(s), HostLocked: true, OriginalHostVerified: true, SQL: observationAbsent, Claim: observationAbsent, Database: absent, Projection: absent},
		Intent:    observationAbsent, Server: observationAbsent, Dependencies: observationAbsent, SchemaJob: observationAbsent,
		Controller: absent, Current: true, NoConflicts: true, Exclusive: true, LeaseUntil: now.Add(time.Minute),
		Owner: operationOwner{ID: s.OperationID, Holder: "controller", Attempt: 1, Generation: s.Generation}, Roles: map[string]initialRole{},
	}}
	for _, role := range permanentRoles {
		image.read.Roles[role] = initialRole{Read: observationAbsent}
	}
	path := filepath.Join(t.TempDir(), "observed.json")
	restart := func() {
		t.Helper()
		data, err := json.Marshal(image.read)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		image = restartImage{}
		data, err = os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err = json.Unmarshal(data, &image.read); err != nil {
			t.Fatal(err)
		}
	}
	run := func(actor initialActor, want bootstrapAction) {
		t.Helper()
		err := reconcileInitial(context.Background(), actor, &image, func() time.Time { return now })
		effect := want != initialReady && want != initialUnlock && want != bootstrapHold
		if image.step != want || (effect && !errors.Is(err, lostReply)) || (!effect && err != nil) {
			t.Fatalf("%v: got %q want %q err %v", actor, image.step, want, err)
		}
		restart()
	}
	for _, want := range []bootstrapAction{initialJournal, initialServer, initialBindServer, initialDependencies, initialWireGuard, bootstrapCreateDB, bootstrapRecordDB,
		initialBindStorage, initialSchema, bootstrapSeedSQL, bootstrapCreateCR, bootstrapRecordCR, initialController, initialBindController} {
		run(controller, bootstrapHold)
		if want == initialBindServer || want == initialDependencies || want == bootstrapCreateDB {
			proof := image.read.Signal
			for _, change := range []func(*initialSignalProfile){
				func(p *initialSignalProfile) { *p = initialSignalProfile{} },
				func(p *initialSignalProfile) { p.MachineID = "other" },
				func(p *initialSignalProfile) { p.KubeSystemUID = "old" },
				func(p *initialSignalProfile) { p.ServerSHA256 = clusterbootstrap.K3sPins().Binary.SHA256 },
				func(p *initialSignalProfile) { p.Profile = "ubuntu-24.04" },
				func(p *initialSignalProfile) { p.Ubuntu = "24.04" },
				func(p *initialSignalProfile) {
					p.Profile = "a8658e1b5c10afe9dd19b274f5513891ee6477680ecac30eb218017d159c80ca"
				},
			} {
				change(&image.read.Signal)
				run(installer, bootstrapHold)
				image.read.Signal = proof
			}
			other := proof
			other.Profile = "c630a70d68d83a36637fa6f307cd064d458086d9a9dc13f5eadf433f73dcafbf"
			if !other.matches(image.read.Bootstrap) {
				t.Fatal("reviewed packaged profile refused")
			}
			other.Ubuntu, other.Profile = "24.04", "ubuntu-24.04"
			if !other.matches(image.read.Bootstrap) {
				t.Fatal("verified unaffected host refused")
			}
		}
		run(installer, want)
		if want == initialSchema {
			run(installer, bootstrapHold) // cannot submit a second Job with no SQL receipt
			image.read.SchemaCommitted = true
			image.read.Bootstrap.Live.SchemaVerified = true
		}
	}
	run(installer, bootstrapHold) // Deployment created, startup interrupted
	image.read.ControllerStarted = true
	restart() // immediately before seal
	run(installer, bootstrapSeal)
	image.read.ControllerStarted = false
	run(installer, bootstrapHold)
	run(controller, bootstrapHold)
	image.read.ControllerStarted = true
	image.read.Bootstrap.HostLocked = false
	for _, edit := range []func(*initialRead){
		func(r *initialRead) { r.ControllerUID = "foreign" },
		func(r *initialRead) { r.Bootstrap.Claim = observationUnknown },
		func(r *initialRead) { r.Bootstrap.SQLDatabaseUID = "changed" },
		func(r *initialRead) { r.Bootstrap.Projection.InitialFieldsMatch = false },
		func(r *initialRead) { r.Bootstrap.Live.RWSystemID++ },
		func(r *initialRead) { r.Exclusive = false },
		func(r *initialRead) { r.LeaseUntil = now },
		func(r *initialRead) { r.Owner.ID = "stale" },
		func(r *initialRead) { r.Owner.Generation++ },
	} {
		bad := image.read
		bad.Actor = controller
		edit(&bad)
		if initialStep(bad, now) != bootstrapHold {
			t.Fatal("partial ownership allowed")
		}
	}
	image.read.Owner.Holder = "restarted"
	run(controller, initialClaim)
	stale := image.read
	stale.Actor = installer
	stale.Bootstrap.Sealed = false
	stale.Bootstrap.HostLocked = true
	if initialStep(stale, now) != bootstrapHold {
		t.Fatal("stale installer reacquired authority")
	}
	image.read.Controller.InitialFieldsMatch = false
	run(installer, bootstrapHold)
	run(controller, bootstrapHold)
	image.read.NodeName = "first"
	image.read.SetupInputs = setupInputs("other")
	run(controller, bootstrapHold)
	for _, drop := range []func(*initialSetupInputs){
		func(s *initialSetupInputs) { s.Schedulable = false }, func(s *initialSetupInputs) { s.AgentStorageBound = false },
		func(s *initialSetupInputs) { s.AegisPeerTrust = false }, func(s *initialSetupInputs) { s.WireGuardKeyBound = false },
		func(s *initialSetupInputs) { s.EdgeTrust = false }, func(s *initialSetupInputs) { delete(s.Labels, "borealis.io/edge-eligible") },
	} {
		image.read.SetupInputs = setupInputs("first")
		drop(&image.read.SetupInputs)
		run(controller, bootstrapHold)
	}
	image.read.SetupInputs = setupInputs("first")
	for range setupRoles {
		run(controller, initialSetup)
	}
	run(controller, bootstrapHold)
	image.read.Setup = true
	run(controller, initialUnlock)
	for _, role := range setupRoles {
		image.read.Roles[role] = initialRole{Read: observationPresent, UID: role, Owned: true}
		run(controller, bootstrapHold)
		image.read.Roles[role] = initialRole{Read: observationAbsent}
		run(controller, initialSetup)
		run(controller, initialUnlock)
	}
	image.read.Unlocked = true
	run(controller, bootstrapHold)
	image.read.Keys = true
	for range len(permanentRoles) - len(setupRoles) {
		run(controller, initialRoles)
	}
	image.read.Scheduler = true
	image.read.Hosting = true
	image.read.Edge = true
	image.read.WorkerInventory = true
	image.read.NodeName = "first"
	image.read.Sites = []int64{}
	image.read.Routes = []clusterSSHCurrentWorkerRoute{}
	image.read.Serving = map[string]int64{}
	run(controller, bootstrapHold)
	image.read.ControllerReady = true
	run(controller, initialReady)
	image.read.Sites = []int64{23}
	run(controller, bootstrapHold)
	image.read.Routes = []clusterSSHCurrentWorkerRoute{{SiteID: 24, Node: "first", Worker: "worker", PodUID: "pod", Generation: 5}}
	image.read.Serving["pod"] = 5
	run(controller, bootstrapHold)
	image.read.Routes[0].SiteID = 23
	image.read.Serving["pod"] = 4
	run(controller, bootstrapHold)
	image.read.Serving["pod"] = 5
	run(controller, initialReady)
	image.read.Roles["api-backend"] = initialRole{observationPresent, "api-backend", true, false}
	run(controller, bootstrapHold)
	image.read.Roles["api-backend"] = initialRole{observationAbsent, "", false, false}
	image.read.Roles["webui-frontend"] = initialRole{observationPresent, "foreign", false, true}
	run(controller, bootstrapHold)
	image.read.Current = false
	run(controller, bootstrapHold)
}
