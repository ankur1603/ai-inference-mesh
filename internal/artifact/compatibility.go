package artifact

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"ai-inference-mesh/internal/placement"
)

// Only entries with a working loader, cache and stage protocol may be admitted.
type architecture struct {
	adapter          string
	requiresTiedFlag bool
	blocker          string
}

var architectures = map[string]architecture{
	"qwen3":        {adapter: "dense_causal"},
	"qwen3_moe":    {adapter: "qwen3_moe_v1", requiresTiedFlag: true},
	"llama":        {adapter: "dense_causal", requiresTiedFlag: true},
	"qwen3_5":      {blocker: "Qwen3.5 requires automatic placement on hybrid-capable MLX workers and a supported nested text configuration"},
	"qwen3_5_text": {blocker: "Qwen3.5 requires automatic placement on hybrid-capable MLX workers and a supported nested text configuration"},
}

type StageEstimate struct {
	Memory    int64 `json:"estimated_admission_bytes,omitempty"`
	Rank      int   `json:"rank"`
	Start     int   `json:"start_layer"`
	End       int   `json:"end_layer_exclusive"`
	Weights   int64 `json:"weight_bytes"`
	Disk      int64 `json:"disk_bytes"`
	Download  int64 `json:"download_bytes"`
	Recurrent int64 `json:"estimated_recurrent_bytes,omitempty"`
	KV        int64 `json:"estimated_kv_bytes,omitempty"`
}

type HubInspection struct {
	WorkerContext   int      `json:"worker_context_cap_tokens,omitempty"`
	TemplateSources []string `json:"chat_template_sources,omitempty"`
	allowHybrid     bool
	Repo            string          `json:"repo"`
	Revision        string          `json:"revision"`
	Format          string          `json:"format"`
	Architecture    string          `json:"architecture,omitempty"`
	Layers          int             `json:"layers,omitempty"`
	Context         int             `json:"max_position_embeddings,omitempty"`
	Bits            int             `json:"quantization_bits,omitempty"`
	Adapter         string          `json:"adapter,omitempty"`
	Compatible      bool            `json:"staged_compatible"`
	Reason          string          `json:"reason,omitempty"`
	Stages          []StageEstimate `json:"stages,omitempty"`
}

