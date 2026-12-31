package artifact

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ai-inference-mesh/internal/filelock"
)

func allowManaged(string, int) bool { return true }

func TestManagedCoverageBeforeTransfer(t *testing.T) {
	old := client.Transport
	defer func() { client.Transport = old }()
	p := strictFixture(1)
	p.Stages = append(p.Stages, p.Stages[0])
	p.Stages[0].End = 1
	p.Stages[1].Start = 1
	p.Stages[1].End = 2
	p.Stages[1].Rank = 1
	p.Layers = 2
	_, key, _ := p.Bundle()
	root := t.TempDir()
	calls := 0
	var mustBeGone string
	client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		calls++
		if mustBeGone != "" {
			if _, err := os.Stat(mustBeGone); !os.IsNotExist(err) {
				t.Fatal("old stage still present at transfer")
			}
		}
		return &http.Response{StatusCode: 206, ContentLength: 2, Header: http.Header{"Content-Range": {"bytes 8192-8193/16384"}}, Body: io.NopCloser(strings.NewReader("ab"))}, nil
	})
	first, err := p.Install(t.Context(), root, key, 0, 1<<20, allowManaged)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := PinStage(t.Context(), first)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	if _, err = p.Install(t.Context(), root, key, 1, 1<<20, allowManaged); !errors.Is(err, ErrStageCoverage) || calls != 1 {
		t.Fatalf("final stage reached transport: %v, %d requests", err, calls)
	}
	r, err := ManageStageCache(root, "clear")
	if err != nil || len(r.Entries) != 1 || r.Active == 0 || r.Entries[0].Layers != "0–0" || r.Entries[0].Model != p.Repo {
		t.Fatalf("active report %+v, %v", r, err)
	}
	pin.Close()
	mustBeGone = first
	if _, err = p.Install(t.Context(), root, key, 1, 1<<20, allowManaged); err != nil || calls != 2 || !StageEvicted(root, key, 0) {
		t.Fatalf("replacement: %v, calls %d", err, calls)
	}
}

