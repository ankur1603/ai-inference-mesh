package main

import (
	"cmp"
	"context"
	"log"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/peerstage"
	"ai-inference-mesh/internal/placement"
)

type fleetTarget struct {
	stage discovery.Stage
	host  string
}

type liveFleetReport struct {
	Revision   uint64                        `json:"catalog_revision"`
	CheckedAt  time.Time                     `json:"checked_at"`
	Plan       placement.FleetPlan           `json:"plan"`
	Names      map[string]string             `json:"workers"`
	Coverage   map[string]liveModelPlacement `json:"coverage"`
	targets    map[fleetTarget]string
	resident   map[fleetTarget]string
	ready      map[discovery.Stage]map[string]bool
	serving    map[discovery.Stage]map[string]bool
	models     []placement.FleetModel
	workers    []placement.FleetWorker
	RouteState map[string]string       `json:"route_first_state,omitempty"`
	RouteRound *cluster.RoutePlacement `json:"route_round,omitempty"`
}

type fleetInspector struct {
	capacity func(context.Context) []discovery.CapacityProvider
	cached   func(context.Context, discovery.Stage) []string
	inspect  func(context.Context, cluster.Model) peerstage.Availability
	assets   func(context.Context, cluster.Model) []assignment
}

func fleetTargets(providers []discovery.CapacityProvider) ([]placement.FleetWorker, map[string]string, map[string]string) {
	hosts := make(map[string]string)
	names := make(map[string]string)
	spare := make(map[string]placement.FleetCapacity)
	for _, provider := range providers {
		o := provider.Offer
		hosts[provider.Peer] = o.Host
		if o.Name != "" {
			names[o.Host] = o.Name
		}
		if o.Fleet == nil {
			continue
		}
		next := *o.Fleet
		if cur, ok := spare[o.Host]; ok {
			next.MemoryBytes = min(cur.MemoryBytes, next.MemoryBytes)
			next.CacheBytes = min(cur.CacheBytes, next.CacheBytes)
			next.Sessions = min(cur.Sessions, next.Sessions)
		}
		spare[o.Host] = next
	}
	workers := make([]placement.FleetWorker, 0, len(spare))
	for host, available := range spare {
		workers = append(workers, placement.FleetWorker{Host: host, Spare: available})
	}
	slices.SortFunc(workers, func(a, b placement.FleetWorker) int { return cmp.Compare(a.Host, b.Host) })
	return workers, hosts, names
}

func fleetHost(id string, hosts map[string]string) string {
	if host := hosts[id]; host != "" {
		return host
	}
	return "peer/" + id
}

func fleetCurrent(model cluster.Model, coverage peerstage.Availability, hosts map[string]string) []placement.FleetStage {
	var stages []placement.FleetStage
	for _, stage := range coverage.Stages {
		if stage.Rank < 0 || stage.Rank >= model.Stages {
			continue
		}
		// Pick one existing replica deterministically. Busy replicas are still
		// resident and already charged against the worker's memory offer.
		var ready []string
		for _, p := range stage.Peers {
			if (p.State != "Ready" && p.State != "Busy") || p.Identity == nil || p.Identity.ID == "" {
				continue
			}
			ready = append(ready, fleetHost(p.Identity.ID, hosts))
		}
		if len(ready) != 0 {
			slices.Sort(ready)
			stages = append(stages, placement.FleetStage{Rank: stage.Rank, Host: ready[0]})
		}
	}
	return stages
}

func fleetSoleReadyHosts(coverage peerstage.Availability, hosts map[string]string) map[int]string {
	if !coverage.Ready() {
		return nil
	}
	result := make(map[int]string)
	for _, stage := range coverage.Stages {
		var sole string
		ready := false
		for _, peer := range stage.Peers {
			if peer.State != "Ready" && peer.State != "Busy" {
				continue
			}
			host := ""
			if peer.Identity != nil {
				host = hosts[peer.Identity.ID]
			}
			if host == "" || (sole != "" && sole != host) {
				sole = ""
				break
			}
			sole = host
			ready = ready || peer.State == "Ready"
		}
		if ready && sole != "" {
			result[stage.Rank] = sole
		}
	}
	return result
}

