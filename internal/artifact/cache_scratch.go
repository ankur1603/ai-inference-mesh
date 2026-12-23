package artifact

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ai-inference-mesh/internal/filelock"
	"ai-inference-mesh/internal/hostinfo"
)

const scratchPrefix = ".mesh-scratch-"

// StageScratch accounts for temporary worker files in the same cache as model
// artifacts. Its process lease distinguishes live work from interrupted work.
type StageScratch struct {
	Dir   string
	root  string
	limit int64
	lease *os.File
	once  sync.Once
}

func OpenStageScratch(ctx context.Context, root string, limit int64) (*StageScratch, error) {
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	lock, err := lockStageScratch(ctx, root)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	dir, err := os.MkdirTemp(root, scratchPrefix)
	if err != nil {
		return nil, err
	}
	lease, err := os.OpenFile(filepath.Join(dir, ".lease"), os.O_CREATE|os.O_RDWR, 0600)
	if err == nil {
		err = filelock.Acquire(ctx, lease)
	}
	if err != nil {
		if lease != nil {
			_ = lease.Close()
		}
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return &StageScratch{Dir: dir, root: root, limit: limit, lease: lease}, nil
}

func lockStageScratch(ctx context.Context, root string) (*os.File, error) {
	lock, err := os.OpenFile(filepath.Join(root, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := filelock.Acquire(ctx, lock); err != nil {
		_ = lock.Close()
		return nil, err
	}
	return lock, nil
}

// Write holds the installer lock while the caller writes up to needed bytes.
// Optional scratch work gives short writes time to finish and skips a busy
// installer rather than holding up inference.
func (s *StageScratch) Write(needed int64, write func() error) error {
	if needed < 0 || needed > s.limit {
		return ErrCacheFull
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	lock, err := lockStageScratch(ctx, s.root)
	if errors.Is(err, context.DeadlineExceeded) {
		return ErrCacheFull
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	used, err := cachePathBytes(s.root)
	if err != nil {
		return err
	}
	if needed > s.limit-used {
		return ErrCacheFull
	}
	free, err := hostinfo.FreeDisk(s.root)
	if err != nil {
		return err
	}
	if needed > free {
		return ErrCacheFull
	}
	return write()
}

func (s *StageScratch) Close() {
	s.once.Do(func() {
		_ = s.lease.Close()
		_ = os.RemoveAll(s.Dir)
	})
}

func cachePathBytes(path string) (int64, error) {
	var size int64
	err := filepath.WalkDir(path, func(_ string, entry fs.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err == nil {
			size += info.Size()
		}
		return err
	})
	return size, err
}

// StageCacheDisk samples logical bytes and reaps only scratch directories with
// an abandoned lease. Scratch is included in used, and orphans in scratch.
func StageCacheDisk(root string) (used, scratch, orphaned int64, err error) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return 0, 0, 0, nil
	}
	if err != nil {
		return 0, 0, 0, err
	}
	lock, lockErr := os.OpenFile(filepath.Join(root, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	canReap := false
	if lockErr == nil {
		defer lock.Close()
		canReap, _ = filelock.TryAcquire(lock)
	}
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		size, walkErr := cachePathBytes(path)
		if walkErr != nil {
			return 0, 0, 0, walkErr
		}
		if entry.IsDir() && strings.HasPrefix(entry.Name(), scratchPrefix) {
			if canReap && scratchOrphan(path) {
				if os.RemoveAll(path) == nil {
					continue
				}
				orphaned += size
			}
			scratch += size
		}
		used += size
	}
	return used, scratch, orphaned, nil
}

func scratchOrphan(path string) bool {
	lease, err := os.OpenFile(filepath.Join(path, ".lease"), os.O_RDWR, 0600)
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	defer lease.Close()
	idle, err := filelock.TryAcquire(lease)
	return err == nil && idle
}
