//go:build borealis_c2

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Runs only inside the disposable, network-isolated installed-role fixture.
// Every controller is a new executable. The only inputs are the ordinary
// deployment identity, SQL route and the test Kubernetes TLS transport.
func TestInitialColdControllerPostgres(t *testing.T) {
	dsn := os.Getenv("BOREALIS_TEST_DATABASE_URL")
	if os.Getenv("BOREALIS_TEST_INITIAL_COLD") != "isolated" || dsn != "postgresql://borealis@127.0.0.1:5432/borealis?sslmode=disable" {
		t.Skip("offline installed-role PostgreSQL required")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if mode := os.Getenv("BOREALIS_COLD_CONTROLLER_MODE"); mode != "" {
		coldProcess(t, db, mode)
		return
	}
	if os.Getenv("BOREALIS_TEST_INITIAL_DB") != "isolated" {
		t.Fatal("real offline initializer required")
	}
	exercisePlacementObjects(t, []string{"all"}, func(t *testing.T, _ string, p initialControllerPlan, r initialRead, objects map[string]map[string]any, _ map[string]protectedLaunchTarget) {
		budget := 40 * time.Second
		if os.Getenv("BOREALIS_TEST_VOTER_RENEWALS") == "measure" {
			budget += 40 * time.Second
		}
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		// Dedicated empty fixture. Neither the test process nor the controller
		// prepares or repairs schema before the real packaged helper runs.
		db.SetMaxIdleConns(0)
		var system uint64
		must(db.QueryRowContext(ctx, "SELECT system_identifier::text FROM pg_catalog.pg_control_system()").Scan(&system))
		root := t.TempDir()
		seed := testSeed()
		seed.MachineID = strings.Repeat("a", 32)
		p.member.MachineID = seed.MachineID
		release, _, _ := prepareTestDevelopmentCatalog(t, true, seed.SourceSHA)
		host := custodyFixtureForSeed(t, root, release, seed)
		host.Intent.SchemaDigest = clusterbootstrap.InitialSchemaDigest()
		p.manifestDigest = host.Intent.ManifestDigest
		p.clusterDigest = host.Intent.ProfileDigest
		s := host.Intent.Seed
		f := expansionFence{Installation: s.ClusterID, Operation: s.OperationID, Epoch: 1, System: system, Database: "50000000-0000-4000-8000-000000000000", Projection: "60000000-0000-4000-8000-000000000000"}
		claim, pv, volume := newClusterUUID(), newClusterUUID(), newClusterUUID()
		var plan initialNativePlan
		var migration string
		read := host.Read
		host.Read = func(ctx context.Context, actor initialActor) (initialRead, initialIdentity, error) {
			v, id, err := read(ctx, actor)
			id.Intent = host.Intent
			if id.NodeUID != "" {
				id.NodeUID, id.VoterID = p.member.UID, p.member.VoterID
			}
			if v.Controller.Read == observationPresent {
				v.Controller.UID = p.deploymentUID
			}
			if v.Bootstrap.Live.Identity.SystemID != 0 {
				d := &v.Bootstrap.Live
				d.Identity.SystemID, d.RWSystemID = system, system
				d.Identity.ClaimUID, d.BoundClaimUID, d.Identity.PVUID, d.Identity.VolumeUID = claim, claim, pv, volume
				if actor == installer {
					inspect := newInitialSQL(initialSQLInspect, host.Intent, p.member, d.Identity)
					reply, e := plan.initialize(ctx, inspect, func(c context.Context) error { return c.Err() })
					if e != nil || reply.Member != v.Bootstrap.SQL {
						return v, id, errors.Join(errBootstrapPassive, e)
					}
					migration = reply.Migration
				}
				id.MigrationDigest = migration
				v.SchemaCommitted, d.SchemaVerified = migration != "", migration != ""
			}
			if actor == controller {
				v.NodeName, v.SetupInputs, v.Roles, v.Owner.Holder = r.NodeName, r.SetupInputs, maps.Clone(r.Roles), ""
			}
			return v, id, err
		}
		// The test runner owns the disposable fixture. Neither SQL handles
		// nor URLs are arguments of the native manager.
		facility := &coldControlFixture{t: t, objects: objects}
		calls := map[string]int{}
		var countMu sync.Mutex
		counts := func() map[string]int { countMu.Lock(); defer countMu.Unlock(); return maps.Clone(calls) }
		helper := func(call context.Context, q initialSQLRequest, check func(context.Context) error) (initialSQLReply, error) {
			if check(call) != nil {
				return initialSQLReply{}, errBootstrapPassive
			}
			countMu.Lock()
			calls[q.Action]++
			countMu.Unlock()
			q.Primary = "127.0.0.1"
			execute := func(req initialSQLRequest) (initialSQLReply, error) {
				return runTestInitializer(call, req)
			}
			if q.Action == initialSQLComplete {
				stale := q
				stale.Nonce = newClusterUUID()
				c := *q.Controller
				c.Holder = "borealis-cluster-controller-former"
				stale.Controller = &c
				if !stale.valid(time.Now()) {
					return initialSQLReply{}, errors.New("stale tenure control malformed")
				}
				if _, e := execute(stale); e == nil {
					return initialSQLReply{}, errors.New("wrong lease holder completed")
				}
				foreign := map[string]int64{newClusterUUID(): 1}
				stale = q
				stale.Nonce, stale.Serving = newClusterUUID(), &foreign
				waiting := stale
				waiting.Action, waiting.Probes, waiting.Lease, waiting.Ready = initialSQLTenure, nil, 0, ""
				// A concurrent launch observer holds SHARE until its exact
				// pending-member readback completes. It is not a competing writer.
				overlap := func(probe initialSQLRequest, lock func(context.Context, *sql.Tx) error) (initialSQLReply, error) {
					tx, err := db.BeginTx(call, nil)
					if err != nil {
						return initialSQLReply{}, err
					}
					defer tx.Rollback()
					if err := lock(call, tx); err != nil {
						return initialSQLReply{}, err
					}
					probe.Nonce = newClusterUUID()
					return execute(probe)
				}
				if reply, e := overlap(waiting, lockInitialMembership); e != nil || reply.Lease != q.Lease || reply.Census {
					t.Errorf("compatible pending reader blocked tenure: %v", e)
				}
				readback := waiting
				readback.Action, readback.Serving = initialSQLReadback, &map[string]int64{}
				if reply, e := overlap(readback, lockInitialMembership); e != nil || reply.Enabled || reply.Completion != "" || reply.Lease != q.Lease {
					t.Errorf("pending completion readback under shared custody: %v", e)
				}
				var exit *exec.ExitError
				if _, e := overlap(waiting, lockInitialSeed); !errors.As(e, &exit) || exit.ExitCode() != int(initialDBMembershipLock) {
					t.Errorf("wanted initializer membership lock refusal, got %v", e)
				}
				expired := waiting
				expired.Controller = &c
				if _, e := overlap(expired, lockInitialMembership); !errors.As(e, &exit) || exit.ExitCode() != int(initialDBTenure) {
					t.Errorf("wanted wrong holder refusal, got %v", e)
				}
				waiting.Nonce = newClusterUUID()
				if reply, e := execute(waiting); e != nil || reply.Lease != q.Lease || reply.Census {
					return initialSQLReply{}, errors.New("late Worker suppressed tenure or passed census")
				}
				if !stale.valid(time.Now()) {
					return initialSQLReply{}, errors.New("orphan control malformed")
				}
				if _, e := execute(stale); e == nil {
					return initialSQLReply{}, errors.New("orphaned Worker accepted")
				}
				if _, e := execute(q); e != nil {
					return initialSQLReply{}, e
				}
				// Drop the commit reply and read back from a fresh process
				// without the old Job, lease or completion command.
				read := newInitialSQL(initialSQLReadback, q.Intent, q.Member, q.Storage)
				read.Authority, read.Primary = q.Authority, q.Primary
				got, e := execute(read)
				if e != nil || !got.Enabled || got.Completion != q.Ready {
					return initialSQLReply{}, errors.Join(errBootstrapPassive, e)
				}
				facility.mu.Lock()
				facility.lostCompletion = true
				facility.mu.Unlock()
				return initialSQLReply{}, clusterbootstrap.ErrMutationUnknown
			}
			return execute(q)
		}
		var a initialAuthority
		host.origin = func(ctx context.Context, x initialReceipt, readOnly bool, check func(context.Context) error) error {
			if readOnly {
				if !a.matches(x) {
					return errBootstrapPassive
				}
				q := newInitialSQL(initialSQLReadback, a.initialIntent, a.Member, a.Storage)
				q.Authority = &a
				result, e := helper(ctx, q, check)
				if e != nil || result.Enabled {
					return errors.Join(errBootstrapPassive, e)
				}
				return nil
			}
			a = initialAuthority{initialIntent: host.Intent, Member: p.member, Storage: x.Storage, VoterName: p.member.Name + "-abc12345", APIServiceUID: p.apiServiceUID, WebServiceUID: p.webServiceUID, Origin: f, Deployment: p.deploymentUID, WireGuard: x.Identity.WireGuard, Namespace: x.Binding.KubeSystemUID, ClusterDigest: p.clusterDigest, Images: p.images, Bound: initialDigest(x)}
			if !a.matches(x) {
				return errors.New("invalid origin")
			}
			q := newInitialSQL(initialSQLPublish, a.initialIntent, a.Member, a.Storage)
			q.Authority = &a
			if _, err := helper(ctx, q, check); err != nil {
				return err
			}
			q.Action, q.Nonce = initialSQLReadback, newClusterUUID()
			_, err := helper(ctx, q, check) // lost SQL publication reply
			return err
		}
		plan = initialNativePlan{initializer: helper, osVersion: "Ubuntu 24.04"}
		apply := host.Apply
		host.Apply = func(call context.Context, step bootstrapAction, r initialRead, check func(context.Context) error) error {
			switch step {
			case initialSchema:
				if err := plan.installInitialSchema(call, p.member, host.Intent, r, check); err != nil {
					return err
				}
			case bootstrapSeedSQL:
				if err := plan.seed(call, p.member, host.Intent, r, check); err != nil {
					return err
				}
			case initialController:
				q := newInitialSQL(initialSQLClosure, host.Intent, p.member, r.Bootstrap.First)
				q.Projection = f.Projection
				if _, err := plan.initialize(call, q, check); err != nil {
					return err
				}
			}
			return apply(call, step, r, check)
		}
		for _, step := range initialOrder {
			if step == bootstrapSeal {
				break
			}
			if err := reconcileInitial(ctx, installer, host, host.Clock); err != nil {
				t.Fatal(step, err)
			}
		}
		if counts()[initialSQLSchema] != 1 || counts()[initialSQLSeed] != 1 || migration == "" {
			t.Fatal("fresh schema and seed were not proven exactly once")
		}
		db.SetMaxIdleConns(2)
		if !a.valid() {
			t.Fatal("unbound controller")
		}
		p.probes = func(context.Context, topologyMember) (map[string]any, error) {
			return map[string]any{"startup": "passed", "readiness": "passed", "liveness": "passed", "direct_endpoint": "passed", "service": "passed", "database": "passed", "scheduler": "passed", "agent_path": "passed", "wireguard": "passed"}, nil
		}
		h := protectedFirstBootHost{custody: *host, controller: p, create: host.Workload, clusterDigest: p.clusterDigest}
		h.custody.Workload = nil
		holder, uid := facility.controller()
		ann := map[string]any{expansionClosureKey: expansionWire(f), initialOwnerAnnotation: (initialNativePlan{clusterDigest: a.ClusterDigest}).owner(host.Intent, a.Namespace)}
		objects[expansionProjection] = map[string]any{"kind": "BorealisCluster", "apiVersion": "engine.borealis.io/v1alpha1", "metadata": map[string]any{"uid": f.Projection, "name": "borealis", "namespace": "borealis", "resourceVersion": "11", "annotations": ann}, "spec": map[string]any{"baselineSHA": s.SourceSHA, "activeSize": 1, "desiredSize": 1, "accessMode": "Direct"}}
		server := httptest.NewTLSServer(facility)
		defer server.Close()
		k := &kubernetesAPIClient{baseURL: server.URL, httpClient: server.Client()}
		media := initialHostMedia{intent: host.Intent, images: p.images}
		native := initialNativePlan{kube: k, initializer: helper, clusterDigest: a.ClusterDigest, manifestDigest: a.ManifestDigest}
		member := a.Member
		boot := newClusterUUID()
		ns := sshStorageObject("v1", "Namespace", "", "kube-system")
		clusterSSHStorageMap(ns, "metadata")["uid"] = a.Namespace
		objects["/api/v1/namespaces/kube-system"] = ns
		n := objects["/api/v1/nodes/"+member.Name]
		status := clusterSSHStorageMap(n, "status")
		status["addresses"] = []any{map[string]any{"type": "InternalIP", "address": member.Address}}
		labels := clusterSSHStorageMap(n, "metadata")["labels"].(map[string]string)
		for _, role := range []string{"control-plane", "edge", "scheduler", "postgres-primary"} {
			labels["borealis.io/"+role+"-eligible"] = "true"
		}
		info := clusterSSHStorageMap(status, "nodeInfo")
		info["machineID"], info["bootID"] = member.MachineID, boot
		info["architecture"], info["operatingSystem"], info["kubeletVersion"] = "amd64", "linux", clusterbootstrap.K3sPins().Version
		objects["/api/v1/nodes/"+member.Name] = n
		native.voter = func(ctx context.Context) (clusterbootstrap.K3sJoinedNodeIdentity, string, []byte, error) {
			facility.mu.Lock()
			facility.cost.voters++
			facility.mu.Unlock()
			data, err := json.Marshal(map[string]any{"members": []any{map[string]any{"ID": member.VoterID, "name": a.VoterName, "peerURLs": []string{"https://" + member.Address + ":2380"}, "clientURLs": []string{"https://" + member.Address + ":2379"}}}})
			return clusterbootstrap.K3sJoinedNodeIdentity{Hostname: member.Name, MachineID: member.MachineID, BootID: boot, Address: member.Address, K3sVersion: clusterbootstrap.K3sPins().Version}, a.VoterName, data, err
		}
		foreign := media
		foreign.images = maps.Clone(media.images)
		delete(foreign.images, "api-backend")
		if _, err := h.initialManager(ctx, foreign, native); err == nil {
			t.Fatal("incomplete media admitted")
		}
		beforePassive := counts()
		m, err := h.initialManager(ctx, media, native)
		must(err)
		// Exercise the installed combined tenure and schema observation on
		// first claim. The fixture supplies the physical Pod address and
		// deployment census, never the SQL or migration decision.
		claimHost := h
		claimHost.custody.Read = func(call context.Context, actor initialActor) (initialRead, initialIdentity, error) {
			v, id, err := h.custody.Read(call, actor)
			id.MigrationDigest = ""
			v.SchemaCommitted, v.Bootstrap.Live.SchemaVerified = false, false
			v.primaryIP = "127.0.0.1"
			return v, id, err
		}
		claimHost.controller.verifyRole = func(role string, dep map[string]any) (initialRole, error) {
			d, ok := clusterSSHStorageMetadata(dep, "apps/v1", "Deployment", "borealis")
			if !ok || role != initialControllerRole || d.UID != p.deploymentUID || d.Name != nodeWorkloadDeploymentName(role, p.member.Name) {
				return initialRole{}, errBootstrapPassive
			}
			return initialRole{Read: observationPresent, UID: d.UID, Owned: true}, nil
		}
		claimManager, err := claimHost.initialManager(ctx, media, native)
		must(err)
		other := m.Control
		m.Control = func(call context.Context, q clusterbootstrap.InitialRequest, who clusterbootstrap.InitialCaller, container string, check func(context.Context) error) (clusterbootstrap.InitialAnswer, error) {
			if q.Action == clusterbootstrap.ClaimInitial {
				return claimManager.Control(call, q, who, container, check)
			}
			return other(call, q, who, container, check)
		}
		facility.connect(t, m)
		currentName := p.member.Name
		run := func(mode string) {
			t.Helper()
			facility.takeCost()
			beforeHelper := counts()[initialSQLTenure]
			exe, err := os.Executable()
			must(err)
			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestInitialColdControllerPostgres$")
			cmd.Env = []string{"BOREALIS_ENGINE_DEVELOPMENT_CANDIDATES=" + clusterCandidateDirectory(), "BOREALIS_TEST_INITIAL_COLD=isolated", "BOREALIS_TEST_DATABASE_URL=" + dsn, "GORACE=atexit_sleep_ms=0", "BOREALIS_COLD_CONTROLLER_MODE=" + mode, "BOREALIS_COLD_KUBE=" + server.URL, "BOREALIS_COLD_CA=" + base64.StdEncoding.EncodeToString(server.Certificate().Raw), "BOREALIS_ENGINE_NODE_NAME=" + currentName, "BOREALIS_ENGINE_POD_NAME=" + holder, "BOREALIS_ENGINE_POD_UID=" + uid, "BOREALIS_CLUSTER_CONTROLLER_ID=" + holder, "BOREALIS_ENGINE_SOURCE_SHA=" + s.SourceSHA, "BOREALIS_INSTALLATION_ID=" + s.ClusterID, "BOREALIS_CLUSTER_ACTION_IMAGE=" + p.images["api-backend"]}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s: %v; %s", mode, err, out)
			}
			cost := facility.takeCost()
			t.Logf("fresh controller %s %+v tenure helpers=%d", mode, cost, counts()[initialSQLTenure]-beforeHelper)
			if (mode == "await-unlock" || mode == "await-renew") && beforeHelper != counts()[initialSQLTenure] {
				t.Fatal("idle setup created database Job")
			}
			if strings.HasPrefix(mode, "await-") {
				// Observe, then confirm the native wait. A missing role or a new
				// key report must trigger reconciliation on the very next tick.
				want := 2
				if mode != "await-unlock" && mode != "await-renew" {
					want++
				}
				if cost.jobs != want {
					t.Fatalf("%s dispatched %d Jobs, want %d", mode, cost.jobs, want)
				}
			}
		}
		run("passive")
		if !maps.Equal(beforePassive, counts()) {
			t.Fatal("passive native observation started a SQL helper")
		}
		var leased bool
		must(db.QueryRowContext(ctx, "SELECT EXISTS(SELECT FROM engine.cluster_application_leases)").Scan(&leased))
		if leased {
			t.Fatal("preseal lease")
		}
		custodySignal(t, root, "started")
		// No seal on missing readback, and no second publication after
		// restoring connectivity. A new manager binds only from the journal.
		previousOrigin := host.origin
		host.origin = func(context.Context, initialReceipt, bool, func(context.Context) error) error {
			return errBootstrapPassive
		}
		if err := reconcileInitial(ctx, installer, host, host.Clock); !errors.Is(err, errBootstrapPassive) {
			t.Fatal("unverified seal", err)
		}
		host.origin = previousOrigin
		must(reconcileInitial(ctx, installer, host, host.Clock))
		if counts()[initialSQLPublish] != 1 {
			t.Fatal("republished origin")
		}
		if _, e := h.initialManager(ctx, media, native); e != nil {
			t.Fatal("sealed restart", e)
		}
		for _, field := range []string{"initial_origin", "initial_seed", "expansion_drain"} {
			// Restore the previous value after checking lease acquisition. This test owns the entire disposable database.
			var prior string
			must(db.QueryRowContext(ctx, `SELECT config_json FROM engine.cluster_state WHERE id=1`).Scan(&prior))
			_, e := db.ExecContext(ctx, `UPDATE engine.cluster_state SET config_json=(config_json::jsonb - $1::text)::text WHERE id=1`, field)
			must(e)
			if _, e := a.pendingTenure(ctx, db, holder, true); e == nil {
				t.Fatal("acquired without", field)
			}
			must(db.QueryRowContext(ctx, "SELECT EXISTS(SELECT FROM engine.cluster_application_leases)").Scan(&leased))
			if leased {
				t.Fatal("lease written during provenance mismatch", field)
			}
			_, e = db.ExecContext(ctx, `UPDATE engine.cluster_state SET config_json=$1 WHERE id=1`, prior)
			must(e)
		}
		facility.mu.Lock()
		ann[expansionClosureKey] = initialDigest("stale")
		facility.mu.Unlock()
		if a.pendingProjection(ctx, k) == nil {
			t.Fatal("substituted projection")
		}
		facility.mu.Lock()
		ann[expansionClosureKey] = expansionWire(f)
		facility.mu.Unlock()
		if err := a.pendingProjection(ctx, k); err != nil {
			t.Fatal(err)
		}
		run("lost-claim")
		if err := reconcileInitial(ctx, installer, host, host.Clock); err == nil {
			t.Fatal("stale installer")
		}
		for _, role := range permanentRoles {
			custodySignal(t, root, role)
		}
		run("await-unlock")
		run("await-renew")
		facility.mu.Lock()
		facility.omitSetupEdge = true
		facility.mu.Unlock()
		run("await-repair")
		run("await-key")
		custodySignal(t, root, "setup-complete")
		run("lost-readback")
		var pending bool
		must(db.QueryRowContext(ctx, "SELECT enabled=0 AND NOT(config_json::jsonb ? 'initial_completion') FROM engine.cluster_state WHERE id=1").Scan(&pending))
		if !pending {
			t.Fatal("completion without independent Kubernetes readback")
		}
		// Journal Ready precedes SQL commit. Drive a passive and a delayed
		// request through the same action client and peer-checked manager.
		late := func(action string) clusterbootstrap.InitialAnswer {
			t.Helper()
			plan := p
			plan.podUID = uid
			container, e := plan.callerContainer(ctx, k, holder, s.SourceSHA, false)
			must(e)
			q := clusterbootstrap.InitialRequest{Action: action, Nonce: newClusterUUID(), Binding: initialDigest(a),
				Node: a.Member.Name, Deployment: p.deploymentUID, ControllerPod: uid, Holder: holder, Container: container,
				Expires: time.Now().Add(10 * time.Second).UnixMilli()}
			got, e := a.dispatch(ctx, k, q, p.images["api-backend"])
			must(e)
			return got
		}
		beforePassive = counts()
		atJournal := late(clusterbootstrap.ObserveInitial)
		if atJournal.Stage != clusterbootstrap.FinalizingInitial || len(atJournal.Setup) != 0 || !maps.Equal(beforePassive, counts()) {
			t.Fatal("final native receipt escaped as completed or ran a helper")
		}
		run("lost-completion")
		if after := counts(); after[initialSQLComplete] != 1 || after[initialSQLTenure] != beforePassive[initialSQLTenure] ||
			after[initialSQLReadback] != beforePassive[initialSQLReadback]+1 {
			t.Fatal("finalization requires one combined readback and one completion", beforePassive, after)
		}
		if _, e := h.initialManager(ctx, media, native); e != nil {
			t.Fatal("completion restart", e)
		}
		must(a.completed(ctx, k, db))
		beforePassive = counts()
		atCommit := late(clusterbootstrap.ObserveInitial)
		if atCommit.Stage != clusterbootstrap.FinalizingInitial || atCommit.Receipt != atJournal.Receipt || !maps.Equal(beforePassive, counts()) {
			t.Fatal("passive read inferred SQL commit")
		}
		settled := late(clusterbootstrap.CompleteInitial)
		if settled.Stage != clusterbootstrap.ReadyInitial || settled.Receipt != atJournal.Receipt || len(settled.Setup) != 0 ||
			counts()[initialSQLTenure] != beforePassive[initialSQLTenure] || counts()[initialSQLComplete] != 1 || counts()[initialSQLReadback] != beforePassive[initialSQLReadback]+1 {
			t.Fatal("delayed completion did not reconcile exact SQL and projection")
		}
		exerciseColdReadback(t, ctx, db, a)
		beforeSQL := counts()[initialSQLTenure] + counts()[initialSQLReadback]
		run("voter")
		h.controller.podUID = uid
		b := &coldRuntime{a: a, db: db, k: k, controller: h.controller, holder: holder, revision: s.SourceSHA}
		exerciseVoterRefresh(t, ctx, b, facility, boot)
		// Retain immutable origin while changing the selected deployment and current
		// member. Removing access to the fixture journal is independent of SQL.
		if counts()[initialSQLTenure]+counts()[initialSQLReadback] != beforeSQL {
			t.Fatal("voter refresh crossed SQL helper boundary")
		}
		t.Logf("helper operation counts %v", counts())
		must(os.Rename(host.Path, host.Path+".retained"))
		currentName = "survivor"
		_, err = db.ExecContext(ctx, "UPDATE engine.cluster_nodes SET id=$1,node_name=$2,management_ip='10.10.0.2' WHERE id=$3", newClusterUUID(), currentName, a.Member.NodeID)
		must(err)
		facility.mu.Lock()
		before := facility.calls
		name := nodeWorkloadDeploymentName(initialControllerRole, p.member.Name)
		deployment := objects[maintenanceAPIOwnerPrefix+"deployments/"+name]
		replicas := objects[maintenanceAPIOwnerPrefix+"replicasets/"+name+"-5866b67b66"]
		pod := objects[coldPods+"/"+holder]
		newName := nodeWorkloadDeploymentName(initialControllerRole, currentName)
		newDeployment, newRS := newClusterUUID(), newClusterUUID()
		holder, uid = newName+"-5866b67b66-c8p52", newClusterUUID()
		for _, o := range []map[string]any{deployment, replicas, pod} {
			clusterSSHStorageMap(clusterSSHStorageMap(o, "metadata"), "labels")["borealis.io/engine-node"] = currentName
		}
		clusterSSHStorageMap(pod, "spec")["nodeName"] = currentName
		meta := clusterSSHStorageMap(deployment, "metadata")
		meta["name"], meta["uid"] = newName, newDeployment
		meta = clusterSSHStorageMap(replicas, "metadata")
		meta["name"], meta["uid"] = newName+"-5866b67b66", newRS
		owner := anySlice(meta["ownerReferences"])[0].(map[string]any)
		owner["name"], owner["uid"] = newName, newDeployment
		meta = clusterSSHStorageMap(pod, "metadata")
		meta["name"], meta["uid"] = holder, uid
		owner = anySlice(meta["ownerReferences"])[0].(map[string]any)
		owner["name"], owner["uid"] = newName+"-5866b67b66", newRS
		objects[maintenanceAPIOwnerPrefix+"deployments/"+newName] = deployment
		objects[maintenanceAPIOwnerPrefix+"replicasets/"+newName+"-5866b67b66"] = replicas
		objects[coldPods+"/"+holder] = pod
		facility.mu.Unlock()
		run("successor")
		facility.mu.Lock()
		ann[initialCompletionKey] = initialDigest("foreign")
		facility.mu.Unlock()
		run("mismatch")
		facility.mu.Lock()
		defer facility.mu.Unlock()
		if !facility.lostCompletion || facility.calls != before || !facility.lostClaim || !facility.lostPatch || !facility.lostRead || !facility.handledRead {
			t.Fatal("reused founder or missed uncertainty controls")
		}
	})
}

