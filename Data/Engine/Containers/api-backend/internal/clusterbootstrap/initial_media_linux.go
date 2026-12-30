package clusterbootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
)

// Two objects travel alongside the authenticated application catalog. A
// catalog verification alone cannot establish either of their identities.
const initialQuorumOverlay = "Data/Engine/K3s/cluster/protected/quorum.json"

type initialMediaObject struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// VerifyFirstBoot verifies local bytes against the exact plan selected by the
// trusted caller. No path is ever taken from the plan. An offline proof cannot
// grant authority to install, import images or execute a workload.
func (c *DevelopmentCatalog) VerifyFirstBoot(ctx context.Context, parent, planSHA string) error {
	if !PrivateInitialization || c == nil || ctx.Err() != nil || !digestPattern.MatchString(planSHA) || !filepath.IsAbs(parent) {
		return ErrPreparationConfig
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return ErrPreparationConfig
	}
	defer root.Close()
	raw, err := readCandidateFile(root, "first-boot.json", 64<<10)
	if err != nil || developmentHash(raw) != planSHA {
		return ErrPreparationConfig
	}
	objects, err := c.initialMedia(raw)
	if err != nil {
		return err
	}
	dir, err := root.Lstat("inputs")
	if err != nil || !dir.IsDir() {
		return ErrImageArchive
	}
	for name, path := range map[string]string{initialQuorumOverlay: "inputs/quorum.json", postgresArchiveName: "inputs/" + postgresArchiveName} {
		if err := objects[name].verify(ctx, root, path); err != nil {
			return err
		}
	}
	return c.VerifyReadOnly(ctx, parent)
}

func (o initialMediaObject) verify(ctx context.Context, root *os.Root, path string) error {
	return verifyPublishedImageFile(ctx, root, path, o.Size, o.SHA256)
}

func (c *DevelopmentCatalog) initialMedia(raw []byte) (map[string]initialMediaObject, error) {
	var plan struct {
		Root, Suites json.RawMessage
		Objects      map[string]json.RawMessage
		Overlay      string
	}
	if imageFields(raw, []string{"objects", "overlay", "root", "suites"}, nil) != nil || json.Unmarshal(raw, &plan) != nil ||
		len(plan.Objects) != len(c.assets)+2 || !digestPattern.MatchString(plan.Overlay) {
		return nil, ErrPreparationConfig
	}
	expected := c.Expected()
	root := map[string]string{"repository": expected.Repository, "channel": "development", "release": expected.Release, "revision": expected.SourceSHA, "tree": c.SourceTree()}
	suites := [][]any{}
	for _, suite := range []string{"noble", "resolute"} {
		pin, digest, err := HostPackagePlanForSuite(suite)
		if err != nil {
			return nil, err
		}
		suites = append(suites, []any{suite, digest, len(pin.Packages)})
	}
	// Compare canonical values for only the identity fields. Whitespace and
	// JSON key ordering have no meaning outside the authenticated file hash.
	var supplied map[string]string
	if json.Unmarshal(plan.Root, &supplied) != nil || !maps.Equal(root, supplied) {
		return nil, ErrPreparationConfig
	}
	want, _ := json.Marshal(suites)
	var got bytes.Buffer
	if json.Compact(&got, plan.Suites) != nil || !bytes.Equal(want, got.Bytes()) {
		return nil, ErrPreparationConfig
	}
	extra := map[string]initialMediaObject{}
	for name, raw := range plan.Objects {
		var o initialMediaObject
		if imageFields(raw, []string{"sha256", "size"}, nil) != nil || json.Unmarshal(raw, &o) != nil || !digestPattern.MatchString(o.SHA256) || o.Size <= 0 || o.Size > MaxImageArchiveBytes {
			return nil, ErrPreparationConfig
		}
		switch name {
		case initialQuorumOverlay, postgresArchiveName:
			extra[name] = o
		default:
			a, ok := c.Asset(name)
			if !ok || o.Size != a.Bytes || o.SHA256 != a.SHA256 {
				return nil, ErrPreparationConfig
			}
		}
	}
	if len(extra) != 2 || extra[initialQuorumOverlay].SHA256 != plan.Overlay || extra[initialQuorumOverlay].Size > 64<<10 {
		return nil, ErrPreparationConfig
	}
	return extra, nil
}
