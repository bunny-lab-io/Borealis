package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

const protectedControllerPath = "/internal/cluster/protected-observation"

// Local key availability can veto readiness. It cannot confer authority.
// The receiver independently binds it to the deployed API, transport peer,
// process, revision, installation and mounted public identity.
type coldAPIStatus struct {
	node string
	last atomic.Pointer[apiPresence]
}

// Replies can arrive out of order on independent connections. A delayed
// positive report cannot replace a newer veto. Locked wins a timestamp tie.
func (s *coldAPIStatus) record(q protectedObservationRequest, address string) {
	// Every peer can receive the broadcast. Only the local member supplies
	// this controller's readiness input. A liveness probe has no key report.
	if !q.KeyReported || s.node == "" || q.Target.Node != s.node {
		return
	}
	next := &apiPresence{q, address}
	for {
		old := s.last.Load()
		if old != nil && (old.q.Expires > q.Expires || old.q.Expires == q.Expires && !old.q.Wire.Bound()) {
			return
		}
		if s.last.CompareAndSwap(old, next) {
			return
		}
	}
}

type apiPresence struct {
	q       protectedObservationRequest
	address string
}
type localAPIKey struct {
	a    *goAegisService
	wire initialWireGuardBinding
}

var protectedAPIKey atomic.Pointer[localAPIKey]

func (k *localAPIKey) unlocked() bool {
	k.a.mu.RLock()
	defer k.a.mu.RUnlock()
	return len(k.a.key) == aegisKeyLength
}

func observeAPIKey(cfg gatewayConfig, a *goAegisService) func() {
	if cfg.protected == nil || a == nil {
		return func() {}
	}
	key := &localAPIKey{a, cfg.initialWireGuard}
	protectedAPIKey.Store(key)
	return func() { protectedAPIKey.CompareAndSwap(key, nil) }
}

type protectedObservationRequest struct {
	KeyReported                             bool
	Wire                                    initialWireGuardBinding
	Role, Challenge, Revision, Installation string
	Target                                  protectedLaunchTarget
	Expires                                 int64
}

// Observe the same controller sample in a different process. SQL still
// enforces the actual receipt, lease, transaction and installation lock.
// No private process pointer, K8s credential or execution token crosses.
type protectedObservation struct {
	PairReady                                              bool
	Settlement                                             bool
	Request                                                protectedObservationRequest
	Launch                                                 protectedLaunchProof
	Owner                                                  operationOwner
	Fence                                                  expansionFence
	Primary, Storage, History, Address, Policy, Continuity string
	// Older controllers omit access on maintenance and passive replies.
	Access                string `json:",omitempty"`
	Timeline              uint64
	Placements            [3][2]string
	Size, Renewal, Expiry int64
	Observed, Until       time.Time
}

func (q protectedObservationRequest) valid(p protectedLaunchProof, now time.Time) bool {
	return vipScopeUUID(q.Challenge) && q.Expires > now.UnixMilli() && q.Expires <= now.Add(clusterControllerLeaseRenewInterval).UnixMilli() &&
		p.matches(q.Role, q.Target, now) && q.Revision == p.Revision && q.Installation == p.Origin.Installation
}

func (c *clusterController) serveProtectedObservation(w http.ResponseWriter, r *http.Request) {
	if err := c.sendProtectedObservation(w, r); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
}

