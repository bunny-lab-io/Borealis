package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"borealis/api-backend/internal/engineidentity"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// This reservation is written only by the guarded controller approval transition,
// after phase-specific prerequisites and explicit confirmation. A qualification
// report (including all currently supported checks passing) cannot create it.
// The API executor consumes this reservation only after controller proof-scope
// cleanup; the claim consumer cannot approve or manufacture any phase proof.
type clusterSSHPreparationAuthorization struct {
	Version             int                                     `json:"version"`
	OperationID         string                                  `json:"operation_id"`
	Attempt             int64                                   `json:"attempt"`
	ControllerHolder    string                                  `json:"controller_holder"`
	InspectionSHA256    string                                  `json:"inspection_sha256"`
	QualificationSHA256 string                                  `json:"qualification_sha256"`
	SourceSHA256        string                                  `json:"source_sha256"`
	ConfirmationSHA256  string                                  `json:"confirmation_sha256"`
	Targets             []clusterSSHPreparationAuthorizedTarget `json:"targets"`
}

type clusterSSHPreparationAuthorizedTarget struct {
	TargetID                string `json:"target_id"`
	QualificationGeneration int64  `json:"qualification_generation"`
	CredentialSHA256        string `json:"credential_sha256"`
}

type clusterSSHPreparationWork struct {
	Claims         []clusterSSHNetworkTargetClaim
	Baseline       clusterbootstrap.Expected
	Payload        string
	Proof          clusterSSHParentProof
	Source         clusterSSHQueueSource
	Authorization  clusterSSHPreparationAuthorization
	IdentitySource engineidentity.Binding
}

func (proposal clusterSSHPreparationWork) cloneProposal() (clusterSSHPreparationWork, []byte, error) {
	var work clusterSSHPreparationWork
	wire, err := json.Marshal(proposal)
	if err != nil || len(proposal.Claims) != 0 || json.Unmarshal(wire, &work) != nil {
		return clusterSSHPreparationWork{}, nil, clusterbootstrap.ErrPreparationConfig
	}
	// Source is a value-only SQL observation. Its private database identity
	// and normalized configuration intentionally never enter the wire format.
	work.Source = proposal.Source
	return work, wire, nil
}

func (clusterSSHPreparationWork) String() string   { return "SSH preparation work [redacted]" }
func (clusterSSHPreparationWork) GoString() string { return "SSH preparation work [redacted]" }

func clusterSSHPreparationDigest(value any) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", errClusterConflict
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func parseClusterSSHPreparationAuthorization(payload string, proof clusterSSHParentProof, source clusterSSHQueueSource) (clusterSSHPreparationAuthorization, *clusterSSHQualificationReport, error) {
	fail := func() (clusterSSHPreparationAuthorization, *clusterSSHQualificationReport, error) {
		return clusterSSHPreparationAuthorization{}, nil, errClusterConflict
	}
	var raw, qualificationRaw, completed, recovery, preparationRecovery, confirmationRaw, readinessRaw json.RawMessage
	if len(payload) == 0 || len(payload) > 256<<10 || clusterBootstrapObject([]byte(payload), map[string]any{
		"ssh_preparation_authorization": &raw, "ssh_qualification": &qualificationRaw,
		"ssh_preparation_confirmation": &confirmationRaw, "ssh_preparation_readiness": &readinessRaw,
		"ssh_preparation": &completed, "ssh_identity_recovery": &recovery,
		"ssh_preparation_recovery": &preparationRecovery,
	}) != nil || len(raw) == 0 || len(raw) > 8<<10 || len(completed) != 0 || len(recovery) != 0 || len(preparationRecovery) != 0 {
		return fail()
	}
	return parseClusterSSHPreparationAuthorizationContent(raw, qualificationRaw, confirmationRaw, readinessRaw, proof, source)
}

