package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"borealis/api-backend/internal/engineidentity"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

var errBootstrapSource = errors.New("source preparation evidence unavailable or changed; private data withheld")

// Only local stage labels reach the host journal. The SSH protocol streams
// carry private data, so never forward an underlying error or packet here.
type bootstrapSourceStage string

func (s bootstrapSourceStage) Error() string { return string(s) }
func (s bootstrapSourceStage) Unwrap() error { return errBootstrapSource }

type bootstrapHostStepObserverKey struct{}

type bootstrapHostStepObserver func(bootstrapSourceStage, string, time.Duration)

// The step name is chosen by the installer. Child output, command arguments
// and errors can contain private material and do not enter the host journal.
func observeBootstrapHostStep(ctx context.Context, name bootstrapSourceStage, run func() error) error {
	observe, ok := ctx.Value(bootstrapHostStepObserverKey{}).(bootstrapHostStepObserver)
	if !ok {
		return run()
	}
	started := time.Now()
	observe(name, "entered", 0)
	err := run()
	status := "completed"
	if err != nil {
		status = "failed"
	}
	observe(name, status, time.Since(started))
	return err
}

func writeBootstrapInspectionFailure(journal string, stage bootstrapSourceStage, elapsed time.Duration) {
	conn, err := net.DialTimeout("unixgram", journal, 100*time.Millisecond)
	if err != nil {
		return
	}
	defer conn.Close()
	if conn.SetWriteDeadline(time.Now().Add(100*time.Millisecond)) == nil {
		fmt.Fprintf(conn, "PRIORITY=4\nSYSLOG_IDENTIFIER=borealis-native-inspection\nMESSAGE=Native progress inspection failed at %s after %s\n", stage, elapsed.Round(time.Millisecond))
	}
}

// The caller supplies a protocol-validated request and fixed classifications.
func writeBootstrapSessionEvent(journal string, binding clusterbootstrap.SessionBinding, action string, stage bootstrapSourceStage, status, guardReason string, elapsed time.Duration) {
	if binding.Validate() != nil {
		return
	}
	conn, err := net.DialTimeout("unixgram", journal, 100*time.Millisecond)
	if err != nil {
		return
	}
	defer conn.Close()
	if conn.SetWriteDeadline(time.Now().Add(100*time.Millisecond)) == nil {
		fmt.Fprintf(conn, "SYSLOG_IDENTIFIER=borealis-native-preparation\nMESSAGE=operation=%s target=%s attempt=%d generation=%d action=%s phase=%s status=%s elapsed_ms=%d guard=%s\n",
			binding.OperationID, binding.TargetID, binding.OperationAttempt, binding.Generation, action, stage, status, elapsed.Milliseconds(), guardReason)
	}
}

func bootstrapSourceSessionContained(args []string) {
	bootstrapSourceSessionContainedFor(args, false)
}

