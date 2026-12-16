package peerstage

import (
	"context"
	"fmt"
	"time"

	"golang.org/x/sync/errgroup"

	"ai-inference-mesh/internal/bundle"
)

// StageLookup is the address resolution the router needs for one slot.
type StageLookup func(ctx context.Context, model, bundle string, rank int) ([]string, error)

func NewDiscoveredRouter(model, manifestPath string, lookup, refresh StageLookup, credentials Credentials,
	checkpointRoot string, checkpointTTL time.Duration) (*Router, error) {
	manifest, err := bundle.Read(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("read discovery bundle: %w", err)
	}
	return NewCatalogRouter(model, manifest, lookup, refresh, credentials, checkpointRoot, checkpointTTL), nil
}

func NewCatalogRouter(model string, manifest bundle.Manifest, lookup, refresh StageLookup, credentials Credentials,
	checkpointRoot string, checkpointTTL time.Duration) *Router {
	candidates := func(ctx context.Context) ([][]string, error) {
		stages := make([][]string, manifest.Stages)
		g, child := errgroup.WithContext(ctx)
		g.SetLimit(8)
		for rank := range stages {
			g.Go(func() error {
				addresses, err := lookup(child, model, manifest.Digest, rank)
				if err != nil {
					return fmt.Errorf("discover stage %d: %w", rank, err)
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
		model: model, bundle: manifest.Digest, candidates: candidates, refresh: refresh, credentials: credentials,
		checkpointRoot: checkpointRoot, checkpointTTL: checkpointTTL,
	}
}
