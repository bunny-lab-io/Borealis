package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"borealis/api-backend/internal/clusterremote"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"
)

func imageReleaseFixture(t *testing.T, expected ...clusterbootstrap.Expected) *bootstrapReleaseFixture {
	t.Helper()
	f := newBootstrapReleaseFixture(t)
	if len(expected) > 0 {
		f.expected = expected[0]
		f.sha = f.expected.SourceSHA
		f.release.TagName = f.expected.Release
		qualification := strings.Contains(f.expected.Release, "-rc.")
		f.release.Prerelease = &qualification
	}
	var images []clusterbootstrap.ImageArchiveProof
	for _, role := range clusterbootstrap.ImageRoles() {
		images = append(images, clusterbootstrap.ImageArchiveProof{Role: role, Image: clusterbootstrap.ImageReference(role, f.expected.SourceSHA), ArchiveSHA256: strings.Repeat("a", 64), ArchiveBytes: 8192, ManifestDigest: "sha256:" + strings.Repeat("b", 64), ConfigDigest: "sha256:" + strings.Repeat("c", 64), Layers: []clusterbootstrap.ImageLayerProof{{Digest: "sha256:" + strings.Repeat("d", 64), DiffID: "sha256:" + strings.Repeat("e", 64), BlobBytes: 1024, TarBytes: 4096, FileBytes: 2048, Entries: 2}}})
	}
	raw, _ := json.Marshal(map[string]any{"version": 1, "repository": f.expected.Repository, "release": f.expected.Release, "source_sha": f.expected.SourceSHA, "platform": "linux-amd64", "images": images})
	f.manifest = string(raw)
	a := f.release.Assets[0]
	a.Name = clusterbootstrap.ImageInventoryName
	a.Size = int64(len(raw))
	a.Digest = bootstrapDigest(f.manifest)
	a.BrowserDownloadURL = clusterbootstrap.AssetURL(f.expected, a.Name)
	f.release.Assets = []clusterBootstrapAsset{a}
	for i, image := range images {
		a := clusterBootstrapAsset{ID: int64(i + 2), Name: clusterbootstrap.ImageAssetName(image.Role), State: "uploaded", Size: image.ArchiveBytes, Digest: "sha256:" + image.ArchiveSHA256}
		a.URL = fmt.Sprintf("%s/repos/%s/releases/assets/%d", clusterGitHubAPIBase(), f.expected.Repository, a.ID)
		a.BrowserDownloadURL = clusterbootstrap.AssetURL(f.expected, a.Name)
		f.release.Assets = append(f.release.Assets, a)
	}
	return f
}