func bootstrapSourceSessionContainedFor(args []string, artifacts bool) {
	nonce := bootstrapSessionNonce(args)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	newGuard := clusterbootstrap.NewExecutorGuard
	if artifacts {
		newGuard = clusterbootstrap.NewArtifactExecutorGuard
	}
	guard, executor, err := newGuard(ctx, nonce)
	if err != nil {
		fatalf("source preparation executor invalid")
	}
	defer guard.Close()
	pin, err := pinBootstrapExecutable(ctx)
	if err != nil {
		fatalf("preparation executor identity unavailable")
	}
	defer pin.file.Close()
	defer pin.installed.close()
	ctx = context.WithValue(ctx, bootstrapExecutablePinKey{}, pin)
	started := time.Now()
	var firstFailure sync.Once
	report := func(request clusterbootstrap.PreparationSessionRequest, stage bootstrapSourceStage, err error) error {
		if err != nil {
			var publication *clusterbootstrap.ArtifactPublicationFailure
			if errors.As(err, &publication) && clusterbootstrap.ValidArtifactPublicationCode(publication.Error()) {
				stage = bootstrapSourceStage(publication.Error())
				fmt.Fprintln(os.Stderr, "borealis-publication-check", stage)
			}
			firstFailure.Do(func() {
				var proof clusterbootstrap.PrejoinProofFailure
				if errors.As(err, &proof) && clusterbootstrap.ValidPrejoinProofCode(proof.Error()) {
					stage = bootstrapSourceStage(proof)
				}
				var specific bootstrapSourceStage
				if errors.As(err, &specific) {
					stage = specific
				}
				if clusterbootstrap.ValidPrejoinProofCode(string(stage)) {
					fmt.Fprintln(os.Stderr, "borealis-prejoin-check", stage)
				}
				if _, validErr := request.Expected(); validErr != nil {
					return
				}
				if request.Action == "inspect_preparation_progress" {
					writeBootstrapInspectionFailure("/run/systemd/journal/socket", stage, time.Since(started))
				}
				writeBootstrapSessionEvent("/run/systemd/journal/socket", request.Session.Binding, request.Action, stage, "failed", guard.FailureReason(), time.Since(started))
			})
		}
		return err
	}
	verify := func(ctx context.Context, request clusterbootstrap.PreparationSessionRequest) error {
		if err := verifyBootstrapSource(ctx, request, true); err != nil {
			return report(request, "host_verification", err)
		}
		if request.IdentitySource != nil {
			_, err := bootstrapPrejoinQuiescence(ctx, request)
			return report(request, "target_quiescence", err)
		}
		return nil
	}
	var progress clusterbootstrap.PreparationProgress
	var completion *clusterbootstrap.PrejoinPreparationReceipt
	receive := func(ctx context.Context, request clusterbootstrap.PreparationSessionRequest, input io.Reader) (result error) {
		expected, err := request.Expected()
		if err != nil || request.Session.Nonce != nonce {
			return errBootstrapSource
		}
		catalogManager, err := clusterbootstrap.CatalogManagerForExecution(expected, request.Session.ManagerSHA256)
		if err != nil {
			return report(request, "pair_executor_binding", err)
		}
		if bootstrapHostAction(request.Action) || request.Action == "prepare_runtime_identity" || request.Action == "complete_runtime_identity" || bootstrapIdentityActivationAction(request.Action) || request.Action == "start_prepared_k3s" || request.Action == "reconcile_prepared_k3s_start" {
			observe := bootstrapHostStepObserver(func(phase bootstrapSourceStage, status string, elapsed time.Duration) {
				writeBootstrapSessionEvent("/run/systemd/journal/socket", expected.Target, request.Action, phase, status, guard.FailureReason(), elapsed)
			})
			ctx = context.WithValue(ctx, bootstrapHostStepObserverKey{}, observe)
		}
		began := time.Now()
		writeBootstrapSessionEvent("/run/systemd/journal/socket", expected.Target, request.Action, "receive", "entered", guard.FailureReason(), 0)
		defer func() {
			if result != nil {
				report(request, "input_transfer_or_cleanup", result)
			} else {
				writeBootstrapSessionEvent("/run/systemd/journal/socket", expected.Target, request.Action, "receive", "completed", guard.FailureReason(), time.Since(began))
			}
		}()
		check := func(ctx context.Context) error {
			if guard.CheckAuthority(ctx) != nil {
				return report(request, "executor_authority", errBootstrapSource)
			}
			return nil
		}
		executable, err := os.Executable()
		if err != nil {
			return report(request, "receiver_executable", errBootstrapSource)
		}
		// The outer root wrapper owns this entire parent and removes it even
		// when this helper exits without running input cleanup. Never stage
		// direct /opt children beyond that wrapper's exact cleanup ownership.
		scratch, err := bootstrapSourceScratch(executable, bootstrapSourceSafeDirectory)
		if err != nil {
			return report(request, "receiver_scratch", errBootstrapSource)
		}
		consume := func(ctx context.Context, inputs *clusterbootstrap.PreparationInputs, material *engineidentity.Material, assets *clusterbootstrap.PreparationArtifacts, join *clusterbootstrap.K3sJoinMaterial) error {
			if check(ctx) != nil || verify(ctx, request) != nil || check(ctx) != nil {
				return errBootstrapSource
			}
			// Bind fresh prerequisites once, immediately before the journal
			// boundary. Session renewals and reconciliation retain live host,
			// boot, path and executor checks without replaying discovery.
			if verifyBootstrapTargetCPU(ctx, expected, request.Action, clusterbootstrap.ObservePreparationTargetCPU) != nil {
				return report(request, "target_cpu", errBootstrapSource)
			}
			if verifyBootstrapTargetPackages(ctx, expected, request.Action, readBootstrapDockerProbe) != nil {
				return report(request, "target_packages", errBootstrapSource)
			}
			if err := check(ctx); err != nil {
				return err
			}
			// The supervised root helper owns only this fixed private journal.
			// Parent safety is checked independently before creating its leaf.
			if bootstrapSourceSafeDirectory("/var/lib") != nil || ensureBootstrapMutationRoot("/var/lib") != nil {
				return report(request, "journal_directory", errBootstrapSource)
			}
			authority := func(ctx context.Context) error {
				if err := check(ctx); err != nil {
					return err
				}
				if err := verifyBootstrapSourceCustody(ctx, request, expected.TargetBootID); err != nil {
					return report(request, "journal_authority", err)
				}
				return check(ctx)
			}
			openJournal := clusterbootstrap.OpenMutationJournal
			if artifacts {
				openJournal = clusterbootstrap.OpenArtifactMutationJournal
			}
			journal, err := openJournal(ctx, bootstrapMutationRoot, expected.Target, expected.Source, nonce, authority)
			if err != nil {
				return report(request, "journal_open", errBootstrapSource)
			}
			if request.IdentitySource != nil {
				install, installErr := bootstrapPrejoinInstallation(ctx, request, authority)
				if installErr != nil {
					return errors.Join(report(request, "installation_binding", installErr), report(request, "journal_close", journal.Close()))
				}
				if request.Action == "publish_prejoin_artifacts" || request.Action == "continue_prejoin_artifacts" || request.Action == "reconcile_prejoin_k3s_configuration" || request.Action == "reconcile_prepared_k3s_start" {
					checkInstallation, checkQuiesced := install.Check, install.Quiesced
					install.Check = func() error { return report(request, "installation_custody", checkInstallation()) }
					install.Quiesced = func() error { return report(request, "target_quiescence", checkQuiesced()) }
				}
				switch request.Action {
				case "activate_prejoin_identity", "reconcile_prejoin_identity_activation":
					if clusterbootstrap.PreparingMemberCatalog(expected.Source) {
						catalog, catalogErr := inputs.MemberCatalog(assets)
						if catalogErr != nil || catalog.Source != expected.Source || catalog.Verify(pin.digest) != nil {
							return errors.Join(report(request, "member_catalog", errBootstrapSource), report(request, "journal_close", journal.Close()))
						}
						pin.catalog = &catalog
					}
					manager := clusterbootstrap.PreparedNodeManagerActions{
						Verify: func(ctx context.Context) error {
							return observeBootstrapHostStep(ctx, "node_manager.verify", func() error {
								return verifyPreparedNodeManager(ctx, expected.Source.SourceSHA, authority)
							})
						},
					}
					if request.Action == "reconcile_prejoin_identity_activation" {
						var receipt clusterbootstrap.PrejoinPreparationReceipt
						receipt, err = inputs.ReconcilePrejoinPreparation(ctx, journal, install, material, assets, request.PostgresReference,
							func(ctx context.Context) error {
								return proveBootstrapPreparedK3sStartHost(ctx, expected, install.Binding, join, authority)
							}, join, bootstrapNativePreparedImageActions(expected, install.Binding, join, guard, executor, authority, true), manager)
						if err == nil {
							completion = &receipt
						}
						break
					}
					manager.Ensure = func(ctx context.Context, hostLock, identityLock *os.File) error {
						return observeBootstrapHostStep(ctx, "node_manager.install", func() error {
							return ensurePreparedNodeManager(ctx, expected.Source.SourceSHA, authority, func(ctx context.Context, step bootstrapHostCommand) error {
								return runBootstrapHostCommand(ctx, step, hostLock, identityLock, guard, executor, authority)
							})
						})
					}
					_, err = inputs.ActivatePrejoinIdentity(ctx, journal, install, material, assets, request.PostgresReference,
						func(ctx context.Context) error {
							return proveBootstrapPreparedK3sStartHost(ctx, expected, install.Binding, join, authority)
						}, join, bootstrapNativePreparedImageActions(expected, install.Binding, join, guard, executor, authority, true), manager)
				case "verify_prepared_images", "reconcile_prepared_images":
					operation := inputs.VerifyPreparedImages
					if request.Action == "reconcile_prepared_images" {
						operation = inputs.ReconcilePreparedImages
					}
					_, err = operation(ctx, journal, install, material, assets, request.PostgresReference,
						func(ctx context.Context) error {
							return proveBootstrapPreparedK3sStartHost(ctx, expected, install.Binding, join, authority)
						}, join, bootstrapNativePreparedImageActions(expected, install.Binding, join, guard, executor, authority, false))
				case "start_prepared_k3s", "reconcile_prepared_k3s_start":
					operation := inputs.StartPreparedK3s
					if request.Action == "reconcile_prepared_k3s_start" {
						operation = inputs.ReconcilePreparedK3sStart
					}
					_, err = operation(ctx, journal, install, material, assets, request.PostgresReference,
						func(ctx context.Context) error {
							return observeBootstrapHostStep(ctx, "startup.host_proof", func() error {
								return proveBootstrapPreparedK3sStartHost(ctx, expected, install.Binding, join, authority)
							})
						},
						join, bootstrapNativeK3sStartActions(expected, install.Binding, join, guard, executor, authority, false))
				case "continue_prejoin_artifacts":
					_, err = inputs.ContinuePrejoinArtifacts(ctx, journal, install, material, assets, request.PostgresReference,
						func(ctx context.Context) error { return proveBootstrapPreparedHost(ctx, expected, authority) })
				case "publish_prejoin_artifacts":
					_, err = inputs.PublishPrejoinArtifacts(ctx, journal, install, material, assets, request.PostgresReference,
						func(ctx context.Context) error { return proveBootstrapPreparedHost(ctx, expected, authority) })
				case "reconcile_prejoin_artifacts":
					_, err = inputs.ReconcilePrejoinArtifacts(ctx, journal, install, material, assets, request.PostgresReference,
						func(ctx context.Context) error { return proveBootstrapPreparedHost(ctx, expected, authority) })
				case "install_prejoin_k3s":
					_, err = inputs.InstallPrejoinK3s(ctx, journal, install, material, assets, request.PostgresReference,
						func(ctx context.Context) error { return proveBootstrapPreparedHost(ctx, expected, authority) }, bootstrapNativeK3sActions(expected, guard, executor, authority))
				case "reconcile_prejoin_k3s":
					_, err = inputs.ReconcilePrejoinK3s(ctx, journal, install, material, assets, request.PostgresReference,
						func(ctx context.Context) error { return proveBootstrapPreparedHost(ctx, expected, authority) }, bootstrapNativeK3sActions(expected, guard, executor, authority).Prove)
				case "configure_prejoin_k3s", "reconcile_prejoin_k3s_configuration":
					operation := inputs.ConfigurePrejoinK3s
					if request.Action == "reconcile_prejoin_k3s_configuration" {
						operation = inputs.ReconcilePrejoinK3sConfiguration
					}
					_, err = operation(ctx, journal, install, material, assets, request.PostgresReference,
						func(ctx context.Context) error {
							return proveBootstrapPreparedK3sJoinHost(ctx, expected, install.Binding, join, authority)
						},
						join, bootstrapNativeK3sJoinActions(expected, install.Binding, join, guard, executor, authority))
				case "prepare_prejoin_identity_root":
					_, err = inputs.PreparePrejoinIdentityRoot(ctx, journal, install, material)
				case "reconcile_prejoin_identity_root":
					_, err = inputs.ReconcilePrejoinIdentityRoot(ctx, journal, install, material)
				case "install_prejoin_identity":
					_, err = inputs.InstallPreparedPrejoinIdentity(ctx, journal, install, material)
				case "complete_prejoin_identity":
					_, err = inputs.CompletePreparedPrejoinIdentity(ctx, journal, install, material)
				case "reconcile_prejoin_identity":
					_, err = inputs.ReconcilePreparedPrejoinIdentity(ctx, journal, install, material)
				case "prepare_prejoin_host":
					err = withBootstrapHostPackageCache(ctx, inputs, expected, authority, func(ctx context.Context, directory string) error {
						_, err := inputs.PreparePrejoinHost(ctx, journal, install, material, bootstrapNativeHostActions(expected, guard, executor, authority, directory))
						return err
					})
				case "complete_prejoin_host":
					_, err = inputs.CompletePrejoinHost(ctx, journal, install, material, bootstrapNativeHostRecovery(expected, guard, executor, authority))
				case "complete_prejoin_firewall":
					_, err = inputs.CompletePrejoinFirewall(ctx, journal, install, material, bootstrapNativeFirewallRecovery(expected, guard, executor, authority))
				case "resume_fresh_prejoin_host":
					err = withBootstrapHostPackageCache(ctx, inputs, expected, authority, func(ctx context.Context, directory string) error {
						_, err := inputs.ResumeFreshPrejoinHost(ctx, journal, install, material, bootstrapNativeHostActions(expected, guard, executor, authority, directory))
						return err
					})
				case "resume_repository_prejoin_host":
					err = withBootstrapHostPackageCache(ctx, inputs, expected, authority, func(ctx context.Context, directory string) error {
						_, err := inputs.ResumeRepositoryPrejoinHost(ctx, journal, install, material, bootstrapNativeRepositoryHostActions(expected, guard, executor, authority, directory))
						return err
					})
				case "reconcile_prejoin_host":
					// Proof-only API deliberately receives no preparation callback.
					_, err = inputs.ReconcilePrejoinHost(ctx, journal, install, material,
						bootstrapNativeHostActions(expected, guard, executor, authority, "").Prove)
				default:
					err = errBootstrapSource
				}
				if err == nil && bulkBootstrapHostObservation(request.Action) {
					err = verifyBootstrapSource(ctx, request, false)
				}
				return errors.Join(report(request, "native_action", err), report(request, "journal_close", journal.Close()))
			}
			switch request.Action {
			case "inspect_preparation_progress":
				progress, err = inputs.InspectPreparationProgress(ctx, journal)
				if err == nil {
					if progress.Step == "activate_identity" {
						err = verifyPreparedNodeManager(ctx, expected.Source.SourceSHA, check)
					} else {
						err = checkBootstrapManagerAbsent(ctx)
					}
				}
				report(request, "journal_cursor", err)
			case "stage_source":
				_, err = inputs.PublishSource(ctx, journal)
			case "reconcile_source":
				_, err = inputs.ReconcileSource(ctx, journal)
			case "reconcile_source_absent":
				_, err = inputs.ReconcileSourceAbsent(ctx, journal)
			case "prepare_runtime_identity":
				_, err = inputs.PrepareRuntimeIdentity(ctx, journal, clusterbootstrap.RuntimeIdentityActions{
					Prepare: func(ctx context.Context, lock *os.File) error {
						return prepareBootstrapRuntimeIdentity(ctx, lock, authority)
					}, Prove: proveBootstrapRuntimeAccount,
				})
			case "complete_runtime_identity":
				_, err = inputs.CompleteRuntimeIdentity(ctx, journal, clusterbootstrap.RuntimeIdentityRecoveryActions{
					ProveGroupOnly: proveBootstrapRuntimeGroupOnly,
					CompleteUser: func(ctx context.Context, lock *os.File) error {
						return completeBootstrapRuntimeIdentity(ctx, lock, authority)
					},
					Prove: proveBootstrapRuntimeAccount,
				})
			case "reconcile_runtime_identity":
				_, err = inputs.ReconcileRuntimeIdentity(ctx, journal, proveBootstrapRuntimeAccount)
			default:
				err = errBootstrapSource
			}
			return errors.Join(report(request, "native_action", err), report(request, "journal_close", journal.Close()))
		}
		if artifacts {
			if request.IdentitySource == nil || !(bootstrapArtifactAction(request.Action) || clusterbootstrap.HostPackagePreparationAction(request.Action)) {
				return errBootstrapSource
			}
			if clusterbootstrap.HostPackagePreparationAction(request.Action) {
				return clusterbootstrap.ConsumePrejoinHostPreparation(ctx, scratch, expected, catalogManager, *request.IdentitySource, input, check,
					func(ctx context.Context, inputs *clusterbootstrap.PreparationInputs, material *engineidentity.Material) error {
						return consume(ctx, inputs, material, nil, nil)
					})
			}
			if bootstrapK3sConfigurationAction(request.Action) || bootstrapK3sStartupAction(request.Action) {
				return clusterbootstrap.ConsumePrejoinK3sJoinPreparation(ctx, scratch, expected, catalogManager, *request.IdentitySource, request.PostgresReference, input, check, consume)
			}
			read := clusterbootstrap.ConsumePrejoinArtifactPreparation
			if clusterbootstrap.UsesPrejoinPublishedInventory(request.Action) {
				read = clusterbootstrap.ConsumePrejoinPublishedPreparation
			}
			return read(ctx, scratch, expected, catalogManager, *request.IdentitySource, request.PostgresReference, input, check,
				func(ctx context.Context, inputs *clusterbootstrap.PreparationInputs, material *engineidentity.Material, assets *clusterbootstrap.PreparationArtifacts) error {
					return consume(ctx, inputs, material, assets, nil)
				})
		}
		if request.IdentitySource != nil {
			return clusterbootstrap.ConsumePrejoinPreparation(ctx, scratch, expected, catalogManager, *request.IdentitySource, input, check, func(ctx context.Context, inputs *clusterbootstrap.PreparationInputs, material *engineidentity.Material) error {
				return consume(ctx, inputs, material, nil, nil)
			})
		}
		err = clusterbootstrap.ConsumePreparation(ctx, scratch, expected, catalogManager, input, check,
			func(ctx context.Context, inputs *clusterbootstrap.PreparationInputs) error {
				return consume(ctx, inputs, nil, nil, nil)
			})
		return report(request, "input_transfer_or_cleanup", err)
	}
	control, err := bootstrapControlInput(os.Stdin)
	if err != nil {
		fatalf("source preparation control input unavailable")
	}
	defer control.Close()
	sessionErr := clusterbootstrap.ServeSSHPreparation(ctx, control, os.Stdout, nonce, artifacts, openBootstrapInput, verify,
		func(ctx context.Context, request clusterbootstrap.PreparationSessionRequest, input io.Reader) (clusterbootstrap.PreparationSessionResult, error) {
			err := receive(ctx, request, input)
			return clusterbootstrap.PreparationSessionResult{Progress: progress, Completion: completion}, err
		}, guard.ObserveDeadline)
	if sessionErr != nil {
		fatalf("source preparation failed; inspect journal before any write retry")
	}

}

