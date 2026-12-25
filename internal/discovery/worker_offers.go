package discovery

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"ai-inference-mesh/internal/placement"
	"github.com/libp2p/go-libp2p/core/peer"
	"golang.org/x/sync/errgroup"
)

const workerOfferQuery = "mesh-worker-resources/1"

// WorkerSnapshot records reachability over the authenticated discovery stream.
type WorkerSnapshot struct {
	Reachable bool
	Offer     *placement.WorkerOffer
}

func (n *Node) SetWorkerOffer(offer placement.WorkerOffer) {
	if n.requireWorker() != nil {
		return
	}
	n.workerOffer.Store(&offer)
}

// WorkerSnapshots probes known members directly without adding DHT announcements.
func (n *Node) WorkerSnapshots(ctx context.Context, ids []string) map[string]WorkerSnapshot {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	snapshots := make(map[string]WorkerSnapshot, len(ids))
	var mu sync.Mutex
	var group errgroup.Group
	group.SetLimit(8)
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		if id == n.ID() {
			mu.Lock()
			snapshots[id] = WorkerSnapshot{Reachable: true, Offer: n.workerOffer.Load()}
			mu.Unlock()
			continue
		}
		pid, err := peer.Decode(id)
		if err != nil {
			continue
		}
		group.Go(func() error {
			info := n.host.Peerstore().PeerInfo(pid)
			value, reachable, _ := n.queryPeer(ctx, info, workerOfferQuery)
			snapshot := WorkerSnapshot{Reachable: reachable}
			var offer placement.WorkerOffer
			if reachable && json.Unmarshal([]byte(value), &offer) == nil && offer.Valid() {
				snapshot.Offer = &offer
			}
			mu.Lock()
			snapshots[id] = snapshot
			mu.Unlock()
			return nil
		})
	}
	_ = group.Wait()
	return snapshots
}
