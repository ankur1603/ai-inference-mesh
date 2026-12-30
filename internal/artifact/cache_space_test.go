package artifact

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCacheEvictsOnlyEligibleArtifacts(t *testing.T) {
	for _, stage := range []bool{false, true} {
		root := t.TempDir()
		pinned, obsolete := strings.Repeat("12", 32), strings.Repeat("34", 32)
		put := func(digest string) string {
			t.Helper()
			entry := filepath.Join(root, digest+".gguf")
			payload := entry
			if stage {
				entry = filepath.Join(root, digest+"-stage-000")
				if err := os.Mkdir(entry, 0700); err != nil {
					t.Fatal(err)
				}
				payload = filepath.Join(entry, "weights")
			}
			if err := os.WriteFile(payload, []byte("1234567890"), 0600); err != nil {
				t.Fatal(err)
			}
			return entry
		}
		keep, remove := put(pinned), put(obsolete)
		other := filepath.Join(root, "library.txt")
		if err := os.WriteFile(other, []byte("abc"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := fitCache(root, 10, 25, stage, nil); !errors.Is(err, ErrCacheFull) {
			t.Fatalf("expected a full cache, got %v", err)
		}
		available, err := fitCache(root, 10, 25, stage, func(digest string, rank int) bool {
			return digest == obsolete
		})
		if err != nil || available != 12 {
			t.Fatalf("available: %d, error: %v", available, err)
		}
		if _, err := os.Stat(remove); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("obsolete entry was retained: %v", err)
		}
		for _, path := range []string{keep, other} {
			if _, err := os.Stat(path); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestCacheCountsCheckpointsAndKeepsTheStageBeingResumed(t *testing.T) {
	root := t.TempDir()
	current := resumePrefix + strings.Repeat("a", 64) + "-stage-000"
	obsolete := resumePrefix + strings.Repeat("b", 64) + "-stage-000"
	unowned := resumePrefix + "note"
	for _, name := range []string{current, obsolete, unowned} {
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "partial"), make([]byte, 8), 0600); err != nil {
			t.Fatal(err)
		}
	}
	available, err := fitCacheExcluding(root, 18, 26, true, nil, current, nil)
	if err != nil || available != 18 {
		t.Fatalf("resume budget = %d, err = %v", available, err)
	}
	if _, err := os.Stat(filepath.Join(root, obsolete)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("obsolete checkpoint was retained: %v", err)
	}
	for _, name := range []string{current, unowned} {
		if _, err := os.Stat(filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRollingCacheReclaimsOnlyLeastRecentlyUsedEligibleStage(t *testing.T) {
	old, recent := strings.Repeat("b", 64), strings.Repeat("a", 64)
	for _, pinOld := range []bool{false, true} {
		root := t.TempDir()
		put := func(digest string, rank int, at time.Time) string {
			t.Helper()
			dir := filepath.Join(root, digest+"-"+stageDir(rank))
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "weights"), make([]byte, 10), 0600); err != nil {
				t.Fatal(err)
			}
			if err := TouchStage(dir); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(filepath.Join(dir, stageLastUsed), at, at); err != nil {
				t.Fatal(err)
			}
			return dir
		}
		stale := put(old, 0, time.Now().Add(-2*time.Hour))
		put(old, 1, time.Now().Add(-time.Hour))
		put(recent, 0, time.Now())
		if pinOld {
			pin, err := PinStage(t.Context(), stale)
			if err != nil {
				t.Fatal(err)
			}
			defer pin.Close()
		}
		if _, err := fitCache(root, 10, 30, true, allowManaged); err != nil {
			t.Fatal(err)
		}
		if StageEvicted(root, old, 0) == pinOld || StageEvicted(root, old, 1) != pinOld || StageEvicted(root, recent, 0) {
			t.Fatalf("wrong stage evicted with oldest pinned=%v", pinOld)
		}
	}
}

func TestDownloadEvictionPreflight(t *testing.T) {
	root := t.TempDir()
	key := strings.Repeat("a", 64)
	for rank := range 3 {
		dir := filepath.Join(root, key+"-"+stageDir(rank))
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "weights"), make([]byte, 10), 0600); err != nil {
			t.Fatal(err)
		}
		at := time.Unix(int64(100-rank), 0)
		if err := os.Chtimes(dir, at, at); err != nil {
			t.Fatal(err)
		}
	}
	// New stage, same model, but there is room and no coverage conflict.
	incoming := &incomingStage{key: key, rank: 3, count: 5}
	fit := func(bytes int64, policy CachePolicy) error {
		_, err := fitCacheExcluding(root, bytes, 40, true, policy, "", incoming)
		return err
	}
	if err := fit(10, allowManaged); err != nil {
		t.Fatal(err)
	}
	incoming.count = 4
	// Even when a sibling must go for coverage, an impossible transfer must
	// not consume any of the available cached stages.
	if err := fit(40, func(_ string, rank int) bool { return rank != 0 }); !errors.Is(err, ErrCacheFull) {
		t.Fatalf("got %v", err)
	}
	for rank := range 3 {
		if StageEvicted(root, key, rank) {
			t.Fatalf("premature eviction %d", rank)
		}
	}
	if err := fit(10, allowManaged); err != nil {
		t.Fatal(err)
	}
	if !StageEvicted(root, key, 2) || StageEvicted(root, key, 1) || StageEvicted(root, key, 0) {
		t.Fatal("coverage must evict only the oldest sibling")
	}
	incoming.key = strings.Repeat("b", 64)
	if err := fit(31, allowManaged); err != nil {
		t.Fatal(err)
	}
	if !StageEvicted(root, key, 0) || !StageEvicted(root, key, 1) {
		t.Fatal("download needed both remaining stages")
	}
}

func TestRecentSessionChangesEvictionOrder(t *testing.T) {
	root := t.TempDir()
	key := strings.Repeat("f", 64)
	now := time.Now()
	for rank := range 2 {
		dir := filepath.Join(root, key+"-"+stageDir(rank))
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "weights"), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := TouchStage(dir); err != nil {
			t.Fatal(err)
		}
		at := now.Add(time.Duration(rank-2) * 10 * time.Second)
		if err := os.Chtimes(filepath.Join(dir, stageLastUsed), at, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := TouchStage(filepath.Join(root, key+"-"+stageDir(0))); err != nil {
		t.Fatal(err)
	}
	if _, err := fitCache(root, 4, 8, true, allowManaged); err != nil {
		t.Fatal(err)
	}
	if StageEvicted(root, key, 0) || !StageEvicted(root, key, 1) {
		t.Fatal("recent session did not promote stage 0")
	}
}
