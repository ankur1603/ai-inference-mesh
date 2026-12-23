package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/placement"
)

func TestStageAdmitsOnlySessionsWithKVCapacity(t *testing.T) {
	t.Setenv("MESH_MAX_STAGE_SESSIONS", "2")
	root := t.TempDir()
	dir := filepath.Join(root, "stage-000")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	config := `{"head_dim":64,"num_key_value_heads":4,"max_position_embeddings":4096}`
	for name, data := range map[string]string{"config.json": config, "partition.json": `{"start_layer":0,"end_layer":2}`, "model.safetensors": "weights"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	perLayer, err := placement.KVPerLayer([]byte(config))
	if err != nil {
		t.Fatal(err)
	}
	budget := placement.Memory(7, 2*perLayer, 0)
	var attempts []int64
	lease, slots, err := reserveStage(t.Context(), &provisionedStage{root: root}, "mlx", func(_ context.Context, bytes, _ int64) (io.Closer, error) {
		attempts = append(attempts, bytes)
		if bytes > budget {
			return nil, placement.ErrCapacity
		}
		return io.NopCloser(strings.NewReader("")), nil
	})
	if err != nil || slots != 1 || len(attempts) != 2 || attempts[1] != budget {
		t.Fatalf("slots = %d, attempts = %v, err = %v", slots, attempts, err)
	}
	lease.Close()
}

func TestStageWeightBytesWithWholeShardFallback(t *testing.T) {
	dir := t.TempDir()
	const shardSize, selectedSize = 320, 76
	if err := os.WriteFile(filepath.Join(dir, "model.safetensors"), make([]byte, shardSize), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		backend  string
		selected int64
		want     int64
	}{
		{"llama.cpp", selectedSize, selectedSize},
		{"llama.cpp", 0, shardSize},
		{"mlx", selectedSize, shardSize},
	} {
		got, err := stageWeightBytes(dir, tc.backend, tc.selected)
		if err != nil || got != tc.want {
			t.Fatalf("%s with %d selected bytes: got %d, %v; want %d bytes", tc.backend, tc.selected, got, err, tc.want)
		}
	}
}

func TestHybridStageContextFallsBackWithinBudget(t *testing.T) {
	t.Setenv("MESH_MAX_STAGE_SESSIONS", "2")
	t.Setenv("MESH_STAGE_CONTEXT_TOKENS", "16384")
	root := t.TempDir()
	dir := filepath.Join(root, "stage-000")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	config := `{"model_type":"qwen3_5","text_config":{"model_type":"qwen3_5_text","num_hidden_layers":2,"hidden_size":128,"max_position_embeddings":262144,"tie_word_embeddings":false,"layer_types":["linear_attention","full_attention"],"full_attention_interval":2,"num_key_value_heads":1,"head_dim":64,"linear_num_key_heads":1,"linear_num_value_heads":2,"linear_key_head_dim":32,"linear_value_head_dim":32,"linear_conv_kernel_dim":4}}`
	for name, data := range map[string]string{"config.json": config, "partition.json": `{"start_layer":0,"end_layer":2}`, "model.safetensors": "weights"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	layout, err := artifact.HybridConfig([]byte(config), 2)
	if err != nil {
		t.Fatal(err)
	}
	stage := provisionedStage{root: root, hybrid: layout}
	budget := placement.Memory(7, 8192*64*8+9728, 0)
	reserve := func(_ context.Context, bytes, _ int64) (io.Closer, error) {
		if bytes > budget {
			return nil, placement.ErrCapacity
		}
		return io.NopCloser(strings.NewReader("")), nil
	}
	if _, _, err := reserveStage(t.Context(), &stage, "llama.cpp", reserve); err == nil {
		t.Fatal("incompatible runtime admitted")
	}
	lease, slots, err := reserveStage(t.Context(), &stage, "mlx", reserve)
	if err != nil || slots != 1 || stage.contextLimit != 8192 {
		t.Fatalf("slots=%d context=%d err=%v", slots, stage.contextLimit, err)
	}
	lease.Close()
	budget = 0
	if _, _, err := reserveStage(t.Context(), &stage, "mlx", reserve); err != placement.ErrCapacity {
		t.Fatalf("insufficient memory: %v", err)
	}
	layout.Recurrent++
	if _, _, err := reserveStage(t.Context(), &stage, "mlx", reserve); err == nil || err == placement.ErrCapacity {
		t.Fatalf("changed layout accepted: %v", err)
	}
}
