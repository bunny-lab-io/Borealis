package clusterbootstrap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// FirstHostInputs is derived from a verified development manifest, including
// the independently supplied PostgreSQL object. It is not an update.
type FirstHostInputs struct {
	Archive InitialPostgresArchive
	Operand ExternalImageProof
	Targets []ContainerdImageTarget
	catalog *DevelopmentCatalog
	objects []string
	demand  PreparationScratchDemand
}

// FirstSourceProof keeps only a verified archive index for one serialized
// installation. Check each local recipe against it on every use. Never
// cache a caller, authority, filesystem observation or mutable recipe.
type FirstSourceProof struct {
	asset assetIdentity
	index *bootstrapArchiveIndex
}

func (proof *FirstSourceProof) Verify(ctx context.Context, c *DevelopmentCatalog, parent string, m *Manifest) ([]byte, error) {
	if proof == nil || m == nil || c == nil || c.expected.SourceSHA != m.SourceSHA() || ctx.Err() != nil {
		return nil, ErrPreparationConfig
	}
	if proof.index == nil || proof.asset != m.asset {
		f, err := c.OpenAsset(parent, BundleName)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		index, _, err := scanArchive(ctx, f, m)
		if err != nil {
			return nil, ErrPreparationConfig
		}
		proof.index, proof.asset = index, m.asset
	}
	index := proof.index
	root, err := imageInstallRoot("/opt/Borealis")
	if err != nil {
		return nil, err
	}
	defer root.Close()
	for _, path := range []string{"Engine.sh", "Data/Engine/K3s/cluster/protected/first-host.sh",
		"Data/Engine/K3s/cluster/protected/first-trust.sh", "Data/Engine/K3s/cluster/render-first-host.py"} {
		if _, ok := index.sourceFiles[path]; !ok {
			return nil, ErrPreparationConfig
		}
	}
	var pins []byte
	for name := range index.sourceFiles {
		if name != "Engine.sh" && !strings.HasPrefix(name, "Data/Engine/K3s/") && name != "Data/Engine/Containers/api-backend/internal/clusterbootstrap/k3s-graceful-shutdown.conf" {
			continue
		}
		entry := index.entries["source/"+name]
		f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return nil, ErrPreparationConfig
		}
		st, e := f.Stat()
		if e != nil || !st.Mode().IsRegular() || st.Size() != entry.size || st.Mode().Perm()&0022 != 0 || st.Sys().(*syscall.Stat_t).Uid != 0 {
			f.Close()
			return nil, ErrPreparationConfig
		}
		h := sha256.New()
		n, e := io.Copy(h, contextReader{ctx, f})
		if name == "Data/Engine/K3s/cluster/initial-images.json" && n < 4096 {
			pins = make([]byte, n)
			if _, err := f.ReadAt(pins, 0); err != nil || sha256.Sum256(pins) != entry.sha256 {
				f.Close()
				return nil, ErrPreparationConfig
			}
		}
		if f.Close() != nil || e != nil || n != entry.size || hex.EncodeToString(h.Sum(nil)) != hex.EncodeToString(entry.sha256[:]) {
			return nil, ErrPreparationConfig
		}
	}
	if len(pins) == 0 {
		return nil, ErrPreparationConfig
	}
	return pins, nil
}