func coldProcess(t *testing.T, db *sql.DB, mode string) {
	ctx, done := context.WithTimeout(context.Background(), 10*time.Second)
	defer done()
	ca, err := base64.StdEncoding.DecodeString(os.Getenv("BOREALIS_COLD_CA"))
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(ca)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	url := os.Getenv("BOREALIS_COLD_KUBE")
	if !strings.HasPrefix(url, "https://127.0.0.1:") {
		t.Fatal("non-local test authority")
	}
	k := &kubernetesAPIClient{baseURL: url, httpClient: &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}}
	s, w, err := composeColdController(ctx, gatewayConfig{}, db, k)
	if mode == "mismatch" {
		if err == nil {
			t.Fatal("unverified completion accepted")
		}
		return
	}
	if err != nil {
		t.Fatal("compose", err)
	}
	s.pendingDB = db
	s.holder = os.Getenv("BOREALIS_CLUSTER_CONTROLLER_ID")
	c := &clusterController{startup: s, holder: s.holder, now: time.Now, runner: &kubernetesClusterStepRunner{protected: w, kube: s.kube, namespace: "borealis"}}
	if s.completed() != (mode == "successor" || mode == "voter") {
		t.Fatal("unexpected historical stage")
	}
	waiting := strings.HasPrefix(mode, "await-")
	var firstDeadline time.Time
	for i := 0; i < 4; i++ {
		if mode == "await-renew" && i == 2 {
			// Model a current locked report from the selected API. Validate
			// SQL lease continuity with the real fixture database. The short
			// previous action deadline forces renewal without a long sleep.
			pods, e := initialKubeReader(ctx, s.kube).byRole(coldPods, "v1", "Pod", "app.kubernetes.io/name", setupRoles[:])
			if e != nil {
				t.Fatal(e)
			}
			api := pods["api-backend"]
			m := nestedMap(api, "metadata")
			q := protectedObservationRequest{KeyReported: true, Role: "api-backend", Revision: os.Getenv("BOREALIS_ENGINE_SOURCE_SHA"), Installation: os.Getenv("BOREALIS_INSTALLATION_ID"), Challenge: newClusterUUID(),
				Target: protectedLaunchTarget{clusterSSHStorageText(m, "name"), clusterSSHStorageText(m, "uid"), os.Getenv("BOREALIS_ENGINE_NODE_NAME")}, Expires: time.Now().Add(clusterControllerLeaseRenewInterval).UnixMilli()}
			s.apiStatus.record(q, clusterSSHStorageText(nestedMap(api, "status"), "podIP"))
		}
		if mode == "await-key" && i == 2 {
			// A positive status can wake the manager but cannot grant an
			// unlock. The independently observed native fixture stays locked.
			s.apiStatus.record(protectedObservationRequest{Target: protectedLaunchTarget{Node: os.Getenv("BOREALIS_ENGINE_NODE_NAME")}, KeyReported: true, Wire: initialWireGuardFixture(), Expires: time.Now().Add(time.Second * 5).UnixMilli()}, "10.10.0.8")
		}
		if (mode == "await-renew" || mode == "await-key") && i == 1 {
			window := clusterControllerLeaseRenewInterval
			if mode == "await-key" {
				window = 2 * time.Second
			}
			short, cancel := context.WithTimeout(ctx, window)
			firstDeadline, _ = short.Deadline()
			err = c.runOnce(short)
			cancel()
		} else if mode == "await-key" && i == 2 {
			// Hold the next genuine manager response in transit across the
			// preceding Job deadline. The authenticated API must still be
			// able to acquire a new restricted launch on the current lease.
			pods, e := initialKubeReader(ctx, s.kube).byRole(coldPods, "v1", "Pod", "app.kubernetes.io/name", setupRoles[:])
			if e != nil {
				t.Fatal(e)
			}
			meta := nestedMap(pods["api-backend"], "metadata")
			target := protectedLaunchTarget{clusterSSHStorageText(meta, "name"), clusterSSHStorageText(meta, "uid"), os.Getenv("BOREALIS_ENGINE_NODE_NAME")}
			base := s.kube.httpClient.Transport
			checked := false
			s.kube.httpClient.Transport = bootstrapRoundTripper(func(r *http.Request) (*http.Response, error) {
				reply, e := base.RoundTrip(r)
				if e == nil && r.Method == http.MethodPost && r.URL.Path == initialJobPath {
					select {
					case <-time.After(time.Until(firstDeadline)):
					case <-r.Context().Done():
						t.Error("new exchange expired before launch check")
					}
					checked = true
					stage, err := s.stage(ctx)
					if err != nil || !stage.claimed || stage.completed || s.serving(ctx) {
						t.Error("lost restricted custody while awaiting next Job", stage, err)
					}
					call := context.WithValue(ctx, protectedLaunchTarget{}, target)
					launch, err := c.protectedLaunch(call, "api-backend")
					if err != nil || !launch.pendingValid() || launch.Until.After(time.Now().Add(clusterControllerLeaseRenewInterval)) {
						t.Error("restricted launch unavailable during Job readback", err)
					}
					if _, err := c.protectedLaunch(call, "job-scheduler"); err == nil {
						t.Error("pending API authorized unrelated work")
					}
				}
				return reply, e
			})
			err = c.runOnce(ctx)
			s.kube.httpClient.Transport = base
			if !checked {
				t.Fatal("missing manager exchange", err)
			}
		} else if mode == "await-renew" && i == 2 {
			// Let a real, same-custody renewal overtake the placement
			// GET during launch. Its refreshed proof must be checked.
			target := s.apiStatus.last.Load().q.Target
			base := s.kube.httpClient.Transport
			reads := 0
			s.kube.httpClient.Transport = bootstrapRoundTripper(func(r *http.Request) (*http.Response, error) {
				reply, e := base.RoundTrip(r)
				if r.Method == http.MethodGet && r.URL.Path == coldPods+"/"+target.PodName {
					reads++
					if reads == 1 {
						err = c.runOnce(ctx)
					}
				}
				return reply, e
			})
			call := context.WithValue(ctx, protectedLaunchTarget{}, target)
			launch, e := c.protectedLaunch(call, "api-backend")
			s.kube.httpClient.Transport = base
			if e != nil || !launch.pendingValid() || reads != 2 {
				t.Fatal("overlapping API renewal", reads, e, err)
			}
		} else if waiting || mode == "passive" || mode == "lost-claim" || mode == "lost-readback" {
			err = c.runOnce(ctx)
		} else {
			// Stop at the handoff. No ordinary controller duties are authorized.
			err = s.syncInitial(ctx, c)
		}
		if (mode == "lost-claim" || mode == "lost-readback" || mode == "lost-completion") && i == 1 {
			if !errors.Is(err, clusterbootstrap.ErrMutationUnknown) {
				t.Fatal("claim reply", err)
			}
			return
		}
		if err != nil {
			t.Fatal("sync", i, err)
		}
		stage, err := s.stage(ctx)
		if err != nil {
			t.Fatal("stage", err)
		}
		if mode == "passive" {
			if stage.sealed || stage.claimed || stage.completed {
				t.Fatal("unsealed startup became active")
			}
			return
		}
		if waiting {
			if mode == "await-key" && i == 2 {
				s.apiStatus.last.Store(nil)
			}
			if !stage.claimed || stage.completed {
				t.Fatal("premature completion")
			}
			if i == 3 {
				return
			}
		}
		if stage.completed {
			if !s.completed() || !stage.claimed || !stage.sealed {
				t.Fatal("stage")
			}
			if _, err := w.currentRuntimeGrant(); err == nil {
				t.Fatal("historical completion conferred execution")
			}
			return
		}
	}
	t.Fatal("unsettled completion")
}

