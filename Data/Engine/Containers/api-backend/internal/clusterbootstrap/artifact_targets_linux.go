package clusterbootstrap

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
)

type prejoinArtifactTargets struct{ system, source *os.Root }

func (t prejoinArtifactTargets) destination(file prejoinArtifactFile) (*os.Root, string) {
	if strings.HasPrefix(file.path, "opt/Borealis/") {
		return t.source, strings.TrimPrefix(file.path, "opt/Borealis/")
	}
	return t.system, file.path
}

func artifactPathAbsent(root *os.Root, path string) bool {
	_, err := root.Lstat(path)
	return os.IsNotExist(err)
}

// No prior K3s tree, binary or either generated source file can enter a fresh
// publication. Existing private/source/system parents must already be safe.
func (t prejoinArtifactTargets) fresh(ctx context.Context, plan prejoinArtifactPlan, input string, check func(context.Context) error) error {
	if t.system == nil || t.source == nil || len(plan.files) != 37 || !digestPattern.MatchString(plan.digest) || !digestPattern.MatchString(input) || imageBoundary(ctx, check) != nil {
		return ErrImageArchive
	}
	for _, path := range []string{"var/lib/observation", "usr/local/bin/observation"} {
		if _, err := prejoinArtifactParents(t.system, path); err != nil {
			return ErrImageArchive
		}
	}
	if !artifactPathAbsent(t.system, "var/lib/rancher") {
		if _, err := prejoinArtifactParents(t.system, "var/lib/rancher/observation"); err != nil {
			return ErrImageArchive
		}
	}
	if _, err := prejoinArtifactParents(t.source, "Engine/Deploy/observation"); err != nil {
		return ErrImageArchive
	}
	if !artifactPathAbsent(t.system, "var/lib/rancher/k3s") {
		return ErrImageArchive
	}
	for _, file := range plan.files {
		root, path := t.destination(file)
		if !artifactPathAbsent(root, path) || !artifactPathAbsent(root, filepath.Join(filepath.Dir(path), prejoinArtifactPending(input, file.path))) {
			return ErrImageArchive
		}
	}
	if artifactScratchAbsent(t.system, "usr/local/bin") != nil || artifactScratchAbsent(t.source, "Engine/Deploy") != nil {
		return ErrImageArchive
	}
	return imageBoundary(ctx, check)
}

func artifactScratchAbsent(root *os.Root, path string) error {
	if _, err := prejoinArtifactParents(root, filepath.Join(path, "observation")); err != nil {
		return ErrImageArchive
	}
	dir, err := root.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return ErrImageArchive
	}
	entries, readErr := dir.ReadDir(4097)
	closeErr := dir.Close()
	if readErr != nil && !errors.Is(readErr, io.EOF) || closeErr != nil || len(entries) > 4096 {
		return ErrImageArchive
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".borealis-artifact-") {
			return ErrImageArchive
		}
	}
	return nil
}

// Every created directory belongs to this fresh, journaled publication. Existing
// /var/lib/rancher metadata is preserved; no permission repair or runtime starts.
func (t prejoinArtifactTargets) directories(ctx context.Context, check func(context.Context) error) error {
	base, err := prejoinArtifactParents(t.system, "var/lib/observation")
	if err != nil {
		return ErrImageArchive
	}
	for _, path := range []string{"var/lib/rancher", "var/lib/rancher/k3s", "var/lib/rancher/k3s/agent", "var/lib/rancher/k3s/agent/images"} {
		if imageBoundary(ctx, check) != nil {
			return ErrSessionAuthority
		}
		current, err := prejoinArtifactParents(t.system, filepath.Join(filepath.Dir(path), "observation"))
		if err != nil {
			return ErrImageArchive
		}
		for name, identity := range base {
			if current[name] != identity {
				return ErrImageArchive
			}
		}
		if path == "var/lib/rancher" && !artifactPathAbsent(t.system, path) {
			base, err = prejoinArtifactParents(t.system, filepath.Join(path, "observation"))
			if err != nil {
				return ErrImageArchive
			}
			continue
		}
		if t.system.Mkdir(path, 0700) != nil || t.system.Chmod(path, 0700) != nil {
			return ErrImageArchive
		}
		parent, err := t.system.OpenFile(filepath.Dir(path), os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return ErrImageArchive
		}
		syncErr, closeErr := parent.Sync(), parent.Close()
		if syncErr != nil || closeErr != nil {
			return ErrImageArchive
		}
		base, err = prejoinArtifactParents(t.system, filepath.Join(path, "observation"))
		if err != nil || imageBoundary(ctx, check) != nil {
			return ErrImageArchive
		}
	}
	if imageBoundary(ctx, check) != nil {
		return ErrSessionAuthority
	}
	return enableK3sImportCache(t.system, filepath.Join("var/lib/rancher/k3s/agent/images", K3sImportCacheName), false)
}