func fleetAlternatives(current []placement.FleetStage, choices [][]placement.FleetStage, spare map[string]placement.FleetCapacity, distinct bool) []placement.FleetRoute {
	const maxChoices = 64
	// A healthy route can swap one rank per round. An incomplete model
	// needs a complete proposal covering every missing rank.
	if len(current) == len(choices) {
		var alternatives []placement.FleetRoute
		for _, stage := range current {
			for _, next := range choices[stage.Rank] {
				replacement := slices.Clone(current)
				for i := range replacement {
					if replacement[i].Rank == next.Rank {
						replacement[i] = next
						break
					}
				}
				alternatives = append(alternatives, placement.FleetRoute{Stages: replacement})
				if len(alternatives) == maxChoices {
					return alternatives
				}
			}
		}
		return alternatives
	}
	occupied := make(map[string]bool)
	for _, stage := range current {
		occupied[stage.Host] = true
		choices[stage.Rank] = []placement.FleetStage{stage}
	}
	for _, options := range choices {
		if len(options) == 0 {
			return nil
		}
	}
	var alternatives []placement.FleetRoute
	path := make([]placement.FleetStage, len(choices))
	remaining := make(map[string]placement.FleetCapacity, len(spare))
	for host, resources := range spare {
		remaining[host] = resources
	}
	visits := 0
	var visit func(int)
	visit = func(rank int) {
		if rank == len(choices) {
			alternatives = append(alternatives, placement.FleetRoute{Stages: slices.Clone(path)})
			return
		}
		for _, stage := range choices[rank] {
			if len(alternatives) == maxChoices || visits >= 4096 {
				break
			}
			visits++
			newStage := distinct && stage.Additional.Sessions > 0
			left := remaining[stage.Host]
			if newStage && occupied[stage.Host] || !left.Fits(stage.Additional) {
				continue
			}
			remaining[stage.Host] = placement.FleetCapacity{
				MemoryBytes: left.MemoryBytes - stage.Additional.MemoryBytes,
				CacheBytes:  left.CacheBytes - stage.Additional.CacheBytes,
				Sessions:    left.Sessions - stage.Additional.Sessions,
			}
			path[rank] = stage
			if newStage {
				occupied[stage.Host] = true
			}
			visit(rank + 1)
			if newStage {
				delete(occupied, stage.Host)
			}
			remaining[stage.Host] = left
		}
	}
	visit(0)
	return alternatives
}

func fleetStageChoices(asset assignment, offers []discovery.CapacityProvider, cached []string, occupant string, resident map[fleetTarget]bool, separateHosts ...bool) ([]placement.FleetStage, map[string]string) {
	stage := asset.stage()
	cache := make(map[string]bool, len(cached))
	for _, id := range cached {
		cache[id] = true
	}
	weight, state := asset.memoryInputs()
	if asset.model.ContextTokens == 0 {
		state *= 2
	}
	disk, download := asset.diskBytes(), asset.diskBytes()
	if asset.hub != nil {
		disk, _, download = asset.hub.Sizes(asset.rank)
	}
	used := make(map[string]bool)
	ordered := len(separateHosts) > 0 && separateHosts[0]
	if ordered {
		for target := range resident {
			if target.stage.Model == stage.Model {
				used[target.host] = true
			}
		}
	}
	best := make(map[string]placement.FleetStage)
	targets := make(map[string]string)
	for _, provider := range offers {
		offer := provider.Offer
		if offer.Fleet == nil || ordered && !offer.RouteFirstPlacement || offer.Host == occupant || used[offer.Host] ||
			resident[fleetTarget{stage, offer.Host}] || weight > offer.Weights ||
			(asset.hub != nil && asset.hub.RuntimeBlocker(offer) != "") {
			continue
		}
		if offer.Native() && (asset.hub == nil || !asset.hub.NativeStage(asset.rank, offer.NativeEndpoints)) {
			continue
		}
		memory, scratch := offer.StageCost(weight, state)
		next := placement.FleetStage{Rank: stage.Rank, Host: offer.Host, DownloadBytes: download,
			Additional: placement.FleetCapacity{MemoryBytes: memory, CacheBytes: disk + scratch, Sessions: 1}}
		if cache[provider.Peer] {
			next.Additional.CacheBytes, next.DownloadBytes = scratch, 0
		}
		if !offer.Fleet.Fits(next.Additional) || (offer.Download > 0 && next.DownloadBytes > offer.Download) {
			continue
		}
		if prior, found := best[offer.Host]; found && (prior.DownloadBytes < next.DownloadBytes || prior.DownloadBytes == next.DownloadBytes && targets[offer.Host] < provider.Peer) {
			continue
		}
		best[offer.Host] = next
		targets[offer.Host] = provider.Peer
	}
	options := make([]placement.FleetStage, 0, len(best))
	for _, next := range best {
		options = append(options, next)
	}
	slices.SortFunc(options, func(a, b placement.FleetStage) int {
		return cmp.Or(cmp.Compare(a.DownloadBytes, b.DownloadBytes), cmp.Compare(a.Host, b.Host))
	})
	return options, targets
}

