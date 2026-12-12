package localworker

import (
	"os"
	"sync"
	"time"
)

// checkpointLease removes an abandoned checkpoint even while its request is blocked.
type checkpointLease struct {
	dir      string
	ttl      time.Duration
	mu       sync.Mutex
	timer    *time.Timer
	deadline time.Time
	closed   bool
}

func newCheckpointLease(dir string, ttl time.Duration) *checkpointLease {
	lease := &checkpointLease{dir: dir, ttl: ttl, deadline: time.Now().Add(ttl)}
	lease.mu.Lock()
	lease.timer = time.AfterFunc(ttl, lease.expire)
	lease.mu.Unlock()
	return lease
}

func (lease *checkpointLease) touch() bool {
	lease.mu.Lock()
	defer lease.mu.Unlock()
	now := time.Now()
	if lease.closed || !now.Before(lease.deadline) {
		return false
	}
	lease.deadline = now.Add(lease.ttl)
	lease.timer.Reset(lease.ttl)
	return true
}

func (lease *checkpointLease) expire() {
	lease.mu.Lock()
	if lease.closed {
		lease.mu.Unlock()
		return
	}
	if remaining := time.Until(lease.deadline); remaining > 0 {
		lease.timer.Reset(remaining)
		lease.mu.Unlock()
		return
	}
	lease.closed = true
	lease.mu.Unlock()
	_ = os.RemoveAll(lease.dir)
}

func (lease *checkpointLease) close() {
	lease.mu.Lock()
	lease.closed = true
	lease.timer.Stop()
	lease.mu.Unlock()
	_ = os.RemoveAll(lease.dir)
}
