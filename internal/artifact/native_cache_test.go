package artifact

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeQ8CacheRespectsDiskAndReusesVerifiedOutput(t *testing.T) {
	cache := t.TempDir()
	root := filepath.Join(cache, strings.Repeat("a", 64)+"-stage-000")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	const outputBytes = 256
	const estimateBytes = outputBytes + 64
	built := 0
	estimate := func(string) (int64, error) { return estimateBytes, nil }
	convert := func(path string, limit int64) error {
		built++
		if limit != estimateBytes {
			t.Fatalf("unexpected conversion limit: %d", limit)
		}
		return os.WriteFile(path, []byte("GGUF"+strings.Repeat("q", outputBytes-4)), 0600)
	}
	if _, _, err := EnsureNativeQ8(t.Context(), root, 0, estimateBytes-1, estimate, convert); !errors.Is(err, ErrCacheFull) || built != 0 {
		t.Fatalf("started conversion without disk capacity: %d, %v", built, err)
	}
	stage, reused, err := EnsureNativeQ8(t.Context(), root, 0, estimateBytes, estimate, convert)
	if err != nil || reused || built != 1 || stage.Bytes != outputBytes {
		t.Fatalf("could not convert: %+v, %v, %d, %v", stage, reused, built, err)
	}
	mustNotEstimate := func(string) (int64, error) {
		t.Fatal("verified cache hit attempted to prepare a new conversion")
		return 0, nil
	}
	if found, reused, err := EnsureNativeQ8(t.Context(), root, 0, estimateBytes, mustNotEstimate, convert); err != nil || !reused || found != stage {
		t.Fatalf("could not reuse: %+v, %v, %v", found, reused, err)
	}
	if err := os.WriteFile(stage.Path, []byte("GGUF"+strings.Repeat("x", outputBytes-4)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, reused, err := EnsureNativeQ8(t.Context(), root, 0, 2*estimateBytes, estimate, convert); err != nil || reused || built != 2 {
		t.Fatalf("corrupt cache was not replaced: %v, %d, %v", reused, built, err)
	}
}
