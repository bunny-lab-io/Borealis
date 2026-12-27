package clusterremote

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"borealis/api-backend/internal/clusterbootstraptest"
	"borealis/api-backend/internal/engineidentity"
	"borealis/api-backend/internal/testsshpipe"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log"

	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"
)

func preparationRemoteExpected(server *fakeSSH) clusterbootstrap.PreparationExpected {
	return clusterbootstrap.PreparationExpected{
		Source: clusterbootstrap.Expected{Repository: "bunny-lab-io/Borealis", Release: "2026.09.999-rc.1", SourceSHA: strings.Repeat("a", 40), AllowQualification: true},
		Target: bootstrapBinding(server), CohortSHA256: strings.Repeat("b", 64), TargetBootID: "55555555-5555-4555-8555-555555555555",
		KubeSystemUID: "66666666-6666-4666-8666-666666666666", ControlPlaneVIP: "192.168.50.5", EdgeVIP: "192.168.50.6",
		ManagementCIDR: "192.168.50.0/24", K3sVersion: "v1.36.3+k3s1", PodCIDR: "10.42.0.0/16", ServiceCIDR: "10.43.0.0/16",
		PeerAddresses: []string{"192.168.50.10", "192.168.50.11", "192.168.50.12"},
	}
}

func TestPreparationPinnedSSH(t *testing.T) {
	manager := bytes.Repeat([]byte("verified helper fixture"), 1000)
	hash := sha256.Sum256(manager)
	digest := hex.EncodeToString(hash[:])
	path := filepath.Join(t.TempDir(), "manager")
	if err := os.WriteFile(path, manager, 0600); err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("private configuration fixture"), 2000)
	for _, mode := range []string{"inspect progress", "inspect remote failure", "inspect missing cursor", "reconcile_source_absent", "deliver", "reconcile", "prepare_runtime_identity", "complete_runtime_identity", "reconcile_runtime_identity", "prepare_prejoin_identity_root", "reconcile_prejoin_identity_root", "install_prejoin_identity", "reconcile_prejoin_identity", "prepare_prejoin_host", "complete_prejoin_host", "complete_prejoin_firewall", "resume_fresh_prejoin_host", "resume_repository_prejoin_host", "reconcile_prejoin_host", "publish_prejoin_artifacts", "reconcile_prejoin_artifacts", "install_prejoin_k3s", "reconcile_prejoin_k3s", "configure_prejoin_k3s", "reconcile_prejoin_k3s_configuration", "start_prepared_k3s", "reconcile_prepared_k3s_start", "verify_prepared_images", "reconcile_prepared_images", "activate_prejoin_identity", "reconcile_prejoin_identity_activation", "completion remote failure", "completion authority failure", "completion missing", "completion malformed", "native rejection", "authority rejection", "truncated upload", "truncated payload", "corrupt payload", "producer failure", "remote failure", "stderr overflow", "wrong host pin", "missing inputs"} {
		t.Run(mode, func(t *testing.T) {
			phase := mode
			if strings.HasPrefix(mode, "completion ") {
				phase = "reconcile_prejoin_identity_activation"
			}
			var server *fakeSSH
			rawIn, rawOut := io.Pipe()
			defer rawIn.Close()
			defer rawOut.Close()
			var consumed atomic.Bool
			server = newFakeSSH(t, "preparation", func(command string, channel ssh.Channel) uint32 {
				var nonce string
				for _, match := range regexp.MustCompile(`'([a-f0-9]{64})'`).FindAllStringSubmatch(command, -1) {
					if match[1] != digest {
						nonce = match[1]
					}
				}
				if nonce != "" && command == preparationUploadCommand(nonce) {
					defer rawOut.Close()
					reader := bufio.NewReader(channel)
					pwd, e := reader.ReadString(10)
					marker, m := reader.ReadString(10)
					if e != nil || m != nil || pwd != "private sudo fixture\n" || marker != nonce+"\n" {
						return 1
					}
					if mode == "truncated payload" || mode == "corrupt payload" {
						raw, err := io.ReadAll(reader)
						if err != nil || len(raw) < 2 {
							return 1
						}
						if mode == "truncated payload" {
							raw = raw[:len(raw)-1]
						} else {
							raw[0] ^= 1
						}
						if _, err := rawOut.Write(raw); err != nil {
							return 1
						}
						return 0
					}
					if _, err := io.Copy(rawOut, reader); err != nil {
						return 1
					}
					return 0
				}
				wantCommand := preparationCommand(int64(len(manager)), digest, nonce)
				if artifactPreparationAction(phase) || clusterbootstrap.HostPackagePreparationAction(phase) {
					wantCommand = artifactPreparationCommand(int64(len(manager)), digest, nonce)
				}
				if nonce == "" || command != wantCommand || strings.Contains(command, "private sudo fixture") {
					t.Error("unbound command")
					return 1
				}
				reader := bufio.NewReader(channel)
				upload := make([]byte, len(manager))
				if _, err := io.ReadFull(reader, upload); err != nil || !bytes.Equal(upload, manager) {
					return 1
				}
				if line, err := reader.ReadString('\n'); err != nil || line != "private sudo fixture\n" {
					return 1
				}
				pipeReader, pipeWriter := io.Pipe()
				outReader, outWriter := io.Pipe()
				copied := make(chan struct{})
				outputDone := make(chan struct{})
				go func() { defer close(copied); _, _ = io.Copy(pipeWriter, reader); pipeWriter.Close() }()
				go func() {
					defer close(outputDone)
					_, _ = io.Copy(channel, outReader)
					if mode == "inspect progress" || mode == "deliver" {
						// The wrapper retains stdout until its inherited stdin sees EOF.
						<-copied
					}
					channel.CloseWrite()
					outReader.Close()
				}()
				defer func() { pipeReader.Close(); outWriter.Close(); <-copied; <-outputDone }()
				serve := func(ctx context.Context, in io.ReadCloser, out io.WriteCloser, nonce string, verify func(context.Context, clusterbootstrap.PreparationSessionRequest) error, receive clusterbootstrap.PreparationSessionProgressReceiver, observe func(time.Time) error) error {
					return clusterbootstrap.ServeSSHPreparation(ctx, in, out, nonce, artifactPreparationAction(phase) || clusterbootstrap.HostPackagePreparationAction(phase), func(context.Context, string) (io.ReadCloser, error) { return rawIn, nil }, verify,
						func(ctx context.Context, r clusterbootstrap.PreparationSessionRequest, input io.Reader) (clusterbootstrap.PreparationSessionResult, error) {
							progress, err := receive(ctx, r, input)
							result := clusterbootstrap.PreparationSessionResult{Progress: progress}
							if r.Action == "reconcile_prejoin_identity_activation" && mode != "completion missing" {
								expected, _ := r.Expected()
								receipt := sshPrejoinReceiptFixture(expected, *r.IdentitySource)
								if mode == "completion malformed" {
									receipt.MemberID++
								}
								result.Completion = &receipt
							}
							return result, err
						}, observe)
				}
				err := serve(context.Background(), pipeReader, outWriter, nonce,
					func(_ context.Context, request clusterbootstrap.PreparationSessionRequest) error {
						got, err := request.Expected()
						want := preparationRemoteExpected(server)
						if err != nil || got.Target != want.Target || got.Source != want.Source || request.Session.ManagerSHA256 != digest {
							return errors.New("private binding error")
						}
						if strings.Contains(mode, "prejoin") || artifactPreparationAction(phase) {
							bound := engineidentity.Binding{ClusterID: want.Target.ClusterID, SourceID: "77777777-7777-4777-8777-777777777777", SourceUID: "88888888-8888-4888-8888-888888888888"}
							if request.IdentitySource == nil || *request.IdentitySource != bound {
								return errors.New("wrong identity source")
							}
						} else if request.IdentitySource != nil {
							return errors.New("unexpected identity source")
						}
						if artifactPreparationAction(phase) && request.PostgresReference != clusterbootstrap.PostgresImageRepository+"@sha256:"+strings.Repeat("c", 64) {
							return errors.New("wrong postgres source")
						}
						if mode == "native rejection" {
							return errors.New("private native error")
						}
						return nil
					}, func(_ context.Context, request clusterbootstrap.PreparationSessionRequest, input io.Reader) (clusterbootstrap.PreparationProgress, error) {
						wantAction := "stage_source"
						if strings.HasPrefix(mode, "inspect ") {
							wantAction = "inspect_preparation_progress"
						}
						if mode == "reconcile" {
							wantAction = "reconcile_source"
						}
						if mode == "reconcile_source_absent" || strings.HasSuffix(mode, "runtime_identity") || (strings.Contains(mode, "prejoin") || artifactPreparationAction(phase)) {
							wantAction = phase
						}
						if request.Action != wantAction {
							return clusterbootstrap.PreparationProgress{}, errors.New("wrong action")
						}
						got, err := io.ReadAll(io.LimitReader(input, int64(len(payload))+1))
						if err != nil || !bytes.Equal(got, payload) {
							return clusterbootstrap.PreparationProgress{}, errors.New("private payload mismatch")
						}
						consumed.Store(true)
						if mode == "stderr overflow" {
							_, _ = channel.Stderr().Write(bytes.Repeat([]byte("x"), MaxOutputBytes+1))
							return clusterbootstrap.PreparationProgress{}, errors.New("overflow")
						}
						if strings.HasPrefix(mode, "inspect ") && mode != "inspect missing cursor" {
							return clusterbootstrap.PreparationProgress{Step: "prepare_host"}, nil
						}
						return clusterbootstrap.PreparationProgress{}, nil
					}, func(time.Time) error { return nil })
				if err != nil || mode == "remote failure" || mode == "inspect remote failure" || mode == "completion remote failure" {
					return 1
				}
				return 0
			})
			credential, err := PasswordCredential("operator", server.password)
			if err != nil {
				t.Fatal(err)
			}
			defer credential.Destroy()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var diagnostic, observed bytes.Buffer
			if mode == "inspect remote failure" || mode == "inspect progress" {
				ctx = WithPreparationObserver(ctx, func(line string) { observed.WriteString(line); observed.WriteByte(10) })
				original := log.Writer()
				log.SetOutput(&diagnostic)
				t.Cleanup(func() { log.SetOutput(original) })
			}
			client, err := server.transport.Connect(ctx, server.target, server.key, credential)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			expected := preparationRemoteExpected(server)
			check := func(context.Context) error {
				if mode == "authority rejection" || mode == "completion authority failure" && consumed.Load() {
					return errors.New("private authority error")
				}
				return nil
			}
			action := "stage_source"
			if strings.HasPrefix(mode, "inspect ") {
				action = "inspect_preparation_progress"
			}
			if mode == "reconcile" {
				action = "reconcile_source"
			}
			if mode == "reconcile_source_absent" || strings.HasSuffix(mode, "runtime_identity") || (strings.Contains(mode, "prejoin") || artifactPreparationAction(phase)) {
				action = phase
			}
			if mode == "wrong host pin" {
				expected.Target.HostKeyFingerprint = "SHA256:" + strings.Repeat("A", 43)
			}
			if mode == "wrong host pin" || mode == "missing inputs" {
				err = client.DeliverPreparation(ctx, nil, expected, []byte("private sudo fixture"), check)
			} else {
				managerPath := path
				if mode == "truncated upload" {
					managerPath = filepath.Join(t.TempDir(), "absent")
				}
				var source *engineidentity.Binding
				if strings.Contains(mode, "prejoin") || artifactPreparationAction(phase) {
					source = &engineidentity.Binding{ClusterID: expected.Target.ClusterID, SourceID: "77777777-7777-4777-8777-777777777777", SourceUID: "88888888-8888-4888-8888-888888888888"}
				}
				var progress clusterbootstrap.PreparationProgress
				var result *clusterbootstrap.PreparationProgress
				if strings.HasPrefix(mode, "inspect ") {
					result = &progress
				}
				pg := ""
				if artifactPreparationAction(phase) {
					pg = clusterbootstrap.PostgresImageRepository + "@sha256:" + strings.Repeat("c", 64)
				}
				var completion clusterbootstrap.PrejoinPreparationReceipt
				var completionOut *clusterbootstrap.PrejoinPreparationReceipt
				if phase == "reconcile_prejoin_identity_activation" {
					completionOut = &completion
				}
				err = client.transferPreparationCompletion(ctx, managerPath, digest, int64(len(manager)), expected, action, source, pg, []byte("private sudo fixture"), check, func(_ context.Context, output io.Writer) error {
					if mode == "producer failure" {
						return errors.New("private producer error")
					}
					_, err := io.Copy(output, bytes.NewReader(payload))
					return err
				}, result, completionOut)
				if completionOut != nil && (err == nil && completion.Validate(expected, *source) != nil || err != nil && completion != (clusterbootstrap.PrejoinPreparationReceipt{})) {
					t.Fatal("receipt escaped remote exit or authority failure")
				}
				if result != nil && (err == nil && progress.Step != "prepare_host" || err != nil && progress != (clusterbootstrap.PreparationProgress{})) {
					t.Fatal("progress escaped remote failure or was lost", progress, err)
				}
			}
			if (err == nil) != (!strings.HasPrefix(mode, "completion ") && (mode == "inspect progress" || mode == "deliver" || mode == "reconcile" || mode == "reconcile_source_absent" || strings.HasSuffix(mode, "runtime_identity") || (strings.Contains(mode, "prejoin") || artifactPreparationAction(phase)))) {
				t.Fatalf("unexpected result: %v", err)
			}
			if err != nil && err != ErrBootstrapVerification {
				t.Fatal("private error escaped", err)
			}
			if mode == "inspect remote failure" || mode == "inspect progress" {
				out := diagnostic.String()
				wanted := "status=completed last_completed=final_authority"
				if mode == "inspect remote failure" {
					wanted = "reason=remote_process_exit exit_code=1"
				}
				if !strings.Contains(observed.String(), wanted) || !strings.Contains(observed.String(), "expected=exit_zero_and_bounded_stderr") || !strings.Contains(out, wanted) || !strings.Contains(out, "target="+expected.Target.TargetID) || strings.Contains(out, string(server.password)) || strings.Contains(out, "private sudo fixture") {
					t.Fatal("incomplete or unsafe SSH diagnostic")
				}
			}
			if err == nil && !consumed.Load() {
				t.Fatal("successful result without complete payload")
			}
		})
	}
}

