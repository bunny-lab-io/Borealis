package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	clusterJSONMaxBytes      int64 = 64 << 10
	clusterInviteMaxBytes          = 16 << 10
	clusterReasonMaxLength         = 256
	clusterReleaseMaxLength        = 32
	clusterNodeNameMaxLength       = 63
	clusterHostnameMaxLength       = 253
	clusterInviteTTL               = 15 * time.Minute
	clusterReleaseCacheTTL         = 15 * time.Minute
)

var (
	clusterUUIDRE                 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	clusterReleaseRE              = regexp.MustCompile(`^[0-9]{4}\.[0-9]{1,2}\.[0-9]+(?:\.[0-9]+)?$`)
	clusterQualificationReleaseRE = regexp.MustCompile(`^[0-9]{4}\.[0-9]{1,2}\.[0-9]+(?:\.[0-9]+)?-rc\.[1-9][0-9]*$`)
	clusterSnapshotReleaseRE      = regexp.MustCompile(`^dev-[0-9a-f]{64}$`)
	clusterDevelopmentReleaseRE   = regexp.MustCompile(`^dev-[0-9a-f]{12}$`)
	clusterRepoRE                 = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	clusterK3sRE                  = regexp.MustCompile(`^v([0-9]+)\.([0-9]+)\.([0-9]+)\+k3s([0-9]+)$`)
	clusterUbuntuRE               = regexp.MustCompile(`^Ubuntu[[:space:]]+([0-9]+)\.([0-9]+)(?:\.[0-9]+)?(?:[[:space:]].*)?$`)

	errClusterConflict         = errors.New("cluster operation conflict")
	errClusterNotFound         = errors.New("cluster resource not found")
	errClusterUnavailable      = errors.New("cluster control unavailable")
	errClusterHMREntryDisabled = fmt.Errorf("%w: new clustered HMR entry is disabled; restore existing isolation to pinned production", errClusterConflict)
)

type clusterMutation struct {
	Kind          string
	TargetNodeID  string
	TargetRelease string
	TargetSHA     string
	Payload       map[string]any
}

type clusterStore interface {
	clusterSnapshot(ctx context.Context) (map[string]any, error)
	clusterEvents(ctx context.Context, afterID int64) ([]map[string]any, error)
	createClusterOperation(ctx context.Context, actor string, mutation clusterMutation) (map[string]any, error)
	createClusterInvitation(ctx context.Context, actor string, invitation map[string]any) error
	consumeClusterInvitation(ctx context.Context, admission map[string]any) (map[string]any, error)
	clusterAdmissionStatus(ctx context.Context, admissionID string, claims map[string]any) (map[string]any, error)
	approveClusterAdmission(ctx context.Context, actor string, admissionID string) (map[string]any, error)
	cancelClusterAdmission(ctx context.Context, actor string, admissionID string) (map[string]any, error)
	retryClusterOperation(ctx context.Context, actor string, operationID string, off ...string) (map[string]any, error)
	cancelClusterOperation(ctx context.Context, actor string, operationID string) (map[string]any, error)
}

type clusterReleaseManifest struct {
	SchemaVersion              int      `json:"schema_version"`
	ClusterCompatible          bool     `json:"cluster_compatible"`
	AllowedReleaseChannels     []string `json:"allowed_release_channels"`
	MinimumRollingVersion      string   `json:"minimum_rolling_version"`
	MaximumVersionSkewReleases int      `json:"maximum_version_skew_releases"`
	DatabaseMigration          string   `json:"database_migration"`
	RequiredK3sBaseline        string   `json:"required_k3s_baseline"`
	RequiredK3sConformance     string   `json:"required_k3s_probe_conformance"`
}

type clusterGitHubRelease struct {
	TagName         string `json:"tag_name"`
	Name            string `json:"name"`
	Draft           bool   `json:"draft"`
	Prerelease      bool   `json:"prerelease"`
	Immutable       bool   `json:"immutable"`
	PublishedAt     string `json:"published_at"`
	TargetCommitish string `json:"target_commitish"`
}

type clusterReleaseCache struct {
	mu        sync.Mutex
	key       string
	expiresAt time.Time
	items     []map[string]any
}

var serverClusterReleaseCache clusterReleaseCache

type clusterGitHubTokenContextKey struct{}

func clusterRemovalNodeIDs(targetNodeID string, payload map[string]any) []string {
	ids := []string{strings.ToLower(strings.TrimSpace(targetNodeID))}
	if paired := strings.ToLower(cleanText(payload["paired_node_id"])); paired != "" {
		ids = append(ids, paired)
	}
	return ids
}

func registerServerClusterRoutes(mux *http.ServeMux, auth *authService) {
	registerClusterSSHPreflightRoutes(mux, auth)
	registerClusterSSHOnboardingRoutes(mux, auth)
	mux.HandleFunc("GET /api/server/cluster", clusterSnapshotHandler(auth))
	mux.HandleFunc("GET /api/server/cluster/banner", clusterBannerHandler(auth))
	mux.HandleFunc("GET /api/server/cluster/events", clusterEventsHandler(auth))
	mux.HandleFunc("GET /api/server/cluster/releases", clusterReleasesHandler(auth))
	mux.HandleFunc("POST /api/server/cluster/enable", clusterEnableHandler(auth))
	mux.HandleFunc("POST /api/server/cluster/invitations", clusterInvitationHandler(auth))
	mux.HandleFunc("POST /api/server/cluster/admissions/{id}/approve", clusterAdmissionApproveHandler(auth))
	mux.HandleFunc("POST /api/server/cluster/admissions/{id}/cancel", clusterAdmissionCancelHandler(auth))
	mux.HandleFunc("POST /api/server/cluster/membership/scale", clusterScaleHandler(auth))
	mux.HandleFunc("POST /api/server/cluster/nodes/{id}/maintenance", clusterNodeMaintenanceHandler(auth))
	mux.HandleFunc("POST /api/server/cluster/nodes/{id}/remove", clusterNodeRemoveHandler(auth))
	mux.HandleFunc("POST /api/server/cluster/postgres/switchover", clusterPostgresOperationHandler(auth, "postgres_switchover"))
	mux.HandleFunc("POST /api/server/cluster/postgres/emergency-failover", clusterPostgresOperationHandler(auth, "postgres_emergency_failover"))
	mux.HandleFunc("POST /api/server/cluster/hmr/start", clusterHMRStartHandler(auth))
	mux.HandleFunc("POST /api/server/cluster/hmr/exit", clusterHMRExitHandler(auth))
	mux.HandleFunc("POST /api/server/cluster/updates", clusterUpdateHandler(auth))
	mux.HandleFunc("POST /api/server/cluster/operations/{id}/retry", clusterOperationRetryHandler(auth))
	mux.HandleFunc("POST /api/server/cluster/operations/{id}/cancel", clusterOperationCancelHandler(auth))
	mux.HandleFunc("POST /api/bootstrap/cluster/join", clusterJoinHandler(auth))
	mux.HandleFunc("GET /api/bootstrap/cluster/join/{id}/events", clusterJoinEventsHandler(auth))
}

func clusterBannerHandler(auth *authService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, err := auth.currentProfile(r.Context(), r); err != nil {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		store, ok := auth.store.(clusterStore)
		if !ok {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "cluster_control_unavailable"})
			return
		}
		ctx, cancel := requestTimeout(r.Context(), auth)
		defer cancel()
		snapshot, err := store.clusterSnapshot(ctx)
		if err != nil {
			writeClusterError(w, err)
			return
		}
		hmr := mapStringAny(snapshot["hmr"])
		activeOperation := clusterBannerActiveOperation(snapshot["operations"])
		writeJSON(w, http.StatusOK, map[string]any{"enabled": snapshot["enabled"], "status": snapshot["status"], "hmr_state": hmr["state"], "hmr_node_name": clusterBannerNodeName(snapshot["nodes"], cleanText(hmr["node_id"])), "release_channel": snapshot["release_channel"], "baseline_release": snapshot["baseline_release"], "last_stable_release": snapshot["last_stable_release"], "qualification_schema_finalize_pending": snapshot["qualification_schema_finalize_pending"], "active_operation": activeOperation})
	}
}

