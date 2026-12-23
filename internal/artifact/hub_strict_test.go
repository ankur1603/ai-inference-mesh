package artifact

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func strictFixture(n int) HubPlan {
	file := File{Name: "model.safetensors", Size: 16384, Hash: strings.Repeat("a", 64)}
	stage := HubStage{Tensors: map[string]string{}, Ranges: map[string]hubTensor{}, Weights: int64(n * 2)}
	for j := range n {
		name := fmt.Sprintf("layer.%d", j)
		start := int64(8192 + 4*j)
		stage.Tensors[name] = file.Name
		stage.Ranges[name] = hubTensor{DType: "U8", Shape: []int64{2}, Offsets: []int64{start, start + 2}}
	}
	return HubPlan{Repo: "scope/test", Revision: strings.Repeat("0", 40), Version: HubRangeVersion, Shards: []File{file}, Stages: []HubStage{stage}}
}

func TestStrictFragmentedSelection(t *testing.T) {
	p := strictFixture(70)
	plan, ok := p.rangesForShard(0, p.Shards[0])
	if !ok || len(plan.requests) != 70 || plan.download != 140 {
		t.Fatalf("unexpected selection %+v", plan)
	}
	_, digest, _ := p.Bundle()
	p.Adaptive = true
	_, other, _ := p.Bundle()
	if other != digest {
		t.Fatal("local policy changed signed digest")
	}
	if _, ok := p.rangesForShard(0, p.Shards[0]); ok {
		t.Fatal("adaptive should fetch small shard whole")
	}
	p.Adaptive = false
	delete(p.Stages[0].Ranges, "layer.0")
	if p.ValidateSelection(0) == nil {
		t.Fatal("accepted missing range")
	}
	p = strictFixture(1)
	p.Version = 1
	if p.ValidateSelection(0) == nil {
		t.Fatal("accepted legacy plan")
	}
}

func TestStrictInstallRequests(t *testing.T) {
	old := client.Transport
	defer func() { client.Transport = old }()
	p := strictFixture(1)
	_, digest, _ := p.Bundle()
	for _, tc := range []struct {
		name    string
		limit   int64
		calls   int
		success bool
	}{
		{"preflight", 1, 0, false}, {"ignored", 2, 2, false}, {"partial", 2, 1, false}, {"retry", 3, 2, true}, {"exact", 2, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				calls++
				if got := req.Header.Get("Range"); got != "bytes=8192-8193" {
					t.Fatalf("unexpected request %q", got)
				}
				status, data := 206, "ab"
				if tc.name == "ignored" {
					status = 200
				}
				if calls == 1 && (tc.name == "partial" || tc.name == "retry") {
					data = "a"
				}
				return &http.Response{StatusCode: status, ContentLength: 2, Header: http.Header{"Content-Range": {"bytes 8192-8193/16384"}}, Body: io.NopCloser(strings.NewReader(data))}, nil
			})
			cache := t.TempDir()
			_, err := p.Install(WithDownloadLimit(context.Background(), tc.limit), cache, digest, 0, 1<<20)
			if (err == nil) != tc.success || calls != tc.calls {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
			if tc.success {
				if _, err := p.Install(WithDownloadLimit(context.Background(), 0), cache, digest, 0, 1<<20); err != nil || calls != tc.calls {
					t.Fatalf("cache hit calls=%d err=%v", calls, err)
				}
			}
		})
	}
}