func TestArtifactPreparationInventoryBoundary(t *testing.T) {
	for action, inventoryOnly := range map[string]bool{
		"publish_prejoin_artifacts":   false,
		"continue_prejoin_artifacts":  false,
		"reconcile_prejoin_artifacts": true,
		"install_prejoin_k3s":         true,
		"reconcile_prejoin_k3s":       true,
	} {
		if !artifactPreparationAction(action) || clusterbootstrap.UsesPrejoinPublishedInventory(action) != inventoryOnly {
			t.Errorf("%s: expected inventory-only=%t under artifact transport", action, inventoryOnly)
		}
	}
	if clusterbootstrap.UsesPrejoinPublishedInventory("unknown") {
		t.Fatal("unknown action accepted")
	}
}

func TestArtifactPreparationCommandBoundaries(t *testing.T) {
	digest, nonce := strings.Repeat("a", 64), strings.Repeat("b", 64)
	command := artifactPreparationCommand(123, digest, nonce)
	quotedSudo := shellConstant("sudo -k -S -p ''")
	for _, required := range []string{"bootstrap-artifact-session --nonce", "--kill-after=2s 32m", quotedSudo[1 : len(quotedSudo)-1], digest, nonce} {
		if !strings.Contains(command, required) {
			t.Fatal("artifact command missing fixed boundary", required)
		}
	}
	if strings.Count(command, "--kill-after=2s 32m") != 2 || strings.Contains(command, "--kill-after=2s 6m") || strings.Contains(preparationCommand(123, digest, nonce), "32m") {
		t.Fatal("artifact lifetime leaked across command classes")
	}
}

