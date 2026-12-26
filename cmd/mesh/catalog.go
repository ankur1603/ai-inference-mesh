package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/bundle"
	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/inference"
	"ai-inference-mesh/internal/localapi"
	"ai-inference-mesh/internal/peerstage"
	"ai-inference-mesh/internal/placement"
)

func runCluster(args []string) error {
	const usage = "usage: mesh cluster {create|join|join-portal|enrollment-portal|add-model|find-variants|inspect-hub-model|add-hub-model|remove-model|index-bundle|plan-placement|stage-budgets|sign-mobile-stage} [flags]"
	if len(args) == 0 {
		return errors.New(usage)
	}
	flags := flag.NewFlagSet("mesh cluster "+args[0], flag.ContinueOnError)
	dir := flags.String("dir", "", "cluster state directory")
	var execute func() error
	switch args[0] {
	case "wireguard-invite":
		return runWireGuardInvite(args[1:])
	case "plan-placement":
		snapshot := flags.String("snapshot", "", "JSON placement snapshot for the signed catalog")
		execute = func() error { return runFleetPlan(*dir, *snapshot, os.Stdout) }
	case "create":
		name := flags.String("name", "", "cluster name")
		seeds := flags.String("seeds", "", "comma-separated bootstrap multiaddresses with peer IDs")
		execute = func() error {
			desc, err := cluster.Create(*dir, *name, splitSeeds(*seeds))
			if err == nil {
				fmt.Println(desc.Body.ID)
			}
			return err
		}
	case "join":
		descriptor := flags.String("descriptor", "", "signed cluster.json to import")
		id := flags.String("cluster-id", "", "trusted cluster ID fingerprint")
		name := flags.String("node-name", "", "display name in this cluster (defaults to login name)")
		execute = func() error {
			if *descriptor == "" || *id == "" {
				return errors.New("-descriptor and a trusted -cluster-id are required")
			}
			_, err := cluster.JoinNamed(*dir, *descriptor, *id, *name)
			return err
		}
	case "join-portal":
		listen := flags.String("listen", "127.0.0.1:8086", "loopback port for joining a cluster")
		flags.String("llama-server", "", "deprecated compatibility option")
		wan := flags.Bool("wan", false, "use the invite's bootstrap peers as public relays")
		execute = func() error {
			return runJoinPortal(*dir, *listen, *wan)
		}
	case "enrollment-portal":
		execute = enrollmentFlags(flags, dir)
	case "sign-mobile-stage":
		model := flags.String("model-id", "", "assigned catalog model alias")
		device := flags.String("device", "", "approved iOS worker ID")
		manifest := flags.String("manifest", "", "mobile middle-stage manifest JSON")
		source := flags.String("source", "", "HTTPS URL of the assigned GGUF")
		sourceCA := flags.String("source-ca", "", "optional DER CA certificate for the assigned HTTPS source")
		execute = func() error {
			file, err := os.Open(*manifest)
			if err != nil {
				return err
			}
			defer file.Close()
			raw, err := io.ReadAll(io.LimitReader(file, (16<<10)+1))
			if err != nil {
				return err
			}
			var authority []byte
			if *sourceCA != "" {
				cert, err := os.Open(*sourceCA)
				if err != nil {
					return err
				}
				defer cert.Close()
				authority, err = io.ReadAll(io.LimitReader(cert, (4<<10)+1))
				if err != nil {
					return err
				}
				if len(authority) == 0 {
					return errors.New("empty mobile stage source CA certificate")
				}
			}
			assignment, err := cluster.IssueMobileStageAssignment(*dir, *model, *device, *source, raw, authority, time.Now())
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(assignment)
		}
	case "index-bundle":
		execute = func() error {
			if err := artifact.WriteIndex(*dir); err != nil {
				return err
			}
			fmt.Println(artifact.IndexFile)
			return nil
		}
	case "stage-budgets":
		alias := flags.String("model-id", "", "approved downloadable staged model")
		execute = func() error {
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			return printStageBudgets(ctx, *dir, *alias)
		}
	case "find-variants":
		query := flags.String("query", "", "model name or owner/repo for declared quantizations")
		execute = func() error {
			variants, err := artifact.PublishedVariants(context.Background(), *query)
			if err != nil {
				return err
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(variants)
		}
	case "inspect-hub-model":
		tokens := flags.Int("context-tokens", placement.ContextTokens, "requested context for the memory estimate")
		repo := flags.String("repo", "", "public Hugging Face repository as owner/name")
		revision := flags.String("revision", "main", "Hub revision to inspect")
		stages := flags.Int("stages", 3, "number of contiguous layer stages")
		execute = func() error {
			report, err := artifact.InspectHubContext(context.Background(), *repo, *revision, *stages, *tokens)
			if err != nil {
				return err
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(report)
		}
	case "add-hub-model":
		alias := flags.String("model-id", "", "catalog model alias")
		repo := flags.String("repo", "", "public Hugging Face repository as owner/name")
		revision := flags.String("revision", "main", "Hub revision to pin")
		stages := flags.Int("stages", 3, "number of contiguous layer stages")
		execute = func() error {
			if *alias == "" {
				return errors.New("provide -model-id and -repo")
			}
			cat, err := cluster.AddHubModel(context.Background(), *dir, *alias, *repo, *revision, *stages)
			if err == nil {
				fmt.Printf("catalog revision %d\n", cat.Body.Revision)
			}
			return err
		}
	case "remove-model":
		alias := flags.String("model-id", "", "catalog model alias to remove")
		execute = func() error {
			cat, err := cluster.RemoveModel(*dir, *alias)
			if err == nil {
				fmt.Printf("catalog revision %d\n", cat.Body.Revision)
			}
			return err
		}
	case "add-model":
		alias := flags.String("model-id", "", "catalog model alias")
		manifest := flags.String("bundle", "", "bundle-manifest.json for the staged model")
		source := flags.String("artifact-url", "", "published mesh-artifacts.json URL")
		execute = func() error {
			if *alias == "" || (*manifest == "") == (*source == "") {
				return errors.New("provide -model-id and exactly one of -bundle or -artifact-url")
			}
			var cat cluster.Catalog
			var err error
			if *source != "" {
				cat, err = cluster.AddRemoteModel(context.Background(), *dir, *alias, *source)
			} else {
				cat, err = cluster.AddModel(*dir, *alias, *manifest)
			}
			if err == nil {
				fmt.Printf("catalog revision %d\n", cat.Body.Revision)
			}
			return err
		}
	default:
		return errors.New(usage)
	}
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if (*dir == "" && args[0] != "inspect-hub-model" && args[0] != "find-variants") || flags.NArg() != 0 {
		return errors.New("provide -dir and use flags for all other arguments")
	}
	return execute()
}

func printStageBudgets(ctx context.Context, dir, alias string) error {
	if alias == "" {
		return errors.New("provide -model-id")
	}
	desc, err := cluster.ReadDescriptor(dir)
	if err != nil {
		return err
	}
	catalog, err := cluster.ReadCatalog(dir, desc)
	if err != nil {
		return err
	}
	p := provisioner{hybridText: true, qwenMoE: true, alias: alias, rank: -1, disk: math.MaxInt64, weights: math.MaxInt64, cache: dir}
	stages, err := p.downloadable(ctx, catalog)
	if err != nil {
		return err
	}
	type budget struct {
		Rank    int   `json:"rank"`
		Disk    int64 `json:"disk_bytes"`
		Weights int64 `json:"weight_bytes"`
	}
	budgets := make([]budget, 0, len(stages))
	for _, stage := range stages {
		var disk, weights int64
		if stage.hub != nil {
			disk, weights, _ = stage.hub.Sizes(stage.rank)
		} else {
			disk, weights = stage.index.Sizes(stage.rank)
		}
		budgets = append(budgets, budget{stage.rank, disk, weights})
	}
	return json.NewEncoder(os.Stdout).Encode(budgets)
}

func splitSeeds(value string) []string {
	var seeds []string
	for seed := range strings.SplitSeq(value, ",") {
		if seed = strings.TrimSpace(seed); seed != "" {
			seeds = append(seeds, seed)
		}
	}
	return seeds
}

func stageLookup(node *discovery.Node) peerstage.StageLookup {
	return func(ctx context.Context, model, bundle string, rank int) ([]string, error) {
		return node.FindCached(ctx, discovery.Stage{Model: model, Bundle: bundle, Rank: rank})
	}
}

func freshStageLookup(node *discovery.Node) peerstage.StageLookup {
	if node == nil {
		return nil
	}
	return func(ctx context.Context, model, bundle string, rank int) ([]string, error) {
		return node.Find(ctx, discovery.Stage{Model: model, Bundle: bundle, Rank: rank})
	}
}

type catalogAPI struct {
	store             *cluster.Store
	lookup            peerstage.StageLookup
	refresh           peerstage.StageLookup
	credentials       peerstage.Credentials
	checkpointRoot    string
	checkpointTTL     time.Duration
	checkpointScratch *artifact.StageScratch
}

func wakeStageLookup(node *discovery.Node, ready peerstage.StageLookup) peerstage.StageLookup {
	return func(ctx context.Context, model, bundle string, rank int) ([]string, error) {
		addresses, err := ready(ctx, model, bundle, rank)
		if err != nil || len(addresses) > 0 || node == nil {
			return addresses, err
		}
		wait, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
		stage := discovery.Stage{Model: model, Bundle: bundle, Rank: rank}
		if !node.WakeStage(wait, stage) {
			return nil, nil
		}
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for wait.Err() == nil {
			addresses, err = node.Find(wait, stage)
			if err != nil || len(addresses) > 0 {
				return addresses, err
			}
			select {
			case <-wait.Done():
			case <-tick.C:
			}
		}
		return nil, inference.ErrWarming
	}
}

func (api catalogAPI) Models() []string {
	cat, _ := api.store.Current()
	aliases := make([]string, 0, len(cat.Body.Models))
	for _, model := range cat.Body.Models {
		if model.Capability == "" {
			aliases = append(aliases, model.Alias)
		}
	}
	return aliases
}

func (api catalogAPI) Resolve(alias string) (localapi.Generator, error) {
	cat, ok := api.store.Current()
	if !ok {
		return nil, inference.ErrUnavailable
	}
	for _, model := range cat.Body.Models {
		if model.Alias == alias && model.Capability == "" {
			manifest := bundle.Manifest{Digest: model.Bundle, Stages: model.Stages}
			router := peerstage.NewCatalogRouter(alias, manifest, api.lookup, api.refresh, api.credentials, api.checkpointRoot, api.checkpointTTL)
			return router.WithCheckpointScratch(api.checkpointScratch), nil
		}
	}
	return nil, localapi.ErrModelNotFound
}
