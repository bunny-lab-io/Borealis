package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func clusterWorkerRoutesEnabled() bool {
	return parseBoolEnvDefault("BOREALIS_CLUSTER_SITE_WORKER_ROUTES", false)
}

func (m *goSchedulerManager) beginWorkerRouteMutation(ctx context.Context) (*sql.Tx, error) {
	tx, err := m.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if clusterWorkerRoutesEnabled() {
		if _, err := requireSchedulerLeadership(ctx, tx); err != nil {
			rollbackQuietly(tx)
			return nil, err
		}
	}
	return tx, nil
}

func finishWorkerRouteRetirement(tx *sql.Tx, files []string) error {
	if err := tx.Commit(); err != nil {
		return err
	}
	if !clusterWorkerRoutesEnabled() {
		schedulerRemoveRouteFiles(files)
	}
	return nil
}

// Withdraw the exact observed incarnation during termination. Its Service,
// execution ledger and site reservation stay intact until absence is confirmed.
func (m *goSchedulerManager) withdrawObservedWorkerPlacement(ctx context.Context, snapshot map[string]any) error {
	placement := schedulerWorkerPodIdentity(snapshot)
	if placement == nil {
		return nil
	}
	tx, err := m.beginWorkerRouteMutation(ctx)
	if err != nil {
		return err
	}
	defer rollbackQuietly(tx)
	// Validate original text before JSONB normalization can discard a duplicate
	// operation ledger. The route lock also orders withdrawal against old input.
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT metadata_json FROM engine.job_scheduler_worker_routes
        WHERE worker_guid=$1 AND site_id=$2 AND container_name=$3 AND status='active'
        AND (metadata_json::jsonb->'worker_placement') @> ($4::jsonb || jsonb_build_object('route_generation',generation))
        FOR UPDATE`, placement["worker_guid"], placement["site_id"], placement["pod_name"], mustJSON(placement)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err = schedulerAdmissionMetadata(raw); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE engine.job_scheduler_worker_routes
        SET metadata_json=jsonb_set(metadata_json::jsonb,'{worker_placement}','null')::text,
            generation=generation+1,updated_at=EXTRACT(EPOCH FROM clock_timestamp())::bigint
        WHERE worker_guid=$1`, placement["worker_guid"])
	if err != nil {
		return err
	}
	return tx.Commit()
}

// Shared by Agent assignments, operator sessions and every Traefik replica.
// An ambiguous site cannot publish either route, including when only one of
// the two active rows points to a serving member.
const servingWorkerRoutesSQL = `
	FROM engine.job_scheduler_worker_routes r
	WHERE r.status='active'
	  AND EXISTS (SELECT 1 FROM engine.cluster_nodes n
	               WHERE n.node_name=r.metadata_json::jsonb#>>'{worker_placement,node_name}'
	                 AND n.membership_state='Active' AND n.application_state='active')
	  AND NOT EXISTS (SELECT 1 FROM engine.job_scheduler_worker_routes other
	                   WHERE other.site_id=r.site_id AND other.status='active'
	                     AND other.worker_guid<>r.worker_guid)`

// A nil site is reserved for Engine-side work explicitly allowed on any site.
func servingWorkerRoute(ctx context.Context, db clusterAutomaticRecoveryReader, site *int64) (*agentWorkerRoute, error) {
	rows, err := db.QueryContext(ctx, `SELECT worker_guid,site_id,route_path_prefix,upstream_scheme,upstream_host,upstream_port,
		generation,container_name,metadata_json::jsonb->'worker_placement',metadata_json::jsonb->'remote_desktop_guacamole'`+
		servingWorkerRoutesSQL+` AND ($1::bigint IS NULL OR r.site_id=$1) ORDER BY r.updated_at DESC,r.generation DESC,r.worker_guid`, site)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var route agentWorkerRoute
		var container string
		var placement, desktop sql.NullString
		if err := rows.Scan(&route.WorkerGUID, &route.SiteID, &route.RoutePathPrefix, &route.UpstreamScheme, &route.UpstreamHost, &route.UpstreamPort,
			&route.Generation, &container, &placement, &desktop); err != nil {
			return nil, err
		}
		route.podUID = nativeWorkerRoutePodUID(placement, route.WorkerGUID, route.SiteID, container, route.Generation)
		if route.podUID == "" {
			continue
		}
		if _, err := standbyWorkerRoute(route.WorkerGUID, route.SiteID, route.RoutePathPrefix, route.UpstreamScheme, route.UpstreamHost, route.UpstreamPort, desktop); err == nil {
			return &route, nil
		}
	}
	return nil, rows.Err()
}

