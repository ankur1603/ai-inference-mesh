package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"ai-inference-mesh/internal/catalogui"
	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/localapi"
	"ai-inference-mesh/internal/localworker"
	"ai-inference-mesh/internal/peerstage"
	"ai-inference-mesh/internal/placement"
)

var version = "development"

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	if len(os.Args) == 2 && (os.Args[1] == "version" || os.Args[1] == "--version") {
		fmt.Println(version)
		return nil
	}
	if len(os.Args) > 1 && os.Args[1] == "runtimes" {
		return runRuntimes(os.Args[2:])
	}
	if len(os.Args) > 1 && os.Args[1] == "relay" {
		return runRelay(os.Args[2:])
	}
	if len(os.Args) > 1 && os.Args[1] == "portal" {
		return runDevicePortal(os.Args[2:])
	}
	if len(os.Args) > 1 && os.Args[1] == "startup" {
		return runStartup(os.Args[2:])
	}
	if len(os.Args) > 1 && os.Args[1] == "cluster" {
		return runCluster(os.Args[2:])
	}
	if len(os.Args) > 1 && os.Args[1] == "worker" {
		return runStageWorker(os.Args[2:])
	}
	stageRoot := flag.String("stage-root", "", "local model-partitioner Safetensors bundle directory")
	artifactCache := flag.String("artifact-cache", "", "download a signed catalog stage into this cache")
	workerDisk := flag.Int64("worker-disk-mib", 0, "maximum downloaded artifact cache size in MiB")
	adaptive := flag.Bool("adaptive-downloads", false, "allow Hub range gaps and whole-shard fallback")
	download := flag.Int64("download-mib", 0, "per-install artifact payload limit in MiB (default disk budget)")
	workerWeights := flag.Int64("worker-weights-mib", 0, "maximum stage weight file size in MiB for placement")
	checkpointTTL := flag.Duration("checkpoint-ttl", 5*time.Minute, "idle expiry for requestor KV checkpoints")
	stageIndex := flag.Int("stage-index", -1, "layer stage to serve as an independent QUIC peer")
	peerListen := flag.String("peer-listen", "", "QUIC bind address for this stage")
	peers := flag.String("peers", "", "ordered comma-separated stage slots (use | between replicas)")
	peerCA := flag.String("peer-ca", "", "trusted PEM CA for peer connections")
	peerCert := flag.String("peer-cert", "", "PEM certificate for this daemon")
	peerKey := flag.String("peer-key", "", "PEM private key for this daemon")
	clusterID := flag.String("cluster-id", "", "Kademlia discovery namespace")
	clusterState := flag.String("cluster-state", "", "directory with a trusted cluster descriptor")
	catalogAdmin := flag.Bool("catalog-admin", false, "enable the local catalog editor using the cluster signing key")
	catalogSource := flag.String("catalog-source", "", "signed catalog.json to publish to the cluster")
	discoveryKey := flag.String("discovery-key", "", "persistent libp2p identity file (created if missing)")
	discoveryListen := flag.String("discovery-listen", "/ip4/127.0.0.1/tcp/0", "libp2p listen multiaddress")
	wanRelays := flag.String("wan-relays", "", "comma-separated public libp2p relay multiaddresses")
	memberStreams := flag.Bool("member-streams", false, "use enrolled peer identities and LAN discovery")
	discoverySeeds := flag.String("discovery-seeds", "", "comma-separated seed multiaddresses with peer IDs")
	discoveryBundle := flag.String("discovery-bundle", "", "bundle-manifest.json to discover as a requester")
	peerAdvertise := flag.String("peer-advertise", "", "reachable QUIC address to advertise instead of the bind address")
	stagePort := flag.Int("stage-port", 32323, "first loopback port used by the local MLX ring")
	modelID := flag.String("model-id", "", "identifier exposed through the local API")
	address := flag.String("listen", "127.0.0.1:8080", "loopback HTTP listen address")
	hostMetrics := flag.Bool("host-metrics", false, "sample whole-Mac CPU and GPU utilization on this daemon")
	metricsListen := flag.String("metrics-listen", "", "optional loopback listener for local Prometheus metrics")
	metricsHost := flag.String("metrics-host", "", "optional additional hostname accepted by the loopback metrics listener")
	workerHost := flag.String("worker-host", "", "shared host label for stage workers on the same physical machine")
	python := flag.String("python", "", "override the installed runtime Python")
	backend := flag.String("runtime", "auto", "stage runtime: auto, mlx, llama.cpp, or vllm (experimental)")
	script := flag.String("worker", "", "override the selected stage worker script")
	llamaStage := flag.String("llama-stage-library", "", "native llama.cpp stage library (Qwen3 middle ranks)")
	llamaStageScript := flag.String("llama-stage-worker", "worker/llama_stage_worker.py", "llama.cpp stage worker script")
	llamaStageThreads := flag.Int("llama-stage-threads", 4, "CPU threads for a native llama.cpp stage")
	var portal portalOptions
	portal.flags(flag.CommandLine)
	flag.Parse()

	if *backend == "vllm" {
		if runtime.GOOS != "linux" || *peerListen == "" || *stageRoot == "" || *stageIndex <= 0 ||
			*python == "" || *llamaStage != "" || *artifactCache != "" || *clusterState != "" || *clusterID != "" {
			return errors.New("experimental vLLM requires Linux, -python, a local -stage-root, a middle -stage-index, and a static -peer-listen")
		}
		if *script == "" {
			*script = "worker/vllm_stage_worker.py"
		}
	} else if *peerListen != "" || *stageRoot != "" || *artifactCache != "" {
		runtimes, err := readRuntimes()
		if err != nil {
			return err
		}
		rt, err := runtimes.selectBackend(*backend)
		if *llamaStage != "" {
			if *backend != "auto" && *backend != "llama.cpp" {
				return errors.New("-llama-stage-library requires the llama.cpp stage runtime")
			}
			rt = runtimes.Llama
			rt.Backend = "llama.cpp"
		} else if err != nil {
			return err
		}
		if rt.Backend == "llama.cpp" && *llamaStage == "" && *peerListen != "" {
			*llamaStage = rt.Library
			if *llamaStage == "" {
				return errors.New("llama.cpp stage library unavailable. Run scripts/install.py or set -llama-stage-library")
			}
		}
		if *python == "" {
			*python = rt.Python
			if *python == "" {
				*python = "python3"
			}
		}
		if *script == "" {
			*script = "worker/mlx_worker.py"
			if rt.Backend == "mlx" && rt.Script != "" {
				*script = rt.Script
			}
		}
		if *llamaStage != "" && rt.Script != "" && rt.Backend == "llama.cpp" {
			flag.Visit(func(f *flag.Flag) {
				if f.Name == "llama-stage-worker" {
					rt.Script = *llamaStageScript
				}
			})
			*llamaStageScript = rt.Script
		}
		if *stageRoot != "" && *peerListen == "" && rt.Backend != "mlx" {
			return errors.New("local stage rings require MLX. Use an independent llama.cpp middle stage with -peer-listen")
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	catalogRequester := *clusterState != "" && *peerListen == ""
	if (portal.joinState != "" || portal.enrollmentURL != "") && !catalogRequester {
		return errors.New("-join-state and -enroll-url require a cluster requester")
	}
	if (portal.author != "" || portal.caKey != "") && portal.enrollmentURL == "" {
		return errors.New("-enrollment-author and -peer-ca-key require -enroll-url")
	}
	if *wanRelays != "" && !catalogRequester {
		return errors.New("-wan-relays requires a catalog requester")
	}
	if *memberStreams && (*clusterState == "" || *peerAdvertise != "") {
		return errors.New("-member-streams requires -cluster-state and uses a discovery identity instead of -peer-advertise")
	}
	provision := *artifactCache != ""
	if *llamaStage != "" && (*peerListen == "" || (*stageIndex < 1 && (!provision || *stageIndex != -1)) || *llamaStageThreads < 1 || *llamaStageThreads > 256) {
		return errors.New("-llama-stage-library requires -peer-listen, a middle -stage-index or automatic provisioning, and 1..256 threads")
	}
	if provision {
		if *clusterState == "" || *peerListen == "" || *stageRoot != "" ||
			*stageIndex < -1 || (*stageIndex >= 0 && *modelID == "") {
			return errors.New("-artifact-cache requires -cluster-state and -peer-listen, with -model-id if specifying -stage-index")
		}
		if *download < 0 || *download > 1<<30 || *workerDisk < 1 || *workerWeights < 1 || *workerDisk > 1<<30 || *workerWeights > 1<<30 {
			return errors.New("set positive -worker-disk-mib and -worker-weights-mib for artifact provisioning")
		}
	} else if *adaptive || *download != 0 || *workerDisk != 0 || *workerWeights != 0 {
		return errors.New("worker artifact budgets require -artifact-cache")
	}
	if catalogRequester && *modelID != "" {
		return errors.New("a catalog requester selects models per request; omit -model-id")
	}
	if !catalogRequester && !provision && *modelID == "" {
		return errors.New("-model-id is required")
	}
	if *catalogAdmin && (!catalogRequester || *catalogSource != "") {
		return errors.New("-catalog-admin requires a catalog requester and uses its own catalog source")
	}
	if *catalogSource != "" && *clusterState == "" {
		return errors.New("-catalog-source requires -cluster-state")
	}
	if *clusterState != "" {
		if *clusterID != "" || *discoveryBundle != "" || *peers != "" {
			return errors.New("-cluster-state cannot be combined with -cluster-id, -discovery-bundle, or -peers")
		}
	} else {
		if *discoveryBundle != "" && *clusterID == "" {
			return errors.New("-discovery-bundle requires -cluster-id")
		}
		if *clusterID != "" && (*peers != "" || (*peerListen == "") == (*discoveryBundle == "")) {
			return errors.New("-cluster-id requires either -peer-listen or -discovery-bundle")
		}
	}
	ctx, observability, metricsURL, closeObservability, err := openObservability(ctx, *metricsListen, *metricsHost, *hostMetrics, nil)
	if err != nil {
		return err
	}
	defer closeObservability()
	var credentials peerstage.Credentials
	if *peers != "" || *peerListen != "" || *discoveryBundle != "" || catalogRequester {
		var err error
		credentials, err = peerstage.LoadCredentials(*peerCA, *peerCert, *peerKey)
		if err != nil {
			return err
		}
		defer credentials.Close()
	}
	var store *cluster.Store
	var catalogPage http.Handler
	seeds := splitSeeds(*discoverySeeds)
	config := discovery.Config{Cluster: *clusterID, Listen: *discoveryListen, Identity: *discoveryKey, Seeds: seeds, DiscoverLAN: *memberStreams}
	if *clusterState != "" {
		var err error
		store, err = cluster.OpenStore(*clusterState)
		if err != nil {
			return fmt.Errorf("open cluster state: %w", err)
		}
		if *catalogAdmin {
			*catalogSource = filepath.Join(*clusterState, cluster.CatalogFile)
		}
	}
	config.RelaySeeds = splitSeeds(*wanRelays)
	node, credentials, closeNode, err := openClusterNode(ctx, config, store, *clusterState, *catalogSource,
		catalogRequester || provision || *catalogSource != "", *memberStreams, credentials)
	if err != nil {
		return err
	}
	defer closeNode()
	if *catalogAdmin {
		offers := node.CapacityOffers
		if os.Getenv("MESH_LOCAL_STAGE_PLANNING") == "1" {
			offers = func(ctx context.Context) []placement.Offer {
				live := node.CapacityOffers(ctx)
				host, err := placement.OpenHost()
				if err != nil {
					return live
				}
				local, err := host.Offer(ctx, store.Descriptor.Body.ID, filepath.Dir(*clusterState), 1<<40, 1<<40)
				if err == nil && local.Valid() {
					local.Local = true
					live = append(live, local)
				}
				return live
			}
		}
		catalogPage, err = catalogui.New(*clusterState, store, offers)
		if err != nil {
			return fmt.Errorf("open catalog editor: %w", err)
		}
		admin, err := loadPortalAdmin(*clusterState)
		if err != nil {
			return err
		}
		catalogPage = admin.protect(catalogPage)
	}

	if len(*workerHost) > 80 {
		return errors.New("-worker-host must be at most 80 bytes")
	}
	identity := peerstage.PeerIdentity{Name: cluster.LoginName(), Host: strings.TrimSpace(*workerHost)}
	if store != nil {
		profile, err := cluster.ReadProfile(*clusterState)
		if err != nil {
			return fmt.Errorf("read node profile: %w", err)
		}
		identity.Name = profile.Name
	}
	if node != nil {
		identity.ID = node.ID()
	}
	role := "requester"
	if *peerListen != "" {
		if *memberStreams {
			*peerListen = "stage-p2p:" + node.ID()
		}
		role = "worker"
	}
	observability.Identify(identity.Name, identity.ID, role)
	if *peers != "" || *discoveryBundle != "" || catalogRequester {
		if *stageRoot != "" || *peerListen != "" || *stageIndex != -1 {
			return errors.New("a peer requester has no local worker")
		}
		if *checkpointTTL <= 0 {
			return errors.New("-checkpoint-ttl must be positive")
		}
		checkpoints, err := os.MkdirTemp("", "mlx-quic-checkpoints-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(checkpoints)
		if catalogRequester {
			requester := requesterPages(store, node, credentials, identity, catalogPage, checkpoints, *checkpointTTL, metricsURL, nil)
			return portal.serve(ctx, *address, *clusterState, *peerCA, seeds, store.Descriptor, node, requester)
		}
		var router *peerstage.Router
		if *discoveryBundle != "" {
			router, err = peerstage.NewDiscoveredRouter(*modelID, *discoveryBundle, stageLookup(node), freshStageLookup(node), credentials, checkpoints, *checkpointTTL)
		} else {
			router, err = peerstage.NewRouter(*modelID, strings.Split(*peers, ","), credentials, checkpoints, *checkpointTTL)
		}
		if err != nil {
			return err
		}
		api := localapi.New(*modelID, router)
		if *peers == "" {
			return serveHTTP(ctx, *address, *modelID, api, nil)
		}
		pages := http.NewServeMux()
		pages.Handle("/v1/", api)
		pages.Handle("/catalog/", catalogui.Pages(nil, catalogui.NewStaticStatus(*modelID, identity, router.StaticAvailability), catalogui.AccessConfig{}))
		pages.Handle("GET /{$}", http.RedirectHandler("/catalog/status", http.StatusSeeOther))
		return serveHTTP(ctx, *address, *modelID, pages, nil)
	}
	if *peerListen != "" {
		worker := stageWorker{python: *python, script: *script, listen: *peerListen,
			advertise: *peerAdvertise, creds: credentials, identity: identity, node: node}
		if *llamaStage != "" {
			worker.script = *llamaStageScript
			worker.backend = "llama.cpp"
			worker.options = []string{"--library", *llamaStage, "--threads", strconv.Itoa(*llamaStageThreads)}
			worker.identity.Worker = &peerstage.WorkerProfile{
				OS: runtime.GOOS, Arch: runtime.GOARCH, Runtime: "llama.cpp",
				DiskBudget: *workerDisk << 20, WeightBudget: *workerWeights << 20,
			}
		}
		if *backend == "vllm" {
			worker.backend = "vllm"
			worker.identity.Worker = &peerstage.WorkerProfile{OS: runtime.GOOS, Arch: runtime.GOARCH, Runtime: "vllm"}
		}
		if provision {
			err := worker.run(ctx, provisioner{store: store, node: node, cache: *artifactCache,
				download: *download << 20, adaptive: *adaptive, disk: *workerDisk << 20, weights: *workerWeights << 20, alias: *modelID, rank: *stageIndex, middleOnly: *llamaStage != ""})
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if *stageIndex < 0 || *stageRoot == "" {
			return errors.New("-peer-listen requires -stage-root and a non-negative -stage-index")
		}
		err := worker.serve(ctx, provisionedStage{
			root: *stageRoot, stage: discovery.Stage{Model: *modelID, Rank: *stageIndex},
		}, nil)
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	if *stageRoot == "" {
		return errors.New("choose one of -stage-root, -peers, or -discovery-bundle")
	}
	if *stageIndex != -1 {
		return errors.New("-stage-index requires -peer-listen")
	}
	args, err := workerArgs(*python, *script, *stageRoot, *stagePort)
	if err != nil {
		return err
	}

	dir, err := os.MkdirTemp("/tmp", "mlx-mesh-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "worker.sock")

	if *checkpointTTL <= 0 {
		return errors.New("-checkpoint-ttl must be positive")
	}
	checkpointRoot := filepath.Join(dir, "checkpoints")
	if err := os.Mkdir(checkpointRoot, 0700); err != nil {
		return err
	}
	args = append(args, "--checkpoint-root", checkpointRoot)
	workers := localworker.NewProcess(*python, args, socket)
	defer workers.Close()
	if err := workers.Ensure(ctx); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	generator := localworker.New(socket, workers, checkpointRoot, *checkpointTTL)
	return serveHTTP(ctx, *address, *modelID, localapi.New(*modelID, generator), nil)
}

func serveHTTP(ctx context.Context, address, label string, handler http.Handler, workerDone <-chan struct{}) error {
	return serveAt(ctx, address, label, "/v1", handler, workerDone)
}

func listenLoopback(address string, automatic bool) (net.Listener, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return nil, errors.New("-listen must use a loopback IP, such as 127.0.0.1:8080")
	}
	listener, err := net.Listen("tcp", address)
	if automatic && errors.Is(err, portalAddressInUse) {
		log.Printf("portal address %s busy, requesting a free loopback port", address)
		return net.Listen("tcp", net.JoinHostPort(host, "0"))
	}
	return listener, err
}

func serveAt(ctx context.Context, address, label, path string, handler http.Handler, workerDone <-chan struct{}) error {
	listener, err := listenLoopback(address, false)
	if err != nil {
		return err
	}
	defer listener.Close()
	return serveBoundHTTP(ctx, listener, label, path, handler, workerDone)
}

func serveBoundHTTP(ctx context.Context, listener net.Listener, label, path string, handler http.Handler, workerDone <-chan struct{}) error {
	server := &http.Server{
		Handler:           handler,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		IdleTimeout:       time.Minute,
	}
	defer server.Close()
	httpDone := make(chan error, 1)
	go func() { httpDone <- server.Serve(listener) }()
	log.Printf("serving %s at http://%s%s", label, listener.Addr(), path)

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return server.Shutdown(shutdownCtx)
	case <-workerDone:
		return errors.New("MLX worker stopped")
	case err := <-httpDone:
		return err
	}
}

func workerArgs(python, script, stageRoot string, stagePort int) ([]string, error) {

	manifest, err := os.ReadFile(filepath.Join(stageRoot, "bundle-manifest.json"))
	if err != nil {
		return nil, fmt.Errorf("read stage bundle manifest: %w", err)
	}
	var bundle struct {
		Format     string `json:"format"`
		StageCount int    `json:"stage_count"`
	}
	if err := json.Unmarshal(manifest, &bundle); err != nil {
		return nil, fmt.Errorf("decode stage bundle manifest: %w", err)
	}
	if bundle.Format != "" && bundle.Format != "safetensors" {
		return nil, errors.New("-stage-root requires a Safetensors bundle")
	}
	if bundle.StageCount < 2 || stagePort < 1 || stagePort > 65535 || bundle.StageCount > 65536-stagePort {
		return nil, errors.New("staged mode requires at least two stages and a valid consecutive port range")
	}

	// Run the same launcher as mlx.launch, using the selected worker environment.
	return []string{
		"-c", "from mlx._distributed_utils.launch import main; main()",
		"--backend", "ring", "--hosts", "127.0.0.1", "-n", strconv.Itoa(bundle.StageCount),
		"-p", strconv.Itoa(stagePort),
		python, script, "--stage-root", stageRoot,
	}, nil
}
