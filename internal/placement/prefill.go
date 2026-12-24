package placement

import (
	"sync"
	"time"
)

// PrefillCost is an optional hint for a single immutable Hub revision.
// Handoff includes downstream backpressure. It is not a bandwidth measurement.
type PrefillCost struct {
	Revision  string `json:"revision"`
	LayerNS   int64  `json:"layer_ns_per_token"`
	HandoffNS int64  `json:"handoff_ns_per_token,omitempty"`
}

func (c PrefillCost) Matches(revision string) bool {
	return len(revision) == 40 && revision == c.Revision && c.LayerNS > 0 && c.LayerNS <= 1e9 && c.HandoffNS >= 0 && c.HandoffNS <= 1e9
}

// PrefillHistory keeps only the latest revision, without prompt data.
type PrefillHistory struct {
	mu    sync.Mutex
	cost  PrefillCost
	count int
	last  time.Time
}

func (h *PrefillHistory) Observe(revision string, layers, tokens int, compute, handoff time.Duration) {
	if layers < 1 || layers > 4096 || tokens < 1 || tokens > 2048 || handoff < 0 {
		return
	}
	sample := PrefillCost{revision, int64(compute) / int64(layers*tokens), int64(handoff) / int64(tokens)}
	if !sample.Matches(revision) {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cost.Revision != revision || time.Since(h.last) > 15*time.Minute {
		h.cost = sample
		h.count = 1
	} else {
		h.cost.LayerNS = (3*h.cost.LayerNS + sample.LayerNS) / 4
		h.cost.HandoffNS = (3*h.cost.HandoffNS + sample.HandoffNS) / 4
		h.count++
	}
	h.last = time.Now()
}

func (h *PrefillHistory) Snapshot() *PrefillCost {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.count < 3 || time.Since(h.last) > 15*time.Minute {
		return nil
	}
	c := h.cost
	return &c
}