func clusterBannerNodeName(value any, nodeID string) any {
	if nodeID == "" {
		return nil
	}
	for _, raw := range anySlice(value) {
		node, _ := raw.(map[string]any)
		if cleanText(node["id"]) == nodeID {
			return nilIfEmpty(firstText(cleanText(node["node_name"]), cleanText(node["hostname"])))
		}
	}
	return nil
}

func clusterBannerActiveOperation(value any) any {
	for _, raw := range anySlice(value) {
		operation, _ := raw.(map[string]any)
		if textInSet(cleanText(operation["state"]), "queued", "running", "waiting") {
			return map[string]any{"kind": operation["kind"], "state": operation["state"], "current_step": operation["current_step"]}
		}
	}
	return nil
}

func clusterSnapshotHandler(auth *authService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, failure := requireAdmin(r.Context(), auth, r); failure != nil {
			failure.write(w)
			return
		}
		store, ok := auth.store.(clusterStore)
		if !ok {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "cluster_control_unavailable"})
			return
		}
		ctx, cancel := requestTimeout(r.Context(), auth)
		defer cancel()
		payload, err := store.clusterSnapshot(ctx)
		if err != nil {
			writeClusterError(w, err)
			return
		}
		payload["probe_conformance"] = clusterProbeConformancePayload()
		payload["k3s_version"], _ = clusterConfiguredK3sVersion(payload)
		payload["cluster_profile_eligible"] = enterpriseClusterSourceEligible()
		payload["development_catalog_enabled"] = clusterCandidateDirectory() != ""
		writeJSON(w, http.StatusOK, payload)
	}
}

func clusterEventsHandler(auth *authService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, failure := requireAdmin(r.Context(), auth, r); failure != nil {
			failure.write(w)
			return
		}
		afterID := int64(0)
		if raw := strings.TrimSpace(r.URL.Query().Get("after_id")); raw != "" {
			parsed, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || parsed < 0 {
				writePublicValidationErrors(w, []publicValidationError{{Field: "query.after_id", Message: "must be a non-negative integer"}})
				return
			}
			afterID = parsed
		}
		store, ok := auth.store.(clusterStore)
		if !ok {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "cluster_control_unavailable"})
			return
		}
		ctx, cancel := requestTimeout(r.Context(), auth)
		defer cancel()
		events, err := store.clusterEvents(ctx, afterID)
		if err != nil {
			writeClusterError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"events": events})
	}
}

func clusterReleasesHandler(auth *authService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, failure := requireAdmin(r.Context(), auth, r); failure != nil {
			failure.write(w)
			return
		}
		ctx, cancel := requestTimeout(r.Context(), auth)
		defer cancel()
		query, parseErr := url.ParseQuery(r.URL.RawQuery)
		if parseErr != nil || len(query) > 0 && (len(query) != 1 || len(query["channel"]) != 1 || query.Get("channel") != "development") {
			writePublicValidationErrors(w, []publicValidationError{{Field: "channel", Message: "must be development when provided"}})
			return
		}
		store, ok := auth.store.(clusterStore)
		if !ok {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "cluster_control_unavailable"})
			return
		}
		snapshot, err := store.clusterSnapshot(ctx)
		if err != nil {
			writeClusterError(w, err)
			return
		}
		current, currentSHA, k3sVersion, err := clusterReleaseState(snapshot)
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "release_catalog_unavailable", "message": err.Error()})
			return
		}
		if query.Get("channel") == "development" {
			source, err := privateUpdateSource(ctx, auth, snapshot)
			if err != nil {
				writeClusterError(w, err)
				return
			}
			items, err := localSnapshotReleases(currentSHA, k3sVersion, source.Floor)
			if err != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "development_catalog_unavailable"})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"current_release": current, "current_channel": clusterReleaseChannel(current), "releases": items})
			return
		}
		ctx = clusterContextWithGitHubToken(ctx, auth.store, auth.aegis)
		items, err := fetchClusterReleaseCatalog(ctx, current, currentSHA, k3sVersion)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "release_catalog_unavailable", "message": err.Error()})
			return
		}
		for _, item := range items {
			if coerceClusterBool(item["selectable"]) && !supportedSnapshotExit(snapshot, item) {
				item["selectable"] = false
				item["reason"] = "published release is outside the development snapshot's rolling version range"
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"current_release": current, "current_channel": clusterReleaseChannel(current), "releases": items})
	}
}

// Guest memory is observed by Engine.sh in whole MiB. Round the decimal
// 46.86 GB floor up to the same unit before comparing on every host.
const enterpriseClusterMinMiB = 44690

func enterpriseClusterHost(cpu, memoryMiB uint64) bool {
	return cpu >= 16 && memoryMiB >= enterpriseClusterMinMiB
}

func enterpriseClusterSourceEligible() bool {
	cpu, cpuErr := strconv.ParseUint(os.Getenv("BOREALIS_DEPLOYMENT_HOST_VCPU"), 10, 32)
	memory, memErr := strconv.ParseUint(os.Getenv("BOREALIS_DEPLOYMENT_HOST_MEMORY_MIB"), 10, 64)
	return cpuErr == nil && memErr == nil && os.Getenv("BOREALIS_DEPLOYMENT_PROFILE") == "Enterprise Clustered" &&
		os.Getenv("BOREALIS_DEPLOYMENT_PROFILE_RANK") == "2" && enterpriseClusterHost(cpu, memory)
}

func clusterEnableHandler(auth *authService) http.HandlerFunc {
	return clusterMutationHandler(auth, "cluster_enable", func(body map[string]any) (clusterMutation, []publicValidationError) {
		allowed := map[string]bool{"cluster_vip": true}
		errs := rejectUnknownClusterFields(body, allowed)
		if !enterpriseClusterSourceEligible() {
			errs = append(errs, publicValidationError{Field: "deployment_profile", Message: "Cluster conversion requires Enterprise Clustered with at least 16 vCPUs and 46.86 GB guest-visible RAM per Engine."})
		}
		clusterVIP := cleanText(body["cluster_vip"])
		nodeName, managementIP, architecture, identityErrs := clusterLocalNodeIdentity()
		errs = append(errs, validateClusterIP("cluster_vip", clusterVIP)...)
		errs = append(errs, identityErrs...)
		if clusterVIP != "" && clusterVIP == managementIP {
			errs = append(errs, publicValidationError{Field: "cluster_vip", Message: "must differ from current node management IPv4"})
		}
		if !clusterProbeConformancePassed() {
			errs = append(errs, publicValidationError{Field: "probe_conformance", Message: "stable K3s probe conformance has not passed"})
		}
		k3sVersion := strings.TrimSpace(os.Getenv("BOREALIS_K3S_VERSION"))
		if !clusterK3sRE.MatchString(k3sVersion) {
			errs = append(errs, publicValidationError{Field: "k3s_version", Message: "cluster enable requires stable K3s version"})
		}
		baselineRelease := strings.TrimSpace(os.Getenv("BOREALIS_ENGINE_RELEASE_VERSION"))
		baselineSHA := strings.ToLower(strings.TrimSpace(os.Getenv("BOREALIS_ENGINE_SOURCE_SHA")))
		if !validClusterBaselineRelease(baselineRelease, baselineSHA) {
			errs = append(errs, publicValidationError{Field: "release", Message: "cluster enable requires a stable release or clean development baseline pinned to a commit SHA"})
		}
		return clusterMutation{Kind: "cluster_enable", Payload: map[string]any{
			"cluster_vip":                     clusterVIP,
			requireConversionRecoveryArtifact: true,
			// Legacy storage keys remain synchronized while existing cluster_state
			// rows migrate to one operator-facing Cluster Virtual IP contract.
			"control_plane_vip": clusterVIP,
			"edge_vip":          clusterVIP,
			"node_name":         nodeName,
			"management_ip":     managementIP,
			"architecture":      architecture,
			"baseline_release":  baselineRelease,
			"baseline_sha":      baselineSHA,
			"release_channel":   clusterReleaseChannel(baselineRelease),
			"k3s_version":       k3sVersion,
		}}, errs
	})
}

