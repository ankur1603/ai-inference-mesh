package artifact

import (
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
	hosts := distinctHosts(offers)
	var local placement.Offer
	for _, offer := range hosts {
		if offer.Local {
			local = offer
		}
	}
	if len(hosts) < 2 && !local.Valid() {
		return HubPlan{}, nil, errors.New("waiting for capacity: auto needs two eligible workers or a configured local launcher")
	}
	source, err := planHubLayout(ctx, repo, revision, 2, HubRangeVersion, nil, &HubInspection{allowHybrid: true})
	if err != nil {
		return HubPlan{}, nil, err
	}
	if source.Hybrid != nil {
		eligible := make([]placement.Offer, 0, len(offers))
		for _, o := range offers {
			if o.HybridText {
				eligible = append(eligible, o)
			}
		}
		hosts = distinctHosts(eligible)
		if !local.HybridText {
			local = placement.Offer{}
		}
		if len(hosts) < 2 && !local.Valid() {
			return HubPlan{}, nil, errors.New("waiting for capacity: Qwen3.5 needs two hybrid-capable MLX hosts")
		}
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
	return HubPlan{}, nil, fmt.Errorf("waiting for capacity: no complete split fits %d offered worker hosts at a %d-token context", len(hosts), placement.ContextTokens)
}

func chooseHubCuts(source HubPlan, layers []int64, first, last int64, hosts []placement.Offer) (HubPlan, []int, bool) {
	for count := 2; count <= min(len(hosts), source.Layers); count++ {
		// Try each host as ingress, retaining the capacity order for the rest.
		for ingress := 0; ingress < count; ingress++ {
			order := slices.Clone(hosts[:count])
			order[0], order[ingress] = order[ingress], order[0]
			cuts, ok := fitCuts(layers, first, last, source, order)
			if !ok {
				continue
			}
			plan := repartition(source, cuts)
			for rank, host := range order {
				disk, _, _ := plan.Sizes(rank)
				if disk > host.Disk || (plan.Hybrid != nil && plan.ValidateSelection(rank) != nil) {
					ok = false
					break
				}
			}
			if ok {
				return plan, cuts, true
			}
		}
	}
	return HubPlan{}, nil, false
}

func distinctHosts(offers []placement.Offer) []placement.Offer {
	var hosts []placement.Offer
	for _, offer := range offers {
		if offer.Valid() {
			hosts = append(hosts, offer)
		}
	}
	slices.SortFunc(hosts, func(a, b placement.Offer) int {
		if diff := min(b.Memory, b.Weights) - min(a.Memory, a.Weights); diff != 0 {
			if diff > 0 {
				return 1
			}
			return -1
		}
		return strings.Compare(a.Host, b.Host)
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
			weights := prefix[end] - prefix[start] + overhead
			return weights <= min(host.Weights, host.Disk) && placement.Memory(weights, plan.StateBytes(start, end), 0) <= host.Memory*fraction/1024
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
