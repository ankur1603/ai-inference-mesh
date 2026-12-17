package discovery

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
)

func TestCachedStageCoalescesWakeRequests(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var accepted atomic.Int32
	stage := coldStage{ctx: ctx, enqueue: func() bool { accepted.Add(1); return true }}
	var workers sync.WaitGroup
	for range 20 {
		workers.Go(func() {
			if !stage.wake() {
				t.Error("cached provider refused a coalesced request")
			}
		})
	}
	workers.Wait()
	if got := accepted.Load(); got != 1 {
		t.Fatalf("enqueued %d loads, want 1", got)
	}
	cancel()
	if stage.wake() {
		t.Error("withdrawn cold provider accepted a request")
	}
}
