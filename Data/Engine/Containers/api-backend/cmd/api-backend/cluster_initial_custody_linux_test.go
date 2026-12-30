package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Disk-backed effects simulate distinct infrastructure objects outside the
// actual journal. An O_EXCL collision fails the test rather than hiding replay.
func custodyFixture(t *testing.T, root string) *initialCustody {
	t.Helper()
	return custodyFixtureForRelease(t, root, "fixture")
}

func custodyFixtureForRelease(t *testing.T, root, release string) *initialCustody {
	t.Helper()
	return custodyFixtureForSeed(t, root, release, testSeed())
}

func custodyFixtureForSeed(t *testing.T, root, release string, seed installationSeed) *initialCustody {
	t.Helper()
	path := filepath.Join(root, "host")
	if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
	pin := func(s string) string { return "sha256:" + strings.Repeat(s, 64) }
	intent := initialIntent{Seed: seed, Release: release, ManifestDigest: pin("1"), ProfileDigest: pin("2"), SchemaDigest: pin("3")}
	if clusterSnapshotReleaseRE.MatchString(release) {
		_, raw, err := clusterbootstrap.ReadDevelopmentCatalog(clusterCandidateDirectory(), release, seed.SourceSHA, clusterGitHubRepo())
		if err != nil {
			t.Fatal(err)
		}
		intent.ManifestDigest = bootstrapDigest(string(raw))
	}
	file := func(a bootstrapAction) string { return filepath.Join(root, strings.ReplaceAll(string(a), "/", "_")) }
	read := func(a bootstrapAction) observedResource {
		raw, err := os.ReadFile(file(a))
		if errors.Is(err, os.ErrNotExist) {
			return observationAbsent
		}
		if err != nil || string(raw) != seed.OperationID {
			t.Fatal("invalid fixture effect", a)
		}
		return observationPresent
	}
	c := &initialCustody{Path: path, Intent: intent, Clock: time.Now}
	c.Signal = func(ctx context.Context) (initialSignalProfile, error) {
		v := initialSignalFixture("40000000-0000-4000-8000-000000000000")
		v.MachineID = seed.MachineID
		return v, ctx.Err()
	}
	c.Read = func(ctx context.Context, actor initialActor) (initialRead, initialIdentity, error) {
		absent := bootstrapObject{Read: observationAbsent}
		o := bootstrapObservation{OriginalHostVerified: true, Database: absent, Projection: absent, SQL: read(bootstrapSeedSQL)}
		id := initialIdentity{Intent: intent}
		r := initialRead{Current: true, NoConflicts: true, Controller: absent, Server: read(initialServer), Dependencies: read(initialDependencies), SchemaJob: read(initialSchema)}
		if r.Server == observationAbsent {
			o.Origin = verifiedFresh(seed)
		} else {
			id.VoterID = 1<<63 + 47
			id.NodeUID, id.ClusterCADigest = "80000000-0000-4000-8000-000000000000", pin("4")
			r.ServerVerified, o.KubeSystemUID = true, "40000000-0000-4000-8000-000000000000"
		}
		r.DependenciesReady = r.Dependencies == observationPresent
		if r.DependenciesReady {
			r.WireGuard = initialWireGuardFixture()
			if read(initialWireGuard) == observationAbsent {
				r.WireGuard.Read, r.WireGuard.UID = observationAbsent, ""
			}
		}
		r.SchemaJobOwned = r.SchemaJob == observationPresent
		r.SchemaCommitted = read("migration") == observationPresent
		if r.SchemaCommitted {
			id.MigrationDigest = pin("5")
		}
		if read(bootstrapCreateDB) == observationPresent {
			o.Database = bootstrapObject{observationPresent, seed, "50000000-0000-4000-8000-000000000000", true}
			o.Live = initialDatabaseFixture(seed)
			o.Live.Identity.ClusterUID = o.Database.UID
			o.Live.SchemaVerified = r.SchemaCommitted
			o.Live.PositiveVacancy = o.SQL == observationAbsent
		}
		if o.SQL == observationPresent {
			o.SQLSeed, o.SQLDatabaseUID = seed, "50000000-0000-4000-8000-000000000000"
		}
		if read(bootstrapCreateCR) == observationPresent {
			o.Projection = bootstrapObject{observationPresent, seed, "60000000-0000-4000-8000-000000000000", true}
		}
		if read(initialController) == observationPresent {
			r.Controller = bootstrapObject{observationPresent, seed, "70000000-0000-4000-8000-000000000000", true}
			r.ControllerStarted = read("started") == observationPresent
		}
		if actor == controller {
			r.Exclusive = true
			r.Owner = operationOwner{ID: seed.OperationID, Holder: fmt.Sprint(os.Getpid()), Attempt: 1, Generation: seed.Generation}
			r.LeaseUntil = time.Now().Add(time.Minute)
			r.Roles = map[string]initialRole{}
			for _, name := range permanentRoles {
				role := initialRole{Read: read(bootstrapAction(name))}
				if role.Read == observationPresent {
					role.UID, role.Owned, role.Ready = name, true, true
				}
				r.Roles[name] = role
			}
			r.NodeName = "initial"
			r.SetupInputs = setupInputs(r.NodeName)
			r.Setup = true
			for _, name := range setupRoles {
				r.Setup = r.Setup && r.Roles[name].Ready
			}
			if read("setup-complete") == observationPresent && r.Setup {
				r.Unlocked, r.Keys = true, true
				r.ControllerReady = r.ControllerStarted
				r.WorkerInventory = r.Roles["borealis-operator"].Ready
				r.Scheduler = r.Roles["job-scheduler"].Ready
				r.Hosting = r.Roles["api-backend"].Ready
				r.Edge = r.Roles["traefik-edge"].Ready
				r.Sites = []int64{}
				r.Routes = []clusterSSHCurrentWorkerRoute{}
				r.Serving = map[string]int64{}
			}
		}
		r.Bootstrap = o
		return r, id, nil
	}
	c.Authorize = func(ctx context.Context, actor initialActor, r initialRead) error { return ctx.Err() }
	c.Resolve = func(ctx context.Context, step bootstrapAction, r initialRead) (observedResource, error) {
		if read("still-running") == observationPresent {
			return observationUnknown, nil
		}
		return read(step), nil
	}
	c.Apply = func(ctx context.Context, step bootstrapAction, r initialRead, check func(context.Context) error) error {
		if err := check(ctx); err != nil {
			return err
		}
		f, err := os.OpenFile(file(step), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		_, writeErr := f.WriteString(seed.OperationID)
		syncErr := f.Sync()
		return errors.Join(writeErr, syncErr, f.Close())
	}
	c.Workload = func(ctx context.Context, request clusterbootstrap.InitialWorkload, check func(context.Context) error) error {
		if request.Validate() != nil || request.Cluster != seed.ClusterID || request.ReleaseDigest != intent.ManifestDigest {
			return clusterbootstrap.ErrSessionAuthority
		}
		return c.Apply(ctx, bootstrapAction(request.Role), initialRead{}, check)
	}
	return c
}

func custodySignal(t *testing.T, root, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, name), []byte(testSeed().OperationID), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestInitialCustodyCrash(t *testing.T) {
	ctx := context.Background()
	if dir := os.Getenv("BOREALIS_TEST_INITIAL_RECEIPT"); dir != "" {
		c := custodyFixture(t, dir)
		mode := os.Getenv("BOREALIS_TEST_INITIAL_PHASE")
		actor := installer
		if mode == "claim" {
			actor = controller
		}
		calls := 0
		c.Authorize = func(context.Context, initialActor, initialRead) error {
			calls++
			if mode == "before seal" && calls == 2 {
				os.Exit(62)
			} // pending file synced, not published
			return nil
		}
		if mode == "after create" {
			normal := c.Apply
			c.Apply = func(ctx context.Context, step bootstrapAction, r initialRead, check func(context.Context) error) error {
				if err := normal(ctx, step, r, check); err != nil {
					return err
				}
				os.Exit(62) // effect reached the resource, no return to the journal owner
				return nil
			}
		}
		if err := reconcileInitial(ctx, actor, c, time.Now); err != nil {
			t.Fatal(err)
		}
		if mode == "seal" || mode == "claim" {
			os.Exit(62)
		} // no acknowledgement to parent
		t.Fatal("expected process interruption")
	}
	dir := t.TempDir()
	crash := func(mode string) {
		t.Helper()
		bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(bounded, os.Args[0], "-test.run=^TestInitialCustodyCrash$")
		cmd.Env = []string{"BOREALIS_TEST_INITIAL_RECEIPT=" + dir, "BOREALIS_TEST_INITIAL_PHASE=" + mode, "GORACE=atexit_sleep_ms=0"}
		out, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 62 {
			t.Fatal(err, string(out))
		}
	}
	count := func(n int) {
		t.Helper()
		entries, err := filepath.Glob(filepath.Join(dir, "host", "initial-*.json"))
		if err != nil || len(entries) != n {
			t.Fatalf("receipts %d want %d", len(entries), n)
		}
	}
	advance := func(actor initialActor) {
		t.Helper()
		if err := reconcileInitial(ctx, actor, custodyFixture(t, dir), time.Now); err != nil {
			t.Fatal(err)
		}
	}
	for i, step := range initialOrder {
		if step == bootstrapSeal {
			break
		}
		if step == bootstrapSeedSQL {
			advance(installer)
			count(i) // Job exists, transaction receipt is still missing.
			custodySignal(t, dir, "migration")
		}
		if step.External() {
			crash("after create")
		} else {
			advance(installer)
		}
		count(i + 1)
	}
	c := custodyFixture(t, dir)
	ownership := func(wantSeal, wantClaim, wantComplete bool) {
		t.Helper()
		r, err := clusterbootstrap.InspectInitialReceipt(ctx, c.Path)
		if err != nil || !r.Valid(c.Intent) || r.Reached(bootstrapSeal) != wantSeal || r.Reached(initialClaim) != wantClaim || r.Reached(initialReady) != wantComplete {
			t.Fatal("independent custody read differs from installer handoff", r.Sequence, err)
		}
		x, y, z, err := c.controllerOwnership(ctx, "70000000-0000-4000-8000-000000000000")
		if err != nil || x != wantSeal || y != wantClaim || z != wantComplete {
			t.Fatal(x, y, z, err)
		}
	}
	advance(installer) // controller Deployment exists, startup interrupted
	ownership(false, false, false)
	if err := reconcileInitial(ctx, controller, c, time.Now); !errors.Is(err, clusterbootstrap.ErrSessionAuthority) {
		t.Fatal("premature takeover", err)
	}
	custodySignal(t, dir, "started")
	crash("before seal")
	ownership(false, false, false)
	crash("seal")
	ownership(true, false, false)
	if err := reconcileInitial(ctx, installer, c, time.Now); !errors.Is(err, clusterbootstrap.ErrSessionAuthority) {
		t.Fatal("stale installer", err)
	}
	crash("claim")
	ownership(true, true, false)
	if _, _, _, err := c.controllerOwnership(ctx, "another"); err == nil {
		t.Fatal("foreign controller")
	}
	c.Read = func(context.Context, initialActor) (initialRead, initialIdentity, error) {
		return initialRead{}, initialIdentity{}, errors.New("database down")
	}
	ownership(true, true, false)
	if err := reconcileInitial(ctx, controller, c, time.Now); err == nil {
		t.Fatal("SQL outage granted runtime")
	}
	for range setupRoles {
		advance(controller)
	}
	advance(controller)
	for _, name := range setupRoles {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "job-scheduler")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("pre-unlock scheduler")
	}
	ownership(true, true, false)
	custodySignal(t, dir, "setup-complete")
	for i := len(setupRoles); i < len(permanentRoles); i++ {
		advance(controller)
	}
	// Final SQL activation can lose its process immediately after the host
	// receipt advances. A fresh controller must reprove live readiness.
	activate := custodyFixture(t, dir)
	disrupted := errors.New("interrupted before activation")
	calls := 0
	activate.Complete = func(ctx context.Context, r initialRead, check func(context.Context) error) error {
		if check(ctx) != nil || initialStep(r, time.Now()) != initialReady {
			t.Fatal("unexpected activation")
		}
		calls++
		return disrupted
	}
	if err := reconcileInitial(ctx, controller, activate, time.Now); !errors.Is(err, disrupted) {
		t.Fatal("interruption", err)
	}
	ownership(true, true, true)
	resumed := custodyFixture(t, dir)
	resumed.Complete = activate.Complete
	fresh := resumed.Read
	resumed.Read = func(ctx context.Context, actor initialActor) (initialRead, initialIdentity, error) {
		r, id, err := fresh(ctx, actor)
		r.LeaseUntil = time.Now().Add(-time.Minute)
		return r, id, err
	}
	if err := reconcileInitial(ctx, controller, resumed, time.Now); err != nil || calls != 1 {
		t.Fatal("stale completion", err)
	}
	resumed.Read = fresh
	if err := reconcileInitial(ctx, controller, resumed, time.Now); !errors.Is(err, disrupted) || calls != 2 {
		t.Fatal("lost completion", err)
	}
	advance(controller)
	count(len(initialOrder))
	if err := reconcileInitial(ctx, installer, c, time.Now); !errors.Is(err, clusterbootstrap.ErrSessionAuthority) {
		t.Fatal("stale installer after claim", err)
	}
}

