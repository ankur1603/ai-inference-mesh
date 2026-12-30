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

// CachePolicy may allow an entire cached model to be evicted. It must
// call remove only when the model is eligible.
type CachePolicy func(digest string, remove func() error) (removed bool, err error)

type cacheModel struct {
	digest string
	paths  []string
	bytes  int64
	last   time.Time
}

func fitCache(root string, needed, budget int64, stage bool, policy CachePolicy) (int64, error) {
	return fitCacheExcluding(root, needed, budget, stage, policy, "")
}

// TrimStageCache applies optional idle cleanup and then enforces the disk
// budget. A busy cache is skipped until the next check.
func TrimStageCache(root string, budget int64, policy CachePolicy) error {
	lock, err := os.OpenFile(filepath.Join(root, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	if acquired, err := filelock.TryAcquire(lock); err != nil || !acquired {
		return err
	}
	if info, statErr := os.Lstat(filepath.Join(root, autoCleanup)); statErr == nil && info.Mode().IsRegular() {
		entries, err := os.ReadDir(root)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if c, ok := cacheEntry(root, e); ok && !c.partial {
				if _, err := c.unused(true); err != nil {
					return err
				}
			}
		}
	}
	_, err = fitCache(root, 0, budget, true, policy)
	return err
}

func fitCacheExcluding(root string, needed, budget int64, stage bool, policy CachePolicy, exclude string, protect ...string) (int64, error) {
	if needed > budget {
		return 0, fmt.Errorf("%w: need %d bytes with %d available", ErrCacheFull, needed, budget)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0, err
	}
	type entrySize struct {
		path  string
		bytes int64
		last  time.Time
	}
	var used int64
	models := make(map[string]*cacheModel)
	var partials []entrySize
	for _, entry := range entries {
		if entry.Name() == exclude {
			// This stage's partial contents are already included in needed.
			continue
		}
		path := filepath.Join(root, entry.Name())
		size, err := cachePathBytes(path)
		if err != nil {
			return 0, err
		}
		used += size
		if name, resumable := strings.CutPrefix(entry.Name(), resumePrefix); stage && entry.IsDir() && resumable && stageCacheDigest(name) != "" {
			info, err := entry.Info()
			if err != nil {
				return 0, err
			}
			partials = append(partials, entrySize{path: path, bytes: size, last: info.ModTime()})
		}
		if digest := ownedArtifact(entry, stage); size > 0 && digest != "" {
			if slices.Contains(protect, digest) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return 0, err
			}
			last := info.ModTime()
			if stage {
				if used, err := os.Stat(filepath.Join(path, stageLastUsed)); err == nil {
					last = used.ModTime()
				}
			}
			model := models[digest]
			if model == nil {
				model = &cacheModel{digest: digest}
				models[digest] = model
			}
			model.paths = append(model.paths, path)
			model.bytes += size
			if last.After(model.last) {
				model.last = last
			}
		}
	}
	slices.SortStableFunc(partials, func(a, b entrySize) int { return a.last.Compare(b.last) })
	for _, entry := range partials {
		if needed <= budget-used {
			break
		}
		if err := os.RemoveAll(entry.path); err != nil {
			return 0, err
		}
		used -= entry.bytes
	}
	if policy != nil && needed > budget-used {
		queue := make([]*cacheModel, 0, len(models))
		for _, entry := range models {
			queue = append(queue, entry)
		}
		slices.SortFunc(queue, func(a, b *cacheModel) int {
			if order := a.last.Compare(b.last); order != 0 {
				return order
			}
			return strings.Compare(a.digest, b.digest)
		})
		for _, entry := range queue {
			if needed <= budget-used {
				break
			}
			removed, err := evictModel(root, stage, policy, entry)
			if err != nil {
				return 0, err
			}
			if removed {
				used -= entry.bytes
				log.Printf("evicted cached model %s, reclaimed %d bytes", entry.digest, entry.bytes)
			}
		}
	}
	if needed > budget-used {
		return 0, fmt.Errorf("%w: need %d bytes with %d available", ErrCacheFull, needed, max(0, budget-used))
	}
	return budget - used, nil
}

func evictModel(root string, stage bool, policy CachePolicy, entry *cacheModel) (bool, error) {
	if stage {
		// Acquire every stage's exclusive lock before removing any files.
		// A loader or serving worker holds a shared lease.
		for _, path := range entry.paths {
			pin, err := openStagePin(root, filepath.Base(path))
			if err != nil {
				return false, err
			}
			defer pin.Close()
			if acquired, err := filelock.TryAcquire(pin); err != nil || !acquired {
				return false, err
			}
		}
	}
	return policy(entry.digest, func() error {
		for _, path := range entry.paths {
			if stage {
				marker := stageStatePath(root, filepath.Base(path), evictedPrefix)
				if err := os.WriteFile(marker, nil, 0600); err != nil {
					return err
				}
			}
		}
		for _, path := range entry.paths {
			if err := os.RemoveAll(path); err != nil {
				return err
			}
		}
		return nil
	})
}
func ownedArtifact(entry fs.DirEntry, stage bool) string {
	if stage {
		if !entry.IsDir() {
			return ""
		}
		return stageCacheDigest(entry.Name())
	}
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
