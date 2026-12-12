package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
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
	modelID := flag.String("model-id", "", "identifier exposed through the local API")
	address := flag.String("listen", "127.0.0.1:8080", "loopback HTTP listen address")
	python := flag.String("python", "python3", "Python executable with MLX-LM installed")
	script := flag.String("worker", "worker/mlx_worker.py", "MLX worker script path")
	flag.Parse()

	if *model == "" || *modelID == "" {
		return errors.New("both -model and -model-id are required")
	}
	if info, err := os.Stat(filepath.Join(*model, "config.json")); err != nil || info.IsDir() {
		return fmt.Errorf("-model %q must be a local MLX checkpoint directory containing config.json", *model)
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
	workerCtx, stopWorker := context.WithCancel(context.Background())
	defer stopWorker()

	command := exec.CommandContext(workerCtx, *python, *script, "--model", *model, "--socket", socket)
	command.Stdout, command.Stderr = os.Stderr, os.Stderr
	if err := command.Start(); err != nil {
		return fmt.Errorf("start MLX worker: %w", err)
	}
	workerDone := make(chan struct{})
	var workerError error
	go func() {
		workerError = command.Wait()
		close(workerDone)
	}()
	defer func() {
		stopWorker()
		<-workerDone
	}()

	readyCtx, cancelReady := context.WithTimeout(ctx, 2*time.Minute)
	defer cancelReady()
	if err := waitForSocket(readyCtx, socket, workerDone); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		select {
		case <-workerDone:
			return fmt.Errorf("MLX worker stopped during startup: %v", workerError)
		default:
			return fmt.Errorf("wait for MLX worker: %w", err)
		}
	}

	server := &http.Server{
		Handler:           localapi.New(*modelID, localworker.New(socket)),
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
		return fmt.Errorf("MLX worker stopped: %v", workerError)
	case err := <-httpDone:
		return err
	}
}

func waitForSocket(ctx context.Context, socket string, workerDone <-chan struct{}) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-workerDone:
			return errors.New("worker stopped")
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if info, err := os.Stat(socket); err == nil && info.Mode()&os.ModeSocket != 0 {
				return nil
			}
		}
	}
}