// systemd-run --pipe supplies a blocking descriptor. Register a nonblocking
// duplicate with Go's poller so session cancellation can interrupt a frame
// read even when the SSH peer is still waiting for our verification result.
func bootstrapControlInput(inherited *os.File) (*os.File, error) {
	fd, err := unix.FcntlInt(inherited.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		unix.Close(fd)
		return nil, err
	}
	input := os.NewFile(uintptr(fd), "preparation control input")
	if err := input.SetReadDeadline(time.Time{}); err != nil {
		input.Close()
		return nil, err
	}
	return input, nil
}

func bootstrapSourceScratch(executable string, safe func(string) error) (string, error) {
	parent := filepath.Dir(executable)
	suffix, prefix := strings.CutPrefix(filepath.Base(parent), "borealis-bootstrap-root.")
	if safe == nil || filepath.Base(executable) != "manager" || filepath.Clean(executable) != executable ||
		filepath.Dir(parent) != "/opt" || !prefix || len(suffix) != 10 {
		return "", errBootstrapSource
	}
	for _, c := range suffix {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return "", errBootstrapSource
		}
	}
	if safe(parent) != nil {
		return "", errBootstrapSource
	}
	return parent, nil
}

// Source/identity phases keep their narrow paths; host actions select an exact
// generated-file prefix without permitting K3s or identity-consumer startup.
// Controller still owns network/storage/cohort/configuration/admission proof.
// Capacity and phase-specific unit inventory are checked on entry and at
// completion. The authenticated executor still binds the live host and boot
// on every journal check. Native actions independently check the actual files,
// services and held fences at their mutation and reconciliation boundaries.
func bulkBootstrapHostObservation(action string) bool {
	return bootstrapHostAction(action) || bootstrapArtifactAction(action)
}

