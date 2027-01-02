package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// The first host is never a joining SSH session. Do not create this directory
// or assume a fresh installation while opening a controller observation.
// ProtectSystem=strict leaves the manager's configuration tree writable for
// the existing exclusive lock. The 0700 journal is a sibling of the projected
// observation directory and must never be mounted into a Pod.
const initialJournalPath = "/etc/borealis/initial-bootstrap"

type installedInitialHost struct {
	mu       sync.Mutex
	progress firstProgress
	// Cache only content already verified against this immutable intent.
	// Never cache the current journal, voting eligibility or a grant.
	pinned voterPin
	image  clusterbootstrap.ImageArchiveProof
}

// The original installer must establish the private custody directory
// before starting this manager. A joining member uses its own prepared
// journal. Neither its mount nor its listener may select the founder path.
// Opening an observation channel does not prove a complete installation.
func installedFirstHost(root *os.Root) *installedInitialHost {
	path := strings.TrimPrefix(initialJournalPath, "/")
	missing, err := bootstrapSourcePath(root, path)
	if err != nil || missing {
		return nil
	}
	info, err := root.Lstat(path)
	if err != nil || info.Mode() != os.ModeDir|0700 {
		return nil
	}
	return &installedInitialHost{}
}

// Only the originating singleton may use this path. Replacement membership
// and a different installed revision require independent current evidence.
func (m *manager) voterHost(ctx context.Context, request clusterbootstrap.VoterRequest) (voterHostIdentity, error) {
	p, image, err := m.installedReceipt(ctx, request)
	if err != nil {
		return voterHostIdentity{}, err
	}
	q, err := initialVoterIdentity(p, m.nodeName)
	if err != nil {
		return voterHostIdentity{}, err
	}
	q.Image, q.Import, q.Release, q.Revision = image.PinnedImage(), image.Image, request.Release, request.Revision
	return q, ctx.Err()
}

func (m *manager) installedReceipt(ctx context.Context, q clusterbootstrap.VoterRequest) (clusterbootstrap.InitialReceipt, clusterbootstrap.ImageArchiveProof, error) {
	var none clusterbootstrap.InitialReceipt
	var empty clusterbootstrap.ImageArchiveProof
	h := m.installed
	if !clusterbootstrap.PrivateInitialization || h == nil || os.Geteuid() != 0 || bootstrapSourceSafeDirectory(initialJournalPath) != nil {
		return none, empty, clusterbootstrap.ErrSessionAuthority
	}
	p, err := clusterbootstrap.InspectInitialReceipt(ctx, initialJournalPath)
	if err != nil {
		return none, empty, err
	}
	intent := p.Identity.Intent
	h.mu.Lock()
	defer h.mu.Unlock()
	marker, err := readBootstrapPublicFile(defaultRevisionPath, 128)
	process, procErr := os.Stat("/proc/self/exe")
	installed, fileErr := os.Lstat(preparedManagerBinary)
	revision := strings.TrimSpace(string(marker))
	if err != nil || !shaPattern.MatchString(revision) || procErr != nil || fileErr != nil || !installed.Mode().IsRegular() ||
		!os.SameFile(process, installed) || ctx.Err() != nil {
		return none, empty, clusterbootstrap.ErrSessionAuthority
	}
	if q.Release == "" {
		// Startup only. A different revision needs a verified serving
		// controller and its selected generation before reporting a voter.
		q.Release, q.Revision = intent.Release, intent.Seed.SourceSHA
	} else if !q.Valid(time.Now()) || !p.Reached(clusterbootstrap.InitialReady) {
		return none, empty, clusterbootstrap.ErrSessionAuthority
	}
	pin, raw, err := m.voterGeneration(intent, q, revision, filepath.Dir(defaultRevisionPath))
	if err != nil {
		return none, empty, err
	}
	if h.pinned != pin {
		image, err := m.verifyVoterGeneration(ctx, pin, raw)
		if err != nil {
			return none, empty, err
		}
		h.pinned, h.image = pin, image
	}
	return p, h.image, ctx.Err()
}

// Recover the durable checkpoint and warm only immutable image pins on
// startup. The manager cannot infer intent from a directory or repeat an
// external action after its checkpoint. A failed observation keeps mutation
// unavailable without turning a temporary dependency into a restart loop.
func (m *manager) observeInitialStartup(parent context.Context) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(parent, 60*time.Second)
	defer cancel()
	p, _, err := m.installedReceipt(ctx, clusterbootstrap.VoterRequest{})
	if err == nil {
		_, err = verifyInitialMachine(m.nodeName, p.Binding.Seed.MachineID)
	}
	if err != nil {
		state := "unverified"
		if errors.Is(err, clusterbootstrap.ErrMutationBusy) {
			state = "busy"
		}
		log.Printf("initial custody %s node=%s elapsed=%s, bootstrap mutations unavailable", state, m.nodeName, time.Since(start))
		return
	}
	outcome := initialStartupCheckpoint(ctx, p)
	s := p.Binding.Seed
	log.Printf("initial custody node=%s operation=%s generation=%d checkpoint=%d status=%s elapsed=%s", m.nodeName, s.OperationID, s.Generation, p.Sequence, outcome, time.Since(start))
}

