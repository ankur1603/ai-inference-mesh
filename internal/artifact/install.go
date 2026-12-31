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
const resumePrefix = ".mesh-stage-resume-"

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
	return cacheStage(ctx, cache, indexHash, rank, needed, budget, payload, false, policy, len(index.Stages), "", index.Bundle.Hash, func(path string) error {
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

type verifiedCacheOnlyKey struct{}
type repairStageCoverageKey struct{}

// WithStageCoverageRepair permits removing idle conflicts on a verified hit
// when the stage is needed for coverage. Read-only cache reuse takes precedence.
func WithStageCoverageRepair(ctx context.Context) context.Context {
	return context.WithValue(ctx, repairStageCoverageKey{}, true)
}

// WithVerifiedCacheOnly allows reuse of a validated cache entry, without
// downloading, evicting, or replacing the entry on a miss.
func WithVerifiedCacheOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, verifiedCacheOnlyKey{}, true)
}

func cacheStage(ctx context.Context, cache, key string, rank int, needed, budget, payload int64, resumable bool, policy []CachePolicy, count int, repo, bundle string,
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
	var incoming *incomingStage
	var evict CachePolicy
	if len(policy) > 0 && policy[0] != nil {
		evict = policy[0]
		incoming = &incomingStage{key: key, repo: repo, bundle: bundle, rank: rank, count: count}
	}
	checkHit := func() error {
		if incoming == nil {
			return nil
		}
		err := incoming.checkHit(cache)
		if ctx.Value(repairStageCoverageKey{}) == true && ctx.Value(verifiedCacheOnlyKey{}) != true &&
			count > 1 && errors.Is(err, ErrStageCoverage) {
			_, err = reclaimCache(cache, 0, 0, true, evict, "", incoming, true)
		}
		return err
	}
	if ctx.Value(verifiedCacheOnlyKey{}) == true {
		if needed > budget {
			return "", errors.New("stage exceeds the artifact cache disk budget")
		}
		telemetry.Placement(ctx, telemetry.PlacementVerifying)
		target := filepath.Join(cache, key+"-"+stageDir(rank))
		if err := verify(target); err != nil {
			return "", fmt.Errorf("verified stage cache required: %w", err)
		}
		if err := checkHit(); err != nil {
			return "", err
		}
		telemetry.ArtifactStart(ctx, 0)
		telemetry.Event(ctx, "placement.cache_hit", telemetry.Int("rank", rank))
		return target, nil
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
	resumeName := ""
	if resumable {
		resumeName = resumePrefix + filepath.Base(target)
	}
	_, statErr := os.Stat(target)
	if statErr == nil {
		telemetry.Placement(ctx, telemetry.PlacementVerifying)
		if err := verify(target); err == nil {
			if err := checkHit(); err != nil {
				return "", err
			}
			clearStageEvicted(cache, filepath.Base(target))
			if resumable {
				_ = os.RemoveAll(filepath.Join(cache, resumeName))
				_ = os.RemoveAll(filepath.Join(target, resumeMetadata))
			}
			telemetry.ArtifactStart(ctx, 0)
			telemetry.Event(ctx, "placement.cache_hit", telemetry.Int("rank", rank))
			return target, nil
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return "", statErr
	}
	// A cache hit needs no transfer. Reject over-budget misses before eviction.
	hasResume := false
	if resumable {
		info, err := os.Lstat(filepath.Join(cache, resumeName))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if err == nil && !info.IsDir() {
			return "", errors.New("artifact resume path is not a directory")
		}
		hasResume = err == nil
	}
	if !hasResume {
		if err := checkDownload(ctx, payload); err != nil {
			return "", err
		}
	}
	if statErr == nil {
		pin, err := openStagePin(cache, filepath.Base(target))
		if err != nil {
			return "", err
		}
		defer pin.Close()
		if locked, err := filelock.TryAcquire(pin); err != nil {
			return "", err
		} else if !locked {
			return "", errors.New("cannot replace stage cache files while a worker is using them")
		}
		if err := os.RemoveAll(target); err != nil {
			return "", err
		}
	}
	available, err := fitCacheExcluding(cache, needed, budget, true, evict, resumeName, incoming)
	if err != nil {
		return "", err
	}
	var temp string
	if resumable {
		temp = filepath.Join(cache, resumeName)
		if err := ensurePrivateDirectory(temp); err != nil {
			return "", err
		}
	} else {
		temp, err = os.MkdirTemp(cache, partialPrefix)
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(temp)
	}
	stage := stageDir(rank)
	if err := ensurePrivateDirectory(filepath.Join(temp, stage)); err != nil {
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
	clearStageEvicted(cache, filepath.Base(target))
	if resumable {
		_ = os.RemoveAll(filepath.Join(target, resumeMetadata))
	}
	return target, nil
}

func ensurePrivateDirectory(path string) error {
	err := os.Mkdir(path, 0700)
	if errors.Is(err, os.ErrExist) {
		info, err := os.Lstat(path)
		if err == nil && !info.IsDir() {
			return fmt.Errorf("artifact path is not a directory: %s", filepath.Base(path))
		}
		return err
	}
	return err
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
