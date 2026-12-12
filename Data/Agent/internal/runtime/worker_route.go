package agentruntime

import (
	"context"
	"time"
)

// The regular 20–25 second heartbeat has three opportunities to renew.
const workerRouteLifetime = 90 * time.Second

type workerAssignment struct {
	SiteID     int    `json:"site_id"`
	WorkerGUID string `json:"worker_guid"`
	Generation int64  `json:"route_generation"`
}

type workerRouteLease struct {
	assignment workerAssignment
	observed   time.Time
	lifetime   time.Duration
	cancel     context.CancelFunc
	timer      *time.Timer
}

func (a *Agent) watchWorkerRoute(ctx context.Context, assignment workerAssignment, now time.Time, lifetime time.Duration) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	lease := &workerRouteLease{assignment: assignment, observed: now, lifetime: lifetime, cancel: cancel}
	a.socketMu.Lock()
	if previous := a.workerRoute; previous != nil {
		previous.timer.Stop()
		previous.cancel()
	}
	lease.timer = time.AfterFunc(lifetime, cancel)
	a.workerRoute = lease
	a.socketMu.Unlock()
	return ctx, func() {
		a.socketMu.Lock()
		defer a.socketMu.Unlock()
		lease.timer.Stop()
		cancel()
		if a.workerRoute == lease {
			a.workerRoute = nil
		}
	}
}

func (a *Agent) observeWorkerAssignment(requestStarted time.Time, current *workerAssignment) {
	a.socketMu.Lock()
	defer a.socketMu.Unlock()
	lease := a.workerRoute
	if lease == nil || !requestStarted.After(lease.observed) {
		return
	}
	life := time.Until(requestStarted.Add(lease.lifetime))
	if current == nil || *current != lease.assignment || life <= 0 {
		lease.cancel()
		return
	}
	lease.observed = requestStarted
	lease.timer.Reset(life)
}
