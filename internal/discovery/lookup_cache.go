package discovery

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

type providerLookups struct {
	mu      sync.Mutex
	entries map[Stage]cachedProviders
	group   singleflight.Group
}

type cachedProviders struct {
	addresses []string
	expires   time.Time
}

func (c *providerLookups) cached(stage Stage) (cachedProviders, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	value, ok := c.entries[stage]
	return value, ok && time.Now().Before(value.expires)
}

// FindCached shares a short-lived snapshot of candidate addresses. Callers
// still probe or reserve a worker live. Claim confirmation uses Find.
func (n *Node) FindCached(ctx context.Context, stage Stage) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cached, ok := n.lookups.cached(stage); ok {
		return slices.Clone(cached.addresses), nil
	}
	key, err := stageKey(stage)
	if err != nil {
		return nil, err
	}
	result := n.lookups.group.DoChan(key.String(), func() (any, error) {
		if cached, ok := n.lookups.cached(stage); ok {
			return cached, nil
		}
		addresses, err := n.Find(n.ctx, stage)
		if err != nil {
			return nil, err
		}
		ttl := 2 * time.Second
		if len(addresses) == 0 {
			ttl = 500 * time.Millisecond
		}
		now := time.Now()
		cached := cachedProviders{addresses: addresses, expires: now.Add(ttl)}
		n.lookups.mu.Lock()
		defer n.lookups.mu.Unlock()
		if n.lookups.entries == nil {
			n.lookups.entries = make(map[Stage]cachedProviders)
		}
		if len(n.lookups.entries) >= 512 {
			maps.DeleteFunc(n.lookups.entries, func(_ Stage, value cachedProviders) bool { return !now.Before(value.expires) })
		}
		if len(n.lookups.entries) < 512 {
			n.lookups.entries[stage] = cached
		}
		return cached, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case found := <-result:
		if found.Err != nil {
			return nil, found.Err
		}
		return slices.Clone(found.Val.(cachedProviders).addresses), nil
	}
}
