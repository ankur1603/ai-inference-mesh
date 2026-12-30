package artifact

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"ai-inference-mesh/internal/filelock"
)

var ErrStageCoverage = errors.New("managed cache cannot hold all stages of a model; assign this stage to another device")
var ErrCacheBusy = errors.New("a cache operation is in progress; try again after it finishes")

type CacheEntry struct {
	Model, Layers, State       string
	Rank                       int
	Bytes                      int64
	digest, bundle, repo, path string
	partial                    bool
	stages                     int
}

type CacheReport struct {
	Entries                            []CacheEntry
	Active, Unused, Interrupted, Other int64
	Automatic                          bool
	Complete                           []string
}

func (r CacheReport) Reclaimable() int64 { return r.Unused + r.Interrupted }
func (r CacheReport) Total() int64       { return r.Active + r.Reclaimable() + r.Other }

const autoCleanup = ".remove-unused-stages"

// Caller holds the installation lock. Only canonical stage directories belong
// to this inventory. Never take a deletion path from the portal or metadata.
func cacheEntry(root string, e os.DirEntry) (CacheEntry, bool) {
	name, partial := strings.CutPrefix(e.Name(), resumePrefix)
	digest := stageCacheDigest(name)
	if !e.IsDir() || digest == "" {
		return CacheEntry{}, false
	}
	rank, _ := strconv.Atoi(strings.TrimPrefix(name, digest+"-stage-"))
	c := CacheEntry{digest: digest, path: filepath.Join(root, e.Name()), Rank: rank, partial: partial, Model: "Bundle " + digest[:12], Layers: "Unknown"}
	// Read only the fields needed for display and matching across partitions.
	var plan struct {
		Repo   string
		Stages []struct {
			Start int `json:"start_layer"`
			End   int `json:"end_layer"`
		}
	}
	read := func(file string) []byte {
		path := filepath.Join(c.path, file)
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && info.Size() <= maxHubMetadata {
			raw, _ := os.ReadFile(path)
			return raw
		}
		return nil
	}
	manifest := read(manifestFile)
	if len(manifest) > 0 {
		var layout struct {
			Count int `json:"stage_count"`
		}
		if json.Unmarshal(manifest, &layout) == nil {
			c.stages = layout.Count
		}
		c.bundle = hashBytes(manifest)
	}
	if json.Unmarshal(read(hubPlanFile), &plan) == nil && ValidHubRepo(plan.Repo) {
		c.repo = plan.Repo
		c.Model = plan.Repo
	} else {
		_ = json.Unmarshal(manifest, &plan)
	}
	if c.stages == 0 {
		c.stages = len(plan.Stages)
	}
	if rank < len(plan.Stages) {
		stage := plan.Stages[rank]
		if stage.End > stage.Start && stage.Start >= 0 {
			c.Layers = fmt.Sprintf("%d–%d", stage.Start, stage.End-1)
		}
	}
	return c, true
}

// Lease acquisition and deletion must be one operation. A shared lease held by
// a loader, serving process or draining session wins even across processes.
func (c CacheEntry) unused(remove bool) (bool, error) {
	if c.partial {
		if remove {
			return true, os.RemoveAll(c.path)
		}
		return true, nil
	}
	return evictModel(filepath.Dir(c.path), true, func(_ string, drop func() error) (bool, error) {
		if remove {
			return true, drop()
		}
		return true, nil
	}, &cacheModel{digest: c.digest, paths: []string{c.path}})
}

// Protect the incoming rank even on a cache hit. A different partition of the
// same Hub repository must leave before a new layout can enter the cache.
// Verified-only lookups never mutate the cache.
func guardCoverage(root, key string, rank, count int, repo, bundle string, readOnly bool) error {
	if count < 2 {
		return ErrStageCoverage
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	var conflicts []CacheEntry
	ranks := map[int]bool{rank: true}
	for _, e := range entries {
		c, ok := cacheEntry(root, e)
		if !ok {
			continue
		}
		if c.digest == key && c.Rank == rank {
			continue
		}
		same := c.digest == key || (bundle != "" && c.bundle == bundle)
		// Old interrupted Hub transfers may predate the saved plan. They cannot
		// safely be assumed unrelated when switching assignments.
		if !same && !(repo != "" && (strings.EqualFold(c.repo, repo) || (c.partial && c.repo == ""))) {
			continue
		}
		if !same {
			if readOnly {
				return ErrStageCoverage
			}
			removed, err := c.unused(true)
			if err != nil {
				return err
			}
			if !removed {
				return ErrStageCoverage
			}
			continue
		}
		ranks[c.Rank] = true
		conflicts = append(conflicts, c)
	}
	if len(ranks) < count {
		return nil
	}
	if readOnly {
		return ErrStageCoverage
	}
	retained := map[int]bool{rank: true}
	for _, c := range conflicts {
		removed, err := c.unused(true)
		if err != nil {
			return err
		}
		if !removed {
			retained[c.Rank] = true
		}
	}
	if len(retained) >= count {
		return ErrStageCoverage
	}
	return nil
}

// ManageStageCache is local to a single managed cache. Cleanup keeps runtime
// scratch, unrecognized files and live stages. Auto mode preserves resumable downloads.
func ManageStageCache(root, action string) (CacheReport, error) {
	var report CacheReport
	info, err := os.Lstat(root)
	if os.IsNotExist(err) {
		return report, nil
	}
	if err != nil {
		return report, err
	}
	if !info.IsDir() {
		return report, errors.New("invalid stage cache root")
	}
	lock, err := os.OpenFile(filepath.Join(root, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return report, err
	}
	defer lock.Close()
	if ok, err := filelock.TryAcquire(lock); err != nil {
		return report, err
	} else if !ok {
		return report, ErrCacheBusy
	}
	marker := filepath.Join(root, autoCleanup)
	switch action {
	case "enable":
		f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err == nil {
			err = f.Close()
		}
		if err != nil && !os.IsExist(err) {
			return report, err
		}
	case "disable":
		if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
			return report, err
		}
	case "", "clear":
	default:
		return report, errors.New("invalid cache action")
	}
	info, err = os.Lstat(marker)
	report.Automatic = err == nil && info.Mode().IsRegular()
	entries, err := os.ReadDir(root)
	if err != nil {
		return report, err
	}
	coverage := make(map[string]map[int]bool)
	for _, e := range entries {
		size, err := cachePathBytes(filepath.Join(root, e.Name()))
		if err != nil {
			return report, err
		}
		c, ok := cacheEntry(root, e)
		if !ok {
			report.Other += size
			continue
		}
		unused, err := c.unused(action == "clear")
		if err != nil {
			return report, err
		}
		if unused && action == "clear" {
			continue
		}
		c.Bytes = size
		switch {
		case c.partial:
			c.State = "Interrupted"
			report.Interrupted += size
		case unused:
			c.State = "Unused"
			report.Unused += size
		default:
			c.State = "In use"
			report.Active += size
		}
		report.Entries = append(report.Entries, c)
		// Directory coverage is a warning, not verification of the weights.
		if !c.partial && c.stages >= 2 && c.Rank < c.stages && c.bundle != "" {
			if coverage[c.bundle] == nil {
				coverage[c.bundle] = make(map[int]bool)
			}
			ranks := coverage[c.bundle]
			if !ranks[c.Rank] {
				ranks[c.Rank] = true
				if len(ranks) == c.stages {
					report.Complete = append(report.Complete, c.Model)
				}
			}
		}
	}
	return report, nil
}
