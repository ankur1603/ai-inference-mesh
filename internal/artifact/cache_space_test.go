package artifact

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ai-inference-mesh/internal/filelock"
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
		available, err := fitCache(root, 10, 25, stage, func(digest string, remove func() error) (bool, error) {
			if digest != obsolete {
				return false, nil
			}
			return true, remove()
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
	available, err := fitCacheExcluding(root, 18, 26, true, nil, current)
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

func TestRollingCacheReclaimsLeastRecentlyUsedModelAsAGroup(t *testing.T) {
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
		want := old
		if pinOld {
			pin, err := PinStage(t.Context(), stale)
			if err != nil {
				t.Fatal(err)
			}
			defer pin.Close()
			want = recent
		}
		var removed string
		if _, err := fitCache(root, 10, 30, true, func(digest string, remove func() error) (bool, error) {
			removed = digest
			return true, remove()
		}); err != nil || removed != want {
			t.Fatalf("pinOld=%v removed %q want %q: %v", pinOld, removed, want, err)
		}
		if StageEvicted(root, old, 0) == pinOld || StageEvicted(root, old, 1) == pinOld ||
			StageEvicted(root, recent, 0) != pinOld {
			t.Fatalf("pinOld=%v eviction split a model or missed its durable marker", pinOld)
		}
	}
}

func TestTrimStageCacheSkipsActiveInstall(t *testing.T) {
	root := t.TempDir()
	digest := strings.Repeat("a", 64)
	stage := filepath.Join(root, digest+"-"+stageDir(0))
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "weights"), make([]byte, 10), 0600); err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(filepath.Join(root, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := filelock.Acquire(t.Context(), lock); err != nil {
		lock.Close()
		t.Fatal(err)
	}
	policy := func(_ string, remove func() error) (bool, error) { return true, remove() }
	if err := TrimStageCache(root, 5, policy); err != nil || StageEvicted(root, digest, 0) {
		lock.Close()
		t.Fatalf("trim modified a busy cache: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := TrimStageCache(root, 5, policy); err != nil || !StageEvicted(root, digest, 0) {
		t.Fatalf("trim did not reclaim an idle over-budget cache: %v", err)
	}
}
