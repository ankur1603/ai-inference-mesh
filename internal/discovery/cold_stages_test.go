package discovery

import (
	"context"
	"path/filepath"
	"strings"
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

func TestEvictedStageCanWakeButIsNotAdvertisedAsCached(t *testing.T) {
	node, err := Open(t.Context(), Config{Cluster: "evicted-test", Listen: "/ip4/127.0.0.1/tcp/0",
		Identity: filepath.Join(t.TempDir(), "key")})
	if err != nil {
		t.Fatal(err)
	}
	defer node.Close()
	stage := Stage{Model: "fixture", Bundle: strings.Repeat("a", 64)}
	var wakes atomic.Int32
	stop, err := node.AdvertiseDownload(stage, func() bool { wakes.Add(1); return true })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if node.ColdStageAvailable(t.Context(), stage) || node.ColdStageState(t.Context(), stage) != StageNeedsDownload {
		t.Fatal("evicted stage was reported as cached")
	}
	if !node.WakeStage(t.Context(), stage) || wakes.Load() != 1 {
		t.Fatal("evicted stage could not be requested")
	}
}