func verifyBootstrapSourceCustody(ctx context.Context, request clusterbootstrap.PreparationSessionRequest, bootID string) error {
	if !bulkBootstrapHostObservation(request.Action) {
		return verifyBootstrapSource(ctx, request, false)
	}
	if verifyBootstrapSessionHost(ctx, request.Session) != nil {
		return bootstrapSourceStage("host_identity")
	}
	boot, err := readBootstrapSourceBoot()
	if err != nil || boot != bootID+"\n" || ctx.Err() != nil {
		return bootstrapSourceStage("boot_identity")
	}
	return nil
}

func verifyBootstrapSource(ctx context.Context, request clusterbootstrap.PreparationSessionRequest, destination bool) error {
	expected, err := request.Expected()
	if err != nil || ctx.Err() != nil {
		return bootstrapSourceStage("request")
	}
	root, err := os.OpenRoot("/")
	if err != nil {
		return bootstrapSourceStage("host_root")
	}
	defer root.Close()
	return verifyBootstrapSourceWith(ctx, request, destination, bootstrapSourceObservers{
		host: verifyBootstrapSessionHost,
		boot: readBootstrapSourceBoot,
		paths: func(action string, destination bool) error {
			if action == "inspect_preparation_progress" {
				return verifyBootstrapProgressPaths(root, expected)
			}
			if bootstrapArtifactAction(action) {
				return verifyBootstrapArtifactPaths(root, expected, action, destination)
			}
			if bootstrapHostAction(action) {
				return verifyBootstrapHostPaths(root, expected, action, destination)
			}
			return verifyBootstrapSourcePaths(root, action, destination)
		},
		units: func(ctx context.Context) error {
			absent := []string{"k3s-agent.service"}
			// The concrete manager may appear only after identity activation.
			// Progress inspection also checks the locked journal before returning.
			if bootstrapPreparedManagerPhase(request.Action, destination) && !bootstrapDockerPathAbsent(root, "etc/borealis") {
				if request.Action != "inspect_preparation_progress" {
					if err := verifyPreparedNodeManager(ctx, expected.Source.SourceSHA, func(ctx context.Context) error { return ctx.Err() }); err != nil {
						return bootstrapSourceStage("node_manager.identity")
					}
				}
			} else {
				if !bootstrapManagerFilesAbsent(root) {
					return bootstrapSourceStage("node_manager.unexpected")
				}
				absent = append(absent, defaultServiceName)
			}
			var err error
			switch {
			case bootstrapK3sStartupAction(request.Action) || request.Action == "inspect_preparation_progress":
				if request.Action == "start_prepared_k3s" && destination {
					err = observeBootstrapInertK3s(ctx, true)
				} else {
					err = observeBootstrapStartingK3s(ctx, request.Action == "inspect_preparation_progress")
				}
			case bootstrapK3sConfigurationAction(request.Action):
				err = observeBootstrapInertK3s(ctx, true)
			case bootstrapK3sAction(request.Action):
				err = observeBootstrapInertK3s(ctx, false)
			default:
				absent = append(absent, "k3s.service")
			}
			if err != nil {
				return bootstrapSourceStage("k3s.service")
			}
			return observeBootstrapAbsentUnits(ctx, absent)
		},
	})
}