func initialStartupCheckpoint(ctx context.Context, p clusterbootstrap.InitialReceipt) string {
	if ctx.Err() != nil || !p.Valid(p.Identity.Intent) {
		return "unverified"
	}
	if p.Reached(clusterbootstrap.InitialBindServer) && !p.Reached(clusterbootstrap.BootstrapRecordDB) {
		if verifyInitialSignalProfile(ctx, p) != nil {
			return "signal policy unverified, initialization held"
		}
	}
	if step := p.PendingExternal(); step != clusterbootstrap.BootstrapHold {
		return "outcome must be reconciled for " + string(step)
	}
	if stage := p.NativeStage(); stage != "" {
		return "historical controller stage " + stage
	}
	return "installer continuation required"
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
		Deployment: p.ControllerUID, Revision: s.SourceSHA, Release: p.Identity.Intent.Release, Binding: fmt.Sprintf("sha256:%x", sha256.Sum256(intent)),
		Completion: fmt.Sprintf("sha256:%x", sha256.Sum256(raw)), VoterID: p.Identity.VoterID}, nil
}

// The immutable origin survives updates. A staged manifest can corroborate
// the specific ongoing update, never ordinary post-promotion authority.
type voterPin struct {
	intent            clusterbootstrap.InitialIntent
	release, revision string
	oldController     bool
	manifest          [32]byte
}

func (m *manager) voterGeneration(intent clusterbootstrap.InitialIntent, q clusterbootstrap.VoterRequest, revision, config string) (voterPin, []byte, error) {
	pin := voterPin{intent: intent, release: q.Release, revision: revision}
	original := q.Revision == intent.Seed.SourceSHA && q.Release == intent.Release
	reject := func() (voterPin, []byte, error) { return voterPin{}, nil, clusterbootstrap.ErrSessionAuthority }
	if revision == intent.Seed.SourceSHA {
		if !original {
			return reject()
		}
		return pin, nil, nil
	}
	// During a managed update the manager can be replaced before the
	// incumbent controller. Observe both verified images independently.
	staging := q.TargetSHA == revision && q.Operation != "" && q.Attempt > 0
	if q.TargetSHA != "" && !staging {
		return reject()
	}
	if original && staging {
		pin.oldController, pin.release = true, q.TargetRelease
	} else if q.Revision != revision || q.Release == intent.Release {
		return reject()
	}
	if !snapshotReleasePattern.MatchString(pin.release) {
		return reject()
	}
	dir, name := filepath.Join(m.repoRoot, "Engine", "Deploy"), "image-manifest.json"
	if staging {
		dir, name = config, "image-manifest-"+pin.release+".json"
	}
	d, err := openPromotionDirectory(dir)
	if err != nil {
		return reject()
	}
	defer d.Close()
	raw, err := readPromotionFile(d, name)
	if err != nil {
		return reject()
	}
	pin.manifest = sha256.Sum256(raw)
	return pin, raw, nil
}

func (m *manager) verifyVoterGeneration(ctx context.Context, pin voterPin, active []byte) (clusterbootstrap.ImageArchiveProof, error) {
	var none clusterbootstrap.ImageArchiveProof
	parent := os.Getenv(voterCatalogEnv)
	repository := envDefault("BOREALIS_ENGINE_GITHUB_REPOSITORY", "bunny-lab-io/Borealis")
	catalog, raw, err := clusterbootstrap.ReadDevelopmentCatalog(parent, pin.release, pin.revision, repository)
	if err != nil {
		return none, clusterbootstrap.ErrPreparationConfig
	}
	manifest, err := readBootstrapManifest(parent, catalog)
	if err != nil || verifyServingDevelopmentHelper("/proc/self/exe", preparedManagerBinary, defaultRevisionPath, manifest.ManagerSHA256(), pin.revision) != nil {
		return none, clusterbootstrap.ErrPreparationConfig
	}
	inventory, err := catalog.ReadImageInventory(parent)
	if err != nil {
		return none, err
	}
	intent := pin.intent
	if pin.revision != intent.Seed.SourceSHA {
		upgrade, ok := catalog.Upgrade()
		if !ok || upgrade.BaseSHA != intent.Seed.SourceSHA || !inventory.MatchesRuntimeManifest(active) ||
			m.verifyDevelopmentLineage(ctx, catalog, upgrade) != nil {
			return none, clusterbootstrap.ErrPreparationConfig
		}
		if pin.oldController {
			catalog, raw, err = clusterbootstrap.ReadDevelopmentCatalog(parent, intent.Release, intent.Seed.SourceSHA, repository)
			if err != nil {
				return none, err
			}
			inventory, err = catalog.ReadImageInventory(parent)
			if err != nil {
				return none, err
			}
		}
	}
	if (pin.revision == intent.Seed.SourceSHA || pin.oldController) && intent.ManifestDigest != fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) {
		return none, clusterbootstrap.ErrPreparationConfig
	}
	return controllerImage(ctx, inventory)
}

func controllerImage(ctx context.Context, inventory *clusterbootstrap.ImageInventory) (clusterbootstrap.ImageArchiveProof, error) {
	for _, image := range inventory.Images() {
		if image.Role == "api-backend" && (clusterbootstrap.InitialWorkload{Role: image.Role}).ValidImage(image.PinnedImage()) {
			return image, ctx.Err()
		}
	}
	return clusterbootstrap.ImageArchiveProof{}, clusterbootstrap.ErrImageArchive
}
