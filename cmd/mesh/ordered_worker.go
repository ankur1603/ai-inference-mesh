package main

import (
	"context"
	"errors"
	"time"

	"ai-inference-mesh/internal/cluster"
)

func (p provisioner) placementAllowed(catalog cluster.Catalog, choice assignment) bool {
	if p.rank >= 0 || catalog.Body.RoutePlacement == nil || !choice.model.UsesRoutePlacement() {
		return true
	}
	return catalog.AllowsStagePlacement(choice.model, choice.rank, p.node.ID(), time.Now())
}

func (p provisioner) installAuthorized(ctx context.Context, choice assignment, root *string) error {
	changed := p.store.Changed()
	catalog, _ := p.store.Current()
	if !p.placementAllowed(catalog, choice) {
		return errors.New("stage placement authorization changed")
	}
	if p.rank >= 0 || !choice.model.UsesRoutePlacement() {
		return p.install(ctx, choice, root)
	}
	install, cancel := context.WithCancel(ctx)
	defer cancel()
	if round := catalog.Body.RoutePlacement; round != nil {
		bounded, stop := context.WithDeadline(install, time.Unix(round.ExpiresAt, 0))
		defer stop()
		install = bounded
	}
	go func() {
		for {
			select {
			case <-install.Done():
				return
			case <-changed:
				changed = p.store.Changed()
				current, _ := p.store.Current()
				if !p.placementAllowed(current, choice) {
					cancel()
					return
				}
			}
		}
	}()
	return p.install(install, choice, root)
}
