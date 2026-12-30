package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/enrollment"
	"ai-inference-mesh/internal/wgservice"
)

const tunnelSuspendedFile = "tunnel-suspended"

// Managed VPN services outlive their portal. Record only services we actually
// suspend, leaving manually stopped and externally managed tunnels alone.
func (d *devicePortal) switchTunnel(resume bool) error {
	if d.shared {
		return nil
	}
	marker := filepath.Join(d.dir, tunnelSuspendedFile)
	if resume {
		if _, err := os.Stat(marker); errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
	}
	var setup wgservice.Setup
	if d.owner != nil && d.owner.ManagedTunnel {
		setup = enrollment.OwnerSetup(d.managedDir(), d.owner.Directory)
	} else if job, err := enrollment.ReadJob(d.joinState()); err == nil && job.Invite.Body.WireGuard && job.Invite.Body.Directory.Configured() {
		if resume && job.TunnelRunRequested != nil && !*job.TunnelRunRequested {
			return os.Remove(marker)
		}
		setup = wgservice.Setup{Directory: job.Invite.Body.Directory, ClusterID: job.ClusterID, StateDir: d.joinState()}
	} else {
		return nil
	}
	if setup.PublicKey() == "" {
		return nil
	}
	companion, err := wgservice.Open(d.ownerCompanion)
	if err != nil {
		return err
	}
	if companion == nil {
		return errors.New("Mesh VPN companion missing")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	return handoffTunnel(ctx, companion, setup, marker, resume)
}

type switchCompanion interface {
	Status(context.Context, wgservice.Setup) string
	Control(context.Context, wgservice.Setup, bool) error
}

func handoffTunnel(ctx context.Context, c switchCompanion, setup wgservice.Setup, marker string, resume bool) error {
	state := c.Status(ctx, setup)
	if state == "unavailable" {
		return errors.New("cannot verify Mesh VPN service state")
	}
	if resume {
		if state != "active" && state != "running" && state != "activating" && state != "waiting" {
			if err := c.Control(ctx, setup, true); err != nil {
				return err
			}
		}
		return os.Remove(marker)
	}
	if state == "stopped" || state == "inactive" || state == "not installed" {
		return nil
	}
	if err := cluster.WritePrivate(marker, []byte(setup.ClusterID)); err != nil {
		return err
	}
	if err := c.Control(ctx, setup, false); err != nil {
		return err
	}
	wait, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		switch c.Status(wait, setup) {
		case "inactive", "stopped", "not installed":
			return nil
		}
		select {
		case <-tick.C:
		case <-wait.Done():
			return errors.New("Mesh VPN did not confirm shutdown")
		}
	}
}
