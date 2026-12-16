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
)

func TestStageClaimContentionAndHandoff(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if errors.Is(err, os.ErrPermission) {
		t.Skip("loopback TCP prohibited")
	}
	if err != nil {
		t.Fatal(err)
	}
	listener.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	open := func(seeds ...string) *Node {
		t.Helper()
		node, err := Open(ctx, Config{
			Cluster: t.Name(), Listen: "/ip4/127.0.0.1/tcp/0",
			Identity: filepath.Join(t.TempDir(), "peer.key"), Seeds: seeds,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(node.Close)
		return node
	}
	seed := open()
	addresses, err := peer.AddrInfoToP2pAddrs(&peer.AddrInfo{ID: seed.host.ID(), Addrs: seed.host.Addrs()})
	if err != nil || len(addresses) == 0 {
		t.Fatalf("seed addresses: %v, %v", addresses, err)
	}
	a, b := open(addresses[0].String()), open(addresses[0].String())
	if a.host.ID() > b.host.ID() {
		a, b = b, a
	}
	await := func(reason string, check func() bool) {
		t.Helper()
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for !check() {
			select {
			case <-ticker.C:
			case <-ctx.Done():
				t.Fatal(reason)
			}
		}
	}
	await("workers have no DHT routes", func() bool {
		return a.dht.RoutingTable().Size() > 0 && b.dht.RoutingTable().Size() > 0
	})
	stage := Stage{Model: "qwen", Bundle: strings.Repeat("12", 32), Rank: 0}
	begin := func(n *Node, stage Stage) *StageClaim {
		t.Helper()
		c, err := n.BeginStageClaim(ctx, stage)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Release)
		return c
	}
	first, second := begin(a, stage), begin(b, stage)
	await("both tentative claims should be visible", func() bool {
		if !first.announce() || !second.announce() {
			return false
		}
		fromA := a.findClaims(ctx, first.key)
		fromB := b.findClaims(ctx, first.key)
		return len(fromA) == 1 && len(fromB) == 1
	})
	if second.Confirm() || !first.Confirm() {
		t.Fatal("expected the lower peer ID to win the simultaneous claim")
	}
	second.Release()
	if ready, err := seed.Find(ctx, stage); err != nil || len(ready) != 0 {
		t.Fatalf("claim leaked into serving discovery: %v, %v", ready, err)
	}

	// After a claimant expires, its DHT record can still be present.
	past := time.Now().Add(-time.Second)
	first.expires.Store(&past)
	if claimed, err := seed.StageClaimed(ctx, stage); err != nil || claimed {
		t.Fatalf("expired claim still counted: %v, %v", claimed, err)
	}
	replacement := begin(b, stage)
	if !replacement.Confirm() {
		t.Fatal("replacement could not claim the expired stage")
	}
	first.Release()
	late := begin(a, stage)
	if late.Confirm() {
		t.Fatal("lower peer ID should not displace an active claim")
	}
	late.Release()
	if err := b.Publish(stage, "127.0.0.1:12345"); err != nil {
		t.Fatal(err)
	}
	await("published readiness did not supersede the claim", func() bool {
		ready, err := seed.Find(ctx, stage)
		return err == nil && len(ready) == 1 && replacement.status() == ""
	})
}
