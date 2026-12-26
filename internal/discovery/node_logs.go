package discovery

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/telemetry"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
)

const maxNodeLogResponse = 1 << 20
const nodeLogTimeout = 5 * time.Second

func (n *Node) ServeNodeLogs(desc cluster.Descriptor, logs *telemetry.NodeLogs) {
	n.serveOwnerStream(n.protocol+"/logs/1", desc.VerifyNodeLogChallenge, func(w io.Writer) {
		_ = json.NewEncoder(w).Encode(logs.Tail())
	})
}

func (n *Node) serveOwnerStream(path protocol.ID, verify func(string, []byte, []byte) bool, send func(io.Writer)) {
	n.host.SetStreamHandler(path, func(stream network.Stream) {
		defer stream.Close()
		_ = stream.SetDeadline(time.Now().Add(nodeLogTimeout))
		var challenge [32]byte
		if _, err := rand.Read(challenge[:]); err != nil {
			return
		}
		if written, err := stream.Write(challenge[:]); err != nil || written != len(challenge) {
			return
		}
		var signature [ed25519.SignatureSize]byte
		if _, err := io.ReadFull(stream, signature[:]); err != nil || !verify(n.ID(), challenge[:], signature[:]) {
			return
		}
		send(stream)
	})
}

func (n *Node) ReadNodeLogs(ctx context.Context, author string, desc cluster.Descriptor, peerID string) ([]telemetry.NodeLogEntry, error) {
	var logs []telemetry.NodeLogEntry
	err := n.readOwnerStream(ctx, peerID, n.protocol+"/logs/1", func(id string, challenge []byte) ([]byte, error) {
		return cluster.SignNodeLogChallenge(author, desc, id, challenge)
	}, func(r io.Reader) error {
		return json.NewDecoder(io.LimitReader(r, maxNodeLogResponse)).Decode(&logs)
	})
	return logs, err
}

func (n *Node) readOwnerStream(ctx context.Context, peerID string, path protocol.ID, sign func(string, []byte) ([]byte, error), receive func(io.Reader) error) error {
	return n.readOwnerStreamWithin(ctx, nodeLogTimeout, peerID, path, sign, receive)
}

func (n *Node) readOwnerStreamWithin(ctx context.Context, timeout time.Duration, peerID string, path protocol.ID, sign func(string, []byte) ([]byte, error), receive func(io.Reader) error) error {
	id, err := peer.Decode(peerID)
	if err != nil {
		return fmt.Errorf("invalid peer ID: %w", err)
	}
	ctx, cancel := context.WithTimeout(network.WithAllowLimitedConn(ctx, "mesh node diagnostics"), timeout)
	defer cancel()
	stream, err := n.host.NewStream(ctx, id, path)
	if err != nil {
		return fmt.Errorf("open node diagnostics stream: %w", err)
	}
	defer stream.Close()
	stop := context.AfterFunc(ctx, func() { _ = stream.Reset() })
	defer stop()
	deadline, _ := ctx.Deadline()
	_ = stream.SetDeadline(deadline)
	var challenge [32]byte
	if _, err := io.ReadFull(stream, challenge[:]); err != nil {
		return fmt.Errorf("read node diagnostics challenge: %w", err)
	}
	signature, err := sign(id.String(), challenge[:])
	if err != nil {
		return err
	}
	if written, err := stream.Write(signature); err != nil || written != len(signature) {
		return errors.New("could not send node diagnostics proof")
	}
	return receive(stream)
}