// Every serving Engine applies the elected scheduler's committed routes even
// while its own election or job processing is waiting on the previous primary.
func (m *goSchedulerManager) runClusterWorkerRouteReplica(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := m.syncClusterWorkerRoutes(attempt)
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Printf("site-worker route sync failed: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// A serving standby may materialize committed routes in its own edge directory.
// File names, router names and middleware are derived locally. Database paths
// and arbitrary Traefik configuration are never used as filesystem inputs.
func (m *goSchedulerManager) syncClusterWorkerRoutes(ctx context.Context) error {
	// Most passes are unchanged and need no write lock. Before changing a file,
	// reread under a short shared table lock so a concurrent retirement, new
	// route or address change cannot invalidate the decision during publication.
	// Route publication is control-plane work. A previous primary can stop
	// answering even the initial BEGIN on an already-open socket.
	for _, publish := range []bool{false, true} {
		tx, err := m.ownershipPool().BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if publish {
			if _, err := tx.ExecContext(ctx, schedulerRoutePublicationLock); err != nil {
				rollbackQuietly(tx)
				return err
			}
		}
		changed, err := reconcileStandbyRouteFiles(ctx, tx, publish)
		rollbackQuietly(tx) // Both passes only read SQL.
		if err != nil || !changed {
			return err
		}
	}
	return nil
}

func reconcileStandbyRouteFiles(ctx context.Context, tx *sql.Tx, publish bool) (bool, error) {
	dir := schedulerRouteDirectory()
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT worker_guid,site_id,route_path_prefix,upstream_scheme,upstream_host,upstream_port,
		       metadata_json::jsonb->'remote_desktop_guacamole', container_name, generation,
               metadata_json::jsonb->'worker_placement'`+servingWorkerRoutesSQL)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	wanted := make(map[string]schedulerRoute)
	for rows.Next() {
		var guid, path, scheme, host string
		var site, port int64
		var desktop, placement sql.NullString
		var container string
		var generation int64
		if err := rows.Scan(&guid, &site, &path, &scheme, &host, &port, &desktop, &container, &generation, &placement); err != nil {
			return false, err
		}
		if nativeWorkerRoutePodUID(placement, guid, site, container, generation) == "" {
			continue
		}
		route, err := standbyWorkerRoute(guid, site, path, scheme, host, port, desktop)
		if err != nil {
			// The row was read in full. An invalid destination cannot keep its
			// old file, or prevent withdrawal of another site on a drained node.
			continue
		}
		wanted[filepath.Base(route.RouteFilePath)] = route
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	// An incomplete observation must never be interpreted as retirement.
	for _, entry := range entries {
		name := entry.Name()
		guid := strings.TrimSuffix(strings.TrimPrefix(name, "site-worker-"), ".yml")
		if _, keep := wanted[name]; keep || !entry.Type().IsRegular() || !clusterUUIDRE.MatchString(guid) || name != "site-worker-"+guid+".yml" {
			continue
		}
		if !publish {
			return true, nil
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	for _, route := range wanted {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if !publish {
			if !schedulerRouteFileMatches(route.RouteFilePath, schedulerRouteYAML(route)) {
				return true, nil
			}
		} else if err := schedulerWriteRouteFile(route); err != nil {
			return false, err
		}
	}
	return false, nil
}

// A worker heartbeat can restore the active flag but cannot attest native Pod
// placement. Only the scheduler binds its observation to this route generation.
func nativeWorkerRoutePodUID(raw sql.NullString, guid string, site int64, container string, generation int64) string {
	var p struct {
		Version    int    `json:"version"`
		WorkerGUID string `json:"worker_guid"`
		SiteID     int64  `json:"site_id"`
		Generation int64  `json:"route_generation"`
		PodName    string `json:"pod_name"`
		PodUID     string `json:"pod_uid"`
		Node       string `json:"node_name"`
		Rank       *int   `json:"profile_rank"`
	}
	if raw.Valid && json.Unmarshal([]byte(raw.String), &p) == nil &&
		p.Version == 1 && p.WorkerGUID == guid && site > 0 && p.SiteID == site &&
		guid == schedulerK3sSiteWorkerGUID(site) && generation > 0 && p.Generation == generation &&
		p.PodName == container && schedulerPlacementName(container) && clusterUUIDRE.MatchString(p.PodUID) &&
		schedulerPlacementName(p.Node) && p.Rank != nil && *p.Rank >= 0 && *p.Rank <= 3 {
		return p.PodUID
	}
	return ""
}

func standbyWorkerRoute(guid string, site int64, path, scheme, host string, port int64, desktop sql.NullString) (schedulerRoute, error) {
	invalid := errors.New("invalid committed site-worker route")
	ip, err := netip.ParseAddr(host)
	service, dns := strings.CutSuffix(host, ".borealis.svc.cluster.local")
	validIP := err == nil && ip.Is4() && ip.IsGlobalUnicast() && !ip.IsLoopback()
	validDNS := dns && service == siteWorkerPodNameForSite(site)
	if !clusterUUIDRE.MatchString(guid) || site <= 0 || path != schedulerDefaultRouteRoot+"/"+guid ||
		scheme != "http" || (!validIP && !validDNS) || port < 1 || port > 65535 {
		return schedulerRoute{}, invalid
	}
	meta := map[string]any{"upstream_host": host}
	if desktop.Valid && desktop.String != "null" {
		var d struct {
			Host       string `json:"host"`
			Scheme     string `json:"scheme"`
			PathPrefix string `json:"path_prefix"`
			Port       int64  `json:"port"`
		}
		if json.Unmarshal([]byte(desktop.String), &d) != nil || d.Host != host || d.Scheme != scheme ||
			d.PathPrefix != "/remote-desktop/vnc" || d.Port < 1 || d.Port > 65535 {
			return schedulerRoute{}, fmt.Errorf("%w: desktop destination", invalid)
		}
		meta = schedulerWorkerRouteMetadataForHost(guid, host, port, d.Port, "borealis-operator")
	}
	return schedulerBuildRoute(guid, "", site, port, meta), nil
}

const schedulerRoutePublicationLock = "LOCK TABLE engine.cluster_nodes, engine.job_scheduler_worker_routes IN SHARE MODE NOWAIT"