func TestInitialCustodyUncertainEffects(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	c := custodyFixture(t, dir)
	run := func() error { return reconcileInitial(ctx, installer, c, time.Now) }
	observe := c.Read
	for _, mutate := range []func(*initialRead){
		func(r *initialRead) { r.Bootstrap.Origin.NoPredecessor = false },
		func(r *initialRead) { r.Bootstrap.SQL = observationUnknown },
		func(r *initialRead) { r.Bootstrap.SQL = observationPresent },
		func(r *initialRead) { r.Server = observationUnknown },
	} {
		c.Read = func(ctx context.Context, a initialActor) (initialRead, initialIdentity, error) {
			r, id, err := observe(ctx, a)
			mutate(&r)
			return r, id, err
		}
		if err := run(); err != nil {
			t.Fatal(err)
		}
		if entries, _ := filepath.Glob(filepath.Join(c.Path, "initial-*")); len(entries) != 0 {
			t.Fatal("unauthorized initial intent")
		}
	}
	c.Read = observe
	if err := run(); err != nil {
		t.Fatal(err)
	} // create-only initial intent
	normal := c.Apply
	var delayed func(context.Context) error
	c.Apply = func(ctx context.Context, action bootstrapAction, r initialRead, check func(context.Context) error) error {
		if action != initialServer {
			t.Fatal(action)
		}
		if err := run(); !errors.Is(err, clusterbootstrap.ErrMutationBusy) {
			t.Fatal("concurrent installer", err)
		}
		delayed = check
		return clusterbootstrap.ErrMutationUnknown
	}
	if err := run(); !errors.Is(err, clusterbootstrap.ErrMutationUnknown) {
		t.Fatal(err)
	}
	if delayed == nil || delayed(ctx) == nil {
		t.Fatal("expired installer callback")
	}
	c.Apply = normal
	custodySignal(t, dir, "still-running")
	if err := run(); !errors.Is(err, clusterbootstrap.ErrMutationUnknown) {
		t.Fatal("unknown was replayed", err)
	}
	if err := os.Remove(filepath.Join(dir, "still-running")); err != nil {
		t.Fatal(err)
	}
	if err := run(); err != nil {
		t.Fatal("proven absent effect failed", err)
	}
	if err := run(); err != nil {
		t.Fatal("lost server response not adopted", err)
	}
	c.Read = func(ctx context.Context, a initialActor) (initialRead, initialIdentity, error) {
		r, id, err := observe(ctx, a)
		id.VoterID++
		return r, id, err
	}
	if err := run(); !errors.Is(err, clusterbootstrap.ErrSessionAuthority) {
		t.Fatal("server identity drift", err)
	}
	c.Read = observe
	c.Intent.ManifestDigest = c.Intent.ProfileDigest
	if err := run(); !errors.Is(err, clusterbootstrap.ErrMutationJournal) {
		t.Fatal("stale install plan", err)
	}
}

