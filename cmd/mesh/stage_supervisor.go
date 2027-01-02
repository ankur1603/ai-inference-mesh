package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"slices"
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

const managedStageIdle = 5 * time.Minute
const workerReconcileInterval = 4 * time.Second

type managedStage struct {
	prepared provisionedStage
	reg      peerstage.Registration
	retire   chan struct{}
	legacy   bool
	cooling  bool
	draining bool
	idleLock *discovery.StageClaim
}

type stageSelection struct {
	prepared provisionedStage
	err      error
}

type stageEvent struct {
	stage *managedStage
	reg   peerstage.Registration
	ended bool
	err   error
}

type idleResult struct {
	stage *managedStage
	lock  *discovery.StageClaim
	allow bool
}

type stageWake struct {
	stage     discovery.Stage
	cacheOnly bool
}

type stageHandoffRequest struct {
	ctx     context.Context
	handoff cluster.StageHandoff
	result  chan error
}

type stageSupervisor struct {
	worker     stageWorker
	plan       provisioner
	control    *stageControl
	host       *placement.Host
	limit      int
	budget     int64
	used       atomic.Int64
	freeStages atomic.Int64
	freeCache  atomic.Int64
	idle       time.Duration
	active     map[discovery.Stage]*managedStage
	cold       map[discovery.Stage]func()
	evicted    map[discovery.Stage]func()
	retry      map[discovery.Stage]time.Time
	wanted     map[discovery.Stage]time.Time
	cacheOnly  map[discovery.Stage]bool
	handedOff  map[discovery.Stage]bool
	wakes      chan stageWake
	handoffs   chan stageHandoffRequest

	selecting      context.CancelFunc
	selection      chan stageSelection
	events         chan stageEvent
	idleCheck      chan idleResult
	checking       bool
	offer          placement.WorkerOffer
	nextTry        time.Time
	lastCacheOffer time.Time
	lastColdScan   time.Time
	workers        sync.WaitGroup
}

func (w stageWorker) supervise(ctx context.Context, p provisioner, control *stageControl, limit int, offer placement.WorkerOffer) error {
	idle := managedStageIdle
	if raw := os.Getenv("MESH_STAGE_IDLE_TIMEOUT"); raw != "" {
		var err error
		idle, err = time.ParseDuration(raw)
		if err != nil || idle <= 0 {
			return fmt.Errorf("MESH_STAGE_IDLE_TIMEOUT must be a positive duration")
		}
	}
	host, err := placement.OpenHost()
	if err != nil {
		return err
	}
	p.nativeEndpoints = p.middleOnly && w.supportsNativeEndpoints(ctx)
	p.nativeQ8 = p.nativeEndpoints && w.supportsNativeQ8(ctx)
	p.hybridText = w.supportsHybrid(ctx)
	p.qwenMoE = w.supportsQwenMoE(ctx)
	s := &stageSupervisor{worker: w, plan: p, control: control, host: host, limit: limit, budget: p.weights, idle: idle,
		active: make(map[discovery.Stage]*managedStage), cold: make(map[discovery.Stage]func()),
		evicted: make(map[discovery.Stage]func()), retry: make(map[discovery.Stage]time.Time),
		wanted: make(map[discovery.Stage]time.Time), cacheOnly: make(map[discovery.Stage]bool), handedOff: make(map[discovery.Stage]bool),
		wakes: make(chan stageWake, 32), handoffs: make(chan stageHandoffRequest),
		selection: make(chan stageSelection), events: make(chan stageEvent), idleCheck: make(chan idleResult), offer: offer}
	s.freeCache.Store(-1)
	if w.backend == "mlx" || p.middleOnly {
		w.advertiseRuntime(ctx, p, func(ctx context.Context) (placement.Offer, error) {
			remaining := max(0, s.budget-s.used.Load())
			if control.snapshot().Paused {
				remaining = 0
			}
			offer, err := host.Offer(ctx, p.store.Descriptor.Body.ID, p.cache, remaining, p.disk)
			offer.Memory = min(offer.Memory, remaining)
			slots := control.cpuLimit()
			if slots == 0 {
				slots = limit
			}
			offer.DualEndpoint = w.backend == "mlx" && slots >= 2 && s.used.Load() == 0
			if spare := s.freeCache.Load(); spare >= 0 {
				offer.RouteFirstPlacement = true
				offer.Fleet = &placement.FleetCapacity{
					MemoryBytes: offer.Memory, CacheBytes: min(offer.Disk, spare), Sessions: s.freeStages.Load(),
				}
			}
			return offer, err
		})
	}
	return s.run(ctx)
}

