package main

import (
	"slices"
	"testing"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/discovery"
)

func TestPlacementFinishesPrimaryCoverageBeforeReplicas(t *testing.T) {
	tests := []struct {
		name    string
		choices []assignment
		want    []int
	}{
		{
			name:    "skip in-flight primary and choose the uncovered stage",
			choices: []assignment{{rank: 0, claimed: true}, {rank: 1, peers: 1}, {rank: 2}},
			want:    []int{2},
		},
		{
			name:    "wait for the last eligible primary",
			choices: []assignment{{rank: 0, peers: 1}, {rank: 1, claimed: true}},
		},
		{
			name:    "replicate least served available stages",
			choices: []assignment{{rank: 0, peers: 3}, {rank: 1, peers: 1, claimed: true}, {rank: 2, peers: 2}},
			want:    []int{2, 0},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var ranks []int
			for _, a := range availableAssignments(test.choices) {
				ranks = append(ranks, a.rank)
			}
			if !slices.Equal(ranks, test.want) {
				t.Fatalf("got %v, want %v", ranks, test.want)
			}
		})
	}
}

func TestActiveCoveragePreventsRedundantSiblingPreparation(t *testing.T) {
	a := assignment{
		model: cluster.Model{Alias: "27b", Bundle: "layout"},
		hub:   &artifact.HubPlan{Stages: []artifact.HubStage{{Rank: 0}, {Rank: 1}}},
		rank:  1,
		peers: 1,
	}
	stage0 := discovery.Stage{Model: "27b", Bundle: "layout", Rank: 0}
	active := map[discovery.Stage]*managedStage{stage0: {}}
	if !wouldCompleteActiveModel(active, a) {
		t.Fatal("stage 1 replica would complete the cache while stage 0 is active")
	}
	delete(active, stage0)
	if wouldCompleteActiveModel(active, a) {
		t.Fatal("stage 1 should be eligible after stage 0 is released")
	}
}
