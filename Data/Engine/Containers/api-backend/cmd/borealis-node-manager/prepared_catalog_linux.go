package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	cb "borealis/api-backend/internal/clusterbootstrap"
)

func preparedCatalogMarker() bootstrapHostFile {
	return bootstrapHostFile{"etc/borealis/development-catalog.env", 0600, []byte(voterCatalogEnv + "=" + voterCatalogPath + "\n"), ".borealis-catalog.pending"}
}

func preparedManagerConfiguration(root *os.Root, gid int, catalog bool) bool {
	entries := map[string]bool{filepath.Base(defaultRevisionPath): false, filepath.Base(defaultSecretPath): false}
	if cb.PrivateInitialization {
		entries[filepath.Base(cb.VoterDirectory)] = true
		if !preparedVoterDirectory(root, gid) {
			return false
		}
	}
	if catalog {
		marker := preparedCatalogMarker()
		if !cb.PrivateInitialization || cb.IsPairExecutor() || proveBootstrapHostFile(root, marker) != nil {
			return false
		}
		entries[filepath.Base(marker.path)] = false
	}
	return proveBootstrapHostDirectory(root, "etc/borealis", entries) == nil
}

func preparedGroupDirectory(root *os.Root, path string, gid int, create bool, boundary func() error) bool {
	if boundary() != nil {
		return false
	}
	if create && (root.Mkdir(path, 0700) != nil || root.Chown(path, 0, gid) != nil || root.Chmod(path, 0750) != nil ||
		syncBootstrapHostDirectory(root, path) != nil || syncBootstrapHostDirectory(root, filepath.Dir(path)) != nil) {
		return false
	}
	st, err := root.Lstat(path)
	if err != nil || st.Mode() != os.ModeDir|0750 {
		return false
	}
	owner, ok := st.Sys().(*syscall.Stat_t)
	return ok && owner.Uid == 0 && int(owner.Gid) == gid
}

// Within the original activation and both host and identity locks only.
// A new joining host receives public identity metadata only. There is no
// write into a pre-existing catalog, upgrade selection or release source.
func preparedCatalog(ctx context.Context, root *os.Root, c cb.MemberCatalog, manager string, gid int, create bool, boundary func() error) error {
	base := strings.TrimPrefix(voterCatalogPath, "/")
	parent := filepath.Dir(base)
	if c.Verify(manager) != nil || boundary() != nil || bootstrapHostParents(ctx, root, parent, boundary, create) != nil {
		return errBootstrapSource
	}
	if create {
		dir, err := root.OpenRoot(parent)
		if err != nil {
			return errBootstrapSource
		}
		defer dir.Close()
		if c.CheckCapacity(dir) != nil {
			return errBootstrapSource
		}
	}
	id := c.Source.Release
	generation := base + "/" + id
	for _, path := range []string{base, generation, generation + "/bootstrap", generation + "/image"} {
		if !preparedGroupDirectory(root, path, gid, create, boundary) {
			return errBootstrapSource
		}
	}
	for _, item := range []struct{ path, data string }{
		{"development-identity.json", c.Source.Development},
		{"development-manifest.json", c.Manifest},
		{"bootstrap/" + cb.ManifestName, c.Bootstrap},
		{"image/" + cb.ImageInventoryName, c.Images},
	} {
		file := bootstrapHostFile{generation + "/" + item.path, 0640, []byte(item.data), ".borealis-catalog.pending"}
		if boundary() != nil || create && publishBootstrapHostFileGroup(root, file, gid, boundary) != nil || proveBootstrapHostFileGroup(root, file, gid) != nil {
			return errBootstrapSource
		}
	}
	if proveBootstrapHostDirectory(root, base, map[string]bool{id: true}) != nil ||
		proveBootstrapHostDirectory(root, generation, map[string]bool{"development-identity.json": false, "development-manifest.json": false, "bootstrap": true, "image": true}) != nil ||
		proveBootstrapHostDirectory(root, generation+"/bootstrap", map[string]bool{cb.ManifestName: false}) != nil ||
		proveBootstrapHostDirectory(root, generation+"/image", map[string]bool{cb.ImageInventoryName: false}) != nil {
		return errBootstrapSource
	}
	return boundary()
}