func clusterScaleHandler(auth *authService) http.HandlerFunc {
	return clusterMutationHandler(auth, "membership_scale", func(body map[string]any) (clusterMutation, []publicValidationError) {
		errs := rejectUnknownClusterFields(body, map[string]bool{"desired_size": true, "reason": true})
		desired := int(coerceInt64(body["desired_size"]))
		if desired != 3 {
			errs = append(errs, publicValidationError{Field: "desired_size", Message: "must equal 3; odd membership changes beyond three nodes are future roadmap work"})
		}
		reason := cleanText(body["reason"])
		errs = append(errs, validateClusterReason(reason)...)
		return clusterMutation{Kind: "membership_scale", Payload: map[string]any{"desired_size": desired, "reason": reason}}, errs
	})
}

func clusterNodeMaintenanceHandler(auth *authService) http.HandlerFunc {
	return clusterNodeMutationHandler(auth, "node_maintenance", func(body map[string]any) (map[string]any, []publicValidationError) {
		errs := rejectUnknownClusterFields(body, map[string]bool{"action": true, "reason": true})
		action := strings.ToLower(cleanText(body["action"]))
		if action != "enter" && action != "exit" {
			errs = append(errs, publicValidationError{Field: "action", Message: "must be enter or exit"})
		}
		reason := cleanText(body["reason"])
		errs = append(errs, validateClusterReason(reason)...)
		return map[string]any{"action": action, "reason": reason}, errs
	})
}

func clusterNodeRemoveHandler(auth *authService) http.HandlerFunc {
	return clusterNodeMutationHandler(auth, "node_remove", func(body map[string]any) (map[string]any, []publicValidationError) {
		errs := rejectUnknownClusterFields(body, map[string]bool{"emergency": true, "confirmation": true, "fencing_confirmation": true, "paired_node_id": true, "reason": true})
		emergency, _ := body["emergency"].(bool)
		confirmation := cleanText(body["confirmation"])
		pairedNodeID := strings.ToLower(cleanText(body["paired_node_id"]))
		fencingConfirmation := cleanText(body["fencing_confirmation"])
		required := "REMOVE NODE PAIR"
		if emergency {
			required = "EMERGENCY REMOVE NODE"
			if pairedNodeID != "" {
				errs = append(errs, publicValidationError{Field: "paired_node_id", Message: "must be empty for emergency removal"})
			}
			if fencingConfirmation != "TARGET IS POWERED OFF" {
				errs = append(errs, publicValidationError{Field: "fencing_confirmation", Message: "must equal TARGET IS POWERED OFF"})
			}
		} else {
			errs = append(errs, validateClusterUUID("paired_node_id", pairedNodeID)...)
			if fencingConfirmation != "" {
				errs = append(errs, publicValidationError{Field: "fencing_confirmation", Message: "must be empty for safe paired removal"})
			}
		}
		if confirmation != required {
			errs = append(errs, publicValidationError{Field: "confirmation", Message: "must equal " + required})
		}
		reason := cleanText(body["reason"])
		errs = append(errs, validateClusterReason(reason)...)
		return map[string]any{"emergency": emergency, "fencing_confirmation": fencingConfirmation, "paired_node_id": nilIfEmpty(pairedNodeID), "reason": reason}, errs
	})
}

func clusterPostgresOperationHandler(auth *authService, kind string) http.HandlerFunc {
	return clusterMutationHandler(auth, kind, func(body map[string]any) (clusterMutation, []publicValidationError) {
		errs := rejectUnknownClusterFields(body, map[string]bool{"target_node_id": true, "confirmation": true, "reason": true})
		target := strings.ToLower(cleanText(body["target_node_id"]))
		errs = append(errs, validateClusterUUID("target_node_id", target)...)
		if kind == "postgres_emergency_failover" && cleanText(body["confirmation"]) != "EMERGENCY FAILOVER" {
			errs = append(errs, publicValidationError{Field: "confirmation", Message: "must equal EMERGENCY FAILOVER"})
		}
		reason := cleanText(body["reason"])
		errs = append(errs, validateClusterReason(reason)...)
		return clusterMutation{Kind: kind, TargetNodeID: target, Payload: map[string]any{"reason": reason}}, errs
	})
}

func clusterHMRStartHandler(auth *authService) http.HandlerFunc {
	return clusterMutationHandler(auth, "hmr_start", func(body map[string]any) (clusterMutation, []publicValidationError) {
		errs := rejectUnknownClusterFields(body, map[string]bool{"node_id": true, "confirmation": true})
		nodeID := strings.ToLower(cleanText(body["node_id"]))
		errs = append(errs, validateClusterUUID("node_id", nodeID)...)
		if cleanText(body["confirmation"]) != "ENABLE HMR" {
			errs = append(errs, publicValidationError{Field: "confirmation", Message: "must equal ENABLE HMR"})
		}
		return clusterMutation{Kind: "hmr_start", TargetNodeID: nodeID, Payload: map[string]any{}}, errs
	})
}

func clusterHMRExitHandler(auth *authService) http.HandlerFunc {
	return clusterMutationHandler(auth, "hmr_exit", func(body map[string]any) (clusterMutation, []publicValidationError) {
		errs := rejectUnknownClusterFields(body, map[string]bool{"confirmation": true})
		if cleanText(body["confirmation"]) != "EXIT HMR" {
			errs = append(errs, publicValidationError{Field: "confirmation", Message: "must equal EXIT HMR"})
		}
		return clusterMutation{Kind: "hmr_exit", Payload: map[string]any{}}, errs
	})
}

