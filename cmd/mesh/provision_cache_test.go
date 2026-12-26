package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/cluster"
)

func TestDownloadableCachesHubPlanForRevisionZero(t *testing.T) {
	cache := t.TempDir()
	plan := artifact.HubPlan{
		Version: 1, Repo: "example/model", Revision: strings.Repeat("a", 40), Layers: 1,
		Stages: []artifact.HubStage{{Rank: 0, Role: "all", Weights: 1}},
	}
	_, bundle, err := plan.Bundle()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cache, bundle+"-stage-000")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mesh-hub-plan.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	var catalog cluster.Catalog
	catalog.Body.Models = []cluster.Model{{
		Alias: "test", HubRepo: plan.Repo, HubRevision: plan.Revision, Bundle: bundle, Stages: 1,
	}}
	p := provisioner{rank: -1, cache: cache, weights: 1024, disk: 1 << 20, adaptive: true}
	stages, err := p.downloadable(t.Context(), catalog)
	if err != nil || len(stages) != 1 || p.hubPlans[bundle].Repo != plan.Repo {
		t.Fatalf("downloadable returned %d stages, err %v, cached plans %v", len(stages), err, p.hubPlans)
	}
}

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
