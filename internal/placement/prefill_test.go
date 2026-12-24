package placement

import (
	"strings"
	"testing"
	"time"
)

func TestPrefillHistory(t *testing.T) {
	rev := strings.Repeat("a", 40)
	var h PrefillHistory
	for range 2 {
		h.Observe(rev, 4, 2048, 8192*time.Microsecond, 2048*time.Microsecond)
	}
	if h.Snapshot() != nil {
		t.Fatal("premature measurement")
	}
	h.Observe(rev, 4, 2048, 8192*time.Microsecond, 2048*time.Microsecond)
	snap := h.Snapshot()
	if snap == nil || snap.LayerNS != 1000 || snap.HandoffNS != 1000 || !snap.Matches(rev) {
		t.Fatal(snap)
	}
	h.last = time.Now().Add(-16 * time.Minute)
	if h.Snapshot() != nil {
		t.Fatal("stale measurement")
	}
	h.Observe(strings.Repeat("b", 40), 4, 2048, time.Second, 0)
	if h.Snapshot() != nil || snap.Revision != rev {
		t.Fatal("mixed revisions")
	}
}