func clusterUpdateHandler(auth *authService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		identity, failure := requireAdmin(r.Context(), auth, r)
		if failure != nil {
			failure.write(w)
			return
		}
		body, err := readJSONMapWithLimit(r, clusterJSONMaxBytes)
		if err != nil {
			invalidJSONOrValidation(w, err)
			return
		}
		errs := rejectUnknownClusterFields(body, map[string]bool{"update_type": true, "scope": true, "node_ids": true, "release_tag": true, "k3s_version": true, "confirmation": true, "maintenance_outage_acknowledgement": true})
		updateType := strings.ToLower(firstText(cleanText(body["update_type"]), "engine"))
		if updateType != "engine" && updateType != "k3s" {
			errs = append(errs, publicValidationError{Field: "update_type", Message: "must be engine or k3s"})
		}
		scope := strings.ToLower(cleanText(body["scope"]))
		if scope != "node" && scope != "all" {
			errs = append(errs, publicValidationError{Field: "scope", Message: "must be node or all"})
		}
		releaseTag := cleanText(body["release_tag"])
		k3sVersion := cleanText(body["k3s_version"])
		if updateType == "engine" {
			errs = append(errs, validateClusterRelease(releaseTag)...)
			if k3sVersion != "" {
				errs = append(errs, publicValidationError{Field: "k3s_version", Message: "must be empty for Engine updates"})
			}
		} else {
			if releaseTag != "" {
				errs = append(errs, publicValidationError{Field: "release_tag", Message: "must be empty for K3s updates"})
			}
			if !clusterK3sRE.MatchString(k3sVersion) || len(k3sVersion) > clusterReleaseMaxLength {
				errs = append(errs, publicValidationError{Field: "k3s_version", Message: "must be stable vX.Y.Z+k3sN form no longer than 32 characters"})
			}
		}
		nodeIDs, nodeErrs := clusterStringList(body["node_ids"], "node_ids", 3, validateClusterUUID)
		errs = append(errs, nodeErrs...)
		if scope == "node" && len(nodeIDs) != 1 {
			errs = append(errs, publicValidationError{Field: "node_ids", Message: "node scope requires exactly one node"})
		}
		if scope == "all" && len(nodeIDs) != 0 {
			errs = append(errs, publicValidationError{Field: "node_ids", Message: "all scope must not provide node_ids"})
		}
		releaseChannel := clusterReleaseChannel(releaseTag)
		requiredConfirmation := "UPDATE CLUSTER"
		if updateType == "engine" && clusterSnapshotReleaseRE.MatchString(releaseTag) {
			requiredConfirmation = "DEPLOY DEVELOPMENT"
			if scope != "all" || len(nodeIDs) != 0 {
				errs = append(errs, publicValidationError{Field: "scope", Message: "development snapshots must target the whole cluster"})
			}
		}
		if updateType == "engine" && releaseChannel == "qualification" {
			requiredConfirmation = "DEPLOY QUALIFICATION"
			if scope != "all" || len(nodeIDs) != 0 {
				errs = append(errs, publicValidationError{Field: "scope", Message: "qualification releases must target the whole cluster through ordered all scope"})
			}
		}
		if updateType == "k3s" {
			requiredConfirmation = "UPDATE K3S"
			if scope != "all" || len(nodeIDs) != 0 {
				errs = append(errs, publicValidationError{Field: "scope", Message: "K3s updates must target all servers through ordered all scope"})
			}
		}
		if cleanText(body["confirmation"]) != requiredConfirmation {
			errs = append(errs, publicValidationError{Field: "confirmation", Message: "must equal " + requiredConfirmation})
		}
		if len(errs) > 0 {
			writePublicValidationErrors(w, errs)
			return
		}
		store, ok := auth.store.(clusterStore)
		if !ok {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "cluster_control_unavailable"})
			return
		}
		ctx, cancel := requestTimeout(r.Context(), auth)
		defer cancel()
		snapshot, snapshotErr := store.clusterSnapshot(ctx)
		if snapshotErr != nil {
			writeClusterError(w, snapshotErr)
			return
		}
		currentChannel := firstText(cleanText(snapshot["release_channel"]), clusterReleaseChannel(cleanText(snapshot["baseline_release"])))
		if updateType == "engine" && currentChannel == "qualification" && releaseChannel == "stable" && scope != "all" {
			writePublicValidationErrors(w, []publicValidationError{{Field: "scope", Message: "stable promotion from qualification must target whole cluster"}})
			return
		}
		outageAcknowledgement := cleanText(body["maintenance_outage_acknowledgement"])
		if coerceInt64(snapshot["active_size"]) == 1 && outageAcknowledgement != "ACCEPT OUTAGE" {
			writePublicValidationErrors(w, []publicValidationError{{Field: "maintenance_outage_acknowledgement", Message: "must equal ACCEPT OUTAGE for one-node clusters"}})
			return
		}
		if outageAcknowledgement != "" && outageAcknowledgement != "ACCEPT OUTAGE" {
			writePublicValidationErrors(w, []publicValidationError{{Field: "maintenance_outage_acknowledgement", Message: "must equal ACCEPT OUTAGE when supplied"}})
			return
		}
		if updateType == "k3s" {
			sourceVersion, sourceErr := clusterConfiguredK3sVersion(snapshot)
			if sourceErr != nil {
				writeJSON(w, http.StatusConflict, map[string]any{"error": "k3s_source_not_qualified", "message": sourceErr.Error()})
				return
			}
			if !clusterProbeConformancePassed() {
				writeJSON(w, http.StatusConflict, map[string]any{"error": "k3s_source_not_qualified", "message": "Current stable K3s source has not passed Borealis probe conformance."})
				return
			}
			if err := validateK3sUpgradePath(sourceVersion, k3sVersion); err != nil {
				writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "k3s_version_not_selectable", "message": err.Error()})
				return
			}
			upgradeImage := strings.TrimSpace(os.Getenv("BOREALIS_K3S_UPGRADE_IMAGE"))
			if !borealisOperatorImmutableImageRefPattern.MatchString(upgradeImage) {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "k3s_upgrade_image_unavailable", "message": "BOREALIS_K3S_UPGRADE_IMAGE must pin rancher/k3s-upgrade by sha256 digest."})
				return
			}
			payload := map[string]any{"scope": "all", "update_type": "k3s", "source_k3s_version": sourceVersion, "upgrade_image": upgradeImage, "maintenance_outage_acknowledgement": outageAcknowledgement}
			result, err := store.createClusterOperation(ctx, identity.Username, clusterMutation{Kind: "k3s_update", TargetRelease: k3sVersion, Payload: payload})
			if err != nil {
				writeClusterError(w, err)
				return
			}
			writeJSON(w, http.StatusAccepted, result)
			return
		}
		current, currentSHA, k3sVersion, stateErr := clusterReleaseState(snapshot)
		if stateErr != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "release_not_selectable", "message": stateErr.Error()})
			return
		}
		var release map[string]any
		var source privatePredecessor
		if clusterSnapshotReleaseRE.MatchString(releaseTag) {
			source, err = privateUpdateSource(ctx, auth, snapshot)
			if err != nil {
				writeClusterError(w, err)
				return
			}
			ctx = context.WithValue(ctx, privatePredecessor{}, source)
			release, err = localSnapshotRelease(releaseTag, currentSHA, k3sVersion, source.Floor)
		} else {
			ctx = clusterContextWithGitHubToken(ctx, auth.store, auth.aegis)
			release, err = resolveClusterRelease(ctx, releaseTag, current, currentSHA, k3sVersion)
		}
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "release_not_selectable", "message": err.Error()})
			return
		}
		if releaseChannel != "development" && !supportedSnapshotExit(snapshot, release) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "release_not_selectable", "message": "published release is outside the development snapshot's rolling version range"})
			return
		}
		if cleanText(release["channel"]) != releaseChannel {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "release_channel_mismatch", "message": "release tag and GitHub publication channel do not match"})
			return
		}
		payload := map[string]any{"scope": scope, "node_ids": nodeIDs, "release_title": release["title"], "source_release": current, "source_sha": currentSHA, "source_channel": clusterReleaseChannel(current), "release_channel": releaseChannel, "compatibility": release["compatibility"], "source_k3s_version": k3sVersion, "release_immutable": true, "maintenance_outage_acknowledgement": outageAcknowledgement}
		if releaseChannel == "development" {
			payload["release_origin"] = "engine_snapshot"
			payload["development_version_floor"] = source.Floor
			payload["validation_status"] = "pending"
		}
		targetNodeID := ""
		if scope == "node" {
			targetNodeID = nodeIDs[0]
		}
		result, err := store.createClusterOperation(ctx, identity.Username, clusterMutation{Kind: "engine_update", TargetNodeID: targetNodeID, TargetRelease: releaseTag, TargetSHA: cleanText(release["commit_sha"]), Payload: payload})
		if err != nil {
			writeClusterError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, result)
	}
}

func validateK3sUpgradePath(source, target string) error {
	parse := func(value string) ([4]int, error) {
		matches := clusterK3sRE.FindStringSubmatch(strings.TrimSpace(value))
		if len(matches) != 5 {
			return [4]int{}, errors.New("source and target must be stable K3s releases")
		}
		var parts [4]int
		for index := range parts {
			parsed, err := strconv.Atoi(matches[index+1])
			if err != nil {
				return [4]int{}, errors.New("K3s release component is invalid")
			}
			parts[index] = parsed
		}
		return parts, nil
	}
	sourceParts, err := parse(source)
	if err != nil {
		return err
	}
	targetParts, err := parse(target)
	if err != nil {
		return err
	}
	if targetParts[0] != sourceParts[0] || targetParts[1] < sourceParts[1] || targetParts[1] > sourceParts[1]+1 {
		return errors.New("K3s update must stay on current minor or advance exactly one minor")
	}
	if targetParts[1] == sourceParts[1] {
		if targetParts[2] < sourceParts[2] || (targetParts[2] == sourceParts[2] && targetParts[3] <= sourceParts[3]) {
			return errors.New("K3s downgrade or same-version update is not allowed")
		}
	}
	return nil
}

func clusterMutationHandler(auth *authService, kind string, parse func(map[string]any) (clusterMutation, []publicValidationError)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		identity, failure := requireAdmin(r.Context(), auth, r)
		if failure != nil {
			failure.write(w)
			return
		}
		body, err := readJSONMapWithLimit(r, clusterJSONMaxBytes)
		if err != nil {
			invalidJSONOrValidation(w, err)
			return
		}
		mutation, errs := parse(body)
		mutation.Kind = kind
		if len(errs) > 0 {
			writePublicValidationErrors(w, errs)
			return
		}
		if kind == "hmr_start" {
			writeClusterError(w, errClusterHMREntryDisabled)
			return
		}
		store, ok := auth.store.(clusterStore)
		if !ok {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "cluster_control_unavailable"})
			return
		}
		if kind == "cluster_enable" {
			checkCtx, finish := context.WithTimeout(r.Context(), clusterGitHubCredentialTimeout)
			err := verifyClusterConversionCredential(checkCtx, auth, mutation)
			finish()
			if err != nil {
				writeClusterGitHubCredentialError(w, err)
				return
			}
		}
		ctx, cancel := requestTimeout(r.Context(), auth)
		defer cancel()
		result, err := store.createClusterOperation(ctx, identity.Username, mutation)
		if err != nil {
			writeClusterError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, result)
	}
}

