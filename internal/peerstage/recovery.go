package peerstage

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"ai-inference-mesh/internal/inference"
	"ai-inference-mesh/internal/telemetry"
	"github.com/quic-go/quic-go"
)

type failedStage struct {
	rank  int
	cause error
}

func (f *failedStage) Error() string {
	var overflow *inference.ContextLengthError
	if errors.Is(f.cause, inference.ErrContextCapacity) || errors.As(f.cause, &overflow) {
		return fmt.Sprintf("stage %d rejected context admission: %v", f.rank, f.cause)
	}
	return fmt.Sprintf("stage %d connection lost: %v", f.rank, f.cause)
}
func (f *failedStage) Unwrap() error { return f.cause }

func reportedFailedRank(reply frame, reporter, stages int) (int, bool) {
	if (reply.Kind != "error" && reply.Kind != "busy") || reply.FailedRank == nil {
		return 0, false
	}
	rank := *reply.FailedRank
	return rank, rank > reporter && rank < stages
}

func (l *link) disconnected() bool {
	return l != nil && l.conn != nil && l.conn.Context().Err() != nil
}

func connectionFailed(err error) bool {
	var app *quic.ApplicationError
	var transport *quic.TransportError
	var reset *quic.StatelessResetError
	var idle *quic.IdleTimeoutError
	var handshake *quic.HandshakeTimeoutError
	return errors.As(err, &app) || errors.As(err, &transport) || errors.As(err, &reset) ||
		errors.As(err, &idle) || errors.As(err, &handshake)
}

func stageTransportFailure(rank int, err error) error {
	if err != nil && (connectionFailed(err) || errors.Is(err, inference.ErrBusy)) {
		return &failedStage{rank: rank, cause: err}
	}
	return err
}

func (s *stageServer) downstreamFailure(ctx context.Context, downstream *link, reply frame, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if rank, ok := reportedFailedRank(reply, s.info.Rank+1, s.info.Stages); ok {
		return &failedStage{rank: rank, cause: err}
	}
	if downstream.disconnected() || connectionFailed(err) || errors.Is(err, inference.ErrBusy) {
		return &failedStage{rank: s.info.Rank + 1, cause: err}
	}
	return err
}

type routeRecovery struct {
	previous    *route
	excluded    map[string]bool
	refreshRank int
	lookedUp    bool
	alternates  []string
}

func (p *route) recovery(ctx context.Context, cause error) *routeRecovery {
	recovery := &routeRecovery{previous: p, excluded: make(map[string]bool), refreshRank: -1}
	var failure *failedStage
	if errors.As(cause, &failure) {
		recovery.refreshRank = failure.rank
	}
	for rank, peer := range p.links {
		if peer.disconnected() || (failure != nil && failure.rank == rank) {
			address := p.addresses[rank]
			recovery.excluded[address] = true
			telemetry.Event(ctx, "route.peer_skipped", telemetry.Int("rank", rank), telemetry.String("peer", address))
		}
	}
	return recovery
}

func (r *routeRecovery) candidates(rank int, addresses []string) []string {
	// When the failure is ambiguous, preserve the ordinary candidate order.
	if len(r.excluded) == 0 {
		return addresses
	}
	previous := r.previous.addresses[rank]
	selected := make([]string, 0, len(addresses))
	if !r.excluded[previous] && slices.Contains(addresses, previous) {
		selected = append(selected, previous)
	}
	for _, address := range addresses {
		if address != previous && !r.excluded[address] {
			selected = append(selected, address)
		}
	}
	return selected
}