func TestClusterSSHImageCapacityNativeAuthority(t *testing.T) {
	for _, mode := range []string{"expansion", "replacement", "new storage sample", "image drift", "K3s drift", "external drift", "source drift", "Postgres drift", "source settings drift", "sibling lost", "lost during download", "source changed during download", "inode exhausted", "acquisition failed"} {
		t.Run(mode, func(t *testing.T) {
			f := newSSHNetworkTargetsFixture(t, mode == "replacement" || mode == "acquisition failed", "filesystem")
			release := imageReleaseFixture(t, f.a.Baseline)
			addK3sReleaseFixture(t, release)
			externalBudget := addExternalReleaseFixture(t, release)
			f.filesystemWire = func(_ int, raw []byte) []byte {
				var w struct {
					Version   int                              `json:"version"`
					MachineID string                           `json:"machine_id"`
					BootID    string                           `json:"boot_id"`
					Evidence  clusterremote.FilesystemEvidence `json:"evidence"`
				}
				_ = json.Unmarshal(raw, &w)
				w.Version = 4
				w.Evidence.Filesystems[0].TotalBytes = 120 << 30
				w.Evidence.Filesystems[0].AvailableBytes = 90 << 30
				if mode == "inode exhausted" {
					w.Evidence.Filesystems[0].AvailableInodes = 1
				}
				p := w.Evidence.Paths[1]
				p.Path = "/var/lib/rancher/k3s"
				w.Evidence.Paths = append(w.Evidence.Paths, p)
				p.Path = "/usr/local/bin"
				p.Ancestor = "/usr/local"
				w.Evidence.Paths = append(w.Evidence.Paths, p)
				p.Path = "/etc/systemd/system"
				p.Ancestor = "/etc/systemd"
				w.Evidence.Paths = append(w.Evidence.Paths, p)
				sort.Slice(w.Evidence.Paths, func(i, j int) bool { return w.Evidence.Paths[i].Path < w.Evidence.Paths[j].Path })
				out, _ := json.Marshal(w)
				return out
			}
			expected, err := buildClusterSSHPreparationExpected(f.a.Cohort, f.a.Source, f.a.Lease, f.a.Baseline, f.a.K3sVersion, "10.42.0.0/16", "10.43.0.0/16")
			if err != nil {
				t.Fatal(err)
			}
			snapshot := clusterSSHPreparationSnapshot{Expected: expected, Settings: map[string]string{"BOREALIS_TEST": "original"}, Storage: sshStorageSnapshotFixture(t, f.a)}
			image := newQualificationPostgresFixture()
			sourceReads := 0
			atDownload := false
			acquire := func(ctx context.Context, reference string, check func(context.Context) error) (clusterSSHQualificationPostgresArchive, error) {
				before := sourceReads
				if reference != snapshot.Storage.Requirements.PostgresImage.Resolved || check(ctx) != nil {
					t.Fatal("PostgreSQL source/authority lost")
				}
				atDownload = true
				if mode == "acquisition failed" {
					return image, fmt.Errorf("confidential upstream response")
				}
				if mode == "lost during download" {
					f.lost.Store(2)
					if check(ctx) == nil {
						t.Fatal("archive I/O ignored lost sibling claim")
					}
					return image, clusterbootstrap.ErrSessionAuthority
				}
				if check(ctx) != nil || sourceReads != before {
					t.Fatal("archive I/O repeated the complete source observation")
				}
				return image, nil
			}
			consumed := false
			source := func(ctx context.Context) (clusterSSHPreparationSnapshot, error) {
				sourceReads++
				v := snapshot
				if mode == "new storage sample" && consumed {
					v.Storage.Observation = strings.Repeat("c", 64)
				}
				if (mode == "Postgres drift" && consumed) || (mode == "source changed during download" && atDownload) {
					v.Storage.Requirements.PostgresImage.Resolved = clusterSSHPostgresRepository + "@sha256:" + strings.Repeat("f", 64)
				}
				if mode == "source settings drift" && consumed {
					v.Settings["BOREALIS_TEST"] = "changed shared map"
				}
				if mode == "source drift" && consumed {
					v.Expected.Source.SourceSHA = strings.Repeat("d", 40)
				}
				return v, ctx.Err()
			}
			ctx := context.WithValue(bootstrapContext(), clusterSSHPrejoinDiagnosticKey{}, &clusterSSHPrejoinDiagnostic{operation: f.a.Lease.OperationID, started: time.Now()})
			err = runClusterSSHNetworkTargets(ctx, f.a.Baseline, f.claims, f.deps, func(ctx context.Context, readers clusterSSHNetworkTargetReaders) error {
				return withClusterSSHImageStorageCapacityAcquired(ctx, readers, source, func(_ context.Context, out []clusterSSHTargetStorageCapacity) error {
					consumed = true
					if len(out) != len(f.claims) {
						t.Fatal("partial image-capacity cohort")
					}
					for _, v := range out {
						p := clusterbootstrap.K3sPins()
						k3sBytes := uint64(3*p.Binary.Size + 3*p.Archive.Size + 1024 + 4096 + 17*4096 + int64(len(clusterbootstrap.PrejoinK3sServiceUnit)) + 2*p.Installer.Size + 2*p.Payload.TarBytes + 4096*2*(p.Payload.Entries+p.Payload.CNILinks+7))
						if !v.Fits || len(v.Budgets) != 1 || v.Budgets[0].OtherBytes != 2*clusterbootstrap.MaxExpandedBytes+clusterbootstrap.MaxBundleBytes+clusterbootstrap.MaxImageInventoryBytes+9*(3*8192+1024+4096)+4096*(2*clusterbootstrap.MaxEntries+12+9*7)+k3sBytes+externalBudget+1100+12*4096 {
							t.Fatal("image bytes missing from shared filesystem budget")
						}
					}
					if mode == "image drift" {
						release.release.Assets = release.release.Assets[:9]
					}
					if mode == "K3s drift" {
						for i := range release.release.Assets {
							if release.release.Assets[i].Name == clusterbootstrap.K3sArchiveName {
								release.release.Assets[i].Size--
							}
						}
					}
					if mode == "external drift" {
						release.release.Assets[len(release.release.Assets)-1].Size--
					}
					if mode == "sibling lost" {
						f.lost.Store(2)
					}
					return nil
				}, acquire)
			})
			if mode == "acquisition failed" {
				rejection := clusterSSHPrejoinRejectionFor(ctx)
				if rejection == nil || rejection.Check != "PostgreSQL archive acquisition" || rejection.Observation != "check_rejected" || sourceReads != 1 {
					t.Fatalf("missing sanitized failure or duplicate source acquisition: %+v reads=%d", rejection, sourceReads)
				}
			}
			if err == nil && clusterSSHPrejoinRejectionFor(ctx) != nil {
				t.Fatal("successful read recorded as rejected")
			}
			if image.closes != 1 {
				t.Fatal("qualification archive leaked")
			}
			if err == nil && sourceReads != 3 {
				t.Fatalf("source reads %d", sourceReads)
			}
			if (err == nil) != (mode == "expansion" || mode == "replacement" || mode == "new storage sample") || consumed != (mode != "acquisition failed" && mode != "inode exhausted" && mode != "lost during download" && mode != "source changed during download") {
				t.Fatalf("image-capacity authority: consumed=%v error=%v", consumed, err)
			}
			f.assertClosed(t)
		})
	}
}

