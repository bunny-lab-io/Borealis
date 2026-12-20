package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPairSourceRequestAccounting(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer server.Close()
	c := &pairSourceRequests{RoundTripper: http.DefaultTransport}
	client := &http.Client{Transport: c}
	for _, path := range []string{"/api/v1/nodes", "/api/v1/nodes", clusterSSHStorageClaimsPath, "/x/pods?labelSelector=a", "/x/replicas?limit=64&continue=b", "/x/pods?watch=true", "/x/volumes/v", "/x/jobs/j", "/x/jobs"} {
		method := http.MethodGet
		if path == "/x/jobs" {
			method = http.MethodPost
		}
		req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 503 {
			t.Fatal("transport changed response")
		}
	}
	if c.gets != 2 || c.lists != 5 || c.pages != 1 || c.watches != 1 || c.posts != 1 || c.other != 0 || len(c.reads) != 7 {
		t.Fatal("request count drift")
	}
}
