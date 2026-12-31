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

// StageCoverageError identifies a cached rank involved in a coverage conflict.
type StageCoverageError struct {
	Rank int
}

func (e *StageCoverageError) Error() string {
	return fmt.Sprintf("%s (conflicting cached stage %d)", ErrStageCoverage, e.Rank)
}

func (e *StageCoverageError) Unwrap() error { return ErrStageCoverage }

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
	Complete                           []string
}

func (r CacheReport) Reclaimable() int64 { return r.Unused + r.Interrupted }
func (r CacheReport) Total() int64       { return r.Active + r.Reclaimable() + r.Other }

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
	pin, ok, err := c.lockUnused()
	if err != nil || !ok {
		return false, err
	}
	if pin != nil {
		defer pin.Close()
	}
	if remove {
		return true, c.remove()
	}
	return true, nil
}

// On a cache hit, check coverage without evicting anything. Existing conflicts
// require an explicit cleanup or a subsequent download.
func (in incomingStage) checkHit(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	var queue []*cacheCandidate
	for _, e := range entries {
		if c, ok := cacheEntry(root, e); ok {
			queue = append(queue, &cacheCandidate{CacheEntry: c})
		}
	}
	return in.protectCoverage(queue, nil)
}

// Only a sibling rank can resolve a coverage conflict. Keep every other
// reusable rank, even when the incoming download is from the same model.
func (in incomingStage) protectCoverage(queue []*cacheCandidate, reserve func(...*cacheCandidate) (bool, error)) error {
	if in.count < 2 {
		return ErrStageCoverage
	}
	byRank := make(map[int][]*cacheCandidate)
	var order []int
	for _, c := range queue {
		if c.digest == in.key || (in.bundle != "" && c.bundle == in.bundle) {
			if c.Rank == in.rank || c.Rank >= in.count {
				continue
			}
			byRank[c.Rank] = append(byRank[c.Rank], c)
			continue
		}
		// Different layouts can overlap. Legacy interrupted downloads without
		// source metadata cannot be proven disjoint from the incoming Hub plan.
		if in.repo == "" || !(strings.EqualFold(c.repo, in.repo) || (c.partial && c.repo == "")) {
			continue
		}
		if reserve == nil {
			return &StageCoverageError{Rank: c.Rank}
		}
		ok, err := reserve(c)
		if err != nil {
			return err
		}
		if !ok {
			return &StageCoverageError{Rank: c.Rank}
		}
	}
	if len(byRank) < in.count-1 {
		return nil
	}
	// A rank can have duplicate copies or a checkpoint. Rank recency is the
	// most recent copy, and all its copies must be removable together.
	for _, c := range queue {
		group := byRank[c.Rank]
		if len(group) > 0 && c == group[len(group)-1] {
			order = append(order, c.Rank)
		}
	}
	if reserve == nil {
		return &StageCoverageError{Rank: order[0]}
	}
	for _, rank := range order {
		ok, err := reserve(byRank[rank]...)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
	}
	return &StageCoverageError{Rank: order[0]}
}

// ManageStageCache is local to a single managed cache. Cleanup keeps runtime
// scratch, unrecognized files and live stages.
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
	if action != "" && action != "clear" {
		return report, errors.New("invalid cache action")
	}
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