func (c *DevelopmentCatalog) FirstInputs(ctx context.Context, m *Manifest, plan string) (*FirstHostInputs, error) {
	if !PrivateInitialization || os.Geteuid() != 0 || m == nil || m.SourceSHA() != c.expected.SourceSHA {
		return nil, ErrSessionAuthority
	}
	const parent = FirstHostCatalog
	if err := c.VerifyFirstBoot(ctx, parent, plan); err != nil {
		return nil, err
	}
	pins, err := new(FirstSourceProof).Verify(ctx, c, parent, m)
	if err != nil {
		return nil, err
	}
	p, err := c.FirstPostgres(parent, plan, pins)
	if err != nil {
		return nil, err
	}
	pg, err := os.Open(parent + "/inputs/" + postgresArchiveName)
	if err != nil {
		return nil, err
	}
	defer pg.Close()
	operand, err := InspectPostgresImageArchive(ctx, pg, p.ArchiveBytes, p.Reference)
	if err != nil || !p.Matches(operand) {
		return nil, ErrImageArchive
	}
	base, err := c.OpenAsset(parent, K3sArchiveName)
	if err != nil {
		return nil, err
	}
	defer base.Close()
	targets, err := inspectK3sImportTargets(ctx, base, K3sPins())
	if err != nil {
		return nil, err
	}
	imports := &FirstHostInputs{Archive: p, Operand: operand, Targets: targets, catalog: c, objects: []string{K3sArchiveName}}
	apps, err := c.ReadImageInventory(parent)
	if err != nil {
		return nil, err
	}
	f, err := c.OpenAsset(parent, ExternalInventoryName)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, MaxImageInventoryBytes+1))
	if err != nil {
		return nil, err
	}
	ext, err := ParseExternalImageInventory(raw, c.expected)
	if err != nil {
		return nil, err
	}
	// Count shared layers once. Capacity is rechecked against the actual
	// destination immediately before publication. A matching file alone is
	// never evidence that containerd consumed it.
	seen := map[string]bool{}
	add := func(name, reference, digest string, layers []ImageLayerProof) {
		imports.objects = append(imports.objects, name)
		imports.Targets = append(imports.Targets, ContainerdImageTarget{reference, digest})
		for _, l := range layers {
			if !seen[l.Digest] {
				seen[l.Digest] = true
				imports.demand.Bytes += uint64(l.BlobBytes + l.FileBytes)
				imports.demand.Entries += uint64(l.Entries + 1)
			}
		}
	}
	for _, im := range apps.Images() {
		add(ImageAssetName(im.Role), im.Image, im.ManifestDigest, im.Layers)
	}
	for _, im := range append(ext.Images(), operand) {
		name := ExternalImageAssetName(im.Reference)
		if im.Reference == operand.Reference {
			name = postgresArchiveName
		}
		d := im.IndexDigest
		if d == "" {
			d = im.ManifestDigest
		}
		add(name, im.Reference, d, im.Layers)
	}
	slices.SortFunc(imports.Targets, func(a, b ContainerdImageTarget) int { return strings.Compare(a.Reference, b.Reference) })
	if _, err := containerdImportTargetDigest(imports.Targets); err != nil {
		return nil, err
	}
	return imports, nil
}

func (i *FirstHostInputs) material(name string) (int64, string) {
	if name == postgresArchiveName {
		return i.Archive.ArchiveBytes, i.Archive.ArchiveSHA256
	}
	a, _ := i.catalog.Asset(name)
	return a.Bytes, a.SHA256
}

// Only the host suite selected from the original allocation can supply the
// first server's prerequisites. StageHostPackages checks the entire archive
// and the digest of each member before any bytes are handed to APT.
func (i *FirstHostInputs) StagePackages(ctx context.Context, suite string, check func(context.Context) error) (*HostPackageSet, error) {
	if i == nil || i.catalog == nil || imageBoundary(ctx, check) != nil {
		return nil, ErrSessionAuthority
	}
	c := i.catalog
	f, err := c.OpenAsset(FirstHostCatalog, (HostPackagePlan{Suite: suite}).InventoryName())
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, MaxImageInventoryBytes+1))
	if err != nil {
		return nil, err
	}
	inv, err := ParseHostPackageInventory(raw, c.expected)
	if err != nil || inv.Suite() != suite {
		return nil, ErrPreparationConfig
	}
	return StageHostPackages(ctx, "/var/lib", c.expected, inv, func(context.Context) (io.ReadCloser, error) {
		return c.OpenAsset(FirstHostCatalog, inv.Archive().Name)
	}, check)
}

