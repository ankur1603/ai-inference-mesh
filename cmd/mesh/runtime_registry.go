package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"ai-inference-mesh/internal/hostinfo"
)

// Local readiness only. A model and a rank must still pass placement checks.
type runtimeCapability struct {
	Name               string `json:"name"`
	Ready              bool   `json:"ready"`
	Reason             string `json:"reason,omitempty"`
	MiddleOnly         bool   `json:"middle_only,omitempty"`
	RequiresConversion bool   `json:"requires_conversion,omitempty"`
}

type runtimeRegistry struct {
	os, arch string
	probe    func(context.Context, installedRuntime) bool
}

func localRegistry() runtimeRegistry {
	return runtimeRegistry{runtime.GOOS, runtime.GOARCH, func(ctx context.Context, rt installedRuntime) bool {
		if rt.Backend == "mlx" {
			return mlxAvailable(ctx, rt.Python, rt.Script)
		}
		return (stageWorker{python: rt.Python, script: rt.Script, options: []string{"--library", rt.Library}}).nativeAvailable(ctx)
	}}
}

func (r runtimeRegistry) check(ctx context.Context, rt installedRuntime) runtimeCapability {
	c := runtimeCapability{Name: rt.Backend}
	switch rt.Backend {
	case "mlx":
		if r.os != "darwin" || r.arch != "arm64" {
			c.Reason = "MLX requires an Apple Silicon Mac running native arm64 Mesh"
		}
	case "llama.cpp":
		c.MiddleOnly = true
		c.RequiresConversion = true
		if rt.Library == "" {
			c.Reason = "Install the llama.cpp stage library and configure its path"
		}
	case "vllm":
		c.Reason = "Experimental standalone stage only. Managed workers cannot use vLLM"
	case "omlx", "strata":
		c.Reason = "No Mesh stage adapter is available"
	default:
		c.Reason = "Unknown Mesh runtime"
	}
	if c.Reason != "" {
		return c
	}
	switch {
	case rt.Python == "" || rt.Script == "":
		c.Reason = "Install the runtime or configure its Python and worker script"
	case !r.probe(ctx, rt):
		if rt.Backend == "mlx" {
			c.Reason = "Check the MLX worker script and Python imports for mlx.core and mlx_lm"
		} else {
			c.Reason = "Check the worker script, Python dependencies and native Mesh stage library ABI"
		}
	default:
		c.Ready = true
	}
	return c
}

func (r runtimeRegistry) resolve(ctx context.Context, rt installedRuntime) (installedRuntime, error) {
	var failures []error
	for candidate := &rt; candidate != nil; candidate = candidate.fallback {
		c := r.check(ctx, *candidate)
		if err := ctx.Err(); err != nil {
			return installedRuntime{}, err
		}
		if c.Ready {
			chosen := *candidate
			chosen.fallback = nil
			return chosen, nil
		}
		failures = append(failures, fmt.Errorf("%s stage runtime unavailable. %s", c.Name, c.Reason))
	}
	return installedRuntime{}, errors.Join(failures...)
}

type nvidiaDevice struct {
	Name    string `json:"name"`
	VRAMMiB uint64 `json:"vram_mib"`
}

// Device inventory is independent of whether the installed library can offload.
func nvidiaDevices(ctx context.Context) []nvidiaDevice {
	if runtime.GOOS != "windows" && runtime.GOOS != "linux" {
		return nil
	}
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	raw, err := exec.CommandContext(probe, "nvidia-smi", "--query-gpu=name,memory.total", "--format=csv,noheader,nounits").Output()
	if err != nil {
		return nil
	}
	return parseNvidiaDevices(string(raw))
}

func parseNvidiaDevices(raw string) []nvidiaDevice {
	var devices []nvidiaDevice
	for _, line := range strings.Split(raw, "\n") {
		name, value, ok := strings.Cut(line, ",")
		memory, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
		if ok && err == nil && memory > 0 && strings.TrimSpace(name) != "" {
			devices = append(devices, nvidiaDevice{strings.TrimSpace(name), memory})
		}
	}
	return devices
}

type runtimeReport struct {
	NVIDIA    []nvidiaDevice      `json:"nvidia_devices,omitempty"`
	OS        string              `json:"os"`
	Arch      string              `json:"arch"`
	CPUs      int                 `json:"logical_cpus"`
	Memory    uint64              `json:"physical_memory_bytes,omitempty"`
	Available uint64              `json:"available_memory_bytes,omitempty"`
	Disk      int64               `json:"free_disk_bytes,omitempty"`
	Automatic string              `json:"automatic,omitempty"`
	Runtimes  []runtimeCapability `json:"runtimes"`
}

func (r runtimeRegistry) report(ctx context.Context, installed installedRuntimes) runtimeReport {
	report := runtimeReport{OS: r.os, Arch: r.arch}
	preferred := installed.selected()
	for _, name := range []string{"mlx", "llama.cpp", "vllm", "omlx", "strata"} {
		rt := installedRuntime{Backend: name}
		if name == preferred.Backend {
			rt = preferred
		} else if name == "mlx" {
			rt = installed.MLX
		} else if name == "llama.cpp" {
			rt = installed.Llama
		}
		rt.Backend = name
		c := r.check(ctx, rt)
		report.Runtimes = append(report.Runtimes, c)
		if c.Ready && (report.Automatic == "" || name == preferred.Backend) {
			report.Automatic = name
		}
	}
	return report
}

func runRuntimes(args []string) error {
	flags := flag.NewFlagSet("mesh runtimes", flag.ContinueOnError)
	source := runtimeSourceFlag(flags)
	backend := flags.String("runtime", "auto", "runtime to prepare when installing")
	cache := flags.String("cache", ".", "path for free disk measurement")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("usage: mesh runtimes [-cache path]")
	}
	installed, err := readRuntimes()
	if err != nil {
		return err
	}
	if *source != "" {
		rt, err := installed.withInstaller(*backend, *source)
		if err != nil {
			return err
		}
		ready, err := localRegistry().resolve(context.Background(), rt)
		if err != nil {
			ready, err = rt.installer.ensure(context.Background(), rt.Backend)
			if err != nil {
				return err
			}
		}
		installed.Default = ready.Backend
		if ready.Backend == "mlx" {
			installed.MLX = ready
		} else {
			installed.Llama = ready
		}
	} else if *backend != "auto" {
		return errors.New("-runtime requires -install-missing-from")
	}
	report := localRegistry().report(context.Background(), installed)
	report.NVIDIA = nvidiaDevices(context.Background())
	report.CPUs = runtime.NumCPU()
	report.Memory = hostinfo.PhysicalMemory()
	report.Available = hostinfo.AvailableMemory()
	report.Disk, err = hostinfo.FreeDisk(*cache)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(report)
}

// A managed worker can use MLX for all ranks and optionally honor a native
// default for verified middle blocks. Pinned choices have no fallback.
func (r runtimeRegistry) managed(ctx context.Context, preference installedRuntime, supervised bool) (installedRuntime, *installedRuntime, error) {
	primary, err := r.resolve(ctx, preference)
	if err != nil {
		return installedRuntime{}, nil, err
	}
	if supervised && primary.Backend == "llama.cpp" && preference.fallback != nil && preference.fallback.Backend == "mlx" {
		if mlx, err := r.resolve(ctx, *preference.fallback); err == nil {
			return mlx, &primary, nil
		}
		if ctx.Err() != nil {
			return installedRuntime{}, nil, ctx.Err()
		}
	}
	return primary, nil, nil
}
