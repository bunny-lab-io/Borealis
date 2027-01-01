//go:build borealis_c2 && !borealis_initial_db

package main

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"

	cb "borealis/api-backend/internal/clusterbootstrap"
)

// The only source of manifests is the sealed host's verified renderer.
// Bind one fixed create to the bytes selected under journal custody. Even
// the submission function accepts only a role request and a digest.
func postSealRoles(k *kubernetesAPIClient, d firstResources, owner string, images map[string]string) cb.InitialWorkloadExecutor {
	verify := d.postSealVerifier(owner)
	resolve := func(ctx context.Context, r cb.InitialWorkload) (cb.InitialRecipe, error) {
		var none cb.InitialRecipe
		if ctx.Err() != nil || r.Validate() != nil || !clusterBootstrapDigestPattern.MatchString(owner) {
			return none, cb.ErrSessionAuthority
		}
		dep := maps.Clone(d.Deployments[r.Role])
		meta := nestedMap(dep, "metadata")
		ann := nestedMap(meta, "annotations")
		if meta["name"] != r.Deployment() || ann["borealis.io/revision"] != r.Revision || ann[initialOwnerAnnotation] != nil ||
			meta["uid"] != nil || meta["ownerReferences"] != nil || meta["resourceVersion"] != nil || dep["status"] != nil {
			return none, cb.ErrSessionAuthority
		}
		ann[initialOwnerAnnotation] = owner
		meta["annotations"] = ann
		dep["metadata"] = meta
		raw, err := json.Marshal(dep)
		if err != nil {
			return none, cb.ErrSessionAuthority
		}
		return cb.InitialRecipe{Expected: r, Image: images[r.Role], Content: raw, Digest: initialDigest(json.RawMessage(raw))}, nil
	}
	return cb.InitialWorkloadExecutor{
		Resolve: resolve,
		Observe: func(ctx context.Context, p cb.InitialRecipe) (bool, string, error) {
			r := p.Expected
			if r.Validate() != nil {
				return false, "", cb.ErrSessionAuthority
			}
			ref := firstObject{prefix: maintenanceAPIOwnerPrefix + "deployments/", group: "apps", plural: "deployments"}
			dep, err := ref.read(ctx, k, r.Deployment())
			if err != nil {
				return false, "", err
			}
			result, err := verify(r.Role, dep)
			return result.Read == observationAbsent, result.UID, err
		},
		Submit: func(ctx context.Context, r cb.InitialWorkload, digest string) (string, error) {
			recipe, err := resolve(ctx, r)
			if err != nil || digest != recipe.Digest || !recipe.Valid() {
				return "", cb.ErrSessionAuthority
			}
			var reply clusterNativeObservationObject
			err = k.clusterSSHPrivateJSON(ctx, http.MethodPost, maintenanceAPIOwnerPrefix+"deployments?fieldValidation=Strict", json.RawMessage(recipe.Content), &reply)
			if err != nil {
				return "", err
			}
			result, err := verify(r.Role, reply)
			if err != nil || !result.Owned {
				return "", cb.ErrSessionAuthority
			}
			return result.UID, nil
		},
	}
}