type bootstrapSourceObservers struct {
	host  func(context.Context, clusterbootstrap.SessionRequest) error
	boot  func() (string, error)
	paths func(string, bool) error
	units func(context.Context) error
}

func verifyBootstrapSourceWith(ctx context.Context, request clusterbootstrap.PreparationSessionRequest, destination bool, observers bootstrapSourceObservers) error {
	expected, err := request.Expected()
	if err != nil || ctx.Err() != nil || observers.host == nil || observers.boot == nil || observers.paths == nil || observers.units == nil {
		return bootstrapSourceStage("request")
	}
	checkHost := func() error {
		if ctx.Err() != nil || observers.host(ctx, request.Session) != nil {
			return bootstrapSourceStage("host_identity")
		}
		boot, err := observers.boot()
		if err != nil || boot != expected.TargetBootID+"\n" || ctx.Err() != nil {
			return bootstrapSourceStage("boot_identity")
		}
		return nil
	}
	if err := checkHost(); err != nil {
		return err
	}
	if observers.paths(request.Action, destination) != nil {
		return bootstrapSourceStage("host_paths")
	}
	if err := observers.units(ctx); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return bootstrapSourceStage("cancelled")
	}
	if observers.paths(request.Action, destination) != nil {
		return bootstrapSourceStage("host_paths_recheck")
	}
	return checkHost()
}

