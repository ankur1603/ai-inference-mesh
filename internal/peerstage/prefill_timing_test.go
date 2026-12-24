package peerstage

import (
	"testing"
	"time"
)

func TestPrefillObserverOnlyTimesFullPipelineChunks(t *testing.T) {
	s := stageServer{lifetime: WithPrefillObserver(t.Context(), func(int, int, time.Duration, time.Duration) {})}
	if s.prefillObserver(true, maxChunk) == nil || s.prefillObserver(false, maxChunk) != nil || s.prefillObserver(true, 1) != nil {
		t.Fatal("mixed incomparable prefill samples")
	}
}
