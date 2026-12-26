package artifact

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestInstallVerifiesOnlySelectedStageAndReusesCache(t *testing.T) {
	files := map[string]string{
		"/rev/bundle-manifest.json": `{"format":"safetensors","stage_count":2,"layer_count":2}`,
	}
	record := func(name, contents string) File {
		hash := sha256.Sum256([]byte(contents))
		return File{Name: name, Size: int64(len(contents)), Hash: hex.EncodeToString(hash[:])}
	}
	index := Index{Version: 1, Bundle: record(manifestFile, files["/rev/bundle-manifest.json"]), Stages: make([][]File, 2)}
	for rank := range 2 {
		for _, name := range []string{"config.json", "partition.json", "runtime.safetensors.index.json", "model.safetensors"} {
			contents := stageDir(rank) + "/" + name
			files["/rev/"+contents] = contents
			index.Stages[rank] = append(index.Stages[rank], record(name, contents))
		}
	}
	raw, err := json.Marshal(index)
	if err != nil {
		t.Fatal(err)
	}
	files["/rev/"+IndexFile] = string(raw)
	var fetched []string
	transport := client.Transport
	defer func() { client.Transport = transport }()
	client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		name := req.URL.Path
		fetched = append(fetched, name)
		data, ok := files[name]
		status := http.StatusNotFound
		if ok {
			status = http.StatusOK
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(data))}, nil
	})
	url := "https://models.example/rev/" + IndexFile
	t.Setenv("MESH_ARTIFACT_ORIGINS", "https://models.example")
	index, hash, err := FetchIndex(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	cache := t.TempDir()
	disk, _ := index.Sizes(1)
	if _, err := Install(context.Background(), cache, url, hash, index, 1, disk-1); err == nil {
		t.Fatal("accepted stage over budget")
	}
	weightPath := "/rev/stage-001/model.safetensors"
	saved := files[weightPath]
	files[weightPath] = strings.Repeat("x", len(saved))
	if _, err := Install(context.Background(), cache, url, hash, index, 1, disk); err == nil {
		t.Fatal("installed an altered model shard")
	}
	if entries, err := os.ReadDir(cache); err != nil || len(entries) != 1 || entries[0].Name() != ".lock" {
		t.Fatalf("left artifacts after failed installation: %v, %v", entries, err)
	}
	files[weightPath] = saved
	crashed, err := os.MkdirTemp(cache, partialPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(crashed, "payload"), make([]byte, disk), 0600); err != nil {
		t.Fatal(err)
	}
	fetched = nil
	root, err := Install(context.Background(), cache, url, hash, index, 1, disk)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "stage-001", "model.safetensors")); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(fetched, weightPath) || slices.ContainsFunc(fetched, func(p string) bool { return strings.Contains(p, "stage-000") }) {
		t.Fatalf("wrong stage files fetched: %v", fetched)
	}
	fetched = nil
	index, err = CachedIndex(cache, hash)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Install(context.Background(), cache, url, hash, index, 1, disk); err != nil || len(fetched) != 0 {
		t.Fatalf("could not reuse cached stage: requests %v, error %v", fetched, err)
	}
	cacheOnly := WithVerifiedCacheOnly(context.Background())
	if got, err := Install(cacheOnly, cache, url, hash, index, 1, disk); err != nil || got != root || len(fetched) != 0 {
		t.Fatalf("cache-only reuse: root %q, requests %v, error %v", got, fetched, err)
	}
	if _, err := Install(cacheOnly, cache, url, hash, index, 0, disk); err == nil || len(fetched) != 0 {
		t.Fatalf("cache-only miss: requests %v, error %v", fetched, err)
	}
	cachedWeight := filepath.Join(root, "stage-001", "model.safetensors")
	if err := os.WriteFile(cachedWeight, []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(cacheOnly, cache, url, hash, index, 1, disk); err == nil || len(fetched) != 0 {
		t.Fatalf("invalid cache-only hit: requests %v, error %v", fetched, err)
	}
	if data, err := os.ReadFile(cachedWeight); err != nil || string(data) != "corrupt" {
		t.Fatalf("cache-only miss changed the cache: %q, %v", data, err)
	}
}
