package main

import (
	"context"
	"errors"
	"path/filepath"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/peerstage"
)

// openClusterNode owns discovery and catalog sync for both requesters and workers.
func openClusterNode(ctx context.Context, config discovery.Config, store *cluster.Store, state,
	source string, syncCatalog, memberStreams bool, creds peerstage.Credentials) (*discovery.Node, peerstage.Credentials, func(), error) {
	if store != nil {
		desc := store.Descriptor
		config.Cluster = desc.Body.ID
		config.Seeds = append(config.Seeds, desc.Body.Seeds...)
		config.CatalogValidator = desc
		if config.Identity == "" {
			config.Identity = filepath.Join(state, "peer.identity")
		}
	}
	if config.Cluster == "" {
		return nil, creds, func() {}, nil
	}
	memberStreams = memberStreams || len(config.RelaySeeds) != 0
	if memberStreams {
		if store == nil {
			return nil, creds, nil, errors.New("membership transport requires a cluster state")
		}
		var err error
		config.PeerKey, err = creds.MembershipKey(config.Cluster)
		if err != nil {
			return nil, creds, nil, err
		}
		certificate, verify := creds.DiscoveryProof(config.Cluster)
		config.Membership = &discovery.Membership{Certificate: certificate, Verify: verify, CanServe: creds.CanServe}
	}
	node, err := discovery.Open(ctx, config)
	if err != nil {
		return nil, creds, nil, err
	}
	if memberStreams {
		creds = creds.WithPeerStreams(node.WholeStreams(), node.StageStreams(), config.Cluster)
		creds = creds.WithStageServices(func(service string) peerstage.PeerStreams { return node.StageServiceStreams(service) })
	}
	closeNode := node.Close
	if store != nil && syncCatalog {
		syncCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			store.Sync(syncCtx, node, source)
		}()
		closeNode = func() {
			cancel()
			<-done
			node.Close()
		}
	}
	return node, creds, closeNode, nil
}
