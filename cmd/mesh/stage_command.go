package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"os/signal"
	"runtime"
	"syscall"

	"ai-inference-mesh/internal/discovery"
)

type workerConnection func(context.Context, workerNode, func() map[string]string) (func(), error)

func runStageWorker(args []string) error {
	if len(args) == 0 || args[0] != "auto" {
		return errors.New("usage: mesh worker auto [flags]. This build serves staged Safetensors models")
	}
	flags := flag.NewFlagSet("mesh worker auto", flag.ContinueOnError)
	state := flags.String("cluster-state", "", "directory with a trusted cluster descriptor")
	cache := flags.String("cache", "", "stage artifact cache")
	disk := flags.Int64("disk-mib", 32<<10, "disk budget in MiB")
	adaptive := flags.Bool("adaptive-downloads", false, "allow Hub range gaps and whole-shard fallback")
	download := flags.Int64("download-mib", 0, "per-install artifact payload limit in MiB (default disk budget)")
	weights := flags.Int64("weights-mib", 0, "model weight budget in MiB")
	installerRoot := runtimeSourceFlag(flags)
	backend := flags.String("runtime", "auto", "stage runtime: auto, mlx, or llama.cpp")
	threads := flags.Int("threads", max(1, runtime.NumCPU()/4), "CPU threads for native stage inference")
	listen := flags.String("peer-listen", "127.0.0.1:0", "stage QUIC listener")
	advertise := flags.String("peer-advertise", "", "reachable stage address")
	dht := flags.String("discovery-listen", "/ip4/127.0.0.1/tcp/0", "discovery listener")
	seeds := flags.String("discovery-seeds", "", "discovery seed multiaddresses")
	relays := flags.String("wan-relays", "", "public relay multiaddresses")
	member := flags.Bool("member-streams", false, "use enrolled peer identities")
	host := flags.String("worker-host", "", "physical host label")
	metrics := flags.String("metrics-listen", "", "Prometheus listener")
	source := flags.String("catalog-source", "", "signed catalog to republish")
	ca := flags.String("peer-ca", "", "trusted CA")
	cert := flags.String("peer-cert", "", "peer certificate")
	key := flags.String("peer-key", "", "peer key")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if *download < 0 || *download > 1<<30 || flags.NArg() != 0 || *state == "" || *cache == "" || *disk < 1 || *disk > 1<<20 ||
		*weights < 0 || *weights > 1<<20 || *threads < 1 || *threads > 256 || len(*host) > 80 {
		return errors.New("provide -cluster-state, -cache and valid worker budgets")
	}
	if (*member || *relays != "") && *advertise != "" {
		return errors.New("-peer-advertise is unavailable with membership transport")
	}
	installed, err := readRuntimes()
	if err != nil {
		return err
	}
	stageRuntime, err := installed.withInstaller(*backend, *installerRoot)
	if err != nil {
		return err
	}
	config := workerNodeConfig{state: *state, source: *source, host: *host, metrics: *metrics,
		ca: *ca, cert: *cert, key: *key, memberStreams: *member, discovery: discovery.Config{
			Listen: *dht, Seeds: splitSeeds(*seeds), RelaySeeds: splitSeeds(*relays), DiscoverLAN: *member && *relays == "",
		}}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return config.runAutomatic(ctx, workerRuntimeConfig{listen: *listen, advertise: *advertise,
		download: *download << 20, adaptive: *adaptive, stageCache: *cache, stageRuntime: stageRuntime, disk: *disk << 20, weights: *weights << 20, threads: *threads}, nil)
}
