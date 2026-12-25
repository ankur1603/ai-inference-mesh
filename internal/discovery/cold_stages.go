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
	ctx       context.Context
	enqueue   func() bool
	mu        sync.Mutex
	requested time.Time
	state     StageCacheState
}

type StageCacheState string

const (
	StageCached        StageCacheState = "cached"
	StageNeedsDownload StageCacheState = "download_required"
)

func (s *coldStage) wake() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return false
	}
	if time.Since(s.requested) < 5*time.Second {
		return true
	}
	if !s.enqueue() {
		return false
	}
	s.requested = time.Now()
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
	return n.advertiseCold(stage, StageCached, enqueue)
}

// AdvertiseDownload keeps an evicted stage discoverable as a re-download
// candidate without advertising that its weights are still on disk.
func (n *Node) AdvertiseDownload(stage Stage, enqueue func() bool) (func(), error) {
	return n.advertiseCold(stage, StageNeedsDownload, enqueue)
}

func (n *Node) advertiseCold(stage Stage, state StageCacheState, enqueue func() bool) (func(), error) {
	if err := n.requireWorker(); err != nil {
		return nil, err
	}
	key, err := coldStageKey(stage)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(n.ctx)
	record := &coldStage{ctx: ctx, enqueue: enqueue, state: state}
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
