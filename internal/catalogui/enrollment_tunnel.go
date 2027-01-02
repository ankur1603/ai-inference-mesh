package catalogui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"runtime"
	"strconv"
	"time"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/enrollment"
	"ai-inference-mesh/internal/wgservice"
)

type tunnelSetupView struct {
	Available, Busy, Installed, Running bool
	Bootstrap, Retry, AddressMissing    bool
	PeerUnreachable                     bool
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
	port := 443
	if endpoint.Port() != "" {
		port, err = strconv.Atoi(endpoint.Port())
		if err != nil || port < 1 || port > 65535 {
			return wgservice.Setup{}, false
		}
	}
	return wgservice.Setup{Directory: directory, PeerIP: endpoint.Hostname(), PeerProbePort: port, PeerProbeCA: j.job.Invite.Body.CA, ClusterID: j.job.ClusterID, StateDir: j.dir}, true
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

func (view *tunnelSetupView) checkAddress(ip string) {
	if !view.Running && view.State != "waiting" {
		return
	}
	expected, err := netip.ParseAddr(ip)
	if err != nil {
		return
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return
	}
	for _, addr := range addrs {
		if prefix, err := netip.ParsePrefix(addr.String()); err == nil && prefix.Addr() == expected {
			return
		}
	}
	view.State, view.AddressMissing = "WireGuard tunnel address missing", true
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
	if action == "wireguard-start" || action == "wireguard-stop" {
		if err := j.job.SaveTunnelRunRequest(j.dir, action == "wireguard-start"); err != nil {
			j.mu.Unlock()
			j.page(w, r, http.StatusInternalServerError, "Could not save the WireGuard run setting.")
			return
		}
	}
	job := *j.job
	recoverOnStart := action == "wireguard-start" && job.WireGuardRecoveryAvailable() &&
		job.Status.GrantExpires > 0 && job.Status.GrantExpires <= time.Now().Unix()
	if recoverOnStart {
		action = "wireguard-refresh"
	}
	if (action == "wireguard-refresh" || action == "wireguard-enable-recovery") && (job.Status.State != enrollment.Approved || job.Status.GrantExpires == 0) {
		j.mu.Unlock()
		http.Error(w, "Grant refresh requires an approved managed WireGuard enrollment", http.StatusConflict)
		return
	}
	j.health = tunnelHealth{}
	j.tunnelBusy, j.tunnelError, j.tunnelNotice = true, "", ""
	done := make(chan struct{})
	j.tunnelDone = done
	j.mu.Unlock()
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(j.tunnelContext, 2*time.Minute)
		defer cancel()
		var err error
		var expiry int64
		switch action {
		case "wireguard-enable-recovery":
			err = j.tunnel.EnableRecovery(ctx, setup)
		case "wireguard-update-probe":
			err = j.tunnel.UpdateProbe(ctx, setup)
		case "wireguard-prepare":
			err = j.tunnel.Prepare(ctx, setup)
		case "wireguard-install":
			err = j.tunnel.Install(ctx, setup, grant)
		case "wireguard-renew":
			err = j.tunnel.Renew(ctx, setup, grant)
		case "wireguard-refresh":
			if recoverOnStart {
				expiry, err = job.RecoverTunnel(ctx, setup, j.tunnel)
			} else if job.TunnelRunRequested != nil && !*job.TunnelRunRequested {
				err = errors.New("start the tunnel before refreshing its grant")
			} else {
				switch j.tunnel.Status(ctx, setup) {
				case "active", "running":
					expiry, err = job.RefreshTunnel(ctx, setup, j.tunnel)
				default:
					expiry, err = job.RecoverTunnel(ctx, setup, j.tunnel)
				}
			}
			if err == nil && expiry != 0 {
				err = j.resumeRenewedTunnel(ctx, setup, job)
			}
		case "wireguard-start":
			err = j.tunnel.Control(ctx, setup, true)
		case "wireguard-stop":
			err = j.tunnel.Control(ctx, setup, false)
		}
		j.mu.Lock()
		defer j.mu.Unlock()
		if err == nil && action == "wireguard-enable-recovery" {
			j.tunnelNotice = "Automatic renewal enabled for this macOS user. A running service may take a moment to reconnect."
			j.renewalNext = time.Now().Add(30 * time.Second)
		}
		if err == nil && action == "wireguard-update-probe" {
			j.tunnelNotice = "WireGuard health check updated. The tunnel may take a moment to reconnect."
		}
		if err == nil && action == "wireguard-renew" && j.job.Claim == job.Claim && j.job.Status.GrantExpires > 0 {
			var applied struct {
				Body struct{ Expires int64 }
			}
			if json.Unmarshal(grant, &applied) == nil && applied.Body.Expires > j.job.Status.GrantExpires {
				err = j.job.SaveGrantExpiry(j.dir, applied.Body.Expires)
			}
		}
		if action == "wireguard-refresh" && j.job.Claim == job.Claim {
			if expiry != 0 {
				err = errors.Join(err, j.job.SaveGrantExpiry(j.dir, expiry))
				j.tunnelNotice = "WireGuard grant refreshed."
			} else if err == nil {
				j.tunnelNotice = "Your current grant is still valid. The owner has no newer grant to apply."
			}
			j.renewalNext = time.Now().Add(15 * time.Minute)
		}
		if errors.Is(err, enrollment.ErrGrantRecoveryPending) {
			j.renewalNext = time.Now().Add(10 * time.Second)
			j.tunnelNotice = err.Error()
		} else if err != nil {
			j.tunnelError = err.Error()
			if action == "wireguard-refresh" {
				j.tunnelNotice = ""
			}
		}
		j.tunnelBusy = false
	}()
	http.Redirect(w, r, "/enroll#wireguard", http.StatusSeeOther)
}

