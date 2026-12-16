package discovery

import (
	"context"
	"log"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"
)

const (
	directDialTimeout  = 5 * time.Second
	directDialCooldown = time.Minute
	maxDirectDials     = 4
	maxDirectDialPeers = 128
)

type directDialLimiter struct {
	mu     sync.Mutex
	next   map[peer.ID]time.Time
	active int
}

func (l *directDialLimiter) start(id peer.ID, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.active >= maxDirectDials || now.Before(l.next[id]) {
		return false
	}
	maps.DeleteFunc(l.next, func(_ peer.ID, next time.Time) bool { return !now.Before(next) })
	if len(l.next) >= maxDirectDialPeers {
		return false
	}
	if l.next == nil {
		l.next = make(map[peer.ID]time.Time)
	}
	l.next[id] = now.Add(directDialCooldown)
	l.active++
	return true
}

func (l *directDialLimiter) finish() {
	l.mu.Lock()
	l.active--
	l.mu.Unlock()
}

// tryDirect keeps the current relayed stream alive while opening a direct
// connection for subsequent streams. libp2p prefers the direct connection once open.
func (n *Node) tryDirect(id peer.ID) {
	if n.ctx.Err() != nil || n.host.Network().Connectedness(id) == network.Connected {
		return
	}
	addresses := slices.DeleteFunc(slices.Clone(n.host.Peerstore().Addrs(id)), func(address multiaddr.Multiaddr) bool {
		_, err := address.ValueForProtocol(multiaddr.P_CIRCUIT)
		return err == nil
	})
	if len(addresses) == 0 || !n.directDials.start(id, time.Now()) {
		return
	}
	go func() {
		defer n.directDials.finish()
		ctx, cancel := context.WithTimeout(network.WithForceDirectDial(n.ctx, "mesh direct peer upgrade"), directDialTimeout)
		defer cancel()
		if err := n.host.Connect(ctx, peer.AddrInfo{ID: id, Addrs: addresses}); err != nil {
			if n.ctx.Err() == nil {
				log.Printf("direct connection to %s failed: %v", id, err)
			}
			return
		}
		log.Printf("direct connection established with %s", id)
	}()
}
