package discovery

import (
	"context"
	"log"
	"slices"
	"time"

	"github.com/libp2p/go-libp2p/core/event"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/host/eventbus"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/client"
	"github.com/multiformats/go-multiaddr"
)

func (n *Node) startRelayReservations(relays []peer.AddrInfo) error {
	emit, err := n.host.EventBus().Emitter(new(event.EvtAutoRelayAddrsUpdated), eventbus.Stateful)
	if err != nil {
		return err
	}
	go func() {
		defer emit.Close()
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		expiries := make(map[peer.ID]time.Time, len(relays))
		circuit := multiaddr.StringCast("/p2p-circuit")
		var last []multiaddr.Multiaddr
		for n.ctx.Err() == nil {
			var active []multiaddr.Multiaddr
			for _, relay := range relays {
				if n.host.Network().Connectedness(relay.ID) != network.Connected || time.Until(expiries[relay.ID]) < time.Minute {
					ctx, cancel := context.WithTimeout(n.ctx, 4*time.Second)
					reservation, err := client.Reserve(ctx, n.host, relay)
					cancel()
					if err != nil {
						if n.host.Network().Connectedness(relay.ID) != network.Connected || time.Until(expiries[relay.ID]) <= 0 {
							delete(expiries, relay.ID)
							continue
						}
					} else {
						expiries[relay.ID] = reservation.Expiration
					}
				}
				addresses, err := peer.AddrInfoToP2pAddrs(&relay)
				if err == nil {
					for _, address := range addresses {
						active = append(active, address.Encapsulate(circuit))
					}
				}
			}
			if !slices.EqualFunc(active, last, func(a, b multiaddr.Multiaddr) bool { return a.Equal(b) }) {
				last = active
				if emit.Emit(event.EvtAutoRelayAddrsUpdated{RelayAddrs: active}) == nil {
					log.Printf("WAN relay paths: %v", active)
				}
			}
			select {
			case <-n.ctx.Done():
			case <-ticker.C:
			}
		}
	}()
	return nil
}
