package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/placement"
)

// stageAdmission sizes the installed artifact and any host-side weight expansion.
func stageAdmission(ctx context.Context, prepared *provisionedStage, backend string) (io.Closer, int, error) {
	host, err := placement.OpenHost()
	if err != nil {
		return nil, 0, err
	}
	return reserveStage(ctx, prepared, backend, func(ctx context.Context, bytes, disk int64) (io.Closer, error) {
		return host.ReserveInstall(ctx, bytes, disk, os.TempDir())
	})
}

func maxStageSessions(backend string) (int, error) {
	maximum := 2
	if raw := os.Getenv("MESH_MAX_STAGE_SESSIONS"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 8 {
			return 0, fmt.Errorf("MESH_MAX_STAGE_SESSIONS must be between 1 and 8")
		}
		maximum = parsed
	}
	if backend == "vllm" {
		maximum = 1
	}
	return maximum, nil
}

func reserveStage(ctx context.Context, prepared *provisionedStage, backend string, reserve func(context.Context, int64, int64) (io.Closer, error)) (io.Closer, int, error) {
	maximum, err := maxStageSessions(backend)
	if err != nil {
		return nil, 0, err
	}
	dir := filepath.Join(prepared.root, fmt.Sprintf("stage-%03d", prepared.stage.Rank))
	config, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		return nil, 0, err
	}
	var model struct {
		Context int `json:"max_position_embeddings"`
	}
	if err := json.Unmarshal(config, &model); err != nil {
		return nil, 0, err
	}
	var kvPerToken int64
	tokens := placement.ContextTokens
	if prepared.hybrid != nil {
		if backend != "" && backend != "mlx" {
			return nil, 0, errors.New("hybrid stages require MLX")
		}
		layout, err := artifact.HybridConfig(config, 2)
		if err != nil || *layout != *prepared.hybrid {
			return nil, 0, errors.New("hybrid configuration differs from the signed plan")
		}
		model.Context = layout.Context
	} else {
		kvPerToken, err = placement.KVAtContext(config, 1)
		if err != nil {
			return nil, 0, err
		}
	}
	if model.Context < 1 || model.Context > math.MaxInt32 {
		return nil, 0, errors.New("invalid model context limit")
	}
	var partition struct {
		Start int64 `json:"start_layer"`
		End   int64 `json:"end_layer"`
	}
	raw, err := os.ReadFile(filepath.Join(dir, "partition.json"))
	if err != nil {
		return nil, 0, err
	}
	if err := json.Unmarshal(raw, &partition); err != nil {
		return nil, 0, err
	}
	if partition.Start < 0 || partition.End <= partition.Start || partition.End > 4096 {
		return nil, 0, fmt.Errorf("invalid layer range for admission")
	}
	weights, err := stageWeightBytes(dir, backend, prepared.selectedWeightBytes)
	if err != nil {
		return nil, 0, err
	}
	native := backend == "llama.cpp" || backend == "vllm"
	tokens = min(tokens, model.Context)
	layers := partition.End - partition.Start

	if prepared.model.ContextTokens > 0 {
		if native || prepared.model.ContextTokens != model.Context || prepared.model.ContextSessions < 1 ||
			prepared.model.ContextSessions > maximum {
			return nil, 0, errors.New("worker cannot serve the signed full-context workload")
		}
		padded := (int64(model.Context) + 255) / 256 * 256
		kv, recurrent := layers*kvPerToken*padded, int64(0)
		if prepared.hybrid != nil {
			perToken, recurrentBytes := prepared.hybrid.State(int(partition.Start), int(partition.End), 1)
			kv, recurrent = perToken*padded, recurrentBytes
		}
		memory, disk := placement.StageCost(false, weights, 2*(kv+recurrent)*int64(prepared.model.ContextSessions))
		lease, err := reserve(ctx, memory, disk)
		if err != nil {
			return nil, 0, err
		}
		prepared.contextLimit = model.Context
		return lease, prepared.model.ContextSessions, nil
	}

	if !native {
		recurrent := int64(0)
		perToken := layers * kvPerToken
		if prepared.hybrid != nil {
			perToken, recurrent = prepared.hybrid.State(int(partition.Start), int(partition.End), 1)
		}
		// MLX allocates cache tensors lazily. Keep the weights resident and
		// account for KV growth and transient reallocations per request.
		memory, disk := placement.StageCost(false, weights, 0)
		lease, err := reserve(ctx, memory, disk)
		if err != nil {
			return nil, 0, err
		}
		prepared.contextLimit = model.Context
		prepared.reserveContext = func(ctx context.Context, requested int) (io.Closer, error) {
			if requested < 1 || requested > model.Context {
				return nil, errors.New("invalid requested context")
			}
			// MLX KV caches grow in 256-token increments.
			padded := (int64(requested) + 255) / 256 * 256
			if perToken > (math.MaxInt64/2-recurrent)/padded {
				return nil, placement.ErrCapacity
			}
			return reserve(ctx, 2*(padded*perToken+recurrent), 0)
		}
		return lease, maximum, nil
	}

	// Native runtimes currently allocate fixed-size context pools.
	sessionKV := layers * kvPerToken * int64(tokens)
	memory, disk := placement.StageCost(true, weights, sessionKV)
	if prepared.nativeQ8 {
		if backend != "llama.cpp" || prepared.nativeGGUF.Path == "" || prepared.nativeGGUF.Bytes <= 0 {
			return nil, 0, errors.New("verified quantized GGUF required for native stage")
		}
		memory, disk = placement.NativeQ8ResidentCost(prepared.nativeGGUF.Bytes, sessionKV), 0
	} else if backend != "llama.cpp" {
		disk = 0
	}
	extra := placement.Memory(0, sessionKV*2, 0)
	for slots := maximum; slots > 0; slots-- {
		lease, err := reserve(ctx, memory+int64(slots-1)*extra, disk)
		if err == nil {
			prepared.contextLimit = tokens
			return lease, slots, nil
		}
		if !errors.Is(err, placement.ErrCapacity) || slots == 1 {
			return nil, 0, err
		}
	}
	return nil, 0, placement.ErrCapacity
}

func stageWeightBytes(dir, backend string, selected int64) (int64, error) {
	files, err := filepath.Glob(filepath.Join(dir, "model*.safetensors"))
	if err != nil {
		return 0, err
	}
	var weights int64
	for _, path := range files {
		info, err := os.Stat(path)
		if err != nil {
			return 0, err
		}
		if info.Size() <= 0 || info.Size() > 1<<40 || weights > (1<<40)-info.Size() {
			return 0, errors.New("invalid stage weight file size")
		}
		weights += info.Size()
	}
	if weights == 0 {
		return 0, errors.New("stage has no weights")
	}
	// llama.cpp converts the stage's indexed tensors even when a range download
	// falls back to storing the whole original shard.
	if backend == "llama.cpp" && selected > 0 {
		if selected > weights {
			return 0, errors.New("verified stage tensor sizes exceed the installed weight files")
		}
		return selected, nil
	}
	return weights, nil
}
