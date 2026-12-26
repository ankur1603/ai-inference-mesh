package main

import (
	"context"
	"errors"
	"slices"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/peerstage"
)

func (s *stageSupervisor) handoffStage(ctx, lifetime context.Context, command cluster.StageHandoff) error {
	catalog, _ := s.plan.store.Current()
	id := discovery.Stage{Model: command.Model, Bundle: command.Bundle, Rank: command.Rank}
	stage := s.active[id]
	if ctx.Err() != nil || catalog.Body.Revision != command.Revision || stage == nil || stage.draining || stage.reg.Drain == nil ||
		s.control.snapshot().Paused || command.Replacement == s.plan.node.ID() ||
		!slices.ContainsFunc(catalog.Body.Models, stage.prepared.model.SameAssignment) {
		return errors.New("stage handoff no longer matches the live catalog and worker")
	}
	claim, err := s.plan.node.BeginStageClaim(lifetime, id)
	if err != nil {
		return err
	}
	defer func() {
		if stage.idleLock != claim {
			claim.Release()
		}
	}()
	if !claim.ConfirmWithin(ctx) {
		return errors.New("could not reserve the stage handoff")
	}
	address, err := s.plan.node.FindStageOnPeer(ctx, id, command.Replacement)
	query := peerstage.StatusQuery{Model: id.Model, Bundle: id.Bundle, Stages: stage.prepared.model.Stages}
	if err != nil || !peerstage.ReplacementReady(ctx, s.worker.creds, query, id.Rank, address, command.Replacement) {
		return errors.New("replacement is not accepting stage sessions")
	}
	current, _ := s.plan.store.Current()
	if ctx.Err() != nil || current.Body.Revision != command.Revision || s.control.snapshot().Paused {
		return errors.New("worker state changed during stage handoff")
	}
	delete(s.wanted, id)
	delete(s.cacheOnly, id)
	s.handedOff[id] = true
	stage.cooling = true
	stage.idleLock = claim
	s.drain(ctx, stage, "replacement_ready")
	return nil
}
