package main

import (
	"context"
	"errors"
	"log"
	"time"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/enrollment"
	"ai-inference-mesh/internal/meshregistry"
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
	d.mu.Lock()
	directory := d.ownerPublicDirectory(d.owner)
	issuer := d.publicJoinIssuer
	d.mu.Unlock()
	if directory == nil {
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
	if settings.Enabled && public {
		d.mu.Lock()
		advertiseJoin := d.owner != nil && d.owner.ManagedTunnel && settings.PublicJoinPool != "" && settings.InviteRequests == "accepting"
		d.mu.Unlock()
		if advertiseJoin != settings.DirectoryJoin {
			settings.DirectoryJoin = advertiseJoin
			settings.RenewedAt = time.Time{}
		}
	}
	if withdraw || (settings.Enabled && running && !now.Before(settings.RenewedAt.Add(publicListingRenewInterval))) {
		item, err := cluster.SignPublicListing(d.author(), now, withdraw, settings.PublicListingDetails)
		if err != nil {
			return err
		}
		if err := d.sendPublicListing(ctx, directory, settings, item); err != nil {
			return err
		}
	}
	if !running || issuer == nil || !settings.Enabled || withdraw || !settings.DirectoryJoin {
		return nil
	}
	check, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	return admitPublicJoins(check, d.author(), directory, settings, issuer.ApprovePublicJoin)
}

// The owner keeps custody of its signing keys. The directory queues requests
// while the owner is offline and carries the sealed replies back to each device.
func admitPublicJoins(ctx context.Context, author string, directory *meshregistry.Client, settings cluster.PublicListingSettings,
	issue func(cluster.PublicJoinRequest, string, int, cluster.PublicWorkerRequirements) (cluster.PublicJoinReply, error)) error {
	now := time.Now()
	list, err := cluster.SignPublicJoinCommand(author, "list", "", cluster.PublicJoinReply{}, false, now)
	if err != nil {
		return err
	}
	rows, err := directory.OwnerJoins(ctx, list)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.Reply.Decision != "" || row.Request.ClusterID != list.Body.ClusterID || row.Request.Verify(time.Now()) != nil || !row.Request.Matches(settings.MinimumWorker) {
			continue
		}
		reply, err := issue(row.Request, settings.PublicJoinPool, settings.PublicJoinLimit, settings.MinimumWorker)
		if errors.Is(err, enrollment.ErrPublicJoinCapacity) {
			continue
		}
		if err != nil {
			return err
		}
		decision, err := cluster.SignPublicJoinCommand(author, "decide", row.Request.ID, reply, false, time.Now())
		if err != nil {
			return err
		}
		if err := directory.OwnerJoinDecision(ctx, decision); err != nil {
			return err
		}
	}
	return nil
}

// sendPublicListing requires publicListingMu so a renewal cannot race a withdrawal.
// The desired state is written before the network call. A failed call is retried.
func (d *devicePortal) sendPublicListing(ctx context.Context, directory *meshregistry.Client, settings cluster.PublicListingSettings, item cluster.PublicListing) error {
	join := settings.Enabled && settings.DirectoryJoin && !item.Body.Withdrawn
	if !join && settings.JoinPolicyLive {
		if err := d.publishJoinPolicy(ctx, directory, false); err != nil && !errors.Is(err, meshregistry.ErrNotFound) {
			return err
		}
	}
	if err := directory.Publish(ctx, item); err != nil {
		return err
	}
	if join {
		// Record a possibly active policy before sending, so a lost reply cannot
		// leave directory joining enabled after the owner changes their mind.
		if !settings.JoinPolicyLive {
			settings.JoinPolicyLive = true
			if err := cluster.WritePublicListingSettings(d.author(), settings); err != nil {
				return err
			}
		}
		if err := d.publishJoinPolicy(ctx, directory, true); err != nil {
			return err
		}
	}
	settings.JoinPolicyLive = join
	if item.Body.Withdrawn {
		settings.WithdrawPending = false
		settings.RenewedAt = time.Time{}
	} else {
		settings.RenewedAt = item.Body.IssuedAt
	}
	return cluster.WritePublicListingSettings(d.author(), settings)
}

func (d *devicePortal) publishJoinPolicy(ctx context.Context, directory *meshregistry.Client, accepting bool) error {
	cmd, err := cluster.SignPublicJoinCommand(d.author(), "policy", "", cluster.PublicJoinReply{}, accepting, time.Now())
	if err != nil {
		return err
	}
	return directory.OwnerJoinDecision(ctx, cmd)
}
