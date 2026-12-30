package telemetry

import (
	"context"
	"strconv"
	"time"
)

// StageCoverage is an aggregate rank observation from the local requester.
type StageCoverage struct {
	Rank  int
	State string
}

const coverageSeriesLimit = 512

// ObserveCoverage records completed status checks without initiating additional probes.
func ObserveCoverage(ctx context.Context, model string, stages []StageCoverage) {
	rt := runtimeFrom(ctx)
	if rt == nil || model == "" {
		return
	}
	now := time.Now()
	rt.coverageMu.Lock()
	defer rt.coverageMu.Unlock()
	for key, seen := range rt.coverageSeen {
		if now.Sub(seen) > 5*time.Minute {
			rt.coverageState.DeleteLabelValues(key[:]...)
			rt.coverageTimestamp.DeleteLabelValues(key[:]...)
			delete(rt.coverageSeen, key)
		}
	}
	for _, stage := range stages {
		key := [2]string{model, strconv.Itoa(stage.Rank)}
		if _, exists := rt.coverageSeen[key]; !exists && len(rt.coverageSeen) >= coverageSeriesLimit {
			continue
		}
		var value float64
		switch stage.State {
		case "Ready":
			value = 4
		case "Busy":
			value = 3
		case "Cached · cold", "Download required":
			value = 2
		case "No providers found", "No compatible peer reachable":
			value = 1
		}
		rt.coverageState.WithLabelValues(key[:]...).Set(value)
		rt.coverageTimestamp.WithLabelValues(key[:]...).Set(float64(now.Unix()))
		rt.coverageSeen[key] = now
	}
}

// PublishStage tracks the local discovery registration, independently of
// requester checks. Stop reporting as soon as the registration is withdrawn.
func PublishStage(ctx context.Context, model, bundle string, rank int) func() {
	rt := runtimeFrom(ctx)
	if rt == nil {
		return func() {}
	}
	labels := []string{model, strconv.Itoa(rank), bundle}
	rt.publishedStages.WithLabelValues(labels...).Set(1)
	return func() { rt.publishedStages.DeleteLabelValues(labels...) }
}
