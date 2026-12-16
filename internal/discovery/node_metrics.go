package discovery

import (
	"context"
	"errors"
	"io"

	"ai-inference-mesh/internal/cluster"
)

const maxNodeMetrics = 512 << 10

func (n *Node) ServeNodeMetrics(desc cluster.Descriptor, write func(io.Writer) error) {
	n.serveOwnerStream(n.protocol+"/metrics/1", desc.VerifyNodeMetricsChallenge, func(w io.Writer) {
		_ = write(w)
	})
}

func (n *Node) ReadNodeMetrics(ctx context.Context, author string, desc cluster.Descriptor, peerID string) ([]byte, error) {
	var metrics []byte
	err := n.readOwnerStream(ctx, peerID, n.protocol+"/metrics/1", func(id string, challenge []byte) ([]byte, error) {
		return cluster.SignNodeMetricsChallenge(author, desc, id, challenge)
	}, func(r io.Reader) error {
		data, err := io.ReadAll(io.LimitReader(r, maxNodeMetrics+1))
		if err != nil {
			return err
		}
		if len(data) == 0 || len(data) > maxNodeMetrics {
			return errors.New("invalid node metrics response size")
		}
		metrics = data
		return nil
	})
	return metrics, err
}
