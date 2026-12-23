package artifact

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"

	"ai-inference-mesh/internal/telemetry"
)

func (p HubPlan) Install(ctx context.Context, cache, digest string, rank int, budget int64, policy ...CachePolicy) (string, error) {
	if rank < 0 || rank >= len(p.Stages) || p.verifyIdentity(p.Repo, p.Revision, digest, len(p.Stages)) != nil {
		return "", errors.New("invalid Hub stage")
	}
	needed, weights, estimated := p.Sizes(rank)
	raw, _ := json.Marshal(p)
	bundle, _, _ := p.Bundle()
	_, index := p.stageMetadata(rank, nil)
	stage := stageDir(rank)
	metadata := map[string][]byte{
		hubPlanFile: raw, manifestFile: bundle, filepath.Join(stage, "runtime.safetensors.index.json"): index,
	}
	files := p.sourceFiles(rank)
	if err := p.ValidateSelection(rank); err != nil {
		return "", err
	}
	return cacheStage(ctx, cache, digest, rank, needed, budget, estimated, policy, func(root string) error {
		for path, want := range metadata {
			got, err := os.ReadFile(filepath.Join(root, path))
			if err != nil || !bytes.Equal(got, want) {
				return fmt.Errorf("invalid cached Hub metadata %s", path)
			}
		}
		return p.verifyHubFiles(filepath.Join(root, stage), rank, files)
	}, func(temp string, available int64) error {
		telemetry.ArtifactStart(ctx, estimated)
		var wholeBytes int64
		for _, f := range files {
			wholeBytes += f.Size
		}
		telemetry.ArtifactSelection(ctx, weights, estimated, wholeBytes)
		installed, err := p.downloadStage(ctx, filepath.Join(temp, stage), rank, files, estimated, available-needed, weights)
		if err != nil {
			return err
		}
		partition, _ := p.stageMetadata(rank, installed)
		for path, content := range metadata {
			if err := os.WriteFile(filepath.Join(temp, path), content, 0600); err != nil {
				return err
			}
		}
		return os.WriteFile(filepath.Join(temp, stage, "partition.json"), partition, 0600)
	})
}

func (p HubPlan) downloadStage(ctx context.Context, dir string, rank int, files []File, expected, spare, weights int64) ([]File, error) {
	log.Printf("downloading approximately %d bytes from %s for stage %d (%d bytes of selected weights)", expected, p.Repo, rank, weights)
	base := hubURL(p.Repo, "resolve", p.Revision)
	var installed []File
	var downloaded int64
	var sliced, whole int
	// Reserve all planned payloads before spending spare bytes on recovery.
	for _, file := range files {
		if plan, ok := p.rangesForShard(rank, file); ok {
			address, err := url.JoinPath(base, url.PathEscape(file.Name))
			if err != nil {
				return nil, err
			}
			got, transferred, err := downloadShardRanges(ctx, address, dir, file, plan)
			if err != nil && !p.Adaptive && ctx.Err() == nil {
				var local *os.PathError
				if !errors.As(err, &local) {
					telemetry.ArtifactEvent(ctx, "range_failure")
					expected += transferred
					if budgetErr := checkDownload(ctx, expected); budgetErr != nil {
						return nil, budgetErr
					}
					telemetry.ArtifactExpected(ctx, expected)
					telemetry.ArtifactEvent(ctx, "retry")
					downloaded += transferred
					got, transferred, err = downloadShardRanges(ctx, address, dir, file, plan)
				}
			}
			downloaded += transferred
			if err == nil {
				installed = append(installed, got)
				sliced++
				continue
			}
			var localErr *os.PathError
			if ctx.Err() != nil || errors.As(err, &localErr) {
				return nil, err
			}
			telemetry.ArtifactEvent(ctx, "range_failure")
			if !p.Adaptive {
				return nil, fmt.Errorf("strict range download of %s failed: %w", file.Name, err)
			}
			extra := file.Size - plan.size
			if extra > spare {
				return nil, fmt.Errorf("whole shard fallback for %s needs %d more bytes of cache capacity: %w", file.Name, extra, err)
			}
			spare -= extra
			expected += file.Size + transferred - plan.download
			if err := checkDownload(ctx, expected); err != nil {
				return nil, err
			}
			telemetry.ArtifactEvent(ctx, "fallback")
			telemetry.ArtifactExpected(ctx, expected)
			log.Printf("range fetch for %s failed; downloading the whole verified shard: %v", file.Name, err)
		}
		if !p.Adaptive && isWeight(file.Name) {
			return nil, fmt.Errorf("strict download refused whole shard %s", file.Name)
		}
		if err := download(ctx, base, dir, file); err != nil {
			return nil, err
		}
		downloaded += file.Size
		installed = append(installed, file)
		if isWeight(file.Name) {
			whole++
		}
	}
	log.Printf("stage %d downloaded %d bytes (%d sliced shards, %d whole shards)", rank, downloaded, sliced, whole)
	return installed, nil
}