// Bind release identity and host ownership using the current Deployment
// inventory. The existing placement reader independently verifies the
// ReplicaSet, running Pod, node, actual image and availability.
func (d firstResources) postSealVerifier(owner string) func(string, map[string]any) (initialRole, error) {
	return func(role string, dep map[string]any) (initialRole, error) {
		want := d.Deployments[role]
		if !clusterBootstrapDigestPattern.MatchString(owner) || want == nil || role != initialControllerRole && !slices.Contains(permanentRoles[:], role) {
			return initialRole{}, cb.ErrSessionAuthority
		}
		if dep == nil {
			return initialRole{Read: observationAbsent}, nil
		}
		var id clusterSSHStorageIdentity
		var ok bool
		if role == initialControllerRole {
			id, ok = firstBoundContent(dep, want, owner)
		} else {
			id, ok = clusterSSHStorageMetadata(dep, "apps/v1", "Deployment", "borealis")
			meta := nestedMap(dep, "metadata")
			spec, expected := nestedMap(dep, "spec"), nestedMap(want, "spec")
			ok = ok && id.Name == nestedMap(want, "metadata")["name"] && nestedMap(meta, "annotations")[initialOwnerAnnotation] == owner &&
				clusterSSHStorageEmptyList(meta["ownerReferences"]) && sourceCount(spec["replicas"], 1) && spec["paused"] != true &&
				sourceJSONEqual(spec["selector"], expected["selector"]) && sourceJSONEqual(spec["strategy"], expected["strategy"]) &&
				postSealPodSpec(nestedMap(nestedMap(spec, "template"), "spec"), nestedMap(nestedMap(expected, "template"), "spec"), role)
			for _, pair := range [][2]map[string]any{{dep, want}, {nestedMap(spec, "template"), nestedMap(expected, "template")}} {
				for _, field := range []string{"labels", "annotations"} {
					got := nestedMap(nestedMap(pair[0], "metadata"), field)
					for key, v := range nestedMap(nestedMap(pair[1], "metadata"), field) {
						if got[key] != v {
							ok = false
						}
					}
				}
			}
		}
		if !ok {
			return initialRole{}, cb.ErrSessionAuthority
		}
		return initialRole{Read: observationPresent, UID: id.UID, Owned: true}, nil
	}
}

func postSealPodSpec(actual, want map[string]any, role string) bool {
	if !firstContainerSpec(actual, want) || actual["hostPID"] == true || actual["hostIPC"] == true || actual["shareProcessNamespace"] == true ||
		actual["runtimeClassName"] != nil || actual["nodeName"] != nil || actual["hostAliases"] != nil || actual["dnsConfig"] != nil ||
		actual["serviceAccount"] != nil && actual["serviceAccount"] != want["serviceAccountName"] {
		return false
	}
	c, ok := anySlice(actual["containers"])[0].(map[string]any)
	w, expectedOK := anySlice(want["containers"])[0].(map[string]any)
	if !ok || !expectedOK || !recoveryApplicationContainer(actual, role, clusterSSHStorageText(w, "image")) ||
		!clusterSSHStorageEmptyList(c["volumeDevices"]) || c["workingDir"] != w["workingDir"] || c["stdin"] == true || c["tty"] == true {
		return false
	}
	for _, key := range []string{"serviceAccountName", "automountServiceAccountToken", "enableServiceLinks", "nodeSelector", "affinity", "securityContext", "topologySpreadConstraints"} {
		if !sourceJSONEqual(actual[key], want[key]) {
			return false
		}
	}
	// API defaulting populates the ConfigMap volume mode when it was omitted.
	have, expected := anySlice(actual["volumes"]), anySlice(want["volumes"])
	if len(have) != len(expected) {
		return false
	}
	for i, v := range have {
		got, _ := v.(map[string]any)
		declared, _ := expected[i].(map[string]any)
		if cm := clusterSSHStorageMap(got, "configMap"); cm != nil && sourceCount(cm["defaultMode"], 0644) && nestedMap(declared, "configMap")["defaultMode"] == nil {
			got = maps.Clone(got)
			cm = maps.Clone(cm)
			delete(cm, "defaultMode")
			got["configMap"] = cm
		}
		if !sourceJSONEqual(got, declared) {
			return false
		}
	}
	for _, key := range []string{"readinessProbe", "startupProbe", "livenessProbe"} {
		probe, expected := nestedMap(c, key), nestedMap(w, key)
		for _, field := range []string{"exec", "tcpSocket", "grpc"} {
			if !sourceJSONEqual(probe[field], expected[field]) {
				return false
			}
		}
		httpGet := clusterSSHStorageMap(probe, "httpGet")
		if httpGet["scheme"] == "HTTP" && nestedMap(expected, "httpGet")["scheme"] == nil {
			httpGet = maps.Clone(httpGet)
			delete(httpGet, "scheme")
		}
		if !sourceJSONEqual(httpGet, clusterSSHStorageMap(expected, "httpGet")) {
			return false
		}
	}
	return true
}
