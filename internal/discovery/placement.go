package discovery

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync/atomic"
	"time"

	"github.com/ipfs/go-cid"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multihash"
)

const (
	claimTTL    = 45 * time.Second
	claimSettle = 750 * time.Millisecond
	tentative   = "tentative"
	committed   = "committed"
)

// StageClaim is an advisory lease held from stage selection through readiness.
// The DHT locates claimants. Only a live response from the claimant counts.
type StageClaim struct {
	node    *Node
	key     cid.Cid
	ctx     context.Context
	cancel  context.CancelFunc
	expires atomic.Pointer[time.Time]
	active  atomic.Bool
}

func placementKey(stage cid.Cid) cid.Cid {
	digest, _ := multihash.Sum(append([]byte("mesh placement v1\x00"), stage.Hash()...), multihash.SHA2_256, -1)
	return cid.NewCidV1(cid.Raw, digest)
}

func (n *Node) BeginStageClaim(ctx context.Context, stage Stage) (*StageClaim, error) {
	if err := n.requireWorker(); err != nil {
		return nil, err
	}
	key, err := stageKey(stage)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	c := &StageClaim{node: n, key: placementKey(key), ctx: ctx, cancel: cancel}
	c.extend()
	if _, exists := n.claims.LoadOrStore(c.key.String(), c); exists {
		cancel()
		return nil, errors.New("stage is already claimed by this peer")
	}
	go c.maintain()
	return c, nil
}

func (c *StageClaim) extend() {
	expiry := time.Now().Add(claimTTL)
	c.expires.Store(&expiry)
}

func (c *StageClaim) Release() {
	c.cancel()
	c.node.claims.CompareAndDelete(c.key.String(), c)
}

func (c *StageClaim) status() string {
	if c.ctx.Err() != nil || !time.Now().Before(*c.expires.Load()) {
		return ""
	}
	if c.active.Load() {
		return committed
	}
	return tentative
}

func (c *StageClaim) maintain() {
	defer c.Release()
	delay := time.NewTimer(20*time.Second + time.Duration(rand.IntN(5000))*time.Millisecond)
	defer delay.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-c.node.ctx.Done():
			return
		case <-delay.C:
			c.extend()
			next := 20*time.Second + time.Duration(rand.IntN(5000))*time.Millisecond
			if !c.announce() {
				next = 2 * time.Second
			}
			delay.Reset(next)
		}
	}
}

func (c *StageClaim) announce() bool {
	return c.announceWithin(c.ctx)
}

func (c *StageClaim) announceWithin(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	return c.node.dht.Provide(ctx, c.key, true) == nil
}

// Confirm announces the claim and allows a competing claim to become visible
// before work starts. An established claim wins against a new one. Claims
// observed in the same round use a stable peer ID ordering.
func (c *StageClaim) Confirm() bool {
	return c.ConfirmWithin(c.ctx)
}

// ConfirmWithin bounds confirmation separately from the claim lifetime.
func (c *StageClaim) ConfirmWithin(ctx context.Context) bool {
	c.announceWithin(ctx)
	timer := time.NewTimer(claimSettle)
	defer timer.Stop()
	select {
	case <-c.ctx.Done():
		return false
	case <-ctx.Done():
		return false
	case <-timer.C:
	}
	for _, other := range c.node.findClaims(ctx, c.key) {
		if other.state == committed || other.id < c.node.host.ID() {
			return false
		}
	}
	if ctx.Err() != nil || c.status() == "" {
		return false
	}
	c.active.Store(true)
	return true
}

func (n *Node) StageClaimed(ctx context.Context, stage Stage) (bool, error) {
	key, err := stageKey(stage)
	if err != nil {
		return false, err
	}
	key = placementKey(key)
	if value, ok := n.claims.Load(key.String()); ok && value.(*StageClaim).status() != "" {
		return true, nil
	}
	return len(n.findClaims(ctx, key)) > 0, nil
}

type claimPeer struct {
	id    peer.ID
	state string
}

func (n *Node) findClaims(ctx context.Context, key cid.Cid) []claimPeer {
	// Released claims may leave provider records in Kademlia. A live response
	// supplies the current state.
	var found []claimPeer
	for _, answer := range n.providerResponses(ctx, key, 32) {
		if answer.value == tentative || answer.value == committed {
			found = append(found, claimPeer{answer.id, answer.value})
		}
	}
	return found
}
