package discovery

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
)

func TestStageKeyIsScopedByModelBundleAndRank(t *testing.T) {
	stage := Stage{Model: "qwen3", Bundle: strings.Repeat("11", 32), Rank: 1}
	key, err := stageKey(stage)
	if err != nil {
		t.Fatal(err)
	}
	for _, other := range []Stage{
		{Model: "another", Bundle: stage.Bundle, Rank: 1},
		{Model: stage.Model, Bundle: strings.Repeat("22", 32), Rank: 1},
		{Model: stage.Model, Bundle: stage.Bundle, Rank: 2},
	} {
		otherKey, err := stageKey(other)
		if err != nil || key.Equals(otherKey) {
			t.Fatalf("stage %+v got %v, %v", other, otherKey, err)
		}
	}
}

func TestReplaceSeedsConnectsToTheNewAddressInPlace(t *testing.T) {
	dir := t.TempDir()
	open := func(name string, seeds []string) *Node {
		t.Helper()
		node, err := Open(t.Context(), Config{
			Cluster: "seed-refresh-test", Listen: "/ip4/127.0.0.1/tcp/0",
			Identity: filepath.Join(dir, name+".key"), Seeds: seeds,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(node.Close)
		return node
	}
	owner := open("owner", nil)
	worker := open("worker", []string{"/ip4/127.0.0.1/tcp/1/p2p/" + owner.ID()})
	id := worker.ID()
	address := owner.host.Addrs()[0].String() + "/p2p/" + owner.ID()
	if err := worker.ReplaceSeeds([]string{address}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for worker.host.Network().Connectedness(owner.host.ID()) != network.Connected {
		if time.Now().After(deadline) {
			t.Fatal("the running worker did not connect to the new seed")
		}
		time.Sleep(25 * time.Millisecond)
	}
	if id != worker.ID() {
		t.Fatal("worker peer identity changed")
	}
}

func TestFindStageOnConnectedReplicaBeforeDHTAdvertisement(t *testing.T) {
	dir := t.TempDir()
	open := func(name string) *Node {
		t.Helper()
		node, err := Open(t.Context(), Config{
			Cluster: "stage-recovery-test", Listen: "/ip4/127.0.0.1/tcp/0",
			Identity: filepath.Join(dir, name+".key"), RecoverOnNetworkChange: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(node.Close)
		return node
	}
	owner, first, replica := open("owner"), open("first"), open("replica")
	stage := Stage{Model: "qwen", Bundle: strings.Repeat("ab", 32)}
	key, err := stageKey(stage)
	if err != nil {
		t.Fatal(err)
	}
	for _, worker := range []*Node{first, replica} {
		// Expose the running stage to connected peers without publishing a
		// DHT record, as can happen while discovery catches up.
		worker.providers.Store(key.String(), provider{address: "p2p:" + worker.ID()})
		err := owner.host.Connect(t.Context(), peer.AddrInfo{ID: worker.host.ID(), Addrs: worker.host.Addrs()})
		if err != nil {
			t.Fatal(err)
		}
	}
	got, err := owner.Find(t.Context(), stage)
	if err != nil || len(got) != 2 {
		t.Fatalf("expected both connected replicas, got %v (%v)", got, err)
	}
	first.providers.Delete(key.String())
	if err := owner.host.Network().ClosePeer(first.host.ID()); err != nil {
		t.Fatal(err)
	}
	got, err = owner.Find(t.Context(), stage)
	if err != nil || len(got) != 1 || got[0] != "p2p:"+replica.ID() {
		t.Fatalf("expected surviving replica, got %v (%v)", got, err)
	}
}

func TestIdentitySurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "peer.key")
	first, err := loadIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	second, err := loadIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	firstID, err := peer.IDFromPrivateKey(first)
	if err != nil {
		t.Fatal(err)
	}
	secondID, err := peer.IDFromPrivateKey(second)
	if err != nil || secondID != firstID {
		t.Fatalf("reopened identity: %v, %v; want %v", secondID, err, firstID)
	}
}
