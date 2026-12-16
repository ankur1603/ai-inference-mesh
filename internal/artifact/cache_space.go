package artifact

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

var ErrCacheFull = errors.New("model cache is full")

// CachePolicy may evict an artifact owned by this cache. Workers with a
// dedicated cache use it to retire obsolete, unpinned catalog entries.
type CachePolicy func(digest string, remove func() error) (removed bool, err error)

func fitCache(root string, needed, budget int64, stage bool, policy CachePolicy) (int64, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0, err
	}
	type entrySize struct {
		path, digest string
		bytes        int64
	}
	var used int64
	var artifacts []entrySize
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		var size int64
		err := filepath.WalkDir(path, func(_ string, item fs.DirEntry, err error) error {
			if err != nil || item.IsDir() {
				return err
			}
			info, err := item.Info()
			if err != nil {
				return err
			}
			size += info.Size()
			return nil
		})
		if err != nil {
			return 0, err
		}
		used += size
		if digest := ownedArtifact(entry, stage); size > 0 && digest != "" {
			artifacts = append(artifacts, entrySize{path, digest, size})
		}
	}
	if policy != nil && needed <= budget {
		for _, entry := range artifacts {
			if needed <= budget-used {
				break
			}
			removed, err := policy(entry.digest, func() error { return os.RemoveAll(entry.path) })
			if err != nil {
				return 0, err
			}
			if removed {
				used -= entry.bytes
			}
		}
	}
	if needed > budget-used {
		return 0, fmt.Errorf("%w: need %d bytes with %d available", ErrCacheFull, needed, max(0, budget-used))
	}
	return budget - used, nil
}

func ownedArtifact(entry fs.DirEntry, stage bool) string {
	var digest string
	if stage {
		hash, rawRank, ok := strings.Cut(entry.Name(), "-stage-")
		rank, err := strconv.Atoi(rawRank)
		if !entry.IsDir() || !ok || err != nil || rank < 0 || "stage-"+rawRank != stageDir(rank) {
			return ""
		}
		digest = hash
	} else {
		hash, ok := strings.CutSuffix(entry.Name(), ".gguf")
		if !entry.Type().IsRegular() || !ok {
			return ""
		}
		digest = hash
	}
	decoded, err := hex.DecodeString(digest)
	if err != nil || len(decoded) != sha256.Size || digest != strings.ToLower(digest) {
		return ""
	}
	return digest
}