func clusterNodeMutationHandler(auth *authService, kind string, parse func(map[string]any) (map[string]any, []publicValidationError)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		identity, failure := requireAdmin(r.Context(), auth, r)
		if failure != nil {
			failure.write(w)
			return
		}
		nodeID := strings.ToLower(cleanText(r.PathValue("id")))
		if errs := validateClusterUUID("id", nodeID); len(errs) > 0 {
			writePublicValidationErrors(w, errs)
			return
		}
		body, err := readJSONMapWithLimit(r, clusterJSONMaxBytes)
		if err != nil {
			invalidJSONOrValidation(w, err)
			return
		}
		payload, errs := parse(body)
		if kind == "node_remove" && cleanText(payload["paired_node_id"]) == nodeID {
			errs = append(errs, publicValidationError{Field: "paired_node_id", Message: "must identify a different active node"})
		}
		if len(errs) > 0 {
			writePublicValidationErrors(w, errs)
			return
		}
		store, ok := auth.store.(clusterStore)
		if !ok {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "cluster_control_unavailable"})
			return
		}
		ctx, cancel := requestTimeout(r.Context(), auth)
		defer cancel()
		result, err := store.createClusterOperation(ctx, identity.Username, clusterMutation{Kind: kind, TargetNodeID: nodeID, Payload: payload})
		if err != nil {
			writeClusterError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, result)
	}
}

func clusterInvitationHandler(auth *authService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		identity, failure := requireAdmin(r.Context(), auth, r)
		if failure != nil {
			failure.write(w)
			return
		}
		body, err := readJSONMapWithLimit(r, clusterJSONMaxBytes)
		if err != nil {
			invalidJSONOrValidation(w, err)
			return
		}
		errs := rejectUnknownClusterFields(body, map[string]bool{"node_name": true})
		nodeName := strings.ToLower(cleanText(body["node_name"]))
		errs = append(errs, validateClusterNodeName("node_name", nodeName)...)
		if len(errs) > 0 {
			writePublicValidationErrors(w, errs)
			return
		}
		store, ok := auth.store.(clusterStore)
		if !ok {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "cluster_control_unavailable"})
			return
		}
		ctx, cancel := requestTimeout(r.Context(), auth)
		defer cancel()
		snapshot, err := store.clusterSnapshot(ctx)
		if err != nil {
			writeClusterError(w, err)
			return
		}
		if !coerceClusterBool(snapshot["enabled"]) {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "cluster_not_enabled"})
			return
		}
		if _, err := currentReleaseAdmissionBatchSize(coerceInt64(snapshot["active_size"]), coerceInt64(snapshot["desired_size"]), cleanText(snapshot["status"])); err != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "membership_not_qualified", "message": "Current release creates invitations only for one-to-three expansion or one-for-one degraded-quorum replacement."})
			return
		}
		invitationID := newClusterUUID()
		token := newClusterSecret(32)
		expiresAt := time.Now().UTC().Add(clusterInviteTTL)
		claims := map[string]any{"type": "cluster-invite", "invitation_id": invitationID, "cluster_id": cleanText(snapshot["cluster_id"]), "node_name": nodeName, "endpoint": strings.TrimSpace(os.Getenv("BOREALIS_PUBLIC_BASE_URL")), "token": token, "expires_at": expiresAt.Unix()}
		bundle, err := auth.verifier.signPayload(claims)
		if err != nil || len(bundle) > clusterInviteMaxBytes {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "invitation_sign_failed"})
			return
		}
		invitation := map[string]any{"id": invitationID, "cluster_id": claims["cluster_id"], "node_name": nodeName, "token_hash": clusterTokenHash(token), "expires_at": expiresAt.Unix()}
		if err := store.createClusterInvitation(ctx, identity.Username, invitation); err != nil {
			writeClusterError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"id": invitationID, "node_name": nodeName, "expires_at": expiresAt.Format(time.RFC3339), "invite_bundle": bundle})
	}
}

func clusterJoinHandler(auth *authService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := readJSONMapWithLimit(r, clusterJSONMaxBytes)
		if err != nil {
			invalidJSONOrValidation(w, err)
			return
		}
		errs := rejectUnknownClusterFields(body, map[string]bool{"invite_bundle": true, "node_name": true, "hostname": true, "management_ip": true, "architecture": true, "os_version": true})
		bundle := cleanText(body["invite_bundle"])
		if bundle == "" || len(bundle) > clusterInviteMaxBytes {
			errs = append(errs, publicValidationError{Field: "invite_bundle", Message: "must be a non-empty authenticated bundle no larger than 16 KiB"})
		}
		nodeName := strings.ToLower(cleanText(body["node_name"]))
		hostname := cleanText(body["hostname"])
		managementIP := cleanText(body["management_ip"])
		architecture := strings.ToLower(cleanText(body["architecture"]))
		osVersion := cleanText(body["os_version"])
		errs = append(errs, validateClusterNodeName("node_name", nodeName)...)
		if err := validateHostInput("hostname", hostname); err != nil || len(hostname) > clusterHostnameMaxLength {
			errs = append(errs, publicValidationError{Field: "hostname", Message: "must be a valid hostname no longer than 253 characters"})
		}
		errs = append(errs, validateClusterIP("management_ip", managementIP)...)
		if architecture != "amd64" {
			errs = append(errs, publicValidationError{Field: "architecture", Message: "must be amd64"})
		}
		if !clusterSupportedUbuntu(osVersion) {
			errs = append(errs, publicValidationError{Field: "os_version", Message: "must identify Ubuntu 24.04 or newer"})
		}
		if len(errs) > 0 {
			writePublicValidationErrors(w, errs)
			return
		}
		claims, err := auth.verifier.signedPayload(bundle, clusterAcceptedJoinTTL)
		if err != nil || cleanText(claims["type"]) != "cluster-invite" {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid_invite_bundle"})
			return
		}
		if expected := cleanText(claims["node_name"]); expected != "" && !strings.EqualFold(expected, nodeName) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "invite_node_mismatch"})
			return
		}
		store, ok := auth.store.(clusterStore)
		if !ok {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "cluster_control_unavailable"})
			return
		}
		admission := map[string]any{"id": newClusterUUID(), "invitation_id": cleanText(claims["invitation_id"]), "cluster_id": cleanText(claims["cluster_id"]), "token_hash": clusterTokenHash(cleanText(claims["token"])), "node_name": nodeName, "hostname": hostname, "management_ip": managementIP, "architecture": architecture, "os_version": osVersion}
		ctx, cancel := requestTimeout(r.Context(), auth)
		defer cancel()
		result, err := store.consumeClusterInvitation(ctx, admission)
		if err != nil {
			writeClusterError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, result)
	}
}

func clusterAdmissionApproveHandler(auth *authService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		identity, failure := requireAdmin(r.Context(), auth, r)
		if failure != nil {
			failure.write(w)
			return
		}
		admissionID := strings.ToLower(cleanText(r.PathValue("id")))
		if errs := validateClusterUUID("id", admissionID); len(errs) > 0 {
			writePublicValidationErrors(w, errs)
			return
		}
		body, err := readJSONMapWithLimit(r, clusterJSONMaxBytes)
		if err != nil {
			invalidJSONOrValidation(w, err)
			return
		}
		errs := rejectUnknownClusterFields(body, map[string]bool{"confirmation": true})
		if cleanText(body["confirmation"]) != "APPROVE NODE" {
			errs = append(errs, publicValidationError{Field: "confirmation", Message: "must equal APPROVE NODE"})
		}
		if len(errs) > 0 {
			writePublicValidationErrors(w, errs)
			return
		}
		store, ok := auth.store.(clusterStore)
		if !ok {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "cluster_control_unavailable"})
			return
		}
		ctx, cancel := requestTimeout(r.Context(), auth)
		defer cancel()
		result, err := store.approveClusterAdmission(ctx, identity.Username, admissionID)
		if err != nil {
			writeClusterError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, result)
	}
}

