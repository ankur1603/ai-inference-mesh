package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

const packagedRuntime = "mesh-runtime.json"

type installedRuntime struct {
	fallback  *installedRuntime
	installer *runtimeInstaller
	Backend   string `json:"backend"`
	Python    string `json:"python"`
	Script    string `json:"script"`
	Library   string `json:"library,omitempty"`
}

type installedRuntimes struct {
	Default string           `json:"default"`
	MLX     installedRuntime `json:"mlx"`
	Llama   installedRuntime `json:"llama_cpp"`
}

func readRuntimes() (installedRuntimes, error) {
	path, explicit := os.LookupEnv("MESH_RUNTIME_CONFIG")
	packaged := false
	if path == "" {
		explicit = false
		path = filepath.Join(".mesh-runtime", "runtime.json")
		if executable, err := os.Executable(); err == nil {
			if resolved, err := filepath.EvalSymlinks(executable); err == nil {
				executable = resolved
			}
			candidate := filepath.Join(filepath.Dir(executable), packagedRuntime)
			if _, err := os.Stat(candidate); !errors.Is(err, os.ErrNotExist) {
				path, packaged = candidate, true
			}
		}
	}
	return readRuntimeReceipt(path, packaged, explicit)
}

func readRuntimeReceipt(path string, packaged, explicit bool) (installedRuntimes, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && !explicit && !packaged {
		return installedRuntimes{}, nil
	}
	if err != nil {
		return installedRuntimes{}, err
	}
	var config installedRuntimes
	if err := json.Unmarshal(raw, &config); err != nil {
		return config, fmt.Errorf("read installed stage runtime: %w", err)
	}
	for name, rt := range map[string]*installedRuntime{"mlx": &config.MLX, "llama.cpp": &config.Llama} {
		if rt.Backend != "" && rt.Backend != name {
			return config, fmt.Errorf("invalid backend for %s", name)
		}
		rt.Backend = name
	}
	if packaged {
		for _, runtime := range []*installedRuntime{&config.MLX, &config.Llama} {
			for _, field := range []*string{&runtime.Python, &runtime.Script, &runtime.Library} {
				if *field == "" {
					continue
				}
				if !filepath.IsLocal(*field) {
					return config, fmt.Errorf("invalid packaged runtime path %q", *field)
				}
				*field = filepath.Join(filepath.Dir(path), *field)
			}
		}
	}
	if (config.Default != "mlx" && config.Default != "llama.cpp") ||
		config.selected().Python == "" || config.selected().Script == "" {
		return config, errors.New("invalid installed stage runtime configuration")
	}
	return config, nil
}

func (r installedRuntimes) selected() installedRuntime {
	if r.Default == "llama.cpp" {
		return r.Llama
	}
	if r.Default == "mlx" {
		return r.MLX
	}
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		return installedRuntime{Backend: "mlx", Python: defaultMLXPython(), Script: "worker/mlx_worker.py"}
	}
	return installedRuntime{Backend: "llama.cpp", Python: "python3", Script: "worker/llama_stage_worker.py"}
}

// Only automatic selection may fall back to another configured adapter.
func (r installedRuntimes) automatic() installedRuntime {
	rt := r.selected()
	other := r.Llama
	if rt.Backend == "llama.cpp" {
		other = r.MLX
	}
	if other.Python != "" {
		rt.fallback = &other
	}
	return rt
}

func (r installedRuntimes) selectBackend(backend string) (installedRuntime, error) {
	defaultRuntime := r.selected()
	switch backend {
	case "", "auto", defaultRuntime.Backend:
		return defaultRuntime, nil
	case "mlx":
		if r.MLX.Python != "" {
			return r.MLX, nil
		}
	case "llama.cpp":
		if r.Llama.Library != "" {
			return r.Llama, nil
		}
	default:
		return installedRuntime{}, errors.New("-runtime must be auto, mlx, or llama.cpp")
	}
	return installedRuntime{}, fmt.Errorf("%s stage runtime unavailable. Run scripts/install.py", backend)
}

func (r installedRuntimes) workerPreference(name string) (installedRuntime, error) {
	if name == "" || name == "auto" {
		return r.automatic(), nil
	}
	return r.selectBackend(name)
}
