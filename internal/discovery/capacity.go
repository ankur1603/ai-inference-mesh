package discovery

import (
	"context"
	"encoding/json"
	"time"

	"ai-inference-mesh/internal/placement"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
)

func (n *Node) capacityKey(kind string) cid.Cid {
	digest, _ := multihash.Sum([]byte(string(n.protocol)+"/capacity/"+kind), multihash.SHA2_256, -1)
	return cid.NewCidV1(cid.Raw, digest)
}

// AdvertiseCapacity publishes a live offer through the existing peer resolver.
func (n *Node) AdvertiseCapacity(ctx context.Context, offer func(context.Context) (placement.Offer, error)) {
	n.advertiseCapacity(ctx, "1", offer)
}

// Separate keys keep old catalog authors from treating a middle-only
// worker as an MLX endpoint.
func (n *Node) AdvertiseMiddleCapacity(ctx context.Context, offer func(context.Context) (placement.Offer, error)) {
	n.advertiseCapacity(ctx, "middle-1", offer)
}

func (n *Node) advertiseCapacity(ctx context.Context, kind string, offer func(context.Context) (placement.Offer, error)) {
	if n.requireWorker() != nil {
		return
	}
	key := n.capacityKey(kind)
	n.capacity.Store(key.String(), offer)
	go func() {
		defer n.capacity.Delete(key.String())
		for ctx.Err() == nil && n.ctx.Err() == nil {
			query, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := n.dht.Provide(query, key, true)
			cancel()
			delay := 30 * time.Second
			if err != nil {
				delay = 3 * time.Second
			}
			select {
			case <-ctx.Done():
				return
			case <-n.ctx.Done():
				return
			case <-time.After(delay):
			}
		}
	}()
}

type CapacityProvider struct {
	Peer  string
	Offer placement.Offer
}

func (n *Node) CapacityOffers(ctx context.Context) []placement.Offer {
	providers := n.CapacityProviders(ctx)
	offers := make([]placement.Offer, 0, len(providers))
	for _, provider := range providers {
		offers = append(offers, provider.Offer)
	}
	return offers
}

func (n *Node) CapacityProviders(ctx context.Context) []CapacityProvider {
	var offers []CapacityProvider
	for _, kind := range []string{"1", "middle-1"} {
		key := n.capacityKey(kind)
		valid := func(o placement.Offer) bool { return o.Valid() && o.MiddleOnly() == (kind == "middle-1") }
		if value, ok := n.capacity.Load(key.String()); ok {
			if offer, err := value.(func(context.Context) (placement.Offer, error))(ctx); err == nil && valid(offer) {
				offers = append(offers, CapacityProvider{Peer: n.ID(), Offer: offer})
			}
		}
		for _, response := range n.providerResponses(ctx, key, 64) {
			var offer placement.Offer
			if json.Unmarshal([]byte(response.value), &offer) == nil && valid(offer) {
				offers = append(offers, CapacityProvider{Peer: response.id.String(), Offer: offer})
			}
		}
	}
	return offers
}
