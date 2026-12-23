package discovery

import (
	"context"
	"log"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ipfs/go-cid"
	"golang.org/x/sync/errgroup"
)

const (
	networkCheckInterval  = 2 * time.Second
	networkRecoveryWindow = 20 * time.Second
	maxRecoveryStagePeers = 4
)

type networkRecovery struct {
	mu   sync.Mutex
	wake chan struct{}
}

func newNetworkRecovery() *networkRecovery {
	return &networkRecovery{wake: make(chan struct{})}
}

func (r *networkRecovery) changed() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.wake
}

func (r *networkRecovery) reannounce() {
	r.mu.Lock()
	defer r.mu.Unlock()
	close(r.wake)
	r.wake = make(chan struct{})
}

// WireGuard keeps its tunnel IP across a Wi-Fi change. Track the host's
// interface addresses so discovery also reacts when its bound IP stays fixed.
func interfaceAddresses() (string, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	var addresses []string
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			return "", err
		}
		for _, addr := range addrs {
			ip, _, err := net.ParseCIDR(addr.String())
			if err == nil && ip.IsGlobalUnicast() {
				addresses = append(addresses, iface.Name+"="+addr.String())
			}
		}
	}
	slices.Sort(addresses)
	return strings.Join(addresses, "\n"), nil
}

func (n *Node) watchNetwork() {
	previous, snapshotErr := interfaceAddresses()
	connected := len(n.host.Network().Peers()) != 0
	var retryUntil time.Time
	ticker := time.NewTicker(networkCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-n.ctx.Done():
			return
		case now := <-ticker.C:
			current, err := interfaceAddresses()
			if err == nil {
				if snapshotErr == nil && previous != current {
					log.Print("network addresses changed; retrying Mesh discovery")
					retryUntil = now.Add(networkRecoveryWindow)
					n.recovery.reannounce()
				}
				previous, snapshotErr = current, nil
			}
			hasPeers := len(n.host.Network().Peers()) != 0
			if hasPeers && !connected {
				n.recovery.reannounce()
			}
			connected = hasPeers
			if now.Before(retryUntil) {
				n.connectSeeds(*n.seeds.Load())
			}
		}
	}
}

// A connected peer can answer the existing stage lookup over its authenticated
// stream while the DHT is learning provider records again. Callers still
// validate the stage and verify readiness before using it.
func (n *Node) connectedStageProviders(ctx context.Context, key cid.Cid) []providerResponse {
	peers := n.host.Network().Peers()
	peers = peers[:min(len(peers), maxRecoveryStagePeers)]
	answers := make([]providerResponse, len(peers))
	var group errgroup.Group
	for i, id := range peers {
		group.Go(func() error {
			info := n.host.Peerstore().PeerInfo(id)
			if value, err := n.queryProvider(ctx, info, key); err == nil {
				answers[i] = providerResponse{id, value}
			}
			return nil
		})
	}
	_ = group.Wait()
	return slices.DeleteFunc(answers, func(answer providerResponse) bool { return answer.id == "" })
}
