package main

import (
	"slices"
	"testing"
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
