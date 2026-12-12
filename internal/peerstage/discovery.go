package peerstage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sync/errgroup"

	"mlx-inference-mesh/internal/inference"
)

// StageLookup is the address resolution the router needs for one slot.
type StageLookup func(ctx context.Context, model, bundle string, rank int) ([]string, error)

func NewDiscoveredRouter(model, manifestPath string, lookup StageLookup, credentials Credentials,
	checkpointRoot string, checkpointTTL time.Duration) (*Router, error) {
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("read discovery bundle manifest: %w", err)
	}
	var manifest struct {
		Format     string `json:"format"`
		StageCount int    `json:"stage_count"`
		LayerCount int    `json:"layer_count"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return nil, fmt.Errorf("decode discovery bundle manifest: %w", err)
	}
	if (manifest.Format != "" && manifest.Format != "safetensors") ||
		manifest.StageCount < 2 || manifest.StageCount > manifest.LayerCount {
		return nil, errors.New("-discovery-bundle must identify a staged Safetensors bundle")
	}
	digest := sha256.Sum256(raw)
	bundle := hex.EncodeToString(digest[:])
	candidates := func(ctx context.Context) ([][]string, error) {
		stages := make([][]string, manifest.StageCount)
		g, child := errgroup.WithContext(ctx)
		g.SetLimit(8)
		for rank := range stages {
			g.Go(func() error {
				addresses, err := lookup(child, model, bundle, rank)
				if err != nil {
					return fmt.Errorf("discover stage %d: %w", rank, err)
				}
				if len(addresses) == 0 {
					return fmt.Errorf("%w: no provider for stage %d", inference.ErrUnavailable, rank)
				}
				stages[rank] = addresses
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return nil, err
		}
		return stages, nil
	}
	return &Router{
		model: model, bundle: bundle, candidates: candidates, credentials: credentials,
		checkpointRoot: checkpointRoot, checkpointTTL: checkpointTTL,
	}, nil
}
