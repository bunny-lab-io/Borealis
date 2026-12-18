package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

func bootstrapArtifactAction(action string) bool {
	return action == "publish_prejoin_artifacts" || action == "continue_prejoin_artifacts" || action == "reconcile_prejoin_artifacts" || bootstrapK3sAction(action) || bootstrapK3sConfigurationAction(action) || bootstrapK3sStartupAction(action)
}

func bootstrapPreparedManagerPhase(action string, initial bool) bool {
	return action == "reconcile_prejoin_identity_activation" || action == "inspect_preparation_progress" || action == "activate_prejoin_identity" && !initial
}

func bootstrapManagerFilesAbsent(root *os.Root) bool {
	return bootstrapDockerPathAbsent(root, "etc/borealis") && bootstrapDockerPathAbsent(root, bootstrapK3sManagerFenceDir) &&
		bootstrapDockerPathAbsent(root, strings.TrimPrefix(preparedManagerBinary, "/")) &&
		bootstrapDockerPathAbsent(root, strings.TrimPrefix(preparedManagerUnit, "/"))
}

func checkBootstrapManagerAbsent(ctx context.Context) error {
	root, err := os.OpenRoot("/")
	if err != nil {
		return errBootstrapSource
	}
	defer root.Close()
	if !bootstrapManagerFilesAbsent(root) {
		return bootstrapSourceStage("node_manager.unexpected")
	}
	return observeBootstrapAbsentUnits(ctx, []string{defaultServiceName})
}

var bootstrapArtifactScratch = regexp.MustCompile(`^\.borealis-artifact-[a-f0-9]{64}$`)