func (f fleetInspector) collect(ctx context.Context, catalog cluster.Catalog) (liveFleetReport, error) {
	offers := f.capacity(ctx)
	workers, hosts, names := fleetTargets(offers)
	spare := make(map[string]placement.FleetCapacity, len(workers))
	for _, worker := range workers {
		spare[worker.Host] = worker.Spare
	}
	out := liveFleetReport{
		Revision: catalog.Body.Revision, Names: names, targets: make(map[fleetTarget]string),
		resident: make(map[fleetTarget]string), ready: make(map[discovery.Stage]map[string]bool),
		serving:  make(map[discovery.Stage]map[string]bool),
		Coverage: make(map[string]liveModelPlacement, len(catalog.Body.Models)),
	}
	models := make([]placement.FleetModel, len(catalog.Body.Models))
	// Retain one peer per physical host for each cache hit. The worker's
	// signed catalog and runtime capability checks still govern admission.
	var targets sync.Mutex
	group := new(errgroup.Group)
	group.SetLimit(3)
	for i, model := range catalog.Body.Models {
		group.Go(func() error {
			coverage := f.inspect(ctx, model)
			observed := livePlacementCoverage(model, coverage)
			current := fleetCurrent(model, coverage, hosts)
			if len(current) == model.Stages && !coverage.Ready() && coverage.State != "Busy" {
				// Individual ready ranks do not establish a compatible route.
				current = nil
			}
			targets.Lock()
			out.Coverage[model.Alias] = observed
			for _, stage := range coverage.Stages {
				id := discovery.Stage{Model: model.Alias, Bundle: model.Bundle, Rank: stage.Rank}
				for _, p := range stage.Peers {
					if p.Identity == nil || p.Identity.ID == "" || (p.State != "Ready" && p.State != "Busy") {
						continue
					}
					key := fleetTarget{id, fleetHost(p.Identity.ID, hosts)}
					if old := out.resident[key]; old == "" || p.Identity.ID < old {
						out.resident[key] = p.Identity.ID
					}
					if out.serving[id] == nil {
						out.serving[id] = make(map[string]bool)
					}
					out.serving[id][p.Identity.ID] = true
					if p.State == "Ready" {
						if out.ready[id] == nil {
							out.ready[id] = make(map[string]bool)
						}
						out.ready[id][p.Identity.ID] = true
					}
				}
			}
			targets.Unlock()
			input := placement.FleetModel{Alias: model.Alias, Bundle: model.Bundle, RankCount: model.Stages,
				Current: placement.FleetRoute{Stages: current}}
			models[i] = input
			if len(workers) == 0 || model.Capability != "" || ctx.Err() != nil {
				return nil
			}

			residentRanks := make(map[fleetTarget]bool)
			for _, stage := range coverage.Stages {
				id := discovery.Stage{Model: model.Alias, Bundle: model.Bundle, Rank: stage.Rank}
				for _, provider := range stage.Peers {
					if provider.Identity != nil && (provider.State == "Ready" || provider.State == "Busy") {
						residentRanks[fleetTarget{id, fleetHost(provider.Identity.ID, hosts)}] = true
					}
				}
			}
			occupants := make(map[int]string, len(current))
			for _, stage := range current {
				occupants[stage.Rank] = stage.Host
			}
			choices := make([][]placement.FleetStage, model.Stages)
			assets := f.assets(ctx, model)
			cached := make([][]string, len(assets))
			var lookups errgroup.Group
			lookups.SetLimit(4)
			for i, asset := range assets {
				lookups.Go(func() error {
					if ctx.Err() == nil {
						cached[i] = f.cached(ctx, asset.stage())
					}
					return nil
				})
			}
			_ = lookups.Wait()
			for i, asset := range assets {
				stage := asset.stage()
				options, cachedPeers := fleetStageChoices(asset, offers, cached[i], occupants[stage.Rank], residentRanks, catalog.Body.RoutePlacement != nil && model.UsesRoutePlacement())
				choices[stage.Rank] = options
				targets.Lock()
				for host, peer := range cachedPeers {
					out.targets[fleetTarget{stage, host}] = peer
				}
				targets.Unlock()
			}
			input.SoleReadyHosts = fleetSoleReadyHosts(coverage, hosts)
			input.Candidates = fleetAlternatives(current, choices, spare, catalog.Body.RoutePlacement != nil && model.UsesRoutePlacement())
			models[i] = input
			return nil
		})
	}
	_ = group.Wait()
	if ctx.Err() != nil {
		return liveFleetReport{}, ctx.Err()
	}
	plan, err := placement.PlanFleet(workers, models)
	out.Plan, out.CheckedAt, out.models, out.workers = plan, time.Now(), models, workers
	out.RouteState = routeFirstStates(catalog, out, out.CheckedAt)
	out.RouteRound = catalog.Body.RoutePlacement
	if out.RouteRound != nil {
		order := make(map[string]int, len(catalog.Body.Models))
		for i, model := range catalog.Body.Models {
			order[model.Alias] = i
		}
		slices.SortFunc(out.Plan.Models, func(a, b placement.FleetRecommendation) int {
			return cmp.Compare(order[a.Alias], order[b.Alias])
		})
	}
	return out, err
}

