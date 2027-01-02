package clusterbootstrap

import (
	"borealis/api-backend/internal/engineidentity"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"slices"
)

// PrejoinProofFailure identifies the failed read without retaining input,
// subprocess output or private errors across the identity fence.
type PrejoinProofFailure string

func (e PrejoinProofFailure) Error() string { return string(e) }

// ValidPrejoinProofCode also bounds the untrusted remote stderr channel.
func ValidPrejoinProofCode(code string) bool {
	switch code {
	case "engine_processes_command_bounds", "identity_processes_command_bounds",
		"proof_source", "proof_host", "proof_archives", "proof_inputs",
		"proof_join_binding", "proof_installation", "proof_join_files",
		"proof_start_config", "proof_start_observation", "proof_start_identity",
		"proof_image_observation", "proof_image_identity", "proof_manager_install",
		"proof_manager_verify", "proof_activation_release", "proof_activation_fenced",
		"proof_receipt", "proof_journal", "proof_final_result", "proof_identity_fence":
		return true
	}
	return false
}

// PublishPrejoinArtifacts stages the complete immutable cohort without running
// K3s, its installer, image import or any identity consumer. The native host
// proof must independently recheck prepared packages/services/firewall while
// permitting only this phase's inert K3s files. Installation.Check retains
// current source, boot, mount, account, lease and producer custody throughout.
// postgresReference must come from independently fenced source evidence.
func (p *PreparationInputs) PublishPrejoinArtifacts(ctx context.Context, j *MutationJournal, install engineidentity.Installation, material *engineidentity.Material, artifacts *PreparationArtifacts, postgresReference string, proveHost func(context.Context) error) (string, error) {
	if os.Geteuid() != 0 || install.UID != PreparationRuntimeID || install.GID != PreparationRuntimeID {
		return "", ErrMutationJournal
	}
	return p.prejoinArtifactsTransaction(ctx, j, install, material, artifacts, postgresReference, proveHost, "/opt", "/", false)
}

// ContinuePrejoinArtifacts is restricted to a retained intent from an older
// claim. A complete cohort is reconciled without any publication. An incomplete
// cohort must pass the journal's double proof under both native fences.
func (p *PreparationInputs) ContinuePrejoinArtifacts(ctx context.Context, j *MutationJournal, install engineidentity.Installation, material *engineidentity.Material, artifacts *PreparationArtifacts, postgresReference string, proveHost func(context.Context) error) (string, error) {
	if os.Geteuid() != 0 || install.UID != PreparationRuntimeID || install.GID != PreparationRuntimeID {
		return "", ErrMutationJournal
	}
	return p.continueArtifacts(ctx, j, install, material, artifacts, postgresReference, proveHost, "/opt", "/")
}

func (p *PreparationInputs) continueArtifacts(ctx context.Context, j *MutationJournal, install engineidentity.Installation, material *engineidentity.Material, artifacts *PreparationArtifacts, postgresReference string, proveHost func(context.Context) error, parent, systemPath string) (string, error) {
	if j == nil {
		return "", ErrMutationJournal
	}
	j.mu.Lock()
	record := j.state.Steps["stage_images"]
	valid := len(j.state.Steps) == 6 && record.State == "intent" && record.Binding.Generation < j.state.Owner.Generation && record.Executor != j.executor
	j.mu.Unlock()
	if !valid {
		return "", ErrMutationUnknown
	}
	return p.prejoinArtifactsTransaction(ctx, j, install, material, artifacts, postgresReference, proveHost, parent, systemPath, false)
}

// ReconcilePrejoinArtifacts reads all 37 files after prior producers stop. It
// never retries writes, removes interrupted files or declares partial effects
// absent. A complete independent proof is required before settling intent.
func (p *PreparationInputs) ReconcilePrejoinArtifacts(ctx context.Context, j *MutationJournal, install engineidentity.Installation, material *engineidentity.Material, artifacts *PreparationArtifacts, postgresReference string, proveHost func(context.Context) error) (string, error) {
	if os.Geteuid() != 0 || install.UID != PreparationRuntimeID || install.GID != PreparationRuntimeID {
		return "", ErrMutationJournal
	}
	return p.prejoinArtifactsTransaction(ctx, j, install, material, artifacts, postgresReference, proveHost, "/opt", "/", true)
}

