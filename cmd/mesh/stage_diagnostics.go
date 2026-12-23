package main

import (
	"context"
	"errors"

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
	switch {
	case errors.As(err, &capacity):
		decision.Reason = "insufficient_memory"
		decision.RequiredBytes, decision.AvailableBytes = capacity.Required, capacity.Available
	case errors.Is(err, artifact.ErrCacheFull):
		decision.Reason = "cache_budget"
	}
	stageDecision(ctx, stage, decision)
}
