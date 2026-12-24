package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"ai-inference-mesh/internal/placement"
)

// Only the local operator supplies the source tree. No catalog value is ever
// passed to the installer, including repository names or model identifiers.
type runtimeInstaller struct {
	root     string
	run      func(context.Context, string, string) error
	registry runtimeRegistry
}

func runtimeSourceFlag(flags *flag.FlagSet) *string {
	return flags.String("install-missing-from", "", "allow installing a missing stage runtime using this trusted absolute Mesh checkout path")
}

func (r installedRuntimes) withInstaller(name, source string) (installedRuntime, error) {
	rt, err := r.workerPreference(name)
	if source == "" {
		return rt, err
	}
	if !filepath.IsAbs(source) {
		return installedRuntime{}, errors.New("provide an absolute path to a trusted Mesh checkout")
	}
	script := filepath.Join(source, "scripts", "install.py")
	if info, e := os.Stat(script); e != nil || !info.Mode().IsRegular() {
		return installedRuntime{}, errors.New("trusted checkout must contain scripts/install.py")
	}
	if err != nil {
		if name != "mlx" && name != "llama.cpp" {
			return installedRuntime{}, err
		}
		rt = installedRuntime{Backend: name}
	}
	if rt.Backend == "mlx" && (runtime.GOOS != "darwin" || runtime.GOARCH != "arm64") {
		return installedRuntime{}, errors.New("MLX requires Apple Silicon")
	}
	installer := &runtimeInstaller{root: filepath.Join(source, ".mesh-runtime", "on-demand"), registry: localRegistry()}
	installer.run = func(ctx context.Context, backend, dir string) error {
		python := "python3"
		if runtime.GOOS == "windows" {
			python = "python"
		}
		cmd := exec.CommandContext(ctx, python, "-I", script, "--runtime", backend, "--destination", dir)
		cmd.Dir = source
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		return cmd.Run()
	}
	rt.installer = installer
	if ready, e := installer.receipt(rt.Backend); e == nil {
		ready.installer = installer
		ready.fallback = rt.fallback
		return ready, nil
	}
	return rt, nil
}

func (i *runtimeInstaller) receipt(name string) (installedRuntime, error) {
	config, err := readRuntimeReceipt(filepath.Join(i.root, name, "runtime.json"), false, true)
	if err != nil {
		return installedRuntime{}, err
	}
	if config.Default != name {
		return installedRuntime{}, errors.New("runtime receipt has the wrong backend")
	}
	return config.selected(), nil
}

func (i *runtimeInstaller) ensure(ctx context.Context, name string) (installedRuntime, error) {
	if name != "mlx" && name != "llama.cpp" {
		return installedRuntime{}, errors.New("unsupported installation target")
	}
	dir := filepath.Join(i.root, name)
	lock, err := portalLock(ctx, dir, ".install.lock")
	if err != nil {
		return installedRuntime{}, err
	}
	defer lock.Close()
	rt, err := i.receipt(name)
	if errors.Is(err, os.ErrNotExist) {
		log.Printf("installing locally authorized %s worker", name)
		if err := i.run(ctx, name, dir); err != nil {
			return installedRuntime{}, fmt.Errorf("install %s: %w", name, err)
		}
		rt, err = i.receipt(name)
	}
	if err != nil {
		return installedRuntime{}, err
	}
	return i.registry.resolve(ctx, rt)
}

// Wait for an eligible signed Hub plan before building dependencies. Actual
// admission and claim acquisition are repeated after the adapter passes its probe.
func (p *provisioner) waitRuntimeDemand(ctx context.Context, control *stageControl) error {
	var resume <-chan struct{}
	if control != nil {
		resume = control.change
	}
	p.accept = func(a assignment) bool {
		if a.hub == nil {
			return false
		}
		weights, state := a.memoryInputs()
		memory, scratch := placement.StageCost(p.middleOnly, weights, state)
		disk, _, download := a.hub.Sizes(a.rank)
		return (p.download == 0 || download <= p.download) && memory <= p.weights && scratch <= p.disk-disk
	}
	for ctx.Err() == nil {
		changed := p.store.Changed()
		if control == nil || !control.snapshot().Paused {
			choices, err := p.candidates(ctx)
			if err == nil && len(choices) > 0 && (control == nil || !control.snapshot().Paused) {
				return ctx.Err()
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		case <-resume:
		case <-time.After(30 * time.Second):
		}
	}
	return ctx.Err()
}