func (t prejoinArtifactTargets) publish(ctx context.Context, plan prejoinArtifactPlan, input string, check func(context.Context) error) error {
	return t.publishWithSource(ctx, plan, input, check, check, check)
}

func (t prejoinArtifactTargets) publishWithSource(ctx context.Context, plan prejoinArtifactPlan, input string, current, check, sourceProof func(context.Context) error) error {
	if imageBoundary(ctx, check) != nil || imageBoundary(ctx, sourceProof) != nil || t.fresh(ctx, plan, input, check) != nil || t.directories(ctx, check) != nil {
		return ErrImageArchive
	}
	return t.publishSuffix(ctx, plan, input, current, check, sourceProof, archiveContinuation{})
}

// Only the next inert archive may have zero-filled or digest-complete scratch.
// Never accept it as a publication or replace a file containing unknown bytes.
type archiveContinuation struct {
	skip     int
	reserved os.FileInfo
}

func (t prejoinArtifactTargets) archivePrefix(ctx context.Context, plan prejoinArtifactPlan, input string, check func(context.Context) error) (archiveContinuation, error) {
	const dir = "var/lib/rancher/k3s/agent/images"
	var prefix archiveContinuation
	if len(plan.files) != 37 || plan.published || imageBoundary(ctx, check) != nil {
		return prefix, ErrImageArchive
	}
	pending := ""
	for i, f := range plan.files {
		root, path := t.destination(f)
		next := i == prefix.skip && root == t.system && filepath.Dir(path) == dir && f.mode == 0600
		scratch := filepath.Join(filepath.Dir(path), prejoinArtifactPending(input, f.path))
		if !artifactPathAbsent(root, scratch) {
			if !next || !artifactPathAbsent(root, path) {
				return prefix, ErrImageArchive
			}
			info, _, err := inspectArchiveScratch(ctx, root, scratch, f, check)
			if err != nil {
				var reason artifactPublicationCheck
				if errors.As(err, &reason) {
					return prefix, &ArtifactPublicationFailure{ordinal: i + 1, check: reason}
				}
				return prefix, err
			}
			prefix.reserved = info
			pending = filepath.Base(scratch)
		}
		if artifactPathAbsent(root, path) {
			continue
		}
		if !next || pending != "" {
			return prefix, ErrImageArchive
		}
		prefix.skip++
	}
	info, err := t.system.Lstat(filepath.Join(dir, K3sImportCacheName))
	if err != nil || !ValidK3sImportCache(info, false) {
		return prefix, ErrImageArchive
	}
	return prefix, t.verifyFiles(ctx, plan.files[:prefix.skip], input, check, false, false, pending)
}

func (t prejoinArtifactTargets) publishSuffix(ctx context.Context, plan prejoinArtifactPlan, input string, current, check, sourceProof func(context.Context) error, prefix archiveContinuation) error {
	for i, file := range plan.files {
		if i < prefix.skip {
			continue
		}
		root, path := t.destination(file)
		// Inert archives and the inactive K3s executable never read or change
		// the checkout. Their input streams have independent catalog digests.
		// Only the two checkout writes need its content proof around rename.
		checkDestination := check
		// The journal and identity locks stay held. An inert, individually
		// authenticated archive cannot execute or read the Engine identity.
		// Keep the host/boot/lease and parent checks for each archive. Repeat
		// consumer quiescence before publishing the executable or checkout.
		if root == t.system && filepath.Dir(path) == "var/lib/rancher/k3s/agent/images" && file.mode == 0600 {
			checkDestination = current
		}
		var checkCheckout func(context.Context) error
		if root == t.source {
			checkCheckout = sourceProof
		}
		var reserved os.FileInfo
		if i == prefix.skip {
			reserved = prefix.reserved
		}
		if err := publishPrejoinArtifactFileGuarded(ctx, root, file, path, input, current, checkDestination, checkCheckout, reserved); err != nil {
			var check artifactPublicationCheck
			if errors.As(err, &check) {
				return &ArtifactPublicationFailure{ordinal: i + 1, check: check}
			}
			return ErrImageArchive
		}
	}
	if imageBoundary(ctx, sourceProof) != nil {
		return ErrImageArchive
	}
	if imageBoundary(ctx, check) != nil || t.prove(ctx, plan, input, current) != nil {
		return ErrImageArchive
	}
	return imageBoundary(ctx, check)
}

