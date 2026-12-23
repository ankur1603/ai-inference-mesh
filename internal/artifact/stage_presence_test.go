package artifact

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStageCachePresentRequiresInstalledLayout(t *testing.T) {
	cache := t.TempDir()
	key := strings.Repeat("a", 64)
	rank := 1
	dir := filepath.Join(cache, key+"-"+stageDir(rank))
	if StageCachePresent(cache, key, rank) {
		t.Fatal("empty cache reported a stage")
	}
	if err := os.MkdirAll(filepath.Join(dir, stageDir(rank)), 0700); err != nil {
		t.Fatal(err)
	}
	if StageCachePresent(cache, key, rank) {
		t.Fatal("incomplete stage reported a cache hit")
	}
	if err := os.WriteFile(filepath.Join(dir, manifestFile), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if !StageCachePresent(cache, key, rank) {
		t.Fatal("installed layout was not found")
	}
	if StageCachePresent(cache, key, rank+1) || StageCachePresent(cache, key, -1) ||
		StageCachePresent(cache, strings.ToUpper(key), rank) {
		t.Fatal("matched an unrelated or invalid cache key")
	}
}
