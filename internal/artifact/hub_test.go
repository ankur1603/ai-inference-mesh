package artifact

import (
	"slices"
	"strings"
	"testing"
)

func TestHubPlanSeparatesShardDownloadAndStageWeightBudgets(t *testing.T) {
	const mib = 1 << 20
	plan := HubPlan{Version: 1, Repo: "scope/test", Revision: strings.Repeat("0", 40), Layers: 2,
		Shards: []File{
			{Name: "model-00001.safetensors", Size: 8 * mib, Hash: strings.Repeat("a", 64)},
			{Name: "model-00002.safetensors", Size: 8 * mib, Hash: strings.Repeat("b", 64)},
		},
		Stages: []HubStage{
			{Rank: 0, Start: 0, End: 1, Role: "ingress", Tensors: map[string]string{}},
			{Rank: 1, Start: 1, End: 2, Role: "egress", Tensors: map[string]string{}},
		},
	}
	covered := make([]bool, 2)
	for _, tensor := range []struct{ name, file string }{
		{"model.layers.0.weight", plan.Shards[0].Name},
		{"model.layers.1.attention", plan.Shards[0].Name},
		{"model.layers.1.projection", plan.Shards[1].Name},
		{"model.embed_tokens.weight", plan.Shards[1].Name},
	} {
		if err := plan.assign(tensor.name, tensor.file, hubTensor{Offsets: []int64{0, mib}}, covered, true); err != nil {
			t.Fatal(err)
		}
	}
	if slices.Contains(covered, false) {
		t.Fatal("stage planner lost a transformer layer")
	}
	if _, bytes, transfer := plan.Sizes(1); bytes != 3*mib || transfer != 16*mib {
		t.Fatalf("misaligned stage weights=%d download=%d", bytes, transfer)
	}
	_, digest, err := plan.Bundle()
	if err != nil || plan.verifyIdentity(plan.Repo, plan.Revision, digest, 2) != nil {
		t.Fatalf("signed metadata identity did not verify: %v", err)
	}
	plan.Shards[0].Hash = strings.Repeat("c", 64)
	if plan.verifyIdentity(plan.Repo, plan.Revision, digest, 2) == nil {
		t.Fatal("changed shard content was accepted under the previous catalog digest")
	}
}
