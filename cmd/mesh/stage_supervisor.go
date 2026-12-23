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

type stageSupervisor struct {
	worker  stageWorker
	plan    provisioner
	control *stageControl
	host    *placement.Host
	limit   int
	budget  int64
	used    atomic.Int64
	idle    time.Duration
	active  map[discovery.Stage]*managedStage
	cold    map[discovery.Stage]func()
	retry   map[discovery.Stage]time.Time
	wanted  map[discovery.Stage]time.Time
	wakes   chan discovery.Stage

	selecting context.CancelFunc
	selection chan stageSelection
	events    chan stageEvent
	idleCheck chan idleResult
	checking  bool
	offer     placement.WorkerOffer
	nextTry   time.Time
	workers   sync.WaitGroup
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
	p.hybridText = w.supportsHybrid(ctx)
	s := &stageSupervisor{worker: w, plan: p, control: control, host: host, limit: limit, budget: p.weights, idle: idle,
		active: make(map[discovery.Stage]*managedStage), cold: make(map[discovery.Stage]func()), retry: make(map[discovery.Stage]time.Time),
		wanted: make(map[discovery.Stage]time.Time), wakes: make(chan discovery.Stage, 32),
		selection: make(chan stageSelection), events: make(chan stageEvent), idleCheck: make(chan idleResult), offer: offer}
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

			return offer, err
		})
	}
	return s.run(ctx)
}

func (s *stageSupervisor) run(ctx context.Context) error {
	timer := time.NewTicker(workerReconcileInterval)
	defer timer.Stop()
	defer s.workers.Wait()
	defer func() {
		for _, stop := range s.cold {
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
		case id := <-s.wakes:
			if _, cold := s.cold[id]; cold && !s.control.snapshot().Paused {
				if _, seen := s.wanted[id]; !seen {
					s.wanted[id] = time.Now().Add(2 * time.Minute)
					delete(s.retry, id)
					s.nextTry = time.Time{}
				}
			}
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
		}
	}
	s.enforceStageLimit(ctx)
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
		} else if paused && stop != nil {
			stop()
			s.cold[id] = nil
			delete(s.wanted, id)
		} else if !paused && stop == nil {
			s.cold[id] = s.advertiseCold(id)
		}
	}
	for id, until := range s.wanted {
		if !time.Now().Before(until) {
			delete(s.wanted, id)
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
	p := s.plan
	p.once = true
	p.weights = max(0, s.budget-s.used.Load())
	p.retry = maps.Clone(s.retry)
	active, cold, wanted := maps.Clone(s.active), maps.Clone(s.cold), maps.Clone(s.wanted)
	p.exclude = func(id discovery.Stage) bool { return active[id] != nil }
	p.demand = func(id discovery.Stage) bool { return !wanted[id].IsZero() }
	p.accept = func(a assignment) bool {
		if a.hub != nil && (a.hub.Hybrid != nil || p.middleOnly) {
			weights, state := a.memoryInputs()
			if memory, _ := placement.StageCost(p.middleOnly, weights, state); memory > p.weights {
				return false
			}
		}
		_, cached := cold[a.stage()]
		return !cached || p.demand(a.stage()) || (!a.model.ScaleToZero && a.peers == 0)
	}
	if policy := p.cachePolicy; policy != nil {
		p.cachePolicy = func(digest string, remove func() error) (bool, error) {
			for _, item := range active {
				if model := item.prepared.model; model.Bundle == digest || model.ArtifactHash == digest {
					return false, nil
				}
			}
			return policy(digest, remove)
		}
	}
	selectionCtx, stop := context.WithCancel(ctx)
	s.selecting = stop
	s.workers.Go(func() {
		prepared, err := p.wait(selectionCtx)
		select {
		case s.selection <- stageSelection{prepared, err}:
		case <-ctx.Done():
			stop()
		}
	})
}

func (s *stageSupervisor) launch(ctx context.Context, prepared provisionedStage, releaseClaim context.CancelFunc) {
	id := prepared.stage
	catalog, _ := s.plan.store.Current()
	limit := s.limit
	if live := s.control.cpuLimit(); live > 0 {
		limit = live
	}
	if s.control.snapshot().Paused || ctx.Err() != nil || len(s.active) >= limit ||
		!slices.ContainsFunc(catalog.Body.Models, prepared.model.SameAssignment) {
		releaseClaim()
		return
	}
	worker := s.worker
	if s.control.cpuLimit() > 0 && worker.identity.Worker != nil {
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
	lease, slots, err := reserveStage(ctx, &prepared, worker.backend, func(ctx context.Context, bytes, disk int64) (io.Closer, error) {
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
	})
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
		if stop, cached := s.cold[id]; cached {
			if stop != nil {
				stop()
			}
			delete(s.cold, id)
		}
		delete(s.wanted, id)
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
	stop, err := s.plan.node.AdvertiseCold(id, func() bool {
		if s.control.snapshot().Paused {
			return false
		}
		select {
		case s.wakes <- id:
			return true
		default:
			return false
		}
	})
	if err != nil {
		log.Printf("advertise cached stage %s/%d: %v", id.Model, id.Rank, err)
	}
	return stop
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
	slices.SortFunc(assignments, func(a, b workerAssignment) int {
		if byModel := strings.Compare(a.Model, b.Model); byModel != 0 {
			return byModel
		}
		return a.Rank - b.Rank
	})
	s.control.assignments(assignments)
}
