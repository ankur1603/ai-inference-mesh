package peerstage

import (
	"slices"
	"testing"
	"time"

	"ai-inference-mesh/internal/telemetry"
)

func TestRoutePreferenceFavorsSameDeviceAcrossAllStages(t *testing.T) {
	candidates := [][]string{
		{"stage-p2p:owner/r0", "stage-p2p:worker/r0"},
		{"stage-p2p:worker/r1", "stage-p2p:owner/r1"},
		{"stage-p2p:remote/r2", "stage-p2p:owner/r2"},
	}
	p := preferStageRoutes(candidates, nil)
	next := ""
	for rank := len(candidates) - 1; rank >= 0; rank-- {
		ordered := p.order(rank, candidates[rank], next)
		want := []string{"stage-p2p:owner/r0", "stage-p2p:owner/r1", "stage-p2p:owner/r2"}
		if ordered[0] != want[rank] || len(ordered) != len(candidates[rank]) {
			t.Fatalf("rank %d lost a fallback or selected the wrong device: %v", rank, ordered)
		}
		next = ordered[0]
	}
}

func TestRoutePreferenceUsesRecentNormalizedWaitAcrossDevices(t *testing.T) {
	now := time.Now()
	from := "stage-p2p:worker/r0"
	slow := "stage-p2p:slow/r1"
	fast := "stage-p2p:fast/r1"
	candidates := [][]string{{from}, {slow, fast}}
	timings := &routeTimings{}
	timings.record(stageHop{from, slow}, &telemetry.PrefillTransfer{Bytes: 1 << 20, WaitMS: 400}, now)
	timings.record(stageHop{from, fast}, &telemetry.PrefillTransfer{Bytes: 4 << 20, WaitMS: 600}, now)
	current := preferStageRoutes(candidates, timings.recent(now))
	if got := current.order(1, candidates[1], ""); !slices.Equal(got, []string{fast, slow}) {
		t.Fatalf("normalized waits did not prefer the faster device: %v", got)
	}
	expired := preferStageRoutes(candidates, timings.recent(now.Add(hopSampleTTL)))
	if got := expired.order(1, candidates[1], ""); !slices.Equal(got, []string{slow, fast}) {
		t.Fatalf("expired timing still affected provider order: %v", got)
	}
}
