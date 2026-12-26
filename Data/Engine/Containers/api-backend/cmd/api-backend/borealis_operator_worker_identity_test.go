package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func workerIdentityKubeFixture(t *testing.T, site int64, uid, token, mode string) *httptest.Server {
	t.Helper()
	name, guid := siteWorkerPodNameForSite(site), schedulerK3sSiteWorkerGUID(site)
	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer operator-fixture" {
			t.Error("missing Operator authentication")
		}
		switch r.URL.Path {
		case "/apis/authentication.k8s.io/v1/tokenreviews":
			var body struct {
				Spec struct {
					Token     string
					Audiences []string
				}
			}
			if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&body) != nil || body.Spec.Token != token || !slices.Equal(body.Spec.Audiences, []string{workerIdentityAudience}) {
				t.Error("unexpected review target")
			}
			if mode == "redirect" {
				http.Redirect(w, r, "/unrelated", 307)
				return
			}
			user, podUID, audience := "system:serviceaccount:borealis:default", uid, workerIdentityAudience
			if mode == "different account" {
				user = "system:serviceaccount:borealis:borealis-operator"
			}
			if mode == "different pod" {
				podUID = newClusterUUID()
			}
			if mode == "wrong audience" {
				audience = "other"
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": "authentication.k8s.io/v1", "kind": "TokenReview", "status": map[string]any{"authenticated": mode != "unverified", "audiences": []string{audience}, "user": map[string]any{"username": user, "extra": map[string]any{"authentication.kubernetes.io/pod-uid": []string{podUID}, "authentication.kubernetes.io/pod-name": []string{name}}}}})
		case "/api/v1/namespaces/borealis/pods/" + name:
			if r.Method != "GET" {
				t.Error("unexpected Pod mutation")
				return
			}
			labels := map[string]string{"app.kubernetes.io/name": "site-worker", "app.kubernetes.io/part-of": "borealis", "app.kubernetes.io/managed-by": "borealis-operator", "borealis.io/site-id": strconv.FormatInt(site, 10), "borealis.io/worker-guid": guid}
			meta := map[string]any{"namespace": "borealis", "name": name, "uid": uid, "labels": labels}
			if mode == "replaced" {
				meta["uid"] = newClusterUUID()
			}
			if mode == "terminating" {
				meta["deletionTimestamp"] = "2026-12-12T00:00:00Z"
			}
			if mode == "wrong labels" {
				labels["borealis.io/site-id"] = "22"
			}
			ready := "True"
			if mode == "not ready" {
				ready = "False"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "Pod", "apiVersion": "v1", "metadata": meta, "spec": map[string]string{"serviceAccountName": "default"}, "status": map[string]any{"phase": "Running", "conditions": []any{map[string]string{"type": "Ready", "status": ready}}}})
		default:
			t.Error("unexpected Kubernetes path")
			http.NotFound(w, r)
		}
	}))
}

func TestOperatorVerifiesAssignedWorkerIdentity(t *testing.T) {
	t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "1")
	uid := newClusterUUID()
	const site = 18
	guid := schedulerK3sSiteWorkerGUID(site)
	for _, mode := range []string{"serving", "wrong audience", "different account", "different pod", "replaced", "terminating", "wrong labels", "not ready", "unverified", "expired", "long-lived", "extra field", "redirect", "unauthenticated", "standalone"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Now().Unix()
			issued, expires := now-5, now+595
			if mode == "expired" {
				issued, expires = now-601, now-1
			}
			if mode == "long-lived" {
				expires = now + 700
			}
			claims, _ := json.Marshal(map[string]any{"aud": []string{workerIdentityAudience}, "iat": issued, "exp": expires})
			token := "fixture." + base64.RawURLEncoding.EncodeToString(claims) + ".fixture"
			server := workerIdentityKubeFixture(t, site, uid, token, mode)
			defer server.Close()
			operator := borealisOperator{secret: []byte(strings.Repeat("fixture-", 8)), namespace: "borealis", kube: &kubernetesAPIClient{baseURL: server.URL, token: "operator-fixture", httpClient: server.Client()}}
			if mode == "serving" || mode == "terminating" || mode == "wrong audience" {
				bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					raw, err := io.ReadAll(r.Body)
					if err != nil || bytes.Contains(raw, []byte(token)) {
						t.Error("worker bearer exposed on Operator transport")
						return
					}
					r.Body = io.NopCloser(bytes.NewReader(raw))
					operator.handler().ServeHTTP(w, r)
				}))
				defer bridge.Close()
				t.Setenv("BOREALIS_OPERATOR_SECRET", string(operator.secret))
				t.Setenv("BOREALIS_OPERATOR_BASE_URL", bridge.URL)
				err := verifyResultReporter(t.Context(), workerIdentityReview{Site: site, PodUID: uid, Token: token})
				if (err == nil) != (mode == "serving") {
					t.Fatalf("sealed identity review %s: %v", mode, err)
				}
			}
			params := map[string]any{"site_id": site, "pod_uid": uid, "token": token}
			if mode == "extra field" {
				params["path"] = "/unrelated"
			}
			raw, err := json.Marshal(borealisOperatorCommandRequest{Verb: "VerifySiteWorkerIdentity", Params: params})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/command", bytes.NewReader(raw))
			if mode != "unauthenticated" {
				req.Header.Set(borealisOperatorTokenHeader, goBorealisOperatorToken(operator.secret))
			}
			if mode == "standalone" {
				t.Setenv("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", "0")
			}
			resp := httptest.NewRecorder()
			operator.handler().ServeHTTP(resp, req)
			var payload struct {
				OK     bool
				Result struct {
					Site   int64  `json:"site_id"`
					Worker string `json:"worker_guid"`
					Pod    string `json:"pod_uid"`
				}
			}
			if err := json.Unmarshal(resp.Body.Bytes(), &payload); err != nil {
				t.Fatal(err)
			}
			if mode == "serving" {
				if !payload.OK || resp.Code != http.StatusOK || payload.Result.Pod != uid || payload.Result.Worker != guid || payload.Result.Site != site {
					t.Fatal("expected verified worker identity", resp.Code)
				}
			} else if payload.OK || resp.Code < 400 || payload.Result.Pod != "" {
				t.Fatal("invalid verification succeeded")
			}
			if strings.Contains(resp.Body.String(), token) {
				t.Error("review credential disclosed")
			}
		})
	}
}
