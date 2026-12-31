package artifact

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"ai-inference-mesh/internal/filelock"
)

var ErrCacheFull = errors.New("model cache is full")

// CachePolicy reports whether a cached rank may be evicted. Standalone
// GGUF files use rank -1. The caller must also obtain a stage lease.
type CachePolicy func(digest string, rank int) bool

type incomingStage struct {
	key, repo, bundle string
	rank, count       int
}

type cacheCandidate struct {
	CacheEntry
	last     time.Time
	selected bool
}

func (c CacheEntry) lockUnused() (*os.File, bool, error) {
	if c.partial || c.Rank < 0 {
		return nil, true, nil
	}
	pin, err := openStagePin(filepath.Dir(c.path), filepath.Base(c.path))
	if err != nil {
		return nil, false, err
	}
	if ok, err := filelock.TryAcquire(pin); err != nil || !ok {
		pin.Close()
		return nil, false, err
	}
	return pin, true, nil
}

func (c CacheEntry) remove() error {
	if !c.partial && c.Rank >= 0 {
		marker := stageStatePath(filepath.Dir(c.path), filepath.Base(c.path), evictedPrefix)
		if err := os.WriteFile(marker, nil, 0600); err != nil {
			return err
		}
	}
	return os.RemoveAll(c.path)
}

func fitCache(root string, needed, budget int64, stage bool, policy CachePolicy) (int64, error) {
	return fitCacheExcluding(root, needed, budget, stage, policy, "", nil)
}

func fitCacheExcluding(root string, needed, budget int64, stage bool, policy CachePolicy, exclude string, incoming *incomingStage) (int64, error) {
	return reclaimCache(root, needed, budget, stage, policy, exclude, incoming, false)
}

// The installation lock serializes planning. Hold the selected leases until
// coverage and any download byte requirements can both be met.
func reclaimCache(root string, needed, budget int64, stage bool, policy CachePolicy, exclude string, incoming *incomingStage, coverageOnly bool) (int64, error) {
	if needed > budget {
		return 0, fmt.Errorf("%w: need %d bytes with %d available", ErrCacheFull, needed, budget)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0, err
	}
	var used int64
	var queue []*cacheCandidate
	for _, e := range entries {
		if e.Name() == exclude {
			continue
		}
		path := filepath.Join(root, e.Name())
		size, err := cachePathBytes(path)
		if err != nil {
			return 0, err
		}
		used += size
		var c CacheEntry
		if stage {
			var ok bool
			c, ok = cacheEntry(root, e)
			if !ok {
				continue
			}
		} else {
			digest := ggufDigest(e)
			if digest == "" {
				continue
			}
			c = CacheEntry{digest: digest, path: path, Rank: -1}
		}
		info, err := e.Info()
		if err != nil {
			return 0, err
		}
		last := info.ModTime()
		if stage && !c.partial {
			if touch, err := os.Lstat(filepath.Join(path, stageLastUsed)); err == nil {
				last = touch.ModTime()
			}
		}
		c.Bytes = size
		queue = append(queue, &cacheCandidate{CacheEntry: c, last: last})
	}
	// Prefer abandoned transfers, then use actual stage activity. ReadDir
	// supplies a stable filename order for equal timestamps.
	slices.SortStableFunc(queue, func(a, b *cacheCandidate) int {
		if a.partial != b.partial {
			if a.partial {
				return -1
			}
			return 1
		}
		return a.last.Compare(b.last)
	})
	var pins []*os.File
	defer func() {
		for _, pin := range pins {
			pin.Close()
		}
	}()
	reserve := func(group ...*cacheCandidate) (bool, error) {
		start := len(pins)
		for _, c := range group {
			if c.selected {
				continue
			}
			var pin *os.File
			var ok bool
			var err error
			if c.partial || (policy != nil && policy(c.digest, c.Rank)) {
				pin, ok, err = c.lockUnused()
			}
			if !ok || err != nil {
				for _, p := range pins[start:] {
					p.Close()
				}
				pins = pins[:start]
				return false, err
			}
			if pin != nil {
				pins = append(pins, pin)
			}
		}
		for _, c := range group {
			if !c.selected {
				c.selected = true
				used -= c.Bytes
			}
		}
		return true, nil
	}
	if incoming != nil {
		if err := incoming.protectCoverage(queue, reserve); err != nil {
			return 0, err
		}
	}
	if !coverageOnly {
		for _, c := range queue {
			if needed <= budget-used {
				break
			}
			if _, err := reserve(c); err != nil {
				return 0, err
			}
		}
		if needed > budget-used {
			return 0, fmt.Errorf("%w: need %d bytes with %d available", ErrCacheFull, needed, max(0, budget-used))
		}
	}
	for _, c := range queue {
		if !c.selected {
			continue
		}
		if err := c.remove(); err != nil {
			return 0, err
		}
		log.Printf("evicted %s, reclaimed %d bytes", filepath.Base(c.path), c.Bytes)
	}
	return budget - used, nil
}

func ggufDigest(entry fs.DirEntry) string {
	digest, ok := strings.CutSuffix(entry.Name(), ".gguf")
	if !entry.Type().IsRegular() || !ok {
		return ""
	}
	return cacheDigest(digest)
}

func stageCacheDigest(name string) string {
	hash, rawRank, ok := strings.Cut(name, "-stage-")
	rank, err := strconv.Atoi(rawRank)
	if !ok || err != nil || rank < 0 || "stage-"+rawRank != stageDir(rank) {
		return ""
	}
	return cacheDigest(hash)
}

func cacheDigest(digest string) string {
	decoded, err := hex.DecodeString(digest)
	if err != nil || len(decoded) != sha256.Size || digest != strings.ToLower(digest) {
		return ""
	}
	return digest
}
