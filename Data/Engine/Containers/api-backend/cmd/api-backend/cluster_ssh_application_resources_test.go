package main

import (
	"context"
	"encoding/json"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func sshApplicationResourcesFixture(f *sshStorageFixture) {
	for _, name := range clusterSSHApplicationDeployments {
		v := sshStorageObject("apps/v1", "Deployment", "borealis", name)
		v["spec"] = map[string]any{"replicas": 0, "template": map[string]any{"spec": map[string]any{"containers": []any{
			map[string]any{"name": name, "resources": map[string]any{
				"requests": map[string]any{"cpu": "100m", "memory": "64Mi"},
				"limits":   map[string]any{"cpu": "4", "memory": "128Mi"},
			}},
		}}}}
		f.objects[clusterSSHApplicationDeploymentPrefix+name] = v
	}
}

func sshApplicationSpec(f *sshStorageFixture) map[string]any {
	return clusterSSHStorageMap(clusterSSHStorageMap(clusterSSHStorageMap(f.objects[clusterSSHApplicationDeploymentPrefix+"api-backend"], "spec"), "template"), "spec")
}

func sshApplicationResourceValues(t *testing.T) []clusterSSHApplicationResource {
	t.Helper()
	f := &sshStorageFixture{objects: map[string]map[string]any{}}
	sshApplicationResourcesFixture(f)
	values, err := observeClusterSSHApplicationResources(func(path string) (map[string]any, error) { return f.objects[path], nil })
	if err != nil {
		t.Fatal(err)
	}
	return values
}

func TestClusterSSHApplicationResources(t *testing.T) {
	for _, mode := range []string{"valid", "missing template", "wrong identity", "duplicate uid", "missing requests", "missing limit", "request exceeds cap", "CPU precision", "CPU zero", "memory overflow", "unsupported resource", "extra container", "init", "pod resources", "overhead", "runtime class", "claims"} {
		t.Run(mode, func(t *testing.T) {
			f := &sshStorageFixture{objects: map[string]map[string]any{}}
			sshApplicationResourcesFixture(f)
			spec := sshApplicationSpec(f)
			c := spec["containers"].([]any)[0].(map[string]any)
			r := clusterSSHStorageMap(c, "resources")
			switch mode {
			case "missing template":
				delete(f.objects, clusterSSHApplicationDeploymentPrefix+"webui-frontend")
			case "wrong identity":
				clusterSSHStorageMap(f.objects[clusterSSHApplicationDeploymentPrefix+"api-backend"], "metadata")["namespace"] = "other"
			case "duplicate uid":
				clusterSSHStorageMap(f.objects[clusterSSHApplicationDeploymentPrefix+"webui-frontend"], "metadata")["uid"] = clusterSSHStorageMap(f.objects[clusterSSHApplicationDeploymentPrefix+"api-backend"], "metadata")["uid"]
			case "missing requests":
				delete(r, "requests")
			case "missing limit":
				delete(clusterSSHStorageMap(r, "limits"), "cpu")
			case "request exceeds cap":
				clusterSSHStorageMap(r, "requests")["memory"] = "129Mi"
			case "CPU precision":
				clusterSSHStorageMap(r, "requests")["cpu"] = "0.0001"
			case "CPU zero":
				clusterSSHStorageMap(r, "limits")["cpu"] = "0"
			case "memory overflow":
				clusterSSHStorageMap(r, "limits")["memory"] = "9007199254740992"
			case "unsupported resource":
				clusterSSHStorageMap(r, "requests")["nvidia.com/gpu"] = "1"
			case "extra container":
				spec["containers"] = append(spec["containers"].([]any), c)
			case "init":
				spec["initContainers"] = []any{c}
			case "pod resources":
				spec["resources"] = r
			case "overhead":
				spec["overhead"] = map[string]any{"cpu": "1"}
			case "runtime class":
				spec["runtimeClassName"] = "other"
			case "claims":
				spec["resourceClaims"] = []any{map[string]any{"name": "gpu"}}
			}
			values, err := observeClusterSSHApplicationResources(func(path string) (map[string]any, error) {
				if !clusterSSHApplicationDeploymentPathValid(path) {
					t.Fatal("unscoped template read", path)
				}
				return f.objects[path], nil
			})
			if mode != "valid" {
				if err == nil {
					t.Fatal("unsupported demand accepted")
				}
				return
			}
			cpu, memory, ok := clusterSSHApplicationBudget(values)
			if err != nil || !ok || cpu != 800 || memory != 1<<30 {
				t.Fatal("wrong one-per-node subtotal", cpu, memory, err)
			}
			for _, bad := range []string{"", "other", "api-backend/status", "api-backend?watch=true", "../api-backend", "api-backend-candidate"} {
				if clusterSSHApplicationDeploymentPathValid(clusterSSHApplicationDeploymentPrefix + bad) {
					t.Fatal("unscoped template allowed")
				}
			}
		})
	}
}

func TestClusterSSHApplicationResourceQuantitiesAndOverflow(t *testing.T) {
	for value, want := range map[string]uint64{"1": 1000, "0.001": 1, "0.250": 250, "1.234": 1234, "100m": 100, "999999999": 999999999000} {
		if got, ok := clusterSSHWorkloadMilliCPU(value); !ok || got != want {
			t.Fatal(value, got)
		}
	}
	for _, value := range []any{nil, 1, "", "0", "0m", "-1", "01", "1e3", "0.1m", "1.0001", "1 ", "1M", "1000000000"} {
		if _, ok := clusterSSHWorkloadMilliCPU(value); ok {
			t.Fatal("invalid CPU accepted", value)
		}
	}
	for value, want := range map[string]uint64{"1": 1, "1Ki": 1024, "1Mi": 1 << 20, "1Gi": 1 << 30, "1Ti": 1 << 40, "1k": 1000, "1M": 1000000, "1G": 1000000000, "1T": 1000000000000} {
		if got, ok := clusterSSHWorkloadMemory(value); !ok || got != want {
			t.Fatal(value, got)
		}
	}
	for _, value := range []any{nil, 1, "", "0", "1m", "1K", "1g", "1.5Gi", "1e9", "-1", "9007199254740992", "9999999999999999T"} {
		if _, ok := clusterSSHWorkloadMemory(value); ok {
			t.Fatal("invalid memory accepted", value)
		}
	}
	values := sshApplicationResourceValues(t)
	for _, mode := range []string{"missing", "extra", "order", "cpu overflow", "memory overflow", "invalid cap"} {
		v := slices.Clone(values)
		switch mode {
		case "missing":
			v = v[:len(v)-1]
		case "extra":
			v = append(v, v[0])
		case "order":
			v[0], v[1] = v[1], v[0]
		case "cpu overflow":
			v[0].CPURequestMilli, v[0].CPULimitMilli = clusterSSHCapacityLimit, clusterSSHCapacityLimit
		case "memory overflow":
			v[0].MemoryLimitBytes = clusterSSHCapacityLimit
		case "invalid cap":
			v[0].CPULimitMilli = 1
		}
		if _, _, ok := clusterSSHApplicationBudget(v); ok {
			t.Fatal("invalid subtotal", mode)
		}
	}
}

func TestClusterSSHApplicationRendererPlacementParity(t *testing.T) {
	// Follow both callers to the shared replica rule without running reconciliation or kubectl.
	out, err := exec.Command("python3", "-c", `import ast,json,pathlib
p=pathlib.Path('../../../../../../Data/Engine/K3s/cluster/reconcile-node-workloads.py')
t=ast.parse(p.read_text())
v=[ast.literal_eval(n.value) for n in t.body if isinstance(n,ast.Assign) and any(isinstance(x,ast.Name) and x.id=='DEPLOYMENT_SERVICES' for x in n.targets)]
assert len(v)==1
functions={n.name:n for n in t.body if isinstance(n,ast.FunctionDef)}
f=functions['render_node_manifest']
params=[a.arg for a in f.args.args]
def only_call(caller, callee):
    calls=[n for n in ast.walk(caller) if isinstance(n,ast.Call) and isinstance(n.func,ast.Name) and n.func.id==callee]
    assert len(calls)==1, caller.name
    return calls[0]
initial=functions['initial_node_layout']
layout=functions['permanent_layout']
# First-host rendering omits the keyword-only peer. Only a joining member
# can select the candidate branch of the shared permanent layout.
call=only_call(initial,layout.name)
assert len(call.keywords)==1 and call.keywords[0].arg=='direct_ip'
defaults=dict(zip((p.arg for p in layout.args.kwonlyargs),layout.args.kw_defaults))
assert ast.literal_eval(defaults['peer']) is None
writes=[n for n in ast.walk(layout) if isinstance(n,ast.Name) and n.id=='candidate' and isinstance(n.ctx,ast.Store)]
assert len(writes)==1 and any(isinstance(n,ast.Assign) and n.targets==writes
                              and ast.unparse(n.value)=='peer is not None' for n in layout.body)
for caller in (functions['reconcile_one'],layout):
    args=dict(zip(params,only_call(caller,f.name).args))
    assert ast.unparse(args['base'])=='base' and ast.unparse(args['candidate'])=='candidate', caller.name
for caller in (functions['reconcile_one'],initial,layout):
    assert not any(isinstance(n,ast.Subscript) and isinstance(n.ctx,ast.Store) and isinstance(n.slice,ast.Constant) and n.slice.value=='replicas' for n in ast.walk(caller)), caller.name
r=[n.value for n in f.body if isinstance(n,ast.Assign) and any(isinstance(x,ast.Subscript) and isinstance(x.value,ast.Name) and x.value.id=='spec' and isinstance(x.slice,ast.Constant) and x.slice.value=='replicas' for x in n.targets)]
assert len(r)==1 and isinstance(r[0],ast.IfExp)
assert ast.unparse(r[0].test)=='base in HOST_PORT_DEPLOYMENTS and candidate'
assert ast.literal_eval(r[0].body)==0 and ast.literal_eval(r[0].orelse)==1
print(json.dumps(sorted(v[0])))`).CombinedOutput()
	var names []string
	if err != nil || json.Unmarshal(out, &names) != nil || !slices.Equal(names, clusterSSHApplicationDeployments) {
		t.Fatal("renderer deployment inventory drift", err, string(out))
	}
}

func TestClusterSSHTargetApplicationSizing(t *testing.T) {
	for _, mode := range []string{"instance missing", "instance before", "instance after", "instance CPU policy before", "instance CPU policy after", "instance memory fit", "instance cap overcommit", "plugin main missing", "plugin main before", "plugin main after", "plugin main CPU fit", "plugin main memory fit", "plugin main CPU cap overcommit", "plugin main swapped", "plugin registrar missing", "plugin registrar before", "plugin registrar after", "plugin registrar CPU fit", "plugin registrar memory fit", "plugin registrar CPU cap overcommit", "plugin registrar swapped", "plugin liveness missing", "plugin liveness before", "plugin liveness after", "plugin liveness CPU fit", "plugin liveness memory fit", "plugin liveness CPU cap overcommit", "plugin liveness swapped", "snapshotter missing", "snapshotter before", "snapshotter after", "snapshotter CPU fit", "snapshotter memory fit", "snapshotter CPU cap overcommit", "snapshotter role swapped", "snapshotter replicas before", "snapshotter replicas after", "snapshotter observed before", "snapshotter observed after", "resizer missing", "resizer before", "resizer after", "resizer CPU fit", "resizer memory fit", "resizer CPU cap overcommit", "resizer role swapped", "resizer replicas before", "resizer replicas after", "resizer observed before", "resizer observed after", "provisioner missing", "provisioner before", "provisioner after", "provisioner CPU fit", "provisioner memory fit", "provisioner CPU cap overcommit", "provisioner role swapped", "provisioner replicas before", "provisioner replicas after", "provisioner observed before", "provisioner observed after", "attacher missing", "attacher before", "attacher after", "attacher CPU fit", "attacher memory fit", "attacher CPU cap overcommit", "attacher role swapped", "attacher replicas before", "attacher replicas after", "attacher observed before", "attacher observed after", "driver missing", "driver before", "driver after", "driver CPU fit", "driver memory fit", "driver CPU cap overcommit", "driver role swapped", "driver replicas before", "driver replicas after", "driver observed before", "driver observed after", "driver wait missing", "driver wait before", "driver wait after", "driver wait CPU fit", "driver wait memory fit", "driver wait CPU cap overcommit", "expansion", "replacement", "ui missing", "ui before", "ui after", "ui CPU fit", "ui memory fit", "ui CPU cap overcommit", "ui role swapped", "ui replicas before", "ui replicas after", "ui observed before", "ui observed after", "manager missing", "manager role swapped", "manager before", "manager after", "manager CPU fit", "manager memory fit", "manager CPU cap overcommit", "prepull missing", "prepull role swapped", "prepull before", "prepull after", "prepull CPU fit", "prepull memory fit", "prepull CPU cap overcommit", "kube-vip missing", "kube-vip before", "kube-vip after", "kube-vip CPU fit", "kube-vip memory fit", "kube-vip CPU cap overcommit", "kube-vip role swapped", "cainjector missing", "cainjector before", "cainjector after", "cainjector CPU fit", "cainjector memory fit", "cainjector CPU cap overcommit", "cainjector role swapped", "webhook missing", "webhook before", "webhook after", "webhook CPU fit", "webhook memory fit", "webhook CPU cap overcommit", "cert-manager missing", "cert-manager before", "cert-manager after", "cert-manager CPU fit", "cert-manager memory fit", "cert-manager CPU cap overcommit", "snapshot missing", "snapshot before", "snapshot after", "snapshot CPU fit", "snapshot memory fit", "snapshot CPU cap overcommit", "upgrade missing", "upgrade before", "upgrade after", "upgrade CPU fit", "upgrade memory fit", "upgrade CPU cap overcommit", "operator missing", "operator before", "operator after", "operator CPU fit", "operator memory fit", "operator CPU cap overcommit", "census missing", "census before", "census after", "recovery CPU fit", "recovery memory fit", "policy before", "policy after", "sibling CPU", "sibling memory", "workers missing", "workers before", "workers after", "worker CPU fit", "worker memory fit", "worker CPU cap overcommit", "missing", "drift before", "drift after", "postgres missing", "postgres before", "postgres after", "receipt drift", "receipt missing", "receipt malformed", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			f := newSSHNetworkTargetsFixture(t, mode == "replacement", "peer")
			values := sshApplicationResourceValues(t)
			for i := range values {
				values[i].CPURequestMilli = 1750
				values[i].MemoryLimitBytes = 7 << 29
			}
			// Preserve the exact 32-GiB fit after the separately specified
			// 7.5-GB OS/K3s/headroom policy charge. Spread the reduction so
			// each synthetic workload still has a valid request/cap envelope.
			for i := 2; i < 6; i++ {
				values[i].MemoryLimitBytes -= 7_500_000_000 / 4
			}
			operator := sshCNPGResourceValue(t)
			upgrade := sshSystemUpgradeResourceValue(t)
			ui := sshLonghornUIResourceValue(t)
			instance := sshInstanceResourceValue()
			values[1].MemoryLimitBytes -= instance.MemoryLimitBytes
			plugin := sshLonghornPluginResourceValue(t)
			values[1].CPURequestMilli -= 95
			values[1].MemoryLimitBytes -= 168 << 20
			snapshotter := sshLonghornSnapshotterResourceValue(t)
			values[0].CPURequestMilli -= 240
			// Preserve exact total fit without exhausting the first application envelope.
			values[1].MemoryLimitBytes -= 576 << 20
			resizer := sshLonghornResizerResourceValue(t)
			values[0].CPURequestMilli -= 200
			values[0].MemoryLimitBytes -= 480 << 20
			provisioner := sshLonghornProvisionerResourceValue(t)
			values[0].CPURequestMilli -= 160
			values[0].MemoryLimitBytes -= 384 << 20
			attacher := sshLonghornAttacherResourceValue(t)
			values[0].CPURequestMilli -= 120
			values[0].MemoryLimitBytes -= 288 << 20
			driver := sshLonghornDriverResourceValue(t)
			values[0].CPURequestMilli -= 50
			values[0].MemoryLimitBytes -= 112 << 20
			values[0].CPURequestMilli -= 45
			values[0].MemoryLimitBytes -= 120 << 20
			manager := sshLonghornManagerResourceValue(t)
			values[0].CPURequestMilli -= 155
			values[0].MemoryLimitBytes -= 216 << 20
			kubeVIP := sshKubeVIPResourceValue(t)
			values[0].CPURequestMilli -= 25
			values[0].MemoryLimitBytes -= 128 << 20
			cainjector := sshCertManagerResourceValue(t, "cert-manager-cainjector")
			values[0].CPURequestMilli -= 60
			values[0].MemoryLimitBytes -= 144 << 20
			webhook := sshCertManagerResourceValue(t, "cert-manager-webhook")
			values[0].CPURequestMilli -= 40
			values[0].MemoryLimitBytes -= 96 << 20
			certManager := sshCertManagerResourceValue(t, "cert-manager")
			values[0].CPURequestMilli -= 100
			values[0].MemoryLimitBytes -= 128 << 20
			snapshotResources := sshSnapshotResourceValue(t)
			values[0].CPURequestMilli -= 40
			values[0].MemoryLimitBytes -= 256 << 20
			values[0].CPURequestMilli -= 100
			values[0].MemoryLimitBytes -= 128 << 20
			values[0].CPURequestMilli -= 200
			values[0].MemoryLimitBytes -= 400 << 20
			workers := []clusterSSHSiteWorkerResource{sshSiteWorkerResourceValue(f.a.Source.Members[0].Name)}
			values[0].CPURequestMilli -= workers[0].Resources.CPURequestMilli
			values[0].MemoryLimitBytes -= workers[0].Resources.MemoryLimitBytes
			// Preserve exact fit with the producer's whole candidate cohort.
			values[0].CPURequestMilli -= workers[0].Resources.CPURequestMilli
			values[0].MemoryLimitBytes -= workers[0].Resources.MemoryLimitBytes
			// Retain the exact same 16-CPU/32-GiB boundary with three declared
			// copies of ordinary applications. Put integer division remainders
			// in the single-copy WireGuard envelope; no fit assertion changes.
			for i := range values {
				if values[i].Name == "traefik-edge" || values[i].Name == "wireguard-tunnel" {
					continue
				}
				values[7].CPURequestMilli += values[i].CPURequestMilli % 3
				values[7].MemoryLimitBytes += values[i].MemoryLimitBytes % 3
				values[i].CPURequestMilli /= 3
				values[i].MemoryLimitBytes /= 3
			}
			if _, _, valid := clusterSSHApplicationBudget(values); !valid {
				t.Fatal("invalid baseline application bounds")
			}
			f.hostWire = func(i int, wire string) string {
				if i == 1 && mode == "sibling CPU" {
					return strings.Replace(wire, "cpu_count=16", "cpu_count=15", 1)
				}
				if i == 1 && mode == "sibling memory" {
					return strings.Replace(wire, "memory_kib=33554432", "memory_kib=33554431", 1)
				}
				return wire
			}
			postgres := sshPostgresResourceValue(t)
			postgres.CPURequestMilli = 2000
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			settings := sshPreparationRuntimeFixture()
			settings["BOREALIS_POSTGRES_DB_MEMORY_LIMIT"] = "4g"
			reads, consumed := 0, false
			source := func(context.Context) (clusterSSHPreparationSnapshot, error) {
				reads++
				switch mode {
				case "instance missing":
					instance = clusterSSHInstanceManagerResources{}
				case "instance before", "instance after":
					if (mode == "instance before" && reads == 2) || (mode == "instance after" && consumed) {
						instance.MemoryLimitBytes++
					}
				case "instance CPU policy before", "instance CPU policy after":
					if (mode == "instance CPU policy before" && reads == 2) || (mode == "instance CPU policy after" && consumed) {
						instance.CPUPercentage = "13"
					}
				case "instance memory fit":
					instance.MemoryLimitBytes++
				case "instance cap overcommit":
					instance.CPULimitMilli = 64000
				}
				if mode == "manager missing" {
					manager.Manager = clusterSSHApplicationResource{}
				}
				if mode == "manager role swapped" {
					manager.Manager.Name = "postgres"
				}
				if (mode == "manager before" && reads == 2) || (mode == "manager after" && consumed) {
					manager.Manager.CPULimitMilli++
				}
				if mode == "manager CPU fit" {
					manager.Manager.CPURequestMilli++
				}
				if mode == "manager memory fit" {
					manager.Manager.MemoryLimitBytes++
				}
				if mode == "manager CPU cap overcommit" {
					manager.Manager.CPULimitMilli = 64000
				}

				if mode == "driver missing" {
					driver = clusterSSHLonghornDriverResources{}
				}
				if mode == "driver role swapped" {
					driver.Main.Name = "longhorn-manager"
				}
				if (mode == "driver before" && reads == 2) || (mode == "driver after" && consumed) {
					driver.Main.CPULimitMilli++
				}
				if (mode == "driver replicas before" && reads == 2) || (mode == "driver replicas after" && consumed) {
					driver.Replicas++
				}
				if (mode == "driver observed before" && reads == 2) || (mode == "driver observed after" && consumed) {
					driver.Observed++
				}
				if mode == "driver CPU fit" {
					driver.Main.CPURequestMilli++
				}
				if mode == "driver memory fit" {
					driver.Main.MemoryLimitBytes++
				}
				if mode == "driver CPU cap overcommit" {
					driver.Main.CPULimitMilli = 64000
				}
				if mode == "driver wait missing" {
					driver.Wait = clusterSSHApplicationResource{}
				}
				if mode == "driver wait before" && reads == 2 || mode == "driver wait after" && consumed {
					driver.Wait.CPULimitMilli++
				}
				if mode == "driver wait CPU fit" {
					driver.Wait.CPURequestMilli = driver.Main.CPURequestMilli + 1
				}
				if mode == "driver wait memory fit" {
					driver.Wait.MemoryLimitBytes = driver.Main.MemoryLimitBytes + 1
				}
				if mode == "driver wait CPU cap overcommit" {
					driver.Wait.CPULimitMilli = 64000
				}

				for _, role := range []struct {
					name  string
					value *clusterSSHApplicationResource
				}{
					{"main", &plugin.Plugin}, {"registrar", &plugin.Registrar}, {"liveness", &plugin.Liveness},
				} {
					prefix := "plugin " + role.name + " "
					if mode == prefix+"missing" {
						*role.value = clusterSSHApplicationResource{}
					}
					if mode == prefix+"swapped" {
						role.value.Name = "csi-attacher"
					}
					if (mode == prefix+"before" && reads == 2) || (mode == prefix+"after" && consumed) {
						role.value.CPULimitMilli++
					}
					if mode == prefix+"CPU fit" {
						role.value.CPURequestMilli++
					}
					if mode == prefix+"memory fit" {
						role.value.MemoryLimitBytes++
					}
					if mode == prefix+"CPU cap overcommit" {
						role.value.CPULimitMilli = 64000
					}
				}

				if mode == "snapshotter missing" {
					snapshotter = clusterSSHLonghornSnapshotterResources{}
				}
				if mode == "snapshotter role swapped" {
					snapshotter.Envelope.Name = "longhorn-manager"
				}
				if (mode == "snapshotter before" && reads == 2) || (mode == "snapshotter after" && consumed) {
					snapshotter.Envelope.CPULimitMilli++
				}
				if (mode == "snapshotter replicas before" && reads == 2) || (mode == "snapshotter replicas after" && consumed) {
					snapshotter.Replicas++
				}
				if (mode == "snapshotter observed before" && reads == 2) || (mode == "snapshotter observed after" && consumed) {
					snapshotter.Observed++
				}
				if mode == "snapshotter CPU fit" {
					snapshotter.Envelope.CPURequestMilli++
				}
				if mode == "snapshotter memory fit" {
					snapshotter.Envelope.MemoryLimitBytes++
				}
				if mode == "snapshotter CPU cap overcommit" {
					snapshotter.Envelope.CPULimitMilli = 64000
				}

				if mode == "resizer missing" {
					resizer = clusterSSHLonghornResizerResources{}
				}
				if mode == "resizer role swapped" {
					resizer.Envelope.Name = "longhorn-manager"
				}
				if (mode == "resizer before" && reads == 2) || (mode == "resizer after" && consumed) {
					resizer.Envelope.CPULimitMilli++
				}
				if (mode == "resizer replicas before" && reads == 2) || (mode == "resizer replicas after" && consumed) {
					resizer.Replicas++
				}
				if (mode == "resizer observed before" && reads == 2) || (mode == "resizer observed after" && consumed) {
					resizer.Observed++
				}
				if mode == "resizer CPU fit" {
					resizer.Envelope.CPURequestMilli++
				}
				if mode == "resizer memory fit" {
					resizer.Envelope.MemoryLimitBytes++
				}
				if mode == "resizer CPU cap overcommit" {
					resizer.Envelope.CPULimitMilli = 64000
				}

				if mode == "provisioner missing" {
					provisioner = clusterSSHLonghornProvisionerResources{}
				}
				if mode == "provisioner role swapped" {
					provisioner.Envelope.Name = "longhorn-manager"
				}
				if (mode == "provisioner before" && reads == 2) || (mode == "provisioner after" && consumed) {
					provisioner.Envelope.CPULimitMilli++
				}
				if (mode == "provisioner replicas before" && reads == 2) || (mode == "provisioner replicas after" && consumed) {
					provisioner.Replicas++
				}
				if (mode == "provisioner observed before" && reads == 2) || (mode == "provisioner observed after" && consumed) {
					provisioner.Observed++
				}
				if mode == "provisioner CPU fit" {
					provisioner.Envelope.CPURequestMilli++
				}
				if mode == "provisioner memory fit" {
					provisioner.Envelope.MemoryLimitBytes++
				}
				if mode == "provisioner CPU cap overcommit" {
					provisioner.Envelope.CPULimitMilli = 64000
				}

				if mode == "attacher missing" {
					attacher = clusterSSHLonghornAttacherResources{}
				}
				if mode == "attacher role swapped" {
					attacher.Envelope.Name = "longhorn-manager"
				}
				if (mode == "attacher before" && reads == 2) || (mode == "attacher after" && consumed) {
					attacher.Envelope.CPULimitMilli++
				}
				if (mode == "attacher replicas before" && reads == 2) || (mode == "attacher replicas after" && consumed) {
					attacher.Replicas++
				}
				if (mode == "attacher observed before" && reads == 2) || (mode == "attacher observed after" && consumed) {
					attacher.Observed++
				}
				if mode == "attacher CPU fit" {
					attacher.Envelope.CPURequestMilli++
				}
				if mode == "attacher memory fit" {
					attacher.Envelope.MemoryLimitBytes++
				}
				if mode == "attacher CPU cap overcommit" {
					attacher.Envelope.CPULimitMilli = 64000
				}

				if mode == "ui missing" {
					ui = clusterSSHLonghornUIResources{}
				}
				if mode == "ui role swapped" {
					ui.Envelope.Name = "longhorn-manager"
				}
				if (mode == "ui before" && reads == 2) || (mode == "ui after" && consumed) {
					ui.Envelope.CPULimitMilli++
				}
				if (mode == "ui replicas before" && reads == 2) || (mode == "ui replicas after" && consumed) {
					ui.Replicas++
				}
				if (mode == "ui observed before" && reads == 2) || (mode == "ui observed after" && consumed) {
					ui.Observed++
				}
				if mode == "ui CPU fit" {
					ui.Envelope.CPURequestMilli++
				}
				if mode == "ui memory fit" {
					ui.Envelope.MemoryLimitBytes++
				}
				if mode == "ui CPU cap overcommit" {
					ui.Envelope.CPULimitMilli = 64000
				}

				if mode == "prepull missing" {
					manager.PrePull = clusterSSHApplicationResource{}
				}
				if mode == "prepull role swapped" {
					manager.PrePull.Name = "postgres"
				}
				if (mode == "prepull before" && reads == 2) || (mode == "prepull after" && consumed) {
					manager.PrePull.CPULimitMilli++
				}
				if mode == "prepull CPU fit" {
					manager.PrePull.CPURequestMilli++
				}
				if mode == "prepull memory fit" {
					manager.PrePull.MemoryLimitBytes++
				}
				if mode == "prepull CPU cap overcommit" {
					manager.PrePull.CPULimitMilli = 64000
				}

				if mode == "kube-vip missing" {
					kubeVIP = clusterSSHApplicationResource{}
				}
				if mode == "kube-vip role swapped" {
					kubeVIP.Name = "postgres"
				}
				if (mode == "kube-vip before" && reads == 2) || (mode == "kube-vip after" && consumed) {
					kubeVIP.CPULimitMilli++
				}
				if mode == "kube-vip CPU fit" {
					kubeVIP.CPURequestMilli++
				}
				if mode == "kube-vip memory fit" {
					kubeVIP.MemoryLimitBytes++
				}
				if mode == "kube-vip CPU cap overcommit" {
					kubeVIP.CPULimitMilli = 64000
				}
				if mode == "cainjector missing" {
					cainjector = clusterSSHCertManagerResources{}
				}
				if (mode == "cainjector before" && reads == 2) || (mode == "cainjector after" && consumed) {
					cainjector.Envelope.CPULimitMilli++
				}
				if mode == "cainjector CPU fit" {
					cainjector.Envelope.CPURequestMilli = 31
				}
				if mode == "cainjector memory fit" {
					cainjector.Envelope.MemoryLimitBytes++
				}
				if mode == "cainjector CPU cap overcommit" {
					cainjector.Envelope.CPULimitMilli = 64000
				}
				if mode == "cainjector role swapped" {
					cainjector = webhook
				}
				if mode == "webhook missing" {
					webhook = clusterSSHCertManagerResources{}
				}
				if (mode == "webhook before" && reads == 2) || (mode == "webhook after" && consumed) {
					webhook.Envelope.CPULimitMilli++
				}
				if mode == "webhook CPU fit" {
					webhook.Envelope.CPURequestMilli = 21
				}
				if mode == "webhook memory fit" {
					webhook.Envelope.MemoryLimitBytes++
				}
				if mode == "webhook CPU cap overcommit" {
					webhook.Envelope.CPULimitMilli = 64000
				}
				if mode == "cert-manager missing" {
					certManager = clusterSSHCertManagerResources{}
				}
				if (mode == "cert-manager before" && reads == 2) || (mode == "cert-manager after" && consumed) {
					certManager.Envelope.CPULimitMilli++
				}
				if mode == "cert-manager CPU fit" {
					certManager.Envelope.CPURequestMilli = 51
				}
				if mode == "cert-manager memory fit" {
					certManager.Envelope.MemoryLimitBytes++
				}
				if mode == "cert-manager CPU cap overcommit" {
					certManager.Envelope.CPULimitMilli = 64000
				}
				if mode == "snapshot missing" {
					snapshotResources = clusterSSHSnapshotResources{}
				}
				if (mode == "snapshot before" && reads == 2) || (mode == "snapshot after" && consumed) {
					snapshotResources.Envelope.CPULimitMilli++
				}
				if mode == "snapshot CPU fit" {
					snapshotResources.Envelope.CPURequestMilli = 21
				}
				if mode == "snapshot memory fit" {
					snapshotResources.Envelope.MemoryLimitBytes++
				}
				if mode == "snapshot CPU cap overcommit" {
					snapshotResources.Envelope.CPULimitMilli = 64000
				}
				if mode == "upgrade missing" {
					upgrade = clusterSSHSystemUpgradeResources{}
				}
				if (mode == "upgrade before" && reads == 2) || (mode == "upgrade after" && consumed) {
					upgrade.Envelope.CPULimitMilli++
				}
				if mode == "upgrade CPU fit" {
					upgrade.Envelope.CPURequestMilli = 101
				}
				if mode == "upgrade memory fit" {
					upgrade.Envelope.MemoryLimitBytes++
				}
				if mode == "upgrade CPU cap overcommit" {
					upgrade.Envelope.CPULimitMilli = 64000
				}
				if mode == "operator missing" {
					operator = clusterSSHCNPGOperatorResources{}
				}
				if (mode == "operator before" && reads == 2) || (mode == "operator after" && consumed) {
					operator.Envelope.CPULimitMilli++
				}
				if mode == "operator CPU fit" {
					operator.Envelope.CPURequestMilli = 101
					operator.Envelope.CPULimitMilli = 101
				}
				if mode == "operator CPU cap overcommit" {
					operator.Envelope.CPULimitMilli = 64000
				}
				if mode == "operator memory fit" {
					operator.Envelope.MemoryLimitBytes = (200 << 20) + 1
				}

				e, err := buildClusterSSHPreparationExpected(f.a.Cohort, f.a.Source, f.a.Lease, f.a.Baseline, f.a.K3sVersion, f.sources[0].PodCIDR, f.sources[0].ServiceCIDR)
				if (mode == "drift before" && reads == 2) || (mode == "drift after" && consumed) {
					values[0].CPULimitMilli = 5000
				}
				if (mode == "postgres before" && reads == 2) || (mode == "postgres after" && consumed) {
					postgres.CPULimitMilli++
				}
				if mode == "postgres missing" {
					postgres = clusterSSHApplicationResource{}
				}
				if mode == "workers missing" {
					workers = nil
				}
				if (mode == "workers before" && reads == 2) || (mode == "workers after" && consumed) {
					workers[0].Resources.CPULimitMilli++
				}
				if mode == "worker CPU cap overcommit" {
					workers[0].Resources.CPULimitMilli = 64000
				}
				if mode == "worker CPU fit" {
					workers[0].Resources.CPURequestMilli = 26
				}
				if mode == "worker memory fit" {
					workers[0].Resources.MemoryLimitBytes = (256 << 20) + 1
				}
				observation := strings.Repeat("a", 64)
				if mode == "receipt missing" && reads == 2 {
					observation = ""
				}
				if mode == "receipt malformed" && reads == 2 {
					observation = "bad"
				}
				if mode == "receipt drift" && reads == 2 {
					observation = strings.Repeat("b", 64)
				}
				if mode == "missing" {
					values = nil
				}
				sites := []int64{}
				policy := clusterSSHWorkerPolicy{Profile: "standard", OnlineWindow: 300, Limits: workerLimitsFixture()}
				if mode == "census missing" {
					sites = nil
				}
				if (mode == "census before" && reads == 2) || (mode == "census after" && consumed) {
					sites = []int64{2}
				}
				if (mode == "policy before" && reads == 2) || (mode == "policy after" && consumed) {
					policy.Profile = "large"
				}
				if mode == "recovery CPU fit" || mode == "recovery memory fit" {
					sites = []int64{2}
					if mode == "recovery CPU fit" {
						values[0].MemoryLimitBytes -= 512 << 20
					} else {
						values[0].CPURequestMilli -= 50
					}
				}
				return clusterSSHPreparationSnapshot{DesiredWorkerSites: sites, Expected: e, Settings: settings, Storage: clusterSSHStorageSnapshot{Observation: observation, Requirements: clusterSSHStorageRequirements{LonghornInstanceManagerResources: instance, LonghornPluginResources: plugin, LonghornSnapshotterResources: snapshotter, LonghornResizerResources: resizer, LonghornProvisionerResources: provisioner, LonghornAttacherResources: attacher, LonghornDriverResources: driver, LonghornUIResources: ui, LonghornManagerResources: manager, KubeVIP: clusterSSHKubeVIPConfiguration{Resources: kubeVIP}, CertManagerCainjectorResources: cainjector, CertManagerWebhookResources: webhook, CertManagerResources: certManager, SnapshotResources: snapshotResources, SystemUpgradeResources: upgrade, CNPGOperatorResources: operator, WorkerPolicy: policy, SiteWorkers: workers, Applications: values, PostgresResources: postgres}}}, err
			}
			err := runClusterSSHNetworkTargets(ctx, f.a.Baseline, f.claims, f.deps, func(ctx context.Context, readers clusterSSHNetworkTargetReaders) error {
				return withClusterSSHTargetApplicationSizing(ctx, readers, source, func(context.Context, []clusterSSHTargetHostEvidence) error {
					consumed = true
					if mode == "cancel" {
						cancel()
					}
					return nil
				})
			})
			ok := mode == "receipt drift" || mode == "instance cap overcommit" || (strings.HasPrefix(mode, "plugin ") && strings.HasSuffix(mode, " CPU cap overcommit")) || mode == "snapshotter CPU cap overcommit" || mode == "resizer CPU cap overcommit" || mode == "provisioner CPU cap overcommit" || mode == "attacher CPU cap overcommit" || mode == "driver CPU cap overcommit" || mode == "driver wait CPU cap overcommit" || mode == "ui CPU cap overcommit" || mode == "prepull CPU cap overcommit" || mode == "manager CPU cap overcommit" || mode == "kube-vip CPU cap overcommit" || mode == "cainjector CPU cap overcommit" || mode == "webhook CPU cap overcommit" || mode == "cert-manager CPU cap overcommit" || mode == "snapshot CPU cap overcommit" || mode == "upgrade CPU cap overcommit" || mode == "expansion" || mode == "replacement" || mode == "worker CPU cap overcommit" || mode == "operator CPU cap overcommit"
			if (err == nil) != ok || consumed != (ok || mode == "instance after" || mode == "instance CPU policy after" || (strings.HasPrefix(mode, "plugin ") && strings.HasSuffix(mode, " after")) || mode == "snapshotter after" || mode == "snapshotter replicas after" || mode == "snapshotter observed after" || mode == "resizer after" || mode == "resizer replicas after" || mode == "resizer observed after" || mode == "provisioner after" || mode == "provisioner replicas after" || mode == "provisioner observed after" || mode == "attacher after" || mode == "attacher replicas after" || mode == "attacher observed after" || mode == "driver after" || mode == "driver wait after" || mode == "driver replicas after" || mode == "driver observed after" || mode == "ui after" || mode == "ui replicas after" || mode == "ui observed after" || mode == "prepull after" || mode == "manager after" || mode == "kube-vip after" || mode == "cainjector after" || mode == "webhook after" || mode == "cert-manager after" || mode == "snapshot after" || mode == "upgrade after" || mode == "operator after" || mode == "census after" || mode == "policy after" || mode == "drift after" || mode == "postgres after" || mode == "workers after" || mode == "cancel") {
				t.Fatal("unsafe application sizing boundary", err, consumed)
			}
			if ok && reads != 3 {
				t.Fatalf("got %d application sizing reads, want 3", reads)
			}
			f.assertClosed(t)
		})
	}
}
