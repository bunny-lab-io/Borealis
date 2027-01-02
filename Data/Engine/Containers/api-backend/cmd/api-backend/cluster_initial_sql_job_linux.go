package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

const initialSQLReadOnlyLabel = "borealis.io/initial-read-only"

// Constructed by the original host from its authenticated revision inventory.
// Neither the image nor the launcher is a parameter of the SQL wire protocol.
type initialSQLLauncher struct {
	kube  *kubernetesAPIClient
	image string
}

// The fresh-only initializer uses one application key. Bind the Job to
// the observed credential revision so a retry cannot adopt an older result.
func (l initialSQLLauncher) job(req initialSQLRequest, credential clusterSSHStorageIdentity) (string, map[string]any, error) {
	raw, err := json.Marshal(req)
	if !protectedBuild || credential.Name != initialAppSecret || !vipScopeUUID(credential.UID) || credential.Revision == "" ||
		err != nil || base64.RawURLEncoding.EncodedLen(len(raw)) > 32<<10 || !req.valid(time.Now()) || !vipScopeUUID(req.Nonce) ||
		!(clusterbootstrap.InitialWorkload{Role: "site-worker"}).ValidImage(l.image) {
		return "", nil, errInitialNative
	}
	name := "borealis-initial-db-" + strings.ReplaceAll(req.Nonce, "-", "")
	step := "initial-db:" + req.Nonce + ":" + initialDigest(credential)
	job := map[string]any{
		"apiVersion": "batch/v1", "kind": "Job",
		"metadata": map[string]any{
			"name": name, "namespace": "borealis",
			"labels":      map[string]string{"app.kubernetes.io/name": "borealis-initial-db", "borealis.io/operation-id": req.Intent.Seed.OperationID},
			"annotations": map[string]string{"borealis.io/operation-step": step},
		},
		"spec": map[string]any{
			"backoffLimit": 0, "completions": 1, "parallelism": 1, "activeDeadlineSeconds": 25, "podReplacementPolicy": "Failed",
			"ttlSecondsAfterFinished": 86400,
			"template": map[string]any{
				"metadata": map[string]any{"labels": map[string]string{"app.kubernetes.io/name": "borealis-initial-db", "borealis.io/operation-step": clusterActionStepLabel(step)}},
				"spec": map[string]any{
					"nodeName": req.Member.Name, "restartPolicy": "Never", "activeDeadlineSeconds": 20, "terminationGracePeriodSeconds": 1,
					"serviceAccountName": "default", "automountServiceAccountToken": false, "enableServiceLinks": false, "dnsPolicy": "ClusterFirst",
					"securityContext": map[string]any{"seccompProfile": map[string]string{"type": "RuntimeDefault"}},
					"containers": []any{map[string]any{
						"name": "action", "image": l.image, "imagePullPolicy": "Never",
						"command": []string{"/usr/local/bin/borealis-initial-db"}, "args": []string{base64.RawURLEncoding.EncodeToString(raw)},
						"env":                    []any{initialApplicationURL()},
						"terminationMessagePath": "/dev/termination-log", "terminationMessagePolicy": "File",
						"securityContext": map[string]any{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true,
							"runAsNonRoot": true, "runAsUser": 64646, "runAsGroup": 64646, "capabilities": map[string]any{"drop": []string{"ALL"}}},
						"resources": map[string]any{"requests": map[string]string{"cpu": "75m", "memory": "192Mi"}, "limits": map[string]string{"cpu": "1", "memory": "512Mi"}},
					}},
				},
			},
		},
	}
	// Do not let a day of retained inspection history hide the small
	// inventory of potentially mutating initializer Jobs. Missing labels
	// (including all previously submitted work) remain in that inventory.
	if textInSet(req.Action, initialSQLInspect, initialSQLTenure, initialSQLReadback, initialSQLMember) {
		for _, obj := range []map[string]any{job, nestedMap(nestedMap(job, "spec"), "template")} {
			clusterSSHStorageMap(obj, "metadata")["labels"].(map[string]string)[initialSQLReadOnlyLabel] = "true"
		}
	}
	return name, job, nil
}

