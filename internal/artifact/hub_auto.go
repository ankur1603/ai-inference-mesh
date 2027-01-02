package artifact

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"ai-inference-mesh/internal/placement"
)

// AutoHub plans from signed-revision metadata and live capacity offers.
func AutoHub(ctx context.Context, repo, revision string, offers []placement.Offer) (HubPlan, []int, error) {
	if len(offers) == 0 {
		return HubPlan{}, nil, errors.New("waiting for capacity: auto needs two eligible workers or a configured local launcher")
	}
	source, err := planHubLayout(ctx, repo, revision, 2, HubRangeVersion, nil, &HubInspection{allowHybrid: true})
	if err != nil {
		return HubPlan{}, nil, err
	}
	return placeHub(source, offers)
}

// RuntimeBlocker explains why a worker cannot execute this checkpoint's stages.
func (p HubPlan) RuntimeBlocker(offer placement.Offer) string {
	switch {
	case p.FullContext > 0 && (offer.Runtime != "mlx" || offer.FullContextSessions < p.previewSessions):
		return "Requires an updated MLX worker offering the planned number of full-context sessions"
	case p.QwenMoE && (!offer.QwenMoE || offer.Native()):
		return "Requires an MLX worker with Qwen3 MoE support"
	case p.Hybrid != nil && !offer.HybridText:
		return "Requires hybrid MLX attention"
	case offer.Native() && !p.native:
		return "Requires standard Qwen3 with supported full-precision or affine tensors"
	}
	return ""
}

func (p HubPlan) exclusion(offer placement.Offer) string {
	if !offer.Valid() {
		return "Invalid capacity or unknown runtime profile"
	}
	return p.RuntimeBlocker(offer)
}

func placeHub(source HubPlan, offers []placement.Offer) (HubPlan, []int, error) {
	var eligible []placement.Offer
	for _, o := range offers {
		if source.exclusion(o) == "" {
			// A probed native worker remains eligible for middle layers even
			// when this specific checkpoint's endpoint artifacts are unsupported.
			if !source.nativeEndpoints {
				o.NativeEndpoints = false
			}
			eligible = append(eligible, o)
		}
	}
	hosts := distinctHosts(eligible)
	var local placement.Offer
	endpoints := 0
	for _, o := range hosts {
		if !o.MiddleOnly() {
			endpoints++
		}
		if o.Local && !o.MiddleOnly() {
			local = o
		}
	}
	if source.Hybrid != nil && endpoints < 2 && !local.Valid() {
		return HubPlan{}, nil, errors.New("waiting for capacity: Qwen3.5 needs two hybrid-capable MLX hosts")
	}
	if endpoints == 1 && !local.Valid() && !slices.ContainsFunc(hosts, func(o placement.Offer) bool { return !o.MiddleOnly() && o.DualEndpoint }) {
		return HubPlan{}, nil, errors.New("waiting for capacity: add a second endpoint worker or offer two managed MLX slots with a compatible middle worker")
	}
	if endpoints == 0 {
		return HubPlan{}, nil, errors.New("waiting for capacity: ingress and egress need MLX or a compatible native endpoint runtime")
	}
	if source.KVBytesPerLayer == 0 {
		return HubPlan{}, nil, errors.New("cannot estimate KV memory for this checkpoint")
	}

	layers := make([]int64, source.Layers+1)
	var first, last int64
	for _, stage := range source.Stages {
		for name, tensor := range stage.Ranges {
			bytes := tensor.Offsets[1] - tensor.Offsets[0]
			if stage.Role == "ingress" {
				first += bytes
			} else {
				last += bytes
			}
			if layer, ok := tensorLayer(name); ok {
				layers[layer+1] += bytes
				if stage.Role == "ingress" {
					first -= bytes
				} else {
					last -= bytes
				}
			}
		}
	}
	for i := 1; i < len(layers); i++ {
		layers[i] += layers[i-1]
	}

	if plan, cuts, ok := chooseHubCuts(source, layers, first, last, hosts); ok {
		return plan, cuts, nil
	}
	if local.Valid() {
		// The local launcher can run both workers under the same host ledger.
		local.Memory /= 2
		local.Disk /= 2
		if plan, cuts, ok := chooseHubCuts(source, layers, first, last, []placement.Offer{local, local}); ok {
			return plan, cuts, nil
		}
	}
	return HubPlan{}, nil, fmt.Errorf("waiting for capacity: no complete split fits %d offered worker hosts at a %d-token context", len(hosts), source.plannedContext())
}