const coldPods = "/api/v1/namespaces/borealis/pods"

type observationCost struct{ jobs, requests, jobReads, voters int }

func (f *coldControlFixture) takeCost() observationCost {
	f.mu.Lock()
	defer f.mu.Unlock()
	v := f.cost
	f.cost = observationCost{}
	return v
}

type coldControlFixture struct {
	omitSetupEdge                                               bool
	cost                                                        observationCost
	mu                                                          sync.Mutex
	t                                                           *testing.T
	objects                                                     map[string]map[string]any
	job, pod                                                    map[string]any
	client                                                      *http.Client
	token                                                       string
	calls                                                       int
	lostClaim, lostPatch, lostRead, handledRead, lostCompletion bool
}

func (f *coldControlFixture) controller() (string, string) {
	var name, id string
	for _, key := range []string{coldPods, maintenanceAPIOwnerPrefix + "deployments"} {
		obj := copyMap(anySlice(f.objects[key]["items"])[0].(map[string]any))
		meta := clusterSSHStorageMap(obj, "metadata")
		f.objects[key+"/"+cleanText(meta["name"])] = obj
		if key == coldPods {
			obj["apiVersion"], obj["kind"] = "v1", "Pod"
			name, id = cleanText(meta["name"]), cleanText(meta["uid"])
		} else {
			obj["apiVersion"], obj["kind"] = "apps/v1", "Deployment"
		}
	}
	return name, id
}