func (s *stageSupervisor) run(ctx context.Context) error {
	stopHandoffs := s.plan.node.ServeStageHandoffs(s.plan.store.Descriptor, func(request context.Context, handoff cluster.StageHandoff) error {
		work := stageHandoffRequest{request, handoff, make(chan error, 1)}
		select {
		case s.handoffs <- work:
		case <-request.Done():
			return request.Err()
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case err := <-work.result:
			return err
		case <-request.Done():
			return request.Err()
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	defer stopHandoffs()
	timer := time.NewTicker(workerReconcileInterval)
	defer timer.Stop()
	defer s.workers.Wait()
	defer func() {
		for _, stage := range s.active {
			if stage.idleLock != nil {
				stage.idleLock.Release()
			}
		}
		for _, stop := range s.cold {
			if stop != nil {
				stop()
			}
		}
		for _, stop := range s.evicted {
			if stop != nil {
				stop()
			}
		}
	}()
	for {
		changed := s.plan.store.Changed()
		s.reconcile(ctx)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		case <-changed:
			s.nextTry = time.Time{}
		case <-s.control.change:
			s.nextTry = time.Time{}
		case wake := <-s.wakes:
			id := wake.stage
			_, cold := s.cold[id]
			_, evicted := s.evicted[id]
			if (cold || evicted) && !s.control.snapshot().Paused {
				if !wake.cacheOnly && s.cacheOnly[id] {
					delete(s.cacheOnly, id)
					s.nextTry = time.Time{}
					if s.selecting != nil {
						s.selecting()
					}
				}
				if _, seen := s.wanted[id]; !seen {
					s.wanted[id] = time.Now().Add(2 * time.Minute)
					s.cacheOnly[id] = wake.cacheOnly
					delete(s.retry, id)
					s.nextTry = time.Time{}
				}
			}
		case work := <-s.handoffs:
			check, cancel := context.WithTimeout(work.ctx, 12*time.Second)
			stop := context.AfterFunc(ctx, cancel)
			work.result <- s.handoffStage(check, ctx, work.handoff)
			stop()
			cancel()
		case selected := <-s.selection:
			cancel := s.selecting
			s.selecting = nil
			if selected.err != nil {
				cancel()
				s.nextTry = time.Now().Add(workerReconcileInterval / 2)
				continue
			}
			s.launch(ctx, selected.prepared, cancel)
		case event := <-s.events:
			s.stageChanged(ctx, event)
		case result := <-s.idleCheck:
			s.finishIdleCheck(ctx, result)
		}
	}
}

func (s *stageSupervisor) reconcile(ctx context.Context) {
	catalog, _ := s.plan.store.Current()
	paused := s.control.snapshot().Paused
	if limit := s.control.cpuLimit(); limit > 0 && limit != s.limit {
		s.limit = limit
		s.offer.CPUThreads = limit
		s.plan.node.SetWorkerOffer(s.offer)
		if s.selecting != nil {
			s.selecting()
		}
	}
	for id, stage := range s.active {
		if paused {
			s.drain(ctx, stage, "worker_paused")
		} else if !slices.ContainsFunc(catalog.Body.Models, stage.prepared.model.SameAssignment) {
			s.drain(ctx, stage, "catalog_changed")
		}
		if stage.draining && !stage.cooling {
			delete(s.wanted, id)
			delete(s.cacheOnly, id)
		}
	}
	s.enforceStageLimit(ctx)
	if time.Since(s.lastCacheOffer) >= 30*time.Second {
		s.lastCacheOffer = time.Now()
		used, _, _, err := artifact.StageCacheDisk(s.plan.cache)
		if err != nil {
			s.freeCache.Store(-1)
		} else {
			s.freeCache.Store(max(0, s.plan.disk-used))
		}
	}
	free := max(0, s.limit-len(s.active))
	if s.selecting != nil {
		free = max(0, free-1)
	}
	if paused {
		free = 0
	}
	s.freeStages.Store(int64(free))
	s.reconcileEvicted(ctx, catalog, paused)
	for id, stop := range s.cold {
		approved := slices.ContainsFunc(catalog.Body.Models, func(model cluster.Model) bool {
			return model.Alias == id.Model && model.Bundle == id.Bundle && id.Rank < model.Stages
		})
		if !approved {
			if stop != nil {
				stop()
			}
			delete(s.cold, id)
			delete(s.wanted, id)
			delete(s.cacheOnly, id)
		} else if paused && stop != nil {
			stop()
			s.cold[id] = nil
			delete(s.wanted, id)
			delete(s.cacheOnly, id)
		} else if !paused && stop == nil {
			s.cold[id] = s.advertiseCold(id)
		}
	}
	for id := range s.handedOff {
		if !slices.ContainsFunc(catalog.Body.Models, func(model cluster.Model) bool {
			return model.Alias == id.Model && model.Bundle == id.Bundle && id.Rank < model.Stages
		}) {
			delete(s.handedOff, id)
		}
	}
	for id, until := range s.wanted {
		if !time.Now().Before(until) {
			delete(s.wanted, id)
			delete(s.cacheOnly, id)
		}
	}
	s.report()
	if draining := paused && len(s.active) > 0; paused != s.offer.Paused || draining != s.offer.Draining {
		s.offer.Paused, s.offer.Draining = paused, draining
		s.plan.node.SetWorkerOffer(s.offer)
	}
	if paused {
		if s.selecting != nil {
			s.selecting()
		}
		return
	}
	s.checkIdle(ctx, catalog)
	if s.selecting == nil && !time.Now().Before(s.nextTry) && len(s.active) < s.limit && s.used.Load() < s.budget {
		s.selectStage(ctx)
	}
}

func (s *stageSupervisor) enforceStageLimit(ctx context.Context) {
	var serving []*managedStage
	for _, stage := range s.active {
		if !stage.draining {
			serving = append(serving, stage)
		}
	}
	excess := len(serving) - s.limit
	if excess <= 0 {
		return
	}
	slices.SortFunc(serving, func(a, b *managedStage) int {
		first, second := a.prepared.stage, b.prepared.stage
		if models := cmp.Compare(first.Model, second.Model); models != 0 {
			return models
		}
		return cmp.Compare(second.Rank, first.Rank)
	})
	for _, stage := range serving[:excess] {
		stage.cooling = true
		s.drain(ctx, stage, "stage_limit")
	}
}

func (s *stageSupervisor) selectStage(ctx context.Context) {
	catalog, _ := s.plan.store.Current()
	p := s.plan
	p.once = true
	p.weights = max(0, s.budget-s.used.Load())
	p.retry = maps.Clone(s.retry)
	active, cold, wanted, evicted := maps.Clone(s.active), maps.Clone(s.cold), maps.Clone(s.wanted), maps.Clone(s.evicted)
	p.exclude = func(id discovery.Stage) bool {
		_, removed := evicted[id]
		ordered := catalog.Body.RoutePlacement != nil && slices.ContainsFunc(catalog.Body.Models, func(model cluster.Model) bool {
			return model.Alias == id.Model && model.Bundle == id.Bundle && model.UsesRoutePlacement()
		})
		return active[id] != nil || (removed && wanted[id].IsZero() && !ordered)
	}
	p.demand = func(id discovery.Stage) bool { return !wanted[id].IsZero() }
	cacheOnly := maps.Clone(s.cacheOnly)
	p.cacheOnly = func(id discovery.Stage) bool { return cacheOnly[id] && !wanted[id].IsZero() }
	handedOff := maps.Clone(s.handedOff)
	p.accept = func(a assignment) bool {
		id := a.stage()
		if a.peers > 0 && p.cachePolicy != nil && wouldCompleteActiveModel(active, a) {
			return false
		}
		ordered := catalog.Body.RoutePlacement != nil && a.model.UsesRoutePlacement()
		if handedOff[id] && a.peers > 0 && !p.demand(id) && !ordered {
			return false
		}
		if a.hub != nil && (a.hub.Hybrid != nil || a.model.ContextTokens > 0 || p.middleOnly) {
			weights, state := a.memoryInputs()
			memory, _ := placement.StageCost(p.middleOnly, weights, state)
			if p.nativeQ8 {
				// Actual Q8 size and KV are reserved after conversion.
				// Avoid rejecting a cached stage on a source-byte estimate.
				memory = 0
			}
			if memory > p.weights {
				return false
			}
		}
		_, cached := cold[a.stage()]
		return ordered || !cached || p.demand(a.stage()) || (!a.model.ScaleToZero && a.peers == 0)
	}
	p.cachePolicy = protectActiveCache(p.cachePolicy, active)
	selectionCtx, stop := context.WithCancel(ctx)
	s.selecting = stop
	s.freeStages.Store(int64(max(0, s.limit-len(s.active)-1)))
	s.workers.Go(func() {
		prepared, err := p.wait(selectionCtx)
		select {
		case s.selection <- stageSelection{prepared, err}:
		case <-ctx.Done():
			stop()
		}
	})
}

// A redundant replica cannot be prepared when its siblings are already
// pinned locally and would complete the cache's coverage of this layout.
func wouldCompleteActiveModel(active map[discovery.Stage]*managedStage, a assignment) bool {
	count := len(a.index.Stages)
	if a.hub != nil {
		count = len(a.hub.Stages)
	}
	if count < 2 {
		return false
	}
	ranks := make(map[int]struct{})
	for id, item := range active {
		if id.Rank != a.rank && id.Rank < count && (id.Bundle == a.model.Bundle ||
			(a.model.ArtifactHash != "" && item.prepared.model.ArtifactHash == a.model.ArtifactHash)) {
			ranks[id.Rank] = struct{}{}
		}
	}
	return len(ranks) >= count-1
}

func protectActiveCache(policy artifact.CachePolicy, active map[discovery.Stage]*managedStage) artifact.CachePolicy {
	if policy == nil {
		return nil
	}
	return func(digest string, rank int) bool {
		for id, item := range active {
			if id.Rank != rank {
				continue
			}
			if model := item.prepared.model; model.Bundle == digest || model.ArtifactHash == digest {
				return false
			}
		}
		return policy(digest, rank)
	}
}

func (w stageWorker) forStage(prepared provisionedStage) stageWorker {
	rt := prepared.native
	if rt == nil {
		return w
	}
	w.timings = nil // The shared offer describes the primary MLX adapter.
	w.python, w.script, w.backend = rt.Python, rt.Script, rt.Backend
	// Share the supervisor's one-slot-per-thread limit with MLX stages.
	w.options = []string{"--library", rt.Library, "--threads", "1"}
	if w.identity.Worker != nil {
		profile := *w.identity.Worker
		profile.Runtime, profile.Threads = rt.Backend, 1
		w.identity.Worker = &profile
	}
	return w
}

func (s *stageSupervisor) launch(ctx context.Context, prepared provisionedStage, releaseClaim context.CancelFunc) {
	id := prepared.stage
	catalog, _ := s.plan.store.Current()
	limit := s.limit
	if live := s.control.cpuLimit(); live > 0 {
		limit = live
	}
	if s.control.snapshot().Paused || ctx.Err() != nil || len(s.active) >= limit ||
		!slices.ContainsFunc(catalog.Body.Models, prepared.model.SameAssignment) ||
		!catalog.AllowsStagePlacement(prepared.model, id.Rank, s.plan.node.ID(), time.Now()) {
		releaseClaim()
		return
	}
	worker := s.worker.forStage(prepared)
	if prepared.native == nil && s.control.cpuLimit() > 0 && worker.identity.Worker != nil {
		profile := *worker.identity.Worker
		profile.Threads = limit
		worker.identity.Worker = &profile
	}
	legacy := true
	for _, active := range s.active {
		legacy = legacy && !active.legacy
	}
	if !legacy {
		address, err := discovery.StageServiceAddress(worker.identity.ID, id)
		if err != nil {
			s.retry[id] = time.Now().Add(30 * time.Second)
			releaseClaim()
			return
		}
		worker.listen = address
	}
	stage := &managedStage{prepared: prepared, retire: make(chan struct{}), legacy: legacy}
	s.active[id] = stage
	s.workers.Go(func() {
		defer releaseClaim()
		err := s.serve(ctx, worker, stage)
		select {
		case s.events <- stageEvent{stage: stage, ended: true, err: err}:
		case <-ctx.Done():
		}
	})
}

type budgetLease struct {
	io.Closer
	release func()
	once    sync.Once
}

func (l *budgetLease) Close() (err error) {
	l.once.Do(func() {
		err = l.Closer.Close()
		l.release()
	})
	return err
}

func (s *stageSupervisor) serve(ctx context.Context, worker stageWorker, stage *managedStage) error {
	prepared := stage.prepared
	reserve := func(ctx context.Context, bytes, disk int64) (io.Closer, error) {
		for {
			used := s.used.Load()
			if bytes > s.budget-used {
				return nil, &placement.CapacityError{Required: bytes, Available: max(0, s.budget-used)}
			}
			if s.used.CompareAndSwap(used, used+bytes) {
				break
			}
		}
		file, err := s.host.ReserveInstall(ctx, bytes, disk, os.TempDir())
		if err != nil {
			s.used.Add(-bytes)
			return nil, err
		}
		return &budgetLease{Closer: file, release: func() { s.used.Add(-bytes) }}, nil
	}
	if err := worker.prepareNativeQ8(ctx, &prepared, reserve); err != nil {
		return err
	}
	lease, slots, err := reserveStage(ctx, &prepared, worker.backend, reserve)
	if err != nil {
		return err
	}
	defer lease.Close()
	return worker.serveAdmitted(ctx, prepared, slots, stage.retire, func(reg peerstage.Registration) {
		select {
		case s.events <- stageEvent{stage: stage, reg: reg}:
		case <-ctx.Done():
		}
	})
}

func (s *stageSupervisor) stageChanged(ctx context.Context, event stageEvent) {
	stage := event.stage
	id := stage.prepared.stage
	if !event.ended {
		stageDecision(ctx, id, telemetry.StageDecision{Action: "ready"})
		stage.reg = event.reg
		delete(s.handedOff, id)
		if stop, cached := s.cold[id]; cached {
			if stop != nil {
				stop()
			}
			delete(s.cold, id)
		}
		delete(s.wanted, id)
		delete(s.cacheOnly, id)
		delete(s.retry, id)
		return
	}
	delete(s.active, id)
	if stage.idleLock != nil {
		stage.idleLock.Release()
	}
	if stage.draining && !stage.cooling {
		return
	}
	if event.err != nil && !stage.draining {
		log.Printf("stage %s/%d stopped: %v", id.Model, id.Rank, event.err)
		stageFailure(ctx, id, "worker_stopped", event.err)
		s.retry[id] = time.Now().Add(30 * time.Second)
		return
	}
	if stage.cooling {
		stageDecision(ctx, id, telemetry.StageDecision{Action: "cached"})
		s.cold[id] = nil
	}
}

func (s *stageSupervisor) advertiseCold(id discovery.Stage) func() {
	return s.advertiseDormant(id, false)
}

func (s *stageSupervisor) advertiseDormant(id discovery.Stage, evicted bool) func() {
	enqueue := func(cacheOnly bool) bool {
		if s.control.snapshot().Paused {
			return false
		}
		select {
		case s.wakes <- stageWake{id, cacheOnly}:
			return true
		default:
			return false
		}
	}
	var stop func()
	var err error
	if evicted {
		stop, err = s.plan.node.AdvertiseDownload(id, func() bool { return enqueue(false) })
	} else {
		stop, err = s.plan.node.AdvertiseColdForHandoff(id, func() bool { return enqueue(false) },
			func() bool { return enqueue(true) })
	}
	if err != nil {
		log.Printf("advertise cached stage %s/%d: %v", id.Model, id.Rank, err)
	}
	return stop
}

// Rebuild dormant entries from disk so eviction does not turn into an
// automatic re-download on either reconciliation or a portal restart.
func (s *stageSupervisor) reconcileEvicted(ctx context.Context, catalog cluster.Catalog, paused bool) {
	if s.plan.cachePolicy == nil {
		return
	}
	seen := make(map[discovery.Stage]bool)
	scanCold := time.Since(s.lastColdScan) >= 30*time.Second
	if scanCold {
		s.lastColdScan = time.Now()
	}
	for _, model := range cluster.StagedModels(catalog) {
		digest := model.Bundle
		if model.ArtifactHash != "" {
			digest = model.ArtifactHash
		}
		for rank := range model.Stages {
			if s.plan.middleOnly && (!s.plan.nativeEndpoints || model.HubRepo == "") && (rank == 0 || rank == model.Stages-1) {
				continue
			}
			id := discovery.Stage{Model: model.Alias, Bundle: model.Bundle, Rank: rank}
			if !artifact.StageEvicted(s.plan.cache, digest, rank) {
				if scanCold && s.active[id] == nil {
					stop, known := s.cold[id]
					if artifact.StageCachePresent(s.plan.cache, digest, rank) {
						if !known {
							s.cold[id] = nil
						}
					} else if known {
						if stop != nil {
							stop()
						}
						delete(s.cold, id)
					}
				}
				continue
			}
			seen[id] = true
			if stop, ok := s.cold[id]; ok {
				if stop != nil {
					stop()
				}
				delete(s.cold, id)
			}
			stop, known := s.evicted[id]
			if !known {
				stageDecision(ctx, id, telemetry.StageDecision{Action: "evicted", Reason: "cache_budget"})
				s.evicted[id] = nil
			}
			if paused && stop != nil {
				stop()
				s.evicted[id] = nil
			} else if !paused && stop == nil {
				s.evicted[id] = s.advertiseDormant(id, true)
			}
		}
	}
	for id, stop := range s.evicted {
		if !seen[id] {
			if stop != nil {
				stop()
			}
			delete(s.evicted, id)
		}
	}
}

func (s *stageSupervisor) drain(ctx context.Context, stage *managedStage, reason string) {
	if !stage.draining {
		stage.draining = true
		stageDecision(ctx, stage.prepared.stage, telemetry.StageDecision{Action: "draining", Reason: reason})
		if stage.reg.Drain != nil {
			stage.reg.Drain()
		}
		s.plan.node.Unpublish(stage.prepared.stage)
		close(stage.retire)
	}
}

func (s *stageSupervisor) checkIdle(ctx context.Context, catalog cluster.Catalog) {
	if s.checking {
		return
	}
	for id, stage := range s.active {
		if stage.draining || stage.reg.IdleFor == nil || stage.reg.IdleFor() < s.idle || time.Now().Before(s.retry[id]) {
			continue
		}
		index := slices.IndexFunc(catalog.Body.Models, stage.prepared.model.SameAssignment)
		if index < 0 {
			continue
		}
		model := catalog.Body.Models[index]
		if catalog.Body.RoutePlacement != nil && model.UsesRoutePlacement() {
			continue
		}
		s.checking = true
		s.workers.Go(func() {
			result := idleResult{stage: stage, allow: model.ScaleToZero}
			if !result.allow {
				result.lock, result.allow = s.protectCoverage(ctx, id, model)
			}
			select {
			case s.idleCheck <- result:
			case <-ctx.Done():
				if result.lock != nil {
					result.lock.Release()
				}
			}
		})
		return
	}
}

func (s *stageSupervisor) protectCoverage(ctx context.Context, id discovery.Stage, model cluster.Model) (*discovery.StageClaim, bool) {
	lock, err := s.plan.node.BeginStageClaim(ctx, id)
	if err != nil {
		return nil, false
	}
	if lock.Confirm() {
		addresses, err := s.plan.node.Find(ctx, id)
		if err == nil && peerstage.HasRetainedReplica(ctx, s.worker.creds,
			peerstage.StatusQuery{Model: id.Model, Bundle: id.Bundle, Stages: model.Stages}, id.Rank, addresses, s.worker.identity.ID) {
			return lock, true
		}
	}
	lock.Release()
	return nil, false
}

func (s *stageSupervisor) finishIdleCheck(ctx context.Context, result idleResult) {
	s.checking = false
	stage := result.stage
	id := stage.prepared.stage
	catalog, _ := s.plan.store.Current()
	index := slices.IndexFunc(catalog.Body.Models, stage.prepared.model.SameAssignment)
	policyAllows := index >= 0 && (catalog.Body.Models[index].ScaleToZero || result.lock != nil)
	if result.allow && policyAllows && s.active[id] == stage && !stage.draining && !s.control.snapshot().Paused && stage.reg.DrainIdle(s.idle) {
		stage.cooling = true
		stage.idleLock = result.lock
		reason := "idle_replica_ready"
		if result.lock == nil {
			reason = "idle_scale_to_zero"
		}
		s.drain(ctx, stage, reason)
		return
	}
	if result.lock != nil {
		result.lock.Release()
	}
	s.retry[id] = time.Now().Add(30 * time.Second)
}

func (s *stageSupervisor) report() {
	assignments := make([]workerAssignment, 0, len(s.active)+len(s.cold))
	for id, stage := range s.active {
		state := "Loading"
		if stage.draining {
			state = "Draining"
		} else if stage.reg.Address != "" {
			state = "Ready"
		}
		assignments = append(assignments, workerAssignment{id.Model, id.Rank, state})
	}
	for id := range s.cold {
		if s.active[id] == nil {
			assignments = append(assignments, workerAssignment{id.Model, id.Rank, "Cached"})
		}
	}
	for id := range s.evicted {
		if s.active[id] == nil {
			assignments = append(assignments, workerAssignment{id.Model, id.Rank, "Download required"})
		}
	}
	slices.SortFunc(assignments, func(a, b workerAssignment) int {
		if byModel := strings.Compare(a.Model, b.Model); byModel != 0 {
			return byModel
		}
		return a.Rank - b.Rank
	})
	s.control.assignments(assignments)
}
