package discovery

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
)

// Membership provides certificate proof bound to the libp2p transport identity.
type Membership struct {
	Certificate func() ([]byte, error)
	Verify      func(peer.ID, []byte) (time.Time, error)
	CanServe    func([]byte) bool
}

type verifiedMember struct {
	expires  time.Time
	canServe bool
}

type memberHost struct {
	host.Host
	proof protocol.ID
	trust Membership
	mu    sync.Mutex
	cache map[peer.ID]verifiedMember
}

func protectHost(h host.Host, proof protocol.ID, m Membership) *memberHost {
	protected := &memberHost{Host: h, proof: proof, trust: m, cache: make(map[peer.ID]verifiedMember)}
	h.SetStreamHandler(proof, func(stream network.Stream) {
		defer stream.Close()
		_ = stream.SetDeadline(time.Now().Add(3 * time.Second))
		cert, err := m.Certificate()
		if err == nil && len(cert) <= 8192 {
			_, _ = stream.Write(cert)
		}
	})
	return protected
}

func (h *memberHost) verify(ctx context.Context, id peer.ID) error {
	_, err := h.member(ctx, id)
	return err
}

func (h *memberHost) member(ctx context.Context, id peer.ID) (verifiedMember, error) {
	h.mu.Lock()
	member := h.cache[id]
	h.mu.Unlock()
	if time.Now().Before(member.expires) {
		return member, nil
	}
	ctx, cancel := context.WithTimeout(network.WithAllowLimitedConn(ctx, "mesh discovery membership"), 3*time.Second)
	defer cancel()
	stream, err := h.Host.NewStream(ctx, id, h.proof)
	if err != nil {
		return verifiedMember{}, err
	}
	defer stream.Close()
	deadline, _ := ctx.Deadline()
	_ = stream.SetDeadline(deadline)
	raw, err := io.ReadAll(io.LimitReader(stream, 8193))
	if err != nil {
		return verifiedMember{}, err
	}
	if len(raw) == 0 || len(raw) > 8192 {
		return verifiedMember{}, errors.New("invalid discovery membership certificate")
	}
	expires, err := h.trust.Verify(stream.Conn().RemotePeer(), raw)
	if err != nil {
		return verifiedMember{}, err
	}
	member = verifiedMember{expires: minTime(expires, time.Now().Add(30*time.Second)),
		canServe: h.trust.CanServe == nil || h.trust.CanServe(raw)}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.cache) >= 1024 {
		clear(h.cache)
	}
	h.cache[id] = member
	return member, nil
}

func (n *Node) requireWorker() error {
	h, ok := n.host.(*memberHost)
	if !ok || h.trust.CanServe == nil {
		return nil
	}
	raw, err := h.trust.Certificate()
	if err != nil {
		return err
	}
	if !h.trust.CanServe(raw) {
		return errors.New("membership does not allow serving as a worker")
	}
	return nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (h *memberHost) SetStreamHandler(id protocol.ID, handle network.StreamHandler) {
	h.Host.SetStreamHandler(id, func(stream network.Stream) {
		if err := h.verify(context.Background(), stream.Conn().RemotePeer()); err != nil {
			_ = stream.Reset()
			return
		}
		handle(stream)
	})
}

func (h *memberHost) NewStream(ctx context.Context, id peer.ID, protocols ...protocol.ID) (network.Stream, error) {
	if err := h.verify(ctx, id); err != nil {
		return nil, err
	}
	return h.Host.NewStream(ctx, id, protocols...)
}