func (c *clusterController) sendProtectedObservation(w http.ResponseWriter, r *http.Request) error {
	if r.Method != "POST" || r.URL.Path != protectedControllerPath || r.URL.RawQuery != "" || r.Header.Get("Content-Type") != "application/octet-stream" {
		return errBootstrapPassive
	}
	secret := strings.TrimSpace(os.Getenv("BOREALIS_OPERATOR_SECRET"))
	req, err := clusterSSHSourceBrokerCipher(secret, "request")
	if err != nil {
		return err
	}
	var q protectedObservationRequest
	wire, err := io.ReadAll(io.LimitReader(r.Body, 16385))
	if err != nil || len(wire) > 16384 || openInternalObservation(req, protectedControllerPath, wire, &q) != nil || q.Expires <= time.Now().UnixMilli() {
		return errBootstrapPassive
	}
	ctx, cancel := context.WithDeadline(context.WithValue(r.Context(), protectedLaunchTarget{}, q.Target), time.UnixMilli(q.Expires))
	defer cancel()
	if q.Role == "api-backend" && c != nil && c.startup != nil && c.startup.apiStatus != nil && q.Expires <= time.Now().Add(clusterControllerLeaseRenewInterval).UnixMilli() && vipScopeUUID(q.Challenge) {
		if address, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && recoveryApplicationIP(address) && vipScopeUUID(q.Target.PodUID) {
			c.startup.apiStatus.record(q, address)
			// Never substitute the latest local key report for this caller.
			if q.KeyReported {
				ctx = context.WithValue(ctx, apiPresence{}, &apiPresence{q, address})
			}
		}
	}
	p, err := c.protectedLaunch(ctx, q.Role)
	if err != nil || !q.valid(p, time.Now()) {
		return errBootstrapPassive
	}
	reply := protectedObservation{Request: q, Launch: p}
	runner, ok := c.runner.(*kubernetesClusterStepRunner)
	if !ok || runner == nil || runner.protected == nil {
		return errBootstrapPassive
	}
	writer := runner.protected
	if !p.Setup && !p.Resume && p.Maintenance == nil && writer.runtime != nil {
		s := writer.runtime.latest.Load()
		g, err := writer.observedGrant(true)
		if err == nil && s != nil && s.grant == g && g.owner.Holder == p.Holder && g.owner.Generation == p.Generation && writer.origin == p.Origin && s.continuity != "" {
			reply.bind(s)
		}
	}
	a, err := clusterSSHSourceBrokerCipher(secret, "response")
	if err != nil {
		return err
	}
	out, err := sealInternalObservation(a, protectedControllerPath, reply)
	if err != nil || ctx.Err() != nil {
		return errBootstrapPassive
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(out)
	return nil
}

func (o *protectedObservation) bind(s *expansionSample) {
	g := s.grant
	l := g.lineup
	o.Settlement, o.PairReady, o.Access = s.settlement, s.pairReady, s.access
	o.Owner, o.Fence = g.owner, g.fence
	o.Primary, o.Storage, o.History, o.Timeline = l.primary.member, l.primary.storage, l.primary.history, l.primary.timeline
	for i, p := range l.placements {
		o.Placements[i] = [2]string{p.member, p.storage}
	}
	o.Size, o.Renewal, o.Expiry = s.size, s.renewal, s.expiry
	o.Observed, o.Until, o.Address, o.Policy, o.Continuity = s.observed, s.until, s.address, s.policy, s.continuity
}

func (o protectedObservation) adopt(w *expansionWriter, previous *expansionSample, now time.Time) error {
	p, f := o.Launch, o.Fence
	if w == nil || w.runtime == nil || p.Setup || p.Resume || p.Maintenance != nil || p.Origin != w.origin || !o.Request.valid(p, now) || o.Owner.Holder != p.Holder || o.Owner.Generation != p.Generation ||
		f.Closed || f.Installation != p.Origin.Installation || f.Database != p.Origin.Database || f.System != p.Origin.System || f.Projection != p.Origin.Projection ||
		(o.Size != 1 && o.Size != 3) || (o.Size == 1 && f != p.Origin) || (o.Size == 3 && (f.Epoch <= p.Origin.Epoch || !vipScopeUUID(f.Operation))) ||
		o.Continuity == "" || o.Timeline == 0 || o.Primary == "" || o.Storage == "" || o.History == "" || o.Address == "" ||
		o.Renewal <= 0 || o.Expiry < o.Until.Unix() || o.Observed.After(now) || !now.Before(o.Until) || o.Until.After(o.Observed.Add(clusterControllerLeaseRenewInterval)) {
		return errExpansionHeld
	}
	l := expansionLineup{primary: expansionPrimary{o.Primary, o.Storage, o.History, f.System, o.Timeline}}
	for i, item := range o.Placements {
		l.placements[i].member, l.placements[i].storage = item[0], item[1]
	}
	end := o.Until
	if p.Until.Before(end) {
		end = p.Until
	}
	s := expansionSample{grant: expansionGrant{owner: o.Owner, fence: f, until: end, lineup: l, scope: new(byte)}, observed: o.Observed, until: end,
		address: o.Address, access: o.Access, policy: o.Policy, size: o.Size, renewal: o.Renewal, expiry: o.Expiry, continuity: o.Continuity, settlement: o.Settlement, pairReady: o.PairReady && !o.Settlement && o.Size == 1 && len(validateClusterIP("cluster_vip", o.Access)) == 0}
	if s.continues(previous, now) && previous.continuity == s.continuity {
		s.grant.scope = previous.grant.scope
	}
	if !w.runtime.latest.CompareAndSwap(previous, &s) {
		return errExpansionHeld
	}
	return nil
}

func readProtectedLaunch(ctx context.Context, role string) (protectedLaunchProof, error) {
	client, err := newClusterSSHSourceBrokerClientWithTimeout(clusterControllerLeaseRenewInterval)
	if err != nil {
		return protectedLaunchProof{}, errBootstrapPassive
	}
	o, err := client.protectedObservation(ctx, role)
	return o.Launch, err
}

func (c *clusterSSHSourceBrokerClient) protectedObservation(ctx context.Context, role string) (protectedObservation, error) {
	var none protectedObservation
	expires := time.Now().Add(clusterControllerLeaseRenewInterval / 2)
	ctx, cancel := context.WithDeadline(ctx, expires)
	defer cancel()
	id, err := newUUID()
	if err != nil {
		return none, errBootstrapPassive
	}
	q := protectedObservationRequest{Role: role, Challenge: strings.ToLower(id), Expires: expires.UnixMilli(),
		Revision: os.Getenv("BOREALIS_ENGINE_SOURCE_SHA"), Installation: os.Getenv("BOREALIS_INSTALLATION_ID"),
		Target: protectedLaunchTarget{os.Getenv("BOREALIS_ENGINE_POD_NAME"), os.Getenv("BOREALIS_ENGINE_POD_UID"), os.Getenv("BOREALIS_ENGINE_NODE_NAME")}}
	if role == "api-backend" {
		if current := protectedAPIKey.Load(); current != nil && current.wire.Bound() {
			q.KeyReported = true
			if current.unlocked() {
				q.Wire = current.wire
			}
		}
	}
	wire, err := sealInternalObservation(c.requestCipher, protectedControllerPath, q)
	if err != nil {
		return none, errBootstrapPassive
	}
	peers, err := c.peers(ctx)
	if err != nil || len(peers) > 3 {
		return none, errBootstrapPassive
	}
	client := *c.httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	// A previously reachable replica may no longer be responding. All reads
	// share one deadline and no controller may proxy a request to another.
	results := make(chan protectedObservation, len(peers))
	for _, peer := range peers {
		go func() {
			var o protectedObservation
			defer func() { results <- o }()
			req, err := http.NewRequestWithContext(ctx, "POST", peer+protectedControllerPath, bytes.NewReader(wire))
			if err != nil {
				return
			}
			req.Header.Set("Content-Type", "application/octet-stream")
			resp, err := client.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != 200 {
				return
			}
			data, err := io.ReadAll(io.LimitReader(resp.Body, 16385))
			if err != nil || len(data) > 16384 || openInternalObservation(c.responseCipher, protectedControllerPath, data, &o) != nil {
				o = none
			}
		}()
	}
	for range peers {
		select {
		case o := <-results:
			if o.Request == q && q.valid(o.Launch, time.Now()) && ctx.Err() == nil {
				return o, nil
			}
		case <-ctx.Done():
			return none, errBootstrapPassive
		}
	}
	return none, errBootstrapPassive
}

func (w *expansionWriter) followReply(ctx context.Context, launch protectedLaunchProof, previous *expansionSample, o protectedObservation, err error) {
	last := &w.runtime.passive
	valid := err == nil && ctx.Err() == nil && launch.sameProcess(o.Launch)
	// A restarted controller can establish passive readiness independently of
	// a serving grant. Retain only this process's authenticated, unlocked
	// report and the corresponding unexpired resume response.
	maintenance := launch.Maintenance != nil && sameMaintenance(launch.Maintenance, o.Launch.Maintenance)
	resume := o.Launch.Resume && o.Launch.Maintenance == nil && o.Launch.pendingValid() &&
		o.Request.KeyReported && o.Request.Wire == launch.WireGuard && o.Request.valid(o.Launch, time.Now())
	if valid && (maintenance || resume) {
		last.Store(&o.Launch)
	} else {
		last.Store(nil)
	}
	if !valid || o.adopt(w, previous, time.Now()) != nil {
		w.runtime.latest.CompareAndSwap(previous, &expansionSample{until: time.Now()})
	}
}

func (w *expansionWriter) followProtectedController(ctx context.Context, launch protectedLaunchProof) error {
	if w == nil || w.runtime == nil {
		return errExpansionHeld
	}
	defer w.runtime.revoke()
	defer w.runtime.passive.Store(nil)
	c, err := newClusterSSHSourceBrokerClientWithTimeout(clusterControllerLeaseRenewInterval)
	if err != nil {
		return errBootstrapPassive
	}
	t := time.NewTicker(clusterControllerLeaseRenewInterval / 3)
	defer t.Stop()
	for ctx.Err() == nil {
		previous := w.runtime.latest.Load()
		o, err := c.protectedObservation(ctx, launch.Role)
		w.followReply(ctx, launch, previous, o, err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
	return ctx.Err()
}
