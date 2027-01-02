package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"regexp"
	"strings"
)

// Only the supported CNPG runtime repository may become a future registry
// input. A configured tag is context, never an immutable artifact identity.
const clusterSSHPostgresRepository = clusterbootstrap.PostgresImageRepository
const postgresImageFailure = "PostgreSQL image identity"

var clusterSSHPostgresTagRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

// CNPG requires a version-bearing tag for admission. The acquisition path
// still receives the bare repository@digest verified from the running Pod.
var clusterPostgresVersionTag = regexp.MustCompile(`^[1-9][0-9]*[.][0-9]+-system-[a-z]+$`)

type clusterSSHPostgresImage struct {
	Configured string                        `json:"configured"`
	Resolved   string                        `json:"resolved"`
	Bootstrap  clusterSSHSourceExternalImage `json:"bootstrap"`
}

func (image clusterSSHPostgresImage) valid() bool {
	return image.Bootstrap.valid(clusterSSHCNPGRepository) && validClusterPostgresImageReferences(image.Configured, image.Resolved)
}

func validClusterPostgresImageReferences(configured, resolved string) bool {
	digest, ok := strings.CutPrefix(resolved, clusterSSHPostgresRepository+"@sha256:")
	if !ok || !clusterSSHSourceObservationRE.MatchString(digest) || digest == strings.Repeat("0", 64) {
		return false
	}
	if configured == resolved {
		return true
	}
	tag, ok := strings.CutPrefix(configured, clusterSSHPostgresRepository+":")
	if version, pin, pinned := strings.Cut(tag, "@"); pinned {
		return ok && clusterPostgresVersionTag.MatchString(version) && pin == "sha256:"+digest
	}
	return ok && clusterSSHPostgresTagRE.MatchString(tag)
}

// The offline amd64 import can report its config digest as status.image.
// Bind this alias to the exact versioned operand and repository@index, never
// to an observed digest alone. The controller has no host release files.
// TestClusterSSHStoragePostgresImageConfig checks against initial-images.json.
func pinnedPostgresConfig(configured, resolved, reported string) bool {
	const index = "sha256:f8aaa109a07c3bc960eaca31cb91155ef99b8b343c985021463f8417dc780e84"
	return configured == clusterSSHPostgresRepository+":19.0-system-trixie@"+index &&
		resolved == clusterSSHPostgresRepository+"@"+index &&
		reported == "sha256:bbf79d271d5c96f7c9af403c4457733dfc7f4fadfb931ed72896989a2a0553ea"
}

// The caller proves Pod ownership, placement and Pod readiness. Only the
// explicitly unavailable standby of a settled deployment may report a failed
// readiness probe. Its running image and startup evidence are still required.
// Require its one PostgreSQL container and running status to agree with the
// explicit Cluster imageName. Sidecars/catalogs need their own inventory;
// accepting them here would silently omit installed image demand.
func observeClusterSSHPostgresImage(clusterSpec, pod map[string]any, unavailable bool) (clusterSSHPostgresImage, bool) {
	fail := func() (clusterSSHPostgresImage, bool) { return clusterSSHPostgresImage{}, false }
	if !clusterSSHStorageEmptyMap(clusterSpec["imageCatalogRef"]) {
		return fail()
	}
	spec, status := clusterSSHStorageMap(pod, "spec"), clusterSSHStorageMap(pod, "status")
	containers, ok := spec["containers"].([]any)
	if !ok || len(containers) != 1 || !clusterSSHStorageEmptyList(spec["ephemeralContainers"]) {
		return fail()
	}
	container, ok := containers[0].(map[string]any)
	if !ok || container["name"] != "postgres" || clusterSSHStorageText(container, "image") != clusterSSHStorageText(clusterSpec, "imageName") {
		return fail()
	}
	statuses, ok := status["containerStatuses"].([]any)
	if !ok || len(statuses) != 1 {
		return fail()
	}
	runtime, ok := statuses[0].(map[string]any)
	ready, observed := runtime["ready"].(bool)
	if !ok || runtime["name"] != "postgres" || !observed || (!ready && !unavailable) || runtime["started"] != true {
		return fail()
	}
	state := clusterSSHStorageMap(runtime, "state")
	if len(state) != 1 || len(clusterSSHStorageMap(state, "running")) == 0 {
		return fail()
	}
	bootstrap, ok := observeClusterSSHPostgresBootstrap(spec, status)
	if !ok {
		return fail()
	}
	image := clusterSSHPostgresImage{Bootstrap: bootstrap, Configured: clusterSSHStorageText(clusterSpec, "imageName"), Resolved: clusterSSHStorageText(runtime, "imageID")}
	// The runtime may normalize tag@digest to repository@digest. Accept
	// that representation only when the spec independently pins that digest.
	reported := clusterSSHStorageText(runtime, "image")
	if reported != image.Configured && !(reported == image.Resolved && strings.Contains(image.Configured, "@sha256:")) &&
		!pinnedPostgresConfig(image.Configured, image.Resolved, reported) {
		return fail()
	}
	if !image.valid() {
		return fail()
	}
	return image, true
}

