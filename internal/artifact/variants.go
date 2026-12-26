package artifact

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"ai-inference-mesh/internal/placement"
)

// Variant records a discovery result. Only a pinned metadata check can
// establish compatibility. Model card relationships are publisher claims.
type Variant struct {
	Repo     string `json:"repo"`
	Revision string `json:"revision"`
	Relation string `json:"relation"`
	Format   string `json:"format"`
}

func PublishedVariants(ctx context.Context, query string) ([]Variant, error) {
	query = strings.TrimSpace(query)
	if len(query) < 2 || len(query) > 192 {
		return nil, errors.New("enter a model name or owner/repository")
	}
	exact := ValidHubRepo(query)
	params := url.Values{"full": {"true"}, "limit": {"100"}, "sort": {"downloads"}, "direction": {"-1"}}
	relation := "base_model:quantized:" + query
	if exact {
		params.Set("filter", relation)
	} else {
		params.Set("search", query)
	}
	raw, err := readHubMetadata(ctx, hubURL("api/models")+"?"+params.Encode())
	if err != nil {
		return nil, err
	}
	var rows []struct {
		ID       string   `json:"id"`
		SHA      string   `json:"sha"`
		Tags     []string `json:"tags"`
		Siblings []struct {
			Name string `json:"rfilename"`
		} `json:"siblings"`
	}
	if err = json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	results := make([]Variant, 0, len(rows))
	for _, row := range rows {
		if !ValidHubRepo(row.ID) || !ValidHubRevision(row.SHA) {
			continue
		}
		v := Variant{Repo: row.ID, Revision: row.SHA, Relation: "Name match only", Format: "Other"}
		if exact {
			if !slices.ContainsFunc(row.Tags, func(tag string) bool { return strings.EqualFold(tag, relation) }) {
				continue
			}
			v.Relation = "Declared quantization of " + query
		}
		for _, f := range row.Siblings {
			if validFileName(f.Name) && isWeight(f.Name) {
				v.Format = "Safetensors"
				break
			}
			if strings.HasSuffix(strings.ToLower(f.Name), ".gguf") {
				v.Format = "GGUF"
			}
		}
		if v.Format == "Safetensors" && slices.Contains(row.Tags, "mlx") {
			v.Format = "MLX Safetensors"
		}
		results = append(results, v)
	}
	priority := map[string]int{"MLX Safetensors": 0, "Safetensors": 1, "GGUF": 2, "Other": 3}
	slices.SortFunc(results, func(a, b Variant) int {
		return cmp.Or(cmp.Compare(priority[a.Format], priority[b.Format]), strings.Compare(a.Repo, b.Repo), strings.Compare(a.Revision, b.Revision))
	})
	return slices.Compact(results), nil
}

func displayHost(o placement.Offer) string {
	id := fmt.Sprintf("%.8s", o.Host)
	if o.Name != "" {
		return o.Name + " (" + id + ")"
	}
	return id
}

type RouteStage struct {
	Rank, Start, Last                     int
	Host, Runtime, OS                     string
	Download, Disk, Memory, OfferedMemory int64
}
type RoutePreview struct {
	Model    HubInspection
	Route    []RouteStage
	Excluded []string
	Waiting  string
	Sessions int
}

// FitWorkload changes preview estimates only. Zero fields select the existing defaults.
type FitWorkload struct {
	Context  int
	Sessions int
}

const MaxFitPreviewContext = 262144
const MaxFitPreviewSessions = 8

func (w FitWorkload) Validate() error {
	if w.Context < 0 || w.Context > MaxFitPreviewContext {
		return fmt.Errorf("preview context must be between 1 and %d tokens", MaxFitPreviewContext)
	}
	if w.Sessions < 0 || w.Sessions > MaxFitPreviewSessions {
		return fmt.Errorf("preview sessions must be between 1 and %d", MaxFitPreviewSessions)
	}
	return nil
}

func (w FitWorkload) apply(plan HubPlan, model *HubInspection) (HubPlan, error) {
	contextTokens := model.WorkerContext
	if w.Context > 0 {
		if w.Context > model.Context {
			return HubPlan{}, fmt.Errorf("requested %d tokens exceeds the checkpoint limit of %d tokens", w.Context, model.Context)
		}
		contextTokens = w.Context
	}
	if plan.Hybrid == nil && model.WorkerContext > 0 {
		plan.KVBytesPerLayer = plan.KVBytesPerLayer / int64(model.WorkerContext) * int64(contextTokens)
	}
	plan.previewContext, plan.previewSessions = contextTokens, max(1, w.Sessions)
	model.WorkerContext = contextTokens
	return plan, nil
}

func PreviewHub(ctx context.Context, repo, revision string, offers []placement.Offer) (RoutePreview, error) {
	return PreviewHubWorkload(ctx, repo, revision, offers, FitWorkload{})
}

func PreviewHubWorkload(ctx context.Context, repo, revision string, offers []placement.Offer, workload FitWorkload) (RoutePreview, error) {
	out := RoutePreview{Model: HubInspection{Repo: repo, allowHybrid: true}, Sessions: max(1, workload.Sessions)}
	if err := workload.Validate(); err != nil {
		return out, err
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
	for rank := range source.Stages {
		if err := source.ValidateSelection(rank); err != nil {
			out.Model.Reason = err.Error()
			return out, nil
		}
	}
	out.Model.Compatible = true
	out.Model.Adapter = architectures[out.Model.Architecture].adapter
	if source.Hybrid != nil {
		out.Model.Adapter = "hybrid_text_v1"
	}
	source, err = workload.apply(source, &out.Model)
	if err != nil {
		out.Waiting = err.Error()
		return out, nil
	}
	plan, _, err := placeHub(source, offers)
	if err != nil {
		out.Waiting = err.Error()
	}
	used := map[string]bool{}
	for i, o := range plan.hosts {
		stage := plan.Stages[i]
		disk, weights, download := plan.Sizes(i)
		memory, scratch := placement.StageCost(o.MiddleOnly(), weights, plan.StateBytes(stage.Start, stage.End))
		out.Route = append(out.Route, RouteStage{
			Rank: i, Start: stage.Start, Last: stage.End - 1, Host: displayHost(o), Runtime: o.RuntimeName(), OS: o.OS,
			Download: download, Disk: disk + scratch, Memory: memory, OfferedMemory: o.Memory,
		})
		used[o.Host] = true
	}
	for _, o := range offers {
		if used[o.Host] {
			continue
		}
		reason := source.exclusion(o)
		if reason == "" {
			if err == nil {
				reason = "Eligible but not needed for this route"
			} else if o.MiddleOnly() {
				reason = "Middle stages only. No complete route fits"
			} else {
				reason = "No complete route fits these offers"
			}
		}
		out.Excluded = append(out.Excluded, fmt.Sprintf("%s %s %s · %.2f GiB offered — %s", displayHost(o), o.OS, o.RuntimeName(), float64(o.Memory)/(1<<30), reason))
	}
	slices.Sort(out.Excluded)
	out.Excluded = slices.Compact(out.Excluded)
	return out, nil
}
