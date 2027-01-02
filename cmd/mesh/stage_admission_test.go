package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/placement"
)

func TestMLXReservesOnlyWeightsAtStartupAndAdmitsActualContext(t *testing.T) {
	t.Setenv("MESH_MAX_STAGE_SESSIONS", "2")
	root := t.TempDir()
	dir := filepath.Join(root, "stage-000")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	config := `{"head_dim":64,"num_key_value_heads":4,"max_position_embeddings":32768}`
	for name, data := range map[string]string{"config.json": config, "partition.json": `{"start_layer":0,"end_layer":2}`, "model.safetensors": "weights"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	perToken, err := placement.KVAtContext([]byte(config), 1)
	if err != nil {
		t.Fatal(err)
	}
	weights := placement.Memory(7, 0, 0)
	const contextBudget = 8192
	budget := weights + 2*2*perToken*contextBudget
	var attempts []int64
	stage := provisionedStage{root: root}
	lease, slots, err := reserveStage(t.Context(), &stage, "mlx", func(_ context.Context, bytes, _ int64) (io.Closer, error) {
		attempts = append(attempts, bytes)
		if len(attempts) == 1 && bytes > budget || len(attempts) > 1 && bytes > budget-weights {
			return nil, placement.ErrCapacity
		}
		return io.NopCloser(strings.NewReader("")), nil
	})
	if err != nil || slots != 2 || stage.contextLimit != 32768 || len(attempts) != 1 || attempts[0] != weights {
		t.Fatalf("slots = %d, context = %d, attempts = %v, err = %v", slots, stage.contextLimit, attempts, err)
	}
	defer lease.Close()
	reservation, err := stage.reserveContext(t.Context(), 8192)
	if err != nil {
		t.Fatal(err)
	}
	reservation.Close()
	if attempts[1] != 2*2*perToken*8192 {
		t.Fatalf("unexpected KV reservation: %d", attempts[1])
	}
	if _, err := stage.reserveContext(t.Context(), 8193); err != placement.ErrCapacity {
		t.Fatalf("context over host capacity was not rejected: %v", err)
	}
	if _, err := stage.reserveContext(t.Context(), 32769); err == nil || err == placement.ErrCapacity {
		t.Fatalf("model limit was not distinguished from capacity: %v", err)
	}
}

func TestFullContextStageReservesTheSignedWorkload(t *testing.T) {
	t.Setenv("MESH_MAX_STAGE_SESSIONS", "2")
	root := t.TempDir()
	dir := filepath.Join(root, "stage-000")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	config := `{"head_dim":64,"num_key_value_heads":4,"max_position_embeddings":32769}`
	for name, data := range map[string]string{"config.json": config, "partition.json": `{"start_layer":0,"end_layer":2}`, "model.safetensors": "weights"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	stage := provisionedStage{root: root, model: cluster.Model{ContextTokens: 32769, ContextSessions: 2}}
	perToken, err := placement.KVAtContext([]byte(config), 1)
	if err != nil {
		t.Fatal(err)
	}
	want := placement.Memory(7, 2*2*2*perToken*33024, 0)
	lease, slots, err := reserveStage(t.Context(), &stage, "mlx", func(_ context.Context, bytes, _ int64) (io.Closer, error) {
		if bytes != want {
			t.Fatalf("reserved %d bytes, want %d", bytes, want)
		}
		return io.NopCloser(strings.NewReader("")), nil
	})
	if err != nil || slots != 2 || stage.contextLimit != 32769 {
		t.Fatalf("unexpected admission: %d slots, %d tokens, %v", slots, stage.contextLimit, err)
	}
	lease.Close()
	stage.model.ContextTokens--
	if _, _, err := reserveStage(t.Context(), &stage, "mlx", nil); err == nil {
		t.Fatal("worker accepted a signed context that differs from the checkpoint")
	}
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

func TestHybridStageKeepsNativeLimitAndBudgetsRecurrentMemory(t *testing.T) {
	t.Setenv("MESH_MAX_STAGE_SESSIONS", "2")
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
	budget := placement.Memory(7, 0, 0)
	var requested int64
	reserve := func(_ context.Context, bytes, _ int64) (io.Closer, error) {
		requested = bytes
		if bytes > budget {
			return nil, placement.ErrCapacity
		}
		return io.NopCloser(strings.NewReader("")), nil
	}
	if _, _, err := reserveStage(t.Context(), &stage, "llama.cpp", reserve); err == nil {
		t.Fatal("incompatible runtime admitted")
	}
	lease, slots, err := reserveStage(t.Context(), &stage, "mlx", reserve)
	if err != nil || slots != 2 || stage.contextLimit != 262144 {
		t.Fatalf("slots=%d context=%d err=%v", slots, stage.contextLimit, err)
	}
	lease.Close()
	state, err := stage.reserveContext(t.Context(), 8192)
	if err != nil {
		t.Fatal(err)
	}
	state.Close()
	if requested != 2*(8192*64*8+9728) {
		t.Fatalf("did not budget attention and recurrent memory: %d", requested)
	}
	budget = 0
	if _, _, err := reserveStage(t.Context(), &stage, "mlx", reserve); err != placement.ErrCapacity {
		t.Fatalf("insufficient memory: %v", err)
	}
	layout.Recurrent++
	if _, _, err := reserveStage(t.Context(), &stage, "mlx", reserve); err == nil || err == placement.ErrCapacity {
		t.Fatalf("changed layout accepted: %v", err)
	}
}

func TestQ8AdmissionUsesActualGGUFSizeAndFitsOneSession(t *testing.T) {
	t.Setenv("MESH_MAX_STAGE_SESSIONS", "2")
	root := t.TempDir()
	dir := filepath.Join(root, "stage-000")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	config := `{"head_dim":64,"num_key_value_heads":4,"max_position_embeddings":8192}`
	for name, data := range map[string]string{"config.json": config, "partition.json": `{"start_layer":0,"end_layer":2}`, "model.safetensors": "weights"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	stage := provisionedStage{root: root, nativeQ8: true}
	kv, err := placement.KVAtContext([]byte(config), placement.ContextTokens)
	if err != nil {
		t.Fatal(err)
	}
	const quantizedBytes = 128 << 20
	budget := placement.NativeQ8ResidentCost(quantizedBytes, 2*kv)
	attempts := 0
	reserve := func(_ context.Context, bytes, disk int64) (io.Closer, error) {
		attempts++
		if disk != 0 {
			t.Fatal("re-reserved the disk space of a committed cached artifact")
		}
		if bytes > budget {
			return nil, placement.ErrCapacity
		}
		if bytes != budget {
			t.Fatalf("used %d bytes instead of the verified file plus one KV session: %d", bytes, budget)
		}
		return io.NopCloser(strings.NewReader("")), nil
	}
	if _, _, err := reserveStage(t.Context(), &stage, "llama.cpp", reserve); err == nil || attempts != 0 {
		t.Fatal("serving was admitted without a verified GGUF")
	}
	stage.nativeGGUF = artifact.NativeQ8Stage{Path: "stage.gguf", Bytes: quantizedBytes}
	lease, slots, err := reserveStage(t.Context(), &stage, "llama.cpp", reserve)
	if err != nil || slots != 1 || attempts != 2 {
		t.Fatalf("admission should fit one session: slots=%d attempts=%d err=%v", slots, attempts, err)
	}
	lease.Close()
}
