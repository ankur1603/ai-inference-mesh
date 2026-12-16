package peerstage

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	libcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"ai-inference-mesh/internal/telemetry"
)

const membershipLimit = 8192

type PeerStreams interface {
	OpenStream(context.Context, peer.ID) (network.Stream, error)
	ServeStreams(network.StreamHandler) func()
}

func (c Credentials) MembershipKey(clusterID string) (libcrypto.PrivKey, error) {
	pair := c.config.Certificates[0]
	private, ok := pair.PrivateKey.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("peer membership requires an Ed25519 key")
	}
	key, err := libcrypto.UnmarshalEd25519PrivateKey(private)
	if err != nil {
		return nil, err
	}
	id, err := peer.IDFromPrivateKey(key)
	if err != nil {
		return nil, err
	}
	c.clusterID = clusterID
	if err := c.verifyMembership(pair.Certificate[0], id, x509.ExtKeyUsageClientAuth); err != nil {
		return nil, fmt.Errorf("peer membership requires a peer certificate from a current enrollment: %w", err)
	}
	return key, nil
}

func (c Credentials) WithPeerStreams(whole, stage PeerStreams, clusterID string) Credentials {
	c.wholeStreams, c.stageStreams, c.clusterID = whole, stage, clusterID
	c.localStreams = &sync.Map{}
	return c
}

func (c Credentials) WithMembershipLeaf(leaf func() ([]byte, error)) Credentials {
	c.memberLeaf = leaf
	return c
}

func (c Credentials) verifyMembership(raw []byte, id peer.ID, usage x509.ExtKeyUsage) error {
	cert, err := x509.ParseCertificate(raw)
	if err != nil {
		return err
	}
	if _, err := cert.Verify(x509.VerifyOptions{Roots: c.config.RootCAs, KeyUsages: []x509.ExtKeyUsage{usage}}); err != nil {
		return err
	}
	if cert.IsCA || len(cert.URIs) != 1 || cert.URIs[0].String() != "urn:mlx-mesh:cluster:"+c.clusterID {
		return errors.New("certificate does not identify this cluster membership")
	}
	pub, ok := cert.PublicKey.(ed25519.PublicKey)
	if !ok {
		return errors.New("peer membership requires an Ed25519 key")
	}
	key, err := libcrypto.UnmarshalEd25519PublicKey(pub)
	if err != nil {
		return err
	}
	expected, err := peer.IDFromPublicKey(key)
	if err != nil || expected != id {
		return errors.New("membership certificate does not match the authenticated libp2p peer")
	}
	return nil
}

// DiscoveryProof authenticates membership before discovery exchanges data.
func (c Credentials) DiscoveryProof(clusterID string) (func() ([]byte, error), func(peer.ID, []byte) (time.Time, error)) {
	c.clusterID = clusterID
	return c.membershipLeaf, func(id peer.ID, raw []byte) (time.Time, error) {
		if err := c.verifyMembership(raw, id, x509.ExtKeyUsageClientAuth); err != nil {
			return time.Time{}, err
		}
		cert, err := x509.ParseCertificate(raw)
		if err != nil {
			return time.Time{}, err
		}
		return cert.NotAfter, nil
	}
}

func (c Credentials) readMembership(stream network.Stream, usage x509.ExtKeyUsage) ([]*x509.Certificate, error) {
	msg, certificate, err := readFrameBounds(stream, 4096, membershipLimit)
	if err != nil {
		return nil, err
	}
	if msg.Kind != "membership" {
		return nil, errors.New("the peer did not send a membership certificate")
	}
	if err := c.verifyMembership(certificate, stream.Conn().RemotePeer(), usage); err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(certificate)
	return []*x509.Certificate{cert}, err
}

func (c Credentials) membershipLeaf() ([]byte, error) {
	if c.memberLeaf != nil {
		return c.memberLeaf()
	}
	return c.config.Certificates[0].Certificate[0], nil
}

func (c Credentials) writeMembership(stream network.Stream) error {
	leaf, err := c.membershipLeaf()
	if err != nil {
		return err
	}
	return writeFrame(stream, frame{Kind: "membership"}, leaf)
}

func (c Credentials) connectPeerStream(ctx context.Context, streams PeerStreams, address string) (*link, error) {
	if streams == nil {
		return nil, errors.New("WAN transport has not been configured")
	}
	id, err := peer.Decode(address)
	if err != nil {
		return nil, err
	}
	dialCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	stream, err := streams.OpenStream(dialCtx, id)
	if err != nil {
		return nil, err
	}
	abort := func() { _ = stream.Reset() }
	stop := context.AfterFunc(ctx, abort)
	ready := false
	defer func() {
		if !ready {
			stop()
			abort()
		}
	}()
	deadline, _ := dialCtx.Deadline()
	_ = stream.SetDeadline(deadline)
	if err := c.writeMembership(stream); err != nil {
		return nil, err
	}
	certs, err := c.readMembership(stream, x509.ExtKeyUsageServerAuth)
	if err != nil {
		return nil, err
	}
	path := "direct"
	if stream.Conn().Stat().Limited {
		path = "relay"
	}
	telemetry.Event(ctx, "peer.membership_stream", telemetry.String("path", path))
	ready = true
	return &link{stream: stream, identity: fingerprint(certs), cancel: stop, finish: abort}, nil
}

// A portal can serve and request with the same peer identity. Local requests
// use the same framed handler without dialing the libp2p host's own identity.
type localPeerListener struct {
	ctx    context.Context
	handle func(context.Context, peerStream)
	certs  []*x509.Certificate
}

func (s *localPeerListener) open(ctx context.Context) (*link, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	client, server := net.Pipe()
	session, cancel := context.WithCancel(withAuthenticatedPeer(ctx, s.certs))
	stopListener := context.AfterFunc(s.ctx, cancel)
	stopSession := context.AfterFunc(session, func() { _ = client.Close() })
	go func() {
		defer server.Close()
		defer stopListener()
		defer cancel()
		s.handle(session, server)
	}()
	return &link{stream: client, identity: fingerprint(s.certs), cancel: stopSession, finish: func() {
		cancel()
		_ = client.Close()
	}}, nil
}

func (c Credentials) servePeerStreams(ctx context.Context, streams PeerStreams, ready func(string) error, address string, handle func(context.Context, peerStream)) error {
	stop := streams.ServeStreams(func(stream network.Stream) {
		defer stream.Close()
		release, ok := c.admitStream()
		if !ok {
			_ = stream.Reset()
			return
		}
		defer release()
		session, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(ctx, func() { _ = stream.Reset() })
		defer stop()
		_ = stream.SetDeadline(time.Now().Add(5 * time.Second))
		certs, err := c.readMembership(stream, x509.ExtKeyUsageClientAuth)
		if err != nil {
			return
		}
		if err := c.writeMembership(stream); err != nil {
			return
		}
		handle(withAuthenticatedPeer(session, certs), stream)
	})
	defer stop()
	if c.localStreams != nil {
		var certs []*x509.Certificate
		if c.config != nil && len(c.config.Certificates) != 0 {
			cert := c.config.Certificates[0].Leaf
			if cert == nil {
				cert, _ = x509.ParseCertificate(c.config.Certificates[0].Certificate[0])
			}
			if cert != nil {
				certs = []*x509.Certificate{cert}
			}
		}
		local := &localPeerListener{ctx: ctx, handle: handle, certs: certs}
		c.localStreams.Store(address, local)
		defer c.localStreams.CompareAndDelete(address, local)
	}
	if err := ready(address); err != nil {
		return err
	}
	<-ctx.Done()
	return nil
}
