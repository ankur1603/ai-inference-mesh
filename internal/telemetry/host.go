package telemetry

import (
	"context"
	"time"
)

type cpuCounters struct {
	total uint64
	idle  uint64
}

// SampleHost records whole-machine utilization. Run it on one daemon per Mac.
func (rt *Runtime) SampleHost(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	previous, previousOK := hostCPU()
	rt.infra.hostAvailable.WithLabelValues("cpu").Set(0)
	for {
		gpu, gpuOK := hostGPU(ctx)
		rt.hostSample("gpu", gpu, gpuOK)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		current, currentOK := hostCPU()
		ratio, ok := cpuRatio(previous, current)
		rt.hostSample("cpu", ratio, previousOK && currentOK && ok)
		previous, previousOK = current, currentOK
	}
}

func cpuRatio(previous, current cpuCounters) (float64, bool) {
	if current.total <= previous.total || current.idle < previous.idle {
		return 0, false
	}
	total, idle := current.total-previous.total, current.idle-previous.idle
	if idle > total {
		return 0, false
	}
	return float64(total-idle) / float64(total), true
}

func (rt *Runtime) hostSample(resource string, usage float64, ok bool) {
	if !ok {
		rt.infra.hostUsage.DeleteLabelValues(resource)
		rt.infra.hostAvailable.WithLabelValues(resource).Set(0)
		return
	}
	rt.infra.hostUsage.WithLabelValues(resource).Set(usage)
	rt.infra.hostAvailable.WithLabelValues(resource).Set(1)
}