func (j *joining) restoreWireGuardRecovery(w http.ResponseWriter, r *http.Request, raw []byte) {
	j.mu.Lock()
	err := errors.New("WireGuard recovery settings are unavailable during this operation")
	if j.job != nil && !j.tunnelBusy {
		err = j.job.RestoreWireGuardRecovery(j.dir, raw)
		if err == nil {
			j.renewalNext, j.membershipNext = time.Time{}, time.Time{}
			j.tunnelError, j.tunnelNotice = "", "Device recovery ticket restored."
		}
	}
	j.mu.Unlock()
	if err != nil {
		j.page(w, r, http.StatusUnprocessableEntity, err.Error())
		return
	}
	http.Redirect(w, r, "/enroll#wireguard", http.StatusSeeOther)
}

// updateRefreshedTunnelProbe is called with the enrollment lock held.
// The signed invite is saved first so the portal can use the new endpoint
// even if the user declines the background service update.
func (j *joining) updateRefreshedTunnelProbe(setup wgservice.Setup) {
	if runtime.GOOS != "darwin" || j.tunnelContext == nil || j.tunnelContext.Err() != nil {
		return
	}
	j.tunnelBusy, j.tunnelError = true, ""
	j.tunnelNotice = "Updating the WireGuard health check. macOS may ask for administrator approval."
	done := make(chan struct{})
	j.tunnelDone = done
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(j.tunnelContext, 2*time.Minute)
		defer cancel()
		state := j.tunnel.Status(ctx, setup)
		var err error
		switch state {
		case "running", "waiting", "stopped":
			err = j.tunnel.UpdateProbe(ctx, setup)
		case "not installed":
		default:
			err = fmt.Errorf("could not check the background WireGuard service (%s)", state)
		}
		j.mu.Lock()
		defer j.mu.Unlock()
		j.tunnelBusy = false
		j.tunnelNotice = "Connection settings saved."
		if err != nil {
			j.tunnelError = "The app has the new endpoint. Use Update tunnel health check below to retry the service update. " + err.Error()
		}
	}()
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
		if err == nil && attemptedInstall && ready {
			err = j.job.SaveTunnelRunRequest(j.dir, true)
		}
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
// A successful live owner probe can coexist with an earlier gateway response.
// Keep current failures prominent if the grant has already expired.
func describePastGrantRecovery(view *enrollmentView, now time.Time, grantExpires int64) {
	if view.Tunnel.Busy || grantExpires <= now.Unix() {
		return
	}
	if view.Tunnel.Error == enrollment.ErrGrantRecoveryDeclined.Error() {
		view.PastGrantRecovery = view.Tunnel.Error
		view.Tunnel.Error = ""
	}
	if view.TunnelNotice == enrollment.ErrGrantRecoveryPending.Error() {
		if view.PastGrantRecovery == "" {
			view.PastGrantRecovery = view.TunnelNotice
		}
		view.TunnelNotice = ""
	}
}

