package main

import (
	"context"
	"fmt"

	"ai-inference-mesh/internal/catalogui"
)

func (rt installedRuntime) preferred(name string) (installedRuntime, error) {
	if name == "" {
		return rt, nil
	}
	for candidate := &rt; candidate != nil; candidate = candidate.fallback {
		if candidate.Backend == name {
			selected := *candidate
			selected.fallback = nil
			return selected, nil
		}
	}
	return installedRuntime{}, fmt.Errorf("saved runtime %q unavailable. Choose Automatic or update the local runtime configuration", name)
}

func runtimeOptions(ctx context.Context, rt installedRuntime) catalogui.RuntimeOptions {
	return localRegistry().options(ctx, rt)
}

func (r runtimeRegistry) options(ctx context.Context, rt installedRuntime) catalogui.RuntimeOptions {
	options := catalogui.RuntimeOptions{{Label: "Automatic (recommended)", Detail: "No local runtime passed its checks. Install a compatible runtime and restart Mesh before serving layers."}}
	ready := false
	for _, item := range []struct{ name, label string }{{"mlx", "MLX"}, {"llama.cpp", "llama.cpp"}, {"omlx", "oMLX"}, {"strata", "Strata"}, {"vllm", "vLLM"}} {
		candidate, err := rt.preferred(item.name)
		if err != nil {
			candidate = installedRuntime{Backend: item.name}
		}
		c := r.check(ctx, candidate)
		option := catalogui.RuntimeOption{Name: item.name, Label: item.label, Reason: c.Reason}
		if err != nil && (item.name == "llama.cpp" || (item.name == "mlx" && r.os == "darwin" && r.arch == "arm64")) {
			option.Reason = "This runtime is outside the current worker configuration. Check the installed adapters and portal launch options."
		}
		if c.Ready {
			if c.MiddleOnly {
				option.Detail = "Compatible Qwen3 middle layers only. Converts assigned weights locally."
			}
			if item.name == rt.Backend || !ready {
				ready = true
				options[0].Detail = "Local default is " + item.label + "."
			}
		}
		options = append(options, option)
	}
	if !ready && rt.installer != nil {
		options[0].Detail = "Installation authorized for " + rt.Backend + ". Mesh waits for a compatible Hub stage before installing."
	}
	return options
}
