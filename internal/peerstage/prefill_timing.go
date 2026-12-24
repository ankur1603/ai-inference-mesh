package peerstage

import (
	"context"
	"time"
)

type prefillTimingKey struct{}
type PrefillObserver func(layers, tokens int, compute, handoff time.Duration)

// WithPrefillObserver attaches a local observer to the stage lifetime.
func WithPrefillObserver(ctx context.Context, observer PrefillObserver) context.Context {
	return context.WithValue(ctx, prefillTimingKey{}, observer)
}

func (s *stageServer) prefillObserver(pipeline bool, count int) PrefillObserver {
	if !pipeline || count != maxChunk || s.lifetime == nil {
		return nil
	}
	observer, _ := s.lifetime.Value(prefillTimingKey{}).(PrefillObserver)
	return observer
}
