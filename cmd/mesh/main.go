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
	"strconv"
	"strings"
	"syscall"
	"time"

	"mlx-inference-mesh/internal/discovery"
	"mlx-inference-mesh/internal/localapi"
	"mlx-inference-mesh/internal/localworker"
	"mlx-inference-mesh/internal/peerstage"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	model := flag.String("model", "", "local MLX model directory")
	stageRoot := flag.String("stage-root", "", "local model-partitioner Safetensors bundle directory")
	checkpointTTL := flag.Duration("checkpoint-ttl", 5*time.Minute, "idle expiry for requestor KV checkpoints")
	stageIndex := flag.Int("stage-index", -1, "layer stage to serve as an independent QUIC peer")
	peerListen := flag.String("peer-listen", "", "QUIC bind address for this stage")
	peers := flag.String("peers", "", "ordered comma-separated stage slots (use | between replicas)")
	peerCA := flag.String("peer-ca", "", "trusted PEM CA for peer connections")
	peerCert := flag.String("peer-cert", "", "PEM certificate for this daemon")
	peerKey := flag.String("peer-key", "", "PEM private key for this daemon")
	clusterID := flag.String("cluster-id", "", "Kademlia discovery namespace")
	discoveryKey := flag.String("discovery-key", "", "persistent libp2p identity file (created if missing)")
	discoveryListen := flag.String("discovery-listen", "/ip4/127.0.0.1/tcp/0", "libp2p listen multiaddress")
	discoverySeeds := flag.String("discovery-seeds", "", "comma-separated seed multiaddresses with peer IDs")
	discoveryBundle := flag.String("discovery-bundle", "", "bundle-manifest.json to discover as a requester")
	peerAdvertise := flag.String("peer-advertise", "", "reachable QUIC address to advertise instead of the bind address")
	stagePort := flag.Int("stage-port", 32323, "first loopback port used by the local MLX ring")
	modelID := flag.String("model-id", "", "identifier exposed through the local API")
	address := flag.String("listen", "127.0.0.1:8080", "loopback HTTP listen address")
	python := flag.String("python", "python3", "Python executable with MLX-LM installed")
	script := flag.String("worker", "worker/mlx_worker.py", "MLX worker script path")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *modelID == "" {
		return errors.New("-model-id is required")
	}
	if *discoveryBundle != "" && *clusterID == "" {
		return errors.New("-discovery-bundle requires -cluster-id")
	}
	if *clusterID != "" && (*peers != "" || (*peerListen == "") == (*discoveryBundle == "")) {
		return errors.New("-cluster-id requires either -peer-listen or -discovery-bundle")
	}
	var credentials peerstage.Credentials
	if *peers != "" || *peerListen != "" || *discoveryBundle != "" {
		var err error
		credentials, err = peerstage.LoadCredentials(*peerCA, *peerCert, *peerKey)
		if err != nil {
			return err
		}
	}
	var node *discovery.Node
	if *clusterID != "" {
		var seeds []string
		if *discoverySeeds != "" {
			seeds = strings.Split(*discoverySeeds, ",")
			for i := range seeds {
				seeds[i] = strings.TrimSpace(seeds[i])
			}
		}
		var err error
		node, err = discovery.Open(ctx, discovery.Config{
			Cluster: *clusterID, Listen: *discoveryListen, Identity: *discoveryKey, Seeds: seeds,
		})
		if err != nil {
			return err
		}
		defer node.Close()
	}
	if *peers != "" || *discoveryBundle != "" {
		if *model != "" || *stageRoot != "" || *peerListen != "" || *stageIndex != -1 {
			return errors.New("a peer requester has no local worker")
		}
		if *checkpointTTL <= 0 {
			return errors.New("-checkpoint-ttl must be positive")
		}
		checkpoints, err := os.MkdirTemp("/tmp", "mlx-quic-checkpoints-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(checkpoints)
		var router *peerstage.Router
		if *discoveryBundle != "" {
			lookup := func(ctx context.Context, model, bundle string, rank int) ([]string, error) {
				return node.Find(ctx, discovery.Stage{Model: model, Bundle: bundle, Rank: rank})
			}
			router, err = peerstage.NewDiscoveredRouter(*modelID, *discoveryBundle, lookup, credentials, checkpoints, *checkpointTTL)
		} else {
			router, err = peerstage.NewRouter(*modelID, strings.Split(*peers, ","), credentials, checkpoints, *checkpointTTL)
		}
		if err != nil {
			return err
		}
		return serveHTTP(ctx, *address, *modelID, router, nil)
	}
	if (*model == "") == (*stageRoot == "") {
		return errors.New("choose one of -model, -stage-root, -peers, or -discovery-bundle")
	}
	var args []string
	if *peerListen != "" {
		if *stageIndex < 0 || *stageRoot == "" {
			return errors.New("-peer-listen requires -stage-root and a non-negative -stage-index")
		}
		args = []string{*script, "--stage-root", *stageRoot, "--stage-index", strconv.Itoa(*stageIndex)}
	} else {
		if *stageIndex != -1 {
			return errors.New("-stage-index requires -peer-listen")
		}
		var err error
		args, err = workerArgs(*python, *script, *model, *stageRoot, *stagePort)
		if err != nil {
			return err
		}
	}

	dir, err := os.MkdirTemp("/tmp", "mlx-mesh-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "worker.sock")

	checkpointRoot := ""
	if *stageRoot != "" && *peerListen == "" {
		if *checkpointTTL <= 0 {
			return errors.New("-checkpoint-ttl must be positive")
		}
		checkpointRoot = filepath.Join(dir, "checkpoints")
		if err := os.Mkdir(checkpointRoot, 0700); err != nil {
			return err
		}
		args = append(args, "--checkpoint-root", checkpointRoot)
	}
	workers := localworker.NewProcess(*python, args, socket)
	defer workers.Close()
	if err := workers.Ensure(ctx); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	if *peerListen != "" {
		stageCtx, stopStage := context.WithCancel(ctx)
		defer stopStage()
		serverDone := make(chan error, 1)
		var ready func(peerstage.Registration) error
		if node != nil {
			ready = func(reg peerstage.Registration) error {
				address := reg.Address
				if *peerAdvertise != "" {
					address = *peerAdvertise
				}
				return node.Publish(discovery.Stage{Model: reg.Model, Bundle: reg.Bundle, Rank: reg.Rank}, address)
			}
		}
		go func() { serverDone <- peerstage.Serve(stageCtx, *peerListen, socket, *modelID, credentials, ready) }()
		select {
		case err := <-serverDone:
			return err
		case <-workers.Done():
			stopStage()
			<-serverDone
			return errors.New("MLX stage worker stopped")
		}
	}
	var workerDone <-chan struct{}
	if *stageRoot == "" {
		workerDone = workers.Done()
	}
	return serveHTTP(ctx, *address, *modelID, localworker.New(socket, workers, checkpointRoot, *checkpointTTL), workerDone)
}

func serveHTTP(ctx context.Context, address, modelID string, generator localapi.Generator, workerDone <-chan struct{}) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return errors.New("-listen must use a loopback IP, such as 127.0.0.1:8080")
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	defer listener.Close()

	server := &http.Server{
		Handler:           localapi.New(modelID, generator),
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		IdleTimeout:       time.Minute,
	}
	defer server.Close()
	httpDone := make(chan error, 1)
	go func() { httpDone <- server.Serve(listener) }()
	log.Printf("serving %s at http://%s/v1", modelID, listener.Addr())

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

func workerArgs(python, script, model, stageRoot string, stagePort int) ([]string, error) {
	if model != "" {
		if info, err := os.Stat(filepath.Join(model, "config.json")); err != nil || info.IsDir() {
			return nil, fmt.Errorf("-model %q must be a local MLX checkpoint directory containing config.json", model)
		}
		return []string{script, "--model", model}, nil
	}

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
