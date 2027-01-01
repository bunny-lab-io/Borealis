package clusterbootstrap

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1" // Git SHA-1 object identity, not an authentication primitive.
	"crypto/sha256"
	"debug/buildinfo"
	"debug/elf"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Bundle is isolated scratch owned by this call, never an installed runtime.
// Caller must Close after SSH transfer. Paths remain private to trusted caller;
// mutation of scratch after verification invalidates its proof.
type Bundle struct {
	rawManifest   string
	memberCatalog string
	expected      Expected
	root          string
	identity      identity
	asset         assetIdentity
	index         *bootstrapArchiveIndex
}

func (b *Bundle) ArchivePath() string { return filepath.Join(b.root, BundleName) }
func (b *Bundle) SourcePath() string  { return filepath.Join(b.root, "unpacked", "source") }
func (b *Bundle) ManagerPath() string { return filepath.Join(b.root, "unpacked", ManagerPath) }
func (b *Bundle) Close() error        { return os.RemoveAll(b.root) }

// ManagerProof exposes only public verified executable identity for fixed SSH
// transport. Receiver must recheck copied bytes immediately before execution.
func (b *Bundle) ManagerProof() (Expected, string, int64, error) {
	if b == nil || b.root == "" || !filepath.IsAbs(b.root) || !digestPattern.MatchString(b.identity.NodeManager.SHA256) {
		return Expected{}, "", 0, errors.New("verified node bootstrap bundle required")
	}
	expected := b.expected
	if expected.Development == "" {
		expected.AllowQualification = strings.Contains(expected.Release, "-rc.")
	}
	return expected, b.identity.NodeManager.SHA256, b.identity.NodeManager.Size, nil
}

type sourceFile struct {
	mode int64
	sha  string
}

// Stage verifies the compressed hash before parsing, then scans every archive
// member before extraction. Only verified regular files/directories reach new
// mode0700 scratch. No source or node-manager code is executed. gitBin must be
// a trusted host Git executable; empty selects Git from the process PATH.
func Stage(ctx context.Context, parent string, m *Manifest, input io.Reader, gitBin string) (*Bundle, error) {
	return stageBootstrapReserved(ctx, parent, m, input, gitBin, reserveImageFile)
}

