package artifact

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"ai-inference-mesh/internal/placement"
)

// WithFullContext binds stage readiness to the signed workload. The stage
// ranges are unchanged, but an older deployment cannot answer for this plan.
func (p HubPlan) WithFullContext(tokens, sessions int) HubPlan {
	p.FullContext, p.FullContextSessions = tokens, sessions
	p.previewContext, p.previewSessions = tokens, sessions
	if p.Hybrid == nil && tokens > 0 {
		p.KVBytesPerLayer = p.KVBytesPerLayer / int64(min(placement.ContextTokens, tokens)) * int64((tokens+255)/256*256)
	}
	return p
}

type RouteDevice struct {
	Host   string
	Stages []RouteStage
}

type FullContextFit struct {
	RoutePreview
	Plan             HubPlan
	Cuts             []int
	ReferenceWorkers int
	ReferenceStages  int
	EligibleWorkers  int
	RouteWorkers     int
	Devices          []RouteDevice
}

// CheckFullContext sizes one pinned checkpoint for its advertised maximum.
// Reference workers are used only for estimation.
func CheckFullContext(ctx context.Context, repo, revision string, offers []placement.Offer, sessions, stages, referenceGiB int) (FullContextFit, error) {
	out := FullContextFit{RoutePreview: RoutePreview{Model: HubInspection{Repo: repo, allowHybrid: true}, Sessions: sessions}}
	if sessions < 1 || sessions > MaxFitPreviewSessions || stages < 0 || stages == 1 || stages > 256 || referenceGiB < 1 || referenceGiB > 1024 {
		return out, errors.New("invalid session count, stage count, or reference memory")
	}
	source, err := planHubLayout(ctx, repo, revision, 2, HubRangeVersion, nil, &out.Model)
	var unsupported incompatible
	if errors.As(err, &unsupported) {
		out.Model.Reason = err.Error()
		return out, nil
	}
	if err != nil {
		return out, err
	}
	switch {
	case out.Model.Context < 1 || out.Model.Context > MaxFitPreviewContext:
		out.Model.Reason = "This checkpoint’s full context is outside the supported planning range."
	case source.KVBytesPerLayer == 0:
		out.Model.Reason = "The checkpoint does not provide enough information to size its session memory."
	case stages > source.Layers || (source.Hybrid != nil && stages != 0):
		out.Model.Reason = "This checkpoint cannot use the requested number of stages. Try Auto."
	}
	if out.Model.Reason != "" {
		return out, nil
	}
	for rank := range source.Stages {
		if err := source.ValidateSelection(rank); err != nil {
			out.Model.Reason = err.Error()
			return out, nil
		}
	}
	out.Model.Compatible = true
	out.Model.WorkerContext = out.Model.Context
	source = source.WithFullContext(out.Model.Context, sessions)
	source.requestedStages = stages
	var eligible []placement.Offer
	for _, o := range offers {
		if source.exclusion(o) == "" {
			eligible = append(eligible, o)
		}
	}
	out.EligibleWorkers = len(distinctHosts(eligible))
	out.ReferenceWorkers, out.ReferenceStages = estimateReferenceRoute(source, referenceGiB, sessions)

	plan, cuts, placementErr := placeHub(source, offers)
	if slices.ContainsFunc(offers, func(o placement.Offer) bool {
		return o.Valid() && !o.FullContextCatalog && o.FullContextSessions == 0
	}) {
		placementErr = errors.New("Update the connected workers before applying this full-context model.")
	}
	if placementErr != nil {
		out.Waiting = strings.TrimPrefix(placementErr.Error(), "waiting for capacity: ")
		return out, nil
	}

	out.Plan, out.Cuts = plan, cuts
	out.describeRoute(plan)
	return out, nil
}

func (out *FullContextFit) describeRoute(plan HubPlan) {
	devices := make(map[string]int, len(plan.hosts))
	for i, o := range plan.hosts {
		stage := plan.Stages[i]
		disk, weights, download := plan.Sizes(i)
		memory, scratch := o.StageCost(weights, plan.StateBytes(stage.Start, stage.End))
		entry := RouteStage{
			Rank: i, Start: stage.Start, Last: stage.End - 1, Host: displayHost(o), Runtime: o.RuntimeName(), OS: o.OS,
			Download: download, Disk: disk + scratch, Memory: memory, OfferedMemory: o.Memory,
		}
		out.Route = append(out.Route, entry)
		index, ok := devices[o.Host]
		if !ok {
			index = len(out.Devices)
			devices[o.Host] = index
			out.Devices = append(out.Devices, RouteDevice{Host: entry.Host})
		}
		out.Devices[index].Stages = append(out.Devices[index].Stages, entry)
	}
	out.RouteWorkers = len(out.Devices)
}

// estimateReferenceRoute sizes a homogeneous example fleet without adding its
// capacity to the live route.
func estimateReferenceRoute(source HubPlan, memoryGiB, sessions int) (workers, stages int) {
	reference := make([]placement.Offer, min(source.Layers, 16))
	for i := range reference {
		reference[i] = placement.Offer{
			Host: fmt.Sprintf("%032x", i+1), Memory: int64(memoryGiB) << 30,
			Weights: int64(memoryGiB) << 30, Disk: max(32, int64(memoryGiB)) << 30,
			RuntimeProfile:      placement.RuntimeProfile{Runtime: "mlx", Version: 1},
			FullContextSessions: sessions, HybridText: true, QwenMoE: true,
		}
	}
	estimate, _, err := placeHub(source, reference)
	if err != nil {
		return 0, 0
	}
	return len(distinctHosts(estimate.hosts)), len(estimate.Stages)
}
