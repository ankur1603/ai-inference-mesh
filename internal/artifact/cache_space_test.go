package artifact

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
