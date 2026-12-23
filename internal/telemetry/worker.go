package telemetry

import (
	"context"
	"sync"
	"time"
)

// WorkerSample travels only on the private Python IPC socket.
type WorkerSample struct {
	KVBytes   int64 `json:"kv_bytes"`
	Execution int64 `json:"execution_ns"`
	Input     int64 `json:"tensor_input_ns"`
	Output    int64 `json:"tensor_output_ns"`
}

type workerPhase struct {
	ipc, downstream, execution, input, output time.Duration
	calls, bytes, rawBytes                    int
}

// PrefillTransfer summarizes the wait for downstream acknowledgements.
// It includes downstream processing as well as sending activations.
type PrefillTransfer struct {
	Bytes  int   `json:"bytes"`
	WaitMS int64 `json:"wait_ms"`
}

// WorkerStats aggregates stage activity. One summary per phase avoids trace
// spans and log entries for every decode token.
type WorkerStats struct {
	ctx    context.Context
	model  string
	bundle string
	rank   int
	mu     sync.Mutex
	phases map[string]workerPhase
	closed bool
	liveKV int64
	peakKV int64
}

func StageStats(ctx context.Context, model, bundle string, rank int) *WorkerStats {
	if runtimeFrom(ctx) == nil {
		return nil
	}
	return &WorkerStats{ctx: ctx, model: model, bundle: bundle, rank: rank, phases: make(map[string]workerPhase)}
}

func (stats *WorkerStats) PrefillTransfer() *PrefillTransfer {
	if stats == nil {
		return nil
	}
	stats.mu.Lock()
	defer stats.mu.Unlock()
	prefill := stats.phases["prefill"]
	wait := prefill.downstream.Milliseconds()
	if prefill.bytes <= 0 || wait <= 0 {
		return nil
	}
	return &PrefillTransfer{Bytes: prefill.bytes, WaitMS: wait}
}

func (stats *WorkerStats) IPC(phase string, elapsed time.Duration) {
	if stats == nil {
		return
	}
	stats.mu.Lock()
	defer stats.mu.Unlock()
	if stats.closed {
		return
	}
	totals := stats.phases[phase]
	totals.ipc += elapsed
	totals.calls++
	stats.phases[phase] = totals
}

func (stats *WorkerStats) Downstream(phase string, elapsed time.Duration, bytes, rawBytes int) {
	if stats == nil {
		return
	}
	stats.mu.Lock()
	defer stats.mu.Unlock()
	if stats.closed {
		return
	}
	totals := stats.phases[phase]
	totals.downstream += elapsed
	totals.bytes += bytes
	totals.rawBytes += rawBytes
	stats.phases[phase] = totals
}

func (stats *WorkerStats) Sample(phase string, sample *WorkerSample) {
	if stats == nil || sample == nil {
		return
	}
	stats.mu.Lock()
	defer stats.mu.Unlock()
	if stats.closed {
		return
	}
	totals := stats.phases[phase]
	totals.execution += time.Duration(max(0, sample.Execution))
	totals.input += time.Duration(max(0, sample.Input))
	totals.output += time.Duration(max(0, sample.Output))
	stats.phases[phase] = totals
	if sample.KVBytes < 0 {
		return
	}
	runtimeFrom(stats.ctx).updateWorkerKV(sample.KVBytes - stats.liveKV)
	stats.liveKV = sample.KVBytes
	stats.peakKV = max(stats.peakKV, sample.KVBytes)
}

func (rt *Runtime) updateWorkerKV(delta int64) {
	rt.kvMu.Lock()
	defer rt.kvMu.Unlock()
	rt.kvLiveBytes += delta
	rt.infra.kvLive.Set(float64(rt.kvLiveBytes))
	if rt.kvLiveBytes > rt.kvPeakBytes {
		rt.kvPeakBytes = rt.kvLiveBytes
		rt.infra.kvPeak.Set(float64(rt.kvPeakBytes))
	}
}

func (stats *WorkerStats) Report(err error) {
	if stats == nil {
		return
	}
	stats.mu.Lock()
	defer stats.mu.Unlock()
	if stats.closed {
		return
	}
	stats.closed = true
	rt := runtimeFrom(stats.ctx)
	rt.updateWorkerKV(-stats.liveKV)
	stats.liveKV = 0
	state := outcome(err)
	for phase, totals := range stats.phases {
		rt.latency.WithLabelValues("worker.ipc."+phase, state).Observe(totals.ipc.Seconds())
		for operation, elapsed := range map[string]time.Duration{
			"worker.compute.": totals.execution, "worker.tensor_input.": totals.input, "worker.tensor_output.": totals.output,
		} {
			if elapsed > 0 {
				rt.latency.WithLabelValues(operation+phase, state).Observe(elapsed.Seconds())
			}
		}
		if totals.bytes != 0 {
			rt.latency.WithLabelValues("worker.downstream."+phase, state).Observe(totals.downstream.Seconds())
			Payload(stats.ctx, "worker.activation."+phase, totals.bytes)
			Payload(stats.ctx, "worker.activation_raw."+phase, totals.rawBytes)
		}
		Event(stats.ctx, "worker.phase", String("model", stats.model), String("bundle", stats.bundle), Int("rank", stats.rank), String("phase", phase), Int("calls", totals.calls),
			Int("ipc_ms", int(totals.ipc.Milliseconds())),
			Int("downstream_wait_ms", int(totals.downstream.Milliseconds())), Int("activation_bytes", totals.bytes),
			Int("activation_f32_bytes", totals.rawBytes),
			Int("execution_ms", int(totals.execution.Milliseconds())), Int("tensor_input_ns", int(totals.input)),
			Int("tensor_output_ns", int(totals.output)), Int("peak_kv_bytes", int(stats.peakKV)))
	}
}
