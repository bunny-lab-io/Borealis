package main

import (
	"net/http"
	"strings"
	"sync"
	"time"
)

// One source snapshot only. Keep query selectors distinct, including pages.
// Never export request paths, selectors, credentials or response content.
type pairSourceRequests struct {
	http.RoundTripper
	mu                                        sync.Mutex
	reads                                     map[string]struct{}
	gets, lists, watches, pages, posts, other int
	headers                                   time.Duration
}

func (c *pairSourceRequests) RoundTrip(req *http.Request) (*http.Response, error) {
	start := time.Now()
	resp, err := c.RoundTripper.RoundTrip(req)
	elapsed := time.Since(start)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.headers += elapsed
	switch req.Method {
	case http.MethodGet:
		q := req.URL.Query()
		if q.Get("continue") != "" {
			c.pages++
		}
		switch {
		case q.Get("watch") == "true" || q.Get("watch") == "1":
			c.watches++
		// Only collection routes supported by the paired source client.
		case req.URL.Path == "/api/v1/nodes", req.URL.Path == clusterSSHStorageClaimsPath,
			strings.HasSuffix(req.URL.Path, "/pods"), strings.HasSuffix(req.URL.Path, "/replicas"):
			c.lists++
		default:
			c.gets++
		}
		if c.reads == nil {
			c.reads = make(map[string]struct{})
		}
		c.reads[req.URL.RequestURI()] = struct{}{}
	case http.MethodPost:
		c.posts++
	default:
		c.other++
	}
	return resp, err
}
