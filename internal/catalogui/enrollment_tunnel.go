package catalogui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/enrollment"
	"ai-inference-mesh/internal/wgservice"
)

type tunnelSetupView struct {
	Available, Busy, Installed, Running bool
	Bootstrap, Retry                    bool
	PublicKey, State, Error             string
}

// tunnelSetup is called with j.mu held and uses only the verified invite.
func (j *joining) tunnelSetup() (wgservice.Setup, bool) {
	directory := j.directorySettings()
	if j.tunnel == nil || !directory.Configured() {
		return wgservice.Setup{}, false
	}
	endpoint, err := url.Parse(j.job.Invite.Body.Endpoint)
	if err != nil || !cluster.ValidWireGuardIP(endpoint.Hostname()) {
		return wgservice.Setup{}, false
	}
	return wgservice.Setup{Directory: directory, PeerIP: endpoint.Hostname(), ClusterID: j.job.ClusterID, StateDir: j.dir}, true
}

func tunnelView(ctx context.Context, companion *wgservice.Companion, setup wgservice.Setup, busy bool, message string) tunnelSetupView {
	view := tunnelSetupView{Available: true, Busy: busy, Error: message, PublicKey: setup.PublicKey()}
	if view.Busy {
		view.State = "Applying tunnel settings"
		return view
	}
	if view.PublicKey != "" {
		view.State = companion.Status(ctx, setup)
		view.Installed = view.State != "not installed" && view.State != "unavailable"
		view.Running = view.State == "running" || view.State == "active"
	}
	return view
}

func (j *joining) configureTunnel(w http.ResponseWriter, r *http.Request) {
	action := r.PostForm.Get("action")
	var grant json.RawMessage
	if action == "wireguard-install" || action == "wireguard-renew" {
		file, _, err := r.FormFile("wireguard_grant")
		if err != nil {
			j.page(w, r, http.StatusBadRequest, "Select the signed WireGuard device grant.")
			return
		}
		grant, err = io.ReadAll(io.LimitReader(file, 8193))
		file.Close()
		if err != nil || len(grant) > 8192 || !json.Valid(grant) {
			j.page(w, r, http.StatusBadRequest, "The WireGuard grant must be valid JSON under 8 KiB.")
			return
		}
	}
	j.mu.Lock()
	setup, ok := j.tunnelSetup()
	if !ok || j.tunnelBusy || j.tunnelContext.Err() != nil {
		j.mu.Unlock()
		http.Error(w, "WireGuard setup is unavailable or already in progress", http.StatusConflict)
		return
	}
	j.tunnelBusy, j.tunnelError = true, ""
	done := make(chan struct{})
	j.tunnelDone = done
	j.mu.Unlock()
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(j.tunnelContext, 2*time.Minute)
		defer cancel()
		var err error
		switch action {
		case "wireguard-prepare":
			err = j.tunnel.Prepare(ctx, setup)
		case "wireguard-install":
			err = j.tunnel.Install(ctx, setup, grant)
		case "wireguard-renew":
			err = j.tunnel.Renew(ctx, setup, grant)
		case "wireguard-start":
			err = j.tunnel.Control(ctx, setup, true)
		case "wireguard-stop":
			err = j.tunnel.Control(ctx, setup, false)
		}
		j.mu.Lock()
		defer j.mu.Unlock()
		if err != nil {
			j.tunnelError = err.Error()
		}
		j.tunnelBusy = false
	}()
	http.Redirect(w, r, "/enroll#wireguard", http.StatusSeeOther)
}

// startWireGuardBootstrap is called with the enrollment lock held. The
// gateway request and the OS prompt run outside that lock.
func (j *joining) startWireGuardBootstrap() {
	now := time.Now()
	if j.tunnelBusy || j.bootstrapNeedsRetry || now.Before(j.bootstrapNext) ||
		!now.Before(j.job.Invite.Body.Expires) || j.job.Status.State == enrollment.Rejected {
		return
	}
	setup, ok := j.tunnelSetup()
	if !ok {
		j.tunnelError = "Install the Mesh WireGuard companion to continue."
		return
	}
	j.tunnelBusy, j.tunnelError = true, ""
	ticket := append(json.RawMessage(nil), j.job.Invite.Body.Bootstrap...)
	done := make(chan struct{})
	j.tunnelDone = done
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(j.tunnelContext, 2*time.Minute)
		defer cancel()
		var err error
		var ready, attemptedInstall bool
		message := "Waiting for the cluster owner to approve WireGuard"
		switch state := j.tunnel.Status(ctx, setup); state {
		case "not installed":
			var grant json.RawMessage
			grant, err = j.tunnel.BootstrapGrant(ctx, setup, ticket)
			if err == nil && grant != nil {
				attemptedInstall = true
				j.mu.Lock()
				j.bootstrapMessage = ""
				j.mu.Unlock()
				err = j.tunnel.Install(ctx, setup, grant)
				ready = err == nil
			}
		case "running", "waiting", "active", "stopped", "inactive", "activating":
			ready = true
		default:
			err = fmt.Errorf("Could not read WireGuard service status (%s)", state)
		}
		if ready {
			message = ""
		} else if err != nil {
			message = ""
		}
		j.mu.Lock()
		defer j.mu.Unlock()
		j.bootstrapReady, j.bootstrapMessage = ready, message
		j.bootstrapNext = time.Now().Add(10 * time.Second)
		j.tunnelBusy = false
		if err != nil {
			j.bootstrapNeedsRetry = attemptedInstall
			j.tunnelError = err.Error()
		}
	}()
}

// Only automatically enrolled devices have a server-issued renewal deadline.
// Never wake a tunnel that a user explicitly stopped.
func (j *joining) renewTunnelIfDue() {
	now := time.Now()
	expiry := j.job.Status.GrantExpires
	if expiry == 0 || j.tunnelBusy || now.Before(j.renewalNext) || now.Add(4*time.Hour).Unix() < expiry {
		return
	}
	setup, ok := j.tunnelSetup()
	if !ok {
		return
	}
	job := *j.job
	j.renewalNext = now.Add(15 * time.Minute)
	j.tunnelBusy = true
	done := make(chan struct{})
	j.tunnelDone = done
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(j.tunnelContext, 2*time.Minute)
		defer cancel()
		state := j.tunnel.Status(ctx, setup)
		var next int64
		var err error
		if state == "active" || state == "running" {
			next, err = job.RenewTunnel(ctx, setup, j.tunnel)
		}
		j.mu.Lock()
		defer j.mu.Unlock()
		j.tunnelBusy = false
		if j.job.Claim != job.Claim {
			return
		}
		if err == nil && next != 0 {
			err = j.job.SaveGrantExpiry(j.dir, next)
		}
		if err != nil {
			j.tunnelError = err.Error()
		} else if next != 0 {
			j.tunnelError = ""
		}
	}()
}