// Complement the shared fixed-Job validator with the initializer's stricter
// credential boundary. Admission must not install another route or executable.
func initialSQLPodLocked(p map[string]any) bool {
	if p["enableServiceLinks"] != false || p["dnsPolicy"] != "ClusterFirst" ||
		(p["serviceAccount"] != nil && p["serviceAccount"] != "default") ||
		!clusterNativeObservationFieldNames(p, "initContainers", "ephemeralContainers", "hostNetwork", "hostPID", "hostIPC", "volumes", "hostAliases", "dnsConfig", "runtimeClassName", "shareProcessNamespace") {
		return false
	}
	for _, key := range []string{"volumes", "initContainers", "ephemeralContainers", "hostAliases", "dnsConfig", "imagePullSecrets", "hostname", "subdomain"} {
		if p[key] != nil {
			return false
		}
	}
	cs := anySlice(p["containers"])
	if len(cs) != 1 {
		return false
	}
	c, _ := cs[0].(map[string]any)
	return c != nil && clusterNativeObservationFieldNames(c, "envFrom", "volumeMounts", "lifecycle", "volumeDevices", "workingDir") &&
		c["envFrom"] == nil && c["volumeMounts"] == nil && c["workingDir"] == nil && c["ports"] == nil &&
		c["stdin"] == nil && c["tty"] == nil
}

// sealedInitializerIdle uses these two labels to find possible writers.
// Bind the Job, template and actual Pod separately to the original request.
// Preserve Kubernetes-added labels and distinguish an absent marker from null.
func initialSQLInventoryLabels(obj, want map[string]any) bool {
	const app = "app.kubernetes.io/name"
	labels := clusterSSHStorageMap(clusterSSHStorageMap(obj, "metadata"), "labels")
	expected, ok := clusterSSHStorageMap(want, "metadata")["labels"].(map[string]string)
	value, present := labels[initialSQLReadOnlyLabel]
	marker, readOnly := expected[initialSQLReadOnlyLabel]
	return ok && expected[app] == "borealis-initial-db" && labels[app] == expected[app] &&
		clusterNativeObservationFieldNames(labels, app, initialSQLReadOnlyLabel) &&
		present == readOnly && (!readOnly || marker == "true" && value == marker)
}

func initialSQLJobMatches(obj, want map[string]any, uid string) bool {
	meta := clusterSSHStorageMap(obj, "metadata")
	template := clusterSSHStorageMap(clusterSSHStorageMap(obj, "spec"), "template")
	return initialSQLInventoryLabels(obj, want) && initialSQLInventoryLabels(template, want) &&
		vipScopeUUID(uid) && clusterSSHStorageEmptyList(meta["ownerReferences"]) &&
		recoveryApplicationExactFields(obj) && validClusterSSHSourceJob(obj, want, uid) &&
		initialSQLPodLocked(clusterSSHStorageMap(template, "spec"))
}

func (l initialSQLLauncher) lookup(ctx context.Context, name string) (map[string]any, error) {
	var found automaticMissingJob
	if l.kube.clusterSSHPrivateJSON(ctx, http.MethodGet, initialJobPath+"/"+name, nil, &found) != nil ||
		found.missing != (found.clusterNativeObservationObject == nil) {
		return nil, errInitialNative
	}
	return found.clusterNativeObservationObject, nil
}

// Observe by stable name, then require the Pod's owner and labels to match
// the specific Job UID. A dangling Pod must not become invisible just because
// the corresponding Job was removed or replaced.
func (l initialSQLLauncher) pods(ctx context.Context, name string) (clusterSSHJobPods, error) {
	var pods clusterSSHJobPods
	path := "/api/v1/namespaces/borealis/pods?labelSelector=" + url.QueryEscape("batch.kubernetes.io/job-name="+name)
	err := l.kube.clusterSSHPrivateJSON(ctx, http.MethodGet, path, nil, &pods)
	return pods, err
}