// Quantizations that need third-party conversion are outside the published
// MLX path. Avoid guessing a packing scheme from a repository name.
func publishedQuantization(data []byte) error {
	var config struct {
		Quant json.RawMessage `json:"quantization"`
		Other json.RawMessage `json:"quantization_config"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return err
	}
	if len(config.Quant) == 0 || string(config.Quant) == "null" {
		if len(config.Other) > 0 && string(config.Other) != "null" {
			return incompatible("select a published MLX quantization with native packing metadata")
		}
		return nil
	}
	var q struct {
		Bits  int    `json:"bits"`
		Mode  string `json:"mode"`
		Group int    `json:"group_size"`
	}
	if json.Unmarshal(config.Quant, &q) != nil {
		return incompatible("invalid MLX quantization metadata")
	}
	switch q.Mode {
	case "", "affine":
		if !slices.Contains([]int{2, 3, 4, 5, 6, 8}, q.Bits) || !slices.Contains([]int{32, 64, 128}, q.Group) {
			return incompatible("unsupported MLX affine bit width or group size")
		}
	case "mxfp4", "mxfp8", "nvfp4":
		if !(q.Mode == "mxfp4" && q.Bits == 4 && q.Group == 32 || q.Mode == "mxfp8" && q.Bits == 8 && q.Group == 32 || q.Mode == "nvfp4" && q.Bits == 4 && q.Group == 16) {
			return incompatible("unsupported MLX floating-point packing")
		}
	default:
		return incompatible("unsupported quantization mode")
	}
	return nil
}

type incompatible string

func (e incompatible) Error() string { return string(e) }

func (c hubConfig) check(count int) error {
	rule, known := architectures[c.Architecture]
	switch {
	case len(c.ModelFile) != 0:
		return incompatible("custom model_file implementations cannot run on staged workers")
	case !known:
		return incompatible(fmt.Sprintf("unsupported stage architecture %q", c.Architecture))
	case rule.blocker != "":
		return incompatible(rule.blocker)
	case c.Architecture == "qwen3_moe" && (c.Experts < 1 || c.Experts > 1024 ||
		c.ExpertsPerToken < 1 || c.ExpertsPerToken > c.Experts || c.MoEInterval != 1 ||
		len(c.DenseLayers) != 0 || c.SlidingWindow != nil || c.UseSlidingWindow || len(c.RopeScaling) > 0 && string(c.RopeScaling) != "null"):
		return incompatible("Qwen3 MoE stages require an expert block and native full attention in every layer")
	case c.Context <= 0 || c.Layers < count || c.Layers > 4096:
		return incompatible("invalid context or insufficient layers for requested stage count")
	case rule.requiresTiedFlag && c.Tied == nil:
		return incompatible("Llama requires tie_word_embeddings")
	case c.SlidingWindow != nil && (c.Architecture == "llama" || c.UseSlidingWindow) || c.LayerTypes != nil && (len(c.LayerTypes) != c.Layers || slices.ContainsFunc(c.LayerTypes, func(t string) bool { return t != "full_attention" })):
		return incompatible("dense causal stages require full attention in every layer")
	}
	return nil
}

func (r *HubInspection) describe(c hubConfig, raw []byte) {
	r.Architecture = c.Architecture
	if c.Text != nil {
		c = *c.Text
	}
	r.Layers, r.Context = c.Layers, c.Context
	r.WorkerContext = max(0, min(c.Context, placement.ContextTokens))
	var q struct {
		Quantization struct {
			Bits int `json:"bits"`
		} `json:"quantization"`
		Config struct {
			Bits int `json:"bits"`
		} `json:"quantization_config"`
	}
	if json.Unmarshal(raw, &q) == nil {
		r.Bits = q.Quantization.Bits
		if r.Bits == 0 {
			r.Bits = q.Config.Bits
		}
	}
}

func (r *HubInspection) format(info hubInfo) error {
	gguf := false
	for _, f := range info.Siblings {
		if isWeight(f.Name) && validFileName(f.Name) {
			r.Format = "safetensors"
			return nil
		}
		gguf = gguf || strings.HasSuffix(strings.ToLower(f.Name), ".gguf")
	}
	if gguf {
		r.Format = "gguf"
		return incompatible("GGUF requires whole-file provisioning. Select MLX Safetensors for distributed stages")
	}
	r.Format = "unknown"
	return incompatible("no supported model Safetensors files found")
}

// InspectHub runs the same pinned metadata planner as catalog approval without writing state.
func InspectHub(ctx context.Context, repo, revision string, count int) (HubInspection, error) {
	return InspectHubContext(ctx, repo, revision, count, placement.ContextTokens)
}

// InspectHubContext estimates a requested per-session limit independent of
// live placement. Routes are limited by the least capable admitted stage.
func InspectHubContext(ctx context.Context, repo, revision string, count, tokens int) (HubInspection, error) {
	if tokens < placement.ContextTokens || tokens > placement.MaxContextTokens {
		return HubInspection{}, fmt.Errorf("context must be between %d and %d tokens", placement.ContextTokens, placement.MaxContextTokens)
	}
	r := HubInspection{Repo: repo, allowHybrid: true}
	p, err := planHubLayout(ctx, repo, revision, count, HubRangeVersion, nil, &r)
	var unsupported incompatible
	if errors.As(err, &unsupported) {
		r.Reason = err.Error()
		return r, nil
	}
	if err != nil {
		return r, err
	}
	perLayer := p.KVBytesPerLayer
	if r.WorkerContext > 0 {
		perLayer = perLayer / int64(r.WorkerContext) * int64(min(r.Context, tokens))
		r.WorkerContext = min(r.Context, tokens)
	}
	for rank, s := range p.Stages {
		if err := p.ValidateSelection(rank); err != nil {
			r.Reason = err.Error()
			return r, nil
		}
		disk, weights, download := p.Sizes(rank)
		estimate := StageEstimate{Rank: rank, Start: s.Start, End: s.End, Weights: weights, Disk: disk, Download: download, KV: int64(s.End-s.Start) * perLayer}
		if p.Hybrid != nil {
			estimate.KV, estimate.Recurrent = p.Hybrid.State(s.Start, s.End, tokens)
		}
		if p.KVBytesPerLayer > 0 {
			estimate.Memory = placement.Memory(weights, estimate.KV+estimate.Recurrent, 0)
		}
		r.Stages = append(r.Stages, estimate)
	}
	r.Compatible = true
	r.Adapter = architectures[r.Architecture].adapter
	if p.Hybrid != nil {
		r.Adapter = "hybrid_text_v1"
	}
	return r, nil
}

func (c hubConfig) hybridText(count int) bool {
	if c.Architecture != "qwen3_5" || len(c.ModelFile) != 0 || c.Text == nil {
		return false
	}
	t := c.Text
	if t.Architecture != "qwen3_5_text" || len(t.ModelFile) != 0 || t.Experts != 0 || t.Tied == nil || t.Hidden <= 0 || t.Context <= 0 || t.Layers < count || t.Layers > 4096 || len(t.LayerTypes) != t.Layers || t.Interval < 1 {
		return false
	}
	for i, kind := range t.LayerTypes {
		expected := "linear_attention"
		if (i+1)%t.Interval == 0 {
			expected = "full_attention"
		}
		if kind != expected {
			return false
		}
	}
	for _, n := range []int64{t.KeyHeads, t.ValueHeads, t.KeyDim, t.ValueDim, t.Conv} {
		if n < 1 || n > 4096 {
			return false
		}
	}
	return t.Conv > 1 && t.ValueHeads%t.KeyHeads == 0
}

func (c hubConfig) recurrentBytes() int64 {
	// Single sequence, float32 recurrent matrix and conservative four-byte convolution history.
	return 4 * (c.ValueHeads*c.ValueDim*c.KeyDim + (c.Conv-1)*(2*c.KeyHeads*c.KeyDim+c.ValueHeads*c.ValueDim))
}
