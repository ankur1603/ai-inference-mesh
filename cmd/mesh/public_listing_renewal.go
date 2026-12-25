package main

import (
	"context"
	"log"
	"time"

	"ai-inference-mesh/internal/cluster"
)

const (
	publicListingRenewInterval = 12 * time.Hour
	publicListingPollInterval  = 15 * time.Second
	publicListingMaxRetry      = 5 * time.Minute
)

func (d *devicePortal) wakePublicListing() {
	select {
	case d.publicListingWake <- struct{}{}:
	default:
	}
}

func (d *devicePortal) publicListingEligibility() (owned, public, running bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.owner != nil {
		return true, d.owner.Mode == "public", !d.owner.Stopped && !d.stopping && !d.starting && d.members != nil
	}
	return false, false, false
}

func (d *devicePortal) maintainPublicListing() {
	if d.publicDirectory == nil {
		return
	}
	ticker := time.NewTicker(publicListingPollInterval)
	defer ticker.Stop()
	var retryAt time.Time
	var retryDelay time.Duration
	for d.ctx.Err() == nil {
		// UTC uses wall time, so a laptop that slept through its renewal checks on wake.
		now := time.Now().UTC()
		if !now.Before(retryAt) {
			if err := d.reconcilePublicListing(d.ctx, now); err != nil && d.ctx.Err() == nil {
				log.Printf("public mesh listing: %v", err)
				retryDelay = min(max(2*retryDelay, publicListingPollInterval), publicListingMaxRetry)
				retryAt = now.Add(retryDelay)
			} else {
				retryAt, retryDelay = time.Time{}, 0
			}
		}
		select {
		case <-d.ctx.Done():
			return
		case <-d.publicListingWake:
			retryAt, retryDelay = time.Time{}, 0
		case <-ticker.C:
		}
	}
}

func (d *devicePortal) reconcilePublicListing(ctx context.Context, now time.Time) error {
	d.publicListingMu.Lock()
	defer d.publicListingMu.Unlock()
	owned, public, running := d.publicListingEligibility()
	if !owned {
		return nil
	}
	settings, err := cluster.ReadPublicListingSettings(d.author())
	if err != nil {
		return err
	}
	if settings.Enabled && !public {
		// Persist the loss of consent before sending the withdrawal.
		settings.Enabled, settings.WithdrawPending = false, true
		if err := cluster.WritePublicListingSettings(d.author(), settings); err != nil {
			return err
		}
	}
	withdraw := settings.WithdrawPending
	if !withdraw && (!settings.Enabled || !running ||
		now.Before(settings.RenewedAt.Add(publicListingRenewInterval))) {
		return nil
	}
	item, err := cluster.SignPublicListing(d.author(), now, withdraw, settings.PublicListingDetails)
	if err != nil {
		return err
	}
	return d.sendPublicListing(ctx, settings, item)
}

// sendPublicListing requires publicListingMu so a renewal cannot race a withdrawal.
// The desired state is written before the network call. A failed call is retried.
func (d *devicePortal) sendPublicListing(ctx context.Context, settings cluster.PublicListingSettings, item cluster.PublicListing) error {
	if err := d.publicDirectory.Publish(ctx, item); err != nil {
		return err
	}
	if item.Body.Withdrawn {
		settings.WithdrawPending = false
		settings.RenewedAt = time.Time{}
	} else {
		settings.RenewedAt = item.Body.IssuedAt
	}
	return cluster.WritePublicListingSettings(d.author(), settings)
}
