package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/placement"
	"ai-inference-mesh/internal/telemetry"
)

type provisioner struct {
	hybridText  bool
	store       *cluster.Store
	node        *discovery.Node
	cache       string
	disk        int64
	download    int64
	adaptive    bool
	weights     int64
	alias       string
	rank        int
	middleOnly  bool
	hubRevision uint64
	hubPlans    map[string]artifact.HubPlan
	retry       map[discovery.Stage]time.Time
	cachePolicy artifact.CachePolicy
	cacheHealth func(error)
	once        bool
	exclude     func(discovery.Stage) bool
	demand      func(discovery.Stage) bool
	accept      func(assignment) bool
}

var errNoAssignment = errors.New("no eligible stage assignment")

type assignment struct {
	model        cluster.Model
	index        artifact.Index
	hub          *artifact.HubPlan
	rank         int
	peers        int
	claimed      bool
	sleeping     bool
	cachePresent bool
}

func (a assignment) stage() discovery.Stage {
	return discovery.Stage{Model: a.model.Alias, Bundle: a.model.Bundle, Rank: a.rank}
}

type provisionedStage struct {
	hybrid              *artifact.HybridLayout
	contextLimit        int
	root                string
	stage               discovery.Stage
	claim               *discovery.StageClaim
	model               cluster.Model
	selectedWeightBytes int64
}

func (p provisioner) wait(ctx context.Context) (provisionedStage, error) {
	var previous string
	for ctx.Err() == nil {
		changed := p.store.Changed()
		telemetry.Placement(ctx, telemetry.PlacementSelecting)
		search, selected := telemetry.Start(ctx, "placement.select")
		choices, err := p.candidates(search)
		selected(err, telemetry.Int("candidates", len(choices)))
		var full error
		if errors.Is(err, artifact.ErrCacheFull) {
			full = err
		}
		for _, choice := range choices {
			if ctx.Err() != nil {
				break
			}
			var claim *discovery.StageClaim
			if p.rank == -1 {
				claim, err = p.node.BeginStageClaim(ctx, choice.stage())
				if err != nil {
					continue
				}
				if !claim.Confirm() {
					log.Printf("stage claim lost for %s stage %d; checking other stages", choice.model.Alias, choice.rank)
					claim.Release()
					continue
				}
				ready, lookupErr := p.node.Find(ctx, choice.stage())
				if lookupErr != nil || len(ready) > choice.peers {
					claim.Release()
					err = lookupErr
					continue
				}
				log.Printf("claimed catalog model %s stage %d", choice.model.Alias, choice.rank)
			}
			var root string
			weights, kv := choice.memoryInputs()
			host, budgetErr := placement.OpenHost()
			if budgetErr == nil {
				var lease *os.File
				disk := choice.diskBytes()
				lease, budgetErr = host.ReserveInstall(ctx, placement.Memory(weights, kv, 0), disk, p.cache)
				if budgetErr == nil {
					budgetErr = p.install(ctx, choice, &root)
					_ = lease.Close()
				} else {
					full = fmt.Errorf("%s: %w", choice.model.Alias, budgetErr)
				}
			}
			err = budgetErr
			if errors.Is(err, artifact.ErrCacheFull) {
				full = fmt.Errorf("%s: %w", choice.model.Alias, err)
			}
			if err == nil {
				cat, _ := p.store.Current()
				if slices.ContainsFunc(cat.Body.Models, choice.model.SameAssignment) {
					if p.cacheHealth != nil {
						p.cacheHealth(nil)
					}
					telemetry.Placement(ctx, telemetry.PlacementLoading)
					prepared := provisionedStage{root: root, stage: choice.stage(), claim: claim, model: choice.model}
					if choice.hub != nil {
						prepared.selectedWeightBytes = weights
						prepared.hybrid = choice.hub.Hybrid
					}
					return prepared, nil
				}
				err = errors.New("catalog changed while preparing stage")
			}
			if claim != nil {
				claim.Release()
			}
		}
		if p.cacheHealth != nil {
			p.cacheHealth(full)
		}
		if err != nil && err.Error() != previous && ctx.Err() == nil {
			previous = err.Error()
			log.Printf("waiting for a catalog stage: %v", err)
		}
		telemetry.Placement(ctx, telemetry.PlacementWaiting)
		if p.once {
			if full != nil {
				return provisionedStage{}, full
			}
			if err != nil {
				return provisionedStage{}, err
			}
			return provisionedStage{}, errNoAssignment
		}
		delay := time.NewTimer(4*time.Second + time.Duration(rand.IntN(4000))*time.Millisecond)
		select {
		case <-ctx.Done():
			delay.Stop()
		case <-delay.C:
		case <-changed:
			delay.Stop()
		}
	}
	return provisionedStage{}, ctx.Err()
}