func verifyBootstrapMachineAndBoot(machineFile, machineID, bootID string) error {
	machine, err := readBootstrapPublicFile(machineFile, 128)
	if err != nil || strings.TrimSpace(string(machine)) != machineID {
		return errBootstrapSource
	}
	boot, err := readBootstrapSourceBoot()
	if err != nil || boot != bootID+"\n" {
		return errBootstrapSource
	}
	return nil
}

func readBootstrapSourceBoot() (string, error) {
	// procfs reports st_size zero. Authenticate the fixed kernel file and bound the actual read.
	boot, err := os.OpenFile("/proc/sys/kernel/random/boot_id", os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", errBootstrapSource
	}
	var fs unix.Statfs_t
	var st unix.Stat_t
	if unix.Fstatfs(int(boot.Fd()), &fs) != nil || fs.Type != unix.PROC_SUPER_MAGIC ||
		unix.Fstat(int(boot.Fd()), &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0022 != 0 || st.Nlink != 1 {
		boot.Close()
		return "", errBootstrapSource
	}
	raw, readErr := io.ReadAll(io.LimitReader(boot, 65))
	closeErr := boot.Close()
	if readErr != nil || closeErr != nil || len(raw) != 37 {
		return "", errBootstrapSource
	}
	return string(raw), nil
}

func bootstrapSourceSafeDirectory(path string) error {
	root, err := os.OpenRoot("/")
	if err != nil {
		return errBootstrapSource
	}
	defer root.Close()
	absent, err := bootstrapSourcePath(root, strings.TrimPrefix(path, "/"))
	if err != nil || absent {
		return errBootstrapSource
	}
	return nil
}

func verifyBootstrapSourcePaths(root *os.Root, action string, destination bool) error {
	switch action {
	case "stage_source", "reconcile_source", "reconcile_source_absent", "prepare_runtime_identity", "complete_runtime_identity", "reconcile_runtime_identity",
		"prepare_prejoin_identity_root", "reconcile_prejoin_identity_root", "install_prejoin_identity", "complete_prejoin_identity", "reconcile_prejoin_identity":
	default:
		return errBootstrapSource
	}
	for _, path := range []string{"etc/borealis", "etc/rancher/k3s", "var/lib/rancher/k3s", "usr/local/bin/k3s", "var/lib/kubelet", "etc/kubernetes"} {
		absent, err := bootstrapSourcePath(root, path)
		if err != nil || !absent {
			return errBootstrapSource
		}
	}
	if destination {
		absent, err := bootstrapSourcePath(root, "opt/Borealis")
		if err != nil || absent != (action == "stage_source" || action == "reconcile_source_absent") {
			return errBootstrapSource
		}
	}
	return nil
}

// Walk ancestors without following links. Missing leaf/ancestor is absence;
// permissions, unexpected types and inaccessible metadata are never absence.
func bootstrapSourcePath(root *os.Root, path string) (bool, error) {
	current := ""
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." {
			return false, errBootstrapSource
		}
		current = filepath.Join(current, part)
		info, err := root.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		if err != nil || !info.IsDir() || info.Mode().Perm()&0022 != 0 {
			return false, errBootstrapSource
		}
		owner, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(owner.Uid) != os.Geteuid() {
			return false, errBootstrapSource
		}
	}
	return false, nil
}

