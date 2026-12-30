package main

import (
	"context"
	"os"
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