func (a assignment) diskBytes() int64 {
	if a.hub != nil {
		disk, _, _ := a.hub.Sizes(a.rank)
		return disk
	}
	disk, _ := a.index.Sizes(a.rank)
	return disk
}

func (a assignment) memoryInputs() (weights, kv int64) {
	if a.hub != nil {
		stage := a.hub.Stages[a.rank]
		return stage.Weights, a.hub.StateBytes(stage.Start, stage.End)
	}
	_, weights = a.index.Sizes(a.rank)
	return weights, 0
}

func (p provisioner) install(ctx context.Context, a assignment, root *string) error {
	log.Printf("preparing catalog model %s stage %d", a.model.Alias, a.rank)
	install, installed := telemetry.Start(ctx, "placement.install", telemetry.String("model", a.model.Alias),
		telemetry.Int("rank", a.rank))
	limit := p.download
	if limit == 0 {
		limit = p.disk
	}
	install = artifact.WithDownloadLimit(install, limit)
	var err error
	if a.hub != nil {
		*root, err = a.hub.Install(install, p.cache, a.model.Bundle, a.rank, p.disk, p.cachePolicy)
	} else {
		*root, err = artifact.Install(install, p.cache, a.model.ArtifactURL, a.model.ArtifactHash,
			a.index, a.rank, p.disk, p.cachePolicy)
	}
	installed(err)
	return err
}

func (p *provisioner) downloadable(ctx context.Context, cat cluster.Catalog) ([]assignment, error) {
	if p.hubRevision != cat.Body.Revision {
		p.hubRevision = cat.Body.Revision
		p.hubPlans = make(map[string]artifact.HubPlan)
	}
	var choices []assignment
	var indexErr error
	var diskErr error
	fits := func(alias string, rank int, disk, weights int64) bool {
		if (p.rank != -1 && rank != p.rank) || weights > p.weights {
			return false
		}
		if disk > p.disk {
			diskErr = fmt.Errorf("%s stage %d: %w, needs %d bytes with %d offered", alias, rank, artifact.ErrCacheFull, disk, p.disk)
			return false
		}
		return true
	}
	for _, model := range cluster.StagedModels(cat) {
		if p.alias != "" && model.Alias != p.alias {
			continue
		}
		if model.HubRepo != "" {
			plan, cached := p.hubPlans[model.Bundle]
			if !cached || plan.Repo != model.HubRepo || plan.Revision != model.HubRevision || len(plan.Stages) != model.Stages {
				var err error
				plan, err = artifact.CachedHubPlan(p.cache, model.HubRepo, model.HubRevision, model.Bundle, model.Stages)
				if err != nil {
					cuts, cutsErr := model.HubBoundaries()
					if cutsErr != nil {
						indexErr = cutsErr
						continue
					}
					plan, err = artifact.PlanHubLayout(ctx, model.HubRepo, model.HubRevision, model.Stages, model.HubVersion, cuts)
					if err != nil {
						indexErr = err
						continue
					}
				}
				_, hash, err := plan.Bundle()
				if err != nil || hash != model.Bundle {
					indexErr = fmt.Errorf("Hub plan for %s disagrees with the signed catalog", model.Alias)
					continue
				}
				p.hubPlans[model.Bundle] = plan
			}
			if plan.Hybrid != nil && (!p.hybridText || p.middleOnly) {
				indexErr = errors.New("Qwen3.5 requires an MLX worker with hybrid text support")
				continue
			}
			plan.Adaptive = p.adaptive && plan.Hybrid == nil
			for rank := range plan.Stages {
				if err := plan.ValidateSelection(rank); err != nil {
					indexErr = err
					continue
				}
				if p.middleOnly && (rank == 0 || rank == len(plan.Stages)-1) {
					continue
				}
				if p.middleOnly && !qwenAttention(plan.Stages[rank].Tensors) {
					continue
				}
				disk, weights, _ := plan.Sizes(rank)
				if fits(model.Alias, rank, disk, weights) {
					choices = append(choices, assignment{model: model, hub: &plan, rank: rank})
				}
			}
			continue
		}
		if model.ArtifactURL == "" {
			continue
		}
		index, err := artifact.CachedIndex(p.cache, model.ArtifactHash)
		hash := model.ArtifactHash
		if err != nil {
			index, hash, err = artifact.FetchIndex(ctx, model.ArtifactURL)
			if err != nil {
				indexErr = err
				continue
			}
		}
		if hash != model.ArtifactHash || index.Bundle.Hash != model.Bundle || len(index.Stages) != model.Stages {
			indexErr = fmt.Errorf("artifact index for %s disagrees with the signed catalog", model.Alias)
			continue
		}
		for rank := range index.Stages {
			if p.middleOnly && (rank == 0 || rank == len(index.Stages)-1) {
				continue
			}
			disk, weights := index.Sizes(rank)
			if fits(model.Alias, rank, disk, weights) {
				choices = append(choices, assignment{model: model, index: index, rank: rank})
			}
		}
	}
	if len(choices) == 0 {
		if diskErr != nil {
			return nil, diskErr
		}
		if indexErr != nil {
			return nil, indexErr
		}
		return nil, errors.New("no downloadable catalog stage fits the selection and budgets")
	}
	return choices, nil
}