func clusterJoinEventsHandler(auth *authService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		admissionID := strings.ToLower(cleanText(r.PathValue("id")))
		if errs := validateClusterUUID("id", admissionID); len(errs) > 0 {
			writePublicValidationErrors(w, errs)
			return
		}
		bundle := strings.TrimSpace(r.Header.Get("X-Borealis-Cluster-Invite"))
		if bundle == "" || len(bundle) > clusterInviteMaxBytes {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid_invite_bundle"})
			return
		}
		claims, err := auth.verifier.signedPayload(bundle, clusterAcceptedJoinTTL)
		if err != nil || cleanText(claims["type"]) != "cluster-invite" {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid_invite_bundle"})
			return
		}
		store, ok := auth.store.(clusterStore)
		if !ok {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "cluster_control_unavailable"})
			return
		}
		ctx, cancel := requestTimeout(r.Context(), auth)
		defer cancel()
		result, err := store.clusterAdmissionStatus(ctx, admissionID, claims)
		if err != nil {
			writeClusterError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}
}

func clusterOperationRetryHandler(auth *authService) http.HandlerFunc {
	return clusterOperationControlHandler(auth, "retry")
}

func clusterOperationCancelHandler(auth *authService) http.HandlerFunc {
	return clusterOperationControlHandler(auth, "cancel")
}

func clusterOperationControlHandler(auth *authService, action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		identity, failure := requireAdmin(r.Context(), auth, r)
		if failure != nil {
			failure.write(w)
			return
		}
		operationID := strings.ToLower(cleanText(r.PathValue("id")))
		if errs := validateClusterUUID("id", operationID); len(errs) > 0 {
			writePublicValidationErrors(w, errs)
			return
		}
		body, err := readJSONMapWithLimit(r, clusterJSONMaxBytes)
		if err != nil {
			invalidJSONOrValidation(w, err)
			return
		}
		errs := rejectUnknownClusterFields(body, map[string]bool{"confirmation": true})
		required := strings.ToUpper(action) + " OPERATION"
		var off []string
		if code, ok := strings.CutPrefix(cleanText(body["confirmation"]), "VERIFIED OFF "); action == "retry" && ok && clusterUUIDRE.MatchString(code) {
			off = []string{code}
		} else if cleanText(body["confirmation"]) != required {
			errs = append(errs, publicValidationError{Field: "confirmation", Message: "must equal " + required})
		}
		if len(errs) > 0 {
			writePublicValidationErrors(w, errs)
			return
		}
		store, ok := auth.store.(clusterStore)
		if !ok {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "cluster_control_unavailable"})
			return
		}
		ctx, cancel := requestTimeout(r.Context(), auth)
		defer cancel()
		var result map[string]any
		if action == "retry" {
			result, err = store.retryClusterOperation(ctx, identity.Username, operationID, off...)
		} else {
			result, err = store.cancelClusterOperation(ctx, identity.Username, operationID)
		}
		if err != nil {
			writeClusterError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, result)
	}
}

func clusterProbeConformancePassed() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("BOREALIS_K3S_PROBE_CONFORMANCE")), "passed")
}

func clusterProbeConformancePayload() map[string]any {
	status := firstText(strings.TrimSpace(os.Getenv("BOREALIS_K3S_PROBE_CONFORMANCE")), "not-run")
	return map[string]any{"id": "pod-restart-policy-liveness-delay-guard-v1", "status": status, "required_consecutive_trials": 10, "cluster_activation_allowed": status == "passed"}
}

func writeClusterError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errClusterHMREntryDisabled):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "cluster_hmr_entry_disabled", "message": err.Error()})
	case errors.Is(err, errClusterConflict):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "cluster_operation_conflict", "message": err.Error()})
	case errors.Is(err, errClusterNotFound):
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "cluster_resource_not_found", "message": err.Error()})
	case errors.Is(err, errClusterUnavailable):
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "cluster_control_unavailable", "message": err.Error()})
	default:
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "cluster_control_failed", "message": err.Error()})
	}
}

func validateClusterUUID(field, value string) []publicValidationError {
	if !clusterUUIDRE.MatchString(strings.ToLower(strings.TrimSpace(value))) {
		return []publicValidationError{{Field: field, Message: "must be a canonical UUID"}}
	}
	return nil
}

func validateClusterRelease(value string) []publicValidationError {
	if clusterSnapshotReleaseRE.MatchString(value) {
		return nil
	}
	if len(value) > clusterReleaseMaxLength || (clusterReleaseChannel(value) != "stable" && clusterReleaseChannel(value) != "qualification") {
		return []publicValidationError{{Field: "release_tag", Message: "must be a stable or qualification release tag of up to 32 characters, or dev- followed by 64 lowercase hex digits"}}
	}
	return nil
}

func clusterReleaseChannel(release string) string {
	release = strings.TrimSpace(release)
	switch {
	case clusterReleaseRE.MatchString(release):
		return "stable"
	case clusterQualificationReleaseRE.MatchString(release):
		return "qualification"
	case clusterDevelopmentReleaseRE.MatchString(release) || clusterSnapshotReleaseRE.MatchString(release):
		return "development"
	default:
		return ""
	}
}

func clusterReleaseBase(release string) string {
	release = strings.TrimSpace(release)
	if clusterReleaseRE.MatchString(release) {
		return release
	}
	if clusterQualificationReleaseRE.MatchString(release) {
		return strings.SplitN(release, "-rc.", 2)[0]
	}
	return ""
}

func clusterManifestAllowsChannel(manifest clusterReleaseManifest, channel string) bool {
	for _, allowed := range manifest.AllowedReleaseChannels {
		if strings.EqualFold(strings.TrimSpace(allowed), channel) {
			return true
		}
	}
	return false
}

func validClusterBaselineRelease(release, sha string) bool {
	release = strings.TrimSpace(release)
	sha = strings.ToLower(strings.TrimSpace(sha))
	if !clusterControllerSHARegex.MatchString(sha) {
		return false
	}
	if clusterReleaseRE.MatchString(release) || clusterQualificationReleaseRE.MatchString(release) {
		return true
	}
	if clusterSnapshotReleaseRE.MatchString(release) {
		return clusterBaselineExpected(release, sha).Validate() == nil
	}
	return clusterDevelopmentReleaseRE.MatchString(release) && release == "dev-"+sha[:12]
}

func validateClusterNodeName(field, value string) []publicValidationError {
	if value == "" || len(value) > clusterNodeNameMaxLength || validateSlugInput(field, strings.ToLower(value)) != nil {
		return []publicValidationError{{Field: field, Message: "must be a DNS-compatible node name no longer than 63 characters"}}
	}
	return nil
}

func validateClusterIP(field, value string) []publicValidationError {
	ip := net.ParseIP(value)
	if ip == nil || ip.To4() == nil || strings.Contains(value, ":") || !ip.IsPrivate() || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return []publicValidationError{{Field: field, Message: "must be a private unicast IPv4 address"}}
	}
	return nil
}

func clusterLocalNodeIdentity() (string, string, string, []publicValidationError) {
	nodeName := strings.ToLower(strings.TrimSpace(os.Getenv("BOREALIS_ENGINE_NODE_NAME")))
	managementIP := strings.TrimSpace(os.Getenv("BOREALIS_ENGINE_MANAGEMENT_IP"))
	architecture := runtime.GOARCH
	errs := validateClusterNodeName("node_name", nodeName)
	errs = append(errs, validateClusterIP("management_ip", managementIP)...)
	if architecture != "amd64" {
		errs = append(errs, publicValidationError{Field: "architecture", Message: "cluster nodes require amd64"})
	}
	return nodeName, managementIP, architecture, errs
}

func clusterSupportedUbuntu(value string) bool {
	matches := clusterUbuntuRE.FindStringSubmatch(strings.TrimSpace(value))
	if len(matches) != 3 {
		return false
	}
	major, majorErr := strconv.Atoi(matches[1])
	minor, minorErr := strconv.Atoi(matches[2])
	return majorErr == nil && minorErr == nil && (major > 24 || major == 24 && minor >= 4)
}

