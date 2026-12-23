package peerstage

import (
	"cmp"
	"slices"
	"strings"
	"sync"
	"time"

	"ai-inference-mesh/internal/telemetry"
)

type stageHop struct{ from, to string }

type hopSample struct {
	msPerMiB float64
	at       time.Time
}

// Credentials share this bounded cache across requests on the same node.
type routeTimings struct {
	mu      sync.Mutex
	samples map[stageHop]hopSample
}

const hopSampleTTL = 5 * time.Minute

func (t *routeTimings) record(hop stageHop, transfer *telemetry.PrefillTransfer, now time.Time) {
	if t == nil || transfer == nil || sameStageDevice(hop.from, hop.to) ||
		transfer.Bytes < 64<<10 || transfer.Bytes > 1<<30 || transfer.WaitMS <= 0 || transfer.WaitMS > 600_000 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.samples == nil {
		t.samples = make(map[stageHop]hopSample)
	}
	rate := float64(transfer.WaitMS) * (1 << 20) / float64(transfer.Bytes)
	if prior, ok := t.samples[hop]; ok && now.Sub(prior.at) < hopSampleTTL {
		rate = prior.msPerMiB*0.6 + rate*0.4
	}
	const maxHopSamples = 256
	if _, ok := t.samples[hop]; !ok && len(t.samples) >= maxHopSamples {
		var oldest stageHop
		var at time.Time
		for candidate, sample := range t.samples {
			if at.IsZero() || sample.at.Before(at) {
				oldest, at = candidate, sample.at
			}
		}
		delete(t.samples, oldest)
	}
	t.samples[hop] = hopSample{rate, now}
}

func (t *routeTimings) recent(now time.Time) map[stageHop]float64 {
	rates := make(map[stageHop]float64)
	if t != nil {
		t.mu.Lock()
		defer t.mu.Unlock()
		for hop, sample := range t.samples {
			if now.Sub(sample.at) < hopSampleTTL {
				rates[hop] = sample.msPerMiB
			}
		}
	}
	return rates
}

func sameStageDevice(a, b string) bool {
	first, ok := strings.CutPrefix(a, "stage-p2p:")
	second, other := strings.CutPrefix(b, "stage-p2p:")
	left, _, _ := strings.Cut(first, "/")
	right, _, _ := strings.Cut(second, "/")
	return ok && other && left != "" && left == right
}

type stagePathCost struct {
	crossings int
	wait      float64
}

func compareStagePaths(a, b stagePathCost) int {
	if n := cmp.Compare(a.crossings, b.crossings); n != 0 {
		return n
	}
	return cmp.Compare(a.wait, b.wait)
}

type routePreference struct {
	prefix  []map[string]stagePathCost
	rates   map[stageHop]float64
	typical float64
}

// First minimize device crossings. Use recent normalized waits as a
// tiebreaker, with the median observed rate for unmeasured alternatives.
func preferStageRoutes(candidates [][]string, rates map[stageHop]float64) routePreference {
	p := routePreference{prefix: make([]map[string]stagePathCost, len(candidates)), rates: rates}
	var observed []float64
	// Estimate only from links that could appear in this route.
	for rank := 1; rank < len(candidates); rank++ {
		for _, from := range candidates[rank-1] {
			for _, to := range candidates[rank] {
				if rate, ok := rates[stageHop{from, to}]; ok {
					observed = append(observed, rate)
				}
			}
		}
	}
	if len(observed) != 0 {
		slices.Sort(observed)
		p.typical = observed[len(observed)/2]
	}
	for rank, addresses := range candidates {
		p.prefix[rank] = make(map[string]stagePathCost, len(addresses))
		for _, address := range addresses {
			var best stagePathCost
			if rank > 0 {
				first := true
				for _, previous := range candidates[rank-1] {
					cost := p.step(p.prefix[rank-1][previous], previous, address)
					if first || compareStagePaths(cost, best) < 0 {
						best, first = cost, false
					}
				}
			}
			p.prefix[rank][address] = best
		}
	}
	return p
}

func (p routePreference) step(cost stagePathCost, from, to string) stagePathCost {
	if to == "" || sameStageDevice(from, to) {
		return cost
	}
	rate, ok := p.rates[stageHop{from, to}]
	if !ok {
		rate = p.typical
	}
	return stagePathCost{cost.crossings + 1, cost.wait + rate}
}

func (p routePreference) order(rank int, addresses []string, next string) []string {
	if len(p.prefix) == 0 || len(addresses) < 2 {
		return addresses
	}
	ordered := slices.Clone(addresses)
	slices.SortStableFunc(ordered, func(a, b string) int {
		return compareStagePaths(p.step(p.prefix[rank][a], a, next), p.step(p.prefix[rank][b], b, next))
	})
	return ordered
}