func qwenAttention(tensors map[string]string) bool {
	for name := range tensors {
		if strings.HasSuffix(name, ".self_attn.q_norm.weight") {
			return true
		}
	}
	return false
}

func (p *provisioner) candidates(ctx context.Context) ([]assignment, error) {
	cat, ok := p.store.Current()
	if !ok {
		return nil, errors.New("catalog has not been received")
	}
	choices, err := p.downloadable(ctx, cat)
	if err != nil {
		return nil, err
	}
	choices = slices.DeleteFunc(choices, func(choice assignment) bool {
		stage := choice.stage()
		return time.Now().Before(p.retry[stage]) || (p.exclude != nil && p.exclude(stage))
	})
	if p.rank == -1 {
		group, child := errgroup.WithContext(ctx)
		group.SetLimit(16)
		for i := range choices {
			choice := &choices[i]
			group.Go(func() error {
				addresses, err := p.node.FindCached(child, choice.stage())
				choice.peers = len(addresses)
				if err == nil && p.demand != nil && choice.model.ScaleToZero && choice.peers == 0 && !p.demand(choice.stage()) && p.node.ColdStageAvailable(child, choice.stage()) {
					choice.sleeping = true
				}
				return err
			})
			group.Go(func() error {
				var err error
				choice.claimed, err = p.node.StageClaimed(child, choice.stage())
				return err
			})
		}
		if err := group.Wait(); err != nil {
			return nil, err
		}
		if p.accept != nil {
			choices = slices.DeleteFunc(choices, func(choice assignment) bool { return choice.sleeping || !p.accept(choice) })
		}
		markStageCacheAffinity(p.cache, choices)
		choices = availableAssignments(choices)
		if p.demand != nil {
			slices.SortStableFunc(choices, func(a, b assignment) int {
				if p.demand(a.stage()) {
					if !p.demand(b.stage()) {
						return -1
					}
				} else if p.demand(b.stage()) {
					return 1
				}
				return 0
			})
		}
	}
	return choices, nil
}

func availableAssignments(choices []assignment) []assignment {
	needsPrimary := slices.ContainsFunc(choices, func(a assignment) bool { return a.peers == 0 })
	choices = slices.DeleteFunc(choices, func(a assignment) bool {
		return a.claimed || (needsPrimary && a.peers > 0)
	})
	rand.Shuffle(len(choices), func(i, j int) { choices[i], choices[j] = choices[j], choices[i] })
	slices.SortStableFunc(choices, func(a, b assignment) int {
		if a.peers != b.peers {
			return a.peers - b.peers
		}
		if a.cachePresent != b.cachePresent {
			if a.cachePresent {
				return -1
			}
			return 1
		}
		// Fill scarce large-stage slots before a large worker takes a stage
		// that a smaller worker could serve.
		aWeights, aKV := a.memoryInputs()
		bWeights, bKV := b.memoryInputs()
		return cmp.Compare(bWeights+bKV, aWeights+aKV)
	})
	return choices
}