func validateClusterReason(value string) []publicValidationError {
	if err := validateInputUTF8AndControls("reason", value, clusterReasonMaxLength, false); err != nil {
		return []publicValidationError{{Field: "reason", Message: err.Error()}}
	}
	return nil
}

func rejectUnknownClusterFields(body map[string]any, allowed map[string]bool) []publicValidationError {
	errs := make([]publicValidationError, 0)
	for key := range body {
		if !allowed[key] {
			errs = append(errs, publicValidationError{Field: key, Message: "field is not allowed"})
		}
	}
	sort.Slice(errs, func(i, j int) bool { return errs[i].Field < errs[j].Field })
	return errs
}

func clusterStringList(value any, field string, maximum int, validate func(string, string) []publicValidationError) ([]string, []publicValidationError) {
	if value == nil {
		return []string{}, nil
	}
	items, ok := value.([]any)
	if !ok {
		return nil, []publicValidationError{{Field: field, Message: "must be an array"}}
	}
	if len(items) > maximum {
		return nil, []publicValidationError{{Field: field, Message: fmt.Sprintf("must contain no more than %d items", maximum)}}
	}
	out := make([]string, 0, len(items))
	errs := make([]publicValidationError, 0)
	seen := map[string]bool{}
	for index, item := range items {
		text := strings.ToLower(cleanText(item))
		itemField := fmt.Sprintf("%s[%d]", field, index)
		errs = append(errs, validate(itemField, text)...)
		if !seen[text] {
			seen[text] = true
			out = append(out, text)
		}
	}
	return out, errs
}

func newClusterUUID() string {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		panic(err)
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(raw)
	return encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:32]
}

func newClusterSecret(size int) string {
	raw := make([]byte, size)
	if _, err := rand.Read(raw); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func clusterTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func clusterGitHubRepo() string {
	if configured := strings.TrimSpace(os.Getenv("BOREALIS_ENGINE_GITHUB_REPOSITORY")); clusterRepoRE.MatchString(configured) {
		return configured
	}
	return "bunny-lab-io/Borealis"
}

func clusterGitHubAPIBase() string {
	return strings.TrimRight(firstText(strings.TrimSpace(os.Getenv("BOREALIS_GITHUB_API_BASE_URL")), "https://api.github.com"), "/")
}

func fetchClusterReleaseCatalog(ctx context.Context, current, currentSHA, runningK3s string) ([]map[string]any, error) {
	repo := clusterGitHubRepo()
	cacheKey := repo + "|" + current + "|" + currentSHA + "|" + runningK3s + "|" + clusterGitHubAPIBase() + "|" + os.Getenv("BOREALIS_GITHUB_RAW_BASE_URL")
	serverClusterReleaseCache.mu.Lock()
	if serverClusterReleaseCache.key == cacheKey && time.Now().Before(serverClusterReleaseCache.expiresAt) {
		items := copyClusterReleaseItems(serverClusterReleaseCache.items)
		serverClusterReleaseCache.mu.Unlock()
		return items, nil
	}
	serverClusterReleaseCache.mu.Unlock()

	items := make([]map[string]any, 0)
	foundCurrent := false
	// GitHub includes every asset in each release list entry. Keep requests
	// small enough for the standard bounded JSON reader and retain the
	// existing history budgets for release-backed and development baselines.
	const pageSize = 10
	maxReleases := 2000
	if current == "" || clusterDevelopmentReleaseRE.MatchString(current) || clusterSnapshotReleaseRE.MatchString(current) {
		maxReleases = 100
	}
	for page := 1; page <= maxReleases/pageSize && !foundCurrent; page++ {
		endpoint := fmt.Sprintf("%s/repos/%s/releases?per_page=%d&page=%d", clusterGitHubAPIBase(), repo, pageSize, page)
		var releases []clusterGitHubRelease
		if err := clusterGitHubJSON(ctx, endpoint, &releases); err != nil {
			return nil, err
		}
		if len(releases) == 0 {
			break
		}
		for _, release := range releases {
			tag := strings.TrimSpace(release.TagName)
			channel := clusterReleaseChannel(tag)
			if release.Draft || (channel != "stable" && channel != "qualification") {
				continue
			}
			if (channel == "qualification") != release.Prerelease {
				// GitHub publication state is part of release identity. Stable tags
				// cannot masquerade as prereleases and RC tags cannot masquerade as stable.
				continue
			}
			if clusterReleaseBase(current) != "" && compareClusterReleases(tag, current) < 0 {
				// GitHub orders releases by publication metadata, not semantic
				// version. Skip out-of-order backports without hiding a newer
				// eligible release later in the same page or a later page.
				continue
			}
			entry, err := hydrateClusterRelease(ctx, release, current, currentSHA, runningK3s)
			if err != nil {
				entry = map[string]any{"tag": tag, "title": firstText(strings.TrimSpace(release.Name), tag), "published_at": release.PublishedAt, "channel": channel, "selectable": false, "reason": err.Error()}
			}
			items = append(items, entry)
			if tag == current {
				foundCurrent = true
				break
			}
		}
		if len(releases) < pageSize {
			break
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		return compareClusterReleases(cleanText(items[i]["tag"]), cleanText(items[j]["tag"])) > 0
	})
	serverClusterReleaseCache.mu.Lock()
	serverClusterReleaseCache.key = cacheKey
	serverClusterReleaseCache.expiresAt = time.Now().Add(clusterReleaseCacheTTL)
	serverClusterReleaseCache.items = copyClusterReleaseItems(items)
	serverClusterReleaseCache.mu.Unlock()
	return items, nil
}

func hydrateClusterRelease(ctx context.Context, release clusterGitHubRelease, current, currentSHA, runningK3s string) (map[string]any, error) {
	tag := strings.TrimSpace(release.TagName)
	channel := clusterReleaseChannel(tag)
	if release.Draft || !release.Immutable || !textInSet(channel, "stable", "qualification") || (channel == "qualification") != release.Prerelease {
		return nil, errors.New("release must be published, immutable, and match its stable or qualification channel")
	}
	sha, err := resolveClusterGitHubTagSHA(ctx, tag)
	if err != nil {
		return nil, err
	}
	manifestURL := fmt.Sprintf("https://raw.githubusercontent.com/%s/%s/Data/Engine/release-manifest.json", clusterGitHubRepo(), sha)
	if override := strings.TrimSpace(os.Getenv("BOREALIS_GITHUB_RAW_BASE_URL")); override != "" {
		manifestURL = strings.TrimRight(override, "/") + "/" + sha + "/Data/Engine/release-manifest.json"
	}
	var manifest clusterReleaseManifest
	manifestErr := clusterGitHubJSON(ctx, manifestURL, &manifest)
	selectable := manifestErr == nil && validRollingManifest(manifest, channel)
	reason := ""
	if manifestErr != nil {
		reason = "release lacks cluster compatibility manifest"
	} else if !clusterManifestAllowsChannel(manifest, channel) {
		selectable = false
		reason = "release manifest does not allow " + channel + " channel"
	} else if !selectable {
		reason = "release manifest is not rolling-cluster compatible"
	} else if clusterReleaseBase(current) != "" && compareClusterReleases(tag, current) < 0 {
		selectable = false
		reason = "downgrades are not supported"
	} else if clusterReleaseBase(current) != "" && compareClusterReleases(clusterReleaseBase(current), manifest.MinimumRollingVersion) < 0 {
		selectable = false
		reason = "current release is older than minimum rolling source"
	} else if !clusterK3sRE.MatchString(runningK3s) || runningK3s != manifest.RequiredK3sBaseline {
		selectable = false
		reason = "running K3s baseline does not match release manifest"
	} else if clusterControllerSHARegex.MatchString(strings.ToLower(strings.TrimSpace(currentSHA))) {
		descends, ancestryErr := clusterReleaseDescendsFromBaseline(ctx, currentSHA, sha)
		if ancestryErr != nil {
			return nil, fmt.Errorf("release ancestry could not be verified: %w", ancestryErr)
		}
		if !descends {
			selectable = false
			reason = "release does not contain current pinned baseline"
		}
	}
	return map[string]any{"tag": tag, "title": firstText(strings.TrimSpace(release.Name), tag), "published_at": release.PublishedAt, "commit_sha": sha, "channel": channel, "current": tag == current, "selectable": selectable, "reason": reason, "compatibility": manifest}, nil
}

func resolveClusterRelease(ctx context.Context, tag, current, currentSHA, runningK3s string) (map[string]any, error) {
	// Picker cache is display-only. Queueing work requires current publication
	// metadata and one freshly resolved SHA; never authorize from cached entries.
	endpoint := fmt.Sprintf("%s/repos/%s/releases/tags/%s", clusterGitHubAPIBase(), clusterGitHubRepo(), url.PathEscape(tag))
	var published clusterGitHubRelease
	if err := clusterGitHubJSON(ctx, endpoint, &published); err != nil {
		return nil, err
	}
	if published.TagName != tag {
		return nil, errors.New("GitHub release identity does not match requested tag")
	}
	item, err := hydrateClusterRelease(ctx, published, current, currentSHA, runningK3s)
	if err != nil {
		return nil, err
	}
	if selectable, _ := item["selectable"].(bool); !selectable {
		return nil, errors.New(firstText(cleanText(item["reason"]), "release is not selectable"))
	}
	return item, nil
}

func clusterReleaseDescendsFromBaseline(ctx context.Context, baselineSHA, targetSHA string) (bool, error) {
	baselineSHA = strings.ToLower(strings.TrimSpace(baselineSHA))
	targetSHA = strings.ToLower(strings.TrimSpace(targetSHA))
	if !clusterControllerSHARegex.MatchString(baselineSHA) || !clusterControllerSHARegex.MatchString(targetSHA) {
		return false, errors.New("release ancestry requires valid commit SHAs")
	}
	if baselineSHA == targetSHA {
		return true, nil
	}
	endpoint := fmt.Sprintf("%s/repos/%s/compare/%s...%s", clusterGitHubAPIBase(), clusterGitHubRepo(), baselineSHA, targetSHA)
	var comparison struct {
		Status string `json:"status"`
	}
	if err := clusterGitHubJSON(ctx, endpoint, &comparison); err != nil {
		return false, err
	}
	switch strings.ToLower(strings.TrimSpace(comparison.Status)) {
	case "ahead", "identical":
		return true, nil
	case "behind", "diverged":
		return false, nil
	default:
		return false, errors.New("GitHub returned invalid commit comparison")
	}
}

func resolveClusterGitHubTagSHA(ctx context.Context, tag string) (string, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/git/ref/tags/%s", clusterGitHubAPIBase(), clusterGitHubRepo(), url.PathEscape(tag))
	var ref struct {
		Object struct {
			SHA  string `json:"sha"`
			Type string `json:"type"`
		} `json:"object"`
	}
	if err := clusterGitHubJSON(ctx, endpoint, &ref); err != nil {
		return "", err
	}
	sha := strings.ToLower(strings.TrimSpace(ref.Object.SHA))
	objectType := strings.ToLower(strings.TrimSpace(ref.Object.Type))
	for depth := 0; depth < 3 && objectType == "tag"; depth++ {
		if !clusterControllerSHARegex.MatchString(sha) {
			return "", errors.New("release tag returned invalid object SHA")
		}
		var annotated struct {
			Object struct {
				SHA  string `json:"sha"`
				Type string `json:"type"`
			} `json:"object"`
		}
		objectURL := fmt.Sprintf("%s/repos/%s/git/tags/%s", clusterGitHubAPIBase(), clusterGitHubRepo(), sha)
		if err := clusterGitHubJSON(ctx, objectURL, &annotated); err != nil {
			return "", err
		}
		sha = strings.ToLower(strings.TrimSpace(annotated.Object.SHA))
		objectType = strings.ToLower(strings.TrimSpace(annotated.Object.Type))
	}
	if objectType != "commit" || len(sha) != 40 {
		return "", errors.New("release tag does not resolve to commit")
	}
	if _, err := hex.DecodeString(sha); err != nil {
		return "", errors.New("release tag returned invalid commit SHA")
	}
	return sha, nil
}

func clusterGitHubJSON(ctx context.Context, endpoint string, output any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "Borealis-Cluster-Controller")
	if clusterGitHubAPIEndpoint(endpoint) {
		token, _ := ctx.Value(clusterGitHubTokenContextKey{}).(string)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		} else if clusterGitHubCredentialRequired(ctx) {
			return fmt.Errorf("%w: configure a GitHub API token in %s", errClusterConflict, clusterGitHubSettings)
		}
	}
	client := *http.DefaultClient
	client.Jar = nil
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if clusterGitHubCredentialRequired(ctx) && clusterGitHubAPIEndpoint(endpoint) {
		if err := checkClusterGitHubResponse(response, false); err != nil {
			return err
		}
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		return fmt.Errorf("GitHub returned HTTP %d", response.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, (2<<20)+1))
	if err != nil {
		return err
	}
	if len(raw) > 2<<20 {
		return errors.New("GitHub response exceeds 2 MiB")
	}
	return json.Unmarshal(raw, output)
}

