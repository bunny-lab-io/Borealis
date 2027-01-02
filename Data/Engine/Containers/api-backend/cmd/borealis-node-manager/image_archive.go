package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"encoding/json"
	"flag"
	"io"
	"os"
	"time"
)

// Internal release-packaging command; read-only, no daemon action/host import.
func imageArchiveProof(args []string) error {
	flags := flag.NewFlagSet("image-archive-proof", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	archive := flags.String("archive", "", "")
	role := flags.String("role", "", "")
	sha := flags.String("source-sha", "", "")
	if flags.Parse(args) != nil || flags.NArg() != 0 || len(*archive) == 0 || len(*archive) > 4096 {
		return clusterbootstrap.ErrImageArchive
	}
	return archiveProof(*archive, func(ctx context.Context, file *os.File, size int64) (any, error) {
		return clusterbootstrap.InspectImageArchive(ctx, file, size, *role, *sha)
	})
}

func k3sArchiveProof(args []string) error {
	flags := flag.NewFlagSet("k3s-archive-proof", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	archive := flags.String("archive", "", "")
	if flags.Parse(args) != nil || flags.NArg() != 0 || len(*archive) == 0 || len(*archive) > 4096 {
		return clusterbootstrap.ErrImageArchive
	}
	return archiveProof(*archive, func(ctx context.Context, file *os.File, size int64) (any, error) {
		return clusterbootstrap.InspectK3sArchive(ctx, file, size)
	})
}

func externalImageArchiveProof(args []string) error {
	flags := flag.NewFlagSet("external-image-proof", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	archive := flags.String("archive", "", "")
	reference := flags.String("reference", "", "")
	if flags.Parse(args) != nil || flags.NArg() != 0 || len(*archive) == 0 || len(*archive) > 4096 || clusterbootstrap.ExternalImageAssetName(*reference) == "" {
		return clusterbootstrap.ErrImageArchive
	}
	return archiveProof(*archive, func(ctx context.Context, file *os.File, size int64) (any, error) {
		return clusterbootstrap.InspectExternalImageArchive(ctx, file, size, *reference)
	})
}

func archiveProof(archive string, inspect func(context.Context, *os.File, int64) (any, error)) error {
	before, err := os.Lstat(archive)
	if err != nil || !before.Mode().IsRegular() {
		return clusterbootstrap.ErrImageArchive
	}
	f, err := os.Open(archive)
	if err != nil {
		return clusterbootstrap.ErrImageArchive
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(before, opened) || before.Size() != opened.Size() || before.ModTime() != opened.ModTime() {
		return clusterbootstrap.ErrImageArchive
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	proof, err := inspect(ctx, f, opened.Size())
	if err != nil {
		return err
	}
	after, err := f.Stat()
	if err != nil || after.Size() != opened.Size() || after.ModTime() != opened.ModTime() {
		return clusterbootstrap.ErrImageArchive
	}
	current, err := os.Lstat(archive)
	if err != nil || !os.SameFile(opened, current) || !current.Mode().IsRegular() {
		return clusterbootstrap.ErrImageArchive
	}
	return json.NewEncoder(os.Stdout).Encode(proof)
}

func developmentCandidateProof(args []string) error {
	flags := flag.NewFlagSet("development-candidate-proof", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	root := flags.String("root", "", "")
	id := flags.String("candidate", "", "")
	sha := flags.String("source-sha", "", "")
	repo := flags.String("repository", "bunny-lab-io/Borealis", "")
	if flags.Parse(args) != nil || flags.NArg() != 0 {
		return clusterbootstrap.ErrPreparationConfig
	}
	catalog, _, err := clusterbootstrap.ReadDevelopmentCatalog(*root, *id, *sha, *repo)
	if err != nil {
		return err
	}
	if err = catalog.VerifyReadOnly(context.Background(), *root); err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]string{"candidate": *id, "source_sha": *sha, "channel": "development", "artifact_verification": "passed"})
}

// verify-first-boot is a private, offline preflight. Accept exact expected
// identities independently of mutable files. Do not enter serve, open the
// action socket, read host credentials or authorize a mutation.
func verifyFirstBoot(ctx context.Context, args []string) error {
	if !clusterbootstrap.PrivateInitialization || len(args) != 3 || clusterbootstrap.IsPairExecutor() {
		return clusterbootstrap.ErrPreparationConfig
	}
	parent := os.Getenv("BOREALIS_ENGINE_DEVELOPMENT_CANDIDATES")
	c, _, err := clusterbootstrap.ReadDevelopmentCatalog(parent, args[0], args[1], envDefault("BOREALIS_ENGINE_GITHUB_REPOSITORY", "bunny-lab-io/Borealis"))
	if err != nil {
		return err
	}
	manifest, err := readBootstrapManifest(parent, c)
	if err != nil {
		return err
	}
	f, err := os.Open("/proc/self/exe")
	if err != nil {
		return err
	}
	defer f.Close()
	if err := verifyDevelopmentExecutable(f, manifest.ManagerSHA256()); err != nil {
		return err
	}
	if err := c.VerifyFirstBoot(ctx, parent, args[2]); err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]string{"candidate": args[0], "source_sha": args[1], "first_boot_plan_sha256": args[2], "verification": "passed"})
}
