package artifact

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
)

// StageCachePresent is a cheap placement hint. The install path must still
// verify the cached stage under the cache lock before a worker can serve it.
func StageCachePresent(cache, key string, rank int) bool {
	if cache == "" || rank < 0 || len(key) != hex.EncodedLen(sha256.Size) || key != strings.ToLower(key) {
		return false
	}
	if _, err := hex.DecodeString(key); err != nil {
		return false
	}
	stage := stageDir(rank)
	root := filepath.Join(cache, key+"-"+stage)
	if info, err := os.Lstat(root); err != nil || !info.IsDir() {
		return false
	}
	if info, err := os.Lstat(filepath.Join(root, stage)); err != nil || !info.IsDir() {
		return false
	}
	info, err := os.Lstat(filepath.Join(root, manifestFile))
	return err == nil && info.Mode().IsRegular() && info.Size() != 0
}
