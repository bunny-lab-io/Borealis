package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// The existing SQL scheduler lease and Starting row own the effect. The
// operator can only consume a bound launch for the immutable per-site name.
// A successful HTTP response never publishes a route.
type protectedSpawn struct {
	Fence                                 expansionFence
	Controller                            operationOwner
	Leader, Continuity, Challenge, Digest string
	Until                                 int64
}
type protectedSpawnContext struct{}
type protectedReservationContext struct{}

const protectedSpawnHeader = "X-Borealis-Worker-Launch"

func (m *goSchedulerManager) canSpawn(ctx context.Context) bool {
	if m.store == nil || m.store.db == nil || m.cfg.protected == nil || !clusterWorkerRoutesEnabled() {
		return false
	}
	d, ok := m.store.db.Driver().(protectedDriver)
	_, err := m.cfg.protected.currentRuntimeGrant()
	return ok && d.runtime == m.cfg.protected.runtime && err == nil && ctx.Value(schedulerOwnerContextKey{}) != nil
}

func (m *goSchedulerManager) launchWorker(ctx context.Context, c *borealisOperatorClient, req borealisOperatorLaunchSiteWorkerRequest) (map[string]any, error) {
	if m.cfg.protected == nil {
		return c.launchSiteWorker(ctx, req)
	}
	if !m.canSpawn(ctx) || req.SiteID <= 0 || req.WorkerGUID != schedulerK3sSiteWorkerGUID(req.SiteID) || c == nil || c.httpClient == nil || c.token == "" ||
		req.ImageRef != schedulerDesiredSiteWorkerImage() || !borealisOperatorImmutableImageRefPattern.MatchString(req.ImageRef) || req.RemoteOpsPort <= 0 || req.RemoteDesktopPort <= 0 {
		return nil, errExpansionHeld
	}
	// Hold the shared drain fence and exact scheduler leadership through the
	// reservation commit. No durable Starting row before request construction.
	tx, err := m.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer rollbackQuietly(tx)
	leader, err := requireSchedulerLeadership(ctx, tx)
	if err != nil {
		return nil, err
	}
	var until time.Time
	if err = tx.QueryRowContext(ctx, "SELECT to_timestamp(expires_at) FROM engine.cluster_application_leases WHERE name='scheduler-leader' AND holder=$1 AND to_timestamp(expires_at)>clock_timestamp()", leader).Scan(&until); err != nil {
		return nil, errExpansionHeld
	}
	s := m.cfg.protected.runtime.latest.Load()
	g, err := m.cfg.protected.currentRuntimeGrant()
	if err != nil || s == nil || g != s.grant || s.continuity == "" {
		return nil, errExpansionHeld
	}
	if g.until.Before(until) {
		until = g.until
	}
	id, err := newUUID()
	if err != nil {
		return nil, errExpansionHeld
	}
	permit := protectedSpawn{Fence: g.fence, Controller: g.owner, Leader: leader, Continuity: s.continuity, Challenge: strings.ToLower(id), Until: until.UnixMilli()}
	call, cancel := context.WithDeadline(context.WithValue(ctx, protectedSpawnContext{}, permit), until)
	defer cancel()
	reserve := func() error {
		if call.Err() != nil || !time.Now().Before(until) {
			return errExpansionHeld
		}
		// The immutable per-site primary key serializes contenders. Never
		// overwrite historical ownership or reset an uncertain launch.
		if _, err := tx.ExecContext(call, schedulerRoutePublicationLock); err != nil {
			return err
		}
		var reserved string
		err := tx.QueryRowContext(call, `INSERT INTO engine.job_scheduler_workers
          (worker_guid,container_name,site_id,status,started_at,last_seen_at,current_lanes_json,claimed_count,task_links_json,created_at,updated_at)
          SELECT $1,$2,$3,'starting',$4,$4,'[]',0,'[]',$4,$4
          WHERE clock_timestamp()<$5 AND NOT EXISTS(SELECT FROM engine.job_scheduler_workers WHERE site_id=$3)
          AND NOT EXISTS(SELECT FROM engine.job_scheduler_worker_routes WHERE site_id=$3 OR worker_guid=$1)
          ON CONFLICT (worker_guid) DO NOTHING RETURNING worker_guid`, req.WorkerGUID, siteWorkerPodNameForSite(req.SiteID), req.SiteID, time.Now().Unix(), until).Scan(&reserved)
		if err != nil || reserved != req.WorkerGUID {
			return errExpansionHeld
		}
		return tx.Commit()
	}
	client := *c
	transport := *c.httpClient
	transport.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client.httpClient = &transport
	return client.launchSiteWorker(context.WithValue(call, protectedReservationContext{}, reserve), req)
}