func TestPreparationWrapperOwnsScratchAfterHelperExit(t *testing.T) {
	for _, artifacts := range []bool{false, true} {
		verb := "bootstrap-source-session"
		if artifacts {
			verb = "bootstrap-artifact-session"
		}
		t.Run(verb, func(t *testing.T) {
			for _, mode := range []string{"success", "helper exit", "helper killed", "unowned control", "wrong digest", "unsafe opt", "symlink opt", "missing opt"} {
				t.Run(mode, func(t *testing.T) {
					root := t.TempDir()
					opt, upload := filepath.Join(root, "opt"), filepath.Join(root, "upload")
					for _, dir := range []string{opt, upload} {
						if err := os.Mkdir(dir, 0755); err != nil {
							t.Fatal(err)
						}
					}
					// Similar names from other invocations must never be glob-cleaned.
					retained := filepath.Join(opt, "borealis-bootstrap-root.retained")
					if err := os.Mkdir(retained, 0700); err != nil {
						t.Fatal(err)
					}
					marker := filepath.Join(root, "executed")
					payload := "#!/bin/sh\nset -eu\ntest \"$1\" = " + verb + "\ntest \"$2\" = --nonce\n" +
						"scratch=$(dirname -- \"$0\")/borealis-node-bootstrap-partial\n"
					if mode == "unowned control" {
						// Reproduce the former direct-/opt receiver: helper death leaves
						// scratch outside the wrapper's exact cleanup ownership.
						payload += "scratch=" + shellConstant(filepath.Join(opt, "borealis-node-bootstrap-unowned")) + "\n"
					}
					payload += "mkdir -- \"$scratch\"\nprintf partial > \"$scratch/archive\"\nprintf executed > " + shellConstant(marker) + "\ncat\n"
					switch mode {
					case "helper exit":
						payload += "exit 1\n"
					case "helper killed", "unowned control":
						payload += "kill -KILL $$\n"
					}
					digest := sha256.Sum256([]byte(payload))
					hash := hex.EncodeToString(digest[:])
					if mode == "wrong digest" {
						hash = strings.Repeat("a", 64)
					}
					command := preparationCommand(int64(len(payload)), hash, strings.Repeat("b", 64))
					if artifacts {
						command = artifactPreparationCommand(int64(len(payload)), hash, strings.Repeat("b", 64))
					}
					original := preparationRootScript(artifacts)
					// Only isolated paths, fixture owner UID and sudo selection change.
					// Actual copy/hash, child execution and traps run in both shells.
					fixture := strings.Replace(original, "test \"$(stat -c '%u' -- /opt)\" = 0", "test \"$(stat -c '%u' -- /opt)\" = "+strconv.Itoa(os.Geteuid()), 1)
					fixture = strings.ReplaceAll(fixture, "/opt", opt)
					fixture = strings.ReplaceAll(fixture, "/run/borealis-ssh-input-", opt+"/input-")
					// The root script is itself quoted inside the outer shell text.
					quotedOriginal, quotedFixture := shellConstant(shellConstant(original)), shellConstant(shellConstant(fixture))
					quotedOriginal, quotedFixture = quotedOriginal[1:len(quotedOriginal)-1], quotedFixture[1:len(quotedFixture)-1]
					if strings.Count(command, quotedOriginal) != 2 {
						t.Fatal("production wrapper composition changed")
					}
					command = strings.ReplaceAll(command, quotedOriginal, quotedFixture)
					command = strings.ReplaceAll(command, "/var/tmp/borealis-", upload+"/borealis-")
					command = strings.ReplaceAll(command, "if [ \"$(id -u)\" = 0 ]; then", "if true; then")
					switch mode {
					case "unsafe opt":
						if err := os.Chmod(opt, 0777); err != nil {
							t.Fatal(err)
						}
					case "symlink opt", "missing opt":
						if err := os.Rename(opt, opt+"-retained"); err != nil {
							t.Fatal(err)
						}
						if mode == "symlink opt" {
							if err := os.Symlink(opt+"-retained", opt); err != nil {
								t.Fatal(err)
							}
						}
					}
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					shell := exec.CommandContext(ctx, "/bin/sh", "-c", command)
					shell.Stdin = io.MultiReader(strings.NewReader(payload), strings.NewReader("inert protocol bytes\n"))
					output, err := shell.Output()
					if ctx.Err() != nil || (err == nil) != (mode == "success") {
						t.Fatal("unexpected wrapper result", err, ctx.Err())
					}
					ran := mode == "success" || mode == "helper exit" || mode == "helper killed" || mode == "unowned control"
					_, markerErr := os.Stat(marker)
					if ran != (markerErr == nil) || ran && string(output) != "inert protocol bytes\n" {
						t.Fatal("helper execution or input framing mismatch", markerErr)
					}
					if mode == "symlink opt" || mode == "missing opt" {
						opt += "-retained"
					}
					entries, err := os.ReadDir(opt)
					want := 1
					if mode == "unowned control" {
						want++
					}
					if err != nil || len(entries) != want {
						t.Fatal("wrapper scratch leaked or unrelated scratch removed", entries, err)
					}
					if _, err := os.Stat(filepath.Join(opt, "borealis-bootstrap-root.retained")); err != nil {
						t.Fatal("unrelated invocation removed", err)
					}
					entries, err = os.ReadDir(upload)
					if err != nil || len(entries) != 0 {
						t.Fatal("upload scratch leaked", entries, err)
					}
				})
			}
		})
	}
}

