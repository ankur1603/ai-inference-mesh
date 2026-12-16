package artifact

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"ai-inference-mesh/internal/filelock"
)

var ErrGGUFTransfer = errors.New("invalid GGUF transfer")

const ggufPartial = ".gguf-partial-"

func InspectGGUF(path string) (string, int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", 0, errors.New("expected a regular GGUF file")
	}
	var magic [4]byte
	if _, err := io.ReadFull(file, magic[:]); err != nil || string(magic[:]) != "GGUF" {
		return "", 0, errors.New("invalid GGUF header")
	}
	hash := sha256.New()
	_, _ = hash.Write(magic[:])
	n, err := io.Copy(hash, file)
	if err != nil || n+4 != info.Size() {
		return "", 0, errors.New("could not hash complete GGUF file")
	}
	return hex.EncodeToString(hash.Sum(nil)), info.Size(), nil
}

// CacheGGUF downloads one catalog-approved file and exposes it only after verification.
func CacheGGUF(ctx context.Context, dir, digest string, size, budget int64, fetch func() (io.ReadCloser, error), policy ...CachePolicy) (string, error) {
	decoded, err := hex.DecodeString(digest)
	if err != nil || len(decoded) != sha256.Size || size < 4 || size > 1<<40 || size > budget {
		return "", errors.New("invalid GGUF identity or insufficient cache budget")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	lock, err := os.OpenFile(filepath.Join(dir, ".gguf.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if err := filelock.Acquire(ctx, lock); err != nil {
		return "", err
	}
	target := filepath.Join(dir, digest+".gguf")
	if actual, bytes, err := InspectGGUF(target); err == nil && actual == digest && bytes == size {
		return target, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		info, statErr := os.Lstat(target)
		if statErr != nil || !info.Mode().IsRegular() {
			return "", errors.New("existing GGUF cache entry failed verification")
		}
		if err := os.Remove(target); err != nil {
			return "", err
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if entry.Type().IsRegular() && strings.HasPrefix(entry.Name(), ggufPartial) {
			if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
				return "", err
			}
		}
	}
	var evict CachePolicy
	if len(policy) != 0 {
		evict = policy[0]
	}
	if _, err := fitCache(dir, size, budget, false, evict); err != nil {
		return "", err
	}
	body, err := fetch()
	if err != nil {
		return "", err
	}
	defer body.Close()
	temp, err := os.CreateTemp(dir, ggufPartial)
	if err != nil {
		return "", err
	}
	defer os.Remove(temp.Name())
	n, err := io.Copy(temp, io.LimitReader(body, size+1))
	closeErr := temp.Close()
	if err != nil || closeErr != nil || n != size {
		return "", ErrGGUFTransfer
	}
	if actual, _, err := InspectGGUF(temp.Name()); err != nil || actual != digest {
		return "", ErrGGUFTransfer
	}
	if err := os.Rename(temp.Name(), target); err != nil {
		return "", err
	}
	return target, nil
}
