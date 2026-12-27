package placement

import (
	"cmp"
	"fmt"
	"slices"
)

// FleetCapacity is spare capacity after all running workloads have been
// accounted for. It excludes resources that a handoff might free later.
type FleetCapacity struct {
	MemoryBytes int64 `json:"memory_bytes"`
	CacheBytes  int64 `json:"cache_bytes"`
	Sessions    int64 `json:"sessions"`
}

func (c FleetCapacity) valid() bool {
	return c.MemoryBytes >= 0 && c.MemoryBytes <= 1<<50 &&
		c.CacheBytes >= 0 && c.CacheBytes <= 1<<50 && c.Sessions >= 0 && c.Sessions <= 1<<16
}

func (c FleetCapacity) Fits(d FleetCapacity) bool {
	return c.MemoryBytes >= d.MemoryBytes && c.CacheBytes >= d.CacheBytes && c.Sessions >= d.Sessions
}

func (c FleetCapacity) plus(d FleetCapacity) FleetCapacity {
	return FleetCapacity{c.MemoryBytes + d.MemoryBytes, c.CacheBytes + d.CacheBytes, c.Sessions + d.Sessions}
}

func (c FleetCapacity) minus(d FleetCapacity) FleetCapacity {
	return FleetCapacity{c.MemoryBytes - d.MemoryBytes, c.CacheBytes - d.CacheBytes, c.Sessions - d.Sessions}
}

type FleetWorker struct {
	Host  string        `json:"host"`
	Spare FleetCapacity `json:"spare"`
}

// FleetStage identifies one rank of the existing signed layout. Additional
// costs measure what would be needed before switching traffic. A verified
// cached stage can have zero download bytes and still require memory.
type FleetStage struct {
	Rank          int           `json:"rank"`
	Host          string        `json:"host"`
	Additional    FleetCapacity `json:"additional"`
	DownloadBytes int64         `json:"download_bytes"`
}

type FleetRoute struct {
	Stages          []FleetStage `json:"stages"`
	EstimatedMillis int64        `json:"estimated_millis,omitempty"`
}

type FleetModel struct {
	Alias      string       `json:"alias"`
	Bundle     string       `json:"bundle"`
	RankCount  int          `json:"-"`
	Current    FleetRoute   `json:"current"`
	Candidates []FleetRoute `json:"candidates"`
	// SoleReadyHosts records ranks with one confirmed serving host.
	SoleReadyHosts map[int]string `json:"-"`
}

type FleetRecommendation struct {
	Alias             string       `json:"alias"`
	Status            string       `json:"status"`
	CurrentRouteReady bool         `json:"current_route_ready"`
	CurrentStages     []FleetStage `json:"current_stages,omitempty"`
	Stages            []FleetStage `json:"stages,omitempty"`
	Backup            *FleetStage  `json:"backup,omitempty"`
	EstimatedMillis   int64        `json:"estimated_millis,omitempty"`
	DownloadBytes     int64        `json:"download_bytes"`
}

type FleetPlan struct {
	Models        []FleetRecommendation `json:"models"`
	Remaining     []FleetWorker         `json:"remaining"`
	DownloadBytes int64                 `json:"download_bytes"`
	SearchLimited bool                  `json:"search_limited"`
}

type fleetChoice struct {
	route  FleetRoute
	backup *FleetStage
	uses   map[string]FleetCapacity
	score  fleetScore
}

type fleetScore struct {
	covered, backups, replacements, savedHops int
	download, improvement                     int64
}

func (s fleetScore) add(o fleetScore) fleetScore {
	return fleetScore{
		covered: s.covered + o.covered, replacements: s.replacements + o.replacements,
		backups:   s.backups + o.backups,
		savedHops: s.savedHops + o.savedHops, download: s.download + o.download,
		improvement: s.improvement + o.improvement,
	}
}

func (s fleetScore) compare(o fleetScore) int {
	if s.covered != o.covered {
		return cmp.Compare(s.covered, o.covered)
	}
	if s.download != o.download {
		return cmp.Compare(o.download, s.download)
	}
	if s.backups != o.backups {
		return cmp.Compare(s.backups, o.backups)
	}
	if s.improvement != o.improvement {
		return cmp.Compare(s.improvement, o.improvement)
	}
	if s.savedHops != o.savedHops {
		return cmp.Compare(s.savedHops, o.savedHops)
	}
	return cmp.Compare(o.replacements, s.replacements)
}

