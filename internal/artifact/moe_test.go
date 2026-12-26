package artifact

import (
	"fmt"
	"os"
	"testing"

	"ai-inference-mesh/internal/placement"
)

func TestQwenMoERouteRequiresCapableWorkers(t *testing.T) {
	offer := modelHost("01", "mlx")
	plan := HubPlan{QwenMoE: true}
	if plan.exclusion(offer) == "" {
		t.Fatal("accepted an older MLX worker")
	}
	offer.QwenMoE = true
	if reason := plan.exclusion(offer); reason != "" {
		t.Fatalf("rejected capable MLX worker: %s", reason)
	}
	if plan.exclusion(modelHost("02", "llama.cpp")) == "" {
		t.Fatal("accepted a native worker for Qwen3 MoE")
	}
}

func TestQwenMoERequiresCompletePackedExperts(t *testing.T) {
	tensors := map[string]hubTensor{"model.layers.0.mlp.gate.weight": {Shape: []int64{4, 64}}}
	for _, name := range []string{"gate_proj", "up_proj", "down_proj"} {
		tensors["model.layers.0.mlp.switch_mlp."+name+".weight"] = hubTensor{Shape: []int64{4, 64, 8}}
	}
	plan := HubPlan{QwenMoE: true, Stages: []HubStage{{Start: 0, End: 1, Ranges: tensors}}}
	if err := plan.validateMoETensors(4); err != nil {
		t.Fatal(err)
	}
	tensors["model.layers.0.mlp.switch_mlp.up_proj.weight"] = hubTensor{Shape: []int64{1, 64, 8}}
	if err := plan.validateMoETensors(4); err == nil {
		t.Fatal("accepted an incomplete expert bank")
	}
}

// The public checkpoint check reads revision metadata and Safetensors headers.
func TestQwenCoderMoELiveMetadata(t *testing.T) {
	if os.Getenv("MESH_TEST_MOE_METADATA") != "1" {
		t.Skip("set MESH_TEST_MOE_METADATA=1 to check public checkpoint headers")
	}
	const repo = "mlx-community/Qwen3-Coder-30B-A3B-Instruct-4bit"
	const revision = "6e302ea604ad9ab206367e2c501d1571023e7b6d"
	source, err := planHubLayout(t.Context(), repo, revision, 2, HubRangeVersion, nil, &HubInspection{allowHybrid: true})
	if err != nil || !source.QwenMoE {
		t.Fatalf("checkpoint was not recognized: %v", err)
	}
	var offers []placement.Offer
	for i := range 3 {
		offer := modelHost(fmt.Sprintf("%02x", i+1), "mlx")
		offer.Weights, offer.Memory, offer.Disk = 9<<30, 10<<30, 24<<30
		offer.QwenMoE = true
		offers = append(offers, offer)
	}
	plan, cuts, err := placeHub(source, offers)
	if err != nil {
		t.Fatal(err)
	}
	rebuilt, err := PlanHubLayout(t.Context(), repo, plan.Revision, len(plan.Stages), HubRangeVersion, cuts)
	if err != nil {
		t.Fatal(err)
	}
	_, a, _ := plan.Bundle()
	_, b, _ := rebuilt.Bundle()
	if a == "" || a != b || !rebuilt.QwenMoE {
		t.Fatal("rebuilding changed the signed plan")
	}
	for rank, stage := range plan.Stages {
		memory, _ := placement.StageCost(false, stage.Weights, plan.StateBytes(stage.Start, stage.End))
		t.Logf("revision %s rank %d layers %d–%d memory %.2f GiB", plan.Revision, rank, stage.Start, stage.End-1, float64(memory)/(1<<30))
	}
}
