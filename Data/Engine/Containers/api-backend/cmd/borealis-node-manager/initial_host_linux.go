package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"

	"borealis/api-backend/internal/clusterbootstrap"
)

// The first host is never a joining SSH session. Do not create this directory
// or assume a fresh installation while opening a controller observation.
// ProtectSystem=strict leaves the manager's configuration tree writable for
// the existing exclusive lock. The 0700 journal is a sibling of the projected
// observation directory and must never be mounted into a Pod.
const initialJournalPath = "/etc/borealis/initial-bootstrap"

type installedInitialHost struct {
	mu sync.Mutex
	// Immutable content only. Never cache current custody or voter authority.
	completion, image string
}

// Only the originating singleton may use this path. Replacement membership
// and a different installed revision require independent current evidence.
func (m *manager) voterHost(ctx context.Context) (voterHostIdentity, error) {
	var none voterHostIdentity
	h := m.installed
	if !clusterbootstrap.PrivateInitialization || h == nil || os.Geteuid() != 0 || bootstrapSourceSafeDirectory(initialJournalPath) != nil {
		return none, clusterbootstrap.ErrSessionAuthority
	}
	p, err := clusterbootstrap.InspectInitialReceipt(ctx, initialJournalPath)
	if err != nil || !p.Reached(clusterbootstrap.InitialReady) {
		return none, clusterbootstrap.ErrSessionAuthority
	}
	q, err := initialVoterIdentity(p, m.nodeName)
	if err != nil {
		return none, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	marker, err := readBootstrapPublicFile(defaultRevisionPath, 128)
	process, procErr := os.Stat("/proc/self/exe")
	installed, fileErr := os.Lstat(preparedManagerBinary)
	if err != nil || strings.TrimSpace(string(marker)) != q.Revision || procErr != nil || fileErr != nil || !installed.Mode().IsRegular() ||
		!os.SameFile(process, installed) || ctx.Err() != nil {
		return none, clusterbootstrap.ErrSessionAuthority
	}
	if h.completion != q.Completion {
		image, err := initialControllerImage(p.Identity.Intent)
		if err != nil {
			return none, err
		}
		h.completion, h.image = q.Completion, image
	}
	q.Image = h.image
	return q, ctx.Err()
}

func initialVoterIdentity(p clusterbootstrap.InitialReceipt, node string) (voterHostIdentity, error) {
	var none voterHostIdentity
	s, b := p.Binding.Seed, p.Binding
	if !p.Valid(p.Identity.Intent) || !p.Reached(clusterbootstrap.InitialReady) || !nodePattern.MatchString(node) || !snapshotReleasePattern.MatchString(p.Identity.Intent.Release) {
		return none, clusterbootstrap.ErrSessionAuthority
	}
	seen := map[string]bool{}
	for _, id := range []string{s.ClusterID, b.KubeSystemUID, p.Identity.NodeUID, p.ControllerUID} {
		if !clusterUUIDPattern.MatchString(id) || seen[id] {
			return none, clusterbootstrap.ErrSessionAuthority
		}
		seen[id] = true
	}
	intent, err := json.Marshal(p.Identity.Intent)
	if err != nil {
		return none, err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return none, err
	}
	return voterHostIdentity{Installation: s.ClusterID, Namespace: b.KubeSystemUID, NodeUID: p.Identity.NodeUID, Node: node, MachineID: s.MachineID,
		Deployment: p.ControllerUID, Revision: s.SourceSHA, Binding: fmt.Sprintf("sha256:%x", sha256.Sum256(intent)),
		Completion: fmt.Sprintf("sha256:%x", sha256.Sum256(raw)), VoterID: p.Identity.VoterID}, nil
}

func initialControllerImage(intent clusterbootstrap.InitialIntent) (string, error) {
	parent := os.Getenv("BOREALIS_ENGINE_DEVELOPMENT_CANDIDATES")
	catalog, raw, err := clusterbootstrap.ReadDevelopmentCatalog(parent, intent.Release, intent.Seed.SourceSHA, envDefault("BOREALIS_ENGINE_GITHUB_REPOSITORY", "bunny-lab-io/Borealis"))
	if err != nil || intent.ManifestDigest != fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) {
		return "", clusterbootstrap.ErrPreparationConfig
	}
	manifest, err := readBootstrapManifest(parent, catalog)
	if err != nil || verifyServingDevelopmentHelper("/proc/self/exe", preparedManagerBinary, defaultRevisionPath, manifest.ManagerSHA256(), intent.Seed.SourceSHA) != nil {
		return "", clusterbootstrap.ErrPreparationConfig
	}
	inventory, err := catalog.ReadImageInventory(parent)
	if err != nil {
		return "", err
	}
	image := inventory.PinnedImages()["api-backend"]
	if !(clusterbootstrap.InitialWorkload{Role: "api-backend"}).ValidImage(image) {
		return "", clusterbootstrap.ErrImageArchive
	}
	return image, nil
}
