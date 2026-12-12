package peerstage

import "testing"

func TestRouteRejectsMismatchedBundleOrMissingLayer(t *testing.T) {
	stage := stageInfo{Bundle: "bundle", Config: "config", Model: "qwen3", Stages: 2,
		Layers: 28, Hidden: 1024, ContextLimit: 40960, CacheBytesPerToken: 57344}
	first, second := stage, stage
	first.End = 14
	second.Rank, second.Start, second.End = 1, 14, 28
	if err := validateRoute("qwen3", []stageInfo{first, second}); err != nil {
		t.Fatal(err)
	}
	wrongBundle, gap := second, second
	wrongBundle.Bundle = "other"
	gap.Start = 15
	for _, invalid := range []stageInfo{wrongBundle, gap} {
		if validateRoute("qwen3", []stageInfo{first, invalid}) == nil {
			t.Fatalf("accepted incompatible stage: %+v", invalid)
		}
	}
}