// This bounded inert-path observation grants neither publication nor completion.
// Exact archive identities/hashes and ordered source extras are proved by the
// journaled complete-artifact transaction after all input has authenticated.
// Existing source/host actions retain their own stricter absence boundaries.
func verifyBootstrapArtifactPaths(root *os.Root, expected clusterbootstrap.PreparationExpected, action string, initial bool) error {
	if root == nil || expected.Validate() != nil || !bootstrapArtifactAction(action) {
		return errBootstrapSource
	}
	// Earlier artifact actions require actual service-file absence even when
	// systemd still caches not-found after a foreign or interrupted file write.
	starting := bootstrapK3sStartupAction(action)
	runtime := starting && !(initial && action == "start_prepared_k3s")
	configuration := bootstrapK3sConfigurationAction(action) || starting
	freshService := !configuration && !bootstrapK3sAction(action) || initial && action == "install_prejoin_k3s"
	if verifyBootstrapK3sFilePrefixAt(root, expected, configuration, freshService, bootstrapPreparedManagerPhase(action, initial)) != nil {
		return errBootstrapSource
	}
	for _, path := range []string{"etc/borealis", "var/lib/kubelet", "etc/kubernetes"} {
		if !bootstrapDockerPathAbsent(root, path) {
			if path == "etc/borealis" && bootstrapPreparedManagerPhase(action, initial) {
				// The independent service proof checks both files and their contents.
				info, err := root.Lstat(path)
				if err == nil && info.Mode() == os.ModeDir|0750 && proveBootstrapHostDirectory(root, path, map[string]bool{filepath.Base(defaultRevisionPath): false, filepath.Base(defaultSecretPath): false}) == nil {
					continue
				}
			}
			if runtime && path != "etc/borealis" {
				if _, err := bootstrapHostFileAncestors(root, []bootstrapHostFile{{path: filepath.Join(path, "observation")}}); err == nil {
					continue
				}
			}
			return errBootstrapSource
		}
	}
	hostErr := proveBootstrapHostFilePrefix(root, expected, true)
	if configuration {
		hostErr = verifyBootstrapK3sJoinObservedPhase(root, expected, initial && action == "configure_prejoin_k3s", runtime)
	}
	if absent, err := bootstrapSourcePath(root, "opt/Borealis"); err != nil || absent || hostErr != nil {
		return errBootstrapSource
	}
	if initial && action == "publish_prejoin_artifacts" {
		if !bootstrapDockerPathAbsent(root, "var/lib/rancher/k3s") || !bootstrapDockerPathAbsent(root, "usr/local/bin/k3s") {
			return errBootstrapSource
		}
	}
	archives, pending := 0, 0
	seen := map[string]bool{}
	for _, directory := range []string{"var/lib/rancher/k3s", "var/lib/rancher/k3s/agent", "var/lib/rancher/k3s/agent/images"} {
		if bootstrapDockerPathAbsent(root, directory) {
			continue
		}
		if _, err := bootstrapHostFileAncestors(root, []bootstrapHostFile{{path: filepath.Join(directory, "observation")}}); err != nil {
			return errBootstrapSource
		}
		info, err := root.Lstat(directory)
		if err != nil || info.Mode().Perm() != 0700 {
			return errBootstrapSource
		}
		// K3s owns its payload/datastore/agent directories after startup. Keep
		// archive directory exact; complete transaction still hashes all37 files.
		if runtime && directory != "var/lib/rancher/k3s/agent/images" {
			continue
		}
		entries, err := bootstrapArtifactDirectory(root, directory, 37)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if directory != "var/lib/rancher/k3s/agent/images" {
				want := "agent"
				if directory == "var/lib/rancher/k3s/agent" {
					want = "images"
				}
				if entry.Name() != want || !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
					return errBootstrapSource
				}
				continue
			}
			name := entry.Name()
			if name == clusterbootstrap.K3sImportCacheName {
				info, err := root.Lstat(filepath.Join(directory, name))
				if err != nil || !clusterbootstrap.ValidK3sImportCache(info, runtime) {
					return errBootstrapSource
				}
				continue
			}
			if bootstrapArtifactScratch.MatchString(name) {
				pending++
			} else {
				role := clusterbootstrap.PairedArchiveRole(name)
				if role == "" || seen[role] {
					return errBootstrapSource
				}
				seen[role] = true
				archives++
			}
			if bootstrapArtifactFileMetadata(root, filepath.Join(directory, name), 0600, clusterbootstrap.MaxImageArchiveBytes, false) != nil {
				return errBootstrapSource
			}
		}
	}
	if archives > 34 || pending > 1 {
		return errBootstrapSource
	}
	entries, err := bootstrapArtifactDirectory(root, "usr/local/bin", 4097)
	if err != nil {
		return err
	}
	binarySeen := false
	for _, entry := range entries {
		name := entry.Name()
		if name != "k3s" && !strings.HasPrefix(name, ".borealis-artifact-") {
			continue
		}
		if archives != 34 || pending != 0 || binarySeen {
			return errBootstrapSource
		}
		binarySeen = true
		mode := os.FileMode(0755)
		if name != "k3s" {
			if !bootstrapArtifactScratch.MatchString(name) {
				return errBootstrapSource
			}
			pending++
			info, err := root.Lstat(filepath.Join("usr/local/bin", name))
			if err != nil {
				return errBootstrapSource
			}
			mode = info.Mode()
			if mode != 0600 && mode != 0755 {
				return errBootstrapSource
			}
		}
		if bootstrapArtifactFileMetadata(root, filepath.Join("usr/local/bin", name), mode, clusterbootstrap.K3sPins().Binary.Size, name == "k3s") != nil {
			return errBootstrapSource
		}
	}
	if pending > 1 {
		return errBootstrapSource
	}
	return nil
}

func bootstrapArtifactDirectory(root *os.Root, path string, bound int) ([]os.DirEntry, error) {
	if _, err := bootstrapHostFileAncestors(root, []bootstrapHostFile{{path: filepath.Join(path, "observation")}}); err != nil {
		return nil, errBootstrapSource
	}
	dir, err := root.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, errBootstrapSource
	}
	entries, readErr := dir.ReadDir(bound)
	closeErr := dir.Close()
	if readErr != nil && !errors.Is(readErr, io.EOF) || closeErr != nil || len(entries) >= bound {
		return nil, errBootstrapSource
	}
	return entries, nil
}

func bootstrapArtifactFileMetadata(root *os.Root, path string, mode os.FileMode, maximum int64, exact bool) error {
	info, err := root.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode() != mode || info.Size() < 0 || info.Size() > maximum || exact && info.Size() != maximum {
		return errBootstrapSource
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(owner.Uid) != os.Geteuid() || int(owner.Gid) != os.Getegid() || owner.Nlink != 1 {
		return errBootstrapSource
	}
	return nil
}
