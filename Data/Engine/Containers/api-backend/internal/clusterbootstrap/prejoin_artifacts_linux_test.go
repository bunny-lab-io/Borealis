package clusterbootstrap

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestPrejoinArtifactIntentAndIndependentReconciliation(t *testing.T) {
	for _, mode := range []string{"complete", "lost acknowledgement", "published intent", "partial effect", "two archives", "reserved archive", "complete scratch", "foreign bytes", "altered archive", "source tamper", "host proof loss", "wrong postgres", "missing host"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			p, j, ledger, parent, install, material := prejoinHostFixture(t)
			actions := PrejoinHostActions{CheckFresh: func(context.Context) error { return nil }, Prepare: func(context.Context, *os.File, *os.File) error { return nil }, Prove: func(context.Context) error { return nil }}
			if _, err := p.preparePrejoinHost(ctx, j, install, material, actions, parent, false); err != nil {
				t.Fatal(err)
			}
			artifacts, kp, ep := preparationArtifactsForSourceFixture(t, p.configuration.wire.Expected.Source)
			system := t.TempDir()
			for _, path := range []string{"var/lib", "usr/local/bin"} {
				if os.MkdirAll(filepath.Join(system, path), 0700) != nil {
					t.Fatal("system fixture")
				}
			}
			pg := artifacts.postgresReference
			if mode == "wrong postgres" {
				pg = PostgresImageRepository + "@sha256:" + mutationDigest("wrong postgres")
			}
			if mode == "missing host" {
				delete(j.state.Steps, "prepare_host")
			}
			check := j.check
			lost, injected := false, false
			j.check = func(ctx context.Context) error {
				state := readMutationFixture(t, ledger).Steps["stage_images"]
				if mode == "lost acknowledgement" && state.State == "applied" {
					lost = true
				}
				prefix := mode == "two archives" || mode == "reserved archive" || mode == "complete scratch" || mode == "foreign bytes" || mode == "altered archive"
				if !injected && (prefix || mode == "partial effect" || mode == "source tamper") {
					entries, _ := os.ReadDir(filepath.Join(system, "var/lib/rancher/k3s/agent/images"))
					if prefix {
						count := 0
						for _, f := range entries {
							if filepath.Ext(f.Name()) == ".tar" {
								count++
							}
						}
						if count != 2 {
							return check(ctx)
						}
					}
					if len(entries) > 0 {
						injected = true
						if state.State != "intent" {
							t.Fatal("effect preceded durable intent")
						}
						if prefix || mode == "partial effect" {
							lost = true
						} else if os.WriteFile(filepath.Join(parent, "Borealis/Engine.sh"), []byte("changed"), 0755) != nil {
							t.Fatal("tamper fixture")
						}
					}
				}
				if lost {
					return ErrSessionAuthority
				}
				return check(ctx)
			}
			hostProof := func(context.Context) error {
				identityConsumerBlocked(t, install.Root)
				requirePrejoinHostLock(t, j.lock, j.lock.Name())
				if mode == "host proof loss" {
					return ErrMutationUnknown
				}
				return nil
			}
			result, err := p.prejoinArtifactsTransaction(ctx, j, install, material, artifacts, pg, hostProof, parent, system, false)
			if mode == "published intent" {
				if err != nil {
					t.Fatal(err)
				}
				record := j.state.Steps["stage_images"]
				record.State, record.ResultSHA256 = "intent", ""
				j.state.Steps["stage_images"] = record
				if err := j.persist(ctx); err != nil {
					t.Fatal(err)
				}
				j = reopenSourcePublication(t, p, j, ledger)
				got, err := p.continueArtifacts(ctx, j, install, material, artifacts, pg, hostProof, parent, system)
				if err != nil || got != result || len(j.state.History) != 0 {
					t.Fatal("already published cohort was not settled by proof", err)
				}
				return
			}
			if (err == nil) != (mode == "complete") {
				t.Fatal("wrong publication outcome", err)
			}
			record, exists := readMutationFixture(t, ledger).Steps["stage_images"]
			if mode == "wrong postgres" || mode == "missing host" || mode == "host proof loss" {
				if exists {
					t.Fatal("failed admission persisted intent")
				}
				if _, err := os.Stat(filepath.Join(system, "var/lib/rancher")); !os.IsNotExist(err) {
					t.Fatal("failed admission mutated target")
				}
				return
			}
			complete := mode == "complete" || mode == "lost acknowledgement"
			if !exists || (record.State == "applied") != complete {
				t.Fatal("wrong durable outcome", record.State)
			}
			j.check = check
			if _, err := p.continueArtifacts(ctx, j, install, material, artifacts, pg, hostProof, parent, system); err == nil {
				t.Fatal("original executor continued itself")
			}
			if _, err := p.prejoinArtifactsTransaction(ctx, j, install, material, artifacts, pg, hostProof, parent, system, false); err == nil {
				t.Fatal("write replayed")
			}
			if _, err := p.prejoinArtifactsTransaction(ctx, j, install, material, artifacts, pg, hostProof, parent, system, true); err == nil {
				t.Fatal("producer reconciled itself")
			}
			j = reopenSourcePublication(t, p, j, ledger)
			cursor, err := p.InspectPreparationProgress(ctx, j)
			if err != nil {
				t.Fatal(err)
			}
			if !complete && cursor.Step != "stage_images_intent" || complete && cursor.Step != "stage_images" {
				t.Fatal("wrong inspection cursor", cursor)
			}
			var wire bytes.Buffer
			if err := artifacts.writePublishedInventories(ctx, &wire, check); err != nil {
				t.Fatal(err)
			}
			if mode == "complete" {
				var full bytes.Buffer
				if err := artifacts.WriteArtifacts(ctx, &full, check); err != nil {
					t.Fatal(err)
				}
				t.Logf("artifact frame bytes: publish=%d reconcile=%d", full.Len(), wire.Len())
				if full.Len() <= wire.Len() {
					t.Fatal("proof resent payloads")
				}
			}
			inventory, err := readPublishedInventories(ctx, artifacts.expected, artifacts.k3sVersion, pg, &wire, check, kp, ep)
			if err != nil || wire.Len() != 0 {
				t.Fatal("inventory wire", err)
			}
			defer inventory.Close()
			if _, err = p.prejoinArtifactsTransaction(ctx, j, install, material, inventory, pg, hostProof, parent, system, false); err == nil {
				t.Fatal("inventory granted publication")
			}
			got, err := p.prejoinArtifactsTransaction(ctx, j, install, material, inventory, pg, hostProof, parent, system, true)
			if (err == nil) != complete {
				t.Fatal("wrong independent proof", err)
			}
			if complete && (!digestPattern.MatchString(got) || result != "" && result != got) {
				t.Fatal("changed receipt")
			}
			if !complete && readMutationFixture(t, ledger).Steps["stage_images"].State != "intent" {
				t.Fatal("partial state settled")
			}
			if mode == "two archives" || mode == "reserved archive" || mode == "complete scratch" || mode == "foreign bytes" || mode == "altered archive" {
				files, _ := filepath.Glob(filepath.Join(system, "var/lib/rancher/k3s/agent/images/*.tar"))
				if len(files) != 2 {
					t.Fatalf("retained %d", len(files))
				}
				plan, err := artifacts.publicationPlan(ctx, check)
				if err != nil {
					t.Fatal(err)
				}
				first := filepath.Join(system, plan.files[0].path)
				before, _ := os.Stat(first)
				var reserved os.FileInfo
				var destination, pending string
				if mode == "reserved archive" || mode == "complete scratch" || mode == "foreign bytes" {
					next := plan.files[2]
					destination = filepath.Join(system, next.path)
					pending = filepath.Join(filepath.Dir(destination), prejoinArtifactPending(record.InputSHA256, next.path))
					f, err := os.OpenFile(pending, os.O_CREATE|os.O_RDWR|os.O_EXCL, 0600)
					if err != nil {
						t.Fatal(err)
					}
					if err := reserveImageFile(f, next.size); err != nil {
						t.Fatal(err)
					}
					if mode == "complete scratch" {
						if err := next.write(ctx, f, check); err != nil {
							t.Fatal(err)
						}
					}
					if mode == "foreign bytes" {
						if _, err := f.WriteAt([]byte("foreign"), next.size-7); err != nil {
							t.Fatal(err)
						}
					}
					reserved, err = f.Stat()
					if err != nil || f.Close() != nil {
						t.Fatal("reservation fixture")
					}
				}
				if mode == "altered archive" {
					if os.WriteFile(first, []byte("bad"), 0600) != nil {
						t.Fatal("tamper")
					}
				}
				_, err = p.continueArtifacts(ctx, j, install, material, artifacts, pg, hostProof, parent, system)
				if mode == "foreign bytes" {
					var failure *ArtifactPublicationFailure
					if !errors.As(err, &failure) || failure.Error() != "artifact_03_reservation_nonzero" || !ValidArtifactPublicationCode(failure.Error()) {
						t.Fatal("missing reservation diagnostic", err)
					}
					held, statErr := os.Stat(pending)
					_, finalErr := os.Stat(destination)
					if statErr != nil || !sameReservation(reserved, held) || !os.IsNotExist(finalErr) || readMutationFixture(t, ledger).Steps["stage_images"].State != "intent" {
						t.Fatal("nonzero reservation changed or uncertain work settled")
					}
				}
				if mode == "altered archive" {
					var failure *ArtifactPublicationFailure
					if !errors.As(err, &failure) || failure.Error() != "artifact_01_retained_file" || !ValidArtifactPublicationCode(failure.Error()) {
						t.Fatal("wrong retained file diagnostic", err)
					}
				}
				after, _ := os.Stat(first)
				if !os.SameFile(before, after) || (err == nil) != (mode == "two archives" || mode == "reserved archive" || mode == "complete scratch") {
					t.Fatalf("prefix continuation: %v", err)
				}
				if mode == "reserved archive" || mode == "complete scratch" {
					final, err := os.Stat(destination)
					if err != nil || !os.SameFile(reserved, final) {
						t.Fatal("replaced reservation")
					}
				}
				if err == nil {
					j = reopenSourcePublication(t, p, j, ledger)
					if _, err = p.prejoinArtifactsTransaction(ctx, j, install, material, artifacts, pg, hostProof, parent, system, true); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, err := p.preparePrejoinHost(ctx, j, install, material, actions, parent, true); err == nil {
				t.Fatal("artifact phase admitted by host proof")
			}
			identityConsumerBlocked(t, install.Root)
		})
	}
}