func chooseHubCuts(source HubPlan, layers []int64, first, last int64, hosts []placement.Offer) (HubPlan, []int, bool) {
	var endpoints, middle []placement.Offer
	for _, o := range hosts {
		if o.MiddleOnly() {
			middle = append(middle, o)
		} else {
			endpoints = append(endpoints, o)
		}
	}
	// Keep MLX ahead of native endpoint workers for comparable layouts.
	slices.SortStableFunc(endpoints, func(a, b placement.Offer) int {
		if a.Native() == b.Native() {
			return 0
		}
		if a.Native() {
			return 1
		}
		return -1
	})
	// Search by stage count. Middle-only workers still stay between endpoints.
	for count := 2; count <= min(len(hosts)+1, source.Layers); count++ {
		if source.requestedStages != 0 && count != source.requestedStages {
			continue
		}
		for n := max(0, count-len(endpoints)); n <= min(len(middle), count-2); n++ {
			parts := endpoints[:count-n]
			for i := range parts {
				order := slices.Clone(parts)
				order[0], order[i] = order[i], order[0]
				order = slices.Insert(order, len(order)-1, middle[:n]...)
				if plan, cuts, ok := tryRoute(source, layers, first, last, order); ok {
					return plan, cuts, true
				}
			}
		}
		if source.nativeEndpoints && slices.ContainsFunc(endpoints, func(o placement.Offer) bool { return o.NativeEndpoints }) {
			if plan, cuts, ok := tryNativeEndpointOrders(source, layers, first, last, hosts, endpoints, count); ok {
				return plan, cuts, true
			}
		}
		// Managed workers can host both endpoints when at least one other
		// device serves a middle stage. Split the shared offer in half.
		if count >= 3 {
			for _, o := range endpoints {
				if !o.DualEndpoint {
					continue
				}
				between := middle
				if source.FullContext > 0 {
					// Full-context MLX workers can execute middle stages too.
					between = slices.DeleteFunc(slices.Clone(hosts), func(h placement.Offer) bool { return h.Host == o.Host })
				}
				if len(between) < count-2 {
					continue
				}
				o.Memory /= 2
				o.Disk /= 2
				o.Weights /= 2
				order := append([]placement.Offer{o}, between[:count-2]...)
				order = append(order, o)
				if plan, cuts, ok := tryRoute(source, layers, first, last, order); ok {
					return plan, cuts, true
				}
			}
		}
	}
	return HubPlan{}, nil, false
}

// Try additional endpoint pairs when prioritizing MLX would exclude usable
// native workers. Keep the widest offers for any intervening ranks.
func tryNativeEndpointOrders(source HubPlan, layers []int64, first, last int64, hosts, endpoints []placement.Offer, count int) (HubPlan, []int, bool) {
	if count > len(hosts) {
		return HubPlan{}, nil, false
	}
	attempts := 0
	for _, ingress := range endpoints {
		for _, egress := range endpoints {
			if ingress.Host == egress.Host || (!ingress.NativeEndpoints && !egress.NativeEndpoints) {
				continue
			}
			if attempts == 256 {
				return HubPlan{}, nil, false
			}
			attempts++
			order := make([]placement.Offer, 1, count)
			order[0] = ingress
			for _, worker := range hosts {
				if len(order) >= count-1 {
					break
				}
				if worker.Host != ingress.Host && worker.Host != egress.Host {
					order = append(order, worker)
				}
			}
			order = append(order, egress)
			if plan, cuts, ok := tryRoute(source, layers, first, last, order); ok {
				return plan, cuts, true
			}
		}
	}
	return HubPlan{}, nil, false
}

