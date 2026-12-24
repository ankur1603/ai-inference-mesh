package artifact

import (
	"slices"
	"strings"
	"testing"

	"ai-inference-mesh/internal/placement"
)

func TestTimingCuts(t *testing.T) {
	plan := HubPlan{Revision: strings.Repeat("f", 40)}
	prefix := make([]int64, 13)
	for i := range prefix {
		prefix[i] = int64(i) << 20
	}
	hosts := make([]placement.Offer, 3)
	for i, ns := range []int64{100, 200, 200} {
		hosts[i] = placement.Offer{Memory: 4 << 30, Weights: 1 << 30, Disk: 1 << 30, Prefill: &placement.PrefillCost{Revision: plan.Revision, LayerNS: ns}}
	}
	check := func(want ...int) {
		t.Helper()
		got, ok := timedCuts(prefix, 0, 0, plan, hosts, []int{4, 8})
		if ok != (want != nil) || !slices.Equal(want, got) {
			t.Fatalf("got %v want %v", got, want)
		}
	}
	check(6, 9)
	hosts[0].Prefill.HandoffNS = 700
	check(3, 8)
	hosts[0].Prefill.HandoffNS = 0
	hosts[0].Weights = 4 << 20
	check()
	hosts[0].Weights = 1 << 30
	hosts[2].Prefill.Revision = strings.Repeat("e", 40)
	check()
	hosts[2].Prefill = nil
	check()
}