func stageBootstrapReserved(ctx context.Context, parent string, m *Manifest, input io.Reader, gitBin string, allocate func(*os.File, int64) error) (_ *Bundle, err error) {
	if m == nil || input == nil || allocate == nil || m.asset.Size < 1 || m.asset.Size > MaxBundleBytes || !digestPattern.MatchString(m.asset.SHA256) {
		return nil, errors.New("node bootstrap validated manifest required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root, err := os.MkdirTemp(parent, "borealis-node-bootstrap-")
	if err != nil {
		return nil, errors.New("node bootstrap scratch unavailable")
	}
	b := &Bundle{rawManifest: m.raw, root: root, expected: m.expected, identity: m.identity, asset: m.asset}
	defer func() {
		if err != nil {
			_ = b.Close()
		}
	}()
	scratch, err := os.Open(root)
	if err != nil {
		return nil, errScratchCapacity
	}
	capacityErr := checkScratchCapacity(scratch, PreparationScratchDemand{Bytes: uint64(m.asset.Size), Entries: 1})
	closeErr := scratch.Close()
	if capacityErr != nil || closeErr != nil {
		return nil, errScratchCapacity
	}
	archive, err := os.OpenFile(b.ArchivePath(), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, errors.New("node bootstrap staging failed")
	}
	defer archive.Close()
	// Manifest-bound destination blocks precede consuming the archive body.
	// The caller owns HTTP opening/cancellation; no sparse fallback applies.
	if allocate(archive, m.asset.Size) != nil || ctx.Err() != nil {
		return nil, errors.New("node bootstrap archive reservation unavailable")
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(archive, hash), io.LimitReader(contextReader{ctx, input}, m.asset.Size+1))
	if err != nil || n != m.asset.Size || hex.EncodeToString(hash.Sum(nil)) != m.asset.SHA256 {
		return nil, errors.New("node bootstrap archive size or digest mismatch")
	}
	index, expanded, err := scanArchive(ctx, archive, m)
	if err != nil {
		return nil, err
	}
	// Archive is already allocated. Charge only the complete expanded tree,
	// including its new unpacked directory, against current remaining space.
	if checkScratchCapacity(archive, expanded) != nil {
		return nil, errScratchCapacity
	}
	if err := extractArchive(ctx, archive, filepath.Join(root, "unpacked"), allocate); err != nil {
		return nil, err
	}
	if err := index.verify(ctx, filepath.Join(root, "unpacked")); err != nil {
		return nil, err
	}
	if err := verifySource(ctx, b.SourcePath(), m.identity, maps.Clone(index.sourceFiles), gitBin); err != nil {
		return nil, err
	}
	if err := verifyBinary(b.ManagerPath(), m.identity); err != nil {
		return nil, err
	}
	b.index = index
	return b, ctx.Err()
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// Walk checks gzip checksum, rejects concatenated streams/trailing data and
// bounds expansion including tar headers. tar.Reader alone stops before CRC.
func walkArchive(ctx context.Context, file *os.File, visit func(*tar.Header, io.Reader) error) error {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return errors.New("node bootstrap archive rewind failed")
	}
	return walkArchiveStream(ctx, file, visit)
}

func walkArchiveStream(ctx context.Context, input io.Reader, visit func(*tar.Header, io.Reader) error) error {
	compressed := bufio.NewReader(contextReader{ctx, input})
	z, err := gzip.NewReader(compressed)
	if err != nil {
		return errors.New("node bootstrap gzip invalid")
	}
	defer z.Close()
	z.Multistream(false)
	expanded := &io.LimitedReader{R: contextReader{ctx, z}, N: MaxExpandedBytes + (64 << 20) + 1}
	t := tar.NewReader(expanded)
	for count := 0; ; count++ {
		h, err := t.Next()
		if err == io.EOF {
			break
		}
		if err != nil || count >= MaxEntries {
			return errors.New("node bootstrap tar invalid or entry limit exceeded")
		}
		if err := visit(h, t); err != nil {
			return err
		}
	}
	// Python tarfile pads its final record with at most 10240 zero bytes.
	padding, err := io.ReadAll(io.LimitReader(expanded, 10241))
	if err != nil || len(padding) > 10240 || len(bytes.Trim(padding, "\x00")) != 0 || expanded.N <= 0 {
		return errors.New("node bootstrap gzip checksum or tar padding invalid")
	}
	if _, err := compressed.Peek(1); err != io.EOF {
		return errors.New("node bootstrap compressed trailing data invalid")
	}
	return nil
}

// The scan authenticates the compressed stream from which every expected entry
// is derived. The private index is immutable after staging.
type bootstrapArchiveIndex struct {
	entries     map[string]bootstrapArchiveEntry
	sourceFiles map[string]sourceFile
}

type bootstrapArchiveEntry struct {
	mode   os.FileMode
	size   int64
	sha256 [sha256.Size]byte
}

func scanArchive(ctx context.Context, file *os.File, m *Manifest) (*bootstrapArchiveIndex, PreparationScratchDemand, error) {
	entries := map[string]bootstrapArchiveEntry{}
	files := map[string]sourceFile{}
	var total int64
	var inner []byte
	var managerSHA string
	compressed := sha256.New()
	stream := io.NewSectionReader(file, 0, m.asset.Size+1)
	err := walkArchiveStream(ctx, io.TeeReader(stream, compressed), func(h *tar.Header, r io.Reader) error {
		name, err := archiveName(h)
		if err != nil {
			return err
		}
		if _, exists := entries[name]; exists || (path.Dir(name) != "." && !entries[path.Dir(name)].mode.IsDir()) {
			return errors.New("node bootstrap duplicate member or missing parent")
		}
		entry := bootstrapArchiveEntry{mode: os.FileMode(h.Mode), size: h.Size}
		total += h.Size
		if total > MaxExpandedBytes {
			return errors.New("node bootstrap expanded size limit exceeded")
		}
		if h.Typeflag == tar.TypeDir {
			entry.mode |= os.ModeDir
			entries[name] = entry
			return nil
		}
		content := sha256.New()
		r = io.TeeReader(r, content)
		switch name {
		case "identity.json":
			if h.Size > MaxManifestBytes || h.Mode != 0o644 {
				return errors.New("node bootstrap inner identity size or mode invalid")
			}
			inner, err = io.ReadAll(r)
		case ManagerPath:
			if h.Size != m.identity.NodeManager.Size || h.Mode != 0o755 {
				return errors.New("node bootstrap binary size or mode mismatch")
			}
			_, err = io.Copy(io.Discard, r)
			managerSHA = hex.EncodeToString(content.Sum(nil))
		default:
			if !strings.HasPrefix(name, "source/.git/") {
				// Compute Git's blob ID directly: no content filters, hooks or
				// executable source. Compare every file to the exact commit tree.
				hash := sha1.New()
				_, _ = fmt.Fprintf(hash, "blob %d\x00", h.Size)
				_, err = io.Copy(hash, r)
				files[strings.TrimPrefix(name, "source/")] = sourceFile{h.Mode, hex.EncodeToString(hash.Sum(nil))}
			} else {
				_, err = io.Copy(io.Discard, r)
			}
		}
		if err != nil {
			return errors.New("node bootstrap archive member truncated")
		}
		copy(entry.sha256[:], content.Sum(nil))
		entries[name] = entry
		return nil
	})
	if err != nil {
		return nil, PreparationScratchDemand{}, err
	}
	if hex.EncodeToString(compressed.Sum(nil)) != m.asset.SHA256 {
		return nil, PreparationScratchDemand{}, ErrPreparationConfig
	}
	i, err := parseIdentity(inner, m.expected)
	if err != nil || i != m.identity || managerSHA != m.identity.NodeManager.SHA256 || len(files) == 0 {
		return nil, PreparationScratchDemand{}, errors.New("node bootstrap inner identity or binary digest mismatch")
	}
	return &bootstrapArchiveIndex{entries: entries, sourceFiles: files}, PreparationScratchDemand{Bytes: uint64(total), Entries: uint64(len(entries)) + 1}, nil
}

var packFilePattern = regexp.MustCompile(`^objects/pack/pack-[0-9a-f]{40}\.(?:pack|idx|rev)$`)

func archiveName(h *tar.Header) (string, error) {
	invalid := errors.New("node bootstrap archive path, type or metadata invalid")
	name := h.Name
	if h.Typeflag == tar.TypeDir {
		name = strings.TrimSuffix(name, "/")
	}
	if len(name) == 0 || len(name) > 1024 || !utf8.ValidString(name) || path.Clean(name) != name || path.IsAbs(name) || name == "." || name == ".." || strings.HasPrefix(name, "../") || strings.ContainsAny(name, "\\\x00\r\n\t") {
		return "", invalid
	}
	for _, c := range name {
		if c < 0x20 || c == 0x7f {
			return "", invalid
		}
	}
	if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeDir || h.Linkname != "" || h.Uid != 0 || h.Gid != 0 || h.Uname != "" || h.Gname != "" || h.Devmajor != 0 || h.Devminor != 0 || h.ModTime.Unix() != 0 || !h.AccessTime.IsZero() || !h.ChangeTime.IsZero() || len(h.Xattrs) != 0 || h.Size < 0 || h.Size > MaxBundleBytes {
		return "", invalid
	}
	if h.Typeflag == tar.TypeDir && (h.Mode != 0o755 || h.Size != 0) || h.Typeflag == tar.TypeReg && h.Mode != 0o644 && h.Mode != 0o755 {
		return "", invalid
	}
	for key, value := range h.PAXRecords {
		if key != "path" || value != h.Name {
			return "", invalid
		}
	}
	switch {
	case name == "bin" || name == "source":
		if h.Typeflag != tar.TypeDir {
			return "", invalid
		}
	case name == "identity.json" || name == ManagerPath:
		if h.Typeflag != tar.TypeReg {
			return "", invalid
		}
	case strings.HasPrefix(name, "source/"):
		relative := strings.TrimPrefix(name, "source/")
		if relative == ".git" || strings.HasPrefix(relative, ".git/") {
			if !allowedGitPath(strings.TrimPrefix(relative, ".git"), h.Typeflag == tar.TypeDir) {
				return "", invalid
			}
		} else {
			for _, part := range strings.Split(relative, "/") {
				if strings.EqualFold(part, ".git") {
					return "", invalid
				}
			}
		}
	default:
		return "", invalid
	}
	return name, nil
}

func allowedGitPath(name string, directory bool) bool {
	name = strings.TrimPrefix(name, "/")
	if directory {
		switch name {
		case "", "info", "objects", "objects/info", "objects/pack", "refs", "refs/heads", "refs/tags":
			return true
		}
		return false
	}
	switch name {
	case "HEAD", "config", "index", "shallow", "packed-refs", "info/refs", "objects/info/packs":
		return true
	}
	return packFilePattern.MatchString(name) || strings.HasPrefix(name, "refs/tags/") && (releasePattern.MatchString(strings.TrimPrefix(name, "refs/tags/")) || strings.HasPrefix(name, "refs/tags/dev-src-") && shaPattern.MatchString(strings.TrimPrefix(name, "refs/tags/dev-src-")))
}

func extractArchive(ctx context.Context, archive *os.File, destination string, allocate func(*os.File, int64) error) error {
	if err := os.Mkdir(destination, 0o700); err != nil {
		return errors.New("node bootstrap extraction scratch unavailable")
	}
	return walkArchive(ctx, archive, func(h *tar.Header, r io.Reader) error {
		// Recheck names even though the private archive has already been scanned.
		name, err := archiveName(h)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, filepath.FromSlash(name))
		if h.Typeflag == tar.TypeDir {
			if err := os.Mkdir(target, 0o755); err != nil {
				return errors.New("node bootstrap directory extraction failed")
			}
			// Supervised SSH receiver uses umask077. Apply authenticated mode
			// only to this newly created directory inside private scratch.
			if err := os.Chmod(target, 0o755); err != nil {
				return errors.New("node bootstrap directory mode failed")
			}
			return nil
		}
		file, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return errors.New("node bootstrap file extraction failed")
		}
		// scanArchive already authenticated lengths and the complete tree.
		// Empty files own an inode but require no fallocate byte range.
		if ctx.Err() != nil || h.Size > 0 && allocate(file, h.Size) != nil || ctx.Err() != nil {
			_ = file.Close()
			return errors.New("node bootstrap extraction reservation unavailable")
		}
		_, copyErr := io.Copy(file, r)
		modeErr := file.Chmod(os.FileMode(h.Mode))
		closeErr := file.Close()
		if copyErr != nil || modeErr != nil || closeErr != nil {
			return errors.New("node bootstrap file extraction incomplete")
		}
		return nil
	})
}

func verifyBinary(name string, i identity) error {
	invalid := errors.New("node bootstrap executable platform or build identity invalid")
	f, err := elf.Open(name)
	if err != nil {
		return invalid
	}
	ok := f.Machine == elf.EM_X86_64 && f.Class == elf.ELFCLASS64 && f.Type == elf.ET_EXEC
	_ = f.Close()
	if !ok {
		return invalid
	}
	info, err := buildinfo.ReadFile(name)
	if err != nil || info.GoVersion != i.GoVersion || info.Path != "borealis/api-backend/cmd/borealis-node-manager" || info.Main.Path != "borealis/api-backend" {
		return invalid
	}
	settings := map[string]string{}
	for _, setting := range info.Settings {
		settings[setting.Key] = setting.Value
	}
	if settings["GOOS"] != "linux" || settings["GOARCH"] != "amd64" || settings["CGO_ENABLED"] != "0" {
		return invalid
	}
	return nil
}
