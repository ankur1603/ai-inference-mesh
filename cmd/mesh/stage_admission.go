package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"ai-inference-mesh/internal/placement"
)

// stageAdmission sizes the installed artifact and any host-side weight expansion.
func stageAdmission(ctx context.Context, prepared provisionedStage, backend string) (io.Closer, int, error) {
	host, err := placement.OpenHost()
	if err != nil {
		return nil, 0, err
	}
	return reserveStage(ctx, prepared, backend, func(ctx context.Context, bytes, disk int64) (io.Closer, error) {
		return host.ReserveInstall(ctx, bytes, disk, os.TempDir())
	})
}

func reserveStage(ctx context.Context, prepared provisionedStage, backend string, reserve func(context.Context, int64, int64) (io.Closer, error)) (io.Closer, int, error) {
	maximum := 2
	if raw := os.Getenv("MESH_MAX_STAGE_SESSIONS"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 8 {
			return nil, 0, fmt.Errorf("MESH_MAX_STAGE_SESSIONS must be between 1 and 8")
		}
		maximum = parsed
	}
	if backend == "vllm" {
		maximum = 1
	}
	dir := filepath.Join(prepared.root, fmt.Sprintf("stage-%03d", prepared.stage.Rank))
	config, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		return nil, 0, err
	}
	kv, err := placement.KVPerLayer(config)
	if err != nil {
		return nil, 0, err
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
	runtimeWeights, conversion := weights, int64(0)
	if backend == "llama.cpp" || backend == "vllm" {
		// The affine source can contain 2-bit tensors. Loading FP16 can expand
		// those matrices eightfold. Conversion also materializes FP32 buffers.
		runtimeWeights, conversion = weights*8, weights*16
	}
	sessionKV := (partition.End - partition.Start) * kv
	// KVPerLayer already sizes the full context at four bytes per K and V
	// element. Each request occupies one of the pre-reserved slots.
	memory := placement.Memory(runtimeWeights, sessionKV, conversion)
	extra := placement.Memory(0, sessionKV*2, 0)
	var disk int64
	if backend == "llama.cpp" {
		disk = runtimeWeights * 2
	}
	for slots := maximum; ; slots-- {
		lease, err := reserve(ctx, memory+int64(slots-1)*extra, disk)
		if err == nil || slots == 1 || !errors.Is(err, placement.ErrCapacity) {
			return lease, slots, err
		}
	}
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
