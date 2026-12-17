package discovery

import (
	"context"
	"errors"
	"io"

	"ai-inference-mesh/internal/cluster"
	"github.com/libp2p/go-libp2p/core/protocol"
)

func (n *Node) workerControlPath(paused bool) protocol.ID {
	if paused {
		return n.protocol + "/worker/pause/1"
	}
	return n.protocol + "/worker/resume/1"
}

// ServeWorkerControl accepts a serving-state change signed by the cluster owner.
func (n *Node) ServeWorkerControl(desc cluster.Descriptor, pause func(bool) error) {
	for _, paused := range []bool{true, false} {
		n.serveOwnerStream(n.workerControlPath(paused), func(id string, challenge, signature []byte) bool {
			return desc.VerifyWorkerControl(id, challenge, signature, paused)
		}, func(w io.Writer) {
			if pause(paused) == nil {
				_, _ = w.Write([]byte{1})
			}
		})
	}
}

func (n *Node) SetWorkerPaused(ctx context.Context, author string, desc cluster.Descriptor, peerID string, paused bool) error {
	return n.readOwnerStream(ctx, peerID, n.workerControlPath(paused), func(id string, challenge []byte) ([]byte, error) {
		return cluster.SignWorkerControl(author, desc, id, challenge, paused)
	}, func(r io.Reader) error {
		var response [1]byte
		if _, err := io.ReadFull(r, response[:]); err != nil || response[0] != 1 {
			return errors.New("worker did not confirm the serving state change")
		}
		return nil
	})
}
