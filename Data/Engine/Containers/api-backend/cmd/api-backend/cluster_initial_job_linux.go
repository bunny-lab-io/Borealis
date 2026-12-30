package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Keep the existing one-attempt source Job and local socket custody. The only
// new selector invokes a fixed bootstrap RPC, with a public request digest.
func (a initialAuthority) job(q clusterbootstrap.InitialRequest, image string) (string, map[string]any) {
	name := "borealis-source-" + strings.ReplaceAll(q.Nonce, "-", "")
	manifest := clusterSSHSourceJobManifest(name, q.Nonce, image, a.Member.Name, a.Seed.OperationID)
	c := anySlice(nestedMap(nestedMap(nestedMap(manifest, "spec"), "template"), "spec")["containers"])[0].(map[string]any)
	c["command"] = []string{"/usr/local/bin/borealis-node-manager", "initial-controller-client"}
	c["args"] = []string{q.Nonce, expansionWire(q)}
	return name, manifest
}

type initialJob struct {
	stage    map[string]any
	pod      map[string]any
	message  string
	complete bool
	client   clusterbootstrap.InitialCaller
}

const initialJobPath = "/apis/batch/v1/namespaces/borealis/jobs"

func readInitialJob(ctx context.Context, k *kubernetesAPIClient, want map[string]any, nonce, jobUID string) (initialJob, error) {
	var o initialJob
	name, _ := nestedMap(want, "metadata")["name"].(string)
	var job map[string]any
	if k.preparedMembershipJobJSON(ctx, http.MethodGet, initialJobPath+"/"+name, nil, &job) != nil || !validClusterSSHSourceJob(job, want, jobUID) {
		return o, errBootstrapPassive
	}
	status := nestedMap(job, "status")
	if !validSourceConditions(status) || !sourceCount(status["failed"], 0) || sourceConditionTrue(status, "Failed") || sourceConditionTrue(status, "FailureTarget") {
		return o, errBootstrapPassive
	}
	var pods clusterSSHJobPods
	path := "/api/v1/namespaces/borealis/pods?labelSelector=" + url.QueryEscape("batch.kubernetes.io/controller-uid="+jobUID)
	if k.preparedMembershipJobJSON(ctx, http.MethodGet, path, nil, &pods) != nil || len(pods) > 1 {
		return o, errBootstrapPassive
	}
	if len(pods) == 0 {
		return o, ctx.Err()
	}
	o.stage, o.pod = status, pods[0]
	o.client = clusterbootstrap.InitialCaller{Job: jobUID, Pod: clusterSSHStorageText(nestedMap(o.pod, "metadata"), "uid")}
	msg, done, err := clusterSSHSourcePodMessage(o.pod, want, nonce, jobUID)
	o.message = msg
	o.complete = done && sourceConditionTrue(status, "Complete") && sourceCount(status["succeeded"], 1) && sourceCount(status["active"], 0)
	return o, err
}

// Never adopt a Job on a missing POST response. Uncertain claim or completion
// outcomes require another passive native read and SQL readback before progress.
func (a initialAuthority) dispatch(ctx context.Context, k *kubernetesAPIClient, q clusterbootstrap.InitialRequest, image string) (clusterbootstrap.InitialAnswer, error) {
	var none clusterbootstrap.InitialAnswer
	if !(clusterbootstrap.InitialWorkload{Role: "api-backend"}).ValidImage(image) || !a.valid() || !q.Valid(time.Now()) || q.Binding != initialDigest(a) || q.Node != a.Member.Name || q.Deployment != a.Deployment {
		return none, errBootstrapPassive
	}
	ctx, done := context.WithDeadline(ctx, time.UnixMilli(q.Expires))
	defer done()
	_, want := a.job(q, image)
	var job map[string]any
	if k.preparedMembershipJobJSON(ctx, http.MethodPost, initialJobPath, want, &job) != nil {
		return none, fmt.Errorf("initial authority create reply: %w", clusterbootstrap.ErrMutationUnknown)
	}
	uid := clusterSSHStorageText(nestedMap(job, "metadata"), "uid")
	if !vipScopeUUID(uid) || !validClusterSSHSourceJob(job, want, uid) {
		return none, fmt.Errorf("initial authority created identity: %w", clusterbootstrap.ErrMutationUnknown)
	}
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	var pod string
	for {
		o, err := readInitialJob(ctx, k, want, q.Nonce, uid)
		if err != nil || pod != "" && pod != o.client.Pod {
			return none, fmt.Errorf("initial authority readback: %w", clusterbootstrap.ErrMutationUnknown)
		}
		pod = o.client.Pod
		if o.complete {
			if ctx.Err() != nil {
				return none, fmt.Errorf("initial authority receipt timeout: %w", clusterbootstrap.ErrMutationUnknown)
			}
			return clusterbootstrap.ParseInitialAnswer([]byte(o.message), q, o.client)
		}
		select {
		case <-ctx.Done():
			return none, fmt.Errorf("initial authority cancelled: %w", clusterbootstrap.ErrMutationUnknown)
		case <-tick.C:
		}
	}
}

func (a initialAuthority) peerJob(ctx context.Context, k *kubernetesAPIClient, q clusterbootstrap.InitialRequest, who clusterbootstrap.InitialCaller, container, imageRef string, initial bool) error {
	_, want := a.job(q, imageRef)
	// Pod status can lag the first RPC. Wait only on an unambiguous
	// pre-execution observation, never after acquiring custody.
	for delay := 100 * time.Millisecond; ; delay *= 2 {
		o, err := readInitialJob(ctx, k, want, q.Nonce, who.Job)
		if err != nil || o.complete || o.message != "" || o.pod != nil && o.client != who {
			return errBootstrapPassive
		}
		status := nestedMap(o.pod, "status")
		if initial && delay <= 800*time.Millisecond && (o.pod == nil || status["phase"] == "Pending" || status["phase"] == "Running" && sourceCount(o.stage["active"], 0)) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
				continue
			}
		}
		states := anySlice(status["containerStatuses"])
		if !sourceCount(o.stage["active"], 1) || status["phase"] != "Running" || len(states) != 1 {
			return errBootstrapPassive
		}
		c, _ := states[0].(map[string]any)
		_, started := time.Parse(time.RFC3339Nano, clusterSSHStorageText(nestedMap(nestedMap(c, "state"), "running"), "startedAt"))
		image := func(key string) string { return strings.TrimPrefix(clusterSSHStorageText(c, key), "docker.io/") }
		if c["containerID"] != "containerd://"+container || started != nil ||
			!maintenanceArtifactImageMatches(strings.TrimPrefix(imageRef, "docker.io/"), image("image"), image("imageID")) {
			return errBootstrapPassive
		}
		return ctx.Err()
	}
}