func TestAdaptiveFallbackRequiresBudget(t *testing.T) {
	old := client.Transport
	defer func() { client.Transport = old }()
	p := strictFixture(1)
	p.Adaptive = true
	data := strings.Repeat("x", 2<<20)
	p.Shards[0].Size = int64(len(data))
	p.Shards[0].Hash = hashBytes([]byte(data))
	_, digest, _ := p.Bundle()
	whole := 0
	client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Range") == "" {
			whole++
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
	})
	cache := t.TempDir()
	if _, err := p.Install(WithDownloadLimit(context.Background(), 10), cache, digest, 0, 4<<20); err == nil || whole != 0 {
		t.Fatal("fallback bypassed budget")
	}
	if _, err := p.Install(WithDownloadLimit(context.Background(), 2<<20), cache, digest, 0, 4<<20); err != nil || whole != 1 {
		t.Fatalf("fallback failed %v", err)
	}
	p.Adaptive = false
	if _, err := p.Install(context.Background(), cache, digest, 0, 4<<20); err == nil || whole != 1 {
		t.Fatal("strict worker reused or fetched whole shard")
	}
}

func TestStrictInstallResumesVerifiedRangesAcrossAttempts(t *testing.T) {
	old := client.Transport
	defer func() { client.Transport = old }()
	p := strictFixture(3)
	_, digest, _ := p.Bundle()
	plan, ok := p.rangesForShard(0, p.Shards[0])
	if !ok {
		t.Fatal("fixture needs strict ranges")
	}
	for _, corrupt := range []bool{false, true} {
		t.Run(fmt.Sprintf("corrupt=%v", corrupt), func(t *testing.T) {
			valid := map[string]string{"bytes=8192-8193": "ab", "bytes=8196-8197": "cd", "bytes=8200-8201": "ef"}
			failing := true
			var requests []string
			client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				key := req.Header.Get("Range")
				requests = append(requests, key)
				data, ok := valid[key]
				if !ok {
					t.Fatalf("unexpected request %s", key)
				}
				if failing && key == "bytes=8200-8201" {
					data = "e"
				}
				return &http.Response{StatusCode: 206, ContentLength: 2, Header: http.Header{
					"Content-Range": {"bytes " + strings.TrimPrefix(key, "bytes=") + "/16384"},
				}, Body: io.NopCloser(strings.NewReader(data))}, nil
			})
			cache := t.TempDir()
			const diskBudget = 1 << 20
			if _, err := p.Install(t.Context(), cache, digest, 0, diskBudget); err == nil {
				t.Fatal("incomplete stage became usable")
			}
			target := filepath.Join(cache, digest+"-"+stageDir(0))
			if _, err := os.Stat(target); !os.IsNotExist(err) {
				t.Fatalf("an interrupted stage was published: %v", err)
			}
			if corrupt {
				name := filepath.Join(cache, resumePrefix+filepath.Base(target), stageDir(0), p.Shards[0].Name)
				f, err := os.OpenFile(name, os.O_RDWR, 0600)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.WriteAt([]byte("!"), int64(len(plan.header)+2)); err != nil {
					f.Close()
					t.Fatal(err)
				}
				if err := f.Close(); err != nil {
					t.Fatal(err)
				}
			}
			failing, requests = false, nil
			want := []string{"bytes=8200-8201"}
			if corrupt {
				want = append([]string{"bytes=8196-8197"}, want...)
			}
			// The budget is just enough for the missing network bytes and
			// smaller than the full stage's original payload.
			root, err := p.Install(WithDownloadLimit(t.Context(), int64(2*len(want))), cache, digest, 0, diskBudget)
			if err != nil || !slices.Equal(requests, want) {
				t.Fatalf("reused wrong ranges: got %v want %v, err=%v", requests, want, err)
			}
			data, err := os.ReadFile(filepath.Join(root, stageDir(0), p.Shards[0].Name))
			if err != nil || len(data) != len(plan.header)+6 || string(data[len(plan.header):]) != "abcdef" {
				t.Fatalf("invalid installed stage: %v", err)
			}
			if _, err := os.Stat(filepath.Join(root, resumeMetadata)); !os.IsNotExist(err) {
				t.Fatalf("published stage retained its resume journal: %v", err)
			}
			if _, err := p.Install(WithDownloadLimit(t.Context(), 0), cache, digest, 0, diskBudget); err != nil {
				t.Fatalf("completed stage did not verify from cache: %v", err)
			}
		})
	}
}