// Kubernetes and cgroup identity are simulated here. The manager request,
// Unix socket, journal transitions, placement checks and database are real.
func (f *coldControlFixture) connect(t *testing.T, m *clusterbootstrap.InitialManager) {
	path := filepath.Join(t.TempDir(), "native.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	f.token = newClusterUUID()
	m.Peer = func(ctx context.Context, who clusterbootstrap.InitialCaller) (string, func(context.Context) error, func(), error) {
		check := func(ctx context.Context) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			if clusterSSHStorageMap(f.job, "metadata")["uid"] != who.Job || clusterSSHStorageMap(f.pod, "metadata")["uid"] != who.Pod {
				return errBootstrapPassive
			}
			return ctx.Err()
		}
		return strings.Repeat("a", 64), check, func() {}, check(ctx)
	}
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/action" || r.Header.Get("X-Borealis-Node-Manager-Token") != f.token {
			w.WriteHeader(403)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 2049))
		if err != nil {
			t.Error(err)
			return
		}
		answer, err := m.Accept(r.Context(), raw)
		if err != nil {
			f.mu.Lock()
			// Accept masks internal failures at the authenticated boundary.
			if !f.lostRead || f.handledRead && (!f.lostCompletion || !errors.Is(err, clusterbootstrap.ErrSessionAuthority)) {
				t.Error("native control", err)
			}
			f.mu.Unlock()
			w.WriteHeader(409)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "verb": clusterbootstrap.InitialControlVerb, "result": answer})
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	f.client = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}}
}

