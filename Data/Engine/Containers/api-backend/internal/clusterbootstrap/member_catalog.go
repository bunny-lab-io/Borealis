package clusterbootstrap

import (
	"context"
	"encoding/binary"
	"io"
	"os"
)

// The authorized release broker already returned this immutable manifest
// when the bootstrap archive was selected. Keep only the public, verified
// metadata. Never send a catalog directory, another generation or a URL.
func (c *DevelopmentCatalog) MemberManifest() string { return c.memberManifest }

func PreparingMemberCatalog(e Expected) bool {
	return PrivateInitialization && !IsPairExecutor() && e.Development != ""
}

func (b *Bundle) BindMemberCatalog(raw string) error {
	if b == nil || !PreparingMemberCatalog(b.expected) || b.memberCatalog != "" {
		return ErrPreparationConfig
	}
	c, err := ParseDevelopmentCatalog(b.expected, []byte(raw))
	if err != nil {
		return err
	}
	asset, ok := c.Asset(BundleName)
	if !ok || asset.Bytes != b.asset.Size || asset.SHA256 != b.asset.SHA256 || !b.expected.acceptsInventory("bootstrap", []byte(b.rawManifest)) {
		return ErrPreparationConfig
	}
	b.memberCatalog = raw
	return nil
}

func (b *Bundle) writeMemberCatalog(out io.Writer) error {
	if !PreparingMemberCatalog(b.expected) {
		return nil
	}
	if len(b.memberCatalog) == 0 || len(b.memberCatalog) > 64<<10 || binary.Write(out, binary.BigEndian, uint32(len(b.memberCatalog))) != nil {
		return ErrPreparationConfig
	}
	n, err := io.WriteString(out, b.memberCatalog)
	if err != nil || n != len(b.memberCatalog) {
		return ErrPreparationConfig
	}
	return nil
}

func (b *Bundle) readMemberCatalog(ctx context.Context, in io.Reader) error {
	if !PreparingMemberCatalog(b.expected) {
		return nil
	}
	raw, err := readPreparationTransferField(contextReader{ctx, in}, 64<<10)
	if err != nil {
		return err
	}
	return b.BindMemberCatalog(string(raw))
}

// A metadata-only catalog grants no installation or update authority. Its
// two named inventories were authenticated independently during transfer.
type MemberCatalog struct {
	Source                      Expected
	Manifest, Bootstrap, Images string
}

func (p *PreparationInputs) MemberCatalog(a *PreparationArtifacts) (MemberCatalog, error) {
	if p == nil || p.bundle == nil || a == nil || a.application == nil || p.bundle.expected != a.expected || !PreparingMemberCatalog(a.expected) || p.bundle.memberCatalog == "" {
		return MemberCatalog{}, ErrPreparationConfig
	}
	a.application.mu.Lock()
	defer a.application.mu.Unlock()
	v := a.application.inventory
	if v == nil || v.expected != a.expected || !a.expected.acceptsInventory("image", v.raw) {
		return MemberCatalog{}, ErrPreparationConfig
	}
	return MemberCatalog{a.expected, p.bundle.memberCatalog, p.bundle.rawManifest, string(v.raw)}, nil
}

// Verify fixes both inventories and the manager executable to the one
// approved generation. It cannot select or discover any other candidate.
func (m MemberCatalog) Verify(manager string) error {
	if !PreparingMemberCatalog(m.Source) || m.Source.Validate() != nil {
		return ErrPreparationConfig
	}
	c, err := ParseDevelopmentCatalog(m.Source, []byte(m.Manifest))
	if err != nil {
		return err
	}
	b, err := ParseManifest([]byte(m.Bootstrap), m.Source)
	if err != nil || b.ManagerSHA256() != manager {
		return ErrPreparationConfig
	}
	bundle, ok := c.Asset(BundleName)
	if !ok || bundle.Bytes != b.BundleSize() || bundle.SHA256 != b.BundleSHA256() {
		return ErrPreparationConfig
	}
	for name, raw := range map[string]string{ManifestName: m.Bootstrap, ImageInventoryName: m.Images} {
		obj, ok := c.Asset(name)
		if !ok || obj.Bytes != int64(len(raw)) || obj.SHA256 != developmentHash([]byte(raw)) {
			return ErrPreparationConfig
		}
	}
	inv, err := ParseImageInventory([]byte(m.Images), m.Source)
	if err != nil {
		return err
	}
	return c.matchMemberImages(inv)
}

func (m MemberCatalog) CheckCapacity(parent *os.Root) error {
	return checkRootScratchCapacity(parent, PreparationScratchDemand{Bytes: uint64(len(m.Images) + len(m.Bootstrap) + len(m.Manifest) + len(m.Source.Development)), Entries: 10})
}

func (c *DevelopmentCatalog) matchMemberImages(inv *ImageInventory) error {
	for _, proof := range inv.Images() {
		obj, ok := c.Asset(ImageAssetName(proof.Role))
		if !ok || obj.SHA256 != proof.ArchiveSHA256 || obj.Bytes != proof.ArchiveBytes {
			return ErrImageArchive
		}
	}
	return nil
}
