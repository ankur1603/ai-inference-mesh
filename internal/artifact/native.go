package artifact

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Match the Qwen3 native stage loader in worker/llama_stage_weights.py.
// Derived from pinned data only. Never include these hints in signed bundle JSON.
func (p *HubPlan) checkNative(raw []byte) {
	var c struct {
		hubConfig
		Vocab        int64                      `json:"vocab_size"`
		Head         int                        `json:"head_dim"`
		Heads        int                        `json:"num_attention_heads"`
		KV           int                        `json:"num_key_value_heads"`
		Intermediate int                        `json:"intermediate_size"`
		Rope         any                        `json:"rope_scaling"`
		Bias         bool                       `json:"attention_bias"`
		Causal       *bool                      `json:"is_causal"`
		Dual         any                        `json:"dual_chunk_attention_config"`
		Quant        map[string]json.RawMessage `json:"quantization"`
	}
	p.native = false
	p.nativeEndpoints = false
	if json.Unmarshal(raw, &c) != nil || p.Version != HubRangeVersion || c.Architecture != "qwen3" || c.Experts != 0 ||
		c.Hidden <= 0 || c.Head <= 0 || c.Heads <= 0 || c.KV <= 0 || c.Intermediate <= 0 || c.Rope != nil || c.Bias || c.UseSlidingWindow || c.Dual != nil || (c.Causal != nil && !*c.Causal) {
		return
	}
	modules := []string{"input_layernorm", "post_attention_layernorm", "self_attn.q_proj", "self_attn.k_proj", "self_attn.v_proj", "self_attn.o_proj", "self_attn.q_norm", "self_attn.k_norm", "mlp.gate_proj", "mlp.up_proj", "mlp.down_proj"}
	for _, s := range p.Stages {
		total := 0
		for layer := s.Start; layer < s.End; layer++ {
			for _, module := range modules {
				name := fmt.Sprintf("model.layers.%d.%s", layer, module)
				count, ok := nativeWeight(s, name, c.Quant)
				if !ok {
					return
				}
				total += count
			}
		}
		for name := range s.Tensors {
			if strings.HasPrefix(name, "model.layers.") {
				total--
			}
		}
		if total != 0 {
			return
		}
	}
	p.native = true
	if len(p.Stages) < 2 || c.Vocab < 3 || c.Vocab > 1<<20 || c.Tied == nil {
		return
	}
	tokenizer, template := false, false
	for _, asset := range p.Assets {
		tokenizer = tokenizer || asset.Name == "tokenizer.json"
		template = template || asset.Name == "chat_template.jinja" || asset.Name == "tokenizer_config.json"
	}
	if !tokenizer || !template {
		return
	}
	first, last := p.Stages[0], p.Stages[len(p.Stages)-1]
	head := "lm_head"
	if *c.Tied {
		head = "model.embed_tokens"
	}
	for _, endpoint := range []struct {
		stage HubStage
		name  string
	}{{first, "model.embed_tokens"}, {last, head}} {
		_, ok := nativeWeight(endpoint.stage, endpoint.name, c.Quant)
		weight := endpoint.stage.Ranges[endpoint.name+".weight"]
		if !ok || len(weight.Shape) != 2 || weight.Shape[0] != c.Vocab ||
			(floatType(weight.DType) && weight.Shape[1] != int64(c.Hidden)) {
			return
		}
	}
	norm := last.Ranges["model.norm.weight"]
	p.nativeEndpoints = floatType(norm.DType) && len(norm.Shape) == 1 && norm.Shape[0] == int64(c.Hidden)
}

func nativeWeight(stage HubStage, name string, quant map[string]json.RawMessage) (int, bool) {
	weight := stage.Ranges[name+".weight"]
	if floatType(weight.DType) {
		return 1, true
	}
	if weight.DType != "U32" || len(weight.Shape) != 2 {
		return 0, false
	}
	spec := quant
	if override, ok := spec[name]; ok {
		var custom map[string]json.RawMessage
		if json.Unmarshal(override, &custom) != nil {
			return 0, false
		}
		spec = custom
	}
	var bits, group int64
	var mode string
	if json.Unmarshal(spec["bits"], &bits) != nil || json.Unmarshal(spec["group_size"], &group) != nil ||
		group <= 0 || group > 65536 || (bits != 2 && bits != 4 && bits != 8) {
		return 0, false
	}
	if raw, ok := spec["mode"]; ok && (json.Unmarshal(raw, &mode) != nil || mode != "affine") {
		return 0, false
	}
	for _, suffix := range []string{".scales", ".biases"} {
		scale := stage.Ranges[name+suffix]
		if !floatType(scale.DType) || len(scale.Shape) != 2 ||
			scale.Shape[0] != weight.Shape[0] || scale.Shape[1]*group != weight.Shape[1]*(32/bits) {
			return 0, false
		}
	}
	return 3, true
}

func floatType(dtype string) bool { return dtype == "F32" || dtype == "F16" || dtype == "BF16" }

func (p HubPlan) NativeMiddle(rank int) bool {
	return p.native && p.Hybrid == nil && rank > 0 && rank < len(p.Stages)-1
}

// NativeStage reports whether the signed stage is eligible on the probed native runtime.
func (p HubPlan) NativeStage(rank int, endpoints bool) bool {
	return p.NativeMiddle(rank) || (endpoints && p.nativeEndpoints && (rank == 0 || rank == len(p.Stages)-1))
}
