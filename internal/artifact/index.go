// Package artifact publishes and installs the files needed by an MLX stage.
package artifact

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"ai-inference-mesh/internal/bundle"
)

const (
	IndexFile    = "mesh-artifacts.json"
	manifestFile = "bundle-manifest.json"
	maxMetadata  = 2 << 20
	maxStages    = 256
)

type File struct {
	Name string `json:"name"`
	Size int64  `json:"bytes"`
	Hash string `json:"sha256"`
}

type Index struct {
	Version int      `json:"version"`
	Bundle  File     `json:"bundle"`
	Stages  [][]File `json:"stages"`
	raw     []byte
}

func (i Index) Sizes(rank int) (disk, weights int64) {
	disk = i.Bundle.Size + int64(len(i.raw))
	for _, file := range i.Stages[rank] {
		disk += file.Size
		if isWeight(file.Name) {
			weights += file.Size
		}
	}
	return disk, weights
}

func isWeight(name string) bool {
	return strings.HasPrefix(name, "model") && strings.HasSuffix(name, ".safetensors")
}

func validFileName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00")
}

func validateFile(file File) bool {
	hash, err := hex.DecodeString(file.Hash)
	return validFileName(file.Name) && file.Size >= 0 && file.Size <= 1<<40 &&
		err == nil && len(hash) == sha256.Size && file.Hash == strings.ToLower(file.Hash)
}

func (i Index) validate() error {
	if i.Version != 1 || i.Bundle.Name != manifestFile || !validateFile(i.Bundle) ||
		i.Bundle.Size < 1 || i.Bundle.Size > maxMetadata || len(i.Stages) < 2 || len(i.Stages) > maxStages {
		return errors.New("invalid artifact index")
	}
	for rank, files := range i.Stages {
		if len(files) > 1024 {
			return fmt.Errorf("too many files in stage %d", rank)
		}
		required := map[string]bool{"config.json": false, "partition.json": false, "runtime.safetensors.index.json": false}
		seen := make(map[string]bool)
		hasWeights := false
		for _, file := range files {
			if !validateFile(file) || seen[file.Name] {
				return fmt.Errorf("invalid artifact file %q in stage %d", file.Name, rank)
			}
			seen[file.Name] = true
			required[file.Name] = true
			hasWeights = hasWeights || isWeight(file.Name)
		}
		if !hasWeights || !required["config.json"] || !required["partition.json"] || !required["runtime.safetensors.index.json"] {
			return fmt.Errorf("stage %d is missing MLX runtime files", rank)
		}
	}
	return nil
}

