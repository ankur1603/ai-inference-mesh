package catalogui

import (
	"context"
	"log"
	"time"

	"ai-inference-mesh/internal/enrollment"
	"ai-inference-mesh/internal/wgservice"
)

const tunnelCheckInterval = 30 * time.Second

type tunnelHealth struct {
	Checked time.Time
	Problem string
}

// Called under j.mu. Probes do not take the lock used to serialize service
// changes. A manual operation or refreshed invitation invalidates an old probe.
func (j *joining) monitorTunnel() {
	if j.job == nil || j.tunnelBusy || j.healthDone != nil || time.Since(j.health.Checked) < tunnelCheckInterval ||
		j.job.Status.State != enrollment.Approved || j.tunnelContext == nil || j.tunnelContext.Err() != nil {
		return
	}
	setup, ok := j.tunnelSetup()
	if !ok {
		return
	}
	job := *j.job
	if job.TunnelRunRequested != nil && !*job.TunnelRunRequested {
		return
	}
	operation := j.tunnelDone
	done := make(chan struct{})
	j.healthDone = done
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(j.tunnelContext, 4*time.Second)
		defer cancel()
		state := j.tunnel.Status(ctx, setup)
		problem := checkTunnel(ctx, setup, job, state)
		j.mu.Lock()
		defer j.mu.Unlock()
		j.healthDone = nil
		if j.tunnelContext.Err() != nil || operation != j.tunnelDone || j.job == nil ||
			job.Claim != j.job.Claim || job.Invite.Body.Endpoint != j.job.Invite.Body.Endpoint {
			return
		}
		// If the path changed during the renewal window, retry now rather
		// than waiting out the normal 15-minute interval. A persistent
		// outage keeps the existing gateway polling and retry schedule.
		if !j.health.Checked.IsZero() && (problem == "") != (j.health.Problem == "") && job.Status.GrantExpires > 0 &&
			job.Status.GrantExpires <= time.Now().Add(4*time.Hour).Unix() {
			j.renewalNext = time.Time{}
		}
		if problem != j.health.Problem {
			if problem == "" {
				log.Print("WireGuard owner connection restored")
			} else {
				log.Printf("WireGuard health check: %s", problem)
			}
		}
		j.health = tunnelHealth{Checked: time.Now(), Problem: problem}
	}()
}

// The installed companion already refreshes endpoints with backoff. A failed
// owner probe alone must never tear down a tunnel serving other peers.
func checkTunnel(ctx context.Context, setup wgservice.Setup, job enrollment.Job, state string) string {
	switch state {
	case "unavailable":
		return "Unable to read WireGuard service status. Check the installed companion."
	case "not installed":
		return "The WireGuard service is missing. Install the background tunnel."
	case "stopped", "inactive":
		return "The WireGuard service is stopped. Choose Start tunnel to run it."
	}
	if job.Status.GrantExpires > 0 && job.Status.GrantExpires <= time.Now().Unix() {
		return "The tunnel grant has expired. Check the renewal status below and keep the owner online."
	}
	switch state {
	case "running", "active":
		view := tunnelSetupView{Running: true}
		view.checkAddress(job.Status.IP)
		if view.AddressMissing {
			return "WireGuard is running but the assigned tunnel address is missing."
		}
		if err := setup.CheckPeer(ctx, job.Status.IP); err != nil {
			return "Cannot reach the owner over WireGuard. " + err.Error()
		}
		return ""
	case "waiting", "activating":
		return "Waiting for the WireGuard service to establish the tunnel."
	default:
		return "WireGuard service state: " + state
	}
}
