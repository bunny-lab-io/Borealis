package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"os"
	"testing"
)

func TestInitialSignalEntry(t *testing.T) {
	ctx := context.Background()
	if verifyInitialSignalProfile(ctx, clusterbootstrap.InitialReceipt{}) == nil {
		t.Fatal("no receipt")
	}
	f, err := os.Open("../../../../K3s/apparmor/ensure_profiles.py")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// Do not run host policy probes on the development host.
	if h, err := hashBootstrapExecutable(ctx, f); err != nil || h != initialSignalSHA {
		t.Fatal("review the policy reader before updating its pin")
	}
	if initialSignalCheck(ctx, f) == nil {
		t.Fatal("empty or changed program")
	}
}
