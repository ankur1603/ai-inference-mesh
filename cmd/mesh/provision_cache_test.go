package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/cluster"
)

func TestReplicaPlacementPrefersLocalStageAfterCoverage(t *testing.T) {
	cache := t.TempDir()
	bundle, index := strings.Repeat("a", 64), strings.Repeat("b", 64)
	makeStage := func(digest, rank string) {
		t.Helper()
		dir := filepath.Join(cache, digest+"-stage-"+rank)
		if err := os.MkdirAll(filepath.Join(dir, "stage-"+rank), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "bundle-manifest.json"), []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	makeStage(bundle, "001")
	makeStage(index, "002")
	hubModel := cluster.Model{Bundle: bundle}
	preparedModel := cluster.Model{Bundle: bundle, ArtifactHash: index}
	choices := []assignment{
		{model: hubModel, hub: &artifact.HubPlan{}, rank: 0, peers: 1},
		{model: hubModel, hub: &artifact.HubPlan{}, rank: 1, peers: 1},
		{model: preparedModel, rank: 2, peers: 2},
	}
	markStageCacheAffinity(cache, choices)
	if choices[0].cachePresent || !choices[1].cachePresent || !choices[2].cachePresent {
		t.Fatalf("incorrect cache detection: %v %v %v", choices[0].cachePresent, choices[1].cachePresent, choices[2].cachePresent)
	}
	ranks := func(choices []assignment) []int {
		var got []int
		for _, choice := range availableAssignments(slices.Clone(choices)) {
			got = append(got, choice.rank)
		}
		return got
	}
	if got := ranks(choices); !slices.Equal(got, []int{1, 0, 2}) {
		t.Fatalf("rank order = %v, want [1 0 2]", got)
	}
	choices[0].peers = 0
	if got := ranks(choices); !slices.Equal(got, []int{0}) {
		t.Fatalf("rank order = %v, want the uncovered rank", got)
	}
}