func spawnDigest(command borealisOperatorCommandRequest) string {
	raw, err := json.Marshal(command)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
func bindWorkerLaunch(ctx context.Context, req *http.Request, cmd borealisOperatorCommandRequest) error {
	permit, ok := ctx.Value(protectedSpawnContext{}).(protectedSpawn)
	if !ok {
		return nil
	}
	permit.Digest = spawnDigest(cmd)
	a, err := workerReviewCipher([]byte(strings.TrimSpace(os.Getenv("BOREALIS_OPERATOR_SECRET"))))
	if err != nil || cmd.Verb != "LaunchSiteWorker" || permit.Digest == "" {
		return errExpansionHeld
	}
	wire, err := sealClusterSSHVIP(a, "worker-launch/v1", permit, 4096)
	if err != nil {
		return errExpansionHeld
	}
	reserve, ok := ctx.Value(protectedReservationContext{}).(func() error)
	if !ok || reserve == nil || req.URL == nil || req.URL.Host == "" || !textInSet(req.URL.Scheme, "http", "https") || req.Context().Err() != nil {
		return errExpansionHeld
	}
	req.GetBody = nil
	req.Header.Set(protectedSpawnHeader, base64.RawURLEncoding.EncodeToString(wire))
	// After commit the POST is admitted in-flight. Any lost response keeps
	// the reservation until independently verified native placement.
	return reserve()
}

func (o *borealisOperator) authorizeLaunch(r *http.Request, cmd borealisOperatorCommandRequest) (context.Context, error) {
	a, err := workerReviewCipher(o.secret)
	raw, decode := base64.RawURLEncoding.DecodeString(r.Header.Get(protectedSpawnHeader))
	var p protectedSpawn
	if err != nil || decode != nil || cmd.Verb != "LaunchSiteWorker" || openClusterSSHVIP(a, "worker-launch/v1", raw, &p, 4096) != nil ||
		!vipScopeUUID(p.Challenge) || p.Leader == "" || p.Digest == "" || p.Digest != spawnDigest(cmd) || !o.permitsSpawn(p) {
		return nil, errExpansionHeld
	}
	return context.WithValue(r.Context(), protectedSpawnContext{}, p), nil
}

func (o *borealisOperator) permitsSpawn(p protectedSpawn) bool {
	if o.protected == nil || o.protected.runtime == nil || p.Until <= time.Now().UnixMilli() {
		return false
	}
	s := o.protected.runtime.latest.Load()
	g, err := o.protected.currentRuntimeGrant()
	return err == nil && s != nil && s.grant == g && g.owner == p.Controller && p.Fence == g.fence && s.continuity != "" && s.continuity == p.Continuity && p.Until <= s.expiry*1000
}

func (o *borealisOperator) canSubmit(ctx context.Context) bool {
	if o.protected == nil {
		return true
	}
	p, ok := ctx.Value(protectedSpawnContext{}).(protectedSpawn)
	return ok && ctx.Err() == nil && o.permitsSpawn(p)
}

func (o *borealisOperator) protectedEdge() bool {
	if o.protected == nil || !clusterWorkerRoutesEnabled() || o.protected.origin.Installation != os.Getenv("BOREALIS_INSTALLATION_ID") || !vipScopeUUID(o.protected.origin.Installation) {
		return false
	}
	// The worker template references runtime configuration independently.
	// Never let that selector turn the single-key binding into envFrom.
	if protectedBuild && (envDefault("BOREALIS_SITE_WORKER_RUNTIME_SECRET_NAME", "") == initialAppSecret ||
		envDefault("BOREALIS_API_BACKEND_RUNTIME_SECRET_NAME", "") == initialAppSecret) {
		return false
	}
	address := os.Getenv("BOREALIS_CLUSTER_EDGE_VIP")
	direct := os.Getenv("BOREALIS_ENGINE_DIRECT_EDGE_IP")
	if (address == "") == (direct == "") {
		return false
	}
	if address == "" {
		address = direct
	}
	ip := net.ParseIP(address)
	return ip.To4() != nil && ip.String() == address && ip.IsGlobalUnicast() && len(validateClusterIP("edge", address)) == 0
}

// A Pod annotation can outlive its Service. Bind the existing native reads
// before allowing a protected operator to attach a routable Service summary.
func protectedServiceBindings(pods []map[string]any, inventory *operatorSiteWorkerInventory) map[string]string {
	verified := map[string]string{}
	if inventory == nil || inventory.Version != 1 {
		return verified
	}
	services := map[string]operatorSiteWorkerInventoryService{}
	for _, svc := range inventory.Services {
		guid := svc.Metadata.Labels["borealis.io/worker-guid"]
		if _, dup := services[guid]; dup {
			svc = operatorSiteWorkerInventoryService{}
		}
		services[guid] = svc
	}
	for _, pod := range pods {
		meta := clusterSSHStorageMap(pod, "metadata")
		labels, ok := operatorSiteWorkerInventoryStrings(meta["labels"])
		guid, site := labels["borealis.io/worker-guid"], labels["borealis.io/site-id"]
		id, err := strconv.ParseInt(site, 10, 64)
		if !ok || meta["namespace"] != "borealis" || meta["deletionTimestamp"] != nil || !vipScopeUUID(clusterSSHStorageText(meta, "uid")) || err != nil || id <= 0 || strconv.FormatInt(id, 10) != site || guid != schedulerK3sSiteWorkerGUID(id) || !clusterSSHCustodyWorkerLabels(labels) {
			continue
		}
		svc := services[guid]
		name := siteWorkerPodNameForSite(id)
		m := svc.Metadata
		if svc.Type != "ClusterIP" || svc.ClusterIP == nil || !net.ParseIP(*svc.ClusterIP).IsGlobalUnicast() ||
			m.Namespace != "borealis" || m.DeletionTimestamp != nil || m.HasOwnerReferences || !vipScopeUUID(m.UID) || m.UID == meta["uid"] ||
			m.Name != name || !clusterSSHCustodyWorkerLabels(m.Labels) || m.Labels["borealis.io/site-id"] != site ||
			!clusterSSHCustodyWorkerLabels(svc.Selector) || svc.Selector["borealis.io/worker-guid"] != guid || svc.Selector["borealis.io/site-id"] != site {
			continue
		}
		// The only supported additional selector is the active rotation revision.
		want := 7
		if rev, present := labels["borealis.io/redeploy-agent-revision"]; present {
			if !borealisOperatorKubernetesObjectNameAllowed(rev) || svc.Selector["borealis.io/redeploy-agent-revision"] != rev {
				continue
			}
			want++
		}
		annotations := clusterSSHStorageMap(meta, "annotations")
		ports, valid := clusterSSHCustodyPorts(clusterSSHStorageMap(pod, "spec"), svc)
		if len(svc.Selector) == want && valid && annotations["borealis.io/service-name"] == name &&
			annotations["borealis.io/remote-ops-host"] == *svc.ClusterIP && annotations["borealis.io/remote-ops-port"] == strconv.FormatInt(ports["remote-ops"], 10) &&
			annotations["borealis.io/remote-desktop-port"] == strconv.FormatInt(ports["remote-desktop"], 10) {
			verified[clusterSSHStorageText(meta, "uid")] = guid
		}
	}
	return verified
}

func protectedWorkerService(snapshot map[string]any, site int64, guid, host string) bool {
	svc := schedulerAnyMap(snapshot["service"])
	return guid != "" && host != "" && snapshot["network_mode"] == "cluster-ip" && snapshot["service_cluster_ip"] == host &&
		snapshot["service_name"] == siteWorkerPodNameForSite(site) && svc["name"] == snapshot["service_name"] &&
		svc["namespace"] == "borealis" && svc["worker_guid"] == guid && coerceInt64(svc["site_id"]) == site &&
		svc["cluster_ip"] == host && svc["service_type"] == "ClusterIP"
}

const initialAppSecret = "borealis-postgres-app"

// Only the fixed initializer and the protected Site Worker use this Pod
// binding. No database credential is visible to the launching process.
func initialApplicationURL() map[string]any {
	return map[string]any{"name": "BOREALIS_DATABASE_URL", "valueFrom": map[string]any{
		"secretKeyRef": map[string]any{"name": initialAppSecret, "key": "uri"},
	}}
}