func observeBootstrapAbsentUnit(parent context.Context, unit string) error {
	return observeBootstrapAbsentUnits(parent, []string{unit})
}

// All units in this observation must be absent. Match every record by the
// requested systemd Id, independently of the order of the reply.
func observeBootstrapAbsentUnits(parent context.Context, units []string) error {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	args := []string{"show", "--no-pager", "--property=Id,LoadState,ActiveState,SubState,MainPID,ControlPID,NeedDaemonReload,Job", "--"}
	command := exec.CommandContext(ctx, "/usr/bin/systemctl", append(args, units...)...)
	command.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}
	command.WaitDelay = 250 * time.Millisecond
	output := &identityConsumerOutput{}
	command.Stdout, command.Stderr = output, io.Discard
	if command.Run() != nil || ctx.Err() != nil {
		return bootstrapSourceStage("unit_inventory")
	}
	return validateBootstrapAbsentUnits(output.buffer.String(), units)
}

func validateBootstrapAbsentUnits(raw string, units []string) error {
	invalid := bootstrapSourceStage("unit_inventory")
	if len(units) == 0 || len(units) > 3 || len(raw) > len(units)*4096 || !strings.HasSuffix(raw, "\n") {
		return invalid
	}
	remaining := make(map[string]bool, len(units))
	for _, unit := range units {
		remaining[unit] = true
	}
	records := strings.Split(strings.TrimSuffix(raw, "\n"), "\n\n")
	if len(records) != len(units) || len(remaining) != len(units) {
		return invalid
	}
	for _, record := range records {
		var properties []string
		id := ""
		for _, line := range strings.Split(record, "\n") {
			if value, ok := strings.CutPrefix(line, "Id="); ok {
				if !remaining[value] || id != "" {
					return invalid
				}
				id = value
			} else {
				properties = append(properties, line)
			}
		}
		if id == "" {
			return invalid
		}
		if validateBootstrapAbsentUnit(strings.Join(properties, "\n")+"\n") != nil {
			return bootstrapSourceStage(id)
		}
		delete(remaining, id)
	}
	return nil
}

func validateBootstrapAbsentUnit(raw string) error {
	want := map[string]string{"LoadState": "not-found", "ActiveState": "inactive", "SubState": "dead", "MainPID": "0", "ControlPID": "0", "NeedDaemonReload": "no", "Job": ""}
	if len(raw) > 4096 || !strings.HasSuffix(raw, "\n") {
		return errBootstrapSource
	}
	for _, line := range strings.Split(strings.TrimSuffix(raw, "\n"), "\n") {
		key, value, ok := strings.Cut(line, "=")
		expected, exists := want[key]
		if !ok || !exists || value != expected {
			return errBootstrapSource
		}
		delete(want, key)
	}
	if len(want) != 0 {
		return errBootstrapSource
	}
	return nil
}