// Content validation is shared with read-only prepared-v2 observation. Callers
// retain their separate phase gates: preparation claims reject any completion;
// a prepared observer must first validate the complete version2 receipt.
func parseClusterSSHPreparationAuthorizationContent(raw, qualificationRaw, confirmationRaw, readinessRaw json.RawMessage,
	proof clusterSSHParentProof, source clusterSSHQueueSource) (clusterSSHPreparationAuthorization, *clusterSSHQualificationReport, error) {
	fail := func() (clusterSSHPreparationAuthorization, *clusterSSHQualificationReport, error) {
		return clusterSSHPreparationAuthorization{}, nil, errClusterConflict
	}
	var authorization clusterSSHPreparationAuthorization
	if json.Unmarshal(raw, &authorization) != nil {
		return fail()
	}
	canonical, err := json.Marshal(authorization)
	qualification, qualificationErr := parseClusterSSHQualificationReport(string(qualificationRaw), proof.Cohort.Attempt)
	inspectionDigest, inspectionErr := clusterSSHPreparationDigest(proof)
	qualificationDigest, digestErr := clusterSSHPreparationDigest(qualification)
	sourceDigest, sourceErr := source.approvalDigest(authorization.Version)
	if err != nil || !sameClusterSSHStoredJSON(raw, canonical, 0) || qualificationErr != nil || !completedClusterSSHQualification(qualification) ||
		inspectionErr != nil || digestErr != nil || sourceErr != nil || (authorization.Version != 1 && authorization.Version != 2) ||
		authorization.OperationID != proof.Cohort.OperationID || authorization.Attempt != proof.Cohort.Attempt ||
		authorization.ControllerHolder != proof.Cohort.ControllerHolder || authorization.InspectionSHA256 != inspectionDigest ||
		authorization.QualificationSHA256 != qualificationDigest || authorization.SourceSHA256 != sourceDigest ||
		!clusterSSHPreparationResultDigestRE.MatchString(authorization.ConfirmationSHA256) || authorization.ConfirmationSHA256 == strings.Repeat("0", 64) ||
		len(authorization.Targets) < 1 || len(authorization.Targets) > 2 || len(authorization.Targets) != len(proof.Cohort.Targets) {
		return fail()
	}
	for i, target := range proof.Cohort.Targets {
		reserved := authorization.Targets[i]
		if reserved.TargetID != target.Binding.TargetID || reserved.QualificationGeneration <= target.Generation ||
			reserved.QualificationGeneration == 1<<63-1 || !clusterSSHPreparationResultDigestRE.MatchString(reserved.CredentialSHA256) ||
			reserved.CredentialSHA256 == strings.Repeat("0", 64) {
			return fail()
		}
	}
	confirmation, err := parseClusterSSHPreparationConfirmation(confirmationRaw, authorization, proof.Source)
	var receipt clusterSSHPreparationReadinessReceipt
	if json.Unmarshal(readinessRaw, &receipt) != nil || (qualification.Version == 2) != (receipt.Version == 5) || qualification.Version == 2 && !checkedPairReadiness(readinessRaw, authorization, qualification) {
		return fail()
	}
	if err != nil || confirmation.ConfirmedAt < qualification.ObservedAt || parseClusterSSHPreparationReadiness(readinessRaw, authorization) != nil {
		return fail()
	}
	return authorization, qualification, nil
}

// claimClusterSSHPreparation consumes an already reserved controller phase.
// It never moves qualification into preparation or reclaims uncertain remote
// work. The entire cohort acquires fresh claims together, under original
// controller ownership, before any credential decryption or SSH is possible.
func (c *clusterController) claimClusterSSHPreparation(ctx context.Context, operation clusterControllerOperation, holder string) (clusterSSHPreparationWork, error) {
	if c == nil {
		return clusterSSHPreparationWork{}, errClusterConflict
	}
	return c.store.claimClusterSSHPreparation(ctx, operation, c.holder, holder)
}

// API executors consume only the durable reservation from the original live
// controller. This grants no controller lease, approval or uncertain-work replay.
func (s *postgresOperatorStore) claimClusterSSHPreparation(ctx context.Context, operation clusterControllerOperation, controller, holder string) (clusterSSHPreparationWork, error) {
	return s.claimSSHPreparation(ctx, operation, controller, holder, false)
}

// Only the API runtime whose source acquisition enforces the allocation fence
// may advertise that the initial claim is limited to read-only inventory.
func (s *postgresOperatorStore) claimFencedSSHPreparation(ctx context.Context, operation clusterControllerOperation, controller, holder string) (clusterSSHPreparationWork, error) {
	return s.claimSSHPreparation(ctx, operation, controller, holder, true)
}