func prepareFleetChoices(model FleetModel, spare map[string]FleetCapacity) ([]fleetChoice, error) {
	if model.Alias == "" || model.RankCount < 1 || model.RankCount > 256 || len(model.Candidates) > 64 {
		return nil, fmt.Errorf("invalid placement model %q", model.Alias)
	}
	if model.Current.EstimatedMillis < 0 || model.Current.EstimatedMillis > 1<<40 {
		return nil, fmt.Errorf("%s: invalid current route timing", model.Alias)
	}
	current := make(map[int]string, len(model.Current.Stages))
	for _, s := range model.Current.Stages {
		if s.Rank < 0 || s.Rank >= model.RankCount || s.Host == "" || current[s.Rank] != "" ||
			s.Additional != (FleetCapacity{}) || s.DownloadBytes != 0 {
			return nil, fmt.Errorf("%s: invalid current assignment for rank %d", model.Alias, s.Rank)
		}
		current[s.Rank] = s.Host
	}
	// Every model has a fallback. A complete serving route stays available
	// without allocating its already-reserved resources a second time.
	choices := []fleetChoice{{}}
	if len(current) == model.RankCount {
		choices[0] = fleetChoice{route: model.Current, score: fleetScore{covered: 1}}
	}
	for i, route := range model.Candidates {
		if len(route.Stages) != model.RankCount || route.EstimatedMillis < 0 || route.EstimatedMillis > 1<<40 {
			return nil, fmt.Errorf("%s: candidate %d has an invalid rank count or timing", model.Alias, i)
		}
		c := fleetChoice{route: route, uses: make(map[string]FleetCapacity), score: fleetScore{covered: 1}}
		seen := make([]bool, model.RankCount)
		var changed FleetStage
		for _, s := range route.Stages {
			if s.Rank < 0 || s.Rank >= model.RankCount || s.Host == "" || seen[s.Rank] ||
				!s.Additional.valid() || s.DownloadBytes < 0 || s.DownloadBytes > 1<<46 {
				return nil, fmt.Errorf("%s: candidate %d has an invalid or duplicate rank %d", model.Alias, i, s.Rank)
			}
			seen[s.Rank] = true
			if current[s.Rank] == s.Host {
				if s.Additional != (FleetCapacity{}) || s.DownloadBytes != 0 {
					return nil, fmt.Errorf("%s: reused rank %d must have zero additional cost", model.Alias, s.Rank)
				}
				continue
			}
			if _, ok := spare[s.Host]; !ok || s.Additional.MemoryBytes == 0 || s.Additional.Sessions == 0 {
				return nil, fmt.Errorf("%s: candidate %d has no valid worker offer or cost for rank %d", model.Alias, i, s.Rank)
			}
			c.uses[s.Host] = c.uses[s.Host].plus(s.Additional)
			c.score.download += s.DownloadBytes
			c.score.replacements++
			changed = s
		}
		if c.score.replacements == 0 {
			continue
		}
		if len(current) == model.RankCount && c.score.replacements == 1 &&
			changed.DownloadBytes == 0 && changed.Additional.CacheBytes == 0 &&
			model.SoleReadyHosts[changed.Rank] == current[changed.Rank] {
			choices = append(choices, fleetChoice{
				route: model.Current, backup: &changed, uses: c.uses,
				score: fleetScore{covered: 1, backups: 1},
			})
		}
		if model.Current.EstimatedMillis > 0 && route.EstimatedMillis > 0 && len(current) == model.RankCount {
			c.score.improvement = model.Current.EstimatedMillis - route.EstimatedMillis
		}
		if len(current) == model.RankCount {
			next := make([]string, model.RankCount)
			for _, stage := range route.Stages {
				next[stage.Rank] = stage.Host
			}
			for rank := 1; rank < model.RankCount; rank++ {
				if current[rank-1] != current[rank] {
					c.score.savedHops++
				}
				if next[rank-1] != next[rank] {
					c.score.savedHops--
				}
			}
		}
		choices = append(choices, c)
	}
	slices.SortStableFunc(choices, func(a, b fleetChoice) int { return b.score.compare(a.score) })
	return choices, nil
}

