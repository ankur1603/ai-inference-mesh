package artifact

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Match the existing Qwen3 middle-stage loader in worker/qwen_stage_weights.py.
// Derived from pinned data only. Never include these hints in signed bundle JSON.
func (p *HubPlan) checkNative(raw []byte) {
	var c struct {
		hubConfig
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
				weight := s.Ranges[name+".weight"]
				total++
				if floatType(weight.DType) {
					continue
				}
				if weight.DType != "U32" || len(weight.Shape) != 2 {
					return
				}
				spec := c.Quant
				if override, ok := spec[name]; ok {
					var custom map[string]json.RawMessage
					if json.Unmarshal(override, &custom) != nil {
						return
					}
					spec = custom
				}
				var bits, group int64
				var mode string
				if json.Unmarshal(spec["bits"], &bits) != nil || json.Unmarshal(spec["group_size"], &group) != nil || group <= 0 || group > 65536 || (bits != 2 && bits != 4 && bits != 8) {
					return
				}
				if b, ok := spec["mode"]; ok && (json.Unmarshal(b, &mode) != nil || mode != "affine") {
					return
				}
				for _, suffix := range []string{".scales", ".biases"} {
					scale := s.Ranges[name+suffix]
					if !floatType(scale.DType) || len(scale.Shape) != 2 || scale.Shape[0] != weight.Shape[0] || scale.Shape[1]*group != weight.Shape[1]*(32/bits) {
						return
					}
					total++
				}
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
}

func floatType(dtype string) bool { return dtype == "F32" || dtype == "F16" || dtype == "BF16" }

func (p HubPlan) NativeMiddle(rank int) bool {
	return p.native && p.Hybrid == nil && rank > 0 && rank < len(p.Stages)-1
}