func (i *FirstHostInputs) Reserve(path string) error {
	root, err := imageInstallRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	d := i.demand
	for _, name := range i.objects {
		n, _ := i.material(name)
		if n <= 0 {
			return ErrImageArchive
		}
		d.Bytes += uint64(n)
		d.Entries++
	}
	// The direct operand's existing strict-local data claim needs 20 GiB.
	d.Bytes += 20<<30 + uint64(K3sPins().Payload.FileBytes+K3sPins().Binary.Size)
	d.Entries += uint64(K3sPins().Payload.Entries)
	return checkRootScratchCapacity(root, d)
}

// Install the complete verified cohort before first server startup. The
// initial lock covers create and compare. Do not update an existing import.
func (i *FirstHostInputs) Stage(ctx context.Context, check func(context.Context) error) error {
	root, err := imageInstallRoot(k3sImageDirectory)
	if err != nil {
		return err
	}
	defer root.Close()
	if imageBoundary(ctx, check) != nil || enableK3sImportCache(root, K3sImportCacheName, false) != nil {
		return ErrSessionAuthority
	}
	for _, name := range i.objects {
		n, d := i.material(name)
		err := stageFirstImage(ctx, root, name, n, d, func() (*os.File, error) {
			if name == postgresArchiveName {
				return os.Open(FirstHostCatalog + "/inputs/" + name)
			}
			return i.catalog.OpenAsset(FirstHostCatalog, name)
		}, check)
		if err != nil {
			return err
		}
	}
	return imageBoundary(ctx, check)
}

// The first server is still stopped. An anonymous reservation disappears
// on process loss before publication. linkat creates exactly one final name
// without replacement. On an uncertain result, authenticate that same inode
// and finish the K3s timestamp and sync steps, without opening media again.
func stageFirstImage(ctx context.Context, root *os.Root, name string, n int64, digest string, open func() (*os.File, error), check func(context.Context) error) error {
	if filepath.Base(name) != name || !strings.HasSuffix(name, ".tar") || n <= 0 || n > MaxImageArchiveBytes || !digestPattern.MatchString(digest) {
		return ErrImageArchive
	}
	if imageBoundary(ctx, check) != nil {
		return ErrSessionAuthority
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	var f *os.File
	if _, err := root.Lstat(name); errors.Is(err, os.ErrNotExist) {
		f, err = root.OpenFile(".", unix.O_TMPFILE|os.O_RDWR, 0600)
		if err != nil {
			return err
		}
		defer f.Close()
		if reserveImageFile(f, n) != nil {
			return errScratchCapacity
		}
		src, err := open()
		if err != nil {
			return err
		}
		defer src.Close()
		h := sha256.New()
		size, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(contextReader{ctx, src}, n+1))
		if err != nil || size != n || hex.EncodeToString(h.Sum(nil)) != digest || f.Sync() != nil {
			return ErrImageArchive
		}
		if imageBoundary(ctx, check) != nil {
			return ErrSessionAuthority
		}
		if err := unix.Linkat(unix.AT_FDCWD, "/proc/self/fd/"+strconv.Itoa(int(f.Fd())), int(dir.Fd()), name, unix.AT_SYMLINK_FOLLOW); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else {
		f, err = root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		if verifyPublishedImageFile(ctx, root, name, n, digest) != nil {
			return ErrImageArchive
		}
	}
	held, err := f.Stat()
	named, namedErr := root.Lstat(name)
	if err != nil || namedErr != nil || !os.SameFile(held, named) || !mutationFileValid(f, n) || imageBoundary(ctx, check) != nil {
		return ErrImageArchive
	}
	if stampImportArchive(f) != nil || f.Sync() != nil || dir.Sync() != nil {
		return ErrImageArchive
	}
	return imageBoundary(ctx, check)
}