func TestClusterSSHImageInventoryPublicationAndDemand(t *testing.T) {
	for _, mode := range []string{"valid", "missing image", "changed digest", "wrong source", "changed manifest", "mutable", "asset ID drift", "missing after read"} {
		t.Run(mode, func(t *testing.T) {
			f := imageReleaseFixture(t)
			switch mode {
			case "missing image":
				f.release.Assets = f.release.Assets[:9]
			case "changed digest":
				f.release.Assets[2].Digest = "sha256:" + strings.Repeat("f", 64)
			case "wrong source":
				f.sha = strings.Repeat("b", 40)
			case "changed manifest":
				f.manifestReply = f.manifest + " "
			case "mutable":
				no := false
				f.release.Immutable = &no
			}
			v, err := resolveClusterSSHImageInventory(bootstrapContext(), f.expected)
			valid := mode == "valid" || mode == "asset ID drift" || mode == "missing after read"
			if (err == nil) != valid {
				t.Fatalf("unexpected inventory result %v", err)
			}
			if f.archiveReads != 0 {
				t.Fatal("metadata resolution downloaded image data")
			}
			if !valid {
				return
			}
			d, err := v.demands()
			if err != nil || len(d) != 2 || d[0].Path != "/opt/Borealis" || d[0].Bytes != 2*clusterbootstrap.MaxExpandedBytes+clusterbootstrap.MaxBundleBytes+clusterbootstrap.MaxImageInventoryBytes+9*8192 || d[1].Path != "/var/lib/rancher/k3s" || d[1].Bytes != 9*(2*8192+1024+4096) {
				t.Fatal("incomplete or discounted image demand")
			}
			if mode == "asset ID drift" {
				f.release.Assets[2].ID = 100
				f.release.Assets[2].URL = fmt.Sprintf("%s/repos/%s/releases/assets/100", clusterGitHubAPIBase(), f.expected.Repository)
			}
			if mode == "missing after read" {
				f.release.Assets = f.release.Assets[:9]
			}
			if (v.refresh(bootstrapContext()) == nil) != (mode == "valid") {
				t.Fatal("changed publication survived refresh")
			}
		})
	}
}
