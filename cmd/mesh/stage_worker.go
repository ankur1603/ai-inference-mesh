package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"time"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/localworker"
	"ai-inference-mesh/internal/peerstage"
	"ai-inference-mesh/internal/placement"
	"ai-inference-mesh/internal/telemetry"
)

type stageWorker struct {
	timings                           *placement.PrefillHistory
	python, script, listen, advertise string
	backend                           string
	options                           []string
	creds                             peerstage.Credentials
	identity                          peerstage.PeerIdentity
	node                              *discovery.Node
}

// serveStageProcess owns the private IPC endpoint and stops peer listeners when the
// stage runtime exits.
func serveStageProcess(ctx context.Context, python string, args []string, slots int, serve func(context.Context, string) error) error {
	base := "/tmp"
	if runtime.GOOS == "windows" {
		base = ""
	}
	scratch, err := os.MkdirTemp(base, "mesh-stage-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	socket := filepath.Join(scratch, "worker.sock")
	process := localworker.NewProcess(python, args, socket, "MESH_STAGE_RESERVED_SESSIONS="+strconv.Itoa(slots))
	defer process.Close()
	if err := process.Ensure(ctx); err != nil {
		return err
	}
	serveCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- serve(serveCtx, socket) }()
	select {
	case err := <-done:
		return err
	case <-process.Done():
		stop()
		<-done
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("stage worker stopped")
	}
}

type stagePublication struct {
	unpublish func()
	drain     func() <-chan struct{}
}

type pendingContextLeases struct {
	mu     sync.Mutex
	closed bool
	leases []io.Closer
}

func (p *pendingContextLeases) retain(lease io.Closer) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		_ = lease.Close()
		return
	}
	p.leases = append(p.leases, lease)
}

func (p *pendingContextLeases) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	for _, lease := range p.leases {
		_ = lease.Close()
	}
	p.leases = nil
}

func (w stageWorker) serve(ctx context.Context, prepared provisionedStage, retire <-chan struct{}) error {
	lease, slots, err := stageAdmission(ctx, &prepared, w.backend)
	if err != nil {
		return err
	}
	defer lease.Close()
	return w.serveAdmitted(ctx, prepared, slots, retire, nil)
}

func (w stageWorker) serveAdmitted(ctx context.Context, prepared provisionedStage, slots int, retire <-chan struct{}, ready func(peerstage.Registration)) error {
	if w.timings != nil && prepared.model.HubRevision != "" {
		ctx = peerstage.WithPrefillObserver(ctx, func(layers, tokens int, compute, handoff time.Duration) {
			w.timings.Observe(prepared.model.HubRevision, layers, tokens, compute, handoff)
		})
	}
	root, model, rank := prepared.root, prepared.stage.Model, prepared.stage.Rank
	pin, err := artifact.PinStage(ctx, root)
	if err != nil {
		return err
	}
	defer pin.Close()
	used := func() {
		if err := artifact.TouchStage(root); err != nil {
			log.Printf("record cache use for %s stage %d: %v", model, rank, err)
		}
	}
	args := []string{w.script, "--stage-root", root, "--stage-index", strconv.Itoa(rank),
		"--context-limit", strconv.Itoa(prepared.contextLimit)}
	if prepared.hybrid != nil {
		args = append(args, "--hybrid-text")
	}
	args = append(args, w.options...)
	if prepared.nativeGGUF.Path != "" {
		args = append(args, "--gguf", prepared.nativeGGUF.Path)
	}
	var pending pendingContextLeases
	defer pending.close()
	admission := peerstage.ContextAdmission{Reserve: prepared.reserveContext, Retain: pending.retain, ManagedDisk: prepared.cacheDir != ""}
	if admission.ManagedDisk {
		scratch, err := artifact.OpenStageScratch(ctx, prepared.cacheDir, prepared.cacheBudget)
		if err == nil {
			defer scratch.Close()
			admission.Scratch = scratch
		} else if ctx.Err() == nil {
			log.Printf("stage scratch unavailable for %s stage %d: %v", model, rank, err)
		}
	}
	return serveStageProcess(ctx, w.python, args, slots, func(ctx context.Context, socket string) error {
		stageCtx, stop := context.WithCancel(ctx)
		defer stop()
		published := make(chan stagePublication, 1)
		done := make(chan error, 1)
		go func() {
			done <- peerstage.Serve(stageCtx, w.listen, socket, model, slots, w.creds, w.identity, freshStageLookup(w.node), admission, used, func(reg peerstage.Registration) error {
				select {
				case <-retire:
					return context.Canceled
				default:
				}
				if w.node == nil {
					return nil
				}
				stage := discovery.Stage{Model: reg.Model, Bundle: reg.Bundle, Rank: reg.Rank}
				address := reg.Address
				if w.advertise != "" {
					address = w.advertise
				}
				if err := w.node.Publish(stage, address); err != nil {
					return err
				}
				withdraw := telemetry.PublishStage(ctx, stage.Model, stage.Bundle, stage.Rank)
				published <- stagePublication{unpublish: func() {
					withdraw()
					w.node.Unpublish(stage)
				}, drain: reg.Drain}
				if ready != nil {
					ready(reg)
				}
				telemetry.Placement(ctx, telemetry.PlacementReady)
				return nil
			})
		}()
		unpublish := func() {
			select {
			case p := <-published:
				p.unpublish()
			default:
			}
		}
		defer unpublish()
		select {
		case err := <-done:
			return err
		case <-retire:
			select {
			case p := <-published:
				p.unpublish()
				select {
				case <-p.drain():
				case <-ctx.Done():
				}
			default:
			}
			stop()
			return <-done
		}
	})
}