func (f *coldControlFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	type obj = map[string]any
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	path := r.URL.Path
	f.cost.requests++
	if r.Method == "GET" && (strings.HasPrefix(path, initialJobPath+"/") || strings.HasPrefix(r.URL.Query().Get("labelSelector"), "batch.kubernetes.io/controller-uid=")) {
		f.cost.jobReads++
	}
	if r.Method == "POST" && path == initialJobPath {
		var job obj
		if json.NewDecoder(r.Body).Decode(&job) != nil {
			f.t.Error("invalid job")
			w.WriteHeader(400)
			return
		}
		f.calls++
		f.cost.jobs++
		who := clusterbootstrap.InitialCaller{Job: newClusterUUID(), Pod: newClusterUUID()}
		meta := clusterSSHStorageMap(job, "metadata")
		meta["uid"] = who.Job
		job["status"] = obj{"active": 1}
		spec := clusterSSHStorageMap(clusterSSHStorageMap(clusterSSHStorageMap(job, "spec"), "template"), "spec")
		args := anySlice(anySlice(spec["containers"])[0].(obj)["args"])
		q, err := clusterbootstrap.DecodeInitialRequest(args[1].(string), time.Now())
		if err != nil {
			f.t.Error("invalid request", err)
			w.WriteHeader(400)
			return
		}
		image := anySlice(spec["containers"])[0].(obj)["image"]
		c := obj{"name": "action", "image": image, "imageID": image, "containerID": "containerd://" + strings.Repeat("a", 64), "state": obj{"running": obj{"startedAt": "2026-01-01T00:00:00Z"}}, "restartCount": 0}
		pod := obj{"apiVersion": "v1", "kind": "Pod", "spec": spec, "status": obj{"phase": "Running", "containerStatuses": []any{c}}, "metadata": obj{"namespace": "borealis", "name": cleanText(meta["name"]) + "-pod", "uid": who.Pod, "ownerReferences": []any{obj{"apiVersion": "batch/v1", "kind": "Job", "controller": true, "name": meta["name"], "uid": who.Job}}, "labels": obj{"batch.kubernetes.io/controller-uid": who.Job}}}
		f.job, f.pod = job, pod
		f.mu.Unlock()
		raw, err := clusterbootstrap.RequestInitial(r.Context(), f.client, f.token, q, who)
		f.mu.Lock()
		if err != nil {
			if f.lostRead && q.Action == clusterbootstrap.CompleteInitial {
				f.handledRead = true
			} else {
				f.t.Error(q.Action, err)
			}
			w.WriteHeader(409)
			return
		}
		if q.Action == clusterbootstrap.ClaimInitial && !f.lostClaim {
			f.lostClaim = true
			w.WriteHeader(500)
			return
		}
		c["state"] = obj{"terminated": obj{"exitCode": 0, "message": string(raw), "reason": "Completed"}}
		clusterSSHStorageMap(pod, "status")["phase"] = "Succeeded"
		job["status"] = obj{"succeeded": 1, "conditions": []any{obj{"type": "Complete", "status": "True"}}}
		w.WriteHeader(http.StatusCreated)
		reply(job)
		return
	}
	if r.Method == "PATCH" && path == expansionProjection {
		var patch obj
		meta := clusterSSHStorageMap(f.objects[path], "metadata")
		if json.NewDecoder(r.Body).Decode(&patch) != nil || len(patch) != 1 || clusterSSHStorageMap(patch, "metadata")["uid"] != meta["uid"] || clusterSSHStorageMap(patch, "metadata")["resourceVersion"] != meta["resourceVersion"] || f.lostPatch {
			f.t.Error("unexpected completion patch")
			w.WriteHeader(409)
			return
		}
		clusterSSHStorageMap(meta, "annotations")[initialCompletionKey] = clusterSSHStorageMap(clusterSSHStorageMap(patch, "metadata"), "annotations")[initialCompletionKey]
		meta["resourceVersion"] = "12"
		f.lostPatch = true
		w.WriteHeader(500)
		return
	}
	if r.Method == "GET" && path == expansionProjection && f.lostPatch && !f.lostRead {
		f.lostRead = true
		w.WriteHeader(503)
		return
	}
	if r.Method == "GET" {
		if f.job != nil && path == initialJobPath+"/"+cleanText(clusterSSHStorageMap(f.job, "metadata")["name"]) {
			reply(f.job)
			return
		}
		selector := r.URL.Query().Get("labelSelector")
		if path == coldPods && strings.HasPrefix(selector, "batch.kubernetes.io/controller-uid=") {
			reply(obj{"apiVersion": "v1", "kind": "PodList", "metadata": obj{}, "items": []any{f.pod}})
			return
		}
		if body := f.objects[path]; body != nil {
			if strings.HasSuffix(selector, " in ("+strings.Join(setupRoles[:], ",")+")") {
				body = copyMap(body)
				items := []any{}
				for _, raw := range anySlice(body["items"]) {
					item := raw.(obj)
					role := nestedMap(nestedMap(item, "metadata"), "labels")["app.kubernetes.io/name"]
					if role == "api-backend" || role == "webui-frontend" || role == "traefik-edge" && !f.omitSetupEdge {
						items = append(items, item)
					}
				}
				f.omitSetupEdge = false
				body["items"] = items
			}
			if strings.HasSuffix(selector, " in ("+initialControllerRole+")") {
				body = copyMap(body)
				body["items"] = anySlice(body["items"])[:1]
			}
			reply(body)
			return
		}
	}
	f.t.Errorf("unexpected fixture request %s %s", r.Method, path)
	w.WriteHeader(400)
}