func fileRecord(dir, name string) (File, error) {
	if !validFileName(name) {
		return File{}, fmt.Errorf("invalid artifact filename %q", name)
	}
	path := filepath.Join(dir, name)
	entry, err := os.Lstat(path)
	if err != nil {
		return File{}, err
	}
	if !entry.Mode().IsRegular() {
		return File{}, fmt.Errorf("artifact %q must be a regular nonsymlink file", name)
	}
	f, err := os.Open(path)
	if err != nil {
		return File{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return File{}, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(entry, info) {
		return File{}, fmt.Errorf("artifact %q must be a regular file", name)
	}
	hash := sha256.New()
	size, err := io.Copy(hash, f)
	if err != nil {
		return File{}, err
	}
	return File{Name: name, Size: size, Hash: hex.EncodeToString(hash.Sum(nil))}, nil
}

// WriteIndex records exactly the runtime files needed to start each stage.
func WriteIndex(root string) error {
	bundleFile, err := fileRecord(root, manifestFile)
	if err != nil {
		return err
	}
	manifest, err := bundle.Read(filepath.Join(root, manifestFile))
	if err != nil {
		return err
	}
	if manifest.Digest != bundleFile.Hash || manifest.Stages > maxStages {
		return errors.New("bundle changed during indexing or has too many stages")
	}
	index := Index{Version: 1, Bundle: bundleFile, Stages: make([][]File, manifest.Stages)}
	for rank := range index.Stages {
		dir := filepath.Join(root, stageDir(rank))
		data, err := os.ReadFile(filepath.Join(dir, "partition.json"))
		if err != nil {
			return err
		}
		var partition struct {
			Assets []string `json:"assets"`
			Files  []File   `json:"files"`
		}
		if err := json.Unmarshal(data, &partition); err != nil {
			return err
		}
		files := append(partition.Assets, "partition.json", "runtime.safetensors.index.json")
		weights := make(map[string]File)
		if _, err := os.Stat(filepath.Join(dir, "model.safetensors.index.json")); err == nil {
			files = append(files, "model.safetensors.index.json")
		}
		for _, file := range partition.Files {
			if isWeight(file.Name) && validFileName(file.Name) {
				files = append(files, file.Name)
				weights[file.Name] = file
			}
		}
		slices.Sort(files)
		for _, name := range slices.Compact(files) {
			file, err := fileRecord(dir, name)
			if err != nil {
				return err
			}
			if expected, ok := weights[name]; ok && expected != file {
				return fmt.Errorf("stage %d weight shard %s differs from partition.json", rank, name)
			}
			index.Stages[rank] = append(index.Stages[rank], file)
		}
	}
	if err := index.validate(); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(index, "", "  ")
	if err != nil {
		return err
	}
	if len(raw)+1 > maxMetadata {
		return errors.New("artifact index exceeds 2 MiB")
	}
	tmp, err := os.CreateTemp(root, ".artifacts-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(append(raw, '\n'))
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp.Name(), filepath.Join(root, IndexFile))
}

func stageDir(rank int) string { return fmt.Sprintf("stage-%03d", rank) }

func validOrigin(u *url.URL) bool {
	if u.User != nil || u.Hostname() == "" {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		return u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1"
	default:
		return false
	}
}

func ValidateURL(value string) error {
	u, err := url.Parse(value)
	if err != nil || !validOrigin(u) || u.Fragment != "" || u.RawQuery != "" || path.Base(u.Path) != IndexFile {
		return errors.New("artifact URL must point to mesh-artifacts.json over HTTPS or loopback HTTP")
	}
	return nil
}

var client = &http.Client{
	CheckRedirect: checkArtifactRedirect,
	Transport:     artifactTransport(),
}

func artifactTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = dialArtifact
	transport.ResponseHeaderTimeout = 20 * time.Second
	return transport
}

func fetch(ctx context.Context, href string) (io.ReadCloser, error) {
	req, err := artifactRequest(ctx, href)
	if err != nil {
		return nil, err
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, fmt.Errorf("artifact server returned HTTP %d", res.StatusCode)
	}
	return res.Body, nil
}

func FetchIndex(ctx context.Context, href string) (Index, string, error) {
	if err := ValidateURL(href); err != nil {
		return Index{}, "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	body, err := fetch(ctx, href)
	if err != nil {
		return Index{}, "", err
	}
	defer body.Close()
	raw, err := io.ReadAll(io.LimitReader(body, maxMetadata+1))
	if err != nil {
		return Index{}, "", err
	}
	return parseIndex(raw)
}

// CachedIndex reuses authenticated metadata from a previous stage installation.
func CachedIndex(cache, expected string) (Index, error) {
	entries, err := os.ReadDir(cache)
	if err != nil {
		return Index{}, err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), expected+"-stage-") {
			continue
		}
		f, err := os.Open(filepath.Join(cache, entry.Name(), IndexFile))
		if err != nil {
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(f, maxMetadata+1))
		f.Close()
		if err != nil {
			continue
		}
		index, hash, err := parseIndex(raw)
		if err == nil && hash == expected {
			return index, nil
		}
	}
	return Index{}, errors.New("no verified artifact index in cache")
}

func parseIndex(raw []byte) (Index, string, error) {
	if len(raw) > maxMetadata {
		return Index{}, "", errors.New("artifact index exceeds 2 MiB")
	}
	var index Index
	if err := json.Unmarshal(raw, &index); err != nil {
		return Index{}, "", err
	}
	if err := index.validate(); err != nil {
		return Index{}, "", err
	}
	hash := sha256.Sum256(raw)
	index.raw = raw
	return index, hex.EncodeToString(hash[:]), nil
}