func (p *PreparationInputs) prejoinArtifactsTransaction(ctx context.Context, j *MutationJournal, install engineidentity.Installation, material *engineidentity.Material, artifacts *PreparationArtifacts, postgresReference string, proveHost func(context.Context) error, parent, systemPath string, reconcile bool) (string, error) {
	return p.prejoinArtifactPhaseTransaction(ctx, j, install, material, artifacts, postgresReference, proveHost, parent, systemPath, reconcile, nil)
}

func (p *PreparationInputs) prejoinArtifactPhaseTransaction(ctx context.Context, j *MutationJournal, install engineidentity.Installation, material *engineidentity.Material, artifacts *PreparationArtifacts, postgresReference string, proveHost func(context.Context) error, parent, systemPath string, reconcile bool, runtime *PrejoinK3sActions) (string, error) {
	return p.prejoinArtifactPhaseTransactionWithJoin(ctx, j, install, material, artifacts, postgresReference, proveHost, parent, systemPath, reconcile, runtime, nil)
}

func (p *PreparationInputs) prejoinArtifactPhaseTransactionWithJoin(ctx context.Context, j *MutationJournal, install engineidentity.Installation, material *engineidentity.Material, artifacts *PreparationArtifacts, postgresReference string, proveHost func(context.Context) error, parent, systemPath string, reconcile bool, runtime *PrejoinK3sActions, join *prejoinK3sJoinPhase) (string, error) {
	return p.prejoinArtifactPhaseTransactionWithStart(ctx, j, install, material, artifacts, postgresReference, proveHost, parent, systemPath, reconcile, runtime, join, nil, nil)
}

func (p *PreparationInputs) prejoinArtifactPhaseTransactionWithStart(ctx context.Context, j *MutationJournal, install engineidentity.Installation, material *engineidentity.Material, artifacts *PreparationArtifacts, postgresReference string, proveHost func(context.Context) error, parent, systemPath string, reconcile bool, runtime *PrejoinK3sActions, join *prejoinK3sJoinPhase, start *prejoinK3sStartPhase, images *prejoinImageVerificationPhase) (string, error) {
	return p.prejoinArtifactPhaseTransactionWithReceipt(ctx, j, install, material, artifacts, postgresReference, proveHost, parent, systemPath, reconcile, runtime, join, start, images, nil, nil)
}

