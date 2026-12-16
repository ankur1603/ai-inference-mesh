package discovery

import (
	"context"
	"encoding/json"
	"time"

	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
	"ai-inference-mesh/internal/placement"
)

func (n *Node) capacityKey() cid.Cid {
	digest, _ := multihash.Sum([]byte(string(n.protocol)+"/capacity/1"), multihash.SHA2_256, -1)
	return cid.NewCidV1(cid.Raw, digest)
}

// AdvertiseCapacity publishes a live offer through the existing peer resolver.
func (n *Node) AdvertiseCapacity(ctx context.Context, offer func(context.Context) (placement.Offer, error)) {
	key := n.capacityKey()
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

func (n *Node) CapacityOffers(ctx context.Context) []placement.Offer {
	key := n.capacityKey()
	var offers []placement.Offer
	if value, ok := n.capacity.Load(key.String()); ok {
		if offer, err := value.(func(context.Context) (placement.Offer, error))(ctx); err == nil && offer.Valid() {
			offers = append(offers, offer)
		}
	}
	for _, response := range n.providerResponses(ctx, key, 64) {
		var offer placement.Offer
		if json.Unmarshal([]byte(response.value), &offer) == nil && offer.Valid() {
			offers = append(offers, offer)
		}
	}
	return offers
}
