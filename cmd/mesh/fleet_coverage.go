package main

import (
	"cmp"
	"slices"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/peerstage"
)

type liveModelPlacement struct {
	Repo       string               `json:"repo,omitempty"`
	Revision   string               `json:"revision,omitempty"`
	State      string               `json:"state"`
	Redundancy string               `json:"redundancy,omitempty"`
	Stages     []liveStagePlacement `json:"stages"`
}

type liveStagePlacement struct {
	Rank              int      `json:"rank"`
	State             string   `json:"state"`
	Layers            []int    `json:"layers,omitempty"`
	ReadyHosts        []string `json:"ready_hosts,omitempty"`
	ReadyUnknownHosts int      `json:"ready_unknown_hosts,omitempty"`
}

func livePlacementCoverage(model cluster.Model, availability peerstage.Availability) liveModelPlacement {
	result := liveModelPlacement{Repo: model.HubRepo, Revision: model.HubRevision,
		State: availability.State, Redundancy: availability.Redundancy}
	for _, checked := range availability.Stages {
		rank := liveStagePlacement{Rank: checked.Rank, State: checked.State}
		byHost := make(map[string]string)
		start, end, consistent := 0, 0, true
		for _, peer := range checked.Peers {
			if peer.State != "Ready" {
				continue
			}
			if first, next, ok := peer.LayerRange(); ok {
				consistent = consistent && (end == 0 || first == start && next == end)
				start, end = first, next
			}
			if peer.Identity == nil || peer.Identity.Host == "" {
				rank.ReadyUnknownHosts++
				continue
			}
			host, name := peer.Identity.Host, peer.Identity.Name
			if name == "" {
				name = host
			}
			if current, exists := byHost[host]; !exists || name < current {
				byHost[host] = name
			}
		}
		if end > 0 && consistent {
			rank.Layers = []int{start, end - 1}
		}
		for _, name := range byHost {
			rank.ReadyHosts = append(rank.ReadyHosts, name)
		}
		slices.Sort(rank.ReadyHosts)
		result.Stages = append(result.Stages, rank)
	}
	slices.SortFunc(result.Stages, func(a, b liveStagePlacement) int { return cmp.Compare(a.Rank, b.Rank) })
	return result
}
