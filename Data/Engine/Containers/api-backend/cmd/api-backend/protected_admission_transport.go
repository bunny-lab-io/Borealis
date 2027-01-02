package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path"
	"strings"
	"sync/atomic"
)

// The protected runtime controller owns one submission lane. Installer creation
// and initial seal use their distinct, pre-handoff client. This transport only
// constrains this process. It cannot replace deployment admission policy.
type protectedControlHTTP struct {
	downstream http.RoundTripper
	origin     expansionFence
}
type protectedControlKey struct{}
type protectedControlRequest struct {
	origin expansionFence
	route  string
	body   string
	sent   atomic.Bool
}

func (g protectedControlHTTP) RoundTrip(r *http.Request) (*http.Response, error) {
	route := path.Clean(r.URL.Path)
	if r.Method != http.MethodGet && r.Method != http.MethodHead &&
		(strings.Contains(route+"/", "/borealisclusters/") || (strings.HasPrefix(route, "/apis/postgresql.cnpg.io/") && strings.Contains(route+"/", "/clusters/"))) {
		p, _ := r.Context().Value(protectedControlKey{}).(*protectedControlRequest)
		if r.Body == nil || r.Context().Err() != nil {
			return nil, errExpansionHeld
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 256<<10+1))
		closeErr := r.Body.Close()
		if err != nil || closeErr != nil || p == nil || p.origin != g.origin || p.route != route || r.URL.Path != route || r.URL.RawQuery != "" || r.Method != http.MethodPatch ||
			r.Header.Get("Content-Type") != "application/merge-patch+json" || len(raw) > 256<<10 || p.body != string(raw) || !p.sent.CompareAndSwap(false, true) {
			return nil, errExpansionHeld
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
	}
	return g.downstream.RoundTrip(r)
}

// Bind one already-validated conditional body. A generic client cannot submit
// a different patch, refresh the permit or follow it into another target.
func (k *kubernetesAPIClient) protectedPatch(ctx context.Context, f expansionFence, route string, patch map[string]any, out any) error {
	return k.submitProtectedCAS(ctx, f, route, patch, out, nil)
}

func (k *kubernetesAPIClient) submitProtectedCAS(ctx context.Context, f expansionFence, route string, patch map[string]any, out any, admitted *clusterControllerState) error {
	meta := nestedMap(patch, "metadata")
	if !vipScopeUUID(f.Projection) || !vipScopeUUID(f.Database) || f.Database == f.Projection || cleanText(meta["resourceVersion"]) == "" {
		return errExpansionHeld
	}
	switch {
	case admitted != nil && admitted.ActiveSize == 1:
		if route != expansionProjection || admitted.ClusterID != f.Installation || admitted.DesiredSize != 1 || !vipScopeUUID(admitted.ActiveOperation) ||
			!clusterSnapshotReleaseRE.MatchString(admitted.BaselineRelease) || !clusterControllerSHARegex.MatchString(admitted.BaselineSHA) ||
			meta["uid"] != f.Projection || len(meta) != 2 || len(patch) != 2 || !sourceJSONEqual(patch["spec"], privateReleaseFields(*admitted)) {
			return errExpansionHeld
		}
	case admitted != nil:
		vip := admitted.EdgeVIP
		if route != expansionProjection || admitted.ClusterID != f.Installation || admitted.ActiveSize != 3 || admitted.DesiredSize != 3 ||
			len(validateClusterIP("cluster_vip", vip)) != 0 || admitted.ControlPlaneVIP != vip || !vipScopeUUID(admitted.ActiveOperation) ||
			meta["uid"] != f.Projection || len(meta) != 2 || len(patch) != 2 || !sourceJSONEqual(patch["spec"], admittedProjectionFields(vip)) {
			return errExpansionHeld
		}
	case route == expansionProjection+"/status":
		if len(patch) != 2 || len(meta) != 2 || meta["uid"] != f.Projection || patch["status"] == nil {
			return errExpansionHeld
		}
	case route == expansionProjection || route == clusterSSHStoragePostgresPath:
		uid := f.Projection
		if route == clusterSSHStoragePostgresPath {
			uid = f.Database
		}
		stamp := expansionAnnotation(patch, expansionReceiptKey)
		raw, invalidate := strings.CutPrefix(stamp, "invalidated:")
		var m expansionMutation
		if len(raw) > 4096 || json.Unmarshal([]byte(raw), &m) != nil || !m.boundTo(f) || m.Target.UID != uid || m.Target.Revision == "" || m.Before == "" ||
			(m.Action == "protect replicas") != (route == clusterSSHStoragePostgresPath) || !textInSet(m.Action, "open quorum", "close quorum", "reclose quorum", "protect replicas", checkpointWAL) ||
			!m.validWALAction() {
			return errExpansionHeld
		}
		wanted := m.patch(invalidate)
		if invalidate {
			clusterSSHStorageMap(wanted, "metadata")["resourceVersion"] = meta["resourceVersion"]
		}
		if expansionWire(patch) != expansionWire(wanted) {
			return errExpansionHeld
		}
	default:
		return errExpansionHeld
	}
	p := &protectedControlRequest{origin: f, route: route, body: expansionWire(patch)}
	return k.clusterSSHPrivateJSON(context.WithValue(ctx, protectedControlKey{}, p), http.MethodPatch, route, patch, out)
}
