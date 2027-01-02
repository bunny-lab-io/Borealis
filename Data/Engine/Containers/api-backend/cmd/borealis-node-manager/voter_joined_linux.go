package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	cb "borealis/api-backend/internal/clusterbootstrap"
)

// Only the private prejoin installer creates this mount point. The listener
// may start during preparation, but it cannot serve before journal settlement
// and the independently controlled boot enablement of this admitted voter.
func preparedVoterDirectory(root *os.Root, gid int) bool {
	path := strings.TrimPrefix(cb.VoterDirectory, "/")
	st, err := root.Lstat(path)
	if err != nil || st.Mode() != os.ModeDir|0750 {
		return false
	}
	owner, ok := st.Sys().(*syscall.Stat_t)
	if !ok || owner.Uid != 0 || int(owner.Gid) != gid {
		return false
	}
	name := filepath.Base(cb.VoterSocket)
	socket, err := root.Lstat(filepath.Join(path, name))
	if errors.Is(err, os.ErrNotExist) {
		return proveBootstrapHostDirectory(root, path, nil) == nil
	}
	if err != nil || socket.Mode() != os.ModeSocket|0660 {
		return false
	}
	so, ok := socket.Sys().(*syscall.Stat_t)
	return ok && so.Uid == 0 && int(so.Gid) == gid && so.Nlink == 1 && proveBootstrapHostDirectory(root, path, map[string]bool{name: false}) == nil
}

func installedVoterPeer(root *os.Root) bool {
	missing, err := bootstrapSourcePath(root, strings.TrimPrefix(initialJournalPath, "/"))
	if err != nil || !missing || !preparedVoterDirectory(root, actionRuntimeID) {
		return false
	}
	missing, err = bootstrapSourcePath(root, strings.TrimPrefix(bootstrapMutationRoot, "/"))
	return err == nil && !missing
}

// The listener handles one proof at a time. Reuse only verified content for
// the same executable inode, source and immutable manifest. No lease, host
// journal, Pod, boot, placement or cluster observation is cached here.
type joinedVoterPins struct {
	source     cb.Expected
	executable os.FileInfo
	image      cb.ImageArchiveProof
}

func (p *joinedVoterPins) verifiedImage(ctx context.Context, source cb.Expected) (cb.ImageArchiveProof, error) {
	var none cb.ImageArchiveProof
	installed, err := os.Lstat(preparedManagerBinary)
	process, procErr := os.Stat("/proc/self/exe")
	marker, readErr := readBootstrapPublicFile(defaultRevisionPath, 128)
	if err != nil || procErr != nil || readErr != nil || strings.TrimSpace(string(marker)) != source.SourceSHA ||
		!sourceKubeletExecutableUnchanged(process, installed) {
		return none, cb.ErrSessionAuthority
	}
	if p.source == source && sourceKubeletExecutableUnchanged(p.executable, process) {
		return p.image, ctx.Err()
	}
	// A surviving controller must have the authenticated candidate metadata
	// locally. An old manager or an unverified image manifest cannot substitute.
	catalog, _, err := cb.ReadDevelopmentCatalog(voterCatalogPath, source.Release, source.SourceSHA, source.Repository)
	if err != nil || catalog.Expected() != source {
		return none, cb.ErrSessionAuthority
	}
	manifest, err := readBootstrapManifest(voterCatalogPath, catalog)
	if err != nil || verifyServingDevelopmentHelper("/proc/self/exe", preparedManagerBinary, defaultRevisionPath, manifest.ManagerSHA256(), source.SourceSHA) != nil {
		return none, cb.ErrSessionAuthority
	}
	inv, err := catalog.ReadImageInventory(voterCatalogPath)
	if err != nil {
		return none, err
	}
	image, err := controllerImage(ctx, inv)
	if err != nil {
		return none, err
	}
	*p = joinedVoterPins{source, process, image}
	return p.image, ctx.Err()
}

func joinedBootEnabled(root *os.Root) bool {
	for _, path := range []string{memberFencePath, memberFenceDropIn, initialJournalPath} {
		if _, err := root.Lstat(strings.TrimPrefix(path, "/")); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	const unit = "etc/systemd/system/k3s.service"
	target, err := root.Readlink("etc/systemd/system/multi-user.target.wants/k3s.service")
	if err != nil || target != "/"+unit && target != "../k3s.service" {
		return false
	}
	info, err := root.Lstat(unit)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 {
		return false
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	return ok && owner.Uid == 0
}

// The authenticated caller owns SQL admission and the Deployment-to-RS
// check. The local manager verifies the original independent host receipt,
// assigned Pod, process, placement and actual K3s voter. Neither can grant
// execution or launch a bootstrap action through this protocol.
func (m *manager) readJoinedVoter(ctx context.Context, q cb.VoterRequest, check func(context.Context) error) (cb.VoterObservation, error) {
	var sample cb.VoterObservation
	if m.installed != nil || m.joined == nil || m.nodeName != q.Node || !m.memberLifecycle.TryLock() {
		return sample, cb.ErrSessionAuthority
	}
	defer m.memberLifecycle.Unlock()
	root, err := os.OpenRoot("/")
	if err != nil {
		return sample, cb.ErrSessionAuthority
	}
	defer root.Close()
	err = q.WithVoterPreparation(ctx, bootstrapMutationRoot, func(t cb.SessionBinding, source cb.Expected, _ func(context.Context) error) error {
		receipt := cb.PrejoinPreparationReceipt{RuntimeManifestSHA256: q.Joined.Manifest}
		if check(ctx) != nil || !joinedBootEnabled(root) || receipt.VerifyRuntimeManifest(ctx, root) != nil {
			return cb.ErrSessionAuthority
		}
		image, err := m.joined.verifiedImage(ctx, source)
		if err != nil {
			return err
		}
		host := voterHostIdentity{Installation: t.ClusterID, Node: t.Hostname, MachineID: t.MachineID, NodeUID: q.NodeUID, VoterID: q.Joined.ID,
			Revision: source.SourceSHA, Release: source.Release, Image: image.PinnedImage(), Import: image.Image}
		sample, err = readNativeVoter(ctx, host, q, check)
		if err != nil || check(ctx) != nil || !joinedBootEnabled(root) {
			return cb.ErrSessionAuthority
		}
		return ctx.Err()
	})
	if err != nil {
		return cb.VoterObservation{}, err
	}
	return sample, nil
}
