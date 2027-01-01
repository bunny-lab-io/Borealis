package main

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	cb "borealis/api-backend/internal/clusterbootstrap"
)

func TestFirstHostNeverDefault(t *testing.T) {
	for _, args := range [][]string{nil, {"arbitrary"}, {"one", "two"}} {
		if initializeFirstHost(args) == nil {
			t.Fatal("unexpected installer admission")
		}
	}
}

func TestFirstHostOfflineCohort(t *testing.T) {
	// Optional private offline validation. Never invoke the service, install
	// a release, or open an administrative socket.
	root := os.Getenv("BOREALIS_TEST_FIRST_PACKAGE")
	if root == "" {
		t.Skip("isolated mounted private package required")
	}
	if root != cb.FirstHostCatalog || !cb.PrivateInitialization || os.Geteuid() != 0 {
		t.Fatal("invalid private fixture")
	}
	c, _, err := cb.ReadDevelopmentCatalog(root, os.Getenv("BOREALIS_TEST_INITIAL_RELEASE"), os.Getenv("BOREALIS_TEST_INITIAL_SOURCE"), "bunny-lab-io/Borealis")
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := readBootstrapManifest(root, c)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	plan := os.Getenv("BOREALIS_TEST_INITIAL_PLAN_SHA256")
	inputs, err := c.FirstInputs(ctx, manifest, plan)
	if err != nil {
		t.Fatal(err)
	}
	if !inputs.Archive.Matches(inputs.Operand) || len(inputs.Targets) != len(cb.ImageRoles())+len(cb.ExternalImagePins())+len(cb.K3sPins().Images)+1 {
		t.Fatal("incomplete consumption plan")
	}
	if err := inputs.Reserve("/scratch"); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d authenticated import targets, postgres %s", len(inputs.Targets), inputs.Operand.ManifestDigest)
}

func TestFirstHostOfflinePrerequisites(t *testing.T) {
	for _, suite := range []string{"noble", "resolute"} {
		t.Run(suite, func(t *testing.T) {
			lock, _, err := cb.HostPackagePlanForSuite(suite)
			if err != nil {
				t.Fatal(err)
			}
			before := []byte(bootstrapHostPackageBefore + "kmod\tamd64\tinstall ok installed\t1\n")
			want := strings.Fields("iptables keyutils libevent-core-2.1-7t64 libip4tc2 libip6tc2 libnetfilter-conntrack3 libnfnetlink0 libnfsidmap1 libnftnl11 nfs-common rpcbind")
			// Other unrelated base and container packages remain absent.
			for _, pin := range lock.Packages {
				if pin.Phase == "base" && pin.Name != "gnupg" && pin.Name != "gpg" && !slices.Contains(want, pin.Name) {
					before = append(before, []byte(pin.Name+"\t"+pin.Architecture+"\tinstall ok installed\t999.0\n")...)
				}
			}
			p, err := firstServerPackages(suite, before)
			if err != nil {
				t.Fatal(err)
			}
			var selected []string
			for _, pin := range p.selected {
				selected = append(selected, pin.Name)
			}
			if !slices.Equal(selected, want) {
				t.Fatalf("wrong offline scope: %v", selected)
			}
			fresh := strings.Replace(string(bootstrapHostPackageSimulationFixture(p)), "Reading state information...", "Solving dependencies...", 1)
			if (p.validateSimulation([]byte(fresh)) == nil) != (suite == "resolute") || p.validateSimulation([]byte(fresh+"Remv apt [1]\n")) == nil {
				t.Fatal("incorrect fresh APT simulation validation")
			}
			for _, bad := range []string{"iptables\tamd64\tinstall ok unpacked\t1\n", "nfs-common\ti386\tinstall ok installed\t1\n"} {
				if _, err := firstServerPackages(suite, append(slices.Clone(before), bad...)); err == nil {
					t.Fatal("accepted uncertain prerequisite")
				}
			}
			for _, mode := range []string{"completed", "ack lost", "extra install", "inventory drift", "lost authority"} {
				t.Run(mode, func(t *testing.T) {
					ctx := context.Background()
					current := before
					installs := 0
					valid := true
					check := func() error {
						if !valid {
							return cb.ErrSessionAuthority
						}
						return nil
					}
					err := applyBootstrapPackagePlan(ctx, p, check, func(context.Context) ([]byte, error) { return current, nil }, func(_ context.Context, spec bootstrapHostCommandSpec, simulate bool) ([]byte, error) {
						if spec.program != "/usr/bin/apt-get" || !slices.Contains(spec.args, "--no-download") || !slices.Contains(spec.args, "--no-remove") || !slices.Contains(spec.args, "--no-upgrade") || !slices.Contains(spec.args, "APT::Keep-Fds::=3") || slices.Contains(spec.args, "APT::Keep-Fds::=4") {
							t.Fatal("incorrect offline invocation")
						}
						if simulate {
							output := bootstrapHostPackageSimulationFixture(p)
							switch mode {
							case "extra install":
								output = append(output, "Inst gnupg (2.0 local-deb [amd64])\n"...)
							case "inventory drift":
								current = append(slices.Clone(before), "extra\tamd64\tinstall ok installed\t1\n"...)
							case "lost authority":
								valid = false
							}
							return output, nil
						}
						installs++
						current = bootstrapHostPackageResultFixture(p, before)
						if mode == "ack lost" {
							return nil, cb.ErrMutationUnknown
						}
						return nil, nil
					})
					if (err == nil) != (mode == "completed") || (installs == 1) != (mode == "completed" || mode == "ack lost") {
						t.Fatal("unsafe installation result", installs, err)
					}
					if installs != 0 {
						restart, err := firstServerPackages(suite, current)
						if err != nil || restart.needsInstall() {
							t.Fatal("replayed complete installation", err)
						}
					}
				})
			}
		})
	}
}
