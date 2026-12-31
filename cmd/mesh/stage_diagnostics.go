package main

import (
	"context"
	"errors"
	"strconv"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/placement"
	"ai-inference-mesh/internal/telemetry"
)

func stageDecision(ctx context.Context, stage discovery.Stage, decision telemetry.StageDecision) {
	decision.Model, decision.Bundle, decision.Rank = stage.Model, stage.Bundle, stage.Rank
	telemetry.RecordStageDecision(ctx, decision)
}

func stageFailure(ctx context.Context, stage discovery.Stage, fallback string, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	decision := telemetry.StageDecision{Action: "failed", Reason: fallback}
	var capacity *placement.CapacityError
	var conflict *artifact.StageCoverageError
	switch {
	case errors.As(err, &capacity):
		decision.Reason = "insufficient_memory"
		decision.RequiredBytes, decision.AvailableBytes = capacity.Required, capacity.Available
	case errors.As(err, &conflict):
		decision.Reason = "cache_conflict"
		decision.ConflictStage = strconv.Itoa(conflict.Rank)
	case errors.Is(err, artifact.ErrStageCoverage):
		decision.Reason = "cache_conflict"
	case errors.Is(err, artifact.ErrCacheFull):
		decision.Reason = "cache_budget"
	}
	stageDecision(ctx, stage, decision)
}
