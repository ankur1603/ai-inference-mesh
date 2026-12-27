package main

import (
	"ai-inference-mesh/internal/catalogui"
	"context"
	"log"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/peerstage"
	"ai-inference-mesh/internal/placement"
	"ai-inference-mesh/internal/telemetry"
)

type workerNodeConfig struct {
	state, source, host, metrics, metricsHost string
	ca, cert, key                             string
	discovery                                 discovery.Config
	memberStreams                             bool
	memberLeaf                                func() ([]byte, error)
	metricsRoutes                             *http.ServeMux
}

type workerRuntimeConfig struct {
	listen, advertise, stageCache string
	stageRuntime                  installedRuntime
	disk, weights                 int64
	download                      int64
	adaptive                      bool
	threads                       int
	managedCache                  bool
}
type workerNode struct {
	cacheReading *atomic.Pointer[catalogui.CacheReading]
	stageCache   string
	store        *cluster.Store
	node         *discovery.Node
	creds        peerstage.Credentials
	identity     peerstage.PeerIdentity
	metrics      string
	control      *stageControl
}

type workerCacheStatus struct {
	mu       sync.Mutex
	problems map[string]string
}

func monitorStageCacheDisk(ctx context.Context, root string, budget int64, reading *atomic.Pointer[catalogui.CacheReading]) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		if used, temporary, orphaned, err := artifact.StageCacheDisk(root); err == nil {
			reading.Store(&catalogui.CacheReading{Used: used, Budget: budget, CheckedAt: time.Now().UTC().Format(time.RFC3339)})
			telemetry.WorkerCacheDisk(ctx, budget, used, temporary, orphaned)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *workerCacheStatus) set(runtime string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.problems, runtime)
	} else {
		s.problems[runtime] = err.Error()
	}
}

func (s *workerCacheStatus) get() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.problems)
}

func (c workerNodeConfig) open(ctx context.Context, disk int64, role string) (context.Context, workerNode, func(), error) {
	creds, err := peerstage.LoadCredentials(c.ca, c.cert, c.key)
	if err != nil {
		return ctx, workerNode{}, nil, err
	}
	if c.memberLeaf != nil {
		creds = creds.WithMembershipLeaf(c.memberLeaf)
	}
	store, err := cluster.OpenStore(c.state)
	if err != nil {
		creds.Close()
		return ctx, workerNode{}, nil, err
	}
	ctx, observer, metrics, closeObserver, err := openObservability(ctx, c.metrics, c.metricsHost, c.memberStreams, c.metricsRoutes)
	if err != nil {
		creds.Close()
		return ctx, workerNode{}, nil, err
	}
	node, creds, closeNode, err := openClusterNode(ctx, c.discovery, store, c.state, c.source, true, c.memberStreams, creds)
	if err != nil {
		creds.Close()
		closeObserver()
		return ctx, workerNode{}, nil, err
	}
	if logs := telemetry.LogsFromContext(ctx); logs != nil && c.memberStreams {
		node.ServeNodeLogs(store.Descriptor, logs)
	}
	closeService := func() { closeNode(); creds.Close(); closeObserver() }
	profile, err := cluster.ReadProfile(c.state)
	if err != nil {
		closeService()
		return ctx, workerNode{}, nil, err
	}
	identity := peerstage.PeerIdentity{Name: profile.Name, ID: node.ID(), Host: strings.TrimSpace(c.host),
		Worker: &peerstage.WorkerProfile{OS: runtime.GOOS, Arch: runtime.GOARCH, DiskBudget: disk}}
	observer.Identify(identity.Name, identity.ID, role)
	if c.memberStreams {
		node.ServeNodeMetrics(store.Descriptor, observer.WriteMetrics)
	}

	return ctx, workerNode{store: store, node: node, creds: creds, identity: identity, metrics: metrics}, closeService, nil
}

func (c workerNodeConfig) runAutomatic(ctx context.Context, config workerRuntimeConfig, connected workerConnection) error {
	ctx, worker, closeWorker, err := c.open(ctx, config.disk, "automatic_worker")
	if err != nil {
		return err
	}
	defer closeWorker()
	if len(c.discovery.RelaySeeds) != 0 || c.memberStreams {
		config.listen = "p2p:" + worker.node.ID()
	}
	return worker.runAutomatic(ctx, config, connected)
}

