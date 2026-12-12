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
	"syscall"
	"time"

	"mlx-inference-mesh/internal/localapi"
	"mlx-inference-mesh/internal/localworker"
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
	stagePort := flag.Int("stage-port", 32323, "first loopback port used by the local MLX ring")
	modelID := flag.String("model-id", "", "identifier exposed through the local API")
	address := flag.String("listen", "127.0.0.1:8080", "loopback HTTP listen address")
	python := flag.String("python", "python3", "Python executable with MLX-LM installed")
	script := flag.String("worker", "worker/mlx_worker.py", "MLX worker script path")
	flag.Parse()

	if (*model == "") == (*stageRoot == "") || *modelID == "" {
		return errors.New("choose exactly one of -model or -stage-root, and supply -model-id")
	}
	args, err := workerArgs(*python, *script, *model, *stageRoot, *stagePort)
	if err != nil {
		return err
	}
	host, _, err := net.SplitHostPort(*address)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return errors.New("-listen must use a loopback IP, such as 127.0.0.1:8080")
	}

	listener, err := net.Listen("tcp", *address)
	if err != nil {
		return err
	}
	defer listener.Close()

	dir, err := os.MkdirTemp("/tmp", "mlx-mesh-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "worker.sock")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	checkpointRoot := ""
	if *stageRoot != "" {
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
	var workerDone <-chan struct{}
	if *stageRoot == "" {
		workerDone = workers.Done()
	}

	server := &http.Server{
		Handler:           localapi.New(*modelID, localworker.New(socket, workers, checkpointRoot, *checkpointTTL)),
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		IdleTimeout:       time.Minute,
	}
	defer server.Close()
	httpDone := make(chan error, 1)
	go func() { httpDone <- server.Serve(listener) }()
	log.Printf("serving %s at http://%s/v1", *modelID, listener.Addr())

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
