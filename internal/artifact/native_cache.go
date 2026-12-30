package artifact

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const nativeQ8Filename = "stage.gguf"

type NativeQ8Stage struct {
	Path  string
	Bytes int64
}

func nativeQ8Digest(path string) (NativeQ8Stage, string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return NativeQ8Stage{}, "", err
	}
	if !info.Mode().IsRegular() || info.Size() < 32 {
		return NativeQ8Stage{}, "", errors.New("invalid native GGUF cache file")
	}
	file, err := os.Open(path)
	if err != nil {
		return NativeQ8Stage{}, "", err
	}
	defer file.Close()
	var magic [4]byte
	if _, err := io.ReadFull(file, magic[:]); err != nil {
		return NativeQ8Stage{}, "", err
	}
	if string(magic[:]) != "GGUF" {
		return NativeQ8Stage{}, "", errors.New("invalid native GGUF header")
	}
	hash := sha256.New()
	_, _ = hash.Write(magic[:])
	n, err := io.Copy(hash, file)
	if err != nil {
		return NativeQ8Stage{}, "", err
	}
	if n+4 != info.Size() {
		return NativeQ8Stage{}, "", errors.New("native GGUF changed during verification")
	}
	return NativeQ8Stage{Path: path, Bytes: info.Size()}, hex.EncodeToString(hash.Sum(nil)), nil
}

func cachedNativeQ8(dir string) (NativeQ8Stage, error) {
	record, err := os.Open(filepath.Join(dir, "sha256"))
	if err != nil {
		return NativeQ8Stage{}, err
	}
	defer record.Close()
	want, err := io.ReadAll(io.LimitReader(record, 65))
	if err != nil {
		return NativeQ8Stage{}, err
	}
	got, digest, err := nativeQ8Digest(filepath.Join(dir, nativeQ8Filename))
	if err != nil {
		return NativeQ8Stage{}, err
	}
	if strings.TrimSpace(string(want)) != digest {
		return NativeQ8Stage{}, errors.New("native GGUF checksum mismatch")
	}
	return got, nil
}

// EnsureNativeQ8 stores a derivative beside its verified source. The caller
// holds a stage pin while converting. The installer lock makes the output
// count toward the same disk quota and serializes competing conversions.
func EnsureNativeQ8(ctx context.Context, root string, rank int, budget int64,
	estimate func(path string) (int64, error), convert func(path string, limit int64) error) (NativeQ8Stage, bool, error) {
	if rank < 0 || stageCacheDigest(filepath.Base(root)) == "" {
		return NativeQ8Stage{}, false, errors.New("invalid native stage cache directory")
	}
	cache := filepath.Dir(root)
	target := filepath.Join(root, fmt.Sprintf(".native-q8-v1-%d", rank))
	if stage, err := cachedNativeQ8(target); err == nil {
		return stage, true, nil
	}
	scratch, err := OpenStageScratch(ctx, cache, budget)
	if err != nil {
		return NativeQ8Stage{}, false, err
	}
	defer scratch.Close()
	pending := filepath.Join(scratch.Dir, "q8")
	if err := os.Mkdir(pending, 0700); err != nil {
		return NativeQ8Stage{}, false, err
	}
	output := filepath.Join(pending, nativeQ8Filename)
	limit, err := estimate(output)
	if err != nil {
		return NativeQ8Stage{}, false, err
	}
	var result NativeQ8Stage
	reused := false
	err = scratch.Write(limit, func() error {
		if stage, err := cachedNativeQ8(target); err == nil {
			result, reused = stage, true
			return nil
		}
		if err := convert(output, limit); err != nil {
			return err
		}
		stage, digest, err := nativeQ8Digest(output)
		if err != nil {
			return err
		}
		if stage.Bytes > limit {
			return ErrCacheFull
		}
		if err := os.WriteFile(filepath.Join(pending, "sha256"), []byte(digest), 0600); err != nil {
			return err
		}
		if err := os.RemoveAll(target); err != nil {
			return err
		}
		if err := os.Rename(pending, target); err != nil {
			return err
		}
		stage.Path = filepath.Join(target, nativeQ8Filename)
		result = stage
		return nil
	})
	return result, reused, err
}