// Source evidence accepts only a reviewed packaged image, never an arbitrary
// operator tag or an image ID from another repository. Both index and selected
// platform manifest are valid containerd identities for the same archive.
const clusterSSHCNPGRepository = "ghcr.io/cloudnative-pg/cloudnative-pg"

type clusterSSHSourceExternalImage struct {
	Configured string `json:"configured"`
	Resolved   string `json:"resolved"`
}

// containerd can report the platform config digest as the status image for a
// digest-addressed Pod. The separate imageID still has to prove the repository
// and the allowed index-to-manifest resolution.
func clusterSSHPinnedConfigDigest(repository, configured string) string {
	for _, pin := range clusterbootstrap.ExternalImagePins() {
		if strings.HasPrefix(pin.Reference, repository+"@") &&
			(configured == repository+"@"+pin.IndexDigest || configured == repository+"@"+pin.ManifestDigest) {
			return pin.ConfigDigest
		}
	}
	return ""
}

func (image clusterSSHSourceExternalImage) valid(repository string) bool {
	for _, pin := range clusterbootstrap.ExternalImagePins() {
		repo := strings.Split(strings.Split(pin.Reference, "@")[0], ":")[0]
		if repo != repository {
			continue
		}
		index, manifest := repo+"@"+pin.IndexDigest, repo+"@"+pin.ManifestDigest
		return (image.Configured == pin.Reference || image.Configured == index || image.Configured == manifest) &&
			(image.Resolved == index || image.Resolved == manifest) &&
			(!strings.Contains(image.Configured, "@") || image.Configured == image.Resolved || image.Configured == index && image.Resolved == manifest)
	}
	return false
}

func observeClusterSSHPostgresBootstrap(spec, status map[string]any) (clusterSSHSourceExternalImage, bool) {
	fail := func() (clusterSSHSourceExternalImage, bool) { return clusterSSHSourceExternalImage{}, false }
	containers, ok := spec["initContainers"].([]any)
	if !ok || len(containers) != 1 {
		return fail()
	}
	container, ok := containers[0].(map[string]any)
	if !ok || container["name"] != "bootstrap-controller" || !clusterSSHStorageEmptyText(container["restartPolicy"]) {
		return fail()
	}
	statuses, ok := status["initContainerStatuses"].([]any)
	if !ok || len(statuses) != 1 {
		return fail()
	}
	runtime, ok := statuses[0].(map[string]any)
	if !ok || runtime["name"] != container["name"] || runtime["image"] != container["image"] {
		return fail()
	}
	state := clusterSSHStorageMap(runtime, "state")
	terminated := clusterSSHStorageMap(state, "terminated")
	exit, ok := clusterSSHStorageInteger(terminated["exitCode"])
	if len(state) != 1 || !ok || exit != 0 || terminated["reason"] != "Completed" {
		return fail()
	}
	image := clusterSSHSourceExternalImage{Configured: clusterSSHStorageText(container, "image"), Resolved: clusterSSHStorageText(runtime, "imageID")}
	if !image.valid(clusterSSHCNPGRepository) {
		return fail()
	}
	return image, true
}
