package cluster

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// RoutePlacement is one owner-authorized provisioning round. A non-nil,
// empty round enables ordered placement without authorizing any download.
type RoutePlacement struct {
	Model     string        `json:"model,omitempty"`
	Bundle    string        `json:"bundle,omitempty"`
	Replica   bool          `json:"replica,omitempty"`
	ExpiresAt int64         `json:"expires_at,omitempty"`
	Targets   []RouteTarget `json:"targets,omitempty"`
}

type RouteTarget struct {
	Rank      int    `json:"rank"`
	Peer      string `json:"peer"`
	CacheOnly bool   `json:"cache_only,omitempty"`
}

func (m Model) UsesRoutePlacement() bool {
	return m.Capability == "" && !m.ScaleToZero && (m.HubRepo != "" || m.ArtifactURL != "")
}

func (r RoutePlacement) matches(model Model) bool {
	return model.UsesRoutePlacement() && model.Alias == r.Model && model.Bundle == r.Bundle
}

func (c Catalog) AllowsStagePlacement(model Model, rank int, peerID string, now time.Time) bool {
	r := c.Body.RoutePlacement
	if r == nil || !model.UsesRoutePlacement() {
		return true
	}
	return r.matches(model) && now.Unix() < r.ExpiresAt &&
		slices.ContainsFunc(r.Targets, func(target RouteTarget) bool { return target.Rank == rank && target.Peer == peerID })
}

func (r RoutePlacement) validate(models []Model) error {
	if len(r.Targets) == 0 {
		if r.Model != "" || r.Bundle != "" || r.Replica || r.ExpiresAt != 0 {
			return errors.New("invalid empty route placement")
		}
		return nil
	}
	i := slices.IndexFunc(models, r.matches)
	if i == -1 || r.ExpiresAt <= 0 || len(r.Targets) > models[i].Stages || r.Replica && len(r.Targets) != 1 {
		return errors.New("route placement does not match an approved model")
	}
	var previous = -1
	for _, target := range r.Targets {
		id, err := peer.Decode(target.Peer)
		if err != nil || id.String() != target.Peer || target.Rank <= previous || target.Rank >= models[i].Stages {
			return fmt.Errorf("invalid route placement target for rank %d", target.Rank)
		}
		previous = target.Rank
	}
	return nil
}

var ErrPlacementRevision = errors.New("catalog changed during placement")

// WriteRoutePlacement publishes all intended targets in one signed catalog
// revision. An intervening model approval or owner update invalidates the plan.
func WriteRoutePlacement(dir string, expected uint64, next RoutePlacement) error {
	desc, err := ReadDescriptor(dir)
	if err != nil {
		return err
	}
	private, err := loadSigningKey(dir, desc)
	if err != nil {
		return err
	}
	lock, err := lockState(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	cat, err := ReadCatalog(dir, desc)
	if err != nil {
		return err
	}
	if cat.Body.Revision != expected || cat.Body.RoutePlacement == nil && len(next.Targets) > 0 {
		return ErrPlacementRevision
	}
	if err := next.validate(cat.Body.Models); err != nil {
		return err
	}
	cat.Body.RoutePlacement = &next
	cat.Body.Revision++
	return writeCatalog(dir, desc, cat, private)
}
