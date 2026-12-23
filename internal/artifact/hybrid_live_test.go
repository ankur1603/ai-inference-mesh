package artifact

import (
	"os"
	"strings"
	"testing"

	"ai-inference-mesh/internal/placement"
)

// This optional integration check reads public metadata only. No cluster, real
// capacity offers or model payloads are required.
func TestHybridLiveMetadata(t *testing.T) {
	if os.Getenv("MESH_TEST_HYBRID_METADATA") != "1" {
		t.Skip("set MESH_TEST_HYBRID_METADATA=1 for public Hub metadata")
	}
	const repo = "blackfan23/Qwen3.8-27B-TURBO-Heretic-NM-DAU-MLX-4bit"
	const revision = "b37225b589745ba642a3f7d8c21455b93fe066e3"
	var hosts []placement.Offer
	for _, id := range []string{"01", "02", "03", "04"} {
		hosts = append(hosts, placement.Offer{Host: strings.Repeat(id, 16), Memory: 7 << 30, Weights: 6 << 30, Disk: 8 << 30, HybridText: id != "04"})
	}
	plan, cuts, err := AutoHub(t.Context(), repo, revision, hosts)
	if err != nil {
		t.Fatal(err)
	}
	if len(cuts) != 2 || plan.Hybrid == nil {
		t.Fatalf("unexpected cuts %v", cuts)
	}
	rebuilt, err := PlanHubLayout(t.Context(), repo, revision, 3, HubRangeVersion, cuts)
	if err != nil {
		t.Fatal(err)
	}
	_, digest, _ := plan.Bundle()
	_, other, _ := rebuilt.Bundle()
	if digest != other {
		t.Fatal("worker reconstruction changed the signed plan")
	}
	for rank, s := range rebuilt.Stages {
		if err := rebuilt.ValidateSelection(rank); err != nil {
			t.Fatal(err)
		}
		for name := range s.Tensors {
			if !strings.HasPrefix(name, "language_model.") {
				t.Fatalf("unexpected text tensor %s", name)
			}
			if layer, ok := tensorLayer(name); ok && (layer < s.Start || layer >= s.End) {
				t.Fatalf("foreign layer %s", name)
			}
		}
		disk, weights, download := rebuilt.Sizes(rank)
		memory := placement.Memory(weights, rebuilt.StateBytes(s.Start, s.End), 0)
		if memory > hosts[rank].Memory || disk > hosts[rank].Disk || weights > hosts[rank].Weights {
			t.Fatal("stage exceeds offer")
		}
		t.Logf("rank %d layers [%d,%d) download=%d memory=%d", rank, s.Start, s.End, download, memory)
	}
}
