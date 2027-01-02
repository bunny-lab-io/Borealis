package clusterbootstrap

import (
	"context"
	"io"
	"os"
	"strings"
)

// InitialPostgresArchive binds the digest-only transport projection of the
// authenticated initial-images.json input to a separately approved whole file.
// Do not construct it from received media. CNPG still needs the original
// version-tagged reference. A staged image conveys no execution authority.
type InitialPostgresArchive struct {
	Reference, ManifestDigest, ConfigDigest string
	ArchiveSHA256                           string
	ArchiveBytes                            int64
}

func (p InitialPostgresArchive) Matches(proof ExternalImageProof) bool {
	return p.Valid() && proof.Reference == p.Reference && proof.IndexDigest != "" &&
		p.Reference == PostgresImageRepository+"@"+proof.IndexDigest &&
		proof.ManifestDigest == p.ManifestDigest && proof.ConfigDigest == p.ConfigDigest &&
		proof.ArchiveBytes == p.ArchiveBytes && proof.ArchiveSHA256 == p.ArchiveSHA256
}

func (p InitialPostgresArchive) Valid() bool {
	return ValidPostgresImageReference(p.Reference) &&
		validImageDigest(p.ManifestDigest) && validImageDigest(p.ConfigDigest) &&
		p.ManifestDigest != p.ConfigDigest && !strings.HasSuffix(p.Reference, p.ManifestDigest) &&
		!strings.HasSuffix(p.Reference, p.ConfigDigest) && digestPattern.MatchString(p.ArchiveSHA256) &&
		p.ArchiveBytes > 0 && p.ArchiveBytes <= MaxImageArchiveBytes
}

// Stage reserves and verifies a local whole object from the protected delivery
// session, using the same payload reader as an incoming Engine transfer.
// The caller keeps the source descriptor open and maintains joined authority
// throughout. Reopening a content-addressed cache entry never confers trust.
func (p InitialPostgresArchive) Stage(ctx context.Context, parent string, source *os.File, check func(context.Context) error) (*PostgresImage, error) {
	if source == nil || !p.Valid() || imageBoundary(ctx, check) != nil {
		return nil, ErrImageArchive
	}
	before, err := source.Stat()
	if err != nil || !before.Mode().IsRegular() || before.Size() != p.ArchiveBytes {
		return nil, ErrImageArchive
	}
	reader := contextReader{ctx, io.NewSectionReader(source, 0, p.ArchiveBytes)}
	meta := postgresTransferMetadata{1, p.Reference, p.ArchiveSHA256, p.ArchiveBytes}
	return stagePostgresPayload(ctx, parent, meta, reader, check, func(proof ExternalImageProof) bool {
		after, err := source.Stat()
		return err == nil && after.Size() == before.Size() && after.ModTime() == before.ModTime() && p.Matches(proof)
	})
}
