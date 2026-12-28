package agentruntime

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bunny-lab-io/borealis/go-agent/internal/roles/device_audit"
)

func TestAuditCacheExpiredCollectorCannotPublish(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	a := Agent{audit: func(ctx context.Context) deviceaudit.Snapshot {
		calls++
		if calls == 1 {
			cancel()
			return deviceaudit.Snapshot{Health: deviceaudit.RoleHealth{Status: "recovering", Detail: "Windows logical drive inventory: context deadline exceeded"}}
		}
		return deviceaudit.Snapshot{Health: deviceaudit.RoleHealth{Status: "healthy"}}
	}}
	a.cachedAuditSnapshot(ctx)
	if got := a.cachedAuditSnapshot(context.Background()); got.Health.Status != "healthy" || calls != 2 {
		t.Fatalf("abandoned observation served to healthy caller: %d collections, %q", calls, got.Health.Detail)
	}
}

// Signal when the second heartbeat actually waits, without sleeping.
type auditWaiter struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (w *auditWaiter) Done() <-chan struct{} {
	w.once.Do(func() { close(w.waiting) })
	return w.Context.Done()
}

func TestAuditCacheSharesPartialResultAndHonorsWaiterCancellation(t *testing.T) {
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	const partial = "Windows storage details: powershell.exe timed out"
	a := Agent{audit: func(ctx context.Context) deviceaudit.Snapshot {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		return deviceaudit.Snapshot{Health: deviceaudit.RoleHealth{Status: "recovering", Detail: partial}}
	}}
	completed := make(chan deviceaudit.Snapshot, 2)
	go func() { completed <- a.cachedAuditSnapshot(context.Background()) }()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, c := range []context.Context{context.Background(), ctx} {
		w := &auditWaiter{Context: c, waiting: make(chan struct{})}
		go func() { completed <- a.cachedAuditSnapshot(w) }()
		select {
		case <-w.waiting:
		case <-completed:
			close(release)
			t.Fatal("overlapping heartbeat started another collection")
		case <-time.After(2 * time.Second):
			close(release)
			t.Fatal("heartbeat could not wait for audit")
		}
	}
	cancel()
	select {
	case <-completed:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("cancelled heartbeat did not leave")
	}
	close(release)
	for i := 0; i < 2; i++ {
		if got := <-completed; got.Health.Detail != partial {
			t.Fatalf("lost partial audit: %q", got.Health.Detail)
		}
	}
	if got := a.cachedAuditSnapshot(context.Background()); calls.Load() != 1 || got.Health.Status != "recovering" {
		t.Fatalf("%d collections, partial status %q", calls.Load(), got.Health.Status)
	}
}