func (w stageWorker) advertiseRuntime(ctx context.Context, p provisioner, capacity func(context.Context) (placement.Offer, error)) {
	publish := p.node.AdvertiseCapacity
	backend := w.backend
	if backend == "" {
		backend = "mlx"
	}
	if backend == "llama.cpp" {
		if !p.middleOnly || !w.nativeAvailable(ctx) {
			return
		}
		publish = p.node.AdvertiseMiddleCapacity
		if p.nativeEndpoints {
			publish = p.node.AdvertiseNativeEndpointCapacity
		}
	} else if backend != "mlx" {
		return
	}
	publish(ctx, func(ctx context.Context) (placement.Offer, error) {
		o, err := capacity(ctx)
		o.RuntimeProfile = placement.RuntimeProfile{Name: w.identity.Name, DualEndpoint: o.DualEndpoint, NativeEndpoints: p.nativeEndpoints, NativeQ8: p.nativeQ8, Version: 1, Runtime: backend, OS: runtime.GOOS, Download: p.download}
		o.HybridText = p.hybridText
		o.QwenMoE = p.qwenMoE
		o.FullContextCatalog = true
		if backend == "mlx" {
			o.FullContextSessions, _ = maxStageSessions(backend)
		}
		o.Prefill = w.timings.Snapshot()
		return o, err
	})
}

func (w stageWorker) run(ctx context.Context, p provisioner) error {
	p.nativeEndpoints = p.middleOnly && w.supportsNativeEndpoints(ctx)
	p.hybridText = w.supportsHybrid(ctx)
	p.qwenMoE = w.supportsQwenMoE(ctx)
	if p.rank == -1 && (len(w.options) == 0 || p.middleOnly) {
		host, err := placement.OpenHost()
		if err != nil {
			return err
		}
		cluster, _ := p.store.Current()
		clusterID := cluster.Body.Cluster
		if clusterID == "" {
			clusterID = p.store.Descriptor.Body.ID
		}
		w.advertiseRuntime(ctx, p, func(ctx context.Context) (placement.Offer, error) {
			return host.Offer(ctx, clusterID, p.cache, p.weights, p.disk)
		})
	}
	p.retry = make(map[discovery.Stage]time.Time)
	for ctx.Err() == nil {
		prepared, err := p.wait(ctx)
		if err != nil {
			return err
		}
		err = w.serveAssignment(ctx, p, prepared)
		if err != nil && ctx.Err() == nil {
			log.Printf("stage %s/%d stopped: %v", prepared.stage.Model, prepared.stage.Rank, err)
			p.retry[prepared.stage] = time.Now().Add(30 * time.Second)
		}
	}
	return ctx.Err()
}

func (w stageWorker) serveAssignment(ctx context.Context, p provisioner, prepared provisionedStage) error {
	if prepared.claim != nil {
		defer prepared.claim.Release()
	}
	session, stop := context.WithCancel(ctx)
	defer stop()
	result := make(chan error, 1)
	retire := make(chan struct{})
	go func() { result <- w.serve(session, prepared, retire) }()
	for {
		changed := p.store.Changed()
		catalog, _ := p.store.Current()
		if !slices.ContainsFunc(catalog.Body.Models, prepared.model.SameAssignment) {
			close(retire)
			<-result
			return nil
		}
		select {
		case err := <-result:
			if err == nil && ctx.Err() == nil {
				return fmt.Errorf("stage listener stopped")
			}
			return err
		case <-ctx.Done():
			stop()
			<-result
			return ctx.Err()
		case <-changed:
		}
	}
}