func fleetFits(spare map[string]FleetCapacity, choice fleetChoice) bool {
	for host, need := range choice.uses {
		if !spare[host].Fits(need) {
			return false
		}
	}
	return true
}

// PlanFleet compares complete routes across all models using one ledger per
// physical host. It never spends capacity expected from a retiring route.
func PlanFleet(workers []FleetWorker, models []FleetModel) (FleetPlan, error) {
	const searchLimit = 20_000
	plan := FleetPlan{Models: make([]FleetRecommendation, 0, len(models)), Remaining: slices.Clone(workers)}
	if len(models) > 128 || len(workers) > 128 {
		return plan, fmt.Errorf("placement snapshots support at most 128 models and 128 workers")
	}
	spare := make(map[string]FleetCapacity, len(workers))
	for _, w := range workers {
		if _, exists := spare[w.Host]; exists || w.Host == "" || !w.Spare.valid() {
			return plan, fmt.Errorf("invalid or duplicate worker offer %q", w.Host)
		}
		spare[w.Host] = w.Spare
	}
	models = slices.Clone(models)
	slices.SortFunc(models, func(a, b FleetModel) int { return cmp.Compare(a.Alias, b.Alias) })
	options := make([][]fleetChoice, len(models))
	best := make([]fleetChoice, len(models))
	selected := make([]fleetChoice, len(models))
	var bestScore fleetScore
	for i, m := range models {
		if i > 0 && m.Alias == models[i-1].Alias {
			return plan, fmt.Errorf("duplicate placement model %q", m.Alias)
		}
		choices, err := prepareFleetChoices(m, spare)
		if err != nil {
			return plan, err
		}
		options[i] = choices
		for _, c := range choices {
			if len(c.uses) == 0 {
				best[i] = c
				bestScore = bestScore.add(c.score)
				break
			}
		}
	}

	// A per-model optimistic bound ignores contention. If even that cannot
	// beat the best plan, no visit below this branch can change the result.
	bound := make([]fleetScore, len(models)+1)
	for i := len(models) - 1; i >= 0; i-- {
		bound[i] = bound[i+1].add(options[i][0].score)
	}
	visits := 0
	var visit func(int, fleetScore)
	visit = func(i int, score fleetScore) {
		if score.add(bound[i]).compare(bestScore) <= 0 {
			return
		}
		if i == len(models) {
			copy(best, selected)
			bestScore = score
			return
		}
		if visits == searchLimit {
			plan.SearchLimited = true
			return
		}
		visits++
		for _, choice := range options[i] {
			if plan.SearchLimited {
				break
			}
			if !fleetFits(spare, choice) {
				continue
			}
			for host, need := range choice.uses {
				spare[host] = spare[host].minus(need)
			}
			selected[i] = choice
			visit(i+1, score.add(choice.score))
			for host, need := range choice.uses {
				spare[host] = spare[host].plus(need)
			}
		}
	}
	visit(0, fleetScore{})
	for i, m := range models {
		choice := best[i]
		r := FleetRecommendation{Alias: m.Alias, Status: "waiting", CurrentRouteReady: len(m.Current.Stages) == m.RankCount,
			CurrentStages: slices.Clone(m.Current.Stages), Stages: slices.Clone(choice.route.Stages),
			EstimatedMillis: choice.route.EstimatedMillis, DownloadBytes: choice.score.download}
		if choice.score.covered > 0 {
			r.Status = "keep"
			if choice.score.replacements > 0 {
				r.Status = "prewarm"
			}
		}
		if choice.backup != nil {
			backup := *choice.backup
			r.Backup = &backup
			r.Status = "replica"
		}
		byRank := func(a, b FleetStage) int { return cmp.Compare(a.Rank, b.Rank) }
		slices.SortFunc(r.CurrentStages, byRank)
		slices.SortFunc(r.Stages, byRank)
		for host, need := range choice.uses {
			spare[host] = spare[host].minus(need)
		}
		plan.Models = append(plan.Models, r)
		plan.DownloadBytes += r.DownloadBytes
	}
	for i := range plan.Remaining {
		plan.Remaining[i].Spare = spare[plan.Remaining[i].Host]
	}
	return plan, nil
}