func (w workerNode) runAutomatic(ctx context.Context, c workerRuntimeConfig, connected workerConnection) error {
	rt := c.stageRuntime
	var native *installedRuntime
	var pending *runtimeInstaller
	supervised := c.managedCache && strings.HasPrefix(c.listen, "p2p:")
	if c.weights > 0 {
		var err error
		rt, native, err = localRegistry().managed(ctx, rt, supervised)
		if err != nil {
			if ctx.Err() != nil || c.stageRuntime.installer == nil {
				return err
			}
			rt = c.stageRuntime
			pending = rt.installer
		}
	}
	if c.managedCache {
		w.stageCache = c.stageCache
		w.cacheReading = new(atomic.Pointer[catalogui.CacheReading])
		go monitorStageCacheDisk(ctx, c.stageCache, c.disk, w.cacheReading)
	}
	if supervised && c.weights > 0 {
		control, err := openStageControl(filepath.Dir(c.stageCache))
		if err != nil {
			return err
		}
		w.control = control
		if rt.Backend == "mlx" {
			control.cpu = c.threads
		}
		w.node.ServeWorkerControl(w.store.Descriptor, control.pause)
	}
	status := &workerCacheStatus{problems: make(map[string]string)}
	if connected != nil {
		disconnect, err := connected(ctx, w, status.get)
		if err != nil {
			return err
		}
		defer disconnect()
	}
	if pending != nil {
		candidate := provisioner{download: c.download, store: w.store, node: w.node, rank: -1, cache: c.stageCache, weights: c.weights, disk: c.disk, middleOnly: rt.Backend == "llama.cpp", hybridText: rt.Backend == "mlx", qwenMoE: rt.Backend == "mlx"}
		if err := candidate.waitRuntimeDemand(ctx, w.control); err != nil {
			return err
		}
		ready, err := pending.ensure(ctx, rt.Backend)
		if err != nil {
			return err
		}
		rt = ready
	}
	offer := placement.WorkerOffer{Runtime: rt.Backend, WeightsMiB: c.weights >> 20,
		DiskMiB: c.disk >> 20, CPUThreads: c.threads, Managed: w.control != nil}
	w.node.SetWorkerOffer(offer)
	if c.weights == 0 {
		<-ctx.Done()
		return nil
	}
	stageProfile := *w.identity.Worker
	stageProfile.Runtime, stageProfile.WeightBudget, stageProfile.DiskBudget = rt.Backend, c.weights, c.disk
	stageProfile.Threads = c.threads
	stageIdentity := w.identity
	stageIdentity.Worker = &stageProfile
	stageListen := c.listen
	if stageListen == "" {
		stageListen = "127.0.0.1:0"
	}
	if strings.HasPrefix(stageListen, "p2p:") {
		stageListen = "stage-p2p:" + w.node.ID()
	}
	stage := stageWorker{timings: new(placement.PrefillHistory), python: rt.Python, script: rt.Script, listen: stageListen, advertise: c.advertise, backend: rt.Backend,
		node: w.node, creds: w.creds, identity: stageIdentity}
	p := provisioner{native: native, store: w.store, node: w.node, rank: -1,
		cache: c.stageCache, download: c.download, adaptive: c.adaptive, disk: c.disk, weights: c.weights, cacheHealth: func(err error) { status.set(rt.Backend, err) }}
	limit := c.threads
	if rt.Backend == "llama.cpp" {
		threads := c.threads
		if w.control != nil {
			threads = max(1, c.threads/2)
			limit = c.threads / threads
		}
		stage.options = []string{"--library", rt.Library, "--threads", strconv.Itoa(threads)}
		p.middleOnly = true
	}
	if c.managedCache {
		p.cachePolicy = func(digest string, remove func() error) (bool, error) {
			if _, ok := w.store.Current(); !ok {
				return false, nil
			}
			return true, remove()
		}
	}
	var err error
	if w.control != nil && strings.HasPrefix(stage.listen, "stage-p2p:") {
		err = stage.supervise(ctx, p, w.control, limit, offer)
	} else {
		err = stage.run(ctx, p)
	}
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// Probe the actual installed worker, since its Python files and MLX-LM can
// be older than the Go daemon. Older workers do not recognize this flag.
func (w stageWorker) supportsHybrid(ctx context.Context) bool {
	return w.probeMLXStage(ctx, "--probe-hybrid-text", "hybrid_text_v1")
}

func (w stageWorker) supportsQwenMoE(ctx context.Context) bool {
	return w.probeMLXStage(ctx, "--probe-qwen3-moe", "qwen3_moe_v1")
}

func (w stageWorker) probeMLXStage(ctx context.Context, flag, capability string) bool {
	if (w.backend != "mlx" && w.backend != "") || len(w.options) != 0 || w.python == "" || w.script == "" {
		return false
	}
	probe, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probe, w.python, w.script, flag).Output()
	return err == nil && strings.TrimSpace(string(out)) == capability
}

// Check the same Python dependencies and native ABI needed for middle blocks
// before advertising capacity. No weights are opened by this probe.
func (w stageWorker) nativeAvailable(ctx context.Context) bool {
	if len(w.options) < 2 || w.options[0] != "--library" || w.options[1] == "" {
		return false
	}
	probe, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(probe, w.python, "-c", `
import ctypes, pathlib, sys
script, library = map(pathlib.Path, sys.argv[1:])
if not script.is_file():
    raise RuntimeError("missing stage script")
sys.path.insert(0, str(script.resolve().parent))
import llama_stage_weights, stage_ipc
lib = ctypes.CDLL(str(library.resolve()))
for name in ("load", "unload", "open", "close", "forward"):
    getattr(lib, "mesh_stage_" + name)
`, w.script, w.options[1])
	if err := cmd.Run(); err != nil {
		log.Printf("llama.cpp capacity probe failed: %v", err)
		return false
	}
	return true
}

// Probe the installed script and endpoint ABI together. Old packages keep
// advertising middle-only placement through the existing profile.
func (w stageWorker) supportsNativeEndpoints(ctx context.Context) bool {
	if w.backend != "llama.cpp" || len(w.options) < 2 || w.options[0] != "--library" {
		return false
	}
	probe, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probe, w.python, w.script, "--probe-endpoints", w.options[1]).Output()
	return err == nil && strings.TrimSpace(string(out)) == "native_endpoints_v1"
}

func mlxAvailable(ctx context.Context, python, script string) bool {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" || python == "" || script == "" {
		return false
	}
	if info, err := os.Stat(script); err != nil || !info.Mode().IsRegular() {
		log.Printf("MLX worker script unavailable: %v", err)
		return false
	}
	probe, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	return exec.CommandContext(probe, python, "-c", "import mlx.core, mlx_lm").Run() == nil
}

func defaultMLXPython() string {
	path := filepath.Join(".venv", "bin", "python")
	if _, err := os.Stat(path); err == nil {
		return path
	}
	return "python3"
}
