package artifact

import (
	"slices"
	"strings"
	"testing"

	"ai-inference-mesh/internal/placement"
)

func TestAutoCutsAccountForCapacityAndEndpoints(t *testing.T) {
	const mib = 1 << 20
	prefix := []int64{0, 100 * mib, 200 * mib, 300 * mib, 400 * mib, 500 * mib, 600 * mib}
	hosts := []placement.Offer{
		{Host: strings.Repeat("01", 16), Memory: 1024 * mib, Weights: 700 * mib, Disk: 3 << 30},
		{Host: strings.Repeat("02", 16), Memory: 560 * mib, Weights: 500 * mib, Disk: 3 << 30},
	}
	cuts, ok := fitCuts(prefix, 30*mib, 140*mib, HubPlan{KVBytesPerLayer: 20 * mib}, hosts)
	if !ok || !slices.Equal(cuts, []int{5}) {
		t.Fatalf("expected the smaller host to take one layer plus the output head, got %v, %t", cuts, ok)
	}
	hosts[1].Memory = 360 * mib
	if cuts, ok := fitCuts(prefix, 30*mib, 140*mib, HubPlan{KVBytesPerLayer: 20 * mib}, hosts); ok {
		t.Fatalf("returned an infeasible route %v", cuts)
	}
	sameHost := hosts[0]
	sameHost.Memory -= 50 * mib
	if got := distinctHosts(append(hosts, sameHost)); len(got) != 2 {
		t.Fatalf("counted a second process as an extra machine: %v", got)
	}
}

func TestRepartitionMatchesSignedHubLayout(t *testing.T) {
	source := HubPlan{Version: HubRangeVersion, Layers: 4,
		Stages: []HubStage{
			{Rank: 0, Role: "ingress", Start: 0, End: 2, Tensors: map[string]string{}},
			{Rank: 1, Role: "egress", Start: 2, End: 4, Tensors: map[string]string{}},
		}}
	names := []string{"model.embed_tokens.weight", "model.norm.weight", "model.layers.0.w",
		"model.layers.1.w", "model.layers.2.w", "model.layers.3.w"}
	covered := make([]bool, 4)
	for i, name := range names {
		tensor := hubTensor{Offsets: []int64{int64(i * 10), int64((i + 1) * 10)}}
		if err := source.assign(name, "model.safetensors", tensor, covered, true); err != nil {
			t.Fatal(err)
		}
	}
	planned := repartition(source, []int{3})
	rebuilt := source
	rebuilt.Stages = []HubStage{
		{Rank: 0, Role: "ingress", Start: 0, End: 3, Tensors: map[string]string{}},
		{Rank: 1, Role: "egress", Start: 3, End: 4, Tensors: map[string]string{}},
	}
	for i, name := range names {
		tensor := hubTensor{Offsets: []int64{int64(i * 10), int64((i + 1) * 10)}}
		if err := rebuilt.assign(name, "model.safetensors", tensor, covered, true); err != nil {
			t.Fatal(err)
		}
	}
	_, digest, _ := planned.Bundle()
	_, rebuiltDigest, _ := rebuilt.Bundle()
	if digest != rebuiltDigest {
		t.Fatal("worker reconstruction changed the signed bundle identity")
	}
}

func fullContextSizingFixture(t *testing.T) HubPlan {
	t.Helper()
	source := HubPlan{
		Version: HubRangeVersion, Layers: 4, KVBytesPerLayer: 256 << 20,
		Shards: []File{{Name: "model.safetensors", Size: 16384}},
		Stages: []HubStage{
			{Rank: 0, Role: "ingress", Start: 0, End: 2, Tensors: map[string]string{}},
			{Rank: 1, Role: "egress", Start: 2, End: 4, Tensors: map[string]string{}},
		},
	}.WithFullContext(placement.ContextTokens, 1)
	covered := make([]bool, 4)
	for layer, name := range []string{"model.layers.0.w", "model.layers.1.w", "model.layers.2.w", "model.layers.3.w"} {
		start := int64(8192 + 4*layer)
		tensor := hubTensor{DType: "U8", Shape: []int64{2}, Offsets: []int64{start, start + 2}}
		if err := source.assign(name, "model.safetensors", tensor, covered, true); err != nil {
			t.Fatal(err)
		}
	}
	return source
}