func TestInitialCustodyDelayedInstaller(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	c := custodyFixture(t, dir)
	normal := c.Apply
	var delayed func(context.Context) error
	c.Apply = func(ctx context.Context, a bootstrapAction, r initialRead, check func(context.Context) error) error {
		if a == initialController {
			delayed = check
		}
		return normal(ctx, a, r, check)
	}
	for _, step := range initialOrder {
		if step == initialReady {
			break
		}
		if step == bootstrapSeedSQL {
			custodySignal(t, dir, "migration")
		}
		if step == bootstrapSeal {
			custodySignal(t, dir, "started")
		}
		actor := installer
		if step == initialClaim {
			actor = controller
		}
		if err := reconcileInitial(ctx, actor, c, time.Now); err != nil {
			t.Fatal(step, err)
		}
		if step == bootstrapSeal || step == initialClaim {
			if delayed == nil || delayed(ctx) == nil {
				t.Fatal("retained installer authorized", step)
			}
		}
	}
	// An apparently valid claim must not replace contradictory seal evidence.
	sealed, claimed, _, err := c.controllerOwnership(ctx, "70000000-0000-4000-8000-000000000000")
	if err != nil || !sealed || !claimed {
		t.Fatal(sealed, claimed, err)
	}
	if err := os.WriteFile(filepath.Join(c.Path, fmt.Sprintf("initial-%02d.json", slices.Index(initialOrder, bootstrapSeal)+1)), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := c.controllerOwnership(ctx, "70000000-0000-4000-8000-000000000000"); !errors.Is(err, clusterbootstrap.ErrMutationJournal) {
		t.Fatal("accepted conflicting seal", err)
	}
	if _, err := clusterbootstrap.InspectInitialReceipt(ctx, c.Path); !errors.Is(err, clusterbootstrap.ErrMutationJournal) {
		t.Fatal("independent reader accepted conflicting seal", err)
	}
}

func TestInitialCustodySignalProfile(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	run := func(c *initialCustody) error { return reconcileInitial(ctx, installer, c, time.Now) }
	for _, step := range []bootstrapAction{initialJournal, initialServer, initialBindServer, initialDependencies, initialWireGuard, bootstrapCreateDB} {
		c := custodyFixture(t, dir)
		if step == initialBindServer {
			c.Signal = nil
			if err := run(c); !errors.Is(err, errInitialSignalProfile) {
				t.Fatal("omitted observer", err)
			}
		}
		if step == initialDependencies || step == bootstrapCreateDB {
			observations, observe := 0, c.Signal
			c.Signal = func(ctx context.Context) (initialSignalProfile, error) {
				observations++
				current, err := observe(ctx)
				if observations > 1 {
					current.KubeSystemUID = "changed before effect"
				}
				return current, err
			}
			if err := run(c); !errors.Is(err, errInitialSignalProfile) || !errors.Is(err, clusterbootstrap.ErrMutationUnknown) || observations != 2 {
				t.Fatal(step, "missing pre-dispatch guard", observations, err)
			}
			if _, err := os.Stat(filepath.Join(dir, strings.ReplaceAll(string(step), "/", "_"))); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("unverified effect", step, err)
			}
		}
		// Reopen the protected journal, re-observe the current proof and
		// reconcile the pending effect before any retry.
		if err := run(custodyFixture(t, dir)); err != nil {
			t.Fatal(step, err)
		}
	}
}

func TestInitialCustodyRevokedDispatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := custodyFixture(t, t.TempDir())
	if err := reconcileInitial(ctx, installer, c, time.Now); err != nil {
		t.Fatal(err)
	}
	c.Apply = func(_ context.Context, a bootstrapAction, _ initialRead, check func(context.Context) error) error {
		cancel()
		return check(context.Background())
	}
	if err := reconcileInitial(ctx, installer, c, time.Now); !errors.Is(err, clusterbootstrap.ErrSessionAuthority) ||
		!errors.Is(err, clusterbootstrap.ErrMutationUnknown) {
		t.Fatal("revoked dispatch not held for reconciliation", err)
	}
}

func TestInitialCustodyUntrustedFiles(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"mode", "lock", "symlink", "linked", "bad bytes", "gap", "stale sequence", "foreign journal", "invalid intent", "foreign temporary"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			c := custodyFixture(t, dir)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < 2; i++ {
				must(reconcileInitial(ctx, installer, c, time.Now))
			}
			first, latest := filepath.Join(c.Path, "initial-01.json"), filepath.Join(c.Path, "initial-02.json")
			switch mode {
			case "mode":
				must(os.Chmod(latest, 0644))
			case "lock":
				must(os.Chmod(filepath.Join(c.Path, "mutation.lock"), 0644))
			case "symlink":
				must(os.Rename(latest, filepath.Join(dir, "foreign")))
				must(os.Symlink(filepath.Join(dir, "foreign"), latest))
			case "linked":
				must(os.Link(latest, filepath.Join(dir, "alias")))
			case "bad bytes":
				must(os.WriteFile(latest, []byte("{}"), 0600))
			case "gap":
				must(os.Remove(first))
			case "stale sequence":
				raw, err := os.ReadFile(first)
				must(err)
				must(os.WriteFile(latest, raw, 0600))
			case "invalid intent":
				must(os.WriteFile(first, []byte("{}"), 0600))
			case "foreign temporary":
				must(os.WriteFile(filepath.Join(c.Path, "mutation-next-unknown"), []byte("{}"), 0600))
			case "foreign journal":
				must(os.WriteFile(filepath.Join(c.Path, "mutation.json"), []byte("{}"), 0600))
			}
			if _, _, _, err := c.controllerOwnership(ctx, "70000000-0000-4000-8000-000000000000"); !errors.Is(err, clusterbootstrap.ErrMutationJournal) {
				t.Fatal("untrusted receipt accepted", err)
			}
			if _, err := clusterbootstrap.InspectInitialReceipt(ctx, c.Path); !errors.Is(err, clusterbootstrap.ErrMutationJournal) {
				t.Fatal("independent reader accepted untrusted receipt", err)
			}
		})
	}
}
