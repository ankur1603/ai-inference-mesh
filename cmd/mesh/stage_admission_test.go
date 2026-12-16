package main

import (
	"os"
	"path/filepath"
	"testing"
)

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