func tryRoute(source HubPlan, layers []int64, first, last int64, order []placement.Offer) (HubPlan, []int, bool) {
	cuts, ok := fitCuts(layers, first, last, source, order)
	if !ok {
		return HubPlan{}, nil, false
	}
	if faster, ok := timedCuts(layers, first, last, source, order, cuts); ok {
		if plan, valid := validateRoute(source, faster, order); valid {
			return plan, faster, true
		}
	}
	plan, valid := validateRoute(source, cuts, order)
	return plan, cuts, valid
}

func validateRoute(source HubPlan, cuts []int, order []placement.Offer) (HubPlan, bool) {
	plan := repartition(source, cuts)
	for rank, host := range order {
		disk, weights, download := plan.Sizes(rank)
		stage := plan.Stages[rank]
		memory, scratch := host.StageCost(weights, plan.StateBytes(stage.Start, stage.End))
		if (plan.FullContext > 0 && (weights > host.Weights || memory > stageMemoryBudget(plan, host))) ||
			(host.Native() && !plan.NativeStage(rank, host.NativeEndpoints)) || disk+scratch > host.Disk || (host.Download > 0 && download > host.Download) || plan.ValidateSelection(rank) != nil {
			return HubPlan{}, false
		}
	}
	plan.hosts = order
	return plan, true
}

// Sort by a conservative bound on transferable weights. A large raw memory
// offer can still have little room for a native stage or a bounded download.
func usableWeights(o placement.Offer) int64 {
	bound := min(o.Weights, o.Memory, o.Disk)
	if o.NativeQ8 {
		bound = min(bound, o.Memory/6, o.Disk/6)
	} else if o.Native() {
		bound = min(bound, o.Memory/25, o.Disk/17)
	}
	if o.Download > 0 {
		bound = min(bound, o.Download)
	}
	return bound
}

func distinctHosts(offers []placement.Offer) []placement.Offer {
	var hosts []placement.Offer
	for _, offer := range offers {
		if offer.Valid() {
			hosts = append(hosts, offer)
		}
	}
	slices.SortFunc(hosts, func(a, b placement.Offer) int {
		if diff := usableWeights(b) - usableWeights(a); diff != 0 {
			if diff > 0 {
				return 1
			}
			return -1
		}
		if a.Host != b.Host {
			return strings.Compare(a.Host, b.Host)
		}
		if a.HybridText != b.HybridText {
			if a.HybridText {
				return -1
			}
			return 1
		}
		if a.DualEndpoint != b.DualEndpoint {
			if a.DualEndpoint {
				return -1
			}
			return 1
		}
		if a.Local != b.Local {
			if a.Local {
				return -1
			}
			return 1
		}
		order := cmp.Or(strings.Compare(a.Runtime, b.Runtime), cmp.Compare(b.Memory, a.Memory),
			cmp.Compare(b.Disk, a.Disk), cmp.Compare(b.Weights, a.Weights),
			cmp.Compare(b.Download, a.Download), strings.Compare(a.OS, b.OS), strings.Compare(a.Name, b.Name))
		if order != 0 || a.Prefill == b.Prefill {
			return order
		}
		if a.Prefill == nil {
			return 1
		}
		if b.Prefill == nil {
			return -1
		}
		return cmp.Or(strings.Compare(a.Prefill.Revision, b.Prefill.Revision),
			cmp.Compare(a.Prefill.LayerNS, b.Prefill.LayerNS), cmp.Compare(a.Prefill.HandoffNS, b.Prefill.HandoffNS))
	})
	seen := make(map[string]bool)
	return slices.DeleteFunc(hosts, func(host placement.Offer) bool {
		duplicate := seen[host.Host]
		seen[host.Host] = true
		return duplicate
	})
}

func fitCuts(prefix []int64, first, last int64, plan HubPlan, hosts []placement.Offer) ([]int, bool) {
	cuts, ok := fittingPrefix(prefix, first, last, plan, hosts, 1024)
	if !ok {
		return nil, false
	}
	// Minimize the worst fraction of offered capacity while retaining hard caps.
	low, high := int64(1), int64(1024)
	for low < high {
		mid := (low + high) / 2
		candidate, ok := fittingPrefix(prefix, first, last, plan, hosts, mid)
		if ok {
			cuts = candidate
			high = mid
		} else {
			low = mid + 1
		}
	}
	return cuts, true
}

