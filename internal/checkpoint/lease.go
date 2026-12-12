package checkpoint

import (
	"os"
	"sync"
	"time"
)

// Lease removes an abandoned checkpoint even while its request is blocked.
type Lease struct {
	dir      string
	ttl      time.Duration
	mu       sync.Mutex
	timer    *time.Timer
	deadline time.Time
	closed   bool
}

func NewLease(dir string, ttl time.Duration) *Lease {
	lease := &Lease{dir: dir, ttl: ttl, deadline: time.Now().Add(ttl)}
	lease.mu.Lock()
	lease.timer = time.AfterFunc(ttl, lease.expire)
	lease.mu.Unlock()
	return lease
}

func (lease *Lease) Touch() bool {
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

func (lease *Lease) expire() {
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

func (lease *Lease) Close() {
	lease.mu.Lock()
	lease.closed = true
	lease.timer.Stop()
	lease.mu.Unlock()
	_ = os.RemoveAll(lease.dir)
}
