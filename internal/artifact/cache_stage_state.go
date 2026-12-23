package artifact

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"ai-inference-mesh/internal/filelock"
)

const cacheStageState = ".stage-cache-state"
const stageLastUsed = ".last-used"
const evictedPrefix = "evicted-"

func stageStatePath(root, name, prefix string) string {
	return filepath.Join(root, cacheStageState, prefix+name)
}

func openStagePin(cache, name string) (*os.File, error) {
	if stageCacheDigest(name) == "" {
		return nil, errors.New("invalid stage cache entry")
	}
	if err := ensurePrivateDirectory(filepath.Join(cache, cacheStageState)); err != nil {
		return nil, err
	}
	return os.OpenFile(stageStatePath(cache, name, "lease-"), os.O_RDWR|os.O_CREATE, 0600)
}

// PinStage prevents rolling eviction while the runtime is loading or serving.
// The lease file lives outside the artifact and keeps a stable inode.
func PinStage(ctx context.Context, root string) (*os.File, error) {
	pin, err := openStagePin(filepath.Dir(root), filepath.Base(root))
	if err != nil {
		return nil, err
	}
	if err := filelock.AcquireShared(ctx, pin); err != nil {
		pin.Close()
		return nil, err
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		pin.Close()
		if err == nil {
			err = errors.New("invalid stage cache directory")
		}
		return nil, err
	}
	return pin, nil
}

// TouchStage records actual use, with at most one timestamp update per minute.
func TouchStage(root string) error {
	path := filepath.Join(root, stageLastUsed)
	if info, err := os.Stat(path); err == nil && time.Since(info.ModTime()) < time.Minute {
		return nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	now := time.Now()
	return os.Chtimes(path, now, now)
}

// StageEvicted is true when this worker reclaimed the cached stage and it
// has not been installed again. The marker survives a worker restart.
func StageEvicted(cache, digest string, rank int) bool {
	if cacheDigest(digest) == "" || rank < 0 {
		return false
	}
	name := digest + "-" + stageDir(rank)
	marker := stageStatePath(cache, name, evictedPrefix)
	if _, err := os.Stat(marker); err != nil {
		return false
	}
	_, err := os.Stat(filepath.Join(cache, name))
	return errors.Is(err, os.ErrNotExist)
}

func clearStageEvicted(cache, name string) {
	_ = os.Remove(stageStatePath(cache, name, evictedPrefix))
}