func (j *joining) renewTunnelIfDue() {
	now := time.Now()
	expiry := j.job.Status.GrantExpires
	if expiry == 0 || j.tunnelBusy || j.tunnelContext == nil || j.tunnelContext.Err() != nil ||
		now.Before(j.renewalNext) || now.Add(4*time.Hour).Unix() < expiry ||
		(j.job.TunnelRunRequested != nil && !*j.job.TunnelRunRequested) {
		return
	}
	setup, ok := j.tunnelSetup()
	if !ok {
		return
	}
	job := *j.job
	j.renewalNext = now.Add(15 * time.Minute)
	// A renewal attempt while the grant is valid must not delay the first
	// expired-grant recovery attempt.
	grantDeadline := time.Unix(expiry, 0)
	if now.Before(grantDeadline) && grantDeadline.Before(j.renewalNext) {
		j.renewalNext = grantDeadline
	}
	j.tunnelBusy = true
	done := make(chan struct{})
	j.tunnelDone = done
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(wgservice.Unattended(j.tunnelContext), 2*time.Minute)
		defer cancel()
		state := j.tunnel.Status(ctx, setup)
		running := state == "active" || state == "running"
		var next int64
		var err error
		if running && now.Unix() < expiry {
			next, err = job.RenewTunnel(ctx, setup, j.tunnel)
		} else if running || state == "waiting" || state == "activating" || state == "failed" ||
			(job.TunnelRunRequested != nil && *job.TunnelRunRequested && (state == "stopped" || state == "inactive")) {
			next, err = job.RecoverTunnel(ctx, setup, j.tunnel)
		}
		if err == nil && next != 0 {
			err = j.resumeRenewedTunnel(ctx, setup, job)
		}
		j.mu.Lock()
		defer j.mu.Unlock()
		j.tunnelBusy = false
		if j.job.Claim != job.Claim {
			return
		}
		if next != 0 {
			j.health = tunnelHealth{}
			err = errors.Join(err, j.job.SaveGrantExpiry(j.dir, next))
		}
		if errors.Is(err, enrollment.ErrGrantRecoveryPending) {
			j.renewalNext = time.Now().Add(10 * time.Second)
			j.tunnelError = ""
			j.tunnelNotice = err.Error()
		} else if err != nil {
			j.tunnelError = err.Error()
			j.tunnelNotice = ""
		} else if next != 0 {
			j.tunnelError = ""
			j.tunnelNotice = "WireGuard grant refreshed."
		}
	}()
}

func (j *joining) resumeRenewedTunnel(ctx context.Context, setup wgservice.Setup, job enrollment.Job) error {
	if job.TunnelRunRequested == nil || !*job.TunnelRunRequested {
		return nil
	}
	switch j.tunnel.Status(ctx, setup) {
	case "stopped", "inactive", "failed":
		return j.tunnel.Control(ctx, setup, true)
	}
	return nil
}

// Membership renewal and tunnel renewal share the in-flight slot so they
// cannot overwrite each other's saved credentials.
func (j *joining) renewMembershipIfDue(ctx context.Context) {
	now := time.Now()
	if j.tunnelBusy || now.Before(j.membershipNext) || !j.job.MembershipRenewalDue(now) {
		return
	}
	job := *j.job
	setup, canRecover := j.tunnelSetup()
	canRecover = canRecover && job.WireGuardRecoveryAvailable() &&
		(job.TunnelRunRequested == nil || *job.TunnelRunRequested)
	j.membershipNext = now.Add(time.Minute)
	j.tunnelBusy = true
	done := make(chan struct{})
	j.tunnelDone = done
	go func() {
		defer close(done)
		requestCtx, cancel := context.WithTimeout(wgservice.Unattended(ctx), 2*time.Minute)
		defer cancel()
		certificate, err := job.RenewMembership(requestCtx, j.dir)
		var expiry int64
		if err != nil && canRecover {
			certificate, expiry, err = job.RecoverMembership(requestCtx, setup, j.tunnel)
			if err == nil && expiry != 0 {
				err = j.resumeRenewedTunnel(requestCtx, setup, job)
			}
		}
		j.mu.Lock()
		defer j.mu.Unlock()
		j.tunnelBusy = false
		if j.job == nil || j.job.Claim != job.Claim || ctx.Err() != nil {
			return
		}
		if expiry != 0 {
			err = errors.Join(err, j.job.SaveGrantExpiry(j.dir, expiry))
			j.health = tunnelHealth{}
		}
		if len(certificate) != 0 {
			changed, saveErr := j.job.SaveRenewedMembership(j.dir, certificate)
			err = errors.Join(err, saveErr)
			if changed {
				j.restartWorker()
			}
		}
		switch {
		case errors.Is(err, enrollment.ErrGrantRecoveryPending):
			j.membershipNotice = "Waiting for the owner to renew Mesh credentials through the gateway."
			j.membershipNext = time.Now().Add(20 * time.Second)
		case err != nil:
			if ctx.Err() == nil {
				j.membershipNotice = "Mesh credential renewal will retry. " + err.Error()
			}
		default:
			j.membershipNotice = ""
		}
	}()
}
