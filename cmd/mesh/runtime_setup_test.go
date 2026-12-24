package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestOnDemandInstall(t *testing.T) {
	calls := 0
	available := true
	i := runtimeInstaller{root: t.TempDir(), registry: runtimeRegistry{"darwin", "arm64", func(context.Context, installedRuntime) bool { return available }}}
	i.run = func(ctx context.Context, name, dir string) error {
		calls++
		if name != "mlx" || dir != filepath.Join(i.root, "mlx") {
			t.Fatal(name, dir)
		}
		return os.WriteFile(filepath.Join(dir, "runtime.json"), []byte(`{"default":"mlx","mlx":{"python":"python","script":"worker.py"}}`), 0600)
	}
	if _, err := i.ensure(t.Context(), "../wrong"); err == nil {
		t.Fatal("untrusted target accepted")
	}
	for range 2 {
		rt, err := i.ensure(t.Context(), "mlx")
		if err != nil || rt.Backend != "mlx" {
			t.Fatal(rt, err)
		}
	}
	available = false
	if _, err := i.ensure(t.Context(), "mlx"); err == nil || calls != 1 {
		t.Fatal("failed probe accepted or installed twice")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := i.ensure(ctx, "llama.cpp"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
func TestRuntimeInstallConsent(t *testing.T) {
	var r installedRuntimes
	rt, err := r.withInstaller("auto", "")
	if err != nil || rt.installer != nil {
		t.Fatal("unexpected install permission")
	}
	if _, err := r.withInstaller("auto", "."); err == nil {
		t.Fatal("relative source accepted")
	}
	if _, err := r.withInstaller("auto", t.TempDir()); err == nil {
		t.Fatal("missing installer accepted")
	}
}
