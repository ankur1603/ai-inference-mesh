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

	"ai-inference-mesh/internal/placement"
	"github.com/libp2p/go-libp2p/core/peer"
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

func TestNativeOfferUsesSeparateDiscoveryKey(t *testing.T) {
	n, err := Open(t.Context(), Config{Cluster: t.Name(), Listen: "/ip4/127.0.0.1/tcp/0", Identity: filepath.Join(t.TempDir(), "worker.key")})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	o := placement.Offer{Host: strings.Repeat("12", 16), Memory: 8 << 30, Weights: 4 << 30, Disk: 16 << 30,
		RuntimeProfile: placement.RuntimeProfile{Version: 1, Runtime: "llama.cpp", OS: "windows"}}
	n.AdvertiseMiddleCapacity(t.Context(), func(context.Context) (placement.Offer, error) { return o, nil })
	if _, exists := n.capacity.Load(n.capacityKey("1").String()); exists {
		t.Fatal("native worker advertised on legacy channel")
	}
	offers := n.CapacityOffers(t.Context())
	if len(offers) != 1 || offers[0] != o {
		t.Fatalf("native offer missing: %v", offers)
	}
}

func TestNativeEndpointsPreserveLegacyMiddleOffer(t *testing.T) {
	n, err := Open(t.Context(), Config{Cluster: t.Name(), Listen: "/ip4/127.0.0.1/tcp/0", Identity: filepath.Join(t.TempDir(), "worker.key")})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	endpoint := placement.Offer{Host: strings.Repeat("12", 16), Memory: 8 << 30, Weights: 4 << 30, Disk: 16 << 30,
		RuntimeProfile: placement.RuntimeProfile{Version: 1, Runtime: "llama.cpp", OS: "windows", NativeEndpoints: true}}
	n.AdvertiseNativeEndpointCapacity(t.Context(), func(context.Context) (placement.Offer, error) { return endpoint, nil })
	offers := n.CapacityOffers(t.Context())
	if len(offers) != 1 || offers[0] != endpoint {
		t.Fatalf("upgraded worker must appear once, with endpoint support: %v", offers)
	}
	legacy, ok := n.capacity.Load(n.capacityKey("middle-1").String())
	if !ok {
		t.Fatal("upgraded native worker dropped the legacy middle offer")
	}
	want := endpoint
	want.NativeEndpoints = false
	if got, err := legacy.(func(context.Context) (placement.Offer, error))(t.Context()); err != nil || got != want {
		t.Fatalf("legacy view = %v, %v", got, err)
	}
}