// Reconcile a lost POST against the one stable name. A second request under
// a new challenge must reconcile the transactional effect independently.
// There is no delete/recreate recovery and no retry of a submitted write.
func (l initialSQLLauncher) run(ctx context.Context, req initialSQLRequest, check func(context.Context) error) (initialSQLReply, error) {
	var none initialSQLReply
	if l.kube == nil || check == nil || check(ctx) != nil || ctx.Err() != nil {
		return none, errInitialNative
	}
	route, err := l.route(ctx, req.Storage, req.Member)
	if errors.Is(err, errInitialCredentialPending) {
		return none, err
	}
	if err != nil || req.Primary != "" && route.address != req.Primary {
		return none, errors.Join(errInitialNative, clusterbootstrap.FirstSQLRoute)
	}
	req.Primary = route.address
	name, want, err := l.job(req, route.credential)
	if err != nil || l.kube == nil || check == nil || check(ctx) != nil || ctx.Err() != nil {
		return none, errInitialNative
	}
	ctx, cancel := context.WithDeadline(ctx, time.Unix(req.Expires, 0))
	defer cancel()
	obj, err := l.lookup(ctx, name)
	if err != nil {
		return none, errors.Join(errInitialNative, clusterbootstrap.FirstSQLJob)
	}
	var uid string
	if obj == nil {
		if pods, readErr := l.pods(ctx, name); readErr != nil || len(pods) != 0 {
			return none, fmt.Errorf("initializer Pod settlement: %w", clusterbootstrap.ErrMutationUnknown)
		}
		// Exercise real create authorization and namespace admission on the
		// same object. A denial or an injected field ends the attempt here.
		var dry clusterNativeObservationObject
		if l.kube.clusterSSHPrivateJSON(ctx, http.MethodPost, initialJobPath+"?dryRun=All&fieldValidation=Strict", want, &dry) != nil ||
			!initialSQLJobMatches(dry, want, clusterSSHStorageText(clusterSSHStorageMap(dry, "metadata"), "uid")) {
			return none, errors.Join(errInitialNative, clusterbootstrap.FirstSQLAdmission)
		}
		// Admission may have stalled across a rotation or owner change. A
		// resourceVersion binds the exact object inspected before dry-run.
		observed, readErr := readInitialAppMetadata(ctx, l.kube)
		now, ok := clusterSSHStorageMetadata(observed.clusterNativeObservationObject, "meta.k8s.io/v1", "PartialObjectMetadata", "borealis")
		if readErr != nil || !ok || now != route.credential {
			return none, errInitialNative
		}
		if check(ctx) != nil || !req.valid(time.Now()) || ctx.Err() != nil {
			return none, clusterbootstrap.ErrSessionAuthority
		}
		var created clusterNativeObservationObject
		if l.kube.clusterSSHPrivateJSON(ctx, http.MethodPost, initialJobPath+"?fieldValidation=Strict", want, &created) == nil {
			uid = clusterSSHStorageText(clusterSSHStorageMap(created, "metadata"), "uid")
			if !initialSQLJobMatches(created, want, uid) {
				return none, fmt.Errorf("initializer created identity: %w", clusterbootstrap.ErrMutationUnknown)
			}
		}
		obj, err = l.lookup(ctx, name)
		if err != nil || obj == nil {
			return none, fmt.Errorf("initializer create reply: %w", clusterbootstrap.ErrMutationUnknown)
		}
	}
	if uid == "" {
		uid = clusterSSHStorageText(clusterSSHStorageMap(obj, "metadata"), "uid")
	}
	var pod string
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		msg, seen, done, err := l.observe(ctx, req, uid, want, obj)
		if err != nil || pod != "" && seen != pod {
			return none, fmt.Errorf("initializer Job or Pod identity: %w", clusterbootstrap.ErrMutationUnknown)
		}
		pod = seen
		if done {
			current, err := l.route(ctx, req.Storage, req.Member)
			if err != nil || current != route || check(ctx) != nil || ctx.Err() != nil || !req.valid(time.Now()) {
				return none, fmt.Errorf("initializer postcondition: %w", clusterbootstrap.ErrMutationUnknown)
			}
			reply, err := decodeInitialSQLReply([]byte(msg), req)
			if err != nil {
				return none, fmt.Errorf("initializer receipt: %w", clusterbootstrap.ErrMutationUnknown)
			}
			return reply, nil
		}
		select {
		case <-ctx.Done():
			return none, fmt.Errorf("initializer receipt deadline: %w", clusterbootstrap.ErrMutationUnknown)
		case <-tick.C:
		}
		obj, err = l.lookup(ctx, name)
		if err != nil || obj == nil {
			return none, fmt.Errorf("initializer readback: %w", clusterbootstrap.ErrMutationUnknown)
		}
	}
}