func TestReferenceWorkerMemoryChangesRecommendedStages(t *testing.T) {
	source := fullContextSizingFixture(t)
	for _, tc := range []struct{ memory, stages, want int }{{1, 0, 4}, {2, 0, 2}, {2, 3, 3}} {
		source.requestedStages = tc.stages
		workers, stages := estimateReferenceRoute(source, tc.memory, 1)
		if stages != tc.want || workers != tc.want {
			t.Fatalf("%d GiB, %d requested stages: got %d workers and %d stages, want %d each", tc.memory, tc.stages, workers, stages, tc.want)
		}
	}
}

func TestFullContextPlacesTwoEndpointsOnOneDevice(t *testing.T) {
	source := fullContextSizingFixture(t)
	source.requestedStages = 3
	offers := []placement.Offer{
		{Host: strings.Repeat("01", 16), Memory: 4 << 30, Weights: 4 << 30, Disk: 4 << 30,
			FullContextSessions: 1, RuntimeProfile: placement.RuntimeProfile{Version: 1, Runtime: "mlx", DualEndpoint: true}},
		{Host: strings.Repeat("02", 16), Memory: 2 << 30, Weights: 2 << 30, Disk: 2 << 30,
			FullContextSessions: 1, RuntimeProfile: placement.RuntimeProfile{Version: 1, Runtime: "mlx"}},
	}
	plan, _, err := placeHub(source, offers)
	if err != nil {
		t.Fatal(err)
	}
	var fit FullContextFit
	fit.describeRoute(plan)
	if len(fit.Route) != 3 || fit.RouteWorkers != 2 || len(fit.Devices[0].Stages) != 2 ||
		fit.Devices[0].Stages[0].Rank != 0 || fit.Devices[0].Stages[1].Rank != 2 ||
		len(fit.Devices[1].Stages) != 1 || fit.Devices[1].Stages[0].Rank != 1 {
		t.Fatalf("unbalanced or incorrectly grouped route: %+v", fit.Devices)
	}
	reversed := slices.Clone(offers)
	slices.Reverse(reversed)
	replayed, _, err := placeHub(source, reversed)
	if err != nil {
		t.Fatal(err)
	}
	_, originalDigest, _ := plan.Bundle()
	_, replayedDigest, _ := replayed.Bundle()
	var replayedFit FullContextFit
	replayedFit.describeRoute(replayed)
	if originalDigest != replayedDigest || !slices.Equal(fit.Route, replayedFit.Route) {
		t.Fatal("worker offers arrived in another order and changed the calculated split")
	}
	offers[0].RuntimeProfile.DualEndpoint = false
	if _, _, err := placeHub(source, offers); err == nil {
		t.Fatal("placed two endpoints on a worker that did not offer both slots")
	}
}

func TestFullContextRouteChecksInstalledWeightBytes(t *testing.T) {
	source := fullContextSizingFixture(t)
	cuts := []int{2}
	exact := repartition(source, cuts)
	first := exact.Stages[0]
	payloadMemory, _ := placement.StageCost(false, first.Weights, exact.StateBytes(first.Start, first.End))
	offers := []placement.Offer{
		{Memory: payloadMemory, Weights: payloadMemory, Disk: 8 << 30},
		{Memory: 8 << 30, Weights: 8 << 30, Disk: 8 << 30},
	}
	if _, ok := validateRoute(source, cuts, offers); ok {
		t.Fatal("accepted a route that fits the payload but exceeds memory once Safetensors headers are included")
	}
	offers[0].Memory += 1024
	offers[0].Weights += 1024
	if _, ok := validateRoute(source, cuts, offers); !ok {
		t.Fatal("rejected the same route after the installed file could fit")
	}
}
