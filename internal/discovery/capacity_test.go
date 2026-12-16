package discovery

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"ai-inference-mesh/internal/placement"
)

func TestCapacityOffersReflectLiveWorkers(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if errors.Is(err, os.ErrPermission) {
		t.Skip("loopback TCP prohibited")
	}
	if err != nil {
		t.Fatal(err)
	}
	listener.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	open := func(seeds ...string) *Node {
		t.Helper()
		node, err := Open(ctx, Config{Cluster: t.Name(), Listen: "/ip4/127.0.0.1/tcp/0",
			Identity: filepath.Join(t.TempDir(), "peer.key"), Seeds: seeds})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(node.Close)
		return node
	}
	owner := open()
	addresses, err := peer.AddrInfoToP2pAddrs(&peer.AddrInfo{ID: owner.host.ID(), Addrs: owner.host.Addrs()})
	if err != nil || len(addresses) == 0 {
		t.Fatalf("owner addresses: %v, %v", addresses, err)
	}
	worker := open(addresses[0].String())
	offer := placement.Offer{Host: strings.Repeat("71", 16), Memory: 2 << 30, Weights: 1 << 30, Disk: 3 << 30}
	offered, withdraw := context.WithCancel(ctx)
	defer withdraw()
	worker.AdvertiseCapacity(offered, func(context.Context) (placement.Offer, error) { return offer, nil })
	await := func(want int) {
		t.Helper()
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			offers := owner.CapacityOffers(ctx)
			if len(offers) == want && (want == 0 || offers[0] == offer) {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("got %v, wanted %d offers", offers, want)
			case <-ticker.C:
			}
		}
	}
	await(1)
	withdraw()
	await(0)
}
