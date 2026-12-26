package discovery

import (
	"context"
	"sync"
	"time"

	"github.com/ipfs/go-cid"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multihash"
)

type coldStage struct {
	ctx            context.Context
	enqueue        func() bool
	cacheOnly      func() bool
	mu             sync.Mutex
	requested      time.Time
	cacheRequested time.Time
	state          StageCacheState
}

type StageCacheState string

const (
	StageCached        StageCacheState = "cached"
	StageNeedsDownload StageCacheState = "download_required"
)

func (s *coldStage) wake() bool { return s.enqueueWake(s.enqueue, &s.requested) }

func (s *coldStage) wakeCached() bool {
	return s.state == StageCached && s.enqueueWake(s.cacheOnly, &s.cacheRequested)
}

func (s *coldStage) enqueueWake(enqueue func() bool, requested *time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if enqueue == nil || s.ctx.Err() != nil {
		return false
	}
	if time.Since(*requested) < 5*time.Second {
		return true
	}
	if !enqueue() {
		return false
	}
	*requested = time.Now()
	return true
}

func coldStageKey(stage Stage) (cid.Cid, error) {
	key, err := stageKey(stage)
	if err != nil {
		return cid.Undef, err
	}
	digest, _ := multihash.Sum(append([]byte("mesh cold stage v1\x00"), key.Hash()...), multihash.SHA2_256, -1)
	return cid.NewCidV1(cid.Raw, digest), nil
}

// AdvertiseCold registers a cached assignment separately from ready providers.
func (n *Node) AdvertiseCold(stage Stage, enqueue func() bool) (func(), error) {
	return n.advertiseCold(stage, StageCached, enqueue, nil)
}

// AdvertiseColdForHandoff separates request-time warming from a
// recommendation that must not download on a stale cache hint.
func (n *Node) AdvertiseColdForHandoff(stage Stage, enqueue, cacheOnly func() bool) (func(), error) {
	return n.advertiseCold(stage, StageCached, enqueue, cacheOnly)
}

// AdvertiseDownload keeps an evicted stage discoverable as a re-download
// candidate without advertising that its weights are still on disk.
func (n *Node) AdvertiseDownload(stage Stage, enqueue func() bool) (func(), error) {
	return n.advertiseCold(stage, StageNeedsDownload, enqueue, nil)
}

func (n *Node) advertiseCold(stage Stage, state StageCacheState, enqueue, cacheOnly func() bool) (func(), error) {
	if err := n.requireWorker(); err != nil {
		return nil, err
	}
	key, err := coldStageKey(stage)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(n.ctx)
	record := &coldStage{ctx: ctx, enqueue: enqueue, cacheOnly: cacheOnly, state: state}
	n.coldStages.Store(key.String(), record)
	go n.publishLoop(ctx, key, -1, nil)
	return func() {
		cancel()
		n.coldStages.CompareAndDelete(key.String(), record)
	}, nil
}

func (n *Node) ColdStageAvailable(ctx context.Context, stage Stage) bool {
	return n.ColdStageState(ctx, stage) == StageCached
}

func (n *Node) ColdStageState(ctx context.Context, stage Stage) StageCacheState {
	key, err := coldStageKey(stage)
	if err != nil {
		return ""
	}
	var state StageCacheState
	if value, local := n.coldStages.Load(key.String()); local && value.(*coldStage).ctx.Err() == nil {
		state = value.(*coldStage).state
		if state == StageCached {
			return state
		}
	}
	for _, response := range n.providerResponses(ctx, key, maxProviders) {
		switch StageCacheState(response.value) {
		case StageCached:
			return StageCached
		case StageNeedsDownload:
			state = StageNeedsDownload
		}
	}
	return state
}

// WakeStage asks one cached provider to make an approved stage ready again.
func (n *Node) WakeStage(ctx context.Context, stage Stage) bool {
	key, err := coldStageKey(stage)
	if err != nil {
		return false
	}
	if local, ok := n.coldStages.Load(key.String()); ok && local.(*coldStage).state == StageCached && local.(*coldStage).wake() {
		return true
	}
	result := n.coldWake.DoChan(key.String(), func() (any, error) {
		lookup, cancel := context.WithTimeout(n.ctx, 6*time.Second)
		defer cancel()
		return n.wakeRemoteStage(lookup, key), nil
	})
	select {
	case <-ctx.Done():
		return false
	case response := <-result:
		return response.Val == true
	}
}

func (n *Node) wakeRemoteStage(ctx context.Context, key cid.Cid) bool {
	responses := n.providerResponses(ctx, key, maxProviders)
	for _, state := range []StageCacheState{StageCached, StageNeedsDownload} {
		if state == StageNeedsDownload {
			if local, ok := n.coldStages.Load(key.String()); ok && local.(*coldStage).wake() {
				return true
			}
		}
		for _, response := range responses {
			if response.value != string(state) {
				continue
			}
			value, _, err := n.queryPeer(ctx, peer.AddrInfo{ID: response.id}, "warm:"+key.String())
			if err == nil && value == "warming" {
				return true
			}
		}
	}
	return false
}

// CachedStagePeers returns authenticated providers reporting this exact cached
// bundle and rank. A download advertisement is not a cache hit.
func (n *Node) CachedStagePeers(ctx context.Context, stage Stage) []string {
	key, err := coldStageKey(stage)
	if err != nil {
		return nil
	}
	var peers []string
	if v, ok := n.coldStages.Load(key.String()); ok && v.(*coldStage).state == StageCached && v.(*coldStage).ctx.Err() == nil {
		peers = append(peers, n.ID())
	}
	for _, response := range n.providerResponses(ctx, key, maxProviders) {
		if response.value == string(StageCached) {
			peers = append(peers, response.id.String())
		}
	}
	return peers
}

// WakeCachedStageOn asks only the selected peer to load a cached stage.
func (n *Node) WakeCachedStageOn(ctx context.Context, stage Stage, target string) bool {
	key, err := coldStageKey(stage)
	if err != nil {
		return false
	}
	if target == n.ID() {
		v, ok := n.coldStages.Load(key.String())
		return ok && v.(*coldStage).wakeCached()
	}
	id, err := peer.Decode(target)
	if err != nil {
		return false
	}
	value, _, err := n.queryPeer(ctx, peer.AddrInfo{ID: id}, "warm-cached:"+key.String())
	return err == nil && value == "warming"
}