func (p *PreparationInputs) prejoinArtifactPhaseTransactionWithReceipt(ctx context.Context, j *MutationJournal, install engineidentity.Installation, material *engineidentity.Material, artifacts *PreparationArtifacts, postgresReference string, proveHost func(context.Context) error, parent, systemPath string, reconcile bool, runtime *PrejoinK3sActions, join *prejoinK3sJoinPhase, start *prejoinK3sStartPhase, images *prejoinImageVerificationPhase, manager *PreparedNodeManagerActions, receipt *PrejoinPreparationReceipt) (string, error) {
	if p == nil || j == nil || artifacts == nil || artifacts.published && !reconcile && runtime == nil && join == nil && start == nil && images == nil || proveHost == nil || !ValidPostgresImageReference(postgresReference) {
		return "", ErrMutationJournal
	}
	step, maximum := "stage_images", 6
	if runtime != nil {
		step, maximum = "install_k3s", 7
		if runtime.Prove == nil || !reconcile && (runtime.CheckFresh == nil || runtime.Install == nil) {
			return "", ErrMutationJournal
		}
	}
	if join != nil {
		step, maximum = "configure_k3s", 8
		if runtime != nil || join.material == nil || join.actions.Installed == nil || join.actions.Prove == nil || !reconcile && (join.actions.CheckFresh == nil || join.actions.Configure == nil) {
			return "", ErrMutationJournal
		}
	}
	if start != nil {
		if runtime != nil || join != nil || start.material == nil || start.actions.Configured == nil || start.actions.Prove == nil || !reconcile && (start.actions.CheckFresh == nil || start.actions.Start == nil || start.actions.AfterStart == nil) {
			return "", ErrMutationJournal
		}
		step, maximum = "start_k3s", 9
		join = &prejoinK3sJoinPhase{material: start.material}
	}
	if images != nil {
		if runtime != nil || join != nil || start != nil || images.material == nil || images.actions.Observe == nil {
			return "", ErrMutationJournal
		}
		step, maximum = "verify_images", 10
		join = &prejoinK3sJoinPhase{material: images.material}
	}
	activate := manager != nil
	if activate {
		if images == nil || manager.Verify == nil || !reconcile && manager.Ensure == nil {
			return "", ErrMutationJournal
		}
		step, maximum = "activate_identity", 11
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	artifacts.mu.Lock()
	defer artifacts.mu.Unlock()
	install, hostInput, identity, err := p.prejoinHostPrefixRequest(ctx, j, install, material, parent, maximum)
	host := j.state.Steps["prepare_host"]
	if err != nil || host.State != "applied" || host.InputSHA256 != hostInput || host.ResultSHA256 != hostInput ||
		artifacts.expected != p.configuration.wire.Expected.Source || artifacts.k3sVersion != p.configuration.wire.Expected.K3sVersion || artifacts.postgresReference != postgresReference {
		return "", ErrMutationJournal
	}
	if activate {
		expectedCount := 10
		if reconcile {
			expectedCount = 11
		}
		if len(j.state.Steps) != expectedCount {
			return "", ErrMutationJournal
		}
		for name, record := range j.state.Steps {
			if record.Executor == j.executor || name != step && record.State != "applied" || name == step && record.State != "intent" && record.State != "applied" {
				return "", ErrMutationUnknown
			}
		}
		for _, prior := range j.state.History {
			if prior.Record.Executor == j.executor {
				return "", ErrMutationUnknown
			}
		}
		quiesced := install.Quiesced
		install.Quiesced = func() error {
			if j.priorExecutorsQuiescent(ctx) != nil || quiesced() != nil || j.priorExecutorsQuiescent(ctx) != nil {
				return ErrMutationUnknown
			}
			return nil
		}
	}
	continuing := step == "stage_images" && j.state.Steps[step].State == "intent"
	if !reconcile && !continuing {
		if _, exists := j.state.Steps[step]; exists {
			return "", ErrMutationUnknown
		}
	}
	if p.Verify(ctx, p.configuration.wire.Expected, j.authority) != nil || prejoinDirectoryBoundary(ctx, j, install) != nil || j.priorExecutorsQuiescent(ctx) != nil {
		return "", ErrSessionAuthority
	}
	plan, err := artifacts.publicationPlan(ctx, j.authority)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(struct{ Domain, Host, Artifacts string }{"prejoin-artifact-publication-v1", hostInput, plan.digest})
	if err != nil {
		return "", ErrMutationJournal
	}
	sum := sha256.Sum256(raw)
	artifactInput := hex.EncodeToString(sum[:])
	input := artifactInput
	if runtime != nil || join != nil {
		prior := j.state.Steps["stage_images"]
		if prior.State != "applied" || prior.InputSHA256 != artifactInput || prior.ResultSHA256 != artifactInput {
			return "", ErrMutationJournal
		}
		digest := sha256.Sum256([]byte("prejoin-k3s-installation-v1\x00" + artifactInput))
		input = hex.EncodeToString(digest[:])
	}
	if join != nil {
		prior := j.state.Steps["install_k3s"]
		if prior.State != "applied" || prior.InputSHA256 != input || prior.ResultSHA256 != input {
			return "", ErrMutationJournal
		}
		joinDigest, err := join.material.inputDigest(ctx, p.configuration.wire.Expected, install.Binding, j.authority)
		if err != nil {
			return "", ErrMutationJournal
		}
		config, err := PrejoinK3sJoinConfiguration(p.configuration.wire.Expected)
		if err != nil {
			return "", ErrMutationJournal
		}
		digest := sha256.Sum256([]byte("prejoin-k3s-configuration-v1\x00" + input + "\x00" + joinDigest + "\x00" + config))
		input = hex.EncodeToString(digest[:])
	}
	startInput := ""
	if start != nil || images != nil {
		prior := j.state.Steps["configure_k3s"]
		if prior.State != "applied" || prior.InputSHA256 != input || prior.ResultSHA256 != input {
			return "", ErrMutationJournal
		}
		digest := sha256.Sum256([]byte("prepared-k3s-start-v1\x00" + input))
		input = hex.EncodeToString(digest[:])
		startInput = input
	}
	var imageTargets []ContainerdImageTarget
	startResult := ""
	if images != nil {
		prior := j.state.Steps["start_k3s"]
		if prior.State != "applied" || prior.InputSHA256 != startInput || !digestPattern.MatchString(prior.ResultSHA256) {
			return "", ErrMutationJournal
		}
		startResult = prior.ResultSHA256
		imageTargets, err = artifacts.importTargetsLocked(ctx, j.authority, images.pins)
		if err != nil {
			return "", ErrMutationJournal
		}
		digest, err := containerdImportTargetDigest(imageTargets)
		if err != nil {
			return "", ErrMutationJournal
		}
		sum := sha256.Sum256([]byte("prepared-image-verification-v1\x00" + startInput + "\x00" + startResult + "\x00" + digest))
		input = hex.EncodeToString(sum[:])
	}
	var observed K3sStartedObservation
	var completedReceipt PrejoinPreparationReceipt
	imageInput, imageResult := input, ""
	manifestDigest := plan.manifestDigest
	if activate {
		prior := j.state.Steps["verify_images"]
		if prior.State != "applied" || prior.InputSHA256 != imageInput || !digestPattern.MatchString(prior.ResultSHA256) {
			return "", ErrMutationJournal
		}
		imageResult = prior.ResultSHA256
		// A retained activation may still be observed using its original input.
		// It cannot attest the individual manifest digest for a new deployment.
		if reconcile && j.state.Steps[step].InputSHA256 == identityActivationInput(imageInput, imageResult, "") {
			manifestDigest = ""
		}
		input = identityActivationInput(imageInput, imageResult, manifestDigest)
		if reconcile && j.state.Steps[step].InputSHA256 != input {
			return "", ErrMutationJournal
		}
	}
	archive, err := os.Open(p.bundle.ArchivePath())
	if err != nil {
		return "", ErrPreparationConfig
	}
	defer archive.Close()
	environment, err := p.configuration.Environment()
	if err != nil {
		return "", err
	}
	defer clear(environment)
	identity.files = material.InstalledFiles()
	defer func() {
		for _, raw := range identity.files {
			clear(raw)
		}
	}()
	system, err := os.OpenRoot(systemPath)
	if err != nil {
		return "", ErrImageArchive
	}
	defer system.Close()
	source, err := os.OpenRoot(filepath.Join(parent, "Borealis"))
	if err != nil {
		return "", ErrPreparationConfig
	}
	defer source.Close()
	targets := prejoinArtifactTargets{system, source}
	extras := prejoinArtifactSourceProof{input: artifactInput, plan: plan}
	boundary := func(ctx context.Context) error { return prejoinDirectoryBoundary(ctx, j, install) }
	verifySourceContents := func(ctx context.Context) error {
		if verifySourceArchive(ctx, archive, p.bundle.asset) != nil {
			return ErrPreparationConfig
		}
		return verifyPublishedSourceWithArtifacts(ctx, archive, filepath.Join(parent, "Borealis"), environment, &identity, &extras, p.bundle.index)
	}
	proveSource := func(ctx context.Context) error {
		if boundary(ctx) != nil || verifySourceContents(ctx) != nil || boundary(ctx) != nil {
			return ErrPreparationConfig
		}
		return nil
	}
	// A plan proof only reads files. Hold both locks and verify identity
	// quiescence at both ends. Check live authority and each file's own
	// custody throughout the inventory, including during reconciliation.
	provePlan := func(ctx context.Context, running bool) error {
		if boundary(ctx) != nil {
			return ErrSessionAuthority
		}
		if err := targets.provePhase(ctx, plan, artifactInput, j.authority, running); err != nil {
			return err
		}
		return boundary(ctx)
	}
	running := start != nil || images != nil
	result := ""
	var publishErr error
	// Preserve the first failed predicate. Neither the proof nor the outer
	// fence can turn a failed observation into permission to repeat a write.
	var proofErr error
	failed := func(code PrejoinProofFailure, err error) bool {
		if err != nil && proofErr == nil && (activate || (start != nil || join != nil) && images == nil) {
			proofErr = code
		}
		return err != nil
	}
	work := func(identityLock *os.File, markerPresent bool, release func() error) error {
		identity.markerReleased = activate && !markerPresent
		// Both fences stay held. Artifact publication starts no child; the
		// fixed runtime adapter must borrow both descriptors for daemon-reload.
		// Activation reconciliation has no new intent to authorize. Its
		// journal callback proves these same inputs after producer quiescence
		// and before observing any effect or committing a lost receipt.
		checkEntry := !(activate && reconcile)
		if checkEntry && (failed("proof_source", proveSource(ctx)) || failed("proof_host", proveHost(ctx))) {
			return ErrMutationUnknown
		}
		if images != nil {
			if checkEntry && (failed("proof_archives", provePlan(ctx, running)) ||
				failed("proof_join_binding", images.material.Verify(ctx, p.configuration.wire.Expected, install.Binding, j.authority))) {
				return ErrMutationUnknown
			}
		} else if start != nil {
			if failed("proof_archives", provePlan(ctx, running)) ||
				failed("proof_join_binding", start.material.Verify(ctx, p.configuration.wire.Expected, install.Binding, j.authority)) ||
				failed("proof_start_config", start.actions.Configured(ctx)) ||
				!reconcile && (provePlan(ctx, false) != nil || start.actions.CheckFresh(ctx) != nil) {
				return ErrMutationUnknown
			}
		} else if join != nil {
			if failed("proof_archives", provePlan(ctx, running)) ||
				failed("proof_join_binding", join.material.Verify(ctx, p.configuration.wire.Expected, install.Binding, j.authority)) ||
				failed("proof_installation", join.actions.Installed(ctx)) || !reconcile && join.actions.CheckFresh(ctx) != nil {
				return ErrMutationUnknown
			}
		} else if runtime != nil {
			if provePlan(ctx, running) != nil || !reconcile && runtime.CheckFresh(ctx) != nil {
				return ErrMutationUnknown
			}
		} else if !reconcile && !continuing && (targets.fresh(ctx, plan, artifactInput, boundary) != nil || proveHost(ctx) != nil) {
			return ErrMutationUnknown
		}
		prove := func(ctx context.Context, hostLock *os.File, afterStart bool) (string, error) {
			if failed("proof_source", proveSource(ctx)) {
				return "", ErrMutationUnknown
			}
			// Only the original acknowledged start can refresh systemd. The
			// subsequent host, runtime and membership observations stay strict.
			if afterStart {
				if err := start.actions.AfterStart(ctx, hostLock, identityLock); err != nil {
					return "", errors.Join(ErrMutationUnknown, err)
				}
			}
			if failed("proof_host", proveHost(ctx)) || failed("proof_archives", provePlan(ctx, running)) ||
				failed("proof_inputs", p.Verify(ctx, p.configuration.wire.Expected, j.authority)) {
				return "", ErrMutationUnknown
			}
			if runtime != nil && runtime.Prove(ctx) != nil {
				return "", ErrMutationUnknown
			}
			if images != nil {
				if hostLock == nil || failed("proof_join_binding", images.material.Verify(ctx, p.configuration.wire.Expected, install.Binding, j.authority)) {
					return "", ErrMutationUnknown
				}
				observation, err := images.actions.Observe(ctx, hostLock, identityLock, slices.Clone(imageTargets))
				if failed("proof_image_observation", err) || failed("proof_source", proveSource(ctx)) ||
					failed("proof_join_binding", images.material.Verify(ctx, p.configuration.wire.Expected, install.Binding, j.authority)) {
					return "", ErrMutationUnknown
				}
				result, err := observation.result(p.configuration.wire.Expected, startInput, startResult, imageInput, imageTargets)
				if activate {
					if err != nil || result != imageResult {
						failed("proof_image_identity", ErrMutationUnknown)
						return "", ErrMutationUnknown
					}
					observed = observation.After
					return input, nil
				}
				return result, err
			}
			if start != nil {
				if failed("proof_join_binding", start.material.Verify(ctx, p.configuration.wire.Expected, install.Binding, j.authority)) ||
					failed("proof_start_config", start.actions.Configured(ctx)) {
					return "", ErrMutationUnknown
				}
				observation, err := start.actions.Prove(ctx)
				if failed("proof_start_observation", err) ||
					failed("proof_source", proveSource(ctx)) ||
					failed("proof_start_config", start.actions.Configured(ctx)) {
					return "", ErrMutationUnknown
				}
				digest, err := observation.result(p.configuration.wire.Expected, input)
				failed("proof_start_identity", err)
				return digest, err
			}
			if join != nil && (failed("proof_join_binding", join.material.Verify(ctx, p.configuration.wire.Expected, install.Binding, j.authority)) ||
				failed("proof_installation", join.actions.Installed(ctx)) ||
				failed("proof_join_files", join.actions.Prove(ctx))) {
				return "", ErrMutationUnknown
			}
			return input, nil
		}
		if activate {
			// An applied record and an absent marker make this a read-only
			// proof under both locks. An intent can still commit a journal write.
			applied := reconcile && j.state.Steps[step].State == "applied"
			activateIdentity := func(ctx context.Context, hostLock *os.File) (string, error) {
				if _, err := prove(ctx, hostLock, false); err != nil {
					return "", err
				}
				// Only the original apply callback can install the service. Recovery
				// observes the exact effect before releasing the identity fence.
				if !reconcile {
					if err := manager.Ensure(ctx, hostLock, identityLock); failed("proof_manager_install", err) {
						return "", errors.Join(ErrMutationUnknown, err)
					}
				}
				if err := manager.Verify(ctx); failed("proof_manager_verify", err) {
					return "", errors.Join(ErrMutationUnknown, err)
				}
				if release == nil || release() != nil {
					failed("proof_activation_release", ErrMutationUnknown)
					return "", ErrMutationUnknown
				}
				if reconcile {
					// The identity fence required the marker absent on entry
					// and rechecked it without unlinking anything.
					return input, nil
				}
				identity.markerReleased = true
				return prove(ctx, hostLock, false)
			}
			if reconcile {
				result, err = j.reconcileLocked(ctx, step, input, func(ctx context.Context) (string, error) { return activateIdentity(ctx, j.lock) }, "applied")
			} else {
				result, err = j.applyLocked(ctx, step, input, activateIdentity)
			}
			if failed("proof_journal", err) {
				return err
			}
			if !applied {
				final, err := prove(ctx, j.lock, false)
				if err != nil || final != result {
					failed("proof_final_result", ErrMutationUnknown)
					return ErrMutationUnknown
				}
			}
			if err := manager.Verify(ctx); failed("proof_manager_verify", err) {
				return errors.Join(ErrMutationUnknown, err)
			}
			if receipt != nil {
				completedReceipt = PrejoinPreparationReceipt{Version: 1, ExpectedSHA256: preparationReceiptDigest(p.configuration.wire.Expected), Source: install.Binding, Node: observed.Node, MemberID: observed.Membership.LocalID, RuntimeManifestSHA256: manifestDigest}
				completedReceipt.ImageTargetsSHA256, err = containerdImportTargetDigest(imageTargets)
				if failed("proof_receipt", err) {
					return ErrMutationUnknown
				}
				for _, member := range observed.Membership.Members {
					if member.ID == completedReceipt.MemberID {
						completedReceipt.MemberName = member.Name
					}
				}
				for i, name := range []string{"stage_source", "prepare_runtime_identity", "prepare_identity_root", "install_identity", "prepare_host", "stage_images", "install_k3s", "configure_k3s", "start_k3s", "verify_images", "activate_identity"} {
					record := j.state.Steps[name]
					if record.State != "applied" {
						failed("proof_journal", ErrMutationUnknown)
						return ErrMutationUnknown
					}
					completedReceipt.Steps[i] = PreparationStepReceipt{name, record.InputSHA256, record.ResultSHA256}
				}
				if failed("proof_receipt", completedReceipt.Validate(p.configuration.wire.Expected, install.Binding)) {
					return ErrMutationUnknown
				}
			}
			return nil
		}
		var err error
		// The last file may already have been published before the receipt was
		// lost. Only full independent reconciliation can settle that outcome.
		manifestRoot, manifestPath := targets.destination(prejoinArtifactFile{path: prejoinImageManifest})
		if reconcile || continuing && !artifactPathAbsent(manifestRoot, manifestPath) {
			result, err = j.reconcileLocked(ctx, step, input, func(ctx context.Context) (string, error) { return prove(ctx, j.lock, false) }, "applied")
		} else {
			var prefix archiveContinuation
			mutate := func(ctx context.Context, hostLock *os.File) (string, error) {
				if proveSource(ctx) != nil || proveHost(ctx) != nil {
					return "", ErrMutationUnknown
				}
				if images != nil {
					return prove(ctx, hostLock, false)
				}
				if start != nil {
					if provePlan(ctx, false) != nil || start.material.Verify(ctx, p.configuration.wire.Expected, install.Binding, j.authority) != nil || start.actions.Configured(ctx) != nil || start.actions.CheckFresh(ctx) != nil || start.actions.Start(ctx, hostLock, identityLock) != nil {
						return "", ErrMutationUnknown
					}
				} else if join != nil {
					if provePlan(ctx, running) != nil || join.material.Verify(ctx, p.configuration.wire.Expected, install.Binding, j.authority) != nil || join.actions.Installed(ctx) != nil || join.actions.CheckFresh(ctx) != nil || join.actions.Configure(ctx, hostLock, identityLock) != nil {
						return "", ErrMutationUnknown
					}
				} else if runtime != nil {
					if provePlan(ctx, running) != nil || runtime.CheckFresh(ctx) != nil || runtime.Install(ctx, hostLock, identityLock) != nil {
						return "", ErrMutationUnknown
					}
				} else {
					if continuing {
						publishErr = targets.publishSuffix(ctx, plan, artifactInput, j.authority, boundary, verifySourceContents, prefix)
					} else {
						publishErr = targets.publishWithSource(ctx, plan, artifactInput, j.authority, boundary, verifySourceContents)
					}
					if publishErr != nil {
						return "", ErrMutationUnknown
					}
				}
				return prove(ctx, hostLock, start != nil)
			}
			if continuing {
				verify := func(ctx context.Context) error {
					if proveSource(ctx) != nil || proveHost(ctx) != nil {
						return ErrMutationUnknown
					}
					n, e := targets.archivePrefix(ctx, plan, input, boundary)
					if e != nil || (prefix.skip >= 0 && (n.skip != prefix.skip || !sameReservation(n.reserved, prefix.reserved))) {
						// The number of matched names is not the failing file's index.
						var failure *ArtifactPublicationFailure
						if errors.As(e, &failure) {
							publishErr = failure
						} else {
							publishErr = &ArtifactPublicationFailure{ordinal: min(n.skip+1, len(plan.files)), check: "archive_prefix"}
						}
						return ErrMutationUnknown
					}
					prefix = n
					return nil
				}
				prefix.skip = -1
				result, err = j.continuePrejoinFilesLocked(ctx, step, input, artifactPrefixDigest(input), verify, mutate)
			} else {
				result, err = j.applyLocked(ctx, step, input, mutate)
			}
		}
		if failed("proof_journal", err) {
			return err
		}
		// A fresh mutation returns its post-action proof under the host and
		// identity locks. applyLocked has persisted that exact result. Keep
		// the authority fence, without repeating the entire proof after fsync.
		if !reconcile && !continuing {
			if failed("proof_final_result", j.authority(ctx)) {
				return ErrMutationUnknown
			}
			return nil
		}
		final, err := prove(ctx, j.lock, false)
		if err != nil || final != result {
			failed("proof_final_result", ErrMutationUnknown)
			return ErrMutationUnknown
		}
		return nil
	}
	if activate {
		err = install.WithPrejoinActivationFencedCommitted(material, reconcile, work)
	} else {
		err = install.WithPrejoinFencedCommitted(material, func(lock *os.File) error { return work(lock, true, nil) })
	}
	if err != nil {
		// Keep the journal's uncertain outcome and the independent observation.
		if errors.Is(err, engineidentity.ErrPrejoinActivationFenced) {
			failed("proof_activation_fenced", err)
		}
		failed("proof_identity_fence", err)
		return "", errors.Join(ErrMutationUnknown, publishErr, proofErr)
	}
	if receipt != nil {
		*receipt = completedReceipt
	}
	return result, nil
}
