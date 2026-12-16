package artifact

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestCacheGGUFVerifiesBeforePublishingAndReusesValidFile(t *testing.T) {
	ctx := context.Background()
	cache := t.TempDir()
	data := []byte("GGUF approved fixture")
	size := int64(len(data))
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	bad := func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader([]byte("GGUF modified fixture"))), nil
	}
	if _, err := CacheGGUF(ctx, cache, digest, size, size, bad); !errors.Is(err, ErrGGUFTransfer) {
		t.Fatalf("corrupt transfer: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cache, digest+".gguf")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unverified file became visible: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cache, ggufPartial+"stale"), data, 0600); err != nil {
		t.Fatal(err)
	}
	valid := func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }
	path, err := CacheGGUF(ctx, cache, digest, size, size, valid)
	if err != nil {
		t.Fatal(err)
	}
	if actual, _, err := InspectGGUF(path); err != nil || actual != digest {
		t.Fatalf("cached digest = %s, error = %v", actual, err)
	}
	if reused, err := CacheGGUF(ctx, cache, digest, size, size, bad); err != nil || reused != path {
		t.Fatalf("cache reuse = %s, error = %v", reused, err)
	}
}
