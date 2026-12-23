package peerstage

import (
	"context"
	"testing"
)

func TestEvictedStageRequiresDownloadBeforeServing(t *testing.T) {
	query := StatusQuery{Model: "qwen", Bundle: "bundle", Stages: 2,
		Residency: func(_ context.Context, rank int) StageResidency {
			if rank == 0 {
				return StageResidencyCached
			}
			return StageResidencyDownload
		},
	}
	got := Inspect(t.Context(), query, func(context.Context, string, string, int) ([]string, error) {
		return nil, nil
	}, Credentials{})
	if got.State != downloadState || got.Ready() || !got.CanStart() || got.Stages[1].State != downloadState {
		t.Fatalf("unexpected evicted route status: %+v", got)
	}
}

func TestReadyRedundancyNeedsACompatibleRouteAfterHostLoss(t *testing.T) {
	query := StatusQuery{Model: "qwen", Bundle: "bundle", Stages: 3}
	stages := make([]StageAvailability, query.Stages)
	for rank := range stages {
		part := stageInfo{Model: query.Model, Bundle: query.Bundle, Config: "a", Rank: rank,
			Stages: 3, Start: rank * 4, End: (rank + 1) * 4, Layers: 12, Hidden: 512, ContextLimit: 1024}
		stages[rank].Peers = []PeerAvailability{
			{State: readyState, stage: part, Identity: &PeerIdentity{ID: "one", Host: "Laptop A"}},
			{State: readyState, stage: part, Identity: &PeerIdentity{ID: "two", Host: "Laptop A"}},
		}
	}
	assert := func(want string) {
		t.Helper()
		if got := readyRedundancy(query, stages); got != want {
			t.Fatalf("redundancy = %q, want %q", got, want)
		}
	}
	assert("Ready without backup")
	for rank := range stages {
		stages[rank].Peers[1].Identity.Host = "Laptop B"
	}
	assert("Ready with backup")
	stages[1].Peers[1].stage.Config = "different"
	assert("Ready without backup")
	stages[1].Peers[1].Identity.Host = ""
	assert("Backup placement unknown")
}

func TestCoverageRequiresCompatibleRoute(t *testing.T) {
	query := StatusQuery{Model: "qwen", Bundle: "bundle", Stages: 3}
	peer := func(rank, start, end int, config, state string) PeerAvailability {
		return PeerAvailability{State: state, stage: stageInfo{
			Model: query.Model, Bundle: query.Bundle, Config: config, Rank: rank,
			Stages: 3, Start: start, End: end, Layers: 12, Hidden: 512, ContextLimit: 1024,
		}}
	}
	stages := []StageAvailability{
		{Rank: 0, State: readyState, Peers: []PeerAvailability{peer(0, 0, 4, "a", readyState)}},
		{Rank: 1, State: readyState, Peers: []PeerAvailability{peer(1, 4, 8, "b", readyState), peer(1, 4, 8, "a", busyState)}},
		{Rank: 2, State: readyState, Peers: []PeerAvailability{peer(2, 8, 12, "a", readyState)}},
	}
	if got := coverage(query, stages); got != busyState {
		t.Fatalf("a compatible route with a busy peer was reported as %q", got)
	}
	stages[1].Peers[1].State = readyState
	if got := coverage(query, stages); got != readyState {
		t.Fatalf("did not find a compatible route through a replica: %q", got)
	}
	stages[1].Peers = stages[1].Peers[:1]
	if got := coverage(query, stages); got != "Incompatible stage layout" {
		t.Fatalf("incompatible peers were reported as %q", got)
	}
	stages[1].State = missingState
	if got := coverage(query, stages); got != "Missing coverage" {
		t.Fatalf("missing stage was reported as %q", got)
	}
	stages[1].State = timeoutState
	if got := coverage(query, stages); got != "Check incomplete" {
		t.Fatalf("unfinished stage check was reported as %q", got)
	}
}
