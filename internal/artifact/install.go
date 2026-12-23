package artifact

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"ai-inference-mesh/internal/bundle"
	"ai-inference-mesh/internal/filelock"
	"ai-inference-mesh/internal/telemetry"
)

const partialPrefix = ".mesh-stage-partial-"

func verifyInstall(root string, index Index, rank int) error {
	for _, file := range index.Stages[rank] {
		got, err := fileRecord(filepath.Join(root, stageDir(rank)), file.Name)
		if err != nil || got != file {
			return fmt.Errorf("invalid cached artifact %q", file.Name)
		}
	}
	manifest, err := bundle.Read(filepath.Join(root, manifestFile))
	if err != nil || manifest.Digest != index.Bundle.Hash || manifest.Stages != len(index.Stages) {
		return errors.New("artifact manifest disagrees with its signed index")
	}
	return nil
}

// Install verifies and atomically caches one stage. The lock makes the cache
// budget effective even when several daemons share a cache.
func Install(ctx context.Context, cache, source, indexHash string, index Index, rank int, budget int64, policy ...CachePolicy) (string, error) {
	hash := sha256.Sum256(index.raw)
	if rank < 0 || rank >= len(index.Stages) || hex.EncodeToString(hash[:]) != indexHash {
		return "", errors.New("invalid artifact stage")
	}
	needed, _ := index.Sizes(rank)
	payload := needed - int64(len(index.raw))
	return cacheStage(ctx, cache, indexHash, rank, needed, budget, payload, policy, func(path string) error {
		return verifyInstall(path, index, rank)
	}, func(temp string, _ int64) error {
		telemetry.ArtifactStart(ctx, payload)
		base, err := url.JoinPath(source, "..")
		if err != nil {
			return err
		}
		if err := download(ctx, base, temp, index.Bundle); err != nil {
			return err
		}
		manifest, err := bundle.Read(filepath.Join(temp, manifestFile))
		if err != nil || manifest.Stages != len(index.Stages) {
			return errors.New("artifact index disagrees with the bundle stage count")
		}
		stageURL, err := url.JoinPath(base, stageDir(rank))
		if err != nil {
			return err
		}
		for _, file := range index.Stages[rank] {
			if err := download(ctx, stageURL, filepath.Join(temp, stageDir(rank)), file); err != nil {
				return err
			}
		}
		if err := os.WriteFile(filepath.Join(temp, IndexFile), index.raw, 0600); err != nil {
			return err
		}
		return nil
	})
}

func cacheStage(ctx context.Context, cache, key string, rank int, needed, budget, payload int64, policy []CachePolicy,
	verify func(string) error, prepare func(string, int64) error) (string, error) {
	if err := os.MkdirAll(cache, 0700); err != nil {
		return "", err
	}
	lock, err := os.OpenFile(filepath.Join(cache, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if err := filelock.Acquire(ctx, lock); err != nil {
		return "", err
	}
	entries, err := os.ReadDir(cache)
	if err != nil {
		return "", err
	}
	// The lock excludes active installs. Any partial directories here were
	// left behind by a process that stopped before it could clean up.
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), partialPrefix) {
			if err := os.RemoveAll(filepath.Join(cache, entry.Name())); err != nil {
				return "", err
			}
		}
	}
	if needed > budget {
		return "", errors.New("stage exceeds the artifact cache disk budget")
	}
	target := filepath.Join(cache, key+"-"+stageDir(rank))
	_, statErr := os.Stat(target)
	if statErr == nil {
		telemetry.Placement(ctx, telemetry.PlacementVerifying)
		if err := verify(target); err == nil {
			telemetry.ArtifactStart(ctx, 0)
			telemetry.Event(ctx, "placement.cache_hit", telemetry.Int("rank", rank))
			return target, nil
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return "", statErr
	}
	// A cache hit needs no transfer. Reject over-budget misses before eviction.
	if err := checkDownload(ctx, payload); err != nil {
		return "", err
	}
	if statErr == nil {
		if err := os.RemoveAll(target); err != nil {
			return "", err
		}
	}
	var evict CachePolicy
	if len(policy) != 0 {
		evict = policy[0]
	}
	available, err := fitCache(cache, needed, budget, true, evict)
	if err != nil {
		return "", err
	}
	temp, err := os.MkdirTemp(cache, partialPrefix)
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(temp)
	stage := stageDir(rank)
	if err := os.Mkdir(filepath.Join(temp, stage), 0700); err != nil {
		return "", err
	}
	telemetry.Placement(ctx, telemetry.PlacementDownloading)
	if err := prepare(temp, available); err != nil {
		return "", err
	}
	telemetry.Placement(ctx, telemetry.PlacementVerifying)
	if err := os.Rename(temp, target); err != nil {
		return "", err
	}
	return target, nil
}

func download(ctx context.Context, base, dir string, file File) error {
	href, err := url.JoinPath(base, url.PathEscape(file.Name))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	body, err := fetch(ctx, href)
	if err != nil {
		return fmt.Errorf("download %s: %w", file.Name, err)
	}
	defer body.Close()
	dst, err := os.OpenFile(filepath.Join(dir, file.Name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, hash, progressWriter{ctx}), io.LimitReader(body, file.Size+1))
	closeErr := dst.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if n != file.Size || hex.EncodeToString(hash.Sum(nil)) != file.Hash {
		return fmt.Errorf("artifact checksum or size mismatch for %s", file.Name)
	}
	return nil
}

type progressWriter struct{ ctx context.Context }

func (w progressWriter) Write(data []byte) (int, error) {
	telemetry.ArtifactProgress(w.ctx, len(data))
	return len(data), nil
}