func TestCacheCleanupAndLegacyCoverage(t *testing.T) {
	root := t.TempDir()
	key := strings.Repeat("a", 64)
	put := func(name string) string {
		p := filepath.Join(root, name)
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "weights"), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	first := put(key + "-stage-000")
	second := put(key + "-stage-001")
	partial := put(resumePrefix + key + "-stage-002")
	other := put("unrelated")
	pin, err := PinStage(t.Context(), first)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	r, err := ManageStageCache(root, "")
	if err != nil || r.Total() != 16 || r.Reclaimable() != 8 || r.Active != 4 || r.Other != 4 {
		t.Fatalf("report %+v %v", r, err)
	}
	in := incomingStage{key: key, rank: 1, count: 3}
	if err := in.checkHit(root); !errors.Is(err, ErrStageCoverage) {
		t.Fatal("read-only hit accepted complete cache")
	}
	for _, p := range []string{first, second, partial, other} {
		if _, err := os.Stat(p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := fitCacheExcluding(root, 1, 1<<20, true, allowManaged, "", &in); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(partial); !os.IsNotExist(err) {
		t.Fatal("kept conflicting interrupted transfer")
	}
	if _, err := fitCacheExcluding(root, 1, 1<<20, true, allowManaged, "", &in); err != nil {
		t.Fatal("two of three should be allowed", err)
	}
	put(resumePrefix + strings.Repeat("b", 64) + "-stage-000")
	if r, err := ManageStageCache(root, ""); err != nil || r.Interrupted != 4 || r.Unused != 4 {
		t.Fatalf("inspection: %+v %v", r, err)
	}
	if _, err := os.Stat(second); err != nil {
		t.Fatal("unused stage should remain until needed")
	}
	if r, err := ManageStageCache(root, "clear"); err != nil || r.Reclaimable() != 0 || r.Active != 4 || r.Other != 4 {
		t.Fatalf("clear: %+v %v", r, err)
	}
	lock, err := os.OpenFile(filepath.Join(root, ".lock"), os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if ok, err := filelock.TryAcquire(lock); err != nil || !ok {
		t.Fatal(err)
	}
	if _, err := ManageStageCache(root, "clear"); !errors.Is(err, ErrCacheBusy) {
		t.Fatalf("ignored active download: %v", err)
	}
}

func TestChangedHubPartitionCannotMix(t *testing.T) {
	root := t.TempDir()
	key := strings.Repeat("c", 64)
	old := filepath.Join(root, key+"-stage-001")
	if err := os.Mkdir(old, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, hubPlanFile), []byte(`{"repo":"Scope/test"}`), 0600); err != nil {
		t.Fatal(err)
	}
	pin, err := PinStage(t.Context(), old)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	check := func() error {
		_, err := fitCacheExcluding(root, 1, 1<<20, true, allowManaged, "", &incomingStage{key: strings.Repeat("d", 64), count: 3, repo: "scope/test"})
		return err
	}
	if !errors.Is(check(), ErrStageCoverage) {
		t.Fatal("allowed overlapping layouts")
	}
	pin.Close()
	if err := check(); err != nil || !StageEvicted(root, key, 1) {
		t.Fatalf("old layout retained: %v", err)
	}
}

func TestLegacyCompleteWarningAndReadOnlyHit(t *testing.T) {
	root := t.TempDir()
	p := strictFixture(1)
	p.Stages = append(p.Stages, p.Stages[0])
	p.Layers = 2
	raw, key, _ := p.Bundle()
	for rank := range 2 {
		path := filepath.Join(root, key+"-"+stageDir(rank))
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, manifestFile), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	report, err := ManageStageCache(root, "")
	if err != nil || len(report.Complete) != 1 {
		t.Fatalf("legacy coverage: %+v, %v", report, err)
	}
	hit := func(readOnly bool) error {
		ctx := t.Context()
		if readOnly {
			ctx = WithVerifiedCacheOnly(ctx)
		}
		_, err := cacheStage(ctx, root, key, 1, 1, 1<<20, 0, false, []CachePolicy{allowManaged}, 2, p.Repo, key, func(string) error { return nil }, func(string, int64) error { t.Fatal("unexpected transfer"); return nil })
		return err
	}
	if !errors.Is(hit(true), ErrStageCoverage) || StageEvicted(root, key, 0) {
		t.Fatal("read-only cache lookup should fail without modifying files")
	}
	if err := hit(false); !errors.Is(err, ErrStageCoverage) || StageEvicted(root, key, 0) {
		t.Fatalf("normal hit must reject complete coverage without eviction: %v", err)
	}
}

func TestCoverageRepairReusesStageZeroFromLegacyCompleteCache(t *testing.T) {
	old := client.Transport
	defer func() { client.Transport = old }()
	p := strictFixture(1)
	p.Stages = append(p.Stages, p.Stages[0])
	p.Stages[1].Start, p.Stages[1].End, p.Stages[1].Rank = 1, 2, 1
	p.Layers = 2
	_, key, _ := p.Bundle()
	root := t.TempDir()
	calls := 0
	client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 206, ContentLength: 2, Header: http.Header{"Content-Range": {"bytes 8192-8193/16384"}}, Body: io.NopCloser(strings.NewReader("ab"))}, nil
	})
	const budget = 1 << 20
	stage0, err := p.Install(t.Context(), root, key, 0, budget)
	if err != nil {
		t.Fatal(err)
	}
	stage1, err := p.Install(t.Context(), root, key, 1, budget)
	if err != nil {
		t.Fatal(err)
	}
	unrelated := filepath.Join(root, strings.Repeat("e", 64)+"-stage-000")
	if err := os.Mkdir(unrelated, 0700); err != nil {
		t.Fatal(err)
	}
	repair := WithStageCoverageRepair(t.Context())
	if _, err := p.Install(WithVerifiedCacheOnly(repair), root, key, 0, budget, allowManaged); !errors.Is(err, ErrStageCoverage) {
		t.Fatalf("read-only reuse must refuse conflict: %v", err)
	}
	pin, err := PinStage(t.Context(), stage1)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	_, err = p.Install(repair, root, key, 0, budget, allowManaged)
	var conflict *StageCoverageError
	if !errors.As(err, &conflict) || conflict.Rank != 1 || StageEvicted(root, key, 1) {
		t.Fatalf("pinned sibling should survive and be reported: %v", err)
	}
	pin.Close()

	before := calls
	reused, err := p.Install(repair, root, key, 0, budget, allowManaged)
	if err != nil || reused != stage0 || calls != before || !StageEvicted(root, key, 1) {
		t.Fatalf("expected verified stage 0 reuse without download, got %q after %d requests: %v", reused, calls-before, err)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatalf("unrelated cache removed: %v", err)
	}
}