type voterQueries struct {
	*sql.DB
	count int
}

func (v *voterQueries) QueryRowContext(ctx context.Context, stmt string, args ...any) *sql.Row {
	v.count++
	return v.DB.QueryRowContext(ctx, stmt, args...)
}

// The tenure reads and renewal statement use PostgreSQL. Kubernetes and
// the native roster are isolated fixtures. The socket has separate peer tests.
func exerciseVoterRefresh(t *testing.T, ctx context.Context, b *coldRuntime, facility *coldControlFixture, boot string) {
	t.Helper()
	a := b.a
	var completion string
	if err := b.db.QueryRowContext(ctx, "SELECT config_json::jsonb->>'initial_completion' FROM engine.cluster_state WHERE id=1").Scan(&completion); err != nil {
		t.Fatal(err)
	}
	count := &voterQueries{DB: b.db}
	requests := 0
	observe := func(ctx context.Context, q clusterbootstrap.VoterRequest) (clusterbootstrap.VoterObservation, error) {
		requests++
		if !q.Valid(time.Now()) || q.ControllerPod != b.controller.podUID || q.Deployment != a.Deployment || q.Holder != b.holder || q.Completion != completion || q.Release != a.Release || q.Binding != initialDigest(a.initialIntent) {
			t.Fatal("invalid observation binding")
		}
		return clusterbootstrap.VoterObservation{Boot: boot, Roster: clusterbootstrap.K3sMembership{Voting: true, LocalID: a.Member.VoterID, Members: []clusterbootstrap.K3sEtcdMember{{ID: a.Member.VoterID, Name: a.VoterName, Address: a.Member.Address}}}}, ctx.Err()
	}
	e := topologyEvidence{ServingRelease: a.Release}
	sample := func(name string, ticks, want int) {
		t.Helper()
		facility.takeCost()
		prior, reads := requests, count.count
		start := time.Now()
		for range ticks {
			if err := b.refreshVoter(ctx, &e, completion, count, observe); err != nil {
				t.Fatal(name, err)
			}
		}
		cost := facility.takeCost()
		t.Logf("%s ticks=%d %+v native=%d tenure reads=%d elapsed=%v", name, ticks, cost, requests-prior, count.count-reads, time.Since(start))
		if cost.jobs != 0 || cost.voters != 0 || requests-prior != want || count.count-reads != ticks+want || cost.requests != 3*want {
			t.Fatal("unexpected refresh cost")
		}
	}
	sample("fresh voter", 1, 1)
	sample("healthy", 7, 0)
	near := *b.voter.Load()
	near.until = time.Now().Add(clusterControllerLeaseRenewInterval - time.Second)
	b.voter.Store(&near)
	sample("renewal", 1, 1)
	sample("renewed", 1, 0)
	prior := *b.voter.Load()
	prior.owner.Attempt++
	b.voter.Store(&prior)
	sample("changed operation attempt", 1, 1)
	stale := *b.voter.Load()
	stale.release = "dev-" + strings.Repeat("f", 64)
	b.voter.Store(&stale)
	sample("same revision, changed release", 1, 1)
	b.voter.Store(nil)
	if err := b.refreshVoter(ctx, &e, completion, count, func(context.Context, clusterbootstrap.VoterRequest) (clusterbootstrap.VoterObservation, error) {
		return clusterbootstrap.VoterObservation{}, context.DeadlineExceeded
	}); err == nil || b.voter.Load() != nil {
		t.Fatal("lost reply accepted")
	}
	sample("transport restored", 1, 1)
	for _, mode := range []string{"delayed", "expired", "competing", "advanced", "retargeted"} {
		t.Run(mode, func(t *testing.T) {
			tx, err := b.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			b.voter.Store(nil)
			change := func(holder string) {
				_, err := tx.ExecContext(ctx, "UPDATE engine.cluster_application_leases SET holder=$1 WHERE name=$2", holder, clusterControllerLeaseName)
				if err != nil {
					t.Fatal(err)
				}
				_, err = tx.ExecContext(ctx, `INSERT INTO engine.cluster_operation_events(cluster_id,event_type,state,message,details_json,created_at)
 SELECT cluster_id,event_type,state,message,jsonb_set(details_json::jsonb,'{holder}',to_jsonb($1::text))::text,created_at
 FROM engine.cluster_operation_events WHERE event_type='controller_tenure' ORDER BY id DESC LIMIT 1`, holder)
				if err != nil {
					t.Fatal(err)
				}
			}
			if mode == "expired" {
				if _, err = tx.ExecContext(ctx, `UPDATE engine.cluster_operation_events SET created_at=1 WHERE event_type='controller_tenure'`); err != nil {
					t.Fatal(err)
				}
				if _, err = tx.ExecContext(ctx, "UPDATE engine.cluster_application_leases SET updated_at=1,expires_at=2 WHERE name=$1", clusterControllerLeaseName); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "competing" {
				change(b.holder + "-other")
			}
			snapshot := e
			update := mode == "advanced" || mode == "retargeted"
			if update {
				op := clusterControllerOperation{ID: newClusterUUID(), Kind: "engine_update", State: "running", Attempt: 1, CurrentStep: "node:" + a.Member.NodeID + ":inspect_health", TargetRelease: "dev-" + strings.Repeat("c", 64), TargetSHA: strings.Repeat("c", 40)}
				if _, err = tx.ExecContext(ctx, `INSERT INTO engine.cluster_operations(id,kind,state,current_step,attempt,target_release,target_sha,requested_by,payload_json,created_at,updated_at)
 VALUES($1,'engine_update','running',$2,1,$3,$4,'isolated','{}',1,1)`, op.ID, op.CurrentStep, op.TargetRelease, op.TargetSHA); err != nil {
					t.Fatal(err)
				}
				if _, err = tx.ExecContext(ctx, `UPDATE engine.cluster_state SET active_operation_id=$1 WHERE id=1`, op.ID); err != nil {
					t.Fatal(err)
				}
				snapshot.Operation = op
			}
			calls := requests
			err = b.refreshVoter(ctx, &snapshot, completion, tx, func(ctx context.Context, q clusterbootstrap.VoterRequest) (clusterbootstrap.VoterObservation, error) {
				if q.Acquisition != (mode == "expired") {
					t.Fatal("incorrect authority")
				}
				if mode == "delayed" {
					change(b.holder)
				}
				if update {
					field, value := "current_step", "verify_cluster"
					if mode == "retargeted" {
						field, value = "target_sha", strings.Repeat("e", 40)
					}
					if _, err := tx.ExecContext(ctx, "UPDATE engine.cluster_operations SET "+field+"=$1 WHERE id=$2", value, snapshot.Operation.ID); err != nil {
						t.Fatal(err)
					}
				}
				return observe(ctx, q)
			})
			if mode == "expired" {
				v := b.voter.Load()
				if err != nil || v == nil || !v.acquisition || v.applies(v.owner, time.Now().Add(time.Second), time.Now()) || b.sampled.Load() != nil {
					t.Fatal("acquisition scope", err)
				}
			} else if err == nil || b.voter.Load() != nil || mode == "competing" && calls != requests || update && calls+1 != requests {
				t.Fatal("invalid tenure admitted")
			}
		})
	}
	if os.Getenv("BOREALIS_TEST_VOTER_RENEWALS") != "measure" {
		return
	}
	b.voter.Store(nil)
	start := time.Now()
	facility.takeCost()
	reads, n := count.count, requests
	tick := time.NewTicker(clusterControllerLeaseRenewInterval)
	defer tick.Stop()
	for i := 0; i <= 7; i++ {
		if i > 0 {
			select {
			case <-tick.C:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		if err := b.refreshVoter(ctx, &e, completion, count, observe); err != nil {
			t.Fatal("timed sample", err)
		}
		route := controllerLeaseRoute{origin: a.Origin, address: "127.0.0.1", timeline: 1, until: time.Now().Add(clusterControllerLeaseRenewInterval), predecessor: e.CurrentOwner, expires: e.LeaseUntil.Unix()}
		if i == 0 {
			stale := route
			stale.predecessor.Generation++
			if ok, err := stale.acquire(ctx, b.db, b.holder); ok || err != nil {
				t.Fatal("changed generation", err)
			}
		}
		if ok, err := route.acquire(ctx, b.db, b.holder); !ok || err != nil {
			t.Fatal("renewal", err)
		}
	}
	cost := facility.takeCost()
	t.Logf("elapsed=%v renewals=8 %+v native=%d tenure reads=%d", time.Since(start), cost, requests-n, count.count-reads)
	if cost.jobs != 0 || cost.voters != 0 || requests-n < 3 || requests-n > 4 || count.count-reads != 8+requests-n {
		t.Fatal("unexpected timed renewal cost")
	}
}

func TestColdSetupContinuity(t *testing.T) {
	now := time.Now()
	role := "job-scheduler"
	claim := coldInitialReport{container: "controller", apiWitness: "api", until: now.Add(time.Second)}
	claim.reply.Stage = clusterbootstrap.ClaimedInitial
	claim.reply.Receipt = initialDigest("receipt")
	claim.reply.Setup = map[string]string{role: newClusterUUID()}
	for name, change := range map[string]func(*coldInitialReport){
		"expired":        func(r *coldInitialReport) { r.until = now },
		"container":      func(r *coldInitialReport) { r.container = "replaced" },
		"stage":          func(r *coldInitialReport) { r.reply.Stage = clusterbootstrap.SealedInitial },
		"receipt":        func(r *coldInitialReport) { r.reply.Receipt = initialDigest("other") },
		"missing role":   func(r *coldInitialReport) { r.reply.Setup = nil },
		"replaced":       func(r *coldInitialReport) { r.reply.Setup = map[string]string{role: newClusterUUID()} },
		"unlock changed": func(r *coldInitialReport) { r.apiWitness = "other" },
	} {
		next := claim
		change(&next)
		if claim.sameSetup(&next, role, now) {
			t.Error(name)
		}
	}
	if claim.sameSetup(nil, role, now) || claim.sameSetup(&claim, role, claim.until) {
		t.Fatal("missing or expired claim revived")
	}
}
