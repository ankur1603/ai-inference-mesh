package peerstage

import (
	"context"
	"errors"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"

	"ai-inference-mesh/internal/telemetry"
)

const alternateTimeout = 3 * time.Second
const maxAlternates = 8

// findNext lets the previous stage resolve the next rank from its own discovery
// view. The caller cannot supply addresses for this peer to probe.
func (s *stageServer) findNext(ctx context.Context, stream stageStream, request frame) error {
	if request.Model != s.info.Model || request.Bundle != s.info.Bundle || request.Stage == nil ||
		request.Stage.Rank != s.info.Rank || request.Stage.Stages != s.info.Stages || s.info.Rank >= s.info.Stages-1 {
		return errors.New("alternate lookup does not match this stage")
	}
	var alternates []string
	if s.lookup != nil {
		lookup := s.nextLookup.DoChan("next", func() (any, error) {
			queryCtx, cancel := context.WithTimeout(s.lifetime, alternateTimeout-250*time.Millisecond)
			defer cancel()
			return s.availableNext(queryCtx)
		})
		select {
		case <-ctx.Done():
			return ctx.Err()
		case result := <-lookup:
			if result.Err != nil {
				return result.Err
			}
			alternates = result.Val.([]string)
		}
	}
	_ = stream.SetWriteDeadline(time.Now().Add(time.Second))
	return writeFrame(stream, frame{Kind: "next_candidates", Alternates: alternates}, nil)
}

func (s *stageServer) availableNext(ctx context.Context) ([]string, error) {
	rank := s.info.Rank + 1
	lookupCtx, cancel := context.WithTimeout(ctx, time.Second)
	addresses, err := s.lookup(lookupCtx, s.info.Model, s.info.Bundle, rank)
	cancel()
	if err != nil {
		return nil, err
	}
	addresses = addresses[:min(len(addresses), maxAlternates)]
	available := make([]string, len(addresses))
	query := StatusQuery{Model: s.info.Model, Bundle: s.info.Bundle, Stages: s.info.Stages}
	var probes errgroup.Group
	probes.SetLimit(maxAlternates)
	for i, address := range addresses {
		probes.Go(func() error {
			peer := probePeer(ctx, s.credentials, query, rank, address, false)
			if peer.State == readyState && compatibleStage(s.info.Model, s.info, peer.stage, rank, s.info.Stages, s.info.End) {
				available[i] = address
			}
			return nil
		})
	}
	_ = probes.Wait()
	return slices.DeleteFunc(available, func(address string) bool { return address == "" }), nil
}

func (r *Router) findAlternates(ctx context.Context, candidates [][]string, rank int) []string {
	if r.bundle == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, alternateTimeout)
	defer cancel()
	var upstreams []string
	if rank > 0 {
		upstreams = candidates[rank-1]
	}
	request := frame{Kind: "find_next", Model: r.model, Bundle: r.bundle,
		Stage: &stageInfo{Rank: rank - 1, Stages: len(candidates)}}
	answered := false
	for _, address := range upstreams[:min(len(upstreams), 2)] {
		peer, err := r.credentials.connect(ctx, address, "redirect")
		if err != nil {
			continue
		}
		deadline, _ := ctx.Deadline()
		_ = peer.stream.SetDeadline(deadline)
		var reply frame
		if err = writeFrame(peer.stream, request, nil); err == nil {
			reply, _, err = readFrameBounds(peer.stream, controlHeader, 0)
		}
		peer.close()
		if err != nil || reply.Kind != "next_candidates" || len(reply.Alternates) > maxAlternates {
			continue
		}
		answered = true
		if len(reply.Alternates) > 0 {
			telemetry.Event(ctx, "route.alternates_found", telemetry.Int("rank", rank),
				telemetry.String("upstream", address), telemetry.Int("candidates", len(reply.Alternates)))
			return reply.Alternates
		}
	}
	if !answered && r.refresh != nil && ctx.Err() == nil {
		addresses, err := r.refresh(ctx, r.model, r.bundle, rank)
		if err == nil {
			return addresses[:min(len(addresses), maxAlternates)]
		}
	}
	return nil
}
