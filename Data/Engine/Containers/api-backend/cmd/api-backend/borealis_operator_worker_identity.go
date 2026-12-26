package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

const workerIdentityAudience = "borealis-site-worker-vip"

type workerIdentityReview struct {
	Token  string `json:"token"`
	Site   int64  `json:"site_id"`
	PodUID string `json:"pod_uid"`
}

func (r workerIdentityReview) validTokenWindow(now int64) bool {
	return r.tokenExpiry(now) > 0
}

func (r workerIdentityReview) tokenExpiry(now int64) int64 {
	if len(r.Token) > 16384 {
		return 0
	}
	parts := strings.Split(r.Token, ".")
	if len(parts) != 3 || parts[0] == "" || parts[2] == "" {
		return 0
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct {
		Audience []string `json:"aud"`
		Issued   int64    `json:"iat"`
		Expires  int64    `json:"exp"`
	}
	if err != nil || json.Unmarshal(payload, &claims) != nil || !slices.Equal(claims.Audience, []string{workerIdentityAudience}) ||
		claims.Issued <= 0 || claims.Issued > now || claims.Expires <= now || claims.Expires-claims.Issued > 600 {
		return 0
	}
	return claims.Expires
}

// The caller supplies the Pod UID from its current placement. Kubernetes checks
// the signature and revocation. A separate Pod read catches a terminating worker
// even during the API server's bound-token deletion grace interval.
func (o *borealisOperator) verifySiteWorkerIdentity(ctx context.Context, params map[string]any) (map[string]any, int, error) {
	if sealed, ok := params["sealed"].(string); ok && len(params) == 1 {
		return o.sealedWorkerReview(ctx, sealed)
	}
	var req workerIdentityReview
	if !clusterWorkerRoutesEnabled() || o.namespace != "borealis" {
		return nil, http.StatusConflict, errors.New("cluster worker verification unavailable")
	}
	if decodeBorealisOperatorParams(params, &req) != nil || req.Site < 1 || !vipScopeUUID(req.PodUID) || !req.validTokenWindow(time.Now().Unix()) {
		return nil, http.StatusBadRequest, errors.New("invalid worker identity request")
	}
	podName := siteWorkerPodNameForSite(req.Site)
	guid := schedulerK3sSiteWorkerGUID(req.Site)
	body := map[string]any{"apiVersion": "authentication.k8s.io/v1", "kind": "TokenReview", "spec": map[string]any{"audiences": []string{workerIdentityAudience}, "token": req.Token}}
	var review struct {
		Kind       string
		APIVersion string
		Status     struct {
			Audiences     []string
			Authenticated bool
			Error         string
			User          struct {
				Username string
				Extra    map[string][]string
			}
		}
	}
	if err := o.kube.clusterSSHPrivateJSON(ctx, http.MethodPost, "/apis/authentication.k8s.io/v1/tokenreviews", body, &review); err != nil {
		return nil, http.StatusServiceUnavailable, errors.New("worker identity review unavailable")
	}
	s := review.Status
	if review.Kind != "TokenReview" || review.APIVersion != "authentication.k8s.io/v1" || !s.Authenticated || s.Error != "" ||
		!slices.Equal(s.Audiences, []string{workerIdentityAudience}) || s.User.Username != "system:serviceaccount:borealis:default" ||
		!slices.Equal(s.User.Extra["authentication.kubernetes.io/pod-name"], []string{podName}) ||
		!slices.Equal(s.User.Extra["authentication.kubernetes.io/pod-uid"], []string{req.PodUID}) {
		return nil, http.StatusForbidden, errors.New("worker identity does not match placement")
	}
	var pod map[string]any
	if err := o.kube.clusterSSHPrivateJSON(ctx, http.MethodGet, "/api/v1/namespaces/borealis/pods/"+podName, nil, &pod); err != nil {
		return nil, http.StatusServiceUnavailable, errors.New("worker Pod lookup unavailable")
	}
	meta, spec, status := nestedMap(pod, "metadata"), nestedMap(pod, "spec"), nestedMap(pod, "status")
	labels := mapStringAny(meta["labels"])
	if pod["kind"] != "Pod" || pod["apiVersion"] != "v1" || meta["name"] != podName || meta["namespace"] != o.namespace || meta["uid"] != req.PodUID ||
		meta["deletionTimestamp"] != nil || spec["serviceAccountName"] != "default" || status["phase"] != "Running" || !clusterSSHCustodyPodReady(status) ||
		labels["app.kubernetes.io/managed-by"] != "borealis-operator" || labels["app.kubernetes.io/name"] != "site-worker" ||
		labels["app.kubernetes.io/part-of"] != "borealis" || labels["borealis.io/site-id"] != strconv.FormatInt(req.Site, 10) || labels["borealis.io/worker-guid"] != guid ||
		!req.validTokenWindow(time.Now().Unix()) {
		return nil, http.StatusForbidden, errors.New("assigned worker Pod is no longer serving")
	}
	return map[string]any{"site_id": req.Site, "worker_guid": guid, "pod_uid": req.PodUID}, http.StatusOK, nil
}
