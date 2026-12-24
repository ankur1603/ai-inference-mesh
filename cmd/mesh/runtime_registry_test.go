package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRuntimeReportMatchesWorker(t *testing.T) {
	for _, tc := range []struct{ os, arch, preferred, broken, want string }{
		{"darwin", "arm64", "mlx", "", "mlx"},
		{"darwin", "arm64", "mlx", "mlx", "llama.cpp"},
		{"darwin", "arm64", "llama.cpp", "", "llama.cpp"},
		{"darwin", "amd64", "mlx", "", "llama.cpp"},
		{"windows", "amd64", "mlx", "", "llama.cpp"},
		{"windows", "amd64", "llama.cpp", "llama.cpp", ""},
		{"linux", "arm64", "mlx", "", "llama.cpp"},
	} {
		t.Run(strings.Join([]string{tc.os, tc.arch, tc.preferred, tc.broken}, "-"), func(t *testing.T) {
			installed := installedRuntimes{Default: tc.preferred, MLX: installedRuntime{Backend: "mlx", Python: "python", Script: "mlx.py"}, Llama: installedRuntime{Backend: "llama.cpp", Python: "python", Script: "native.py", Library: "native"}}
			registry := runtimeRegistry{tc.os, tc.arch, func(_ context.Context, rt installedRuntime) bool {
				if rt.Backend == "mlx" && (tc.os != "darwin" || tc.arch != "arm64") {
					t.Fatal("probed incompatible MLX")
				}
				if rt.Backend != "mlx" && rt.Backend != "llama.cpp" {
					t.Fatal("probed unavailable adapter")
				}
				return rt.Backend != tc.broken
			}}
			report := registry.report(t.Context(), installed)
			if report.Automatic != tc.want || len(report.Runtimes) != 5 {
				t.Fatalf("report %+v", report)
			}
			for _, c := range report.Runtimes {
				if c.Ready != (c.Reason == "") {
					t.Errorf("inconsistent capability %+v", c)
				}
				if c.Name == "llama.cpp" && (!c.MiddleOnly || !c.RequiresConversion) {
					t.Fatal("missing restrictions")
				}
			}
			auto, err := installed.workerPreference("auto")
			if err != nil {
				t.Fatal(err)
			}
			got, err := registry.resolve(t.Context(), auto)
			if got.Backend != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("got %+v, %v", got, err)
			}
			pinned, err := installed.workerPreference(tc.preferred)
			if err != nil {
				t.Fatal(err)
			}
			got, err = registry.resolve(t.Context(), pinned)
			if tc.want != tc.preferred && err == nil {
				t.Fatalf("unexpected fallback %+v", got)
			}
		})
	}
}

func TestRuntimeProbeGuardrails(t *testing.T) {
	r := runtimeRegistry{"windows", "amd64", func(context.Context, installedRuntime) bool { t.Fatal("probe should be skipped"); return false }}
	if c := r.check(t.Context(), installedRuntime{Backend: "llama.cpp"}); c.Ready || !strings.Contains(c.Reason, "library") {
		t.Fatal(c)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.resolve(ctx, installedRuntime{Backend: "mlx"}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("MESH_RUNTIME_CONFIG", path)
	if err := os.WriteFile(path, []byte(`{"default":"mlx","mlx":{"backend":"llama.cpp","python":"py","script":"x"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readRuntimes(); err == nil {
		t.Fatal("accepted mismatched adapter")
	}
}

func TestNvidiaDevices(t *testing.T) {
	got := parseNvidiaDevices("GPU A, 8192\r\nGPU B, [N/A]\nGPU C, 16384\n")
	if len(got) != 2 || got[0].Name != "GPU A" || got[1].VRAMMiB != 16384 {
		t.Fatal(got)
	}
}

func TestManagedRuntimeSelection(t *testing.T) {
	r := runtimeRegistry{"darwin", "arm64", func(context.Context, installedRuntime) bool { return true }}
	mlx := installedRuntime{Backend: "mlx", Python: "mlx-python", Script: "mlx.py"}
	native := installedRuntime{Backend: "llama.cpp", Python: "native-python", Script: "native.py", Library: "libstage", fallback: &mlx}
	base, alt, err := r.managed(t.Context(), native, true)
	if err != nil || base.Backend != "mlx" || alt == nil || alt.Backend != "llama.cpp" {
		t.Fatalf("base %+v native %+v err %v", base, alt, err)
	}
	p := provisioner{native: alt, weights: 8 << 30, disk: 8 << 30}
	if p.preferredNative(1<<20, 1<<20, 1<<20) != alt || p.preferredNative(1<<30, 0, 0) != nil || p.preferredNative(1<<20, 0, 8<<30) != nil {
		t.Fatal("incorrect expansion or scratch budget")
	}
	worker := stageWorker{backend: base.Backend, python: base.Python}
	chosen := worker.forStage(provisionedStage{native: alt})
	if chosen.python != "native-python" || chosen.backend != "llama.cpp" || chosen.options[1] != "libstage" || worker.forStage(provisionedStage{}).backend != "mlx" {
		t.Fatal("stage selection leaked across workers")
	}
	pin, err := native.preferred("llama.cpp")
	if err != nil {
		t.Fatal(err)
	}
	base, alt, err = r.managed(t.Context(), pin, true)
	if err != nil || base.Backend != "llama.cpp" || alt != nil {
		t.Fatal("explicit runtime lost")
	}
	if _, err := pin.preferred("mlx"); err == nil {
		t.Fatal("bypassed explicit runtime")
	}
	if options := r.options(t.Context(), native); len(options) != 6 || !strings.Contains(options[0].Detail, "llama.cpp") || options[1].Reason != "" || options[3].Reason == "" {
		t.Fatal(options)
	}
}
