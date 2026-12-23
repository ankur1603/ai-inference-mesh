package telemetry

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestHostRatios(t *testing.T) {
	usage, ok := cpuRatio(cpuCounters{total: 100, idle: 60}, cpuCounters{total: 200, idle: 90})
	if !ok || usage != .7 {
		t.Fatalf("CPU fraction = %v, %v", usage, ok)
	}
	if _, ok := cpuRatio(cpuCounters{total: 200, idle: 90}, cpuCounters{total: 100, idle: 60}); ok {
		t.Fatal("counter reset should produce an unavailable sample")
	}
	gpu, ok := gpuRatio([]byte(`{"Device Utilization %"=37,"Renderer Utilization %"=98} {"Device Utilization %"=99}`))
	if !ok || gpu != .99 {
		t.Fatalf("GPU fraction = %v, %v", gpu, ok)
	}
	if _, ok := gpuRatio([]byte(`"Renderer Utilization %"=98`)); ok {
		t.Fatal("missing device sample should be unavailable")
	}
}

func TestWorkerKVAllocationClearsAtRelease(t *testing.T) {
	observability := newRuntime(io.Discard)
	defer observability.Close()
	ctx := observability.Context(context.Background())
	stats := StageStats(ctx, "model", "bundle", 0)
	stats.Sample("prefill", &WorkerSample{KVBytes: 256, Execution: int64(time.Millisecond)})
	stats.Sample("decode", &WorkerSample{KVBytes: 512, Input: 1})
	if active, peak := testutil.ToFloat64(observability.infra.kvLive), testutil.ToFloat64(observability.infra.kvPeak); active != 512 || peak != 512 {
		t.Fatalf("active = %v, peak = %v", active, peak)
	}
	stats.Report(nil)
	stats.Sample("decode", &WorkerSample{KVBytes: 1024})
	if active, peak := testutil.ToFloat64(observability.infra.kvLive), testutil.ToFloat64(observability.infra.kvPeak); active != 0 || peak != 512 {
		t.Fatalf("after release, active = %v, peak = %v", active, peak)
	}
}

func TestWorkerKVAllocationSumsConcurrentSessions(t *testing.T) {
	rt := newRuntime(io.Discard)
	defer rt.Close()
	ctx := rt.Context(context.Background())
	first, second := StageStats(ctx, "model", "bundle", 0), StageStats(ctx, "model", "bundle", 1)
	first.Sample("prefill", &WorkerSample{KVBytes: 128})
	second.Sample("prefill", &WorkerSample{KVBytes: 512})
	first.Report(nil)
	first.Report(nil)
	if active, peak := testutil.ToFloat64(rt.infra.kvLive), testutil.ToFloat64(rt.infra.kvPeak); active != 512 || peak != 640 {
		t.Fatalf("one active session: active = %v, peak = %v", active, peak)
	}
}