func clusterContextWithGitHubToken(ctx context.Context, operators operatorStore, aegis authSecretService) context.Context {
	if aegis == nil {
		return ctx
	}
	store, ok := operators.(githubTokenManagementStore)
	if !ok {
		return ctx
	}
	lookup, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	record, err := store.loadGithubToken(lookup, aegis)
	if err != nil || record.ResetRequired || strings.TrimSpace(record.Token) == "" {
		return ctx
	}
	return context.WithValue(ctx, clusterGitHubTokenContextKey{}, strings.TrimSpace(record.Token))
}

func clusterGitHubAPIEndpoint(endpoint string) bool {
	target, targetErr := url.Parse(endpoint)
	base, baseErr := url.Parse(clusterGitHubAPIBase())
	return targetErr == nil && baseErr == nil && strings.EqualFold(target.Scheme, base.Scheme) && strings.EqualFold(target.Host, base.Host)
}

func compareClusterReleases(left, right string) int {
	leftBase, rightBase := clusterReleaseBase(left), clusterReleaseBase(right)
	if leftBase == "" || rightBase == "" {
		return 0
	}
	leftParts := strings.Split(leftBase, ".")
	rightParts := strings.Split(rightBase, ".")
	width := len(leftParts)
	if len(rightParts) > width {
		width = len(rightParts)
	}
	for index := 0; index < width; index++ {
		leftValue, rightValue := 0, 0
		if index < len(leftParts) {
			leftValue, _ = strconv.Atoi(leftParts[index])
		}
		if index < len(rightParts) {
			rightValue, _ = strconv.Atoi(rightParts[index])
		}
		if leftValue < rightValue {
			return -1
		}
		if leftValue > rightValue {
			return 1
		}
	}
	leftChannel, rightChannel := clusterReleaseChannel(left), clusterReleaseChannel(right)
	if leftChannel == "stable" && rightChannel == "qualification" {
		return 1
	}
	if leftChannel == "qualification" && rightChannel == "stable" {
		return -1
	}
	if leftChannel == "qualification" && rightChannel == "qualification" {
		leftRC, _ := strconv.Atoi(strings.SplitN(left, "-rc.", 2)[1])
		rightRC, _ := strconv.Atoi(strings.SplitN(right, "-rc.", 2)[1])
		if leftRC < rightRC {
			return -1
		}
		if leftRC > rightRC {
			return 1
		}
	}
	return 0
}

func copyClusterReleaseItems(input []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(input))
	for _, item := range input {
		out = append(out, copyMap(item))
	}
	return out
}

func validRollingManifest(manifest clusterReleaseManifest, channel string) bool {
	return manifest.SchemaVersion == 1 && manifest.ClusterCompatible && clusterManifestAllowsChannel(manifest, channel) && clusterReleaseRE.MatchString(manifest.MinimumRollingVersion) && textInSet(manifest.DatabaseMigration, "none", "expand-contract") && clusterK3sRE.MatchString(manifest.RequiredK3sBaseline) && manifest.RequiredK3sConformance == "pod-restart-policy-liveness-delay-guard-v1"
}
