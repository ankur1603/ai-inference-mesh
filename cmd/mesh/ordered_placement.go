package main

import (
	"context"
	"errors"
	"log"
	"slices"
	"time"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/placement"
)

func placementExpiry(now time.Time, downloadBytes int64) int64 {
	// Budget for a slow link without forcing a large stage to restart
	// every inventory interval. Unreachable hosts can be released sooner.
	transfer := time.Duration(min(downloadBytes/(64<<10), int64(48*time.Hour/time.Second))) * time.Second
	return now.Add(30*time.Minute + transfer).Unix()
}

func firstIncompleteRoute(catalog cluster.Catalog, report liveFleetReport) (cluster.Model, bool) {
	for _, model := range catalog.Body.Models {
		if model.UsesRoutePlacement() && !routeReady(report, model.Alias) {
			return model, true
		}
	}
	return cluster.Model{}, false
}

func routeReady(report liveFleetReport, alias string) bool {
	i := slices.IndexFunc(report.Plan.Models, func(r placement.FleetRecommendation) bool { return r.Alias == alias })
	return i >= 0 && report.Plan.Models[i].CurrentRouteReady
}

func routeFirstStates(catalog cluster.Catalog, report liveFleetReport, now time.Time) map[string]string {
	if catalog.Body.RoutePlacement == nil {
		return nil
	}
	result := make(map[string]string)
	first, waiting := firstIncompleteRoute(catalog, report)
	for _, model := range catalog.Body.Models {
		if !model.UsesRoutePlacement() {
			continue
		}
		state := "Ready"
		if routeRoundPending(catalog, report, first, waiting, now) && catalog.Body.RoutePlacement.Model == model.Alias {
			state = "Preparing first route"
			if catalog.Body.RoutePlacement.Replica {
				state = "Preparing replica"
			}
		} else if !routeReady(report, model.Alias) {
			state = "Waiting for earlier model"
			if first.Alias == model.Alias {
				state = "Waiting for capacity"
			}
		}
		result[model.Alias] = state
	}
	return result
}

func routeRoundPending(catalog cluster.Catalog, report liveFleetReport, first cluster.Model, waiting bool, now time.Time) bool {
	round := catalog.Body.RoutePlacement
	if round == nil || len(round.Targets) == 0 || round.ExpiresAt <= now.Unix() {
		return false
	}
	if waiting && (round.Replica || round.Model != first.Alias || round.Bundle != first.Bundle) {
		return false
	}
	if !round.Replica {
		return waiting
	}
	target := round.Targets[0]
	stage := discovery.Stage{Model: round.Model, Bundle: round.Bundle, Rank: target.Rank}
	return !report.serving[stage][target.Peer]
}

func nextOrderedRound(catalog cluster.Catalog, report liveFleetReport, now time.Time) (cluster.RoutePlacement, bool) {
	first, waiting := firstIncompleteRoute(catalog, report)
	if routeRoundPending(catalog, report, first, waiting, now) {
		return cluster.RoutePlacement{}, false
	}
	var next cluster.RoutePlacement
	if waiting {
		for _, input := range report.models {
			if input.Alias != first.Alias {
				continue
			}
			// Ask the existing capacity planner about just this model. A
			// cheaper later model cannot displace the first incomplete one.
			p, err := placement.PlanFleet(report.workers, []placement.FleetModel{input})
			if err == nil && len(p.Models) == 1 && p.Models[0].Status == "prewarm" {
				next = primaryRound(first, p.Models[0].Stages, report, now)
			}
			break
		}
	} else {
		next = replicaRound(catalog, report, now)
	}
	if len(next.Targets) > 0 {
		return next, true
	}
	return cluster.RoutePlacement{}, len(catalog.Body.RoutePlacement.Targets) > 0
}

func primaryRound(model cluster.Model, route []placement.FleetStage, report liveFleetReport, now time.Time) cluster.RoutePlacement {
	if len(route) != model.Stages {
		return cluster.RoutePlacement{}
	}
	round := cluster.RoutePlacement{Model: model.Alias, Bundle: model.Bundle}
	var largestDownload int64
	for _, entry := range route {
		if entry.Additional.Sessions == 0 {
			continue
		}
		stage := discovery.Stage{Model: model.Alias, Bundle: model.Bundle, Rank: entry.Rank}
		target := report.targets[fleetTarget{stage, entry.Host}]
		if target == "" {
			return cluster.RoutePlacement{}
		}
		round.Targets = append(round.Targets, cluster.RouteTarget{Rank: entry.Rank, Peer: target, CacheOnly: entry.DownloadBytes == 0})
		largestDownload = max(largestDownload, entry.DownloadBytes)
	}
	round.ExpiresAt = placementExpiry(now, largestDownload)
	slices.SortFunc(round.Targets, func(a, b cluster.RouteTarget) int { return a.Rank - b.Rank })
	return round
}

