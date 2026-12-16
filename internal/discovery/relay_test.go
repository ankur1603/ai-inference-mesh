package discovery

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	libcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/client"
	"github.com/multiformats/go-multiaddr"
)

func TestRelayCarriesTrafficOnlyForClusterMembers(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if errors.Is(err, os.ErrPermission) {
		t.Skip("loopback TCP prohibited")
	}
	if err != nil {
		t.Fatal(err)
	}
	_ = listener.Close()
	const clusterID = "relay-membership-test"
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	verify := func(id peer.ID, certificate []byte) (time.Time, error) {
		if id.String() != string(certificate) {
			return time.Time{}, errors.New("test membership identity mismatch")
		}
		return time.Now().Add(time.Minute), nil
	}
	key, _, err := libcrypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	relayIdentity, err := peer.IDFromPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	relayNode, err := Open(ctx, Config{
		Cluster: clusterID, Identity: filepath.Join(t.TempDir(), "relay.key"), PeerKey: key,
		Listen: "/ip4/127.0.0.1/tcp/0", ServeRelay: true,
		Membership: &Membership{Certificate: func() ([]byte, error) { return []byte(relayIdentity.String()), nil }, Verify: verify},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer relayNode.Close()
	relayInfo := peer.AddrInfo{ID: relayIdentity, Addrs: relayNode.host.Addrs()}
	proof := relayNode.host.(*memberHost).proof
	newHost := func(member bool) host.Host {
		raw, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"), libp2p.EnableRelay())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = raw.Close() })
		if !member {
			return raw
		}
		return protectHost(raw, proof, Membership{
			Certificate: func() ([]byte, error) { return []byte(raw.ID().String()), nil },
			Verify:      verify,
		})
	}
	if _, err := client.Reserve(ctx, newHost(false), relayInfo); err == nil {
		t.Fatal("relay accepted an unenrolled peer")
	}
	source, destination := newHost(true), newHost(true)
	if _, err := client.Reserve(ctx, destination, relayInfo); err != nil {
		t.Fatal(err)
	}
	destination.SetStreamHandler("/mesh-tests/relay", func(s network.Stream) {
		defer s.Close()
		_, _ = s.Write([]byte("relayed"))
	})
	path, err := multiaddr.NewMultiaddr(relayInfo.Addrs[0].String() + "/p2p/" + relayInfo.ID.String() + "/p2p-circuit")
	if err != nil {
		t.Fatal(err)
	}
	limited := network.WithAllowLimitedConn(ctx, "test cluster relay")
	if err := source.Connect(limited, peer.AddrInfo{ID: destination.ID(), Addrs: []multiaddr.Multiaddr{path}}); err != nil {
		t.Fatal(err)
	}
	stream, err := source.NewStream(limited, destination.ID(), "/mesh-tests/relay")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	_ = stream.SetDeadline(time.Now().Add(2 * time.Second))
	msg, err := io.ReadAll(stream)
	if err != nil || string(msg) != "relayed" || !stream.Conn().Stat().Limited {
		t.Fatalf("relay response: %q, limited=%t, err=%v", msg, stream.Conn().Stat().Limited, err)
	}

	// A fresh direct address can arrive after the first request used the relay.
	source.Peerstore().AddAddrs(destination.ID(), destination.Addrs(), time.Minute)
	streams := Streams{node: &Node{host: source, ctx: ctx}, protocol: "/mesh-tests/relay"}
	fallback, err := streams.OpenStream(ctx, destination.ID())
	if err != nil {
		t.Fatal(err)
	}
	defer fallback.Close()
	if !fallback.Conn().Stat().Limited {
		t.Fatal("the request did not preserve the existing relay stream")
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for source.Network().Connectedness(destination.ID()) != network.Connected {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("no direct connection established", ctx.Err())
		}
	}
	direct, err := streams.OpenStream(ctx, destination.ID())
	if err != nil {
		t.Fatal(err)
	}
	defer direct.Close()
	if direct.Conn().Stat().Limited {
		t.Fatal("the next request still used the relay after a direct connection was available")
	}
}
