package placement

// RuntimeProfile versions the execution contract, independent of the OS.
// Empty profiles on the original discovery key are legacy MLX endpoints.
type RuntimeProfile struct {
	Name            string `json:"name,omitempty"`
	NativeEndpoints bool   `json:"native_endpoints,omitempty"`
	DualEndpoint    bool   `json:"dual_endpoint,omitempty"`
	Version         int    `json:"capabilities,omitempty"`
	Runtime         string `json:"runtime,omitempty"`
	OS              string `json:"os,omitempty"`
	Download        int64  `json:"download_bytes,omitempty"`
}

func (o Offer) Native() bool { return o.Runtime == "llama.cpp" }

func (o Offer) MiddleOnly() bool { return o.Native() && !o.NativeEndpoints }

func (o Offer) RuntimeName() string {
	if o.Version == 0 {
		return "MLX (legacy)"
	}
	return o.Runtime
}

func (o Offer) validProfile() bool {
	if o.Version == 0 {
		return o.RuntimeProfile == (RuntimeProfile{}) && !o.QwenMoE
	}
	return o.Version == 1 && len(o.OS) <= 32 && len(o.Name) <= 320 && o.Download >= 0 &&
		((o.Runtime == "mlx" && !o.NativeEndpoints) || (o.Native() && !o.HybridText && !o.QwenMoE && !o.DualEndpoint))
}

// StageCost includes the existing native adapter's temporary FP32 and
// expanded FP16 allocations. Use the same bounds for planning and admission.
func StageCost(native bool, weights, state int64) (memory, scratch int64) {
	if native {
		return Memory(weights*8, state, weights*16), weights * 16
	}
	return Memory(weights, state, 0), 0
}
