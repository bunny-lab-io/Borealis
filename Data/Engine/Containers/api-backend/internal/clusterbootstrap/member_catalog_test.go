package clusterbootstrap

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestMemberCatalogTransfer(t *testing.T) {
	var wire bytes.Buffer
	unavailable := &Bundle{expected: Expected{Development: "invalid"}}
	if unavailable.BindMemberCatalog("{}") == nil || unavailable.writeMemberCatalog(&wire) == nil && PrivateInitialization && !IsPairExecutor() || wire.Len() != 0 {
		t.Fatal("unverified candidate entered join transport")
	}
	if err := (&Bundle{}).writeMemberCatalog(&wire); err != nil || wire.Len() != 0 {
		t.Fatal("ordinary transport changed")
	}
	root := os.Getenv("BOREALIS_TEST_MEMBER_CATALOG")
	if root == "" {
		return
	}
	id := os.Getenv("BOREALIS_TEST_INITIAL_RELEASE")
	c, _, err := ReadDevelopmentCatalog(root, id, os.Getenv("BOREALIS_TEST_INITIAL_SOURCE"), "bunny-lab-io/Borealis")
	if err != nil {
		t.Fatal(err)
	}
	if !PrivateInitialization {
		if c.MemberManifest() != "" {
			t.Fatal("private frame in ordinary catalog")
		}
		return
	}
	raw, err := os.ReadFile(filepath.Join(root, id, "bootstrap", ManifestName))
	if err != nil {
		t.Fatal(err)
	}
	m, err := ParseManifest(raw, c.Expected())
	if err != nil {
		t.Fatal(err)
	}
	stage := func() *Bundle { return &Bundle{expected: c.Expected(), rawManifest: m.raw, asset: m.asset} }
	source := stage()
	if source.BindMemberCatalog(c.MemberManifest()) != nil || source.writeMemberCatalog(&wire) != nil {
		t.Fatal("verified source refused")
	}
	frame := wire.Bytes()
	dest := stage()
	if dest.readMemberCatalog(context.Background(), bytes.NewReader(frame)) != nil || dest.memberCatalog != source.memberCatalog {
		t.Fatal("frame changed")
	}
	inv, err := c.ReadImageInventory(root)
	if err != nil {
		t.Fatal(err)
	}
	inputs := &PreparationInputs{bundle: dest}
	proof, err := inputs.MemberCatalog(&PreparationArtifacts{expected: c.Expected(), application: &ImageSet{inventory: inv}})
	if err != nil || proof.Verify(m.ManagerSHA256()) != nil || proof.Verify("") == nil {
		t.Fatal("manager binding", err)
	}
	bad := stage()
	bad.asset.Size++
	if bad.readMemberCatalog(context.Background(), bytes.NewReader(frame)) == nil {
		t.Fatal("accepted different bundle")
	}
	frame[len(frame)-1] ^= 1
	if stage().readMemberCatalog(context.Background(), bytes.NewReader(frame)) == nil || stage().readMemberCatalog(context.Background(), bytes.NewReader(frame[:len(frame)-1])) == nil {
		t.Fatal("changed or partial catalog accepted")
	}
}