// Use the native peer's real five-second challenge cadence with a virtual clock.
// The producer starts a proof at second four. The challenge at second five
// waits for it and must still execute and pass its own fresh proof.
func TestPreparationProgressConcurrentChallenge(t *testing.T) {
	target := &fakeSSH{target: Target{Address: "192.168.50.11", Port: 22}, key: HostKey{Algorithm: "ssh-ed25519", Fingerprint: "SHA256:" + strings.Repeat("A", 43)}}
	expected := preparationRemoteExpected(target)
	for _, mode := range []string{"accepted", "revoked", "proof deadline"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				request, err := clusterbootstrap.NewPreparationSessionRequest(expected, strings.Repeat("b", 64), strings.Repeat("a", 64), "inspect_preparation_progress")
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				client, server := testsshpipe.Pipe()
				defer client.Close()
				defer server.Close()
				done := make(chan error, 1)
				go func() {
					done <- clusterbootstraptest.ServePreparationSessionWithProgress(ctx, server, server, request.Session.Nonce,
						func(context.Context, clusterbootstrap.PreparationSessionRequest) error { return nil },
						func(_ context.Context, _ clusterbootstrap.PreparationSessionRequest, r io.Reader) (clusterbootstrap.PreparationProgress, error) {
							_, err := io.ReadAll(r)
							return clusterbootstrap.PreparationProgress{Step: "empty"}, err
						}, func(time.Time) error { return nil })
				}()
				first := true
				var producerStarted atomic.Bool
				proofDone := make(chan struct{})
				check := preparationAuthority(func(ctx context.Context) error {
					if !producerStarted.Load() {
						return nil
					}
					if first {
						first = false
						time.Sleep(2500 * time.Millisecond)
						return ctx.Err()
					}
					select {
					case <-proofDone:
						return nil
					default:
					}
					if mode == "proof deadline" {
						deadline, ok := ctx.Deadline()
						if !ok || time.Until(deadline) != clusterbootstrap.PreparationProofTimeout {
							t.Error("proof did not receive its own bounded deadline")
						}
						<-ctx.Done()
						return ctx.Err()
					}
					select {
					case <-time.After(2 * time.Second):
					case <-ctx.Done():
						return ctx.Err()
					}
					close(proofDone)
					if mode == "revoked" {
						return clusterbootstrap.ErrSessionAuthority
					}
					return nil
				}, true)
				progress, err := clusterbootstraptest.ExchangePreparationProgressSession(ctx, client, client, request, func(ctx context.Context, w io.Writer) error {
					time.Sleep(4 * time.Second)
					producerStarted.Store(true)
					if err := check(ctx); err != nil {
						return err
					}
					select {
					case <-proofDone:
					case <-ctx.Done():
						return ctx.Err()
					}
					_, err := io.WriteString(w, "fixture")
					return err
				}, check)
				remoteErr := <-done
				if mode != "accepted" {
					if err != clusterbootstrap.ErrSessionAuthority || progress != (clusterbootstrap.PreparationProgress{}) || remoteErr == nil {
						t.Fatal("revocation escaped", progress, err, remoteErr)
					}
				} else if err != nil || progress.Step != "empty" || remoteErr != nil {
					t.Fatal("fresh proof lost after waiting for producer", progress, err, remoteErr)
				}
				select {
				case <-proofDone:
					if mode == "proof deadline" {
						t.Fatal("expired proof completed")
					}
				default:
					if mode != "proof deadline" {
						t.Fatal("challenge never completed its own proof")
					}
				}
			})
		})
	}
}

func TestPreparationAuthorityCancelledWaiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		check := preparationAuthority(func(ctx context.Context) error {
			close(entered) // A cancelled second call must never enter.
			<-release
			return ctx.Err()
		}, true)
		first := make(chan error, 1)
		go func() { first <- check(context.Background()) }()
		<-entered
		wait, cancel := context.WithCancel(context.Background())
		second := make(chan error, 1)
		go func() { second <- check(wait) }()
		synctest.Wait()
		cancel()
		if err := <-second; err == nil {
			t.Fatal("cancelled waiter accepted")
		}
		close(release)
		if err := <-first; err != nil {
			t.Fatal(err)
		}
	})
}

func TestArtifactPublicationStderrRetainsOnlyKnownCheck(t *testing.T) {
	for _, tc := range []struct {
		text, want string
		overflow   bool
	}{
		{"private unrelated detail\nborealis-publication-check artifact_23_custody\n", "artifact_23_custody", false},
		{"borealis-prejoin-check proof_start_observation\n", "proof_start_observation", false},
		{"borealis-prejoin-check proof_activation_fenced\n", "proof_activation_fenced", false},
		{"borealis-prejoin-check proof_image_identity\n", "proof_image_identity", false},
		{"borealis-prejoin-check proof_image_identity secret\n", "other_output_redacted", false},
		{"borealis-prejoin-check proof_start_observation secret\n", "other_output_redacted", false},
		{"borealis-prejoin-check engine_processes_command_bounds\n", "engine_processes_command_bounds", false},
		{"borealis-prejoin-check identity_processes_command_bounds\n", "identity_processes_command_bounds", false},
		{"borealis-prejoin-check engine_processes_command_bounds private\n", "other_output_redacted", false},
		{"borealis-prejoin-check proof_unknown\n", "other_output_redacted", false},
		{"borealis-prejoin-check proof_start_observation\n", "output_limit", true},
		{"borealis-publication-check artifact_01_retained_file\n", "artifact_01_retained_file", false},
		{"borealis-publication-check artifact_03_reservation_nonzero\n", "artifact_03_reservation_nonzero", false},
		{"borealis-publication-check artifact_03_reservation_nonzero confidential\n", "other_output_redacted", false},
		{"borealis-publication-check artifact_37_final_digest\n", "artifact_37_final_digest", false},
		{"borealis-publication-check artifact_00_source\n", "other_output_redacted", false},
		{"borealis-publication-check artifact_38_source\n", "other_output_redacted", false},
		{"borealis-publication-check artifact_02_private-value\n", "other_output_redacted", false},
		{"borealis-publication-check artifact_01_copy private-value\n", "other_output_redacted", false},
		{"borealis-publication-check artifact_01_copy\n", "output_limit", true},
	} {
		var output boundedOutput
		output.buffer.WriteString(tc.text)
		output.overflow = tc.overflow
		if got := preparationStderrClass(&output); got != tc.want {
			t.Fatalf("classification %q, want %q", got, tc.want)
		}
	}
}
