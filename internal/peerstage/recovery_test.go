package peerstage

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/quic-go/quic-go"
	"ai-inference-mesh/internal/inference"
)

func TestRecoverySkipsReportedPeerAndPrefersHealthyRoute(t *testing.T) {
	p := &route{links: make([]*link, 3), addresses: []string{"A", "B", "C"}}
	recovery := p.recovery(context.Background(), &failedStage{rank: 1, cause: errors.New("connection lost")})
	for _, test := range []struct {
		rank            int
		available, want []string
	}{
		{0, []string{"A2", "A"}, []string{"A", "A2"}},
		{1, []string{"B", "B2", "B3"}, []string{"B2", "B3"}},
		{1, []string{"B"}, nil},
		{2, []string{"C2", "C"}, []string{"C", "C2"}},
		{2, []string{"C2"}, []string{"C2"}},
	} {
		if got := recovery.candidates(test.rank, test.available); !slices.Equal(got, test.want) {
			t.Errorf("rank %d candidates = %v, want %v", test.rank, got, test.want)
		}
	}
}

func TestAmbiguousRecoveryKeepsCandidateOrder(t *testing.T) {
	p := &route{links: make([]*link, 3), addresses: []string{"A", "B", "C"}}
	recovery := p.recovery(context.Background(), errors.New("stage operation failed"))
	addresses := []string{"B2", "B"}
	if got := recovery.candidates(1, addresses); !slices.Equal(got, addresses) {
		t.Fatalf("candidates = %v, want original order %v", got, addresses)
	}
}

func TestDownstreamFailureOnlyAttributesTransportOrForwardedReports(t *testing.T) {
	s := stageServer{info: stageInfo{Rank: 0, Stages: 4}}
	ordinary := errors.New("worker processing failed")
	for _, test := range []struct {
		name  string
		frame frame
		err   error
		rank  int
	}{
		{name: "direct hard transport failure", err: &quic.ApplicationError{Remote: true}, rank: 1},
		{name: "next stage reports busy", frame: frame{Kind: "busy"}, err: inference.ErrBusy, rank: 1},
		{name: "later stage reports busy", frame: frame{Kind: "busy", FailedRank: new(3)}, err: inference.ErrBusy, rank: 3},
		{name: "relayed downstream failure", frame: frame{Kind: "error", FailedRank: new(3)}, err: ordinary, rank: 3},
		{name: "source cannot blame itself", frame: frame{Kind: "error", FailedRank: new(1)}, err: ordinary, rank: -1},
		{name: "rank outside route", frame: frame{Kind: "error", FailedRank: new(4)}, err: ordinary, rank: -1},
		{name: "stream cancellation is ambiguous", err: &quic.StreamError{Remote: true}, rank: -1},
		{name: "worker error is ambiguous", err: ordinary, rank: -1},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := s.downstreamFailure(context.Background(), nil, test.frame, test.err)
			var failure *failedStage
			if test.rank < 0 {
				if errors.As(err, &failure) {
					t.Fatalf("unexpected attribution: %v", err)
				}
			} else if !errors.As(err, &failure) || failure.rank != test.rank {
				t.Fatalf("expected stage %d attribution, got %v", test.rank, err)
			}
		})
	}
}
