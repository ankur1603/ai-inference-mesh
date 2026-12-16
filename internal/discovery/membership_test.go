package discovery

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
)

func TestDiscoveryProtocolsRequireMembership(t *testing.T) {
	socket, err := net.Listen("tcp4", "127.0.0.1:0")
	if errors.Is(err, os.ErrPermission) {
		t.Skip("loopback TCP prohibited")
	}
	if err != nil {
		t.Fatal(err)
	}
	socket.Close()
	newHost := func() *memberHost {
		host, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = host.Close() })
		return protectHost(host, "/mesh-tests/admission", Membership{
			Certificate: func() ([]byte, error) { return []byte(host.ID().String()), nil },
			Verify: func(id peer.ID, raw []byte) (time.Time, error) {
				if id.String() != string(raw) {
					return time.Time{}, errors.New("identity mismatch")
				}
				return time.Now().Add(time.Minute), nil
			},
		})
	}
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	a, b := newHost(), newHost()
	b.SetStreamHandler("/mesh-tests/discovery", func(s network.Stream) {
		defer s.Close()
		_, _ = s.Write([]byte("ok"))
	})
	if err := a.Connect(ctx, peer.AddrInfo{ID: b.ID(), Addrs: b.Addrs()}); err != nil {
		t.Fatal(err)
	}
	s, err := a.NewStream(ctx, b.ID(), "/mesh-tests/discovery")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_ = s.SetDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 2)
	if n, err := s.Read(buf); err != nil || n != 2 || string(buf) != "ok" {
		t.Fatalf("member reply %q, %v", buf, err)
	}

	outside, err := libp2p.New(libp2p.NoListenAddrs)
	if err != nil {
		t.Fatal(err)
	}
	defer outside.Close()
	if err := outside.Connect(ctx, peer.AddrInfo{ID: b.ID(), Addrs: b.Addrs()}); err != nil {
		t.Fatal(err)
	}
	s, err = outside.NewStream(ctx, b.ID(), "/mesh-tests/discovery")
	if err == nil {
		defer s.Close()
		_ = s.SetDeadline(time.Now().Add(time.Second))
		if n, _ := s.Read(buf); n != 0 {
			t.Fatal("discovery handler ran for an unenrolled peer")
		}
	}
}
