package artifact

import (
	"encoding/json"
	"errors"

	"ai-inference-mesh/internal/placement"
)

// HybridLayout is included in the signed plan so cache hits and fresh workers
// use identical attention and recurrent memory accounting.
type HybridLayout struct {
	Interval   int   `json:"full_attention_interval"`
	Context    int   `json:"context"`
	KVPerToken int64 `json:"kv_per_token"`
	Recurrent  int64 `json:"recurrent_bytes"`
}

func HybridConfig(raw []byte, count int) (*HybridLayout, error) {
	var cfg hubConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, err
	}
	if !cfg.hybridText(count) {
		return nil, errors.New("unsupported Qwen3.5 text layout")
	}
	var nested struct {
		Text json.RawMessage `json:"text_config"`
	}
	if err := json.Unmarshal(raw, &nested); err != nil {
		return nil, err
	}
	kv, err := placement.KVPerLayer(nested.Text)
	if err != nil {
		return nil, err
	}
	t := cfg.Text
	return &HybridLayout{Interval: t.Interval, Context: t.Context, KVPerToken: kv / int64(min(t.Context, placement.ContextTokens)), Recurrent: t.recurrentBytes()}, nil
}

func (h HybridLayout) State(start, end, tokens int) (kv, recurrent int64) {
	full := end/h.Interval - start/h.Interval
	return int64(full) * h.KVPerToken * int64(min(tokens, h.Context)), int64(end-start-full) * h.Recurrent
}

func (p HubPlan) StateBytes(start, end int) int64 {
	sessions := int64(max(1, p.previewSessions))
	if p.FullContext > 0 {
		sessions *= 2
	}
	if p.Hybrid == nil {
		return int64(end-start) * p.KVBytesPerLayer * sessions
	}
	tokens := p.plannedContext()
	if p.FullContext > 0 {
		tokens = (tokens + 255) / 256 * 256
	}
	kv, recurrent := p.Hybrid.State(start, end, tokens)
	if p.FullContext > 0 && tokens > p.Hybrid.Context {
		attentionLayers := end/p.Hybrid.Interval - start/p.Hybrid.Interval
		kv += int64(attentionLayers) * p.Hybrid.KVPerToken * int64(tokens-p.Hybrid.Context)
	}
	return (kv + recurrent) * sessions
}

func (p HubPlan) plannedContext() int {
	if p.previewContext > 0 {
		return p.previewContext
	}
	return placement.ContextTokens
}