func (l initialSQLLauncher) observe(ctx context.Context, req initialSQLRequest, uid string, want, obj map[string]any) (string, string, bool, error) {
	fail := func() (string, string, bool, error) { return "", "", false, errInitialNative }
	s := clusterSSHStorageMap(obj, "status")
	if !initialSQLJobMatches(obj, want, uid) || !validSourceConditions(s) ||
		!clusterNativeObservationFieldNames(s, "active", "failed", "succeeded", "terminating", "ready", "uncountedTerminatedPods") ||
		!sourceCount(s["failed"], 0) || sourceConditionTrue(s, "Failed") || sourceConditionTrue(s, "FailureTarget") {
		return fail()
	}
	name := clusterSSHStorageText(clusterSSHStorageMap(want, "metadata"), "name")
	pods, err := l.pods(ctx, name)
	if err != nil {
		return fail()
	}
	complete := sourceConditionTrue(s, "Complete")
	if len(pods) == 0 && !complete {
		return "", "", false, nil
	}
	if len(pods) != 1 {
		return fail()
	}
	p := pods[0]
	id, ok := clusterSSHStorageMetadata(p, "v1", "Pod", "borealis")
	if !ok || clusterSSHStorageMap(clusterSSHStorageMap(p, "metadata"), "labels")["batch.kubernetes.io/job-name"] != name ||
		!initialSQLInventoryLabels(p, want) || !recoveryApplicationExactFields(p) || !initialSQLPodLocked(clusterSSHStorageMap(p, "spec")) {
		return fail()
	}
	msg, done, err := clusterSSHSourcePodMessage(p, want, req.Nonce, uid)
	if err != nil {
		return fail()
	}
	if !complete || !done {
		return "", id.UID, false, nil
	}
	if !sourceCount(s["succeeded"], 1) || !sourceCount(s["active"], 0) || !sourceCount(s["terminating"], 0) ||
		!sourceCount(s["ready"], 0) || len(clusterSSHStorageMap(s, "uncountedTerminatedPods")) != 0 || !initialCompletedPod(p) {
		return fail()
	}
	c, _ := anySlice(clusterSSHStorageMap(p, "status")["containerStatuses"])[0].(map[string]any)
	qualified := func(image string) string { return strings.TrimPrefix(image, "docker.io/") }
	cid := clusterSSHStorageText(c, "containerID")
	digest, ok := strings.CutPrefix(cid, "containerd://")
	if !ok || !validClusterSSHPreparationDigest(digest) || clusterSSHStorageMap(clusterSSHStorageMap(c, "state"), "terminated")["containerID"] != cid ||
		!maintenanceArtifactImageMatches(qualified(l.image), qualified(clusterSSHStorageText(c, "image")), qualified(clusterSSHStorageText(c, "imageID"))) {
		return fail()
	}
	return msg, id.UID, true, nil
}
