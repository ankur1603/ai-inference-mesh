package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/placement"
)

func (w stageWorker) supportsNativeQ8(ctx context.Context) bool {
	if w.backend != "llama.cpp" || os.Getenv("MESH_NATIVE_Q8") != "1" {
		return false
	}
	probe, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probe, w.python, w.script, "--probe-q8").Output()
	return err == nil && strings.TrimSpace(string(out)) == "native_q8_v1"
}

func (w stageWorker) prepareNativeQ8(ctx context.Context, prepared *provisionedStage,
	reserve func(context.Context, int64, int64) (io.Closer, error)) error {
	if !prepared.nativeQ8 {
		return nil
	}
	pin, err := artifact.PinStage(ctx, prepared.root)
	if err != nil {
		return err
	}
	defer pin.Close()
	// Keep the temporary lease separate from serving and KV reservations.
	// Acquire it only if a cached stage cannot be verified.
	var lease io.Closer
	defer func() {
		if lease != nil {
			_ = lease.Close()
		}
	}()
	run := func(mode, output string, limit int64) ([]byte, error) {
		started := time.Now()
		out, err := exec.CommandContext(ctx, w.python, w.script, mode, prepared.root,
			strconv.Itoa(prepared.stage.Rank), output, strconv.FormatInt(limit, 10)).CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("native Q8 conversion: %w: %s", err, strings.TrimSpace(string(out)))
		}
		if mode == "--prepare-q8" {
			log.Printf("native Q8 conversion for %s stage %d took %s", prepared.stage.Model, prepared.stage.Rank, time.Since(started).Round(time.Millisecond))
		}
		return out, nil
	}
	stage, reused, err := artifact.EnsureNativeQ8(ctx, prepared.root, prepared.stage.Rank, prepared.cacheBudget,
		func(output string) (int64, error) {
			var err error
			lease, err = reserve(ctx, placement.NativeQ8ConversionMemory, 0)
			if err != nil {
				return 0, err
			}
			out, err := run("--estimate-q8", output, 16<<20)
			if err != nil {
				return 0, err
			}
			return strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
		},
		func(output string, limit int64) error {
			_, err := run("--prepare-q8", output, limit-64)
			return err
		})
	if err != nil {
		return err
	}
	if reused {
		log.Printf("reused cached native Q8 for %s stage %d", prepared.stage.Model, prepared.stage.Rank)
	}
	prepared.nativeGGUF = stage
	return nil
}
