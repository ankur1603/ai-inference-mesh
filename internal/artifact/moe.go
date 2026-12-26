package artifact

import "fmt"

// MLX-LM expects each layer's experts already stacked together. Requiring the
// packed layout avoids relying on whole-checkpoint sanitization on later ranks.
func (p HubPlan) validateMoETensors(experts int) error {
	for _, stage := range p.Stages {
		for layer := stage.Start; layer < stage.End; layer++ {
			prefix := fmt.Sprintf("model.layers.%d.mlp.", layer)
			gate := stage.Ranges[prefix+"gate.weight"]
			if len(gate.Shape) != 2 || gate.Shape[0] != int64(experts) {
				return incompatible(fmt.Sprintf("Qwen3 MoE layer %d is missing its expert router", layer))
			}
			for _, projection := range []string{"gate_proj", "up_proj", "down_proj"} {
				tensor := stage.Ranges[prefix+"switch_mlp."+projection+".weight"]
				if len(tensor.Shape) != 3 || tensor.Shape[0] != int64(experts) {
					return incompatible(fmt.Sprintf("Qwen3 MoE layer %d requires stacked MLX expert weights", layer))
				}
			}
		}
	}
	return nil
}