func replicaRound(catalog cluster.Catalog, report liveFleetReport, now time.Time) cluster.RoutePlacement {
	var best cluster.RoutePlacement
	var bestPeers int
	var bestBytes int64
	spare := make(map[string]placement.FleetCapacity, len(report.workers))
	for _, worker := range report.workers {
		spare[worker.Host] = worker.Spare
	}
	for _, model := range catalog.Body.Models {
		if !model.UsesRoutePlacement() {
			continue
		}
		for _, input := range report.models {
			if input.Alias != model.Alias {
				continue
			}
			for _, candidate := range input.Candidates {
				for _, entry := range candidate.Stages {
					if entry.Additional.Sessions == 0 || !spare[entry.Host].Fits(entry.Additional) {
						continue
					}
					key := discovery.Stage{Model: model.Alias, Bundle: model.Bundle, Rank: entry.Rank}
					peer := report.targets[fleetTarget{key, entry.Host}]
					if peer == "" || report.serving[key][peer] {
						continue
					}
					peers := len(report.serving[key])
					if len(best.Targets) > 0 && (peers > bestPeers || peers == bestPeers && entry.DownloadBytes >= bestBytes) {
						continue
					}
					bestPeers, bestBytes = peers, entry.DownloadBytes
					best = cluster.RoutePlacement{Model: model.Alias, Bundle: model.Bundle, Replica: true,
						ExpiresAt: placementExpiry(now, entry.DownloadBytes),
						Targets:   []cluster.RouteTarget{{Rank: entry.Rank, Peer: peer, CacheOnly: entry.DownloadBytes == 0}}}
				}
			}
		}
	}
	return best
}

func (m *fleetMonitor) placeOrdered(ctx context.Context, catalog cluster.Catalog, report liveFleetReport) {
	first, waiting := firstIncompleteRoute(catalog, report)
	now := time.Now()
	if routeRoundPending(catalog, report, first, waiting, now) {
		if m.placementTargetLost(ctx, catalog, report) {
			m.savePlacementRound(catalog.Body.Revision, cluster.RoutePlacement{})
		}
		return
	}
	next, publish := nextOrderedRound(catalog, report, now)
	if publish {
		m.savePlacementRound(catalog.Body.Revision, next)
		return
	}
	if waiting {
		// The worker independently confirms that a ready replica will stay
		// before draining the copy whose resources are needed elsewhere.
		m.releaseReplica(ctx, catalog, report)
	}
}

func (m *fleetMonitor) savePlacementRound(revision uint64, round cluster.RoutePlacement) {
	if err := m.publishRound(revision, round); err != nil && !errors.Is(err, cluster.ErrPlacementRevision) {
		log.Printf("publish route placement: %v", err)
	}
}

func (m *fleetMonitor) placementTargetLost(ctx context.Context, catalog cluster.Catalog, report liveFleetReport) bool {
	if m.workerSnapshots == nil {
		return false
	}
	round := catalog.Body.RoutePlacement
	var pending []string
	for _, target := range round.Targets {
		id := discovery.Stage{Model: round.Model, Bundle: round.Bundle, Rank: target.Rank}
		if !report.serving[id][target.Peer] {
			pending = append(pending, target.Peer)
		}
	}
	probes := m.workerSnapshots(ctx, pending)
	if ctx.Err() != nil {
		return false
	}
	if m.missedRound != catalog.Body.Revision {
		m.missedRound, m.missedChecks = catalog.Body.Revision, 0
	}
	for _, id := range pending {
		status := probes[id]
		if !status.Reachable || status.Offer == nil || status.Offer.Paused || status.Offer.Draining {
			m.missedChecks++
			return m.missedChecks >= 2
		}
	}
	m.missedChecks = 0
	return false
}

func (m *fleetMonitor) releaseReplica(ctx context.Context, catalog cluster.Catalog, report liveFleetReport) {
	if m.retire == nil {
		return
	}
	for _, model := range slices.Backward(catalog.Body.Models) {
		if !model.UsesRoutePlacement() || !routeReady(report, model.Alias) {
			continue
		}
		for rank := range model.Stages {
			id := discovery.Stage{Model: model.Alias, Bundle: model.Bundle, Rank: rank}
			if len(report.serving[id]) < 2 || len(report.ready[id]) < 2 {
				continue
			}
			var holders []string
			for peer := range report.ready[id] {
				holders = append(holders, peer)
			}
			slices.Sort(holders)
			var keep string
			for _, recommendation := range report.Plan.Models {
				if recommendation.Alias != model.Alias {
					continue
				}
				for _, current := range recommendation.CurrentStages {
					if current.Rank == rank {
						keep = report.resident[fleetTarget{id, current.Host}]
						break
					}
				}
			}
			if !report.ready[id][keep] {
				continue
			}
			source := holders[0]
			if source == keep {
				source = holders[1]
			}
			check, stop := context.WithTimeout(ctx, 13*time.Second)
			_ = m.retire(check, source, cluster.StageHandoff{
				Revision: catalog.Body.Revision, Model: id.Model, Bundle: id.Bundle, Rank: id.Rank, Replacement: keep,
			})
			stop()
			return
		}
	}
}
