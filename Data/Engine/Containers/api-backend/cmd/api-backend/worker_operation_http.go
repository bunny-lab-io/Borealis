package main

import (
	"fmt"
	"net/http"
)

func doWorkerOperationRequest(auth *authService, route *agentWorkerRoute, req *http.Request) (*http.Response, error) {
	// A redirect can follow accepted work. It cannot authorize a second dispatch
	// or forward the internal caller's token to a different route.
	client := *http.DefaultClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := sendApplicationRequest(&client, req, auth, route)
	if err == nil && resp.StatusCode >= 300 && resp.StatusCode < 400 {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("site-worker redirect denied")
	}
	return resp, err
}

// Do not replay the authenticated packet on a redirect, or reuse the body
// after a lost reply. An ambiguous transport result is not a fresh dispatch.
func sendApplicationRequest(client *http.Client, req *http.Request, auth *authService, route *agentWorkerRoute) (*http.Response, error) {
	private, err := verifyProtectedSend(req.Context(), auth, route)
	if err != nil || private && route != nil && req.URL.String() != workerInternalURL(route, req.URL.RequestURI()) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errExpansionHeld
	}
	if !private {
		return client.Do(req)
	}
	fixed := *client
	fixed.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req.GetBody = nil
	return fixed.Do(req)
}