func (s *postgresOperatorStore) claimSSHPreparation(ctx context.Context, operation clusterControllerOperation, controller, holder string, fenced bool) (clusterSSHPreparationWork, error) {
	fail := func() (clusterSSHPreparationWork, error) { return clusterSSHPreparationWork{}, errClusterConflict }
	if s == nil || s.db == nil || ctx.Err() != nil || !clusterUUIDRE.MatchString(holder) ||
		!clusterUUIDRE.MatchString(operation.ID) || operation.Kind != "ssh_onboarding" || operation.State != "running" ||
		operation.CurrentStep != clusterSSHPreparationOperationStep || operation.Attempt < 1 || controller == "" || len(controller) > 1024 {
		return fail()
	}
	var work clusterSSHPreparationWork
	if s.db.QueryRowContext(ctx, `SELECT o.payload_json,c.baseline_release,c.baseline_sha
 FROM engine.cluster_operations o,engine.cluster_state c,engine.cluster_application_leases l
 WHERE o.id=$1 AND o.kind='ssh_onboarding' AND o.state='running' AND o.current_step=$2 AND o.attempt=$3 AND COALESCE(o.error_text,'')=''
 AND octet_length(o.payload_json)<=262144 AND c.id=1 AND c.active_operation_id=o.id
 AND l.name=$4 AND l.holder=$5 AND l.expires_at>extract(epoch FROM clock_timestamp())`, operation.ID,
		clusterSSHPreparationOperationStep, operation.Attempt, clusterControllerLeaseName, controller).
		Scan(&work.Payload, &work.Baseline.Release, &work.Baseline.SourceSHA) != nil {
		return fail()
	}
	work.Baseline = clusterBaselineExpected(work.Baseline.Release, work.Baseline.SourceSHA)
	if work.Baseline.Validate() != nil {
		return fail()
	}
	anchor := clusterSSHTargetLease{OperationID: operation.ID, OperationAttempt: operation.Attempt, ControllerHolder: controller,
		OperationKind: "ssh_onboarding", OperationStep: clusterSSHPreparationOperationStep, Step: "stage_source", Holder: holder}
	var err error
	var version string
	work.Proof, version, err = parseClusterSSHPreparationInspection([]byte(work.Payload), anchor, work.Baseline)
	if err != nil {
		return fail()
	}
	work.Source, err = readClusterSSHQueueSource(ctx, s.db)
	if err != nil {
		return fail()
	}
	source := work.Source
	if source.ActiveOperationID != operation.ID || source.ClusterID != work.Proof.Source.ClusterID ||
		source.ActiveSize != work.Proof.Source.ActiveSize || source.DesiredSize != work.Proof.Source.DesiredSize ||
		source.Status != work.Proof.Source.Status || source.HMRState != work.Proof.Source.HMRState ||
		source.ControlVIP != work.Proof.Source.ControlPlaneVIP || source.EdgeVIP != work.Proof.Source.EdgeVIP ||
		source.Release != work.Baseline.Release || source.SHA != work.Baseline.SourceSHA {
		return fail()
	}
	source.ActiveOperationID = ""
	count, err := source.validate()
	var configured string
	var origin string
	if err != nil || count != len(work.Proof.Cohort.Targets) ||
		clusterBootstrapObject([]byte(source.ConfigJSON), map[string]any{"k3s_version": &configured, "initial_origin": &origin}) != nil || configured != version {
		return fail()
	}
	var qualification *clusterSSHQualificationReport
	work.Authorization, qualification, err = parseClusterSSHPreparationAuthorization(work.Payload, work.Proof, work.Source)
	if err != nil {
		return fail()
	}
	var confirmationRaw, requestRaw json.RawMessage
	var receipt map[string]any
	if clusterBootstrapObject([]byte(work.Payload), map[string]any{"ssh_preparation_confirmation": &confirmationRaw, "ssh_preparation_request": &requestRaw, snapshotReceiptKey: &receipt}) != nil {
		return fail()
	}
	confirmation, err := parseClusterSSHPreparationConfirmation(confirmationRaw, work.Authorization, work.Proof.Source)
	if err != nil {
		return fail()
	}
	// Only the two-member expansion uses a protected recovery point.
	// The v2 approval binds the source configuration including initial_origin.
	// Use its storage projection to identify the request, never as a grant.
	managed := receipt != nil || origin != "" && len(work.Authorization.Targets) == 2
	var initial struct {
		Origin  expansionFence
		Storage firstDatabase
	}
	if managed && (!fenced || len(work.Authorization.Targets) != 2 || work.Authorization.Version != 2 ||
		!sameClusterSSHStoredJSON(requestRaw, confirmationRaw, 0) || len(origin) > 16384 || json.Unmarshal([]byte(origin), &initial) != nil ||
		initial.Origin.Installation != work.Source.ClusterID || !pairRecoverySource(initial.Storage, initial.Origin, confirmation.IdentitySource.SourceID, receipt)) {
		return fail()
	}
	if pairRecoveryOffset(work.Payload) > 0 {
		if _, err := pairExecutionDeadline(work.Payload, confirmation, clusterSSHPreparationWorkerBudget(true, len(work.Authorization.Targets)), time.Now()); err != nil {
			return fail()
		}
	}
	if clusterbootstrap.IsPairExecutor() {
		if !manualPair(work.Payload) || clusterbootstrap.CheckPairExecutorPlan(operation.ID, confirmation.PlanSHA256) != nil {
			return fail()
		}
		if _, err := pairSourceBoot(work.Payload, work.Proof.Source, true); err != nil {
			return fail()
		}
	}
	work.IdentitySource = confirmation.IdentitySource
	targets := slices.Clone(work.Proof.Cohort.Targets)
	slices.SortFunc(targets, func(a, b clusterSSHInspectedTarget) int {
		return strings.Compare(a.Binding.TargetID, b.Binding.TargetID)
	})
	reports, keys, generations := map[string]string{}, map[string]string{}, map[string]int64{}
	sealed := make(map[string]sealedClusterSSHCredentials, len(targets))
	for i, target := range work.Proof.Cohort.Targets {
		raw, err := json.Marshal(target.Report)
		if err != nil {
			return fail()
		}
		reports[target.Binding.TargetID] = string(raw)
		keys[target.Binding.TargetID] = base64.StdEncoding.EncodeToString(target.Key.PublicKey)
		generations[target.Binding.TargetID] = work.Authorization.Targets[i].QualificationGeneration
		credential := sealedClusterSSHCredentials{binding: target.Binding}
		if s.db.QueryRowContext(ctx, `SELECT aegis_generation,ciphertext FROM engine.cluster_onboarding_credentials
 WHERE target_id=$1 AND octet_length(aegis_generation) BETWEEN 1 AND 16384 AND octet_length(ciphertext) BETWEEN 1 AND 262144`, target.Binding.TargetID).
			Scan(&credential.generation, &credential.ciphertext) != nil || !strings.HasPrefix(credential.ciphertext, aegisEnvelopePrefix) {
			return fail()
		}
		// Hash only after the read returns its connection. Public reservation
		// stores no ciphertext; final UPDATE compares the exact observed bytes.
		digest, err := clusterSSHPreparationDigest([]string{credential.generation, credential.ciphertext})
		if err != nil || !pairCredentialMatches(work.Payload, work.Authorization, i, digest) {
			return fail()
		}
		sealed[target.Binding.TargetID] = credential
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fail()
	}
	defer tx.Rollback()
	if lockClusterSSHQualification(ctx, tx, operation.ID, targets) != nil ||
		checkClusterSSHQualificationSource(ctx, tx, clusterSSHQualificationWork{Proof: work.Proof, Source: work.Source}) != nil {
		return fail()
	}
	var present int
	if tx.QueryRowContext(ctx, `SELECT 1 FROM engine.cluster_operations o,engine.cluster_state c
 WHERE o.id=$1 AND o.kind='ssh_onboarding' AND o.state='running' AND o.current_step=$2 AND o.attempt=$3 AND o.payload_json=$4 AND COALESCE(o.error_text,'')=''
 AND c.id=1 AND c.active_operation_id=o.id
 AND (SELECT count(*) FROM engine.cluster_onboarding_targets WHERE operation_id=o.id)=$5`, operation.ID,
		clusterSSHPreparationOperationStep, operation.Attempt, work.Payload, len(targets)).Scan(&present) != nil {
		return fail()
	}
	// A protected reservation cannot fall back to an ordinary preparation
	// claim if its receipt disappears. This verifies custody only. Live
	// backing and current execution authority remain controller checks.
	if managed {
		backup, err := readPairBackup(ctx, tx, work.Source.ClusterID, operation.ID, operation.Attempt)
		if err != nil || !backup.matches(receipt, initial.Origin, initial.Storage, confirmation, work.Authorization.ControllerHolder) {
			return fail()
		}
	}
	offset := pairRecoveryOffset(work.Payload)
	if a, ok := automaticPair(work.Payload); ok && (time.Now().Unix() < a.After || time.Now().Unix() >= a.After+int64(pairReadinessWindow/time.Second)) {
		return fail()
	}
	step := "qualification_complete"
	if offset > 0 {
		if !fenced || qualification.Version != 2 {
			return fail()
		}
		step = "pair_reconcile"
	}
	claims := make(map[string]clusterSSHNetworkTargetClaim, len(targets))
	for _, target := range targets {
		claim := clusterSSHNetworkTargetClaim{Lease: anchor, Sealed: sealed[target.Binding.TargetID]}
		claim.Lease.TargetID = target.Binding.TargetID
		if tx.QueryRowContext(ctx, `WITH moment AS MATERIALIZED(SELECT extract(epoch FROM clock_timestamp()) AS now)
 UPDATE engine.cluster_onboarding_targets t SET state='running',current_step='stage_source',lease_holder=$2,
 lease_generation=t.lease_generation+1,lease_expires_at=floor(moment.now)+$3,updated_at=floor(moment.now)
 FROM moment,engine.cluster_onboarding_credentials p,engine.aegis_cipher_state a
 WHERE t.id=$1 AND t.operation_id=$4 AND t.cluster_id=$5 AND t.operation_attempt=$6
 AND t.management_ip=$7 AND t.ssh_port=$8 AND t.host_key_algorithm=$9 AND t.host_key_fingerprint=$10 AND t.host_key_base64=$11 AND t.ordinal=$12
 AND t.inspected_attempt=$6 AND t.inspected_generation=$13 AND t.inspected_at=$14 AND t.inspection_json=$15
 AND ($20 OR t.inspected_at>moment.now-$16) AND t.inspected_at<=moment.now AND t.credential_state='available'
 AND t.state='queued' AND t.current_step=$21 AND t.lease_holder='' AND t.lease_expires_at=0 AND t.lease_generation=$17
 AND p.target_id=t.id AND p.expires_at>moment.now AND a.id=1 AND p.aegis_generation=a.verification_token
 AND p.aegis_generation=$18 AND p.ciphertext=$19
 RETURNING t.lease_generation`, target.Binding.TargetID, holder, clusterSSHTargetLeaseSeconds,
			operation.ID, target.Binding.ClusterID, operation.Attempt, target.Binding.Address, target.Binding.Port, target.Key.Algorithm,
			target.Key.Fingerprint, keys[target.Binding.TargetID], target.Ordinal, target.Generation, target.InspectedAt,
			reports[target.Binding.TargetID], clusterSSHInspectionLifetimeSeconds, generations[target.Binding.TargetID]+offset, claim.Sealed.generation, claim.Sealed.ciphertext, offset > 0, step).
			Scan(&claim.Lease.Generation) != nil {
			return fail()
		}
		claims[target.Binding.TargetID] = claim
	}
	if fenced {
		if err := insertSSHPreparationFenceEvent(ctx, tx, operation.ID, operation.Attempt, holder, sshPreparationReadOnlyClaim, sshPreparationFenceDigest(work.Payload)); err != nil {
			return fail()
		}
	}
	// Re-evaluate every clock-sensitive predicate after all locks and updates.
	// A lost acknowledgement deliberately cannot obtain another generation;
	// prior executors must be reconciled before a future retry path is enabled.
	if tx.QueryRowContext(ctx, `WITH moment AS MATERIALIZED(SELECT extract(epoch FROM clock_timestamp()) AS now)
 SELECT 1 FROM moment,engine.cluster_application_leases l,engine.aegis_cipher_state a
 WHERE l.name=$1 AND l.holder=$2 AND l.expires_at>moment.now AND a.id=1
 AND ($9 OR $3::bigint>moment.now-$4) AND $3::bigint<=moment.now
 AND ($9 OR $7::bigint>moment.now-$4) AND $7::bigint<=moment.now
 AND NOT EXISTS(SELECT 1 FROM engine.cluster_onboarding_targets t
 LEFT JOIN engine.cluster_onboarding_credentials p ON p.target_id=t.id
 WHERE t.operation_id=$5 AND (t.state='running' AND t.current_step='stage_source' AND t.lease_holder=$6
 AND t.lease_expires_at>moment.now AND ($9 OR t.inspected_at>moment.now-$8) AND t.inspected_at<=moment.now
 AND p.aegis_generation=a.verification_token AND p.expires_at>moment.now) IS NOT TRUE)`, clusterControllerLeaseName,
		controller, qualification.ObservedAt, clusterSSHFreshEvidenceSeconds, operation.ID, holder, confirmation.ConfirmedAt, clusterSSHInspectionLifetimeSeconds, offset > 0).Scan(&present) != nil {
		return fail()
	}
	if tx.Commit() != nil {
		return fail()
	}
	for _, target := range work.Proof.Cohort.Targets {
		work.Claims = append(work.Claims, claims[target.Binding.TargetID])
	}
	return work, nil
}
