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
	Rank, Start, Last      int
	Host, Runtime, OS      string
	Download, Disk, Memory int64
}
type RoutePreview struct {
	Model    HubInspection
	Route    []RouteStage
	Excluded []string
	Waiting  string
}

func PreviewHub(ctx context.Context, repo, revision string, offers []placement.Offer) (RoutePreview, error) {
	out := RoutePreview{Model: HubInspection{Repo: repo, allowHybrid: true}}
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
	plan, _, err := placeHub(source, offers)
	if err != nil {
		out.Waiting = err.Error()
	}
	used := map[string]bool{}
	for i, o := range plan.hosts {
		stage := plan.Stages[i]
		disk, weights, download := plan.Sizes(i)
		memory, scratch := placement.StageCost(o.MiddleOnly(), weights, plan.StateBytes(stage.Start, stage.End))
		out.Route = append(out.Route, RouteStage{i, stage.Start, stage.End - 1, displayHost(o), o.RuntimeName(), o.OS, download, disk + scratch, memory})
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
		out.Excluded = append(out.Excluded, fmt.Sprintf("%s %s %s — %s", displayHost(o), o.OS, o.RuntimeName(), reason))
	}
	slices.Sort(out.Excluded)
	out.Excluded = slices.Compact(out.Excluded)
	return out, nil
}