func (t prejoinArtifactTargets) prove(ctx context.Context, plan prejoinArtifactPlan, input string, check func(context.Context) error) error {
	return t.provePhase(ctx, plan, input, check, false)
}

// Running K3s owns its datastore/payload/agent tree. All staged files and the
// archive-only images directory remain exact; native running proof owns the
// service/process/CA/Node/member boundary. Earlier callers never opt into this.
func (t prejoinArtifactTargets) proveRunning(ctx context.Context, plan prejoinArtifactPlan, input string, check func(context.Context) error) error {
	return t.provePhase(ctx, plan, input, check, true)
}

func (t prejoinArtifactTargets) provePhase(ctx context.Context, plan prejoinArtifactPlan, input string, check func(context.Context) error, running bool) error {
	if t.system == nil || t.source == nil || len(plan.files) != 37 || !digestPattern.MatchString(plan.digest) || !digestPattern.MatchString(input) || imageBoundary(ctx, check) != nil {
		return ErrImageArchive
	}
	return t.verifyFiles(ctx, plan.files, input, check, running, plan.published, "")
}
func (t prejoinArtifactTargets) verifyFiles(ctx context.Context, files []prejoinArtifactFile, input string, check func(context.Context) error, running, published bool, pending string) error {
	// Exact pre-start K3s tree: no token, datastore, extra archive or subdirectory.
	want := map[string]map[string]bool{"var/lib/rancher/k3s": {"agent": true}, "var/lib/rancher/k3s/agent": {"images": true}, "var/lib/rancher/k3s/agent/images": {}}
	if pending != "" {
		want["var/lib/rancher/k3s/agent/images"][pending] = false
	}
	if running {
		delete(want, "var/lib/rancher/k3s")
		delete(want, "var/lib/rancher/k3s/agent")
	}
	for _, file := range files {
		if filepath.Dir(file.path) == "var/lib/rancher/k3s/agent/images" {
			want[filepath.Dir(file.path)][filepath.Base(file.path)] = false
		}
	}
	for path, names := range want {
		before, err := prejoinArtifactParents(t.system, filepath.Join(path, "observation"))
		if err != nil {
			return ErrImageArchive
		}
		info, err := t.system.Lstat(path)
		if err != nil || info.Mode().Perm() != 0700 {
			return ErrImageArchive
		}
		dir, err := t.system.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return ErrImageArchive
		}
		entries, readErr := dir.ReadDir(38)
		closeErr := dir.Close()
		if readErr != nil && !errors.Is(readErr, io.EOF) || closeErr != nil {
			return ErrImageArchive
		}
		matched := 0
		for _, entry := range entries {
			if path == "var/lib/rancher/k3s/agent/images" && entry.Name() == K3sImportCacheName {
				info, err := t.system.Lstat(filepath.Join(path, entry.Name()))
				if err != nil || !ValidK3sImportCache(info, running) {
					return ErrImageArchive
				}
				continue
			}
			matched++
			directory, exists := names[entry.Name()]
			if !exists || entry.IsDir() != directory || entry.Type()&os.ModeSymlink != 0 {
				return ErrImageArchive
			}
		}
		if matched != len(names) {
			return ErrImageArchive
		}
		after, err := prejoinArtifactParents(t.system, filepath.Join(path, "observation"))
		if err != nil || !reflect.DeepEqual(before, after) || imageBoundary(ctx, check) != nil {
			return ErrImageArchive
		}
	}
	for i, file := range files {
		root, path := t.destination(file)
		// Only archives already journaled as applied can use metadata here.
		// Imported image digests are checked before paired application admission.
		hash := !published || filepath.Dir(file.path) != "var/lib/rancher/k3s/agent/images"
		if imageBoundary(ctx, check) != nil {
			return ErrImageArchive
		}
		if checkPrejoinArtifactFile(ctx, root, path, file, hash) != nil {
			return &ArtifactPublicationFailure{ordinal: i + 1, check: "retained_file"}
		}
		if !artifactPathAbsent(root, filepath.Join(filepath.Dir(path), prejoinArtifactPending(input, file.path))) {
			return ErrImageArchive
		}
	}
	if artifactScratchAbsent(t.system, "usr/local/bin") != nil || artifactScratchAbsent(t.source, "Engine/Deploy") != nil {
		return ErrImageArchive
	}
	return imageBoundary(ctx, check)
}
