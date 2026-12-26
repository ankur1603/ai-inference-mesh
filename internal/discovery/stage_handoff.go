package discovery

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"time"

	"ai-inference-mesh/internal/cluster"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
)

const stageHandoffTimeout = 15 * time.Second

type stageHandoffHandler func(context.Context, cluster.StageHandoff) error

type stageHandoffRequest struct {
	Handoff   cluster.StageHandoff
	Signature []byte
}

func (n *Node) stageHandoffPath() protocol.ID {
	return n.protocol + "/worker/handoff/1"
}

func (n *Node) ServeStageHandoffs(desc cluster.Descriptor, apply func(context.Context, cluster.StageHandoff) error) func() {
	handler := stageHandoffHandler(apply)
	n.handoff.Store(&handler)
	path := n.stageHandoffPath()
	n.host.SetStreamHandler(path, func(stream network.Stream) {
		defer stream.Close()
		ctx, cancel := context.WithTimeout(n.ctx, stageHandoffTimeout)
		defer cancel()
		deadline, _ := ctx.Deadline()
		_ = stream.SetDeadline(deadline)
		var nonce [32]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return
		}
		if size, err := stream.Write(nonce[:]); err != nil || size != len(nonce) {
			return
		}
		var req stageHandoffRequest
		if err := json.NewDecoder(io.LimitReader(stream, 2048)).Decode(&req); err != nil ||
			!desc.VerifyStageHandoff(n.ID(), nonce[:], req.Signature, req.Handoff) {
			return
		}
		if apply(ctx, req.Handoff) == nil {
			_, _ = stream.Write([]byte{1})
		}
	})
	return func() {
		n.host.RemoveStreamHandler(path)
		n.handoff.CompareAndSwap(&handler, nil)
	}
}

func (n *Node) RetireStage(ctx context.Context, author string, desc cluster.Descriptor, source string, handoff cluster.StageHandoff) error {
	if source == n.ID() {
		handler := n.handoff.Load()
		if handler == nil {
			return errors.New("local worker does not accept stage handoffs")
		}
		if err := cluster.RequireAuthor(author, desc); err != nil {
			return err
		}
		return (*handler)(ctx, handoff)
	}
	return n.readOwnerStreamWithin(ctx, stageHandoffTimeout, source, n.stageHandoffPath(), func(id string, challenge []byte) ([]byte, error) {
		signature, err := cluster.SignStageHandoff(author, desc, id, challenge, handoff)
		if err != nil {
			return nil, err
		}
		return json.Marshal(stageHandoffRequest{Handoff: handoff, Signature: signature})
	}, func(r io.Reader) error {
		var response [1]byte
		if _, err := io.ReadFull(r, response[:]); err != nil || response[0] != 1 {
			return errors.New("worker did not confirm the handoff")
		}
		return nil
	})
}

// FindStageOnPeer verifies what the exact replacement peer is publishing now.
func (n *Node) FindStageOnPeer(ctx context.Context, stage Stage, replacement string) (string, error) {
	key, err := stageKey(stage)
	if err != nil {
		return "", err
	}
	id, err := peer.Decode(replacement)
	if err != nil {
		return "", err
	}
	address, err := n.queryProvider(ctx, peer.AddrInfo{ID: id}, key)
	if err != nil {
		return "", err
	}
	if !validProviderAddress(address, id) {
		return "", errors.New("replacement peer has no stage address")
	}
	return address, nil
}
