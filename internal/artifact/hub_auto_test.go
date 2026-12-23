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
