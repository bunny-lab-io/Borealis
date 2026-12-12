package clusterbootstrap

import (
	"borealis/api-backend/internal/engineidentity"
	"context"
	"os"
)

// A prepared manager is a host service. Only a fresh activation may install it.
type PreparedNodeManagerActions struct {
	Ensure func(context.Context, *os.File, *os.File) error
	Verify func(context.Context) error
}

// ActivatePrejoinIdentity installs the pinned manager and removes the startup marker after all
// ten preparation stages and current original-source, private configuration,
// identity, Node/member and complete image proof. Both exclusions cover durable
// intent, marker release, outer completion and final proof. It starts no
// consumer, clears no drain/taint and grants no controller admission authority.
func (p *PreparationInputs) ActivatePrejoinIdentity(ctx context.Context, j *MutationJournal, install engineidentity.Installation, identity *engineidentity.Material,
	artifacts *PreparationArtifacts, postgresReference string, proveHost func(context.Context) error, material *K3sJoinMaterial, actions PreparedImageVerificationActions, manager PreparedNodeManagerActions) (string, error) {
	if os.Geteuid() != 0 || install.UID != PreparationRuntimeID || install.GID != PreparationRuntimeID {
		return "", ErrMutationJournal
	}
	return p.prejoinArtifactPhaseTransactionWithReceipt(ctx, j, install, identity, artifacts, postgresReference, proveHost, "/opt", "/", false, nil, nil, nil,
		&prejoinImageVerificationPhase{material, actions, K3sPins()}, &manager, nil)
}

// ReconcilePrejoinIdentityActivation requires a retained exact activation
// record and a distinct executor that independently proves all prior producers
// stopped. It never removes a retained/restored marker or repeats activation.
// Missing marker alone never proves successful activation.
func (p *PreparationInputs) ReconcilePrejoinIdentityActivation(ctx context.Context, j *MutationJournal, install engineidentity.Installation, identity *engineidentity.Material,
	artifacts *PreparationArtifacts, postgresReference string, proveHost func(context.Context) error, material *K3sJoinMaterial, actions PreparedImageVerificationActions, manager PreparedNodeManagerActions) (string, error) {
	if os.Geteuid() != 0 || install.UID != PreparationRuntimeID || install.GID != PreparationRuntimeID {
		return "", ErrMutationJournal
	}
	return p.prejoinArtifactPhaseTransactionWithReceipt(ctx, j, install, identity, artifacts, postgresReference, proveHost, "/opt", "/", true, nil, nil, nil,
		&prejoinImageVerificationPhase{material, actions, K3sPins()}, &manager, nil)
}

// ReconcilePrejoinPreparation returns evidence only after exact activation
// reconciliation and identity-lock cleanup. It never retries marker removal.
func (p *PreparationInputs) ReconcilePrejoinPreparation(ctx context.Context, j *MutationJournal, install engineidentity.Installation, identity *engineidentity.Material,
	artifacts *PreparationArtifacts, postgresReference string, proveHost func(context.Context) error, material *K3sJoinMaterial, actions PreparedImageVerificationActions, manager PreparedNodeManagerActions) (PrejoinPreparationReceipt, error) {
	var receipt PrejoinPreparationReceipt
	if os.Geteuid() != 0 || install.UID != PreparationRuntimeID || install.GID != PreparationRuntimeID {
		return receipt, ErrMutationJournal
	}
	_, err := p.prejoinArtifactPhaseTransactionWithReceipt(ctx, j, install, identity, artifacts, postgresReference, proveHost, "/opt", "/", true, nil, nil, nil, &prejoinImageVerificationPhase{material, actions, K3sPins()}, &manager, &receipt)
	if err != nil {
		return PrejoinPreparationReceipt{}, err
	}
	return receipt, nil
}