type fleetMonitor struct {
	current         func() (cluster.Catalog, bool)
	inspector       fleetInspector
	wake            func(context.Context, discovery.Stage, string) bool
	retire          func(context.Context, string, cluster.StageHandoff) error
	publishRound    func(uint64, cluster.RoutePlacement) error
	workerSnapshots func(context.Context, []string) map[string]discovery.WorkerSnapshot
	missedRound     uint64
	missedChecks    int
	autoWarm        bool
	latest          atomic.Pointer[liveFleetReport]
}

func (m *fleetMonitor) run(ctx context.Context) {
	tick := time.NewTicker(45 * time.Second)
	defer tick.Stop()
	var lastWarm time.Time
	var pending []pendingFleetHandoff
	for ctx.Err() == nil {
		catalog, ok := m.current()
		if ok {
			check, cancel := context.WithTimeout(ctx, 25*time.Second)
			report, err := m.inspector.collect(check, catalog)
			cancel()
			current, _ := m.current()
			if err == nil && current.Body.Revision == report.Revision {
				m.latest.Store(&report)
				// Give the workers a full admission/reconciliation window
				// before taking another copy of the shared capacity ledger.
				if catalog.Body.RoutePlacement != nil && m.publishRound != nil {
					m.placeOrdered(ctx, current, report)
				} else if m.autoWarm {
					pending = m.finishHandoffs(ctx, report, pending)
					if len(pending) == 0 && !report.Plan.SearchLimited && time.Since(lastWarm) >= 2*time.Minute {
						var sent bool
						pending, sent = m.warm(ctx, current, report)
						if sent {
							lastWarm = time.Now()
						}
					}
				}
			} else if err != nil && ctx.Err() == nil {
				log.Printf("placement inventory: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

type pendingFleetHandoff struct {
	stage    discovery.Stage
	from     fleetTarget
	source   string
	target   string
	revision uint64
	deadline time.Time
}

func (m *fleetMonitor) finishHandoffs(ctx context.Context, report liveFleetReport, pending []pendingFleetHandoff) []pendingFleetHandoff {
	remaining := pending[:0]
	for _, work := range pending {
		if work.revision != report.Revision || time.Now().After(work.deadline) ||
			report.resident[work.from] != work.source {
			continue
		}
		if report.ready[work.stage][work.target] {
			current, _ := m.current()
			if current.Body.Revision != work.revision || ctx.Err() != nil {
				continue
			}
			err := m.retire(ctx, work.source, cluster.StageHandoff{
				Revision: work.revision, Model: work.stage.Model, Bundle: work.stage.Bundle,
				Rank: work.stage.Rank, Replacement: work.target,
			})
			if err == nil {
				log.Printf("placement handed off %s stage %d to %s", work.stage.Model, work.stage.Rank, work.target)
				continue
			}
			log.Printf("placement kept %s stage %d: %v", work.stage.Model, work.stage.Rank, err)
		}
		remaining = append(remaining, work)
	}
	return remaining
}

func (m *fleetMonitor) warm(ctx context.Context, catalog cluster.Catalog, report liveFleetReport) ([]pendingFleetHandoff, bool) {
	models := make(map[string]cluster.Model, len(catalog.Body.Models))
	for _, model := range catalog.Body.Models {
		models[model.Alias] = model
	}
	sent := 0
	var pending []pendingFleetHandoff
	for _, recommendation := range report.Plan.Models {
		if recommendation.Status != "prewarm" || recommendation.DownloadBytes != 0 {
			continue
		}
		model := models[recommendation.Alias]
		if model.ScaleToZero {
			continue
		}
		for _, rank := range recommendation.Stages {
			if rank.Additional.Sessions == 0 {
				continue
			}
			current, _ := m.current()
			if ctx.Err() != nil || current.Body.Revision != report.Revision || sent == 4 {
				return pending, sent != 0
			}
			stage := discovery.Stage{Model: model.Alias, Bundle: model.Bundle, Rank: rank.Rank}
			if target := report.targets[fleetTarget{stage, rank.Host}]; target != "" {
				check, cancel := context.WithTimeout(ctx, 3*time.Second)
				warming := m.wake(check, stage, target)
				cancel()
				if warming {
					sent++
					for _, previous := range recommendation.CurrentStages {
						if previous.Rank != stage.Rank {
							continue
						}
						from := fleetTarget{stage, previous.Host}
						if source := report.resident[from]; source != "" && source != target {
							pending = append(pending, pendingFleetHandoff{
								stage: stage, from: from, source: source, target: target,
								revision: report.Revision, deadline: time.Now().Add(4 * time.Minute),
							})
						}
					}
					log.Printf("placement prewarming %s stage %d on %s", stage.Model, stage.Rank, target)
				}
			}
		}
	}
	return pending, sent != 0
}