func fittingPrefix(prefix []int64, first, last int64, plan HubPlan, hosts []placement.Offer, fraction int64) ([]int, bool) {
	return limitedPrefix(prefix, first, last, plan, hosts, fraction, 0)
}

// Minimize the slowest predicted chunk time for this host order. The existing
// capacity plan is the upper bound and wins ties. Never mix unrelated models.
func timedCuts(prefix []int64, first, last int64, plan HubPlan, hosts []placement.Offer, baseline []int) ([]int, bool) {
	if len(hosts) < 2 || len(baseline) != len(hosts)-1 {
		return nil, false
	}
	var high int64
	start := 0
	for rank, host := range hosts {
		c := host.Prefill
		if c == nil || !c.Matches(plan.Revision) {
			return nil, false
		}
		end := len(prefix) - 1
		if rank < len(baseline) {
			end = baseline[rank]
		}
		cost := int64(end-start) * c.LayerNS
		if rank < len(baseline) {
			cost += c.HandoffNS
		}
		high = max(high, cost)
		start = end
	}
	var best []int
	for low := int64(1); low < high; {
		mid := low + (high-low)/2
		cuts, ok := limitedPrefix(prefix, first, last, plan, hosts, 1024, mid)
		if ok {
			best = cuts
			high = mid
		} else {
			low = mid + 1
		}
	}
	return best, best != nil
}

func stageMemoryBudget(plan HubPlan, host placement.Offer) int64 {
	if plan.FullContext > 0 {
		return min(host.Memory, host.Weights)
	}
	return host.Memory
}

func limitedPrefix(prefix []int64, first, last int64, plan HubPlan, hosts []placement.Offer, fraction, limit int64) ([]int, bool) {
	// For a fixed host order, each stage can take the longest fitting prefix.
	// The remaining stages retain at least one layer each.
	lastLayer := len(prefix) - 1
	start := 0
	var cuts []int
	for i, host := range hosts {
		overhead := int64(0)
		if i == 0 {
			overhead = first
		} else if i == len(hosts)-1 {
			overhead = last
		}
		end := lastLayer - (len(hosts) - i - 1)
		fits := func(end int) bool {
			if limit > 0 {
				cost := int64(end-start) * host.Prefill.LayerNS
				if i < len(hosts)-1 {
					cost += host.Prefill.HandoffNS
				}
				if cost > limit {
					return false
				}
			}
			weights := prefix[end] - prefix[start] + overhead
			memory, scratch := host.StageCost(weights, plan.StateBytes(start, end))
			return weights <= host.Weights && weights+scratch <= host.Disk && memory <= stageMemoryBudget(plan, host)*fraction/1024
		}
		if i == len(hosts)-1 && !fits(end) {
			return nil, false
		}
		for end > start && !fits(end) {
			end--
		}
		if end == start {
			return nil, false
		}
		if i < len(hosts)-1 {
			cuts = append(cuts, end)
		}
		start = end
	}
	return cuts, true
}

func tensorLayer(name string) (int, bool) {
	suffix, ok := strings.CutPrefix(strings.TrimPrefix(name, "language_model."), "model.layers.")
	if !ok {
		return 0, false
	}
	number, _, _ := strings.Cut(suffix, ".")
	layer, err := strconv.Atoi(number)
	return layer, err == nil
}

func repartition(source HubPlan, cuts []int) HubPlan {
	plan := source
	plan.Stages = nil
	start := 0
	for rank, end := range append(slices.Clone(cuts), source.Layers) {
		role := "middle"
		if rank == 0 {
			role = "ingress"
		} else if rank == len(cuts) {
			role = "egress"
		}
		plan.Stages = append(plan.Stages, HubStage{Rank: rank, Start: start, End: end, Role: role, Tensors: make(map[string]string)})
		start = end
	}
	for _, stage := range source.Stages {
		for name, file := range stage.Tensors {
			rank := 0
			if layer, ok := tensorLayer(name); ok {
				rank = slices.IndexFunc(plan.Stages, func(stage HubStage) bool { return layer < stage.End })
			} else if stage.Role == "egress" {
				rank = len(plan.Stages) - 1
			}
			plan.addTensor(rank, name, file, stage.Ranges[name])
		}
	}
	return plan
}
