package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"os"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/placement"
	"ai-inference-mesh/internal/telemetry"
)

type provisioner struct {
	native          *installedRuntime // Optional preferred middle adapter alongside MLX.
	hybridText      bool
	qwenMoE         bool
	store           *cluster.Store
	node            *discovery.Node
	cache           string
	disk            int64
	download        int64
	adaptive        bool
	weights         int64
	alias           string
	rank            int
	middleOnly      bool
	nativeEndpoints bool
	nativeQ8        bool
	hubRevision     uint64
	hubPlans        map[string]artifact.HubPlan
	retry           map[discovery.Stage]time.Time
	cachePolicy     artifact.CachePolicy
	cacheHealth     func(error)
	once            bool
	metadataOnly    bool
	exclude         func(discovery.Stage) bool
	demand          func(discovery.Stage) bool
	cacheOnly       func(discovery.Stage) bool
	accept          func(assignment) bool
}

var errNoAssignment = errors.New("no eligible stage assignment")

type assignment struct {
	native       *installedRuntime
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
	nativeQ8            bool
	nativeGGUF          artifact.NativeQ8Stage
	native              *installedRuntime
	cacheDir            string
	cacheBudget         int64
	hybrid              *artifact.HybridLayout
	contextLimit        int
	reserveContext      func(context.Context, int) (io.Closer, error)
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
					stageFailure(ctx, choice.stage(), "claim_unavailable", err)
					continue
				}
				if !claim.Confirm() {
					log.Printf("stage claim lost for %s stage %d; checking other stages", choice.model.Alias, choice.rank)
					claim.Release()
					stageDecision(ctx, choice.stage(), telemetry.StageDecision{Action: "skipped", Reason: "claim_lost"})
					continue
				}
				ready, lookupErr := p.node.Find(ctx, choice.stage())
				if lookupErr != nil || len(ready) > choice.peers {
					claim.Release()
					err = lookupErr
					continue
				}
				log.Printf("claimed catalog model %s stage %d", choice.model.Alias, choice.rank)
				stageDecision(ctx, choice.stage(), telemetry.StageDecision{Action: "claimed"})
			}
			var root string
			weights, kv := choice.memoryInputs()
			host, budgetErr := placement.OpenHost()
			if budgetErr == nil {
				var lease *os.File
				disk := choice.diskBytes()
				installer := p
				current, _ := p.store.Current()
				round := current.Body.RoutePlacement
				ordered := p.rank < 0 && round != nil && choice.model.UsesRoutePlacement()
				if ordered {
					installer.cacheOnly = nil
				}
				plannedCache := ordered && slices.ContainsFunc(round.Targets, func(target cluster.RouteTarget) bool {
					return round.Model == choice.model.Alias && round.Bundle == choice.model.Bundle &&
						target.Rank == choice.rank && target.Peer == p.node.ID() && target.CacheOnly
				})
				if plannedCache || !ordered && p.cacheOnly != nil && p.cacheOnly(choice.stage()) {
					disk = 0
					installer.cacheOnly = func(discovery.Stage) bool { return true }
				}
				memory, scratch := placement.StageCost(p.middleOnly || choice.native != nil, weights, kv)
				if p.nativeQ8 {
					// The converted output is reserved separately against the
					// managed cache after the source has been installed.
					memory, scratch = placement.Memory(weights, 0, 0), 0
				}
				lease, budgetErr = host.ReserveInstall(ctx, memory, disk+scratch, p.cache)
				if budgetErr == nil {
					budgetErr = installer.installAuthorized(ctx, choice, &root)
					_ = lease.Close()
				} else {
					full = fmt.Errorf("%s: %w", choice.model.Alias, budgetErr)
				}
			}
			err = budgetErr
			if err != nil {
				stageFailure(ctx, choice.stage(), "preparation_failed", err)
			}
			if errors.Is(err, artifact.ErrCacheFull) {
				full = fmt.Errorf("%s: %w", choice.model.Alias, err)
			}
			if err == nil {
				cat, _ := p.store.Current()
				if slices.ContainsFunc(cat.Body.Models, choice.model.SameAssignment) && p.placementAllowed(cat, choice) {
					if p.cacheHealth != nil {
						p.cacheHealth(nil)
					}
					telemetry.Placement(ctx, telemetry.PlacementLoading)
					prepared := provisionedStage{native: choice.native, root: root, stage: choice.stage(), claim: claim, model: choice.model,
						cacheDir: p.cache, cacheBudget: p.disk, nativeQ8: p.nativeQ8}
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
		weights = stage.Weights
		if a.hub.FullContext > 0 {
			_, weights, _ = a.hub.Sizes(a.rank)
		}
		return weights, a.hub.StateBytes(stage.Start, stage.End)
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
	if p.cacheOnly != nil && p.cacheOnly(a.stage()) {
		install = artifact.WithVerifiedCacheOnly(install)
	} else if p.rank == -1 && a.peers == 0 {
		install = artifact.WithStageCoverageRepair(install)
	}
	install, transferred := telemetry.CountStageTransfer(install, func(bytes, expected, reused int64) {
		stageDecision(ctx, a.stage(), telemetry.StageDecision{Action: "downloading", TransferBytes: bytes, ExpectedBytes: expected, ReusedBytes: reused})
	})
	stageDecision(ctx, a.stage(), telemetry.StageDecision{Action: "preparing"})
	var err error
	if a.hub != nil {
		*root, err = a.hub.Install(install, p.cache, a.model.Bundle, a.rank, p.disk, p.cachePolicy)
	} else {
		*root, err = artifact.Install(install, p.cache, a.model.ArtifactURL, a.model.ArtifactHash,
			a.index, a.rank, p.disk, p.cachePolicy)
	}
	installed(err)
	bytes := transferred()
	if err == nil {
		reason := "downloaded"
		if bytes == 0 {
			reason = "verified_cache"
		}
		stageDecision(ctx, a.stage(), telemetry.StageDecision{Action: "prepared", Reason: reason, TransferBytes: bytes})
	} else if bytes > 0 {
		stageDecision(ctx, a.stage(), telemetry.StageDecision{Action: "transfer_incomplete", TransferBytes: bytes})
	}
	return err
}

// Prefer the general MLX adapter when native expansion exceeds the offer.
func (p *provisioner) preferredNative(weights, state, disk int64) *installedRuntime {
	memory, scratch := placement.StageCost(true, weights, state)
	if memory > p.weights || scratch > p.disk-disk {
		return nil
	}
	return p.native
}

func (p *provisioner) downloadable(ctx context.Context, cat cluster.Catalog) ([]assignment, error) {
	if p.hubPlans == nil || p.hubRevision != cat.Body.Revision {
		p.hubRevision = cat.Body.Revision
		p.hubPlans = make(map[string]artifact.HubPlan)
	}
	var choices []assignment
	var indexErr error
	var diskErr error
	fits := func(model cluster.Model, rank int, disk, weights int64) bool {
		id := (assignment{model: model, rank: rank}).stage()
		if p.rank != -1 && rank != p.rank {
			return false
		}
		if weights > p.weights {
			stageDecision(ctx, id, telemetry.StageDecision{Action: "skipped", Reason: "weight_budget",
				RequiredBytes: weights, AvailableBytes: p.weights})
			return false
		}
		if disk > p.disk {
			stageDecision(ctx, id, telemetry.StageDecision{Action: "skipped", Reason: "cache_budget",
				RequiredBytes: disk, AvailableBytes: p.disk})
			diskErr = fmt.Errorf("%s stage %d: %w, needs %d bytes with %d offered", model.Alias, rank, artifact.ErrCacheFull, disk, p.disk)
			return false
		}
		return true
	}
	for _, model := range cluster.StagedModels(cat) {
		if p.alias != "" && model.Alias != p.alias {
			continue
		}
		if !p.metadataOnly && p.rank < 0 && cat.Body.RoutePlacement != nil && model.UsesRoutePlacement() {
			round := cat.Body.RoutePlacement
			if !slices.ContainsFunc(round.Targets, func(target cluster.RouteTarget) bool {
				return cat.AllowsStagePlacement(model, target.Rank, p.node.ID(), time.Now())
			}) {
				continue
			}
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
				digestPlan := plan
				if model.ContextTokens > 0 {
					digestPlan = plan.WithFullContext(model.ContextTokens, model.ContextSessions)
				}
				_, hash, err := digestPlan.Bundle()
				if err != nil || hash != model.Bundle {
					indexErr = fmt.Errorf("Hub plan for %s disagrees with the signed catalog", model.Alias)
					continue
				}
				p.hubPlans[model.Bundle] = plan
			}
			offer := placement.Offer{HybridText: p.hybridText, QwenMoE: p.qwenMoE}
			offer.Runtime = "mlx"
			offer.FullContextSessions, _ = maxStageSessions("mlx")
			if p.metadataOnly {
				// The fleet inspector evaluates the actual target workers later.
				offer.FullContextSessions = model.ContextSessions
			}
			if model.ContextTokens > 0 {
				plan = plan.WithFullContext(model.ContextTokens, model.ContextSessions)
			}
			if p.middleOnly {
				offer.Runtime = "llama.cpp"
			}
			if blocker := plan.RuntimeBlocker(offer); blocker != "" {
				indexErr = errors.New(blocker)
				for rank := range plan.Stages {
					stageDecision(ctx, (assignment{model: model, rank: rank}).stage(), telemetry.StageDecision{Action: "skipped", Reason: "incompatible_backend"})
				}
				continue
			}
			plan.Adaptive = (cat.Body.RoutePlacement == nil || !model.UsesRoutePlacement()) && model.ContextTokens == 0 && p.adaptive && plan.Hybrid == nil && !plan.QwenMoE && !p.middleOnly && p.native == nil
			for rank := range plan.Stages {
				if err := plan.ValidateSelection(rank); err != nil {
					indexErr = err
					stageDecision(ctx, (assignment{model: model, rank: rank}).stage(), telemetry.StageDecision{Action: "skipped", Reason: "incompatible_artifact"})
					continue
				}
				if p.middleOnly && !plan.NativeStage(rank, p.nativeEndpoints) {
					stageDecision(ctx, (assignment{model: model, rank: rank}).stage(), telemetry.StageDecision{Action: "skipped", Reason: "incompatible_backend"})
					continue
				}
				disk, weights, _ := plan.Sizes(rank)
				if fits(model, rank, disk, weights) {
					a := assignment{model: model, hub: &plan, rank: rank}
					if model.ContextTokens == 0 && p.native != nil && plan.NativeMiddle(rank) {
						_, state := a.memoryInputs()
						a.native = p.preferredNative(weights, state, disk)
					}
					choices = append(choices, a)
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
				stageDecision(ctx, (assignment{model: model, rank: rank}).stage(), telemetry.StageDecision{Action: "skipped", Reason: "incompatible_backend"})
				continue
			}
			disk, weights := index.Sizes(rank)
			if fits(model, rank, disk, weights) {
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
		return !p.placementAllowed(cat, choice) || time.Now().Before(p.retry[stage]) || (p.exclude != nil && p.exclude(stage))
	})
	if p.rank == -1 {
		group, child := errgroup.WithContext(ctx)
		group.SetLimit(16)
		for i := range choices {
			choice := &choices[i]
			group.Go(func() error {
				addresses, err := p.node.FindCached(child, choice.stage())
				choice.peers = len(addresses)
				if err == nil && p.demand != nil && choice.peers == 0 && !p.demand(choice.stage()) {
					state := p.node.ColdStageState(child, choice.stage())
					choice.sleeping = state == discovery.StageNeedsDownload ||
						(choice.model.ScaleToZero && state == discovery.StageCached)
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
			choices = slices.DeleteFunc(choices, func(choice assignment) bool {
				ordered := cat.Body.RoutePlacement != nil && choice.model.UsesRoutePlacement()
				return choice.sleeping && !ordered || !p.accept(choice)
			})
		}
		for _, choice := range choices {
			if choice.claimed {
				stageDecision(ctx, choice.stage(), telemetry.StageDecision{Action: "skipped", Reason: "claimed_elsewhere"})
			}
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
