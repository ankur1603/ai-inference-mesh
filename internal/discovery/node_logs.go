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
)

const maxNodeLogResponse = 1 << 20
const nodeLogTimeout = 5 * time.Second

func (n *Node) ServeNodeLogs(desc cluster.Descriptor, logs *telemetry.NodeLogs) {
	n.host.SetStreamHandler(n.protocol+"/logs/1", func(stream network.Stream) {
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
		if _, err := io.ReadFull(stream, signature[:]); err != nil || !desc.VerifyNodeLogChallenge(n.ID(), challenge[:], signature[:]) {
			return
		}
		_ = json.NewEncoder(stream).Encode(logs.Tail())
	})
}

func (n *Node) ReadNodeLogs(ctx context.Context, author string, desc cluster.Descriptor, peerID string) ([]telemetry.NodeLogEntry, error) {
	id, err := peer.Decode(peerID)
	if err != nil {
		return nil, fmt.Errorf("invalid peer ID: %w", err)
	}
	ctx, cancel := context.WithTimeout(network.WithAllowLimitedConn(ctx, "mesh node logs"), nodeLogTimeout)
	defer cancel()
	stream, err := n.host.NewStream(ctx, id, n.protocol+"/logs/1")
	if err != nil {
		return nil, fmt.Errorf("open node log stream: %w", err)
	}
	defer stream.Close()
	deadline, _ := ctx.Deadline()
	_ = stream.SetDeadline(deadline)
	var challenge [32]byte
	if _, err := io.ReadFull(stream, challenge[:]); err != nil {
		return nil, fmt.Errorf("read node log challenge: %w", err)
	}
	signature, err := cluster.SignNodeLogChallenge(author, desc, id.String(), challenge[:])
	if err != nil {
		return nil, err
	}
	if written, err := stream.Write(signature); err != nil || written != len(signature) {
		return nil, errors.New("could not send node log proof")
	}
	var logs []telemetry.NodeLogEntry
	if err := json.NewDecoder(io.LimitReader(stream, maxNodeLogResponse)).Decode(&logs); err != nil {
		return nil, fmt.Errorf("read node logs: %w", err)
	}
	return logs, nil
}