func (p HubPlan) verifyHubFiles(dir string, rank int, files []File) error {
	raw, err := os.ReadFile(filepath.Join(dir, "partition.json"))
	if err != nil || len(raw) > maxHubMetadata {
		return errors.New("invalid Hub partition metadata")
	}
	var partition struct {
		Files []File `json:"files"`
	}
	if json.Unmarshal(raw, &partition) != nil || len(partition.Files) != len(files) {
		return errors.New("invalid Hub partition file records")
	}
	expected, _ := p.stageMetadata(rank, partition.Files)
	if !bytes.Equal(raw, expected) {
		return errors.New("Hub partition metadata differs from the signed stage plan")
	}
	for i, file := range files {
		record := partition.Files[i]
		if record.Name != file.Name || !validateFile(record) {
			return fmt.Errorf("invalid cached Hub file record %s", file.Name)
		}
		path := filepath.Join(dir, file.Name)
		if record != file || (!p.Adaptive && isWeight(file.Name)) {
			plan, ok := p.rangesForShard(rank, file)
			if !ok || record.Size != plan.size || !fileHasHeader(path, plan.header) {
				return fmt.Errorf("cached Hub slice %s differs from the signed layout", file.Name)
			}
		}
		got, err := fileRecord(dir, file.Name)
		if err != nil || got != record {
			return fmt.Errorf("invalid cached Hub file %s", file.Name)
		}
	}
	return nil
}

func fileHasHeader(path string, want []byte) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	raw := make([]byte, len(want))
	_, err = io.ReadFull(file, raw)
	return err == nil && bytes.Equal(raw, want)
}

// ValidateSelection fails closed before an invalid plan can become a whole-file request.
func (p HubPlan) ValidateSelection(rank int) error {
	if p.Hybrid != nil && p.Adaptive {
		return errors.New("hybrid text stages require strict downloads")
	}
	if p.Adaptive {
		return nil
	}
	if p.Version != HubRangeVersion {
		return errors.New("strict downloads require tensor offsets; reapprove the Hub model or explicitly enable adaptive downloads")
	}
	stage := p.Stages[rank]
	count := 0
	var size int64
	for _, file := range p.sourceFiles(rank) {
		if !isWeight(file.Name) {
			continue
		}
		plan, ok := p.rangesForShard(rank, file)
		if !ok {
			return fmt.Errorf("invalid strict tensor ranges for %s", file.Name)
		}
		count += len(plan.tensors)
		size += plan.download
	}
	if count == 0 || count != len(stage.Tensors) || size != stage.Weights {
		return errors.New("incomplete strict tensor selection")
	}
	return nil
}

type downloadLimitKey struct{}

// WithDownloadLimit bounds artifact payload bytes per installation, including retries.
func WithDownloadLimit(ctx context.Context, limit int64) context.Context {
	return context.WithValue(ctx, downloadLimitKey{}, limit)
}
func checkDownload(ctx context.Context, size int64) error {
	limit, ok := ctx.Value(downloadLimitKey{}).(int64)
	if ok && (size < 0 || size > limit) {
		return fmt.Errorf("stage download needs %d bytes, exceeding download budget of %d", size, limit)
	}
	return nil
}
